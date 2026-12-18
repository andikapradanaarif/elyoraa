package usecase

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

type reviewScope struct{ total, outsideTests int }

// Classify by path only. The signal describes diff size, never test quality.
var testPath = regexp.MustCompile(`(^|/)(__tests__|tests?|spec)/|(^|/)test_[^/]+$|[._](test|spec)\.[^/]+$`)

func (s *reviewScope) add(name string, lines int, ignore func(string) bool) {
	if isGeneratedPath(name) || (ignore != nil && ignore(name)) {
		return
	}
	s.total += lines
	if !testPath.MatchString(strings.ToLower(name)) {
		s.outsideTests += lines
	}
}

func measureScope(files []*github.FileInfo, ignore func(string) bool) (s reviewScope) {
	for _, f := range files {
		s.add(f.Path, f.Additions+f.Deletions, ignore)
	}
	return s
}

// A footer on the first bot verdict survives queue expiry and force-pushes.
// Hash the target branch so a retargeted PR cannot reuse the old baseline.
func (s reviewScope) footer(opened bool, baseRef string) string {
	return fmt.Sprintf("\n\n<!-- elyoraa-size-v1 %t %d %d %x -->", opened, s.total, s.outsideTests, sha256.Sum256([]byte(baseRef)))
}

var sizeFooter = regexp.MustCompile(`^<!-- elyoraa-size-v1 (true|false) ([0-9]{1,9}) ([0-9]{1,9}) ([a-f0-9]{64}) -->$`)

func scopeSummary(ctx context.Context, root string, prev *github.PreviousReview, pr *github.PRInfo, opened, rejected bool, ignore func(string) bool) string {
	if pr.FilesTruncated {
		return ""
	}
	if prev == nil {
		return measureScope(pr.Files, ignore).footer(opened, pr.BaseRef)
	}
	if !rejected || prev.FirstHead == "" || prev.FirstHead == pr.HeadSHA || rejectionStreak(prev, pr.HeadSHA, "") < 2 {
		return ""
	}
	current := measureScope(pr.Files, ignore)
	if current.outsideTests < 100 {
		return ""
	}
	var initial reviewScope
	source := "the first review (estimated)"
	body := strings.TrimSpace(prev.FirstBody)
	last := body[strings.LastIndexByte(body, '\n')+1:]
	if strings.HasPrefix(last, "<!-- elyoraa-size-") {
		m := sizeFooter.FindStringSubmatch(last)
		if m == nil || m[4] != fmt.Sprintf("%x", sha256.Sum256([]byte(pr.BaseRef))) {
			return ""
		}
		initial.total, _ = strconv.Atoi(m[2])
		initial.outsideTests, _ = strconv.Atoi(m[3])
		source = "the first review"
		if m[1] == "true" {
			source = "opening"
		}
	} else {
		// Legacy PRs may have been rebased. Measure the first reviewed head
		// from its own merge base, without assuming it is a current ancestor.
		if !reviewSHA.MatchString(prev.FirstHead) || !reviewSHA.MatchString(pr.BaseSHA) {
			return ""
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		repo := crushRepo{root: root}
		raw, err := repo.git(ctx, []string{"diff", "--numstat", pr.BaseSHA + "..." + prev.FirstHead, "--"})
		if err != nil || len(raw) >= 128<<10 {
			return ""
		}
		initial = parseScope(raw, ignore)
	}
	if initial.total <= 0 || initial.outsideTests > initial.total || current.total < 2*initial.total || current.outsideTests-initial.outsideTests < 100 || current.outsideTests < 2*initial.outsideTests {
		return ""
	}
	return fmt.Sprintf("\n\n**PR growth advisory** — Since %s, changed lines increased from %d to %d (%.1f×). Outside recognized test files, the count rose from %d to %d. Keep regression coverage and check whether unrelated behavior can ship separately.", source, initial.total, current.total, float64(current.total)/float64(initial.total), initial.outsideTests, current.outsideTests)
}

// Reject ambiguous paths and incomplete records instead of undercounting.
func parseScope(raw string, ignore func(string) bool) (s reviewScope) {
	for row := range strings.SplitSeq(strings.TrimSuffix(raw, "\n"), "\n") {
		fields := strings.Split(row, "\t")
		if len(fields) != 3 || fields[2] == "" || strings.HasPrefix(fields[2], `"`) || strings.Contains(fields[2], " => ") {
			return reviewScope{}
		}
		if fields[0] == "-" && fields[1] == "-" {
			continue
		}
		a, addErr := strconv.ParseUint(fields[0], 10, 32)
		d, delErr := strconv.ParseUint(fields[1], 10, 32)
		if addErr != nil || delErr != nil {
			return reviewScope{}
		}
		s.add(fields[2], int(a+d), ignore)
	}
	return s
}

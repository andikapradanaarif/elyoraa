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

type reviewScope struct {
	total        int
	outsideTests int
	docs         int
	mechanical   int
}

// Classify by path only. The signal describes diff size, never test quality.
var testPath = regexp.MustCompile(`(^|/)(__tests__|tests?|spec)/|(^|/)test_[^/]+$|[._](test|spec)\.[^/]+$`)
var docPath = regexp.MustCompile(`(^|/)docs?/|\.(md|markdown|rst|txt)$`)

func (s *reviewScope) add(name string, lines int, ignore func(string) bool) {
	if isGeneratedPath(name) || (ignore != nil && ignore(name)) {
		return
	}
	s.addClassified(name, lines, "")
}

func (s *reviewScope) addExact(name string, lines int, status string, exclude func(string) bool) {
	excluded := false
	if exclude != nil {
		excluded = exclude(name)
	} else {
		excluded = isGeneratedPath(name)
	}
	if excluded {
		return
	}
	s.addClassified(name, lines, status)
}

func (s *reviewScope) addClassified(name string, lines int, status string) {
	s.total += lines
	lower := strings.ToLower(name)
	if !testPath.MatchString(lower) {
		s.outsideTests += lines
	}
	if docPath.MatchString(lower) {
		s.docs += lines
	}
	if status == "renamed" && lines == 0 {
		s.mechanical++
	}
}

func measureScopeExact(files []*github.FileInfo, exclude func(string) bool) (s reviewScope) {
	for _, f := range files {
		s.addExact(f.Path, f.Additions+f.Deletions, f.Status, exclude)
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
		return measureScopeExact(pr.Files, ignore).footer(opened, pr.BaseRef)
	}
	if !rejected || prev.FirstHead == "" || prev.FirstHead == pr.HeadSHA || rejectionStreak(prev, pr.HeadSHA, "") < 2 {
		return ""
	}
	current := measureScopeExact(pr.Files, ignore)
	if current.outsideTests < 100 {
		return ""
	}
	var initial reviewScope
	source := "the first review (estimated)"
	body := strings.TrimSpace(prev.FirstBody)
	footerLine := ""
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "<!-- elyoraa-size-") {
			footerLine = line
		}
	}
	if footerLine != "" {
		m := sizeFooter.FindStringSubmatch(footerLine)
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
		initial = parseScopeExact(raw, ignore)
	}
	if initial.total <= 0 || initial.outsideTests > initial.total || current.total < 2*initial.total || current.outsideTests-initial.outsideTests < 100 || current.outsideTests < 2*initial.outsideTests {
		return ""
	}
	tests := current.total - current.outsideTests
	prod := max(0, current.outsideTests-current.docs)
	detail := ""
	if current.docs > 0 || tests > 0 {
		detail = fmt.Sprintf(" (production/other: %d, tests: %d, docs: %d)", prod, tests, current.docs)
	}
	return fmt.Sprintf("\n\n**PR growth advisory** — Since %s, changed lines increased from %d to %d (%.1f×). Outside recognized test files, the count rose from %d to %d%s. Keep regression coverage and check whether unrelated behavior can ship separately.", source, initial.total, current.total, float64(current.total)/float64(initial.total), initial.outsideTests, current.outsideTests, detail)
}

// Reject ambiguous paths and incomplete records instead of undercounting.
func parseScope(raw string, ignore func(string) bool) (s reviewScope) {
	if !parseScopeWith(raw, func(name string, lines int) { s.add(name, lines, ignore) }) {
		return reviewScope{}
	}
	return s
}

func parseScopeExact(raw string, exclude func(string) bool) (s reviewScope) {
	if !parseScopeWith(raw, func(name string, lines int) { s.addExact(name, lines, "", exclude) }) {
		return reviewScope{}
	}
	return s
}

func parseScopeWith(raw string, add func(string, int)) bool {
	for row := range strings.SplitSeq(strings.TrimSuffix(raw, "\n"), "\n") {
		fields := strings.Split(row, "\t")
		if len(fields) != 3 || fields[2] == "" || strings.HasPrefix(fields[2], `"`) || strings.Contains(fields[2], " => ") {
			return false
		}
		if fields[0] == "-" && fields[1] == "-" {
			continue
		}
		a, addErr := strconv.ParseUint(fields[0], 10, 32)
		d, delErr := strconv.ParseUint(fields[1], 10, 32)
		if addErr != nil || delErr != nil {
			return false
		}
		add(fields[2], int(a+d))
	}
	return true
}

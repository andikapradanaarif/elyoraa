package usecase

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
)

const maxReviewJSON = 256 << 10

// reviewJSON accepts a single raw object or a single JSON fence. A truncated
// closing fence is usable only by salvage, never by the normal parser.
func reviewJSON(raw string, salvage bool) (string, error) {
	if len(raw) > maxReviewJSON {
		return "", errors.New("review response exceeds JSON limit")
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		return trimmed, nil
	}
	blocks := findFencedBlocks(trimmed, "json")
	if len(blocks) == 1 && countOpeningFences(trimmed, "json") == 1 {
		return blocks[0].body, nil
	}
	if salvage && len(blocks) == 0 && countOpeningFences(trimmed, "json") == 1 {
		if end, ok := firstOpeningFenceEnd(trimmed, "json"); ok {
			return strings.TrimSpace(trimmed[end:]), nil
		}
	}
	return "", errors.New("expected one JSON review object")
}

// uniqueReviewJSON rejects duplicate fields even inside optional objects. Go's
// struct decoder matches field names case-insensitively, so do the same when
// detecting duplicates.
func uniqueReviewJSON(raw []byte) error {
	d := json.NewDecoder(strings.NewReader(string(raw)))
	if err := readUniqueValue(d, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing content after JSON value")
	}
	return nil
}

func readUniqueValue(d *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("review JSON exceeds nesting limit")
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		keys := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key, ok := reviewField(k)
			if !ok || keys[key] {
				return errors.New("duplicate or invalid JSON field")
			}
			keys[key] = true
			if err := readUniqueValue(d, depth+1); err != nil {
				return err
			}
		}
		return closeJSON(d, '}')
	case json.Delim('['):
		for d.More() {
			if err := readUniqueValue(d, depth+1); err != nil {
				return err
			}
		}
		return closeJSON(d, ']')
	}
	return nil
}

// The review schema has ASCII keys. In particular, Unicode lookalikes
// must not bypass duplicate checks and then alias a known Go struct field.
func reviewField(token any) (string, bool) {
	key, ok := token.(string)
	if !ok {
		return "", false
	}
	for i := range len(key) {
		if key[i] >= 128 {
			return "", false
		}
	}
	return strings.ToLower(key), true
}

func closeJSON(d *json.Decoder, want json.Delim) error {
	got, err := d.Token()
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("unexpected JSON delimiter")
	}
	return nil
}

type salvagedReview struct {
	Output   domain.Output
	Complete bool // closed comments array and unambiguous object prefix
}

// Salvage keeps complete comment elements for a partial report even when the
// rest of the object is uncertain. Only a closed, unique comments array can
// serve as the source for a formatting-only repair.
func salvageReview(raw string) salvagedReview {
	body, err := reviewJSON(raw, true)
	if err != nil {
		return salvagedReview{}
	}
	d := json.NewDecoder(strings.NewReader(body))
	result := salvagedReview{Output: domain.Output{Partial: true}}
	if closeJSON(d, '{') != nil {
		return result
	}
	fields := map[string]bool{}
	closedComments := false
	for d.More() {
		if strings.TrimSpace(body[d.InputOffset():]) == "" {
			result.Complete = closedComments
			result.Output.Partial = result.Output.Partial || outstandingReviewWork(&result.Output)
			return result
		}
		key, err := d.Token()
		if err != nil {
			return result
		}
		field, ok := reviewField(key)
		if !ok || fields[field] {
			return result
		}
		fields[field] = true
		if field == "comments" {
			if closeJSON(d, '[') != nil {
				return result
			}
			result.Output.Comments = []domain.Comment{}
			for d.More() {
				var value json.RawMessage
				var comment domain.Comment
				if len(result.Output.Comments) >= 40 || d.Decode(&value) != nil ||
					uniqueReviewJSON(value) != nil || json.Unmarshal(value, &comment) != nil ||
					comment.Path == "" || comment.Line < 1 || comment.Body == "" || checkpointSeverityRank(comment.Severity) == 0 {
					return result
				}
				result.Output.Comments = append(result.Output.Comments, comment)
			}
			if closeJSON(d, ']') != nil {
				return result
			}
			closedComments = true
			continue
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || uniqueReviewJSON(value) != nil {
			return result
		}
		recordOutstandingWork(&result.Output, field, value)
		var dest any
		switch field {
		case "summary":
			dest = &result.Output.Summary
		case "high_severity_sweep":
			dest = &result.Output.HighSeveritySweep
		case "partial":
			if string(value) == "null" {
				return result
			}
			dest = &result.Output.Partial
		case "files_reviewed":
			dest = &result.Output.FilesReviewed
		case "passes_completed":
			dest = &result.Output.PassesCompleted
		case "follow_ups":
			dest = &result.Output.FollowUps
		}
		if dest != nil && json.Unmarshal(value, dest) != nil {
			return result
		}
	}
	err = closeJSON(d, '}')
	if err == nil {
		_, err = d.Token()
	}
	// A missing outer brace is recoverable only at a field boundary.
	result.Complete = closedComments && err == io.EOF
	result.Output.Partial = result.Output.Partial || outstandingReviewWork(&result.Output)
	return result
}

func outstandingReviewWork(out *domain.Output) bool {
	return out.UnresolvedWork || len(out.OutstandingFiles)+len(out.OutstandingPasses) > 0
}

// Decode named obligations separately from work whose scope cannot be
// assigned or cleared by an ordinary coverage continuation.
func recordOutstandingWork(out *domain.Output, field string, value json.RawMessage) {
	var destination *[]string
	switch field {
	case "remaining_files", "missing_files":
		destination = &out.OutstandingFiles
	case "missing_passes", "remaining_passes":
		destination = &out.OutstandingPasses
	case "remaining_uncertainties", "unresolved_fragments", "unresolved_findings":
		var items []json.RawMessage
		out.UnresolvedWork = out.UnresolvedWork || json.Unmarshal(value, &items) != nil || len(items) > 0
	case "coverage_incomplete", "inspection_incomplete":
		out.UnresolvedWork = out.UnresolvedWork || string(value) != "false"
	case "coverage_complete", "evidence_complete":
		out.UnresolvedWork = out.UnresolvedWork || string(value) != "true"
	}
	if destination != nil {
		var values []string
		if json.Unmarshal(value, &values) != nil || slices.ContainsFunc(values, func(value string) bool { return strings.TrimSpace(value) == "" }) {
			out.UnresolvedWork = true
			return
		}
		*destination = unionStrings(*destination, values)
	}
}

func validateStructuredRepairEvidence(original, candidate *domain.Output, before []checkpointRecord, raw string) error {
	extracted := salvageReview(raw)
	if !extracted.Complete {
		return errors.New("structural repair cannot resolve uncertain original finding content")
	}
	source := &extracted.Output
	if (source.Partial || original.Partial) && !candidate.Partial ||
		(source.UnresolvedWork || original.UnresolvedWork) && !candidate.UnresolvedWork ||
		!slices.Equal(candidate.OutstandingFiles, unionStrings(source.OutstandingFiles, original.OutstandingFiles)) ||
		!slices.Equal(candidate.OutstandingPasses, unionStrings(source.OutstandingPasses, original.OutstandingPasses)) {
		return errors.New("structural repair cannot complete a partial review")
	}
	for _, field := range []struct {
		claimed, allowed []string
	}{{candidate.FilesReviewed, unionStrings(original.FilesReviewed, source.FilesReviewed)},
		{candidate.PassesCompleted, unionStrings(original.PassesCompleted, source.PassesCompleted)}} {
		if !slices.Equal(unionStrings(field.claimed), field.allowed) {
			return errors.New("structural repair invented or omitted audit evidence")
		}
	}
	followUps := source.FollowUps
	if followUps == nil {
		followUps = original.FollowUps
	}
	if !slices.Equal(candidate.FollowUps, followUps) {
		return errors.New("structural repair changed follow-up proposals")
	}
	if !supportedRepairText(candidate.Summary, source.Summary, original.Summary) ||
		!supportedRepairText(candidate.HighSeveritySweep, source.HighSeveritySweep, original.HighSeveritySweep) {
		return errors.New("structural repair invented or changed the original assessment")
	}
	used := make([]bool, len(candidate.Comments))
	for _, c := range source.Comments {
		found := false
		for i, got := range candidate.Comments {
			if !used[i] && sameComment(c, got) {
				found, used[i] = true, true
				break
			}
		}
		if !found {
			return fmt.Errorf("structural repair silently dropped or changed finding at %s:%d", c.Path, c.Line)
		}
	}
	for i, c := range candidate.Comments {
		if used[i] || containsComment(original.Comments, c) || slices.ContainsFunc(before, func(rec checkpointRecord) bool {
			return rec.active() && sameComment(rec.Comment, c)
		}) {
			continue
		}
		return fmt.Errorf("structural repair invented unsupported finding at %s:%d", c.Path, c.Line)
	}
	return nil
}

func supportedRepairText(claim, extracted, original string) bool {
	return claim == extracted || (original != "" && claim == original)
}

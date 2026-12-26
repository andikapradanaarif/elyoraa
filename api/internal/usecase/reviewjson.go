package usecase

// Survivors of the checkpoint/recovery cleanup: strict JSON output parsing,
// exact finding dedup, output cloning, and rename canonicalization. These are
// deliberately small — the review pipeline trusts the model's reasoning and
// keeps Go on hard boundaries only.

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

const maxReviewJSON = 256 << 10

// reviewJSON extracts exactly one JSON object — bare or inside a single
// fenced json block. Anything else is malformed output.
func reviewJSON(raw string) (string, error) {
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
	return "", errors.New("expected one JSON review object")
}

// uniqueReviewJSON rejects duplicate object keys, non-string keys, deep
// nesting, and trailing content — ambiguity the model must not exploit.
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

// sameComment is exact-content equality — no fuzzy matching anywhere in the
// pipeline. Two findings are duplicates only when every field agrees.
func sameComment(a, b domain.Comment) bool {
	return reflect.DeepEqual(a, b)
}

func containsComment(comments []domain.Comment, target domain.Comment) bool {
	return slices.ContainsFunc(comments, func(c domain.Comment) bool { return sameComment(c, target) })
}

// dedupeExactFindings drops byte-identical duplicates. Semantic equivalence
// is the model's job (phase 2 is told what phase 1 already covers), not a
// Go-side NLP heuristic's.
func dedupeExactFindings(comments []domain.Comment) []domain.Comment {
	if comments == nil {
		return nil
	}
	out := make([]domain.Comment, 0, len(comments))
	for _, c := range comments {
		if !containsComment(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func cloneOutput(in *domain.Output) *domain.Output {
	if in == nil {
		return &domain.Output{Comments: []domain.Comment{}}
	}
	out := *in
	out.Comments = slices.Clone(in.Comments)
	out.FollowUps = slices.Clone(in.FollowUps)
	out.PriorFindings = slices.Clone(in.PriorFindings)
	return &out
}

func buildRenameMap(files []*github.FileInfo) map[string]string {
	m := make(map[string]string)
	for _, f := range files {
		if f.PreviousPath != "" && f.PreviousPath != f.Path {
			m[f.PreviousPath] = f.Path
		}
	}
	return m
}

func canonicalPath(p string, renames map[string]string) string {
	// At most one hop: rename metadata describes the current diff, not a
	// chain across rounds. Chasing multiple hops can misroute a finding when
	// an old path was re-created after its original file moved away.
	if next, ok := renames[p]; ok && next != p {
		return next
	}
	return p
}

// canonicalPathForManifest applies the rename fallback only when the reported
// path is absent from the current manifest. In a rename-and-replace diff the
// re-created old path is a real current file and always wins over stale rename
// metadata.
func canonicalPathForManifest(p string, byPath map[string]*github.FileInfo, renames map[string]string) string {
	if _, direct := byPath[p]; direct {
		return p
	}
	return canonicalPath(p, renames)
}

func normalizeCause(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

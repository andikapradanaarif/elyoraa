package usecase

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// coverageItem describes one file's deterministic review-priority signals.
// Signals are computed strictly from the current change — never from prior
// review verdicts, round counts, or historical findings.
type coverageItem struct {
	Index   int
	Path    string
	Tier    string // "high" | "normal" | "low"
	Score   int
	Signals []string
	Binary  bool
}

type riskRule struct {
	tag   string
	score int
	paths []string
	patch []string
}

var coverageRiskRules = []riskRule{
	{tag: "auth", score: 4, paths: []string{"auth", "token", "session", "perm", "rbac", "oauth", "jwt", "cred", "secret", "security", "policy"}, patch: []string{"authorization", "hmac", "password", "secret", "token", "permission", "credential", "signature", "principal"}},
	{tag: "persistence", score: 4, paths: []string{"migration", "store", "repository", "repo", "db", "sql", "query", "cache", "journal", "proposal", "redis"}, patch: []string{"begin(", "commit", "rollback", "for update", "insert into", "update ", "delete from", "alter table", "scard", "expire", "tx."}},
	{tag: "concurrency", score: 4, paths: []string{"queue", "worker", "dedup", "lock", "pool"}, patch: []string{"sync.mutex", "rwmutex", "atomic.", "go func(", "context.withcancel", "context.withdeadline", "context.withtimeout", "<-ctx.done()", "lease", "supersed", "chan "}},
	{tag: "state_transition", score: 3, paths: []string{"state", "lifecycle", "workflow", "retry", "gate", "status"}, patch: []string{"retry", "idempoten", "rollback", "recover", "status =", "transition", "replay", "dedup"}},
	{tag: "error_handling", score: 2, paths: nil, patch: []string{"defer ", "recover(", "panic(", "timeout", "deadline", "errors.is(", "errors.as(", "fallback"}},
	{tag: "external_api", score: 2, paths: []string{"client", "webhook", "http", "handler", "api", "service", "github"}, patch: []string{"http.", "post(", "createcomment", "createreview", "createissue", "fetch("}},
	{tag: "validation", score: 2, paths: []string{"validat", "parse", "redact", "schema", "sanitiz"}, patch: []string{"unmarshal", "regexp", "validpath", "maxbytes", "sanitize", "redact"}},
	{tag: "config", score: 2, paths: []string{"config", ".elyoraa", ".gitattributes", "dockerfile", "compose"}, patch: []string{"os.getenv", "auto_approve", "block_on_severity"}},
	{tag: "interface", score: 2, paths: []string{"domain", "dto", "contract", "interface", "routes", "router"}, patch: []string{"type ", "interface{", "export function", "export interface", "export type"}},
	{tag: "shared_util", score: 2, paths: []string{"shared", "util", "helper", "common", "lib"}, patch: nil},
}

// buildCoveragePlan orders every file in the current PR manifest by
// deterministic risk signals. Low-ranked files are NEVER excluded from review.
func buildCoveragePlan(pr *github.PRInfo) []coverageItem {
	if pr == nil || len(pr.Files) == 0 {
		return nil
	}
	items := make([]coverageItem, 0, len(pr.Files))
	for i, f := range pr.Files {
		item := coverageItem{Index: i, Path: f.Path, Tier: "normal", Binary: isBinaryFile(f)}
		lowerPath := strings.ToLower(f.Path)
		lowerPatch := strings.ToLower(f.Patch)
		ext := strings.ToLower(path.Ext(f.Path))

		switch {
		case omitFilePatch(pr, f):
			item.Tier = "low"
			item.Signals = []string{"metadata_only"}
		case item.Binary:
			item.Tier = "low"
			item.Signals = []string{"binary"}
		case testPath.MatchString(lowerPath):
			item.Tier = "low"
			item.Score = 1
			item.Signals = []string{"test"}
		case docPath.MatchString(lowerPath) || ext == ".json" && strings.Contains(lowerPath, "i18n"):
			item.Tier = "low"
			item.Score = 1
			item.Signals = []string{"docs"}
		default:
			for _, rule := range coverageRiskRules {
				matched := false
				for _, p := range rule.paths {
					if strings.Contains(lowerPath, p) {
						matched = true
						break
					}
				}
				if !matched && lowerPatch != "" {
					for _, p := range rule.patch {
						if strings.Contains(lowerPatch, p) {
							matched = true
							break
						}
					}
				}
				if matched {
					item.Score += rule.score
					item.Signals = append(item.Signals, rule.tag)
				}
			}
			if f.Status == "deleted" || f.Status == "renamed" {
				item.Score += 1
				item.Signals = append(item.Signals, f.Status)
			}
			if item.Score >= 4 {
				item.Tier = "high"
			} else if item.Score == 0 && f.Additions+f.Deletions <= 5 {
				item.Tier = "low"
			}
		}
		items = append(items, item)
	}
	slices.SortStableFunc(items, func(a, b coverageItem) int {
		rank := func(t string) int {
			switch t {
			case "high":
				return 0
			case "normal":
				return 1
			default:
				return 2
			}
		}
		if ra, rb := rank(a.Tier), rank(b.Tier); ra != rb {
			return ra - rb
		}
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return a.Index - b.Index
	})
	return items
}

// formatCoveragePlan produces a concise priority order for the discovery
// prompt. It lists at most 20 high/normal files to keep prompts compact while
// leaving the full manifest unchanged and required.
func formatCoveragePlan(items []coverageItem) string {
	var b strings.Builder
	shown := 0
	for _, it := range items {
		if it.Tier == "low" {
			continue
		}
		if shown >= 20 {
			b.WriteString("- …continue with all remaining manifest files\n")
			break
		}
		if len(it.Signals) > 0 {
			fmt.Fprintf(&b, "- [%d] `%s` (%s: %s)\n", it.Index, it.Path, it.Tier, strings.Join(it.Signals, ", "))
		} else {
			fmt.Fprintf(&b, "- [%d] `%s` (%s)\n", it.Index, it.Path, it.Tier)
		}
		shown++
	}
	return b.String()
}

func countHighRiskFiles(items []coverageItem) int {
	n := 0
	for _, it := range items {
		if it.Tier == "high" {
			n++
		}
	}
	return n
}

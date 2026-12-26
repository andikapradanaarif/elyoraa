package usecase

import (
	"regexp"
	"strings"
)

var (
	inlineCodeSpanRe = regexp.MustCompile("(?s)`[^`]*`")
	bareCmdPrefixes  = []string{
		"/review", "/rereview", "/split", "/accept",
		"please re-review", "please rereview", "please review",
		"re-review", "rereview", "review again", "review this", "review",
		"recheck", "check again", "continue review", "split", "create issues",
	}
)

// stripNonActionableMarkdown removes Markdown blockquote lines, fenced code
// blocks, and inline code spans so quoted historical mentions or examples
// cannot trigger work. Blockquotes are removed first: a quoted opening fence
// must not be allowed to swallow a real, unquoted mention later in the
// comment. Fences are line-anchored like the protocol fence parser — an
// opening or closing delimiter inside prose is data, not a fence.
func stripNonActionableMarkdown(body string) string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimLeft(line, " 	")
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		out = append(out, line)
	}
	withoutFences := stripMarkdownFences(strings.Join(out, "\n"))
	return inlineCodeSpanRe.ReplaceAllString(withoutFences, " ")
}

func stripMarkdownFences(text string) string {
	var out []string
	inFence := false
	marker := ""
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") {
				inFence, marker = true, "```"
				continue
			}
			if strings.HasPrefix(trimmed, "~~~") {
				inFence, marker = true, "~~~"
				continue
			}
			out = append(out, line)
			continue
		}
		if trimmed == marker {
			inFence = false
		}
	}
	return strings.Join(out, "\n")
}

// detectMention reports whether body contains an actionable mention of handle.
// Explicit @handle mentions require strict word/punctuation boundaries and
// reject emails, URLs, paths, partial usernames, quoted text, and fenced code.
// When allowBare is true, a bare handle is accepted ONLY at the start of an
// actionable line followed by a supported command/request prefix.
func detectMention(body, botHandle string, allowBare bool) bool {
	handle := strings.TrimPrefix(strings.TrimSpace(botHandle), "@")
	if handle == "" || body == "" {
		return false
	}
	actionable := stripNonActionableMarkdown(body)
	if strings.TrimSpace(actionable) == "" {
		return false
	}
	if matchExplicitAtMention(actionable, handle) {
		return true
	}
	if allowBare {
		return matchBareCommand(actionable, handle)
	}
	return false
}

func matchExplicitAtMention(text, handle string) bool {
	lowerText := strings.ToLower(text)
	lowerHandle := "@" + strings.ToLower(handle)
	offset := 0
	for {
		idx := strings.Index(lowerText[offset:], lowerHandle)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		end := pos + len(lowerHandle)
		offset = pos + 1

		// Check left boundary: reject emails (user@handle), paths (foo/@handle),
		// URLs (https://.../@handle), and alphanumerics/underscores/hyphens.
		if pos > 0 {
			prev := lowerText[pos-1]
			switch prev {
			case ' ', '\t', '\n', '\r', '(', '[', ',', ';':
			default:
				continue
			}
		}
		// Check right boundary: reject partial usernames (@elyoraabot),
		// domains (@elyoraa.dev), and path continuations (@elyoraa/foo).
		if end < len(lowerText) {
			next := lowerText[end]
			switch next {
			case ' ', '\t', '\n', '\r', ')', ']', ',', '!', '?', ':', ';':
			case '.':
				// Allow sentence-ending period, reject domain/file extension (.dev, .md).
				if end+1 < len(lowerText) {
					after := lowerText[end+1]
					if (after >= 'a' && after <= 'z') || (after >= '0' && after <= '9') {
						continue
					}
				}
			default:
				continue
			}
		}
		return true
	}
}

func matchBareCommand(text, handle string) bool {
	lowerHandle := strings.ToLower(handle)
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.ToLower(strings.TrimSpace(line))
		if !strings.HasPrefix(trimmed, lowerHandle) {
			continue
		}
		rest := trimmed[len(lowerHandle):]
		if rest == "" {
			continue
		}
		// Require whitespace, comma, or colon immediately after bare handle;
		// reject URLs, paths, domains, and partial usernames.
		switch rest[0] {
		case ' ', '\t', ',', ':':
		default:
			continue
		}
		rest = strings.TrimLeft(rest, " \t,:")
		if rest == "" {
			continue
		}
		for _, prefix := range bareCmdPrefixes {
			if rest == prefix || strings.HasPrefix(rest, prefix+" ") || strings.HasPrefix(rest, prefix+"\t") || strings.HasPrefix(rest, prefix+".") || strings.HasPrefix(rest, prefix+"!") || strings.HasPrefix(rest, prefix+",") || strings.HasPrefix(rest, prefix+":") {
				return true
			}
		}
	}
	return false
}

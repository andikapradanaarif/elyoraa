package usecase

import "strings"

// fencedBlock is one complete line-anchored backtick fence. Unlike a
// non-greedy regular expression, the closing fence must occupy its own line.
// That distinction matters because JSON string values commonly contain
// escaped Markdown fences such as `\n```go\n` inside one physical JSON line;
// those bytes are data, not the end of the protocol block.
type fencedBlock struct {
	body       string
	start, end int
}

// findFencedBlocks extracts complete ```language fences whose opening and
// closing fences are standalone lines (surrounding whitespace is allowed).
func findFencedBlocks(text, language string) []fencedBlock {
	open := "```" + language
	var blocks []fencedBlock
	pos := 0
	inBlock := false
	blockStart, bodyStart := 0, 0
	for pos <= len(text) {
		lineStart := pos
		lineEnd := len(text)
		next := len(text)
		if nl := strings.IndexByte(text[pos:], '\n'); nl >= 0 {
			lineEnd = pos + nl
			next = lineEnd + 1
		}
		trimmed := strings.TrimSpace(text[lineStart:lineEnd])
		if !inBlock {
			if trimmed == open {
				inBlock = true
				blockStart = lineStart
				bodyStart = next
			}
		} else if trimmed == "```" {
			body := ""
			if bodyStart <= lineStart {
				body = strings.TrimSpace(text[bodyStart:lineStart])
			}
			blocks = append(blocks, fencedBlock{body: body, start: blockStart, end: next})
			inBlock = false
		}
		if next == len(text) {
			break
		}
		pos = next
	}
	return blocks
}

func countOpeningFences(text, language string) int {
	open := "```" + language
	count := 0
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == open {
			count++
		}
	}
	return count
}

// firstOpeningFenceEnd returns the byte offset immediately after the first
// complete opening-fence line.
func firstOpeningFenceEnd(text, language string) (int, bool) {
	open := "```" + language
	pos := 0
	for pos <= len(text) {
		lineEnd := len(text)
		next := len(text)
		if nl := strings.IndexByte(text[pos:], '\n'); nl >= 0 {
			lineEnd = pos + nl
			next = lineEnd + 1
		}
		if strings.TrimSpace(text[pos:lineEnd]) == open {
			return next, true
		}
		if next == len(text) {
			break
		}
		pos = next
	}
	return 0, false
}

func stripFencedBlocks(text string, blocks []fencedBlock) string {
	if len(blocks) == 0 {
		return text
	}
	var out strings.Builder
	pos := 0
	for _, block := range blocks {
		if block.start < pos {
			continue
		}
		out.WriteString(text[pos:block.start])
		pos = block.end
	}
	out.WriteString(text[pos:])
	return out.String()
}

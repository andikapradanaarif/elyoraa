package github

import "strings"

// maxOutboundBodyBytes deliberately stays below GitHub's 65,536-character
// comment/review body limit, leaving room for normalization differences and
// ensuring that truncation itself can never turn a confirmed write into a
// malformed-location retry or an uncertain oversized-body rejection.
const maxOutboundBodyBytes = 64900

// MaxOutboundBodyBytes exposes the safe outbound body cap so higher layers can
// budget sections before the final safety-net truncation ever engages.
const MaxOutboundBodyBytes = maxOutboundBodyBytes

// TruncateGitHubBody bounds an outbound review/comment body while preserving
// line-anchored hidden elyoraa protocol markers. Markers are moved after the
// truncation notice only when truncation is necessary; ordinary bodies are
// returned byte-for-byte unchanged.
func TruncateGitHubBody(body string) string {
	if len(body) <= maxOutboundBodyBytes {
		return body
	}
	content, markers := splitElyoraaMarkerLines(body)
	notice := "\n\n_[truncated to fit GitHub's comment size limit]_"
	suffix := ""
	if len(markers) > 0 {
		suffix = "\n\n" + strings.Join(markers, "\n")
	}
	budget := maxOutboundBodyBytes - len(notice) - len(suffix)
	if budget < 0 {
		return truncateUTF8(body, maxOutboundBodyBytes)
	}
	return strings.TrimRight(truncateUTF8(content, budget), " \t\r\n") + notice + suffix
}

func splitElyoraaMarkerLines(body string) (string, []string) {
	lines := strings.Split(body, "\n")
	content := make([]string, 0, len(lines))
	var markers []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "<!-- elyoraa-") && strings.HasSuffix(trimmed, "-->") {
			markers = append(markers, trimmed)
			continue
		}
		content = append(content, line)
	}
	return strings.Join(content, "\n"), markers
}

func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && s[limit]&0xC0 == 0x80 {
		limit--
	}
	return s[:limit]
}

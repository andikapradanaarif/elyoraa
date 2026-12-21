package github

import "regexp"

// redactSecrets strips credential-shaped text from anything the bot posts to
// GitHub. The agent reads untrusted input (PR diffs, comments); if hostile text
// convinces it to copy a secret into its output, this is the last line of
// defense before the content goes public.
type secretPattern struct {
	re          *regexp.Regexp
	replacement string
}

func secretRegexp(pattern string) secretPattern {
	return secretPattern{re: regexp.MustCompile(pattern), replacement: "[redacted]"}
}

var secretPatterns = []secretPattern{
	// PEM-encoded private keys (GitHub App key, TLS keys), complete or truncated.
	secretRegexp(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
	{re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)*(?:\r?\n[ \t]*)?(?:\r?\n[A-Za-z0-9+/=]{4,})+)(\r?\n|$)`), replacement: "[redacted]$1"},
	secretRegexp(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	// URLs with embedded credentials, including database URLs.
	secretRegexp(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]+:[^/\s@]+@`),
	// GitHub tokens: PATs, OAuth, user-to-server, server-to-server, refresh, fine-grained.
	secretRegexp(`\b(ghp|gho|ghu|ghs|ghr|github_pat)_[A-Za-z0-9_]{16,}\b`),
	// Slack tokens.
	secretRegexp(`\bxox[bapors]-[A-Za-z0-9-]{10,}\b`),
	// AWS temporary and long-lived access key IDs.
	secretRegexp(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	// OpenRouter, OpenAI, Anthropic-style, Google, and mem0 API keys.
	secretRegexp(`\bsk-or-v1-[A-Za-z0-9_-]{16,}`),
	secretRegexp(`\bsk-[A-Za-z0-9_-]{20,}`),
	secretRegexp(`\bAIza[0-9A-Za-z_-]{20,}`),
	secretRegexp(`\bm0-[A-Za-z0-9_-]{16,}`),
	// JSON Web Tokens.
	secretRegexp(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	// Bearer and Basic authorization material.
	secretRegexp(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9+/=._-]{8,}`),
	// JSON/YAML/TOML key-value secrets, quoted or unquoted.
	secretRegexp(`(?i)\b(?:access_token|refresh_token|session_token|api_key|client_secret|private_key)["']?\s*[:=]\s*(?:["'][^"'\s]{8,}["']|[A-Za-z0-9_+/=-]{16,})`),
	secretRegexp(`(?i)\b(?:secret|password|token)["']?\s*[:=]\s*["'][^"'\s]{8,}["']`),
}

// redactSecrets replaces secret-shaped substrings with a marker. Applied to
// every outbound body at the GitHub client boundary.
func redactSecrets(s string) string {
	for _, pattern := range secretPatterns {
		s = pattern.re.ReplaceAllString(s, pattern.replacement)
	}
	return s
}

// RedactIssueField applies the outbound redaction rules before a plan is saved.
func RedactIssueField(value string) string { return redactSecrets(value) }

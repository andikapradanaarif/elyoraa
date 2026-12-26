package github

import (
	"regexp"
	"strings"
)

// redactSecrets strips credential-shaped text from anything the bot posts to
// GitHub. The agent reads untrusted input (PR diffs, comments); if hostile text
// convinces it to copy a secret into its output, this is the last line of
// defense before the content goes public.
type secretPattern struct {
	re          *regexp.Regexp
	replacement string
	rejectKey   func(string) bool
}

func secretRegexp(pattern string) secretPattern {
	return secretPattern{re: regexp.MustCompile(pattern), replacement: "[redacted]"}
}

var secretPatterns = []secretPattern{
	// PEM/armor-encoded private keys (GitHub App keys, TLS keys, PGP keys), complete or truncated.
	secretRegexp(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`),
	{re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----(?:(?:\r?\n(?:Proc-Type|DEK-Info):[^\r\n]*)*(?:\r?\n[ \t]*)?(?:\r?\n[A-Za-z0-9+/=]{4,})+)(\r?\n|$)`), replacement: "[redacted]$1"},
	secretRegexp(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`),
	// URLs with embedded credentials, including database URLs and empty-user schemes.
	secretRegexp(`(?i)[a-z][a-z0-9+.-]*://[^/\s:@]*:[^/\s@]+@`),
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
	// JSON/YAML/TOML/env key-value secrets, quoted or unquoted. The key boundary
	// is a non-alphanumeric character rather than \b so underscore-prefixed
	// environment variables such as GITHUB_WEBHOOK_SECRET or ADMIN_TOKEN match,
	// while concatenated identifiers such as mytoken still do not.
	{re: regexp.MustCompile(`(^|[^A-Za-z0-9_])(?:(?i:access_token|refresh_token|session_token|api_key|client_secret|private_key|access_key)|(?i:[A-Z0-9]+(?:_[A-Z0-9]+)*_(?:ACCESS_TOKEN|REFRESH_TOKEN|SESSION_TOKEN|API_KEY|CLIENT_SECRET|PRIVATE_KEY|ACCESS_KEY)))["']?\s*[:=]\s*(?:["'][^"'\s]{8,}["']|[A-Za-z0-9_+/=-]{16,})`), replacement: "$1[redacted]"},
	{re: regexp.MustCompile(`(^|[^A-Za-z0-9_])((?i:secret|password|token)|(?i:[A-Z0-9]+(?:_[A-Z0-9]+)*_(?:SECRET|PASSWORD|TOKEN)))["']?\s*[:=]\s*(?:["'][^"'\s]{8,}["']|[A-Za-z0-9_+/=-]{12,})`), replacement: "$1[redacted]", rejectKey: concatenatedCompoundKey},
}

// redactSecrets replaces secret-shaped substrings with a marker. Applied to
// every outbound body at the GitHub client boundary.
func redactSecrets(s string) string {
	for _, pattern := range secretPatterns {
		s = pattern.redact(s)
	}
	return s
}

func (p secretPattern) redact(s string) string {
	if p.rejectKey == nil {
		return p.re.ReplaceAllString(s, p.replacement)
	}
	return p.re.ReplaceAllStringFunc(s, func(match string) string {
		parts := p.re.FindStringSubmatch(match)
		if len(parts) > 2 && p.rejectKey(parts[2]) {
			return match
		}
		return p.re.ReplaceAllString(match, p.replacement)
	})
}

// concatenatedCompoundKey keeps ordinary identifiers such as xaccess_token
// out of the prefixed-env fallback: there is no separator between the leading
// "x" and the compound key access_token. A true compound key either is the
// whole key (access_token itself, handled by the exact branch) or appears as
// an underscore-delimited component (AWS_ACCESS_TOKEN, openai_api_key).
func concatenatedCompoundKey(key string) bool {
	// All-uppercase env-style keys already matched the pre-existing uppercase
	// branch; the concatenation exception only avoids NEW false positives
	// introduced by making that branch case-insensitive.
	if key == strings.ToUpper(key) {
		return false
	}
	lower := strings.ToLower(key)
	for _, compound := range []string{"access_token", "refresh_token", "session_token", "client_secret", "private_key", "access_key", "api_key"} {
		if len(lower) > len(compound) && strings.HasSuffix(lower, compound) && !strings.Contains(lower, "_"+compound) {
			return true
		}
	}
	return false
}

// RedactSecrets applies the outbound redaction rules.
func RedactSecrets(value string) string { return redactSecrets(value) }

// RedactIssueField applies the outbound redaction rules before a plan is saved.
func RedactIssueField(value string) string { return redactSecrets(value) }

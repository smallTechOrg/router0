package providers

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxStoredErrorMessage caps a provider error message persisted in the
// request log (request_attempts.error_message).
const MaxStoredErrorMessage = 500

// secretPatterns match credentials a provider might echo in an error message.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`\b(?:sk|rsk|gsk|pk|xai|nvapi|r0-sk|sk-ant|sk-or|sk-proj)[-_][A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]+)?`), // JWT
}

var (
	// keyValueRe: "api_key=...", "token: ..." (the name is kept).
	keyValueRe = regexp.MustCompile(`(?i)\b((?:api[_-]?key|access[_-]?token|secret|password|token|key)["']?\s*[:=]\s*["']?)[^\s"',;]{6,}`)
	// longTokenRe: anything else long and key-like (32+ chars, letters and digits mixed).
	longTokenRe = regexp.MustCompile(`\b[A-Za-z0-9_-]{32,}\b`)
)

// SanitizeErrorMessage prepares a provider error message for storage: things
// that look like keys or tokens are replaced with "[redacted]", whitespace is
// collapsed, and the result is cut to MaxStoredErrorMessage bytes on a rune
// boundary (with "…" when cut).
func SanitizeErrorMessage(s string) string {
	s = strings.Join(strings.Fields(strings.ToValidUTF8(s, "")), " ")
	if s == "" {
		return ""
	}
	for _, re := range secretPatterns {
		s = re.ReplaceAllString(s, "[redacted]")
	}
	s = keyValueRe.ReplaceAllString(s, "${1}[redacted]")
	s = longTokenRe.ReplaceAllStringFunc(s, func(m string) string {
		if hasLetterAndDigit(m) {
			return "[redacted]"
		}
		return m
	})
	if len(s) <= MaxStoredErrorMessage {
		return s
	}
	cut := MaxStoredErrorMessage - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func hasLetterAndDigit(s string) bool {
	var l, d bool
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			d = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			l = true
		}
	}
	return l && d
}

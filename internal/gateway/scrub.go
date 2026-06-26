package gateway

import (
	"regexp"
	"strings"
)

// scrubber removes secrets from text before it is logged or returned. It masks
// known literal secret values plus common token-shaped patterns.
type scrubber struct {
	literals []string
	res      []*regexp.Regexp
}

var defaultSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_\-]{8,}`),
	regexp.MustCompile(`(?i)(api[_-]?key|token|secret|authorization|bearer)["'\s:=]+[A-Za-z0-9._\-]{8,}`),
	regexp.MustCompile(`eyJ[A-Za-z0-9._\-]{20,}`), // JWT-ish
}

func newScrubber(literals []string) *scrubber {
	// Longest literals first so a longer secret is masked before a substring.
	cp := append([]string(nil), literals...)
	for i := 0; i < len(cp); i++ {
		for j := i + 1; j < len(cp); j++ {
			if len(cp[j]) > len(cp[i]) {
				cp[i], cp[j] = cp[j], cp[i]
			}
		}
	}
	return &scrubber{literals: cp, res: defaultSecretPatterns}
}

// Scrub replaces secret values and token-shaped substrings with [REDACTED].
func (s *scrubber) Scrub(in string) string {
	if in == "" {
		return in
	}
	out := in
	for _, lit := range s.literals {
		if len(lit) >= 4 {
			out = strings.ReplaceAll(out, lit, "[REDACTED]")
		}
	}
	for _, re := range s.res {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

// capTail returns at most max trailing bytes of s, prefixed with a marker when
// truncated. Used for stderr tails.
func capTail(s string, max int64) string {
	if max <= 0 || int64(len(s)) <= max {
		return s
	}
	return "...[truncated]..." + s[int64(len(s))-max:]
}

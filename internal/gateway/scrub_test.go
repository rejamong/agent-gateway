package gateway

import (
	"strings"
	"testing"
)

func TestScrubLiteralsAndPatterns(t *testing.T) {
	s := newScrubber([]string{"super-secret-token-value"})
	in := "auth failed for super-secret-token-value using sk-abcdef123456 and Bearer abc12345xyz"
	out := s.Scrub(in)
	if strings.Contains(out, "super-secret-token-value") {
		t.Errorf("literal secret leaked: %q", out)
	}
	if strings.Contains(out, "sk-abcdef123456") {
		t.Errorf("sk- token leaked: %q", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Errorf("expected redaction marker: %q", out)
	}
}

func TestCapTail(t *testing.T) {
	if got := capTail("abcdef", 0); got != "abcdef" {
		t.Errorf("no cap should pass through, got %q", got)
	}
	if got := capTail("abcdef", 100); got != "abcdef" {
		t.Errorf("under cap should pass through, got %q", got)
	}
	got := capTail("abcdefghij", 3)
	if !strings.HasSuffix(got, "hij") {
		t.Errorf("want trailing bytes, got %q", got)
	}
	if !strings.Contains(got, "truncated") {
		t.Errorf("want truncation marker, got %q", got)
	}
}

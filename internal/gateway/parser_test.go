package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseClaudeSuccess(t *testing.T) {
	out := []byte(`{"type":"result","is_error":false,"result":"the answer","total_cost_usd":0.02,"usage":{"input_tokens":10,"output_tokens":20}}`)
	ans, usage, rerr := parseClaude(out, "")
	if rerr != nil {
		t.Fatalf("unexpected err: %v", rerr)
	}
	if ans != "the answer" {
		t.Errorf("answer = %q", ans)
	}
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 20 || usage.TotalCostUSD != 0.02 {
		t.Errorf("usage = %+v", usage)
	}
}

func TestParseClaudeRawFallback(t *testing.T) {
	out := []byte("not json at all")
	ans, _, rerr := parseClaude(out, "")
	if rerr != nil {
		t.Fatalf("unexpected err: %v", rerr)
	}
	if ans != "not json at all" {
		t.Errorf("answer = %q, want raw fallback", ans)
	}
}

func TestParseClaudeErrorCodes(t *testing.T) {
	cases := map[int]ErrorCode{
		401: ErrAuthExpired,
		403: ErrAuthExpired,
		429: ErrRateLimited,
		402: ErrQuotaExceeded,
		500: ErrToolFailed,
	}
	for status, want := range cases {
		out := []byte(`{"is_error":true,"api_error_status":` + itoa(status) + `,"result":"x"}`)
		_, _, rerr := parseClaude(out, "")
		if rerr == nil || rerr.Code != want {
			t.Errorf("status %d -> %v, want %s", status, rerr, want)
		}
	}
}

func TestParseClaudeEmpty(t *testing.T) {
	_, _, rerr := parseClaude([]byte("  "), "")
	if rerr == nil || rerr.Code != ErrInternal {
		t.Fatalf("want internal, got %v", rerr)
	}
}

func TestCodexParserPrefersFileThenStdout(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "final.txt")
	parse := newCodexParser(1 << 20)

	// File present -> used.
	if err := os.WriteFile(final, []byte("from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ans, _, rerr := parse([]byte("from stdout"), final)
	if rerr != nil || ans != "from file" {
		t.Errorf("got %q / %v, want file content", ans, rerr)
	}

	// File absent -> stdout fallback.
	ans, _, rerr = parse([]byte("from stdout"), filepath.Join(dir, "missing.txt"))
	if rerr != nil || ans != "from stdout" {
		t.Errorf("got %q / %v, want stdout fallback", ans, rerr)
	}
}

func TestCodexParserTooLarge(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "final.txt")
	if err := os.WriteFile(final, []byte(strings.Repeat("x", 2000)), 0o600); err != nil {
		t.Fatal(err)
	}
	parse := newCodexParser(1000)
	_, _, rerr := parse(nil, final)
	if rerr == nil || rerr.Code != ErrOutputTooLarge {
		t.Fatalf("want output_too_large, got %v", rerr)
	}
}

func TestReadFinalFileRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	_, rerr, ok := readFinalFile(link, 1<<20)
	if rerr != nil {
		t.Fatalf("unexpected err: %v", rerr)
	}
	if ok {
		t.Error("symlink was followed; want rejection")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func TestParseClaudeNullStatusTextFallback(t *testing.T) {
	out := []byte(`{"is_error":true,"api_error_status":null,"result":"Not logged in · Please run /login"}`)
	_, _, rerr := parseClaude(out, "")
	if rerr == nil || rerr.Code != ErrAuthExpired {
		t.Fatalf("want auth_expired from text fallback, got %v", rerr)
	}
}

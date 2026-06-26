package gateway

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"agent-gateway/internal/config"
)

// Verify checks at startup that both CLIs are present and that the flags the
// gateway depends on are actually accepted. Flag support is probed by invoking
// the CLI with a deliberately invalid choice value and detecting an
// "unknown option" error, never by scraping --help (supported flags such as
// Claude's --max-turns are hidden from help). Choice probes fail before any
// network call, so Verify makes no model requests.
func Verify(ctx context.Context, cfg *config.Config) error {
	var errs []string
	add := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}

	add(CheckVersion(ctx, cfg.ClaudeBin))
	add(probeChoice(ctx, cfg.ClaudeBin,
		[]string{"--permission-mode", "__gw_probe__", "-p", "probe"},
		"--permission-mode", "bypassPermissions"))
	add(probeChoice(ctx, cfg.ClaudeBin,
		[]string{"--output-format", "__gw_probe__", "-p", "probe"},
		"--output-format", "json"))

	add(CheckVersion(ctx, cfg.CodexBin))
	add(probeChoice(ctx, cfg.CodexBin,
		[]string{"exec", "--sandbox", "__gw_probe__", "--skip-git-repo-check", "probe"},
		"--sandbox", "workspace-write"))

	if len(errs) > 0 {
		return fmt.Errorf("startup verification failed: %s", strings.Join(errs, "; "))
	}
	return nil
}

// CheckVersion runs `bin --version` and returns an error if it does not exit 0.
func CheckVersion(ctx context.Context, bin string) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s --version: %v: %s", bin, err, firstLine(string(out)))
	}
	return nil
}

// probeChoice runs bin with an invalid value for a choice flag. It fails when the
// flag is unknown, or when the CLI lists its allowed choices but the required one
// is absent (a renamed/removed choice).
func probeChoice(ctx context.Context, bin string, args []string, flag, requiredChoice string) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(cctx, bin, args...).CombinedOutput()
	low := strings.ToLower(string(out))

	if strings.Contains(low, "unknown option") ||
		strings.Contains(low, "unrecognized") ||
		strings.Contains(low, "unexpected argument") ||
		strings.Contains(low, "no such subcommand") {
		return fmt.Errorf("%s %s appears unsupported: %s", bin, flag, firstLine(string(out)))
	}
	mentionsChoices := strings.Contains(low, "allowed choices") ||
		strings.Contains(low, "possible values") ||
		strings.Contains(low, "invalid")
	if mentionsChoices && !strings.Contains(low, strings.ToLower(requiredChoice)) {
		return fmt.Errorf("%s %s does not list required choice %q: %s", bin, flag, requiredChoice, firstLine(string(out)))
	}
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

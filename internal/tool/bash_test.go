package tool

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseBashArgs(t *testing.T) {
	cmd, err := ParseBashArgs(`{"command":"echo hello"}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cmd != "echo hello" {
		t.Fatalf("got %q, want %q", cmd, "echo hello")
	}

	if _, err := ParseBashArgs(`{"command":"   "}`); err == nil {
		t.Fatal("expected error for empty command")
	}

	parsed, err := ParseBashInput(`{"command":"sleep 5","background":true}`)
	if err != nil {
		t.Fatalf("ParseBashInput error: %v", err)
	}
	if parsed.Command != "sleep 5" || !parsed.Background {
		t.Fatalf("unexpected BashArgs: %+v", parsed)
	}
}

func TestExecuteBash(t *testing.T) {
	res := ExecuteBash(context.Background(), "echo euler-ok")
	if res.ExitCode != 0 {
		t.Fatalf("expected exit code 0, got %d (out: %q)", res.ExitCode, res.Output)
	}
	if strings.TrimSpace(res.Output) != "euler-ok" {
		t.Fatalf("expected output %q, got %q", "euler-ok", res.Output)
	}

	failRes := ExecuteBash(context.Background(), "exit 7")
	if failRes.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %d", failRes.ExitCode)
	}

	// Parse timeout_seconds: omitted -> DefaultTimeout, 0 -> no timeout, positive -> N seconds.
	defArgs, err := ParseBashInput(`{"command":"echo hi"}`)
	if err != nil || defArgs.EffectiveTimeout() != DefaultTimeout {
		t.Fatalf("expected default timeout %v, got %v (err=%v)", DefaultTimeout, defArgs.EffectiveTimeout(), err)
	}
	noTOArgs, err := ParseBashInput(`{"command":"echo hi","timeout_seconds":0}`)
	if err != nil || noTOArgs.EffectiveTimeout() != 0 {
		t.Fatalf("expected 0 timeout for timeout_seconds=0, got %v (err=%v)", noTOArgs.EffectiveTimeout(), err)
	}
	customTOArgs, err := ParseBashInput(`{"command":"echo hi","timeout_seconds":15}`)
	if err != nil || customTOArgs.EffectiveTimeout() != 15*time.Second {
		t.Fatalf("expected 15s timeout, got %v (err=%v)", customTOArgs.EffectiveTimeout(), err)
	}

	// Explicit short timeout triggers exit_code 124 / TimedOut=true; timeout=0 disables timeout.
	toRes := ExecuteBashWithTimeout(context.Background(), "sleep 5", 150*time.Millisecond)
	if !toRes.TimedOut || toRes.ExitCode != 124 {
		t.Fatalf("expected timed out exit 124, got %+v", toRes)
	}
	noTORes := ExecuteBashWithTimeout(context.Background(), "sleep 0.1 && echo no-cap-ok", 0)
	if noTORes.TimedOut || noTORes.ExitCode != 0 || strings.TrimSpace(noTORes.Output) != "no-cap-ok" {
		t.Fatalf("expected timeout=0 command to succeed, got %+v", noTORes)
	}
}

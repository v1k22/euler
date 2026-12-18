package tool

import (
	"context"
	"strings"
	"testing"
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
}

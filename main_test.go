package main

import (
	"bytes"
	"testing"
)

func TestParseCLI(t *testing.T) {
	var errBuf bytes.Buffer
	opts, err := parseCLI([]string{
		"--model", "deepseek/deepseek-flash",
		"--effort", "low",
		"-s", "20261218-145501-deadbeef",
		"-p", "hello world",
	}, &errBuf)
	if err != nil {
		t.Fatalf("parseCLI error: %v", err)
	}
	if opts.model != "deepseek/deepseek-flash" {
		t.Fatalf("model = %q", opts.model)
	}
	if opts.effort != "low" {
		t.Fatalf("effort = %q", opts.effort)
	}
	if opts.sessionID != "20261218-145501-deadbeef" {
		t.Fatalf("sessionID = %q", opts.sessionID)
	}
	if !opts.promptSet || opts.prompt != "hello world" {
		t.Fatalf("prompt = %q (set=%v)", opts.prompt, opts.promptSet)
	}
}

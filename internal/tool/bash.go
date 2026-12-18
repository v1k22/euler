package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"euler/internal/llm"
)

const (
	BashToolName   = "bash"
	DefaultTimeout = 60 * time.Second
	MaxOutputBytes = 64 * 1024
)

// BashDefinition returns the sole tool schema exposed to the model: bash.
func BashDefinition() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        BashToolName,
			Description: "Execute a bash command in the current working directory and return its combined stdout/stderr and exit code. Set background: true to run long-running commands asynchronously in the background; you will be automatically woken up with the exit code and output when it finishes.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The bash command to execute.",
					},
					"background": map[string]any{
						"type":        "boolean",
						"description": "Optional (default false). Set true to start the command in the background and return immediately with a job ID; Euler will automatically wake up and report the outcome when it completes.",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

// BashArgs holds parsed arguments for a bash tool call.
type BashArgs struct {
	Command    string `json:"command"`
	Background bool   `json:"background,omitempty"`
}

// ParseBashInput extracts command and background mode from a tool call's JSON arguments.
func ParseBashInput(raw string) (BashArgs, error) {
	var args BashArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return BashArgs{}, fmt.Errorf("invalid bash arguments: %w", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return BashArgs{}, errors.New("bash command is empty")
	}
	return args, nil
}

// ParseBashArgs extracts the command string from a tool call's JSON arguments.
func ParseBashArgs(raw string) (string, error) {
	args, err := ParseBashInput(raw)
	if err != nil {
		return "", err
	}
	return args.Command, nil
}

// BashResult captures the outcome of running a bash command.
type BashResult struct {
	Command   string
	Output    string
	ExitCode  int
	Duration  time.Duration
	Truncated bool
	TimedOut  bool
}

// FormatForLLM returns a clean text representation for the tool response message.
func (r BashResult) FormatForLLM() string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", r.ExitCode)
	if r.TimedOut {
		b.WriteString("status: timed out\n")
	}
	if r.Truncated {
		b.WriteString("note: output truncated to 64KB\n")
	}
	if strings.TrimSpace(r.Output) == "" {
		b.WriteString("(no output)")
	} else {
		b.WriteString(r.Output)
	}
	return b.String()
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		l.buf.Write(p[:remaining])
		l.truncated = true
		return origLen, nil
	}
	l.buf.Write(p)
	return origLen, nil
}

// ExecuteBash runs a command using `bash -c` with a timeout and bounded output capture.
func ExecuteBash(ctx context.Context, command string) BashResult {
	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "bash", "-c", command)
	out := &limitedBuffer{limit: MaxOutputBytes}
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	elapsed := time.Since(start)

	res := BashResult{
		Command:   command,
		Output:    out.buf.String(),
		ExitCode:  0,
		Duration:  elapsed,
		Truncated: out.truncated,
	}

	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.TimedOut = true
			res.ExitCode = 124
		} else if exitErr, ok := err.(*exec.ExitError); ok {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = 1
			if res.Output == "" {
				res.Output = err.Error()
			}
		}
	}

	return res
}

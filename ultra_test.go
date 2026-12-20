package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"euler/internal/auth"
	"euler/internal/config"
	"euler/internal/llm"
	"euler/internal/ultra"
)

func TestParseUltraCLI(t *testing.T) {
	t.Run("default tui", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI(nil, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "" || opts.startup.hasAny() {
			t.Fatalf("unexpected opts: %+v", opts)
		}
	})

	t.Run("tui with startup overrides", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{
			"--leader", "opencode-go/claude-haiku-5-5",
			"--senior", "opencode-go/qwen4-max",
			"--junior", "opencode-go/deepseek-v4.1-flash",
			"--effort", "xhigh",
		}, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "" {
			t.Fatalf("cmd = %q, want empty", opts.cmd)
		}
		if opts.startup.leader != "opencode-go/claude-haiku-5-5" ||
			opts.startup.senior != "opencode-go/qwen4-max" ||
			opts.startup.junior != "opencode-go/deepseek-v4.1-flash" ||
			opts.startup.effort != "xhigh" {
			t.Fatalf("startup = %+v", opts.startup)
		}
	})

	t.Run("headless prompt flags", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"--leader", "opencode-go/gpt-6-luna", "--readonly", "-p", "audit repo"}, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "prompt" || opts.agentID != ultra.Leader || opts.prompt != "audit repo" || !opts.readOnly || opts.startup.leader != "opencode-go/gpt-6-luna" {
			t.Fatalf("opts = %+v", opts)
		}
	})

	t.Run("headless prompt stdin dash", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"-p", "-"}, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "prompt" || opts.prompt != "-" {
			t.Fatalf("opts = %+v", opts)
		}
	})

	t.Run("status json", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"status", "--json"}, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "status" || !opts.jsonOutput {
			t.Fatalf("opts = %+v", opts)
		}

		opts, err = parseUltraCLI([]string{"--json", "status"}, &errBuf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if opts.cmd != "status" || !opts.jsonOutput {
			t.Fatalf("opts = %+v", opts)
		}
	})

	t.Run("stop and restart", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"stop"}, &errBuf)
		if err != nil || opts.cmd != "stop" {
			t.Fatalf("stop: opts=%+v err=%v", opts, err)
		}

		opts, err = parseUltraCLI([]string{"restart", "--leader", "m1", "--effort", "max", "--json"}, &errBuf)
		if err != nil {
			t.Fatalf("restart error: %v", err)
		}
		if opts.cmd != "restart" || opts.startup.leader != "m1" || opts.startup.effort != "max" || !opts.jsonOutput {
			t.Fatalf("restart opts = %+v", opts)
		}
	})

	t.Run("agent direct prompt flag order", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"agent", "senior-1", "--readonly", "inspect", "logs"}, &errBuf)
		if err != nil {
			t.Fatalf("agent error: %v", err)
		}
		if opts.cmd != "agent" || opts.agentID != "senior-1" || !opts.readOnly || opts.prompt != "inspect logs" {
			t.Fatalf("agent opts = %+v", opts)
		}

		opts, err = parseUltraCLI([]string{"agent", "--readonly", "senior-2", "-p", "-"}, &errBuf)
		if err != nil {
			t.Fatalf("agent -p - error: %v", err)
		}
		if opts.agentID != "senior-2" || opts.prompt != "-" || !opts.readOnly {
			t.Fatalf("agent opts = %+v", opts)
		}
	})

	t.Run("answer pause resume cancel", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"answer", "q-1", "use", "sqlite"}, &errBuf)
		if err != nil || opts.cmd != "answer" || opts.questionID != "q-1" || opts.answerText != "use sqlite" {
			t.Fatalf("answer: opts=%+v err=%v", opts, err)
		}

		for _, op := range []string{"pause", "resume", "cancel"} {
			opts, err = parseUltraCLI([]string{op, "senior-9"}, &errBuf)
			if err != nil || opts.cmd != op || opts.agentID != "senior-9" {
				t.Fatalf("%s: opts=%+v err=%v", op, opts, err)
			}
		}
	})

	t.Run("create senior and junior", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"create", "backend", "Go", "API", "engineer"}, &errBuf)
		if err != nil {
			t.Fatalf("create senior error: %v", err)
		}
		if opts.cmd != "create" || opts.createName != "backend" || opts.createParent != "" || opts.createExpertise != "Go API engineer" {
			t.Fatalf("create senior opts = %+v", opts)
		}

		opts, err = parseUltraCLI([]string{"create", "sql-helper", "--parent", "senior-1", "--project", "core", "migrations"}, &errBuf)
		if err != nil {
			t.Fatalf("create junior error: %v", err)
		}
		if opts.createName != "sql-helper" || opts.createParent != "senior-1" || opts.createProject != "core" || opts.createExpertise != "migrations" {
			t.Fatalf("create junior opts = %+v", opts)
		}
	})

	t.Run("project gc serve", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"project", "myproj"}, &errBuf)
		if err != nil || opts.cmd != "project" || opts.project != "myproj" {
			t.Fatalf("project: opts=%+v err=%v", opts, err)
		}

		opts, err = parseUltraCLI([]string{"gc", "--json"}, &errBuf)
		if err != nil || opts.cmd != "gc" || !opts.jsonOutput {
			t.Fatalf("gc: opts=%+v err=%v", opts, err)
		}

		opts, err = parseUltraCLI([]string{"serve", "--dir", "/tmp/u", "--cwd", "/tmp/w", "--effort", "low"}, &errBuf)
		if err != nil || opts.cmd != "serve" || opts.serveDir != "/tmp/u" || opts.serveCwd != "/tmp/w" || opts.startup.effort != "low" {
			t.Fatalf("serve: opts=%+v err=%v", opts, err)
		}
	})

	t.Run("reconcile", func(t *testing.T) {
		var errBuf bytes.Buffer
		opts, err := parseUltraCLI([]string{"reconcile", "job-deadbeef", "--confirmed-stopped"}, &errBuf)
		if err != nil {
			t.Fatalf("reconcile error: %v", err)
		}
		if opts.cmd != "reconcile" || opts.reconcileJobID != "job-deadbeef" || !opts.reconcileConfirmedStopped || opts.jsonOutput {
			t.Fatalf("reconcile opts = %+v", opts)
		}

		opts, err = parseUltraCLI([]string{"reconcile", "--confirmed-stopped", "--json", "job-123"}, &errBuf)
		if err != nil {
			t.Fatalf("reconcile flag-first error: %v", err)
		}
		if opts.cmd != "reconcile" || opts.reconcileJobID != "job-123" || !opts.reconcileConfirmedStopped || !opts.jsonOutput {
			t.Fatalf("reconcile flag-first opts = %+v", opts)
		}

		opts, err = parseUltraCLI([]string{"--json", "reconcile", "job-456", "--confirmed-stopped"}, &errBuf)
		if err != nil {
			t.Fatalf("reconcile global --json error: %v", err)
		}
		if opts.cmd != "reconcile" || opts.reconcileJobID != "job-456" || !opts.reconcileConfirmedStopped || !opts.jsonOutput {
			t.Fatalf("reconcile global --json opts = %+v", opts)
		}

		_, err = parseUltraCLI([]string{"reconcile", "--help"}, &errBuf)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("reconcile --help err = %v, want flag.ErrHelp", err)
		}
	})

	t.Run("help hides serve and documents already-running flags", func(t *testing.T) {
		var errBuf bytes.Buffer
		_, err := parseUltraCLI([]string{"--help"}, &errBuf)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("err = %v, want flag.ErrHelp", err)
		}
		helpText := errBuf.String()
		if strings.Contains(helpText, "\n  serve") {
			t.Fatalf("help output should keep serve hidden:\n%s", helpText)
		}
		if !strings.Contains(helpText, "euler ultra restart") {
			t.Fatalf("help output should document restart for already-running startup flags:\n%s", helpText)
		}
		if !strings.Contains(helpText, "reconcile <job-id> --confirmed-stopped") {
			t.Fatalf("help output should document reconcile command:\n%s", helpText)
		}
	})

	t.Run("validation errors", func(t *testing.T) {
		cases := [][]string{
			{"--effort", "turbo"},
			{"unknown-subcmd"},
			{"-p", "hi", "status"},
			{"--leader", "m1", "status"},
			{"--effort", "low", "stop"},
			{"pause"},
			{"answer", "q-1"},
			{"create"},
			{"project"},
			{"agent", "leader"},
			{"status", "extra"},
			{"reconcile"},
			{"reconcile", "job-1"},
			{"reconcile", "job-1", "--confirmed-stopped=false"},
			{"reconcile", "--confirmed-stopped"},
			{"reconcile", "job-1", "job-2", "--confirmed-stopped"},
			{"reconcile", "", "--confirmed-stopped"},
			{"reconcile", " job-1 ", "--confirmed-stopped"},
			{"reconcile", "job 1", "--confirmed-stopped"},
			{"reconcile", "job\n1", "--confirmed-stopped"},
			{"reconcile", "job-1", "--confirmed-stopped", "--force"},
			{"--leader", "m1", "reconcile", "job-1", "--confirmed-stopped"},
			{"--effort", "high", "reconcile", "job-1", "--confirmed-stopped"},
			{"--readonly", "reconcile", "job-1", "--confirmed-stopped"},
			{"-p", "hi", "reconcile", "job-1", "--confirmed-stopped"},
			{"reconcile", "--", "job-1", "--confirmed-stopped"},
		}
		for _, tc := range cases {
			var errBuf bytes.Buffer
			if _, err := parseUltraCLI(tc, &errBuf); err == nil {
				t.Errorf("parseUltraCLI(%v) succeeded, want error", tc)
			}
		}
	})
}

func TestClassicParseCLIUnchanged(t *testing.T) {
	var errBuf bytes.Buffer
	opts, err := parseCLI([]string{"--model", "deepseek-flash", "--effort", "high", "-p", "classic headless"}, &errBuf)
	if err != nil {
		t.Fatalf("classic parseCLI error: %v", err)
	}
	if opts.model != "deepseek-flash" || opts.effort != "high" || !opts.promptSet || opts.prompt != "classic headless" {
		t.Fatalf("classic opts changed unexpectedly: %+v", opts)
	}
}

func TestApplyUltraPolicyOverrides(t *testing.T) {
	base := ultra.Policy{
		Models: map[string]string{
			"senior": "opencode-go/qwen4-max",
		},
		Effort: "medium",
	}

	got := applyUltraPolicyOverrides(base, ultraStartupFlags{
		leader: "opencode-go/claude-haiku-5-5",
		effort: "xhigh",
	})

	if got.Models["leader"] != "opencode-go/claude-haiku-5-5" {
		t.Fatalf("leader model = %q", got.Models["leader"])
	}
	if got.Models["senior"] != "opencode-go/qwen4-max" {
		t.Fatalf("senior model = %q", got.Models["senior"])
	}
	if got.Models["junior"] != ultra.DefaultModel {
		t.Fatalf("junior model = %q, want %q", got.Models["junior"], ultra.DefaultModel)
	}
	if got.Effort != "xhigh" {
		t.Fatalf("effort = %q, want xhigh", got.Effort)
	}
	if _, mutated := base.Models["leader"]; mutated {
		t.Fatalf("base policy map was mutated")
	}

	def := applyUltraPolicyOverrides(ultra.Policy{}, ultraStartupFlags{})
	if def.Models["leader"] != ultra.DefaultModel || def.Models["senior"] != ultra.DefaultModel || def.Models["junior"] != ultra.DefaultModel || def.Effort != "high" {
		t.Fatalf("defaults mismatch: %+v", def)
	}
}

type fakeDaemonProc struct {
	waitErr error
}

func (p fakeDaemonProc) Wait() error { return p.waitErr }

type fakeUltraRuntime struct {
	mu           sync.Mutex
	running      bool
	requests     []ultra.Request
	snapshot     ultra.Snapshot
	spawnCalls   int
	lastSpawnDir string
	lastSpawnCwd string
	lastStartup  ultraStartupFlags
	spawnErr     error
	spawnLog     string
	spawnReady   bool
	tuiCalled    bool
}

func (f *fakeUltraRuntime) deps(dir, cwd string) ultraDeps {
	return ultraDeps{
		ultraDir: func() (string, error) { return dir, nil },
		getwd:    func() (string, error) { return cwd, nil },
		connect: func(string) ultra.Call {
			return func(ctx context.Context, req ultra.Request) (ultra.Snapshot, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if !f.running {
					return ultra.Snapshot{}, errors.New("connection refused")
				}
				f.requests = append(f.requests, req)
				if req.Op == "stop" {
					f.running = false
					return ultra.Snapshot{}, nil
				}
				return f.snapshot, nil
			}
		},
		runTUI: func(call ultra.Call) error {
			f.mu.Lock()
			f.tuiCalled = true
			f.mu.Unlock()
			return nil
		},
		spawnDaemon: func(d, c string, startup ultraStartupFlags) (ultraDaemonProcess, func() string, error) {
			f.mu.Lock()
			f.spawnCalls++
			f.lastSpawnDir = d
			f.lastSpawnCwd = c
			f.lastStartup = startup
			ready := f.spawnReady
			logMsg := f.spawnLog
			sErr := f.spawnErr
			if ready {
				f.running = true
			}
			f.mu.Unlock()
			if sErr != nil {
				return nil, nil, sErr
			}
			if !ready {
				return fakeDaemonProc{waitErr: errors.New("exit status 1")}, func() string { return logMsg }, nil
			}
			return nil, func() string { return "" }, nil
		},
		resolveAuth: func() (string, string, error) {
			return "", "", errors.New("client attach must not invoke resolveAuth")
		},
		probeTimeout: 100 * time.Millisecond,
		callTimeout:  500 * time.Millisecond,
		startTimeout: 300 * time.Millisecond,
		stopTimeout:  300 * time.Millisecond,
		pollInterval: 10 * time.Millisecond,
	}
}

func TestUltraAttachAndAlreadyRunningNotice(t *testing.T) {
	rt := &fakeUltraRuntime{
		running: true,
		snapshot: ultra.Snapshot{
			Project: "/workspace/demo",
			Agents: []ultra.Agent{
				{ID: ultra.Leader, Role: "leader", Status: "idle", Model: ultra.DefaultModel},
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := runUltraCLIWithDeps(context.Background(), []string{"--leader", "opencode-go/claude-haiku-5-5"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/ultra-test", "/workspace/demo"))
	if code != 0 {
		t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
	}
	if !rt.tuiCalled {
		t.Fatalf("expected TUI to launch")
	}
	if rt.spawnCalls != 0 {
		t.Fatalf("expected no daemon spawn when already running, got %d", rt.spawnCalls)
	}
	if !strings.Contains(stderr.String(), "daemon is already running") || !strings.Contains(stderr.String(), "euler ultra restart --leader opencode-go/claude-haiku-5-5") {
		t.Fatalf("expected explicit already-running notice in stderr, got: %q", stderr.String())
	}
}

func TestUltraAutoStartAndAuthFailurePropagation(t *testing.T) {
	t.Run("auto starts with cwd and startup flags", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running:    false,
			spawnReady: true,
			snapshot:   ultra.Snapshot{Project: "/workspace/app"},
		}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"--senior", "opencode-go/qwen4-max", "--effort", "max"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u-dir", "/workspace/app"))
		if code != 0 {
			t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
		}
		if rt.spawnCalls != 1 || rt.lastSpawnDir != "/tmp/u-dir" || rt.lastSpawnCwd != "/workspace/app" {
			t.Fatalf("spawn mismatch: calls=%d dir=%q cwd=%q", rt.spawnCalls, rt.lastSpawnDir, rt.lastSpawnCwd)
		}
		if rt.lastStartup.senior != "opencode-go/qwen4-max" || rt.lastStartup.effort != "max" {
			t.Fatalf("startup flags mismatch: %+v", rt.lastStartup)
		}
		if !rt.tuiCalled {
			t.Fatalf("expected TUI launch after auto-start")
		}
	})

	t.Run("surfaces server auth error without unauthenticated fallback", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running:    false,
			spawnReady: false,
			spawnLog:   "euler ultra: missing opencode-go API key: authenticate with 'euler' (/login opencode-go) or set OPENCODE_API_KEY",
		}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"-p", "hello"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u-dir", "/workspace/app"))
		if code == 0 {
			t.Fatalf("expected non-zero exit code when daemon fails auth")
		}
		if !strings.Contains(stderr.String(), "missing opencode-go API key") {
			t.Fatalf("stderr should surface daemon auth error, got: %q", stderr.String())
		}
	})
}

func TestUltraStatusStopRestartAndCommands(t *testing.T) {
	t.Run("status stopped json does not auto-start", func(t *testing.T) {
		rt := &fakeUltraRuntime{running: false}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u", "/work"))
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if rt.spawnCalls != 0 {
			t.Fatalf("status must not auto-start daemon")
		}
		var snap ultra.Snapshot
		if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("status --json invalid JSON: %v\n%s", err, stdout.String())
		}
		if snap.Error == "" {
			t.Fatalf("expected error message in stopped status JSON")
		}
	})

	t.Run("status running json", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running: true,
			snapshot: ultra.Snapshot{
				Project: "/work/repo",
				Agents:  []ultra.Agent{{ID: ultra.Leader, Role: "leader", Status: "idle", Model: ultra.DefaultModel}},
				Tasks:   []ultra.Task{{ID: "t-1", Title: "Ship feature", Owner: ultra.Leader, Status: "running"}},
			},
		}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"status", "--json"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u", "/work/repo"))
		if code != 0 {
			t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
		}
		var snap ultra.Snapshot
		if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("decode status json: %v", err)
		}
		if snap.Project != "/work/repo" || len(snap.Agents) != 1 || len(snap.Tasks) != 1 {
			t.Fatalf("unexpected status snapshot: %+v", snap)
		}
	})

	t.Run("stop and restart", func(t *testing.T) {
		rt := &fakeUltraRuntime{running: false}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"stop"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u", "/work"))
		if code != 0 || rt.spawnCalls != 0 {
			t.Fatalf("stop when already stopped: code=%d spawns=%d", code, rt.spawnCalls)
		}

		rt.running = true
		rt.spawnReady = true
		rt.snapshot = ultra.Snapshot{Project: "/work/repo"}
		stdout.Reset()
		stderr.Reset()
		code = runUltraCLIWithDeps(context.Background(), []string{"restart", "--leader", "opencode-go/gpt-6-luna"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u", "/work/repo"))
		if code != 0 {
			t.Fatalf("restart code = %d, stderr=%q", code, stderr.String())
		}
		if rt.spawnCalls != 1 || rt.lastStartup.leader != "opencode-go/gpt-6-luna" {
			t.Fatalf("restart spawn mismatch: calls=%d startup=%+v", rt.spawnCalls, rt.lastStartup)
		}
		foundStop := false
		for _, r := range rt.requests {
			if r.Op == "stop" {
				foundStop = true
			}
		}
		if !foundStop {
			t.Fatalf("expected restart to send stop before spawning")
		}
	})

	t.Run("headless prompt and control operations", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running: true,
			snapshot: ultra.Snapshot{
				Project: "/work/app",
				Agents:  []ultra.Agent{{ID: "s-1", Name: "backend", Role: "senior", Updated: 10}},
			},
		}
		deps := rt.deps("/tmp/u", "/work/app")

		cases := []struct {
			args  []string
			stdin string
			check func(t *testing.T, r ultra.Request)
		}{
			{
				args:  []string{"--readonly", "-p", "-"},
				stdin: "inspect architecture\n",
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "prompt" || r.AgentID != ultra.Leader || r.Text != "inspect architecture" || !r.ReadOnly {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"agent", "s-1", "run tests"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "prompt" || r.AgentID != "s-1" || r.Text != "run tests" || r.ReadOnly {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"answer", "q-7", "option A"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "answer" || r.ID != "q-7" || r.Text != "option A" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"pause", "s-1"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "pause" || r.AgentID != "s-1" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"resume", "s-1"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "resume" || r.AgentID != "s-1" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"cancel", "s-1"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "cancel" || r.AgentID != "s-1" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"create", "db", "--parent", "s-1", "--project", "core", "postgres expert"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "create" || r.Name != "db" || r.Parent != "s-1" || r.Project != "core" || r.Text != "postgres expert" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"project", "."},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "project" || r.Project != "/work/app" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"project", "named-policy-proj"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "project" || r.Project != "named-policy-proj" {
						t.Fatalf("got %+v", r)
					}
				},
			},
			{
				args: []string{"gc"},
				check: func(t *testing.T, r ultra.Request) {
					if r.Op != "gc" {
						t.Fatalf("got %+v", r)
					}
				},
			},
		}

		for _, tc := range cases {
			rt.requests = nil
			var stdout, stderr bytes.Buffer
			code := runUltraCLIWithDeps(context.Background(), tc.args, strings.NewReader(tc.stdin), &stdout, &stderr, deps)
			if code != 0 {
				t.Fatalf("args %v failed: code=%d stderr=%q", tc.args, code, stderr.String())
			}
			if len(rt.requests) < 2 {
				t.Fatalf("args %v expected probe+action requests, got %+v", tc.args, rt.requests)
			}
			tc.check(t, rt.requests[len(rt.requests)-1])
		}
	})
}

type fakeStoreCloser struct {
	events *[]string
}

func (s *fakeStoreCloser) Close() error {
	*s.events = append(*s.events, "store.Close")
	return nil
}

type fakeEngineHandle struct {
	events *[]string
}

func (e *fakeEngineHandle) Handle(ctx context.Context, req ultra.Request) (ultra.Snapshot, error) {
	return ultra.Snapshot{}, nil
}

func (e *fakeEngineHandle) Close() error {
	*e.events = append(*e.events, "engine.Close")
	return nil
}

type fakePlanner struct{}

func (fakePlanner) Chat(ctx context.Context, a ultra.Agent, system string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
	return llm.Message{}, nil
}
func (fakePlanner) Route(ctx context.Context, request string, candidates []ultra.Agent) (string, error) {
	return ultra.Leader, nil
}
func (fakePlanner) Compact(ctx context.Context, a ultra.Agent) ([]llm.Message, error) {
	return a.History, nil
}

func TestUltraServeAuthAndShutdownOrder(t *testing.T) {
	t.Run("missing auth fails before opening store", func(t *testing.T) {
		dir := t.TempDir()
		openedStore := false
		deps := ultraDeps{
			ultraDir: func() (string, error) { return dir, nil },
			getwd:    func() (string, error) { return dir, nil },
			resolveAuth: func() (string, string, error) {
				return "", "", errors.New("missing opencode-go API key")
			},
			openStore: func(string) (ultraStoreCloser, *ultra.Store, error) {
				openedStore = true
				return nil, nil, nil
			},
		}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"serve", "--dir", dir}, strings.NewReader(""), &stdout, &stderr, deps)
		if code == 0 {
			t.Fatalf("expected non-zero exit when auth is missing")
		}
		if openedStore {
			t.Fatalf("store must not be opened when auth is missing")
		}
		if !strings.Contains(stderr.String(), "missing opencode-go API key") {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("closes engine before store and passes overrides and cwd", func(t *testing.T) {
		dir := t.TempDir()
		cwd := t.TempDir()
		var events []string
		var gotPolicy ultra.Policy
		var gotKey, gotBase, gotCwd string

		serveCtx, cancelServe := context.WithCancel(context.Background())
		defer cancelServe()

		deps := ultraDeps{
			ultraDir: func() (string, error) { return dir, nil },
			getwd:    func() (string, error) { return cwd, nil },
			resolveAuth: func() (string, string, error) {
				return "test-opencode-key", config.DefaultOpenCodeGoBaseURL, nil
			},
			loadPolicy: func(d string) (ultra.Policy, error) {
				return ultra.Policy{Effort: "medium"}, nil
			},
			openStore: func(d string) (ultraStoreCloser, *ultra.Store, error) {
				events = append(events, "store.Open")
				return &fakeStoreCloser{events: &events}, nil, nil
			},
			newPlanner: func(policy ultra.Policy, apiKey, baseURL string) ultra.Planner {
				gotPolicy = policy
				gotKey = apiKey
				gotBase = baseURL
				return fakePlanner{}
			},
			newEngine: func(store *ultra.Store, policy ultra.Policy, planner ultra.Planner, c string) (ultraEngineHandle, error) {
				events = append(events, "engine.New")
				gotCwd = c
				return &fakeEngineHandle{events: &events}, nil
			},
			serve: func(ctx context.Context, d string, call ultra.Call) error {
				events = append(events, "serve")
				cancelServe()
				return ctx.Err()
			},
		}

		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(
			serveCtx,
			[]string{"serve", "--dir", dir, "--cwd", cwd, "--leader", "opencode-go/claude-haiku-5-5", "--effort", "xhigh"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			deps,
		)
		if code != 0 {
			t.Fatalf("serve exit code = %d, stderr=%q", code, stderr.String())
		}
		if gotKey != "test-opencode-key" || gotBase != config.DefaultOpenCodeGoBaseURL || gotCwd != cwd {
			t.Fatalf("planner/engine args mismatch: key=%q base=%q cwd=%q", gotKey, gotBase, gotCwd)
		}
		if gotPolicy.Models["leader"] != "opencode-go/claude-haiku-5-5" || gotPolicy.Models["senior"] != ultra.DefaultModel || gotPolicy.Effort != "xhigh" {
			t.Fatalf("policy overrides mismatch: %+v", gotPolicy)
		}
		wantOrder := []string{"store.Open", "engine.New", "serve", "engine.Close", "store.Close"}
		if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
			t.Fatalf("lifecycle order = %v, want %v", events, wantOrder)
		}
	})
}

func TestUltraDirAndAuthResolution(t *testing.T) {
	customDir := filepath.Join(t.TempDir(), "custom-ultra")
	t.Setenv("EULER_ULTRA_DIR", customDir)
	gotDir, err := defaultUltraDir()
	if err != nil {
		t.Fatalf("defaultUltraDir error: %v", err)
	}
	if gotDir != customDir {
		t.Fatalf("defaultUltraDir = %q, want %q", gotDir, customDir)
	}

	authFile := filepath.Join(t.TempDir(), "auth.json")
	t.Setenv("EULER_AUTH_FILE", authFile)
	t.Setenv("OPENCODE_API_KEY", "")
	t.Setenv("OPENCODE_GO_BASE_URL", "")

	if _, _, err := resolveUltraOpenCodeAuth(); err == nil {
		t.Fatalf("expected error when no opencode-go auth is configured")
	}

	st, err := auth.NewStore(authFile)
	if err != nil {
		t.Fatalf("NewStore error: %v", err)
	}
	if err := st.SetAPIKey(auth.ProviderOpenCodeGo, "ocg-test-secret"); err != nil {
		t.Fatalf("SetAPIKey error: %v", err)
	}
	key, baseURL, err := resolveUltraOpenCodeAuth()
	if err != nil {
		t.Fatalf("resolveUltraOpenCodeAuth error: %v", err)
	}
	if key != "ocg-test-secret" || baseURL != config.DefaultOpenCodeGoBaseURL {
		t.Fatalf("got key=%q baseURL=%q", key, baseURL)
	}
}

func TestUltraReconcileCLI(t *testing.T) {
	t.Run("sends exact reconcile request without auto-start or retry", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running: true,
			snapshot: ultra.Snapshot{
				Project: "/work/repo",
				Agents: []ultra.Agent{
					{ID: "sen-1", Role: "senior", Status: "recovery"},
				},
			},
		}

		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(
			context.Background(),
			[]string{"reconcile", "job-dead1234", "--confirmed-stopped"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			rt.deps("/tmp/u", "/work/repo"),
		)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
		}
		if rt.spawnCalls != 0 {
			t.Fatalf("reconcile must not spawn daemon, got %d", rt.spawnCalls)
		}
		if len(rt.requests) != 1 {
			t.Fatalf("expected exactly 1 request, got %+v", rt.requests)
		}
		wantReq := ultra.Request{
			Op:   "reconcile",
			ID:   "job-dead1234",
			Text: "confirmed-stopped",
		}
		if rt.requests[0] != wantReq {
			t.Fatalf("request = %+v, want %+v", rt.requests[0], wantReq)
		}
		if !strings.Contains(stdout.String(), "job-dead1234") || !strings.Contains(stdout.String(), "recovery") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
	})

	t.Run("json output on success", func(t *testing.T) {
		rt := &fakeUltraRuntime{
			running: true,
			snapshot: ultra.Snapshot{
				Project: "/work/repo",
				Agents:  []ultra.Agent{{ID: "sen-1", Role: "senior", Status: "recovery"}},
			},
		}

		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(
			context.Background(),
			[]string{"reconcile", "job-abc", "--confirmed-stopped", "--json"},
			strings.NewReader(""),
			&stdout,
			&stderr,
			rt.deps("/tmp/u", "/work/repo"),
		)
		if code != 0 {
			t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
		}
		var snap ultra.Snapshot
		if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("decode json: %v\n%s", err, stdout.String())
		}
		if snap.Project != "/work/repo" || len(snap.Agents) != 1 || snap.Agents[0].Status != "recovery" {
			t.Fatalf("unexpected json snapshot: %+v", snap)
		}
	})

	t.Run("offline daemon fails without auto-start", func(t *testing.T) {
		rt := &fakeUltraRuntime{running: false}
		deps := rt.deps("/tmp/u", "/work/repo")
		deps.connect = func(string) ultra.Call {
			return func(ctx context.Context, req ultra.Request) (ultra.Snapshot, error) {
				return ultra.Snapshot{}, ultra.ErrOffline
			}
		}

		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"reconcile", "job-abc", "--confirmed-stopped"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if rt.spawnCalls != 0 {
			t.Fatalf("reconcile must not auto-start offline daemon")
		}
		if !strings.Contains(stderr.String(), "not running") {
			t.Fatalf("expected not-running error, got stderr=%q", stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		code = runUltraCLIWithDeps(context.Background(), []string{"reconcile", "job-abc", "--confirmed-stopped", "--json"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 1 {
			t.Fatalf("json offline exit code = %d, want 1", code)
		}
		var snap ultra.Snapshot
		if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
			t.Fatalf("decode offline json: %v\n%s", err, stdout.String())
		}
		if snap.Error == "" {
			t.Fatalf("expected error in offline json snapshot")
		}
	})

	t.Run("daemon error surfaces without retry", func(t *testing.T) {
		calls := 0
		rt := &fakeUltraRuntime{running: true}
		deps := rt.deps("/tmp/u", "/work/repo")
		deps.connect = func(string) ultra.Call {
			return func(ctx context.Context, req ultra.Request) (ultra.Snapshot, error) {
				calls++
				return ultra.Snapshot{}, errors.New("ultra reconcile: refusing to release job \"job-live\" because local process/group 4242 is still live")
			}
		}

		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"reconcile", "job-live", "--confirmed-stopped"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if calls != 1 {
			t.Fatalf("expected exactly 1 call with no silent retry, got %d", calls)
		}
		if !strings.Contains(stderr.String(), "still live") {
			t.Fatalf("expected live-process error in stderr, got %q", stderr.String())
		}
	})

	t.Run("missing confirmation exits 2 before contacting daemon", func(t *testing.T) {
		rt := &fakeUltraRuntime{running: true}
		var stdout, stderr bytes.Buffer
		code := runUltraCLIWithDeps(context.Background(), []string{"reconcile", "job-abc"}, strings.NewReader(""), &stdout, &stderr, rt.deps("/tmp/u", "/work/repo"))
		if code != 2 {
			t.Fatalf("exit code = %d, want 2", code)
		}
		if len(rt.requests) != 0 || rt.spawnCalls != 0 {
			t.Fatalf("malformed CLI must not contact or spawn daemon: reqs=%d spawns=%d", len(rt.requests), rt.spawnCalls)
		}
	})
}

func TestUltraResetCLI(t *testing.T) {
	for _, args := range [][]string{{"--reset"}, {"reset"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			ultraDir := t.TempDir()
			classicDir := t.TempDir()
			classicSession := filepath.Join(classicDir, "classic-session.json")
			if err := os.WriteFile(classicSession, []byte(`{"id":"keep"}`), 0o600); err != nil {
				t.Fatalf("write classic session: %v", err)
			}
			for _, name := range []string{"ultra.db", "daemon.sock", "daemon.lock", "daemon.log", "policies.json"} {
				if err := os.WriteFile(filepath.Join(ultraDir, name), []byte("data"), 0o600); err != nil {
					t.Fatalf("seed %s: %v", name, err)
				}
			}

			rt := &fakeUltraRuntime{running: true}
			var stdout, stderr bytes.Buffer
			code := runUltraCLIWithDeps(context.Background(), args, strings.NewReader(""), &stdout, &stderr, rt.deps(ultraDir, "/work/repo"))
			if code != 0 {
				t.Fatalf("exit code = %d, stderr=%q", code, stderr.String())
			}
			if rt.running {
				t.Fatalf("expected daemon to be stopped during reset")
			}
			if rt.spawnCalls != 0 {
				t.Fatalf("expected reset not to spawn daemon, got %d", rt.spawnCalls)
			}
			for _, removed := range []string{"ultra.db", "daemon.sock", "daemon.lock", "daemon.log"} {
				if _, err := os.Stat(filepath.Join(ultraDir, removed)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected %s to be removed, stat err=%v", removed, err)
				}
			}
			if _, err := os.Stat(filepath.Join(ultraDir, "policies.json")); err != nil {
				t.Fatalf("expected policies.json to be preserved, err=%v", err)
			}
			if _, err := os.Stat(classicSession); err != nil {
				t.Fatalf("expected classic Euler session to remain untouched, err=%v", err)
			}
		})
	}
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"

	"euler/internal/auth"
	"euler/internal/config"
	"euler/internal/llm"
	"euler/internal/ultra"
)

type ultraStartupFlags struct {
	leader string
	senior string
	junior string
	effort string
}

func (f ultraStartupFlags) hasAny() bool {
	return f.leader != "" || f.senior != "" || f.junior != "" || f.effort != ""
}

func (f ultraStartupFlags) cliArgs() []string {
	var args []string
	if f.leader != "" {
		args = append(args, "--leader", f.leader)
	}
	if f.senior != "" {
		args = append(args, "--senior", f.senior)
	}
	if f.junior != "" {
		args = append(args, "--junior", f.junior)
	}
	if f.effort != "" {
		args = append(args, "--effort", f.effort)
	}
	return args
}

func (f ultraStartupFlags) flagNames() []string {
	var names []string
	if f.leader != "" {
		names = append(names, "--leader")
	}
	if f.senior != "" {
		names = append(names, "--senior")
	}
	if f.junior != "" {
		names = append(names, "--junior")
	}
	if f.effort != "" {
		names = append(names, "--effort")
	}
	return names
}

type ultraCLIOptions struct {
	cmd        string
	startup    ultraStartupFlags
	prompt     string
	promptSet  bool
	readOnly   bool
	jsonOutput bool
	reset      bool

	agentID    string
	questionID string
	answerText string

	createName      string
	createParent    string
	createProject   string
	createExpertise string

	project string

	reconcileJobID            string
	reconcileConfirmedStopped bool

	serveDir string
	serveCwd string
}

type ultraStoreCloser interface {
	Close() error
}

type ultraEngineHandle interface {
	Handle(ctx context.Context, req ultra.Request) (ultra.Snapshot, error)
	Close() error
}

type ultraDaemonProcess interface {
	Wait() error
}

type ultraDeps struct {
	ultraDir     func() (string, error)
	getwd        func() (string, error)
	connect      func(dir string) ultra.Call
	runTUI       func(call ultra.Call) error
	spawnDaemon  func(dir, cwd string, startup ultraStartupFlags) (ultraDaemonProcess, func() string, error)
	resolveAuth  func() (apiKey, baseURL string, err error)
	loadPolicy   func(dir string) (ultra.Policy, error)
	openStore    func(dir string) (ultraStoreCloser, *ultra.Store, error)
	newPlanner   func(policy ultra.Policy, apiKey, baseURL string) ultra.Planner
	newEngine    func(store *ultra.Store, policy ultra.Policy, planner ultra.Planner, cwd string) (ultraEngineHandle, error)
	serve        func(ctx context.Context, dir string, call ultra.Call) error
	probeTimeout time.Duration
	callTimeout  time.Duration
	startTimeout time.Duration
	stopTimeout  time.Duration
	pollInterval time.Duration
}

func defaultUltraDeps() ultraDeps {
	return ultraDeps{
		ultraDir:    defaultUltraDir,
		getwd:       os.Getwd,
		connect:     ultra.Connect,
		runTUI:      ultra.RunTUI,
		spawnDaemon: spawnDetachedUltraDaemon,
		resolveAuth: resolveUltraOpenCodeAuth,
		loadPolicy:  ultra.LoadPolicy,
		openStore: func(dir string) (ultraStoreCloser, *ultra.Store, error) {
			st, err := ultra.OpenStore(dir)
			return st, st, err
		},
		newPlanner: ultra.NewPlanner,
		newEngine: func(store *ultra.Store, policy ultra.Policy, planner ultra.Planner, cwd string) (ultraEngineHandle, error) {
			return ultra.NewEngine(store, policy, planner, cwd)
		},
		serve:        ultra.Serve,
		probeTimeout: 1500 * time.Millisecond,
		callTimeout:  30 * time.Second,
		startTimeout: 8 * time.Second,
		stopTimeout:  5 * time.Second,
		pollInterval: 50 * time.Millisecond,
	}
}

func runUltraCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runUltraCLIWithDeps(context.Background(), args, stdin, stdout, stderr, defaultUltraDeps())
}

func runUltraCLIWithDeps(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps ultraDeps) int {
	opts, err := parseUltraCLI(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 2
	}

	if opts.cmd == "serve" {
		if err := runUltraServe(ctx, opts, stderr, deps); err != nil {
			fmt.Fprintf(stderr, "euler ultra: %v\n", err)
			return 1
		}
		return 0
	}

	dir, err := deps.ultraDir()
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}

	switch opts.cmd {
	case "status":
		return runUltraStatus(ctx, dir, opts, stdout, stderr, deps)
	case "stop":
		return runUltraStop(ctx, dir, stdout, stderr, deps)
	case "reset":
		return runUltraReset(ctx, dir, stdout, stderr, deps)
	case "restart":
		return runUltraRestart(ctx, dir, opts, stdout, stderr, deps)
	case "reconcile":
		return runUltraReconcile(ctx, dir, opts, stdout, stderr, deps)
	}

	if opts.reset {
		if err := resetUltraState(ctx, dir, deps); err != nil {
			fmt.Fprintf(stderr, "euler ultra: %v\n", err)
			return 1
		}
		if opts.cmd == "" && !opts.promptSet && !opts.startup.hasAny() {
			fmt.Fprintf(stdout, "Ultra state reset to an empty slate (%s).\n", dir)
			return 0
		}
	}

	cwd, err := deps.getwd()
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: resolve working directory: %v\n", err)
		return 1
	}

	call, initSnap, alreadyRunning, err := ensureUltraDaemon(ctx, dir, cwd, opts.startup, deps)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}
	if alreadyRunning && opts.startup.hasAny() {
		printAlreadyRunningFlagsNotice(stderr, opts.startup)
	}
	if clientVer := ultra.BuildFingerprint(); alreadyRunning && initSnap.DaemonVersion != "" && clientVer != "" && initSnap.DaemonVersion != clientVer {
		fmt.Fprintf(stderr, "euler ultra: warning: running daemon build %s (pid %d) differs from client build %s — run 'euler ultra restart' to update.\n",
			initSnap.DaemonVersion, initSnap.DaemonPID, clientVer)
	}

	if opts.cmd == "" {
		if err := deps.runTUI(call); err != nil {
			fmt.Fprintf(stderr, "euler ultra: TUI error: %v\n", err)
			return 1
		}
		return 0
	}

	req, err := buildUltraRequest(opts, cwd, stdin)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 2
	}

	callCtx, cancel := context.WithTimeout(ctx, deps.callTimeout)
	defer cancel()

	snap, err := call(callCtx, req)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		if err := writeJSON(stdout, snap); err != nil {
			fmt.Fprintf(stderr, "euler ultra: encode json: %v\n", err)
			return 1
		}
		if strings.TrimSpace(snap.Error) != "" {
			return 1
		}
		return 0
	}

	if strings.TrimSpace(snap.Error) != "" {
		fmt.Fprintf(stderr, "euler ultra: %s\n", snap.Error)
		return 1
	}

	printUltraActionResult(stdout, opts, req, snap)
	return 0
}

func parseUltraCLI(args []string, stderr io.Writer) (ultraCLIOptions, error) {
	if len(args) == 0 {
		return ultraCLIOptions{}, nil
	}

	if isUltraSubcommand(args[0]) {
		return parseUltraSubcommand(args[0], args[1:], ultraCLIOptions{}, stderr)
	}

	var opts ultraCLIOptions
	fs := flag.NewFlagSet("euler ultra", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerStartupFlags(fs, &opts.startup)
	fs.StringVar(&opts.prompt, "prompt", "", "Enqueue a prompt for the leader agent (use '-' for stdin)")
	fs.StringVar(&opts.prompt, "p", "", "Alias for --prompt")
	fs.BoolVar(&opts.readOnly, "readonly", false, "Mark enqueued prompt task as read-only")
	fs.BoolVar(&opts.jsonOutput, "json", false, "Emit machine-readable JSON output")
	fs.BoolVar(&opts.reset, "reset", false, "Stop daemon and reset Ultra state to an empty slate (preserves policies.json and classic Euler sessions)")
	fs.Usage = func() { printUltraUsage(stderr) }

	topValueFlags := map[string]bool{"leader": true, "senior": true, "junior": true, "effort": true, "prompt": true, "p": true}
	topBoolFlags := map[string]bool{"readonly": true, "json": true, "reset": true, "h": true, "help": true}

	parseArgs := args
	subCmd := ""
	var subArgs []string
	if topArgs, sub, rest, found := splitUltraTopLevelSubcommand(args, topValueFlags); found {
		parseArgs = topArgs
		subCmd = sub
		subArgs = rest
	}

	reordered := reorderFlags(parseArgs, topValueFlags, topBoolFlags)
	if err := fs.Parse(reordered); err != nil {
		return ultraCLIOptions{}, err
	}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "p" || f.Name == "prompt" {
			opts.promptSet = true
		}
	})

	if err := normalizeAndValidateStartupFlags(&opts.startup); err != nil {
		return ultraCLIOptions{}, err
	}

	if subCmd != "" {
		if opts.promptSet {
			return ultraCLIOptions{}, fmt.Errorf("cannot combine -p/--prompt with subcommand %q", subCmd)
		}
		return parseUltraSubcommand(subCmd, subArgs, opts, stderr)
	}

	pos := fs.Args()
	if len(pos) > 0 {
		if isUltraSubcommand(pos[0]) {
			if opts.promptSet {
				return ultraCLIOptions{}, fmt.Errorf("cannot combine -p/--prompt with subcommand %q", pos[0])
			}
			return parseUltraSubcommand(pos[0], pos[1:], opts, stderr)
		}
		return ultraCLIOptions{}, fmt.Errorf("unknown command %q (run 'euler ultra --help' for usage)", pos[0])
	}

	if opts.promptSet {
		opts.cmd = "prompt"
		opts.agentID = ultra.Leader
		if strings.TrimSpace(opts.prompt) == "" {
			return ultraCLIOptions{}, fmt.Errorf("prompt text cannot be empty")
		}
	}

	return opts, nil
}

func splitUltraTopLevelSubcommand(args []string, valueFlags map[string]bool) ([]string, string, []string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return nil, "", nil, false
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			trimmed := strings.TrimLeft(a, "-")
			if strings.ContainsRune(trimmed, '=') {
				continue
			}
			if valueFlags[trimmed] && i+1 < len(args) {
				i++
			}
			continue
		}
		if isUltraSubcommand(a) {
			return args[:i], a, args[i+1:], true
		}
		return nil, "", nil, false
	}
	return nil, "", nil, false
}

func isUltraSubcommand(arg string) bool {
	switch arg {
	case "help", "status", "stop", "reset", "restart", "prompt", "agent", "answer", "pause", "resume", "cancel", "create", "project", "gc", "reconcile", "serve":
		return true
	default:
		return false
	}
}

func parseUltraSubcommand(sub string, args []string, base ultraCLIOptions, stderr io.Writer) (ultraCLIOptions, error) {
	opts := base
	opts.cmd = sub

	switch sub {
	case "help":
		printUltraUsage(stderr)
		return ultraCLIOptions{}, flag.ErrHelp

	case "status":
		if opts.startup.hasAny() {
			return ultraCLIOptions{}, fmt.Errorf("startup flags (%s) cannot be used with status; run 'euler ultra restart %s' to apply them",
				strings.Join(opts.startup.flagNames(), ", "), strings.Join(opts.startup.cliArgs(), " "))
		}
		fs := flag.NewFlagSet("euler ultra status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON status")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra status [--json]")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Shows Ultra daemon runtime status, active project, agents, tasks, open questions, and leases.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		if err := fs.Parse(reorderFlags(args, nil, map[string]bool{"json": true, "h": true, "help": true})); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("status takes no positional arguments (got %q)", strings.Join(fs.Args(), " "))
		}
		return opts, nil

	case "stop":
		if opts.startup.hasAny() {
			return ultraCLIOptions{}, fmt.Errorf("startup flags (%s) cannot be used with stop; run 'euler ultra restart %s' to apply them",
				strings.Join(opts.startup.flagNames(), ", "), strings.Join(opts.startup.cliArgs(), " "))
		}
		fs := flag.NewFlagSet("euler ultra stop", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra stop")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Gracefully stops the local Ultra daemon.")
		}
		if err := fs.Parse(args); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("stop takes no positional arguments")
		}
		return opts, nil

	case "reset":
		if opts.startup.hasAny() {
			return ultraCLIOptions{}, fmt.Errorf("startup flags (%s) cannot be used with reset; run 'euler ultra --reset %s' to reset and start fresh",
				strings.Join(opts.startup.flagNames(), ", "), strings.Join(opts.startup.cliArgs(), " "))
		}
		fs := flag.NewFlagSet("euler ultra reset", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra reset  (or: euler ultra --reset)")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Stops the Ultra daemon and wipes Ultra state (ultra.db, socket, lock, log) to an empty slate.")
			fmt.Fprintln(stderr, "Preserves policies.json and never touches Classic Euler sessions.")
		}
		if err := fs.Parse(args); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("reset takes no positional arguments")
		}
		opts.reset = true
		return opts, nil

	case "restart":
		fs := flag.NewFlagSet("euler ultra restart", flag.ContinueOnError)
		fs.SetOutput(stderr)
		registerStartupFlags(fs, &opts.startup)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON status after restart")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra restart [--leader <model>] [--senior <model>] [--junior <model>] [--effort <level>] [--json]")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Restarts the local Ultra daemon and applies any startup model/effort overrides.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args,
			map[string]bool{"leader": true, "senior": true, "junior": true, "effort": true},
			map[string]bool{"json": true, "h": true, "help": true},
		)
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("restart takes no positional arguments")
		}
		if err := normalizeAndValidateStartupFlags(&opts.startup); err != nil {
			return ultraCLIOptions{}, err
		}
		return opts, nil

	case "prompt":
		fs := flag.NewFlagSet("euler ultra prompt", flag.ContinueOnError)
		fs.SetOutput(stderr)
		registerStartupFlags(fs, &opts.startup)
		fs.StringVar(&opts.agentID, "agent", ultra.Leader, "Target agent ID (default: leader)")
		fs.StringVar(&opts.prompt, "prompt", "", "Prompt text (use '-' for stdin)")
		fs.StringVar(&opts.prompt, "p", "", "Alias for --prompt")
		fs.BoolVar(&opts.readOnly, "readonly", opts.readOnly, "Mark task as read-only")
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra prompt [--agent <id>] [--readonly] [--json] <prompt...>")
			fmt.Fprintln(stderr, "       euler ultra -p <prompt>")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args,
			map[string]bool{"leader": true, "senior": true, "junior": true, "effort": true, "agent": true, "prompt": true, "p": true},
			map[string]bool{"readonly": true, "json": true, "h": true, "help": true},
		)
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if err := normalizeAndValidateStartupFlags(&opts.startup); err != nil {
			return ultraCLIOptions{}, err
		}
		if strings.TrimSpace(opts.prompt) == "" && fs.NArg() > 0 {
			opts.prompt = strings.Join(fs.Args(), " ")
		} else if strings.TrimSpace(opts.prompt) != "" && fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("unexpected extra arguments with --prompt")
		}
		if strings.TrimSpace(opts.prompt) == "" {
			return ultraCLIOptions{}, fmt.Errorf("prompt requires message text (or '-' for stdin)")
		}
		opts.agentID = strings.TrimSpace(opts.agentID)
		if opts.agentID == "" {
			opts.agentID = ultra.Leader
		}
		opts.promptSet = true
		return opts, nil

	case "agent":
		fs := flag.NewFlagSet("euler ultra agent", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.StringVar(&opts.prompt, "prompt", "", "Prompt text (use '-' for stdin)")
		fs.StringVar(&opts.prompt, "p", "", "Alias for --prompt")
		fs.BoolVar(&opts.readOnly, "readonly", opts.readOnly, "Mark task as read-only")
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra agent [--readonly] [--json] <agent-id> <prompt...>")
			fmt.Fprintln(stderr, "       euler ultra agent <agent-id> -p <prompt>")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Enqueues a direct prompt for a specific agent ID.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args,
			map[string]bool{"prompt": true, "p": true},
			map[string]bool{"readonly": true, "json": true, "h": true, "help": true},
		)
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		pos := fs.Args()
		if len(pos) < 1 {
			return ultraCLIOptions{}, fmt.Errorf("agent requires <agent-id> and <prompt>")
		}
		opts.agentID = strings.TrimSpace(pos[0])
		if opts.agentID == "" {
			return ultraCLIOptions{}, fmt.Errorf("agent ID cannot be empty")
		}
		if strings.TrimSpace(opts.prompt) == "" {
			if len(pos) < 2 {
				return ultraCLIOptions{}, fmt.Errorf("agent requires prompt text after %q (or '-' for stdin)", opts.agentID)
			}
			opts.prompt = strings.Join(pos[1:], " ")
		} else if len(pos) > 1 {
			return ultraCLIOptions{}, fmt.Errorf("unexpected extra arguments with --prompt")
		}
		opts.promptSet = true
		return opts, nil

	case "answer":
		fs := flag.NewFlagSet("euler ultra answer", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra answer [--json] <question-id> <answer...>")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Answers an open question (use '-' to read the answer from stdin).")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args, nil, map[string]bool{"json": true, "h": true, "help": true})
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		pos := fs.Args()
		if len(pos) < 2 {
			return ultraCLIOptions{}, fmt.Errorf("answer requires <question-id> and <answer>")
		}
		opts.questionID = strings.TrimSpace(pos[0])
		opts.answerText = strings.Join(pos[1:], " ")
		if opts.questionID == "" || strings.TrimSpace(opts.answerText) == "" {
			return ultraCLIOptions{}, fmt.Errorf("answer requires non-empty <question-id> and <answer>")
		}
		return opts, nil

	case "pause", "resume", "cancel":
		fs := flag.NewFlagSet("euler ultra "+sub, flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintf(stderr, "Usage: euler ultra %s [--json] <agent-id>\n", sub)
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args, nil, map[string]bool{"json": true, "h": true, "help": true})
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
			return ultraCLIOptions{}, fmt.Errorf("%s requires exactly one <agent-id>", sub)
		}
		opts.agentID = strings.TrimSpace(fs.Arg(0))
		return opts, nil

	case "create":
		fs := flag.NewFlagSet("euler ultra create", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.StringVar(&opts.createName, "name", "", "Agent display name")
		fs.StringVar(&opts.createParent, "parent", "", "Parent senior agent ID (omit to create a senior; set to create a junior)")
		fs.StringVar(&opts.createProject, "project", "", "Optional project policy name or absolute path")
		fs.StringVar(&opts.createExpertise, "expertise", "", "Agent expertise / specialization description")
		fs.StringVar(&opts.createExpertise, "text", "", "Alias for --expertise")
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra create [--parent <senior-id>] [--project <name|path>] [--json] <name> [expertise...]")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Creates a named senior agent (when --parent is omitted) or junior agent under a senior.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args,
			map[string]bool{"name": true, "parent": true, "project": true, "expertise": true, "text": true},
			map[string]bool{"json": true, "h": true, "help": true},
		)
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		pos := fs.Args()
		if strings.TrimSpace(opts.createName) == "" {
			if len(pos) < 1 {
				return ultraCLIOptions{}, fmt.Errorf("create requires a <name>")
			}
			opts.createName = strings.TrimSpace(pos[0])
			pos = pos[1:]
		}
		if strings.TrimSpace(opts.createExpertise) == "" && len(pos) > 0 {
			opts.createExpertise = strings.Join(pos, " ")
		} else if strings.TrimSpace(opts.createExpertise) != "" && len(pos) > 0 {
			return ultraCLIOptions{}, fmt.Errorf("unexpected extra positional arguments with --expertise")
		}
		opts.createName = strings.TrimSpace(opts.createName)
		opts.createParent = strings.TrimSpace(opts.createParent)
		opts.createProject = strings.TrimSpace(opts.createProject)
		opts.createExpertise = strings.TrimSpace(opts.createExpertise)
		if opts.createName == "" {
			return ultraCLIOptions{}, fmt.Errorf("create requires a non-empty <name>")
		}
		return opts, nil

	case "project":
		fs := flag.NewFlagSet("euler ultra project", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra project [--json] <policy-name|path>")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Switches the active project by policy name or directory path.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args, nil, map[string]bool{"json": true, "h": true, "help": true})
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
			return ultraCLIOptions{}, fmt.Errorf("project requires a policy name or path")
		}
		opts.project = strings.TrimSpace(fs.Arg(0))
		return opts, nil

	case "gc":
		fs := flag.NewFlagSet("euler ultra gc", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra gc [--json]")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Triggers session eviction / garbage collection on the Ultra daemon.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args, nil, map[string]bool{"json": true, "h": true, "help": true})
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("gc takes no positional arguments")
		}
		return opts, nil

	case "reconcile":
		if opts.startup.hasAny() {
			return ultraCLIOptions{}, fmt.Errorf("startup flags (%s) cannot be used with reconcile; run 'euler ultra restart %s' to apply them",
				strings.Join(opts.startup.flagNames(), ", "), strings.Join(opts.startup.cliArgs(), " "))
		}
		if opts.readOnly {
			return ultraCLIOptions{}, errors.New("--readonly cannot be used with reconcile")
		}
		fs := flag.NewFlagSet("euler ultra reconcile", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&opts.reconcileConfirmedStopped, "confirmed-stopped", false, "Confirm that the quarantined job is confirmed stopped")
		fs.BoolVar(&opts.jsonOutput, "json", opts.jsonOutput, "Emit machine-readable JSON output")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra reconcile <job-id> --confirmed-stopped [--json]")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Operator-only command to release stale quarantined recovery leases by exact job ID.")
			fmt.Fprintln(stderr, "Refuses release while the local PID/process group is still live and keeps affected")
			fmt.Fprintln(stderr, "agents in recovery until explicit resume.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args, nil, map[string]bool{"confirmed-stopped": true, "json": true, "h": true, "help": true})
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() != 1 {
			return ultraCLIOptions{}, errors.New("reconcile requires exactly one <job-id> and --confirmed-stopped")
		}
		jobID := fs.Arg(0)
		if err := validateUltraReconcileJobID(jobID); err != nil {
			return ultraCLIOptions{}, err
		}
		if !opts.reconcileConfirmedStopped {
			return ultraCLIOptions{}, errors.New("reconcile requires explicit --confirmed-stopped confirmation")
		}
		opts.reconcileJobID = jobID
		return opts, nil

	case "serve":
		fs := flag.NewFlagSet("euler ultra serve", flag.ContinueOnError)
		fs.SetOutput(stderr)
		registerStartupFlags(fs, &opts.startup)
		fs.StringVar(&opts.serveDir, "dir", "", "Ultra state directory override")
		fs.StringVar(&opts.serveCwd, "cwd", "", "Initial working directory for the engine")
		fs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler ultra serve [internal flags]")
			fs.PrintDefaults()
		}
		reordered := reorderFlags(args,
			map[string]bool{"leader": true, "senior": true, "junior": true, "effort": true, "dir": true, "cwd": true},
			map[string]bool{"h": true, "help": true},
		)
		if err := fs.Parse(reordered); err != nil {
			return ultraCLIOptions{}, err
		}
		if fs.NArg() > 0 {
			return ultraCLIOptions{}, fmt.Errorf("serve takes no positional arguments")
		}
		if err := normalizeAndValidateStartupFlags(&opts.startup); err != nil {
			return ultraCLIOptions{}, err
		}
		opts.serveDir = strings.TrimSpace(opts.serveDir)
		opts.serveCwd = strings.TrimSpace(opts.serveCwd)
		return opts, nil
	}

	return ultraCLIOptions{}, fmt.Errorf("unknown command %q", sub)
}

func registerStartupFlags(fs *flag.FlagSet, dst *ultraStartupFlags) {
	fs.StringVar(&dst.leader, "leader", dst.leader, "Leader model override on daemon startup (default: "+ultra.DefaultModel+")")
	fs.StringVar(&dst.senior, "senior", dst.senior, "Senior model override on daemon startup (default: "+ultra.DefaultModel+")")
	fs.StringVar(&dst.junior, "junior", dst.junior, "Junior model override on daemon startup (default: "+ultra.DefaultModel+")")
	fs.StringVar(&dst.effort, "effort", dst.effort, "Thinking effort override on daemon startup: off, low, medium, high, xhigh, max (default: high)")
}

func normalizeAndValidateStartupFlags(f *ultraStartupFlags) error {
	f.leader = strings.TrimSpace(f.leader)
	f.senior = strings.TrimSpace(f.senior)
	f.junior = strings.TrimSpace(f.junior)
	f.effort = strings.TrimSpace(f.effort)
	if f.effort != "" {
		norm, err := validateUltraEffort(f.effort)
		if err != nil {
			return err
		}
		f.effort = norm
	}
	return nil
}

func validateUltraEffort(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "none":
		return "off", nil
	case "low":
		return "low", nil
	case "medium":
		return "medium", nil
	case "high":
		return "high", nil
	case "xhigh":
		return "xhigh", nil
	case "max":
		return "max", nil
	default:
		return "", fmt.Errorf("invalid --effort %q (expected one of: off, low, medium, high, xhigh, max)", raw)
	}
}

// reorderFlags moves flags ahead of positional arguments so Go's flag.FlagSet
// accepts flags placed before or after positional arguments (respecting '--').
func reorderFlags(args []string, valueFlags, boolFlags map[string]bool) []string {
	var flagsOut []string
	var posOut []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posOut = append(posOut, args[i:]...)
			break
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			trimmed := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(trimmed, '='); eq >= 0 {
				flagsOut = append(flagsOut, a)
				continue
			}
			if valueFlags[trimmed] && i+1 < len(args) {
				flagsOut = append(flagsOut, a, args[i+1])
				i++
				continue
			}
			if boolFlags[trimmed] {
				flagsOut = append(flagsOut, a)
				continue
			}
			// Pass unrecognized flags through so flag.FlagSet reports the error.
			flagsOut = append(flagsOut, a)
			continue
		}
		posOut = append(posOut, a)
	}
	return append(flagsOut, posOut...)
}

func printUltraUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: euler ultra [startup flags] | euler ultra <command> [args]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Interactive TUI (auto-starts local daemon if not running):")
	fmt.Fprintln(w, "  euler ultra")
	fmt.Fprintln(w, "  euler ultra --leader opencode-go/deepseek-v4.1-flash --effort high")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Headless prompt:")
	fmt.Fprintln(w, "  euler ultra -p \"implement feature X\"")
	fmt.Fprintln(w, "  euler ultra --readonly -p \"audit repository\"")
	fmt.Fprintln(w, "  echo \"summarize status\" | euler ultra -p -")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  status [--json]                     Show daemon status, agents, tasks, questions, and leases")
	fmt.Fprintln(w, "  stop                                Stop the local Ultra daemon gracefully")
	fmt.Fprintln(w, "  reset / --reset                     Stop daemon and wipe Ultra state to an empty slate (keeps policies.json & classic sessions)")
	fmt.Fprintln(w, "  restart [startup flags] [--json]    Restart daemon and apply startup model/effort overrides")
	fmt.Fprintln(w, "  prompt [--agent <id>] <text...>     Enqueue prompt for leader (or --agent)")
	fmt.Fprintln(w, "  agent [--readonly] <id> <text...>   Send direct prompt to a specific agent")
	fmt.Fprintln(w, "  answer <question-id> <answer...>    Answer an open agent question")
	fmt.Fprintln(w, "  pause <agent-id>                    Pause an agent")
	fmt.Fprintln(w, "  resume <agent-id>                   Resume a paused agent")
	fmt.Fprintln(w, "  cancel <agent-id>                   Cancel an agent's active work")
	fmt.Fprintln(w, "  create [--parent <id>] [--project <p>] <name> [expertise...]")
	fmt.Fprintln(w, "                                      Create a senior (no --parent) or junior agent")
	fmt.Fprintln(w, "  project <policy-name|path>          Switch active project")
	fmt.Fprintln(w, "  gc                                  Run session garbage collection / eviction")
	fmt.Fprintln(w, "  reconcile <job-id> --confirmed-stopped")
	fmt.Fprintln(w, "                                      Release stale quarantined recovery leases for a stopped job")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Startup flags (override policies.json on daemon startup only):")
	fmt.Fprintln(w, "  --leader <model>    Leader model (default: "+ultra.DefaultModel+")")
	fmt.Fprintln(w, "  --senior <model>    Senior model (default: "+ultra.DefaultModel+")")
	fmt.Fprintln(w, "  --junior <model>    Junior model (default: "+ultra.DefaultModel+")")
	fmt.Fprintln(w, "  --effort <level>    Thinking effort: off, low, medium, high, xhigh, max (default: high)")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Note: Startup flags only take effect when starting a new daemon. If the daemon is")
	fmt.Fprintln(w, "already running, use 'euler ultra restart [flags]' to apply new overrides, and")
	fmt.Fprintln(w, "'euler ultra status' to inspect active runtime models.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Environment:")
	fmt.Fprintln(w, "  EULER_ULTRA_DIR     Override Ultra data directory (default: ~/.euler/ultra)")
	fmt.Fprintln(w, "  OPENCODE_API_KEY    OpenCode Go API key (or authenticate via 'euler' /login opencode-go)")
}

func printAlreadyRunningFlagsNotice(stderr io.Writer, flags ultraStartupFlags) {
	flagList := strings.Join(flags.flagNames(), ", ")
	restartCmd := "euler ultra restart " + strings.Join(flags.cliArgs(), " ")
	fmt.Fprintf(stderr, "euler ultra: daemon is already running; startup flags (%s) only apply when starting the daemon.\n", flagList)
	fmt.Fprintf(stderr, "euler ultra: run %q to apply them, or 'euler ultra status' to inspect active models.\n", restartCmd)
}

func defaultUltraDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_ULTRA_DIR")); custom != "" {
		return filepath.Abs(custom)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "ultra"), nil
}

func resolveUltraOpenCodeAuth() (string, string, error) {
	authPath := strings.TrimSpace(os.Getenv("EULER_AUTH_FILE"))
	authStore, err := auth.NewStore(authPath)
	if err != nil {
		return "", "", fmt.Errorf("init auth store: %w", err)
	}
	apiKey, _ := authStore.ResolveAPIKey(auth.ProviderOpenCodeGo, "OPENCODE_API_KEY")
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", "", errors.New("missing opencode-go API key: authenticate with 'euler' (/login opencode-go) or set OPENCODE_API_KEY")
	}
	baseURL := strings.TrimSpace(os.Getenv("OPENCODE_GO_BASE_URL"))
	if baseURL == "" {
		baseURL = config.DefaultOpenCodeGoBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	return apiKey, baseURL, nil
}

func applyUltraPolicyOverrides(policy ultra.Policy, flags ultraStartupFlags) ultra.Policy {
	models := make(map[string]string, len(policy.Models)+3)
	for k, v := range policy.Models {
		role := strings.ToLower(strings.TrimSpace(k))
		if role != "" && strings.TrimSpace(v) != "" {
			models[role] = strings.TrimSpace(v)
		}
	}
	for _, role := range []string{"leader", "senior", "junior"} {
		if models[role] == "" {
			models[role] = ultra.DefaultModel
		}
	}
	if flags.leader != "" {
		models["leader"] = flags.leader
	}
	if flags.senior != "" {
		models["senior"] = flags.senior
	}
	if flags.junior != "" {
		models["junior"] = flags.junior
	}
	policy.Models = models

	switch {
	case flags.effort != "":
		policy.Effort = llm.NormalizeEffort(flags.effort)
	case strings.TrimSpace(policy.Effort) == "":
		policy.Effort = "high"
	default:
		policy.Effort = llm.NormalizeEffort(policy.Effort)
	}
	return policy
}

func runUltraServe(ctx context.Context, opts ultraCLIOptions, stderr io.Writer, deps ultraDeps) error {
	dir := opts.serveDir
	if dir == "" {
		var err error
		dir, err = deps.ultraDir()
		if err != nil {
			return err
		}
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create ultra directory %s: %w", dir, err)
	}

	cwd := opts.serveCwd
	if cwd == "" {
		var err error
		cwd, err = deps.getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}

	apiKey, baseURL, err := deps.resolveAuth()
	if err != nil {
		return err
	}

	policy, err := deps.loadPolicy(dir)
	if err != nil {
		return fmt.Errorf("load policy: %w", err)
	}
	policy = applyUltraPolicyOverrides(policy, opts.startup)

	storeCloser, store, err := deps.openStore(dir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if cerr := storeCloser.Close(); cerr != nil {
			fmt.Fprintf(stderr, "euler ultra: close store: %v\n", cerr)
		}
	}()

	planner := deps.newPlanner(policy, apiKey, baseURL)
	engine, err := deps.newEngine(store, policy, planner, cwd)
	if err != nil {
		return fmt.Errorf("init engine: %w", err)
	}
	defer func() {
		if cerr := engine.Close(); cerr != nil {
			fmt.Fprintf(stderr, "euler ultra: close engine: %v\n", cerr)
		}
	}()

	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := deps.serve(sigCtx, dir, engine.Handle); err != nil {
		if sigCtx.Err() != nil && errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}
	return nil
}

func probeUltraDaemon(ctx context.Context, call ultra.Call, timeout time.Duration) (ultra.Snapshot, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return call(probeCtx, ultra.Request{Op: "status"})
}

func ensureUltraDaemon(ctx context.Context, dir, cwd string, startup ultraStartupFlags, deps ultraDeps) (ultra.Call, ultra.Snapshot, bool, error) {
	call := deps.connect(dir)
	if snap, err := probeUltraDaemon(ctx, call, deps.probeTimeout); err == nil {
		return call, snap, true, nil
	}

	snap, err := startUltraDaemonAndWait(ctx, dir, cwd, startup, call, deps)
	if err != nil {
		return nil, ultra.Snapshot{}, false, err
	}
	return call, snap, false, nil
}

func startUltraDaemonAndWait(ctx context.Context, dir, cwd string, startup ultraStartupFlags, call ultra.Call, deps ultraDeps) (ultra.Snapshot, error) {
	proc, readStartupLog, err := deps.spawnDaemon(dir, cwd, startup)
	if err != nil {
		return ultra.Snapshot{}, fmt.Errorf("start ultra daemon: %w", err)
	}

	done := make(chan error, 1)
	if proc != nil {
		go func() {
			done <- proc.Wait()
		}()
	}

	deadline := time.NewTimer(deps.startTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(deps.pollInterval)
	defer ticker.Stop()

	var lastErr error
	for {
		if snap, err := probeUltraDaemon(ctx, call, deps.probeTimeout); err == nil {
			return snap, nil
		} else {
			lastErr = err
		}

		select {
		case waitErr := <-done:
			// Re-probe once in case another concurrent launcher won the daemon lock.
			if snap, err := probeUltraDaemon(ctx, call, deps.probeTimeout); err == nil {
				return snap, nil
			}
			msg := ""
			if readStartupLog != nil {
				msg = strings.TrimSpace(readStartupLog())
			}
			if msg != "" {
				return ultra.Snapshot{}, fmt.Errorf("%s", msg)
			}
			if waitErr != nil {
				return ultra.Snapshot{}, fmt.Errorf("ultra daemon exited during startup: %w", waitErr)
			}
			return ultra.Snapshot{}, errors.New("ultra daemon exited before becoming ready")
		case <-ctx.Done():
			return ultra.Snapshot{}, ctx.Err()
		case <-deadline.C:
			msg := ""
			if readStartupLog != nil {
				msg = strings.TrimSpace(readStartupLog())
			}
			if msg != "" {
				return ultra.Snapshot{}, fmt.Errorf("timed out waiting for ultra daemon: %s", msg)
			}
			return ultra.Snapshot{}, fmt.Errorf("timed out waiting for ultra daemon: %v", lastErr)
		case <-ticker.C:
		}
	}
}

func spawnDetachedUltraDaemon(dir, cwd string, startup ultraStartupFlags) (ultraDaemonProcess, func() string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create ultra directory %s: %w", dir, err)
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}

	logPath := filepath.Join(dir, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open daemon log %s: %w", logPath, err)
	}
	var startOffset int64
	if info, statErr := logFile.Stat(); statErr == nil {
		startOffset = info.Size()
	}

	args := []string{"ultra", "serve", "--dir", dir}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	args = append(args, startup.cliArgs()...)

	cmd := exec.Command(exe, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = os.Environ()
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}

	startErr := cmd.Start()
	_ = logFile.Close()
	if startErr != nil {
		return nil, nil, startErr
	}

	readLog := func() string {
		f, err := os.Open(logPath)
		if err != nil {
			return ""
		}
		defer f.Close()
		if startOffset > 0 {
			_, _ = f.Seek(startOffset, io.SeekStart)
		}
		data, err := io.ReadAll(io.LimitReader(f, 16*1024))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}

	return cmd, readLog, nil
}

func stopUltraDaemon(ctx context.Context, call ultra.Call, deps ultraDeps) (bool, error) {
	if _, err := probeUltraDaemon(ctx, call, deps.probeTimeout); err != nil {
		return false, nil
	}

	stopCtx, cancel := context.WithTimeout(ctx, deps.stopTimeout)
	_, _ = call(stopCtx, ultra.Request{Op: "stop"})
	cancel()

	deadline := time.NewTimer(deps.stopTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(deps.pollInterval)
	defer ticker.Stop()

	for {
		if _, err := probeUltraDaemon(ctx, call, deps.probeTimeout); err != nil {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-deadline.C:
			return true, errors.New("timed out waiting for ultra daemon to stop")
		case <-ticker.C:
		}
	}
}

func runUltraStatus(ctx context.Context, dir string, opts ultraCLIOptions, stdout, stderr io.Writer, deps ultraDeps) int {
	call := deps.connect(dir)
	snap, err := probeUltraDaemon(ctx, call, deps.probeTimeout)
	if err != nil {
		if opts.jsonOutput {
			_ = writeJSON(stdout, ultra.Snapshot{Error: "ultra daemon is not running"})
			return 1
		}
		fmt.Fprintf(stdout, "Ultra daemon: stopped\nData dir:     %s\n", dir)
		fmt.Fprintln(stdout, "Run 'euler ultra' to start the daemon and attach the TUI.")
		return 1
	}

	if opts.jsonOutput {
		if err := writeJSON(stdout, snap); err != nil {
			fmt.Fprintf(stderr, "euler ultra: encode json: %v\n", err)
			return 1
		}
		if strings.TrimSpace(snap.Error) != "" {
			return 1
		}
		return 0
	}

	printUltraStatus(stdout, dir, snap)
	if strings.TrimSpace(snap.Error) != "" {
		return 1
	}
	return 0
}

func runUltraStop(ctx context.Context, dir string, stdout, stderr io.Writer, deps ultraDeps) int {
	call := deps.connect(dir)
	stopped, err := stopUltraDaemon(ctx, call, deps)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}
	if !stopped {
		fmt.Fprintln(stdout, "Ultra daemon is not running.")
		return 0
	}
	fmt.Fprintln(stdout, "Ultra daemon stopped.")
	return 0
}

func resetUltraState(ctx context.Context, dir string, deps ultraDeps) error {
	call := deps.connect(dir)
	if _, err := stopUltraDaemon(ctx, call, deps); err != nil {
		return fmt.Errorf("stop daemon before reset: %w", err)
	}
	for _, name := range []string{"ultra.db", "daemon.sock", "daemon.lock", "daemon.log"} {
		target := filepath.Join(dir, name)
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", target, err)
		}
	}
	return nil
}

func runUltraReset(ctx context.Context, dir string, stdout, stderr io.Writer, deps ultraDeps) int {
	if err := resetUltraState(ctx, dir, deps); err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Ultra state reset to an empty slate (%s).\n", dir)
	return 0
}

func runUltraRestart(ctx context.Context, dir string, opts ultraCLIOptions, stdout, stderr io.Writer, deps ultraDeps) int {
	cwd, err := deps.getwd()
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: resolve working directory: %v\n", err)
		return 1
	}

	call := deps.connect(dir)
	if _, err := stopUltraDaemon(ctx, call, deps); err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}

	snap, err := startUltraDaemonAndWait(ctx, dir, cwd, opts.startup, call, deps)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		if err := writeJSON(stdout, snap); err != nil {
			fmt.Fprintf(stderr, "euler ultra: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(stdout, "Ultra daemon restarted (dir: %s", dir)
	if snap.Project != "" {
		fmt.Fprintf(stdout, ", project: %s", snap.Project)
	}
	fmt.Fprintln(stdout, ").")
	return 0
}

func validateUltraReconcileJobID(raw string) error {
	if raw == "" {
		return errors.New("reconcile requires an exact <job-id>")
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("reconcile job ID %q must not have leading or trailing whitespace", raw)
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("reconcile job ID %q contains invalid whitespace or control characters", raw)
		}
	}
	return nil
}

func runUltraReconcile(ctx context.Context, dir string, opts ultraCLIOptions, stdout, stderr io.Writer, deps ultraDeps) int {
	req, err := buildUltraRequest(opts, "", nil)
	if err != nil {
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 2
	}

	call := deps.connect(dir)
	callCtx, cancel := context.WithTimeout(ctx, deps.callTimeout)
	defer cancel()

	snap, err := call(callCtx, req)
	if err != nil {
		if opts.jsonOutput {
			msg := err.Error()
			if errors.Is(err, ultra.ErrOffline) {
				msg = "ultra daemon is not running"
			}
			_ = writeJSON(stdout, ultra.Snapshot{Error: msg})
			return 1
		}
		if errors.Is(err, ultra.ErrOffline) {
			fmt.Fprintln(stderr, "euler ultra: ultra daemon is not running (run 'euler ultra status' to verify)")
			return 1
		}
		fmt.Fprintf(stderr, "euler ultra: %v\n", err)
		return 1
	}

	if opts.jsonOutput {
		if err := writeJSON(stdout, snap); err != nil {
			fmt.Fprintf(stderr, "euler ultra: encode json: %v\n", err)
			return 1
		}
		if strings.TrimSpace(snap.Error) != "" {
			return 1
		}
		return 0
	}

	if strings.TrimSpace(snap.Error) != "" {
		fmt.Fprintf(stderr, "euler ultra: %s\n", snap.Error)
		return 1
	}

	printUltraActionResult(stdout, opts, req, snap)
	return 0
}

func buildUltraRequest(opts ultraCLIOptions, cwd string, stdin io.Reader) (ultra.Request, error) {
	switch opts.cmd {
	case "prompt", "agent":
		text, err := resolveTextOrStdin(opts.prompt, stdin)
		if err != nil {
			return ultra.Request{}, err
		}
		agentID := opts.agentID
		if agentID == "" {
			agentID = ultra.Leader
		}
		return ultra.Request{
			Op:       "prompt",
			AgentID:  agentID,
			Text:     text,
			ReadOnly: opts.readOnly,
		}, nil

	case "answer":
		text, err := resolveTextOrStdin(opts.answerText, stdin)
		if err != nil {
			return ultra.Request{}, err
		}
		return ultra.Request{
			Op:   "answer",
			ID:   opts.questionID,
			Text: text,
		}, nil

	case "pause", "resume", "cancel":
		return ultra.Request{
			Op:      opts.cmd,
			AgentID: opts.agentID,
		}, nil

	case "create":
		proj := resolveProjectArg(opts.createProject, cwd)
		return ultra.Request{
			Op:      "create",
			Name:    opts.createName,
			Parent:  opts.createParent,
			Text:    opts.createExpertise,
			Project: proj,
		}, nil

	case "project":
		return ultra.Request{
			Op:      "project",
			Project: resolveProjectArg(opts.project, cwd),
		}, nil

	case "gc":
		return ultra.Request{Op: "gc"}, nil

	case "reconcile":
		if err := validateUltraReconcileJobID(opts.reconcileJobID); err != nil {
			return ultra.Request{}, err
		}
		if !opts.reconcileConfirmedStopped {
			return ultra.Request{}, errors.New("reconcile requires explicit --confirmed-stopped confirmation")
		}
		return ultra.Request{
			Op:   "reconcile",
			ID:   opts.reconcileJobID,
			Text: "confirmed-stopped",
		}, nil

	default:
		return ultra.Request{}, fmt.Errorf("unsupported command %q", opts.cmd)
	}
}

func resolveTextOrStdin(raw string, stdin io.Reader) (string, error) {
	if strings.TrimSpace(raw) == "-" {
		if stdin == nil {
			return "", errors.New("stdin is not available")
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			return "", errors.New("stdin input is empty")
		}
		return text, nil
	}
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", errors.New("text cannot be empty")
	}
	return text, nil
}

// resolveProjectArg converts path-like arguments ('.', '..', './...', '../...',
// absolute paths, or paths containing a separator) to clean absolute paths while
// leaving bare policy project names untouched.
func resolveProjectArg(raw, cwd string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if filepath.IsAbs(s) {
		return filepath.Clean(s)
	}
	if s == "." || s == ".." || strings.ContainsRune(s, filepath.Separator) || strings.ContainsRune(s, '/') {
		if cwd != "" {
			return filepath.Clean(filepath.Join(cwd, s))
		}
		if abs, err := filepath.Abs(s); err == nil {
			return abs
		}
	}
	return s
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printUltraStatus(w io.Writer, dir string, snap ultra.Snapshot) {
	fmt.Fprintf(w, "Ultra daemon: running\n")
	if snap.DaemonVersion != "" {
		verLine := snap.DaemonVersion
		if snap.DaemonPID > 0 {
			verLine += fmt.Sprintf(" (pid %d)", snap.DaemonPID)
		}
		if clientVer := ultra.BuildFingerprint(); clientVer != "" && clientVer != snap.DaemonVersion {
			verLine += fmt.Sprintf("  [OUTDATED vs client %s — run 'euler ultra restart']", clientVer)
		}
		fmt.Fprintf(w, "Daemon build: %s\n", verLine)
	}
	fmt.Fprintf(w, "Data dir:     %s\n", dir)
	if snap.Project != "" {
		fmt.Fprintf(w, "Project:      %s\n", snap.Project)
	}
	if snap.Error != "" {
		fmt.Fprintf(w, "Error:        %s\n", snap.Error)
	}

	agents := append([]ultra.Agent(nil), snap.Agents...)
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].ID == ultra.Leader {
			return true
		}
		if agents[j].ID == ultra.Leader {
			return false
		}
		return agents[i].ID < agents[j].ID
	})

	fmt.Fprintf(w, "\nAgents (%d):\n", len(agents))
	if len(agents) == 0 {
		fmt.Fprintln(w, "  (none)")
	}
	for _, a := range agents {
		label := a.ID
		if a.Name != "" && a.Name != a.ID {
			label = fmt.Sprintf("%s (%s)", a.ID, a.Name)
		}
		line := fmt.Sprintf("  %-20s role=%-6s status=%-16s", label, a.Role, a.Status)
		if a.Model != "" {
			line += " model=" + a.Model
		}
		if a.TaskID != "" {
			line += " task=" + a.TaskID
		}
		if a.Path != "" {
			line += " path=" + a.Path
		}
		if a.Host != "" {
			line += " host=" + a.Host
		}
		fmt.Fprintln(w, line)
		if a.Summary != "" {
			fmt.Fprintf(w, "    summary: %s\n", a.Summary)
		}
	}

	if len(snap.Tasks) > 0 {
		fmt.Fprintf(w, "\nTasks (%d):\n", len(snap.Tasks))
		for _, t := range snap.Tasks {
			ro := ""
			if t.ReadOnly {
				ro = " [readonly]"
			}
			fmt.Fprintf(w, "  %-16s status=%-12s owner=%-12s %s%s\n", t.ID, t.Status, t.Owner, t.Title, ro)
		}
	}

	if len(snap.Questions) > 0 {
		fmt.Fprintf(w, "\nOpen Questions (%d):\n", len(snap.Questions))
		for _, q := range snap.Questions {
			fmt.Fprintf(w, "  %-16s agent=%-12s %s\n", q.ID, q.AgentID, q.Text)
			if len(q.Options) > 0 {
				fmt.Fprintf(w, "    options: %s\n", strings.Join(q.Options, " | "))
			}
		}
	}

	if len(snap.Leases) > 0 {
		fmt.Fprintf(w, "\nLeases (%d):\n", len(snap.Leases))
		for _, l := range snap.Leases {
			fmt.Fprintf(w, "  owner=%-12s status=%-10s path=%s", l.Owner, l.Status, l.Path)
			if l.Host != "" {
				fmt.Fprintf(w, " host=%s", l.Host)
			}
			if l.PID > 0 {
				fmt.Fprintf(w, " pid=%d", l.PID)
			}
			if l.Job != "" {
				fmt.Fprintf(w, " job=%s", l.Job)
			}
			fmt.Fprintln(w)
		}
	}
}

func printUltraActionResult(w io.Writer, opts ultraCLIOptions, req ultra.Request, snap ultra.Snapshot) {
	switch req.Op {
	case "prompt":
		ro := ""
		if req.ReadOnly {
			ro = " [readonly]"
		}
		fmt.Fprintf(w, "Enqueued prompt for %s%s.\n", req.AgentID, ro)
	case "answer":
		fmt.Fprintf(w, "Answered question %s.\n", req.ID)
	case "pause":
		fmt.Fprintf(w, "Paused agent %s.\n", req.AgentID)
	case "resume":
		fmt.Fprintf(w, "Resumed agent %s.\n", req.AgentID)
	case "cancel":
		fmt.Fprintf(w, "Cancelled agent %s.\n", req.AgentID)
	case "create":
		role := "senior"
		if req.Parent != "" {
			role = "junior"
		}
		createdID := findCreatedAgentID(snap.Agents, req.Name, req.Parent)
		if createdID != "" {
			fmt.Fprintf(w, "Created %s agent %s (%s).\n", role, createdID, req.Name)
		} else {
			fmt.Fprintf(w, "Created %s agent %s.\n", role, req.Name)
		}
	case "project":
		active := snap.Project
		if active == "" {
			active = req.Project
		}
		fmt.Fprintf(w, "Active project set to %s.\n", active)
	case "gc":
		fmt.Fprintf(w, "GC complete (%d active agents).\n", len(snap.Agents))
	case "reconcile":
		fmt.Fprintf(w, "Reconciled job %s (quarantined leases released; affected agents remain in recovery until explicit resume).\n", req.ID)
	default:
		fmt.Fprintf(w, "OK (%s).\n", opts.cmd)
	}
}

func findCreatedAgentID(agents []ultra.Agent, name, parent string) string {
	var bestID string
	var bestUpdated int64 = -1
	for _, a := range agents {
		if a.Name == name && a.Parent == parent {
			if a.Updated >= bestUpdated {
				bestUpdated = a.Updated
				bestID = a.ID
			}
		}
	}
	return bestID
}

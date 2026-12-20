package ultra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	shellMaxOutputBytes      = 64 * 1024
	shellQuickMaxOutputBytes = 16 * 1024
	shellRemoteMaxJSONBytes  = 4 * 1024 * 1024 // 4 MiB bounded JSON parse cap for remote CLI stdout
	shellRemoteMaxErrBytes   = 64 * 1024       // 64 KiB bounded diagnostic stderr for remote CLI
)

// Test-overridable execution parameters (production defaults are bounded).
var (
	shellCommandTimeout  = 5 * time.Minute
	shellRemoteWaitGrace = 5 * time.Second
	shellKillGrace       = 500 * time.Millisecond
	shellReapGrace       = 2 * time.Second
	shellRemoteBinary    = "remote"
	shellRemoteCmdFn     = shellBuildRemoteCommand
)

type shellTimeoutOverrideKey struct{}

type shellTimeoutOverride struct {
	duration time.Duration
}

// withShellTimeoutOverride attaches an optional AI-chosen foreground timeout
// (in seconds) to ctx. A nil pointer leaves the default timeout intact; <= 0
// disables the timeout so the command runs until completion or cancellation.
func withShellTimeoutOverride(ctx context.Context, timeoutSeconds *int) context.Context {
	if timeoutSeconds == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dur := time.Duration(*timeoutSeconds) * time.Second
	if dur < 0 {
		dur = 0
	}
	return context.WithValue(ctx, shellTimeoutOverrideKey{}, shellTimeoutOverride{duration: dur})
}

// shellResolveTimeout returns the effective foreground timeout duration and
// whether a timeout is enforced. When enabled is false, no artificial timeout
// is imposed (command runs until completion or ctx cancellation).
func shellResolveTimeout(ctx context.Context) (time.Duration, bool) {
	if ctx != nil {
		if ov, ok := ctx.Value(shellTimeoutOverrideKey{}).(shellTimeoutOverride); ok {
			if ov.duration <= 0 {
				return 0, false
			}
			return ov.duration, true
		}
	}
	if shellCommandTimeout <= 0 {
		return 0, false
	}
	return shellCommandTimeout, true
}

// shellLimitedBuffer captures output up to a strict byte limit.
type shellLimitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *shellLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	orig := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return orig, nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return orig, nil
	}
	b.buf.Write(p)
	return orig, nil
}

func (b *shellLimitedBuffer) snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

func (b *shellLimitedBuffer) snapshotBytes() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]byte, b.buf.Len())
	copy(out, b.buf.Bytes())
	return out, b.truncated
}

// shellChildEnv inherits the user's real environment (preserving HOME, ~/.ssh,
// PATH, USER, SSH_AUTH_SOCK, etc.) while stripping LLM/API/Git tokens so child
// commands do not accidentally leak credentials in env dumps.
func shellChildEnv() []string {
	stripPrefixes := []string{
		"DEEPSEEK_API_KEY=",
		"OPENCODE_API_KEY=",
		"OPENAI_API_KEY=",
		"ANTHROPIC_API_KEY=",
		"GEMINI_API_KEY=",
		"GITHUB_TOKEN=",
		"GH_TOKEN=",
	}
	var env []string
	for _, kv := range os.Environ() {
		skip := false
		for _, pref := range stripPrefixes {
			if strings.HasPrefix(kv, pref) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, kv)
		}
	}
	return env
}

func shellBuildRemoteEnv() []string {
	return shellChildEnv()
}

func shellPOSIXQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellWrapRemoteWorkdir ensures that changing into remotePath succeeds before
// any line of an arbitrary multiline command can execute.
func shellWrapRemoteWorkdir(remotePath, command string) string {
	return fmt.Sprintf("cd -- %s || exit $?\n%s", shellPOSIXQuote(remotePath), command)
}

func shellEffectiveTimeout(ctx context.Context) time.Duration {
	timeout, enabled := shellResolveTimeout(ctx)
	if !enabled {
		// The remote CLI requires a positive numeric timeout argument.
		timeout = 24 * time.Hour
	}
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			if rem < timeout {
				timeout = rem
			}
		}
	}
	if timeout < time.Second {
		return time.Second
	}
	return timeout
}

// shellBuildRemoteCommand builds the installed `remote exec <host> <command> <timeout>`
// inventory CLI invocation for a single allowlisted machine.
func shellBuildRemoteCommand(host, remotePath, command string, timeout time.Duration) (*exec.Cmd, error) {
	if err := leaseValidateHostSyntax(host); err != nil {
		return nil, err
	}
	if strings.TrimSpace(remotePath) == "" || !filepath.IsAbs(remotePath) || strings.ContainsAny(remotePath, "\x00\r\n") {
		return nil, fmt.Errorf("ultra shell: invalid remote workdir %q", remotePath)
	}
	remoteBin, err := exec.LookPath(shellRemoteBinary)
	if err != nil {
		return nil, fmt.Errorf("ultra shell: remote CLI %q not found: %w", shellRemoteBinary, err)
	}

	timeoutSecs := int(math.Ceil(timeout.Seconds()))
	if timeoutSecs < 1 {
		timeoutSecs = 1
	}

	remoteScript := shellWrapRemoteWorkdir(filepath.Clean(remotePath), command)
	args := []string{
		"exec",
		host,
		remoteScript,
		strconv.Itoa(timeoutSecs),
	}
	cmd := exec.Command(remoteBin, args...)
	cmd.Env = shellBuildRemoteEnv()
	return cmd, nil
}

type remoteExecResult struct {
	System   string `json:"system"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// shellParseRemoteOutput strictly parses the `remote exec` CLI stdout format:
//
//	SUMMARY: {"host":"ok"}
//	[{"system":"host","status":"ok"|"timeout"|"failed"|"error","exit_code":0,"stdout":"...","stderr":"..."}]
//
// It verifies that exactly expectedHost appears in both the SUMMARY line and the
// JSON result array, and that both statuses are valid and agree.
func shellParseRemoteOutput(expectedHost string, rawStdout []byte) (remoteExecResult, error) {
	text := strings.TrimSpace(string(rawStdout))
	if text == "" {
		return remoteExecResult{}, errors.New("empty remote CLI output")
	}
	firstLine := text
	rest := ""
	if nl := strings.IndexByte(text, '\n'); nl >= 0 {
		firstLine = text[:nl]
		rest = strings.TrimSpace(text[nl+1:])
	}
	firstLine = strings.TrimSpace(firstLine)
	if !strings.HasPrefix(firstLine, "SUMMARY:") {
		return remoteExecResult{}, fmt.Errorf("unexpected remote CLI header %q (want SUMMARY: ...)", firstLine)
	}
	if rest == "" {
		return remoteExecResult{}, errors.New("missing JSON result array after SUMMARY line")
	}
	summaryRaw := strings.TrimSpace(strings.TrimPrefix(firstLine, "SUMMARY:"))

	var summary map[string]string
	if err := shellDecodeSingleJSON([]byte(summaryRaw), &summary); err != nil {
		return remoteExecResult{}, fmt.Errorf("invalid remote SUMMARY JSON: %w", err)
	}
	if len(summary) != 1 {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY reported %d hosts, expected exactly 1 (%q)", len(summary), expectedHost)
	}
	summaryStatusRaw, ok := summary[expectedHost]
	if !ok {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY host mismatch (expected %q)", expectedHost)
	}
	summaryStatus := strings.ToLower(strings.TrimSpace(summaryStatusRaw))

	var results []remoteExecResult
	if err := shellDecodeSingleJSON([]byte(rest), &results); err != nil {
		return remoteExecResult{}, fmt.Errorf("invalid remote result JSON array: %w", err)
	}
	if len(results) != 1 {
		return remoteExecResult{}, fmt.Errorf("remote CLI returned %d host results, expected exactly 1 (%q)", len(results), expectedHost)
	}

	res := results[0]
	if res.System != expectedHost {
		return remoteExecResult{}, fmt.Errorf("remote result host %q does not match leased host %q", res.System, expectedHost)
	}
	res.Status = strings.ToLower(strings.TrimSpace(res.Status))
	switch res.Status {
	case "ok", "timeout", "failed", "error":
	default:
		return remoteExecResult{}, fmt.Errorf("unsupported remote status %q for host %q", res.Status, expectedHost)
	}
	if summaryStatus != res.Status {
		return remoteExecResult{}, fmt.Errorf("remote SUMMARY status %q disagrees with result status %q for host %q", summaryStatus, res.Status, expectedHost)
	}
	return res, nil
}

func shellDecodeSingleJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data after JSON payload")
	}
	return nil
}

func shellCombineRemoteStreams(stdout, stderr string) (string, bool) {
	buf := &shellLimitedBuffer{limit: shellMaxOutputBytes}
	if stdout != "" {
		_, _ = io.WriteString(buf, stdout)
	}
	if stderr != "" {
		if stdout != "" && !strings.HasSuffix(stdout, "\n") {
			_, _ = io.WriteString(buf, "\n")
		}
		_, _ = io.WriteString(buf, stderr)
	}
	return buf.snapshot()
}

func shellFormatOutput(exitCode int, output string, truncated, timedOut bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", exitCode)
	if timedOut {
		b.WriteString("status: timed out\n")
	}
	if truncated {
		fmt.Fprintf(&b, "note: output truncated to %d bytes\n", shellMaxOutputBytes)
	}
	if strings.TrimSpace(output) == "" {
		b.WriteString("(no output)")
	} else {
		b.WriteString(output)
	}
	return b.String()
}

// recoverShellJobs reconciles persisted shell leases on startup without
// retrying jobs where an orphan process might exist.
func (e *Engine) recoverShellJobs() error {
	if e == nil || e.store == nil {
		return errors.New("ultra shell: engine store is nil")
	}
	return recoverPersistedJobs(e.store)
}

// shell validates the agent, active task, project/workspace/host bindings, and
// resource leases, revalidates bindings after lease acquisition, and executes:
//   - Local commands directly via `bash -c` in the agent's workspace (unrestricted,
//     matching Classic Euler, with process-group cleanup and bounded output).
//   - Remote commands via the installed `remote exec` inventory CLI under exclusive
//     host leasing.
func (e *Engine) shell(ctx context.Context, a Agent, command string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra shell: engine store is nil")
	}
	return shellExecute(ctx, e.store, e.policy, a, command)
}

// shellBackground validates the agent/task/workspace binding and launches a
// local bash command asynchronously via internal/bgjob.Manager. It returns
// immediately with job_id, pid, and log_file, and the engine automatically
// wakes the agent with the job's exit code and output upon completion.
func (e *Engine) shellBackground(ctx context.Context, a Agent, command string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra shell: engine store is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	target, err := shellValidateContext(e.store, e.policy, a, command)
	if err != nil {
		return "", err
	}
	if target.host != "" {
		return "", fmt.Errorf("ultra shell: background: true is supported for local bash commands (host %q uses synchronous remote exec; invoke ssh/remote CLI from local bash for background execution)", target.host)
	}
	if err := bindCheckout(e.store, target.agentID); err != nil {
		return "", err
	}
	job, err := e.engineStartBgJob(target.agentID, target.taskID, target.workDir, command)
	if err != nil {
		return "", err
	}
	return job.FormatStartForLLM(), nil
}

type shellValidatedTarget struct {
	agentID     string
	taskID      string
	taskMode    string
	readOnly    bool
	host        string
	projectRoot string
	workDir     string
}

func shellResolveProjectRoot(policy Policy, projectID string) (string, error) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return "", nil
	}
	var rawRoot string
	if mapped, ok := policy.Projects[projectID]; ok && strings.TrimSpace(mapped) != "" {
		rawRoot = strings.TrimSpace(mapped)
	} else if filepath.IsAbs(projectID) {
		rawRoot = projectID
	} else {
		return "", fmt.Errorf("ultra shell: unknown project %q", projectID)
	}

	canonRoot, err := leaseCanonicalPath(rawRoot)
	if err != nil {
		return "", fmt.Errorf("ultra shell: invalid project root %q: %w", projectID, err)
	}
	if canonRoot == "/" {
		return "", errors.New("ultra shell: refusing filesystem root / as project root")
	}
	fi, err := os.Stat(canonRoot)
	if err != nil {
		return "", fmt.Errorf("ultra shell: project root unavailable: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("ultra shell: project root %q is not a directory", canonRoot)
	}
	return canonRoot, nil
}

func shellValidateContext(store *Store, policy Policy, a Agent, command string) (shellValidatedTarget, error) {
	if strings.TrimSpace(command) == "" {
		return shellValidatedTarget{}, errors.New("ultra shell: command is required")
	}
	if strings.ContainsRune(command, 0) {
		return shellValidatedTarget{}, errors.New("ultra shell: command contains NUL byte")
	}
	agentID := strings.TrimSpace(a.ID)
	if agentID == "" {
		return shellValidatedTarget{}, errors.New("ultra shell: agent ID is required")
	}

	var (
		ag           Agent
		task         Task
		stateProject string
	)
	if err := store.View(func(st *State) error {
		if st.Agents == nil || st.Agents[agentID] == nil {
			return fmt.Errorf("ultra shell: agent %q not found", agentID)
		}
		ag = *st.Agents[agentID]
		if ag.Role != "senior" && ag.Role != "junior" {
			return fmt.Errorf("ultra shell: role %q is not permitted to execute bash", ag.Role)
		}
		switch ag.Status {
		case "paused", "cancelled", "failed", "completed", "recovery", "waiting_user":
			return fmt.Errorf("ultra shell: agent %q cannot run commands in status %q", agentID, ag.Status)
		}
		if strings.TrimSpace(ag.TaskID) == "" {
			return fmt.Errorf("ultra shell: agent %q has no active task", agentID)
		}
		if st.Tasks == nil || st.Tasks[ag.TaskID] == nil {
			return fmt.Errorf("ultra shell: task %q not found for agent %q", ag.TaskID, agentID)
		}
		task = *st.Tasks[ag.TaskID]
		switch task.Status {
		case "completed", "failed", "cancelled", "paused", "recovery":
			return fmt.Errorf("ultra shell: task %q is not active (status=%q)", task.ID, task.Status)
		}
		stateProject = strings.TrimSpace(st.Project)
		return nil
	}); err != nil {
		return shellValidatedTarget{}, err
	}

	host := strings.TrimSpace(ag.Host)
	rawPath := strings.TrimSpace(ag.Path)

	if host != "" {
		if err := leaseValidateHost(host, policy.Hosts); err != nil {
			return shellValidatedTarget{}, err
		}
		if rawPath == "" {
			return shellValidatedTarget{}, errors.New("ultra shell: remote workspace path is required")
		}
		if strings.ContainsAny(rawPath, "\x00\r\n") {
			return shellValidatedTarget{}, errors.New("ultra shell: remote path contains unsafe control characters")
		}
		if !filepath.IsAbs(rawPath) {
			return shellValidatedTarget{}, fmt.Errorf("ultra shell: remote workspace path %q must be absolute", rawPath)
		}
		cleanRemote := filepath.Clean(rawPath)
		if cleanRemote == "/" {
			return shellValidatedTarget{}, errors.New("ultra shell: refusing to bind filesystem root / as remote workspace")
		}
		return shellValidatedTarget{
			agentID:  agentID,
			taskID:   task.ID,
			taskMode: task.Mode,
			readOnly: task.ReadOnly,
			host:     host,
			workDir:  cleanRemote,
		}, nil
	}

	// Local execution: resolve authoritative project root and verify bound workdir.
	var agRoot, taskRoot string
	if p := strings.TrimSpace(ag.Project); p != "" {
		var err error
		agRoot, err = shellResolveProjectRoot(policy, p)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}
	if p := strings.TrimSpace(task.Project); p != "" {
		var err error
		taskRoot, err = shellResolveProjectRoot(policy, p)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}
	if agRoot != "" && taskRoot != "" && agRoot != taskRoot {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: agent project root %q disagrees with task project root %q", agRoot, taskRoot)
	}

	projectRoot := taskRoot
	if projectRoot == "" {
		projectRoot = agRoot
	}
	if projectRoot == "" && stateProject != "" {
		var err error
		projectRoot, err = shellResolveProjectRoot(policy, stateProject)
		if err != nil {
			return shellValidatedTarget{}, err
		}
	}

	canonPath, err := leaseCanonicalPath(rawPath)
	if err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: invalid workspace path: %w", err)
	}
	if canonPath == "/" {
		return shellValidatedTarget{}, errors.New("ultra shell: refusing to bind filesystem root / as workspace")
	}
	fi, err := os.Stat(canonPath)
	if err != nil {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path unavailable: %w", err)
	}
	if !fi.IsDir() {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path %q is not a directory", canonPath)
	}
	if projectRoot != "" && !leasePathWithin(projectRoot, canonPath) {
		return shellValidatedTarget{}, fmt.Errorf("ultra shell: workspace path %q resolves to %q outside active project root %q", rawPath, canonPath, projectRoot)
	}

	return shellValidatedTarget{
		agentID:     agentID,
		taskID:      task.ID,
		taskMode:    task.Mode,
		readOnly:    task.ReadOnly,
		projectRoot: projectRoot,
		workDir:     canonPath,
	}, nil
}

func shellVerifyTargetUnchanged(before, after shellValidatedTarget) error {
	if before.agentID != after.agentID {
		return errors.New("ultra shell: agent binding changed while acquiring lease")
	}
	if before.taskID != after.taskID {
		return fmt.Errorf("ultra shell: task binding changed while acquiring lease (%q -> %q)", before.taskID, after.taskID)
	}
	if before.readOnly != after.readOnly {
		return fmt.Errorf("ultra shell: READONLY binding changed while acquiring lease (%v -> %v)", before.readOnly, after.readOnly)
	}
	if before.host != after.host {
		return fmt.Errorf("ultra shell: host binding changed while acquiring lease (%q -> %q)", before.host, after.host)
	}
	if before.projectRoot != after.projectRoot {
		return fmt.Errorf("ultra shell: project binding changed while acquiring lease (%q -> %q)", before.projectRoot, after.projectRoot)
	}
	if before.workDir != after.workDir {
		return fmt.Errorf("ultra shell: canonical workspace path changed while acquiring lease (%q -> %q)", before.workDir, after.workDir)
	}
	return nil
}

func shellExecute(ctx context.Context, store *Store, policy Policy, a Agent, command string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	target, err := shellValidateContext(store, policy, a, command)
	if err != nil {
		return "", err
	}

	jobID := "job-" + newID()
	leaseMode := LeaseModeWrite
	if target.readOnly {
		leaseMode = LeaseModeRead
	}
	spec := leaseSpec{
		Owner: target.agentID,
		Job:   jobID,
		Mode:  leaseMode,
	}
	if target.host != "" {
		spec.Hosts = []string{target.host}
	} else {
		spec.Paths = []string{target.workDir}
	}

	leaseStart := time.Now()
	lease, err := leaseAcquire(ctx, store, spec)
	if err != nil {
		return "", err
	}
	if waitMS := time.Since(leaseStart).Milliseconds(); waitMS >= 5 {
		_ = store.Update(func(st *State) error {
			if ag := st.Agents[target.agentID]; ag != nil {
				ag.LeaseWaitMS += waitMS
			}
			return nil
		})
	}

	// Ensure lease is always released on pre-launch errors. Once launched,
	// release happens ONLY after completion/termination rules are satisfied.
	launched := false
	defer func() {
		if !launched {
			_ = lease.release()
		}
	}()

	// Post-acquisition revalidation catches TOCTOU changes to task status,
	// task ID, READONLY mode, agent status, host, project root, or symlinked paths.
	freshTarget, err := shellValidateContext(store, policy, a, command)
	if err != nil {
		return "", err
	}
	if err := shellVerifyTargetUnchanged(target, freshTarget); err != nil {
		return "", err
	}

	if target.host != "" {
		launched = true
		return shellRunRemote(ctx, lease, freshTarget, command)
	}

	if err := bindCheckout(store, freshTarget.agentID); err != nil {
		return "", err
	}

	launched = true
	return shellRunLocal(ctx, lease, freshTarget, command)
}

func shellRunLocal(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: bash not found: %w", err)
	}

	cmd := exec.Command(bashPath, "-c", command)
	cmd.Dir = target.workDir
	cmd.Env = shellChildEnv()
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	outputLimit := shellMaxOutputBytes
	if target.taskMode == TaskModeQuick {
		outputLimit = shellQuickMaxOutputBytes
	}
	outBuf := &shellLimitedBuffer{limit: outputLimit}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := lease.markLaunching(); err != nil {
		_ = lease.release()
		return "", err
	}
	if err := cmd.Start(); err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: start bash: %w", err)
	}

	return shellWaitAndRelinquishLocal(ctx, cmd, lease, outBuf)
}

// shellRunRemote executes a command on a single allowlisted remote host via the
// installed `remote exec` inventory CLI while holding an exclusive host lease.
// Interrupted or uncertain remote jobs retain their host lease in "recovery"
// status rather than silently releasing or reassigning it.
func shellRunRemote(ctx context.Context, lease *leaseHandle, target shellValidatedTarget, command string) (string, error) {
	remoteTimeout := shellEffectiveTimeout(ctx)
	cmd, err := shellRemoteCmdFn(target.host, target.workDir, command, remoteTimeout)
	if err != nil {
		_ = lease.release()
		return "", err
	}
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	stdoutBuf := &shellLimitedBuffer{limit: shellRemoteMaxJSONBytes}
	stderrBuf := &shellLimitedBuffer{limit: shellRemoteMaxErrBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := lease.markLaunching(); err != nil {
		_ = lease.release()
		return "", err
	}

	if err := cmd.Start(); err != nil {
		_ = lease.release()
		return "", fmt.Errorf("ultra shell: start remote CLI exec for host %q: %w", target.host, err)
	}

	pid := cmd.Process.Pid
	if err := lease.markRunning(pid); err != nil {
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		_ = cmd.Wait()
		_ = lease.markRecovery(fmt.Sprintf("remote host %q job failed to persist running pid %d: %v", target.host, pid, err))
		return "", err
	}

	waitTimeout := remoteTimeout + shellRemoteWaitGrace
	runCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)

	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			timedOut = true
		} else {
			canceled = true
		}
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		select {
		case waitErr = <-waitCh:
		case <-time.After(shellReapGrace):
			waitErr = runCtx.Err()
		}
	}

	pgDead := leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)

	// Interrupted local wait or lingering local CLI process leaves remote state uncertain.
	if canceled {
		reason := fmt.Sprintf("remote job on host %q interrupted by cancellation; lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		return "", fmt.Errorf("ultra shell: %s: %w", reason, ctx.Err())
	}
	if timedOut {
		reason := fmt.Sprintf("remote CLI wait for host %q timed out; remote job state uncertain, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		return "", fmt.Errorf("ultra shell: %s: %w", reason, context.DeadlineExceeded)
	}
	if !pgDead {
		reason := fmt.Sprintf("remote CLI process group %d for host %q did not terminate cleanly; lease retained in recovery", pid, target.host)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	rawStdout, stdoutTruncated := stdoutBuf.snapshotBytes()
	rawStderr, _ := stderrBuf.snapshot()
	if stdoutTruncated {
		reason := fmt.Sprintf("remote CLI output for host %q exceeded %d-byte JSON limit; remote state uncertain, lease retained in recovery", target.host, shellRemoteMaxJSONBytes)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	res, parseErr := shellParseRemoteOutput(target.host, rawStdout)
	if parseErr != nil {
		detail := strings.TrimSpace(rawStderr)
		if detail != "" {
			if len(detail) > 512 {
				detail = detail[:512] + "..."
			}
			parseErr = fmt.Errorf("%w (stderr: %s)", parseErr, detail)
		}
		reason := fmt.Sprintf("remote CLI output for host %q could not be verified (%v); lease retained in recovery", target.host, parseErr)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	combined, truncated := shellCombineRemoteStreams(res.Stdout, res.Stderr)

	switch res.Status {
	case "ok":
		if waitErr != nil {
			reason := fmt.Sprintf("remote CLI for host %q exited with error (%v) despite ok result; lease retained in recovery", target.host, waitErr)
			_ = lease.markRecovery(reason)
			return "", errors.New("ultra shell: " + reason)
		}
		exitCode := 0
		if res.ExitCode != nil {
			exitCode = *res.ExitCode
		}
		if err := lease.release(); err != nil {
			return "", fmt.Errorf("ultra shell: release lease: %w", err)
		}
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		if exitCode != 0 {
			return formatted, fmt.Errorf("ultra shell: remote command on %q exited with status %d", target.host, exitCode)
		}
		return formatted, nil

	case "failed":
		exitCode := 1
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		if err := lease.release(); err != nil {
			return "", fmt.Errorf("ultra shell: release lease: %w", err)
		}
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		return formatted, fmt.Errorf("ultra shell: remote command on %q failed with status %d", target.host, exitCode)

	case "timeout":
		exitCode := 124
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		reason := fmt.Sprintf("remote command on host %q timed out; remote process may still be running, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		formatted := shellFormatOutput(exitCode, combined, truncated, true)
		return formatted, fmt.Errorf("ultra shell: %s: %w", reason, context.DeadlineExceeded)

	case "error":
		exitCode := 1
		if res.ExitCode != nil && *res.ExitCode != 0 {
			exitCode = *res.ExitCode
		}
		reason := fmt.Sprintf("remote execution error on host %q; remote job state uncertain, lease retained in recovery", target.host)
		_ = lease.markRecovery(reason)
		formatted := shellFormatOutput(exitCode, combined, truncated, false)
		return formatted, errors.New("ultra shell: " + reason)

	default:
		reason := fmt.Sprintf("unexpected remote status %q on host %q; lease retained in recovery", res.Status, target.host)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}
}

func shellWaitAndRelinquishLocal(
	ctx context.Context,
	cmd *exec.Cmd,
	lease *leaseHandle,
	outBuf *shellLimitedBuffer,
) (string, error) {
	pid := cmd.Process.Pid
	if err := lease.markRunning(pid); err != nil {
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		_ = cmd.Wait()
		_ = lease.markRecovery(fmt.Sprintf("failed to persist running pid %d: %v", pid, err))
		return "", err
	}

	timeout, hasTimeout := shellResolveTimeout(ctx)
	runCtx := ctx
	var cancel context.CancelFunc
	if hasTimeout {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)

	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		if hasTimeout && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			timedOut = true
		} else {
			canceled = true
		}
		_ = leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
		select {
		case waitErr = <-waitCh:
		case <-time.After(shellReapGrace):
			waitErr = runCtx.Err()
		}
	}

	// Sweep any lingering backgrounded grandchildren in the child process group
	// before relinquishing the lease.
	pgDead := leaseTerminateProcessGroup(pid, shellKillGrace, shellReapGrace)
	if !pgDead {
		reason := fmt.Sprintf("child process group %d did not terminate cleanly; lease retained in recovery", pid)
		_ = lease.markRecovery(reason)
		return "", errors.New("ultra shell: " + reason)
	}

	if err := lease.release(); err != nil {
		return "", fmt.Errorf("ultra shell: release lease: %w", err)
	}

	output, truncated := outBuf.snapshot()

	if timedOut {
		formatted := shellFormatOutput(124, output, truncated, true)
		return formatted, fmt.Errorf("ultra shell: command timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	if canceled {
		formatted := shellFormatOutput(130, output, truncated, false)
		return formatted, fmt.Errorf("ultra shell: command cancelled: %w", ctx.Err())
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
			if output == "" {
				output = waitErr.Error()
			}
		}
	}

	formatted := shellFormatOutput(exitCode, output, truncated, false)
	if exitCode != 0 {
		return formatted, fmt.Errorf("ultra shell: command exited with status %d", exitCode)
	}
	return formatted, nil
}

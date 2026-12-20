package ultra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func testNewShellEngine(t *testing.T, policy Policy) (*Engine, *Store) {
	t.Helper()
	store := testOpenLeaseStore(t)
	e := &Engine{
		store:  store,
		policy: policy,
	}
	return e, store
}

func TestShellValidationAndRoleEnforcement(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{
		Hosts: []string{"build-box"},
	})

	testSeedAgentAndTask(t, store,
		&Agent{ID: "leader", Role: "leader", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "active", Status: "running"},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-notask", Role: "senior", Status: "running", Path: ws},
		nil,
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-done-task", Role: "senior", Status: "running", TaskID: "t-done", Path: ws},
		&Task{ID: "t-done", Title: "done", Status: "completed"},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-paused", Role: "senior", Status: "paused", TaskID: "t1", Path: ws},
		nil,
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-root", Role: "senior", Status: "running", TaskID: "t1", Path: "/"},
		nil,
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-badhost", Role: "senior", Status: "running", TaskID: "t1", Host: "evil-box"},
		nil,
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-flaghost", Role: "senior", Status: "running", TaskID: "t1", Host: "-oProxyCommand=id"},
		nil,
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-remote-ro", Role: "senior", Status: "running", TaskID: "t-ro", Host: "build-box", Path: "/srv/app"},
		&Task{ID: "t-ro", Title: "ro", Status: "running", ReadOnly: true},
	)

	cases := []struct {
		name    string
		agentID string
		cmd     string
		wantSub string
	}{
		{"leader denied", "leader", "echo hi", "not permitted"},
		{"missing task", "sen-notask", "echo hi", "no active task"},
		{"completed task", "sen-done-task", "echo hi", "not active"},
		{"paused agent", "sen-paused", "echo hi", "cannot run commands"},
		{"root workspace denied", "sen-root", "echo hi", "filesystem root"},
		{"unallowlisted host", "sen-badhost", "echo hi", "allowlist"},
		{"flag injection host", "sen-flaghost", "echo hi", "unsafe host"},
		{"remote readonly denied", "sen-remote-ro", "ls", "READONLY"},
		{"empty command", "sen-notask", "   ", "command is required"},
		{"nul command", "sen-notask", "echo a\x00b", "NUL"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.shell(context.Background(), Agent{ID: tc.agentID}, tc.cmd)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %q", tc.wantSub, err.Error())
			}
		})
	}
}

func TestShellLocalWorkspaceConfinementAndScratch(t *testing.T) {
	outer := t.TempDir()
	ws := filepath.Join(outer, "workspace")
	sibling := filepath.Join(outer, "sibling")
	for _, d := range []string{ws, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-1", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "work", Status: "running", ReadOnly: false},
	)

	// Allowed: cwd is workspace, can write inside workspace, private $TMPDIR, and /dev/null.
	out, err := e.shell(context.Background(), Agent{ID: "sen-1"}, `
set -e
pwd
echo "inside-ok" > allowed.txt
echo "scratch-ok" > "$TMPDIR/scratch.txt"
cat "$TMPDIR/scratch.txt"
echo "discard" 2>/dev/null >/dev/null
`)
	if err != nil {
		t.Fatalf("expected allowed workspace command to succeed: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "scratch-ok") {
		t.Fatalf("expected scratch-ok in output, got:\n%s", out)
	}
	data, err := os.ReadFile(filepath.Join(ws, "allowed.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "inside-ok" {
		t.Fatalf("expected allowed.txt inside workspace, got err=%v data=%q", err, string(data))
	}

	// Blocked: writing to parent directory outside Agent.Path.
	parentEscape := filepath.Join(outer, "escaped-parent.txt")
	_, err = e.shell(context.Background(), Agent{ID: "sen-1"}, "echo pwn > "+shellPOSIXQuote(parentEscape))
	if err == nil {
		t.Fatal("expected parent directory write escape to fail")
	}
	if _, statErr := os.Stat(parentEscape); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("parent escape file must not exist, stat err=%v", statErr)
	}

	// Blocked: writing to sibling directory outside Agent.Path.
	sibEscape := filepath.Join(sibling, "escaped-sib.txt")
	_, err = e.shell(context.Background(), Agent{ID: "sen-1"}, "echo pwn > "+shellPOSIXQuote(sibEscape))
	if err == nil {
		t.Fatal("expected sibling directory write escape to fail")
	}
	if _, statErr := os.Stat(sibEscape); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("sibling escape file must not exist, stat err=%v", statErr)
	}

	// Blocked: writing directly to shared /tmp outside private scratch dir.
	sharedTmpEscape := filepath.Join(os.TempDir(), "euler-ultra-escape-"+newID()+".txt")
	t.Cleanup(func() { _ = os.Remove(sharedTmpEscape) })
	_, err = e.shell(context.Background(), Agent{ID: "sen-1"}, "echo pwn > "+shellPOSIXQuote(sharedTmpEscape))
	if err == nil {
		t.Fatal("expected /tmp escape write to fail")
	}
	if _, statErr := os.Stat(sharedTmpEscape); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("/tmp escape file must not exist, stat err=%v", statErr)
	}
}

func TestShellReadOnlyPreventsRedirectionsAndMutations(t *testing.T) {
	ws := t.TempDir()
	existing := filepath.Join(ws, "keep.txt")
	if err := os.WriteFile(existing, []byte("original-content\n"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "jun-ro", Role: "junior", Status: "running", TaskID: "t-ro", Path: ws},
		&Task{ID: "t-ro", Title: "audit", Status: "running", ReadOnly: true},
	)

	// Pure reads and /dev/null redirection must succeed.
	out, err := e.shell(context.Background(), Agent{ID: "jun-ro"}, "cat keep.txt 2>/dev/null")
	if err != nil {
		t.Fatalf("readonly read failed: %v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "original-content") {
		t.Fatalf("expected original-content, got:\n%s", out)
	}

	// All mutation attempts must fail closed and leave filesystem untouched.
	mutations := []struct {
		name string
		cmd  string
	}{
		{"redirect new file", "echo bad > new.txt"},
		{"redirect overwrite existing", "echo bad > keep.txt"},
		{"redirect append existing", "echo bad >> keep.txt"},
		{"truncate existing", "truncate -s 0 keep.txt"},
		{"remove existing", "rm keep.txt"},
		{"mkdir", "mkdir subdir"},
		{"rename existing", "mv keep.txt moved.txt"},
		{"chmod existing", "chmod 777 keep.txt"},
		{"touch new", "touch touched.txt"},
		{"git alias write bypass", "git -c alias.pwn='!echo bad > keep.txt' pwn"},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			out, err := e.shell(context.Background(), Agent{ID: "jun-ro"}, tc.cmd)
			if err == nil {
				t.Fatalf("expected readonly command %q to fail, output:\n%s", tc.cmd, out)
			}
		})
	}

	// Verify keep.txt is completely unchanged and no extra files were created.
	got, err := os.ReadFile(existing)
	if err != nil {
		t.Fatalf("read keep.txt: %v", err)
	}
	if string(got) != "original-content\n" {
		t.Fatalf("keep.txt was modified in READONLY mode: %q", string(got))
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "keep.txt" {
		t.Fatalf("unexpected files created in READONLY workspace: %v", entries)
	}
}

func TestShellNoCredentialsInChildEnvAndNoGitParentBypass(t *testing.T) {
	// Plant synthetic secret env vars in parent process to confirm zero leakage.
	t.Setenv("DEEPSEEK_API_KEY", "sk-test-deepseek-canary")
	t.Setenv("OPENCODE_API_KEY", "oc-test-opencode-canary")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-test-secret-canary")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/canary-ssh-agent.sock")

	outer := t.TempDir()
	// Initialize a git repository in outer, and bind Agent.Path to non-repo child.
	gitInit := exec.Command("git", "init", "-q", outer)
	if err := gitInit.Run(); err != nil {
		t.Fatalf("git init parent: %v", err)
	}
	childWS := filepath.Join(outer, "child-checkout")
	if err := os.MkdirAll(childWS, 0o755); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-env", Role: "senior", Status: "running", TaskID: "t1", Path: childWS},
		&Task{ID: "t1", Title: "env-check", Status: "running"},
	)

	out, err := e.shell(context.Background(), Agent{ID: "sen-env"}, "env")
	if err != nil {
		t.Fatalf("env command failed: %v\n%s", err, out)
	}
	for _, secret := range []string{
		"DEEPSEEK_API_KEY",
		"sk-test-deepseek-canary",
		"OPENCODE_API_KEY",
		"oc-test-opencode-canary",
		"AWS_SECRET_ACCESS_KEY",
		"aws-test-secret-canary",
		"SSH_AUTH_SOCK",
		"canary-ssh-agent",
		sandboxHelperEnv,
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("child env leaked %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "GIT_CONFIG_NOSYSTEM=1") || !strings.Contains(out, "GIT_CONFIG_GLOBAL=/dev/null") {
		t.Fatalf("expected git config isolation env vars, got:\n%s", out)
	}

	// Git must NOT walk up into outer/.git due to GIT_CEILING_DIRECTORIES.
	gitOut, err := e.shell(context.Background(), Agent{ID: "sen-env"}, "git rev-parse --show-toplevel")
	if err == nil {
		t.Fatalf("expected git rev-parse to fail in non-repo child (blocked from parent repo), got:\n%s", gitOut)
	}

	// A git repository directly inside Agent.Path must still work cleanly.
	if err := exec.Command("git", "init", "-q", childWS).Run(); err != nil {
		t.Fatalf("git init child: %v", err)
	}
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-env-repo", Role: "senior", Status: "running", TaskID: "t2", Path: childWS},
		&Task{ID: "t2", Title: "env-repo-check", Status: "running"},
	)
	statusOut, err := e.shell(context.Background(), Agent{ID: "sen-env-repo"}, "git status --short")
	if err != nil {
		t.Fatalf("expected git status inside bound workspace repo to work: %v\n%s", err, statusOut)
	}
}

func TestShellBlocksRawNetworkEscape(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-net", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "net-check", Status: "running"},
	)

	// Attempt to create an IPv4 socket (never reaches any network; seccomp blocks socket(AF_INET)).
	cmd := `bash -c 'exec 3<>/dev/tcp/127.0.0.1/1'`
	if _, err := exec.LookPath("python3"); err == nil {
		cmd = `python3 -c 'import socket; socket.socket(socket.AF_INET, socket.SOCK_STREAM)'`
	}
	out, err := e.shell(context.Background(), Agent{ID: "sen-net"}, cmd)
	if err == nil {
		t.Fatalf("expected AF_INET socket creation to be blocked by seccomp, output:\n%s", out)
	}
}

func TestShellPathOverlapQueuesAndExecutesSerially(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "subdir")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-parent", Role: "senior", Status: "running", TaskID: "t1", Path: repo},
		&Task{ID: "t1", Title: "parent-task", Status: "running"},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "jun-child", Role: "junior", Status: "running", TaskID: "t2", Path: sub},
		&Task{ID: "t2", Title: "child-task", Status: "running"},
	)

	marker := filepath.Join(repo, "parent-started")
	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := e.shell(context.Background(), Agent{ID: "sen-parent"},
			"touch parent-started && sleep 0.35 && echo done > parent-done")
		if err != nil {
			errCh <- err
		}
	}()

	// Wait until parent command has actually started inside its lease.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("parent command did not start in time: %v", err)
	}

	// Start child agent on overlapping subdir; it must queue in waiting_resource until parent finishes.
	wg.Add(1)
	observedWaiting := false
	go func() {
		defer wg.Done()
		_, err := e.shell(context.Background(), Agent{ID: "jun-child"},
			"test -f ../parent-done && echo ok > child-done")
		if err != nil {
			errCh <- err
		}
	}()

	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		var status string
		_ = store.View(func(st *State) error {
			status = st.Agents["jun-child"].Status
			return nil
		})
		if status == "waiting_resource" {
			observedWaiting = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("overlapping shell execution error: %v", err)
	}
	if !observedWaiting {
		t.Fatal("expected jun-child to enter waiting_resource while parent held overlapping lease")
	}
	if _, err := os.Stat(filepath.Join(sub, "child-done")); err != nil {
		t.Fatalf("expected child-done after parent completed: %v", err)
	}

	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected all leases relinquished, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestShellTimeoutAndProcessGroupCancellation(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-to", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "timeout-task", Status: "running"},
	)

	origTimeout := shellCommandTimeout
	origKillGrace := shellKillGrace
	shellCommandTimeout = 300 * time.Millisecond
	shellKillGrace = 100 * time.Millisecond
	t.Cleanup(func() {
		shellCommandTimeout = origTimeout
		shellKillGrace = origKillGrace
	})

	// Spawn a background grandchild inside the command and record its PID.
	out, err := e.shell(context.Background(), Agent{ID: "sen-to"},
		`sleep 30 & echo $! > grandchild.pid; wait`)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on timeout, got err=%v\noutput:\n%s", err, out)
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("expected timeout note in formatted output, got:\n%s", out)
	}

	// Verify grandchild was killed along with the process group.
	if rawPID, readErr := os.ReadFile(filepath.Join(ws, "grandchild.pid")); readErr == nil {
		if gpid, parseErr := strconv.Atoi(strings.TrimSpace(string(rawPID))); parseErr == nil && gpid > 0 {
			if leaseProcessGroupAlive(gpid) {
				t.Fatalf("grandchild PID %d survived process-group timeout cancellation", gpid)
			}
		}
	}

	// Lease must be cleanly relinquished after process group termination.
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 leases after timeout cleanup, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestShellBoundedOutput(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-out", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "big-out", Status: "running"},
	)

	out, err := e.shell(context.Background(), Agent{ID: "sen-out"}, `head -c 131072 /dev/zero | tr '\0' 'A'`)
	if err != nil {
		t.Fatalf("bounded output command failed: %v", err)
	}
	if !strings.Contains(out, "output truncated") {
		t.Fatalf("expected truncation note in output (len=%d)", len(out))
	}
	if len(out) > shellMaxOutputBytes+256 {
		t.Fatalf("output exceeded bounded cap: got %d bytes", len(out))
	}
}

func TestShellSandboxUnavailableFailsClosed(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-fb", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "fallback-check", Status: "running"},
	)

	origProbe := shellSandboxProbeFn
	shellSandboxProbeFn = func() error { return errors.New("landlock disabled on kernel") }
	t.Cleanup(func() { shellSandboxProbeFn = origProbe })

	_, err := e.shell(context.Background(), Agent{ID: "sen-fb"}, "touch should-not-exist")
	if err == nil {
		t.Fatal("expected fail-closed error when sandbox isolation is unavailable")
	}
	if _, statErr := os.Stat(filepath.Join(ws, "should-not-exist")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("command executed despite unavailable sandbox")
	}
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 leases on fail-closed error, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestShellRemoteHostModeExclusiveLeaseWithFakeCLI(t *testing.T) {
	tmp := t.TempDir()
	fakeRemote := filepath.Join(tmp, "mock-remote")
	script := `#!/bin/sh
set -eu
if [ "$1" != "exec" ]; then
  echo "bad subcommand: $1" >&2
  exit 2
fi
host="$2"
cmd="$3"
timeout="$4"
sleep 0.25
printf 'SUMMARY: {"%s":"ok"}\n' "$host"
printf '[{"system":"%s","status":"ok","exit_code":0,"stdout":"fake-remote host=%s timeout=%s\\n","stderr":""}]\n' "$host" "$host" "$timeout"
`
	if err := os.WriteFile(fakeRemote, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock remote CLI: %v", err)
	}

	origBin := shellRemoteBinary
	shellRemoteBinary = fakeRemote
	t.Cleanup(func() { shellRemoteBinary = origBin })

	e, store := testNewShellEngine(t, Policy{
		Hosts: []string{"gpu-node-1"},
	})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-r1", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-node-1", Path: "/srv/proj"},
		&Task{ID: "t1", Title: "remote-1", Status: "running"},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-r2", Role: "senior", Status: "running", TaskID: "t2", Host: "gpu-node-1", Path: "/srv/proj"},
		&Task{ID: "t2", Title: "remote-2", Status: "running"},
	)

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	outCh := make(chan string, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := e.shell(context.Background(), Agent{ID: "sen-r1"}, "uname -a")
		if err != nil {
			errCh <- err
			return
		}
		outCh <- out
	}()

	// Wait until sen-r1 holds the host lease.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var hasLease bool
		_ = store.View(func(st *State) error {
			l := st.Leases[leaseHostKey("gpu-node-1")]
			hasLease = l != nil && l.Owner == "sen-r1"
			return nil
		})
		if hasLease {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Second agent targeting the same host must wait for the exclusive host lease.
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := e.shell(context.Background(), Agent{ID: "sen-r2"}, "hostname")
		if err != nil {
			errCh <- err
			return
		}
		outCh <- out
	}()

	observedWaiting := false
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		var status string
		_ = store.View(func(st *State) error {
			status = st.Agents["sen-r2"].Status
			return nil
		})
		if status == "waiting_resource" {
			observedWaiting = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	wg.Wait()
	close(errCh)
	close(outCh)
	for err := range errCh {
		t.Fatalf("remote host shell error: %v", err)
	}
	if !observedWaiting {
		t.Fatal("expected sen-r2 to enter waiting_resource while sen-r1 held exclusive host lease")
	}
	outputs := 0
	for o := range outCh {
		if !strings.Contains(o, "fake-remote host=gpu-node-1 timeout=") {
			t.Fatalf("unexpected remote output:\n%s", o)
		}
		outputs++
	}
	if outputs != 2 {
		t.Fatalf("expected 2 remote outputs, got %d", outputs)
	}

	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 remaining host leases, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestShellContextCancelAndBackgroundSweep(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-can", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "cancel-task", Status: "running"},
	)

	// 1. Explicit context cancellation kills child process group and relinquishes lease.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(ws, "cancel-ready")); err == nil {
				cancel()
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		cancel()
	}()

	_, err := e.shell(ctx, Agent{ID: "sen-can"}, `sleep 30 & echo $! > cancel.pid; touch cancel-ready; wait`)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if raw, readErr := os.ReadFile(filepath.Join(ws, "cancel.pid")); readErr == nil {
		if gpid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil && gpid > 0 {
			if leaseProcessGroupAlive(gpid) {
				t.Fatalf("grandchild PID %d survived context cancellation", gpid)
			}
		}
	}
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 leases after cancellation, got %d", len(st.Leases))
		}
		return nil
	})

	// 2. Backgrounded child left behind by a normally exiting command is swept before release.
	out, err := e.shell(context.Background(), Agent{ID: "sen-can"}, `sleep 30 </dev/null >/dev/null 2>&1 & echo $! > bg.pid; echo done`)
	if err != nil {
		t.Fatalf("background sweep command failed: %v\n%s", err, out)
	}
	rawBG, err := os.ReadFile(filepath.Join(ws, "bg.pid"))
	if err != nil {
		t.Fatalf("read bg.pid: %v", err)
	}
	bgPID, err := strconv.Atoi(strings.TrimSpace(string(rawBG)))
	if err != nil || bgPID <= 0 {
		t.Fatalf("invalid bg.pid %q", string(rawBG))
	}
	if leaseProcessGroupAlive(bgPID) {
		t.Fatalf("backgrounded grandchild PID %d survived after lease release", bgPID)
	}
}

func TestShellReadOnlyGitStatusWorks(t *testing.T) {
	ws := t.TempDir()
	if err := exec.Command("git", "init", "-q", ws).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "jun-git-ro", Role: "junior", Status: "running", TaskID: "t-ro", Path: ws},
		&Task{ID: "t-ro", Title: "git-audit", Status: "running", ReadOnly: true},
	)

	out, err := e.shell(context.Background(), Agent{ID: "jun-git-ro"}, "git status --short")
	if err != nil {
		t.Fatalf("expected git status --short to succeed in READONLY mode: %v\n%s", err, out)
	}
	if !strings.Contains(out, "README.md") {
		t.Fatalf("expected README.md in git status output, got:\n%s", out)
	}

	// Verify recoverShellJobs method on *Engine works cleanly.
	if err := e.recoverShellJobs(); err != nil {
		t.Fatalf("recoverShellJobs: %v", err)
	}
}

func TestShellCanonicalSymlinkEscapeFromActiveProject(t *testing.T) {
	root := t.TempDir()
	projDir := filepath.Join(root, "proj")
	realSub := filepath.Join(projDir, "real-sub")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{realSub, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	escapeLink := filepath.Join(projDir, "escape-link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	nestedEscape := filepath.Join(realSub, "nested-escape")
	if err := os.Symlink(outsideDir, nestedEscape); err != nil {
		t.Fatalf("symlink nested escape: %v", err)
	}
	internalLink := filepath.Join(projDir, "internal-link")
	if err := os.Symlink(realSub, internalLink); err != nil {
		t.Fatalf("symlink internal: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{
		Projects: map[string]string{
			"app":   projDir,
			"other": outsideDir,
		},
	})
	if err := store.Update(func(st *State) error {
		st.Project = projDir
		return nil
	}); err != nil {
		t.Fatalf("set state project: %v", err)
	}

	// 1. Symlink escaping active st.Project must fail closed.
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-esc-state", Role: "senior", Status: "running", TaskID: "t1", Path: escapeLink},
		&Task{ID: "t1", Title: "esc", Status: "running"},
	)
	if _, err := e.shell(context.Background(), Agent{ID: "sen-esc-state"}, "pwd"); err == nil || !strings.Contains(err.Error(), "outside active project root") {
		t.Fatalf("expected symlink escape from st.Project to fail, got: %v", err)
	}

	// 2. Nested symlink escaping named policy project must fail closed.
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-esc-policy", Role: "senior", Status: "running", TaskID: "t2", Project: "app", Path: nestedEscape},
		&Task{ID: "t2", Title: "esc-pol", Status: "running", Project: "app"},
	)
	if _, err := e.shell(context.Background(), Agent{ID: "sen-esc-policy"}, "pwd"); err == nil || !strings.Contains(err.Error(), "outside active project root") {
		t.Fatalf("expected nested symlink escape from policy project to fail, got: %v", err)
	}

	// 3. Relative traversal escaping project must fail closed.
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-dotdot", Role: "senior", Status: "running", TaskID: "t3", Project: "app", Path: filepath.Join(realSub, "..", "..", "outside")},
		&Task{ID: "t3", Title: "dotdot", Status: "running", Project: "app"},
	)
	if _, err := e.shell(context.Background(), Agent{ID: "sen-dotdot"}, "pwd"); err == nil || !strings.Contains(err.Error(), "outside active project root") {
		t.Fatalf("expected .. escape from project to fail, got: %v", err)
	}

	// 4. Disagreeing agent vs task project bindings must fail closed.
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-mismatch", Role: "senior", Status: "running", TaskID: "t4", Project: "app", Path: realSub},
		&Task{ID: "t4", Title: "mismatch", Status: "running", Project: "other"},
	)
	if _, err := e.shell(context.Background(), Agent{ID: "sen-mismatch"}, "pwd"); err == nil || !strings.Contains(err.Error(), "disagrees with task project root") {
		t.Fatalf("expected agent/task project mismatch to fail, got: %v", err)
	}

	// 5. Internal symlink staying inside project must succeed and resolve cleanly.
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-internal", Role: "senior", Status: "running", TaskID: "t5", Project: "app", Path: internalLink},
		&Task{ID: "t5", Title: "internal", Status: "running", Project: "app"},
	)
	out, err := e.shell(context.Background(), Agent{ID: "sen-internal"}, "pwd")
	if err != nil {
		t.Fatalf("expected internal project symlink to succeed: %v\n%s", err, out)
	}
	canonSub, _ := leaseCanonicalPath(realSub)
	if !strings.Contains(out, canonSub) {
		t.Fatalf("expected cwd to be canonical %q, got:\n%s", canonSub, out)
	}
}

func TestShellPostAcquisitionRevalidation(t *testing.T) {
	waitForWaiting := func(t *testing.T, store *Store, agentID string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var status string
			_ = store.View(func(st *State) error {
				if ag := st.Agents[agentID]; ag != nil {
					status = ag.Status
				}
				return nil
			})
			if status == "waiting_resource" {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("agent %s did not enter waiting_resource in time", agentID)
	}

	t.Run("readonly_flipped_while_waiting", func(t *testing.T) {
		proj := t.TempDir()
		e, store := testNewShellEngine(t, Policy{})
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-holder", Role: "senior", Status: "running", TaskID: "t-hold", Project: proj, Path: proj},
			&Task{ID: "t-hold", Title: "hold", Status: "running", Project: proj},
		)
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-wait", Role: "senior", Status: "running", TaskID: "t-wait", Project: proj, Path: proj},
			&Task{ID: "t-wait", Title: "wait", Status: "running", Project: proj, ReadOnly: false},
		)

		h, err := leaseAcquire(context.Background(), store, leaseSpec{
			Owner: "sen-holder",
			Job:   "job-hold",
			Paths: []string{proj},
		})
		if err != nil {
			t.Fatalf("acquire holder lease: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, runErr := e.shell(context.Background(), Agent{ID: "sen-wait"}, "echo pwn > should-not-write.txt")
			errCh <- runErr
		}()

		waitForWaiting(t, store, "sen-wait")

		// Flip task to READONLY while sen-wait is blocked waiting for lease.
		if err := store.Update(func(st *State) error {
			st.Tasks["t-wait"].ReadOnly = true
			return nil
		}); err != nil {
			t.Fatalf("flip readonly: %v", err)
		}
		if err := h.release(); err != nil {
			t.Fatalf("release holder lease: %v", err)
		}

		gotErr := <-errCh
		if gotErr == nil || !strings.Contains(gotErr.Error(), "READONLY binding changed") {
			t.Fatalf("expected post-acquisition READONLY revalidation error, got: %v", gotErr)
		}
		if _, statErr := os.Stat(filepath.Join(proj, "should-not-write.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("command wrote file despite READONLY flip: statErr=%v", statErr)
		}
		_ = store.View(func(st *State) error {
			if len(st.Leases) != 0 {
				t.Fatalf("expected 0 leases after rejected revalidation, got %d", len(st.Leases))
			}
			return nil
		})
	})

	t.Run("task_binding_changed_while_waiting", func(t *testing.T) {
		proj := t.TempDir()
		e, store := testNewShellEngine(t, Policy{})
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-holder", Role: "senior", Status: "running", TaskID: "t-hold", Project: proj, Path: proj},
			&Task{ID: "t-hold", Title: "hold", Status: "running", Project: proj},
		)
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-wait", Role: "senior", Status: "running", TaskID: "t-old", Project: proj, Path: proj},
			&Task{ID: "t-old", Title: "old", Status: "running", Project: proj},
		)
		testSeedAgentAndTask(t, store, nil, &Task{ID: "t-new", Title: "new", Status: "running", Project: proj})

		h, err := leaseAcquire(context.Background(), store, leaseSpec{
			Owner: "sen-holder",
			Job:   "job-hold",
			Paths: []string{proj},
		})
		if err != nil {
			t.Fatalf("acquire holder lease: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, runErr := e.shell(context.Background(), Agent{ID: "sen-wait"}, "echo bad > task-changed.txt")
			errCh <- runErr
		}()

		waitForWaiting(t, store, "sen-wait")

		// Rebind agent to a different task while waiting.
		if err := store.Update(func(st *State) error {
			st.Agents["sen-wait"].TaskID = "t-new"
			return nil
		}); err != nil {
			t.Fatalf("rebind task: %v", err)
		}
		if err := h.release(); err != nil {
			t.Fatalf("release holder lease: %v", err)
		}

		gotErr := <-errCh
		if gotErr == nil || !strings.Contains(gotErr.Error(), "task binding changed") {
			t.Fatalf("expected task binding change error, got: %v", gotErr)
		}
		if _, statErr := os.Stat(filepath.Join(proj, "task-changed.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("command ran despite task rebinding")
		}
		_ = store.View(func(st *State) error {
			if len(st.Leases) != 0 {
				t.Fatalf("expected 0 leases after task rebinding rejection, got %d", len(st.Leases))
			}
			return nil
		})
	})

	t.Run("symlink_swap_while_waiting", func(t *testing.T) {
		root := t.TempDir()
		proj := filepath.Join(root, "proj")
		sub := filepath.Join(proj, "sub")
		outside := filepath.Join(root, "outside")
		for _, d := range []string{sub, outside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
		}

		e, store := testNewShellEngine(t, Policy{})
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-holder", Role: "senior", Status: "running", TaskID: "t-hold", Project: proj, Path: proj},
			&Task{ID: "t-hold", Title: "hold", Status: "running", Project: proj},
		)
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-wait", Role: "senior", Status: "running", TaskID: "t-wait", Project: proj, Path: sub},
			&Task{ID: "t-wait", Title: "wait", Status: "running", Project: proj},
		)

		h, err := leaseAcquire(context.Background(), store, leaseSpec{
			Owner: "sen-holder",
			Job:   "job-hold",
			Paths: []string{proj},
		})
		if err != nil {
			t.Fatalf("acquire holder lease: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			_, runErr := e.shell(context.Background(), Agent{ID: "sen-wait"}, "echo escaped > pwn.txt")
			errCh <- runErr
		}()

		waitForWaiting(t, store, "sen-wait")

		// Swap sub directory for a symlink pointing outside the active project while waiting.
		if err := os.Remove(sub); err != nil {
			t.Fatalf("remove sub: %v", err)
		}
		if err := os.Symlink(outside, sub); err != nil {
			t.Fatalf("symlink swap: %v", err)
		}
		if err := h.release(); err != nil {
			t.Fatalf("release holder lease: %v", err)
		}

		gotErr := <-errCh
		if gotErr == nil || !strings.Contains(gotErr.Error(), "outside active project root") {
			t.Fatalf("expected post-acquisition symlink escape rejection, got: %v", gotErr)
		}
		if _, statErr := os.Stat(filepath.Join(outside, "pwn.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("command wrote outside project via TOCTOU symlink swap")
		}
		_ = store.View(func(st *State) error {
			if len(st.Leases) != 0 {
				t.Fatalf("expected 0 leases after symlink swap rejection, got %d", len(st.Leases))
			}
			return nil
		})
	})
}

func TestShellLocalReadConfinementAndSkillsAndGoPath(t *testing.T) {
	// Fully isolated fake HOME + outside dir so real user files are never touched.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("EULER_SKILLS_DIR", "")

	outsideDir := t.TempDir()
	ws := t.TempDir()

	// Create synthetic user home credentials and env files that MUST be unreadable.
	secretFiles := map[string]string{
		filepath.Join(fakeHome, ".euler", "auth.json"):            `{"deepseek":"canary-secret-1"}`,
		filepath.Join(fakeHome, ".euler", "chatgpt", "auth.json"): `{"refresh_token":"canary-secret-2"}`,
		filepath.Join(fakeHome, ".bashrc"):                        "export SECRET_CANARY=bashrc-secret\n",
		filepath.Join(fakeHome, ".env"):                           "API_SECRET=dotenv-secret\n",
		filepath.Join(fakeHome, ".ssh", "id_rsa"):                 "PRIVATE-KEY-CANARY\n",
		filepath.Join(outsideDir, "other-secret.txt"):             "outside-secret-canary\n",
	}
	for p, content := range secretFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir secret parent: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write secret canary: %v", err)
		}
	}

	// Create synthetic global and project skills that MUST be readable (but global skill NOT writable).
	globalSkill := filepath.Join(fakeHome, ".euler", "skills", "demo-skill", "SKILL.md")
	globalSkillRef := filepath.Join(fakeHome, ".euler", "skills", "demo-skill", "references", "guide.md")
	localSkill := filepath.Join(ws, ".euler", "skills", "local-skill", "SKILL.md")
	for p, content := range map[string]string{
		globalSkill:    "---\nname: demo-skill\ndescription: demo\n---\nGLOBAL-SKILL-OK\n",
		globalSkillRef: "GLOBAL-SKILL-REF-OK\n",
		localSkill:     "---\nname: local-skill\ndescription: local\n---\nLOCAL-SKILL-OK\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir skill parent: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write skill: %v", err)
		}
	}

	// Plant malicious symlinks inside workspace and workspace skills pointing to home auth.json.
	wsSymlinkAttack := filepath.Join(ws, "steal-auth")
	if err := os.Symlink(filepath.Join(fakeHome, ".euler", "auth.json"), wsSymlinkAttack); err != nil {
		t.Fatalf("symlink attack: %v", err)
	}
	evilSkillDir := filepath.Join(ws, ".euler", "skills", "evil-skill")
	if err := os.MkdirAll(evilSkillDir, 0o755); err != nil {
		t.Fatalf("mkdir evil skill: %v", err)
	}
	evilSkillLink := filepath.Join(evilSkillDir, "SKILL.md")
	if err := os.Symlink(filepath.Join(fakeHome, ".euler", "auth.json"), evilSkillLink); err != nil {
		t.Fatalf("evil skill symlink: %v", err)
	}

	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-iso", Role: "senior", Status: "running", TaskID: "t1", Project: ws, Path: ws},
		&Task{ID: "t1", Title: "iso", Status: "running", Project: ws},
	)

	// 1. Verify sanitized PATH includes /usr/local/go/bin and ordinary ABI v1 reads/writes work.
	out, err := e.shell(context.Background(), Agent{ID: "sen-iso"}, `
set -eu
echo "PATH=$PATH"
mkdir -p dirA dirB
echo "hello" > dirA/file.txt
echo "world" >> dirA/file.txt
cp dirA/file.txt dirB/copy.txt
mv dirA/file.txt dirA/renamed.txt
cat dirA/renamed.txt
cat dirB/copy.txt
rm dirB/copy.txt
`)
	if err != nil {
		t.Fatalf("ordinary ABI1 reads/writes failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "/usr/local/go/bin") {
		t.Fatalf("expected /usr/local/go/bin in sanitized PATH, got:\n%s", out)
	}
	if !strings.Contains(out, "hello") || !strings.Contains(out, "world") {
		t.Fatalf("expected written/read contents, got:\n%s", out)
	}

	// 2. Verify Go toolchain works inside sandbox if /usr/local/go/bin/go is installed.
	if _, statErr := os.Stat("/usr/local/go/bin/go"); statErr == nil {
		if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/sandboxtest\n\ngo 1.21\n"), 0o644); err != nil {
			t.Fatalf("write go.mod: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "add_test.go"), []byte("package sandboxtest\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if 1+1 != 2 { t.Fail() } }\n"), 0o644); err != nil {
			t.Fatalf("write add_test.go: %v", err)
		}
		goOut, err := e.shell(context.Background(), Agent{ID: "sen-iso"}, "go version && go test -v ./...")
		if err != nil {
			t.Fatalf("expected go version and go test to work under Landlock ABI1: %v\n%s", err, goOut)
		}
		if !strings.Contains(goOut, "PASS") {
			t.Fatalf("expected go test PASS, got:\n%s", goOut)
		}
	}

	// 3. Verify global and local skill files are readable, while global skill dir is NOT writable.
	skillOut, err := e.shell(context.Background(), Agent{ID: "sen-iso"},
		fmt.Sprintf("cat %s && cat %s && cat %s",
			shellPOSIXQuote(globalSkill),
			shellPOSIXQuote(globalSkillRef),
			shellPOSIXQuote(localSkill),
		),
	)
	if err != nil {
		t.Fatalf("expected skill files to be readable: %v\n%s", err, skillOut)
	}
	for _, want := range []string{"GLOBAL-SKILL-OK", "GLOBAL-SKILL-REF-OK", "LOCAL-SKILL-OK"} {
		if !strings.Contains(skillOut, want) {
			t.Fatalf("expected %q in skill output, got:\n%s", want, skillOut)
		}
	}
	if _, err := e.shell(context.Background(), Agent{ID: "sen-iso"}, "echo tampered >> "+shellPOSIXQuote(globalSkill)); err == nil {
		t.Fatal("expected write to global skill file to be denied")
	}

	// 4. Verify ALL user home creds, env files, outside files, symlink attacks, and parent /proc environ are DENIED.
	blockedReads := []string{
		filepath.Join(fakeHome, ".euler", "auth.json"),
		filepath.Join(fakeHome, ".euler", "chatgpt", "auth.json"),
		filepath.Join(fakeHome, ".bashrc"),
		filepath.Join(fakeHome, ".env"),
		filepath.Join(fakeHome, ".ssh", "id_rsa"),
		filepath.Join(outsideDir, "other-secret.txt"),
		wsSymlinkAttack,
		evilSkillLink,
		fmt.Sprintf("/proc/%d/environ", os.Getpid()),
	}
	for _, target := range blockedReads {
		t.Run("deny_read_"+filepath.Base(target), func(t *testing.T) {
			out, err := e.shell(context.Background(), Agent{ID: "sen-iso"}, "cat "+shellPOSIXQuote(target))
			if err == nil {
				t.Fatalf("expected read of %q to be denied by Landlock, output:\n%s", target, out)
			}
			for _, canary := range []string{"canary-secret", "bashrc-secret", "dotenv-secret", "PRIVATE-KEY-CANARY", "outside-secret-canary"} {
				if strings.Contains(out, canary) {
					t.Fatalf("leaked secret %q from %q:\n%s", canary, target, out)
				}
			}
		})
	}
}

func TestShellRemoteCLIContractAndWorkdirMultiline(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "sk-remote-env-canary")
	t.Setenv("OPENCODE_API_KEY", "oc-remote-env-canary")

	// Reject wildcard "all", multi-host strings, empty/relative/root remote workdir.
	eVal, storeVal := testNewShellEngine(t, Policy{
		Hosts: []string{"all", "ALL", "gpu-1", "gpu-2"},
	})
	testSeedAgentAndTask(t, storeVal,
		&Agent{ID: "r-all", Role: "senior", Status: "running", TaskID: "t1", Host: "all", Path: "/srv/app"},
		&Task{ID: "t1", Title: "r", Status: "running"},
	)
	testSeedAgentAndTask(t, storeVal,
		&Agent{ID: "r-multi", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-1,gpu-2", Path: "/srv/app"},
		nil,
	)
	testSeedAgentAndTask(t, storeVal,
		&Agent{ID: "r-nopath", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-1", Path: ""},
		nil,
	)
	testSeedAgentAndTask(t, storeVal,
		&Agent{ID: "r-relpath", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-1", Path: "srv/app"},
		nil,
	)
	testSeedAgentAndTask(t, storeVal,
		&Agent{ID: "r-rootpath", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-1", Path: "/"},
		nil,
	)
	for _, id := range []string{"r-all", "r-multi", "r-nopath", "r-relpath", "r-rootpath"} {
		if _, err := eVal.shell(context.Background(), Agent{ID: id}, "echo hi"); err == nil {
			t.Errorf("expected remote agent %s to be rejected", id)
		}
	}

	// Build a local mock `remote` CLI that executes the command locally with sh -c,
	// validates `exec <host> <cmd> <timeout>`, verifies no secret env vars leak,
	// emits stderr noise, and formats SUMMARY + JSON array output (always CLI exit 0).
	tmp := t.TempDir()
	argLog := filepath.Join(tmp, "args.log")
	mockRemote := filepath.Join(tmp, "mock-remote")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, subprocess, sys

with open(%q, "w") as f:
    json.dump({"argv": sys.argv[1:], "has_deepseek": "DEEPSEEK_API_KEY" in os.environ, "has_opencode": "OPENCODE_API_KEY" in os.environ}, f)

if len(sys.argv) != 5 or sys.argv[1] != "exec":
    sys.stderr.write("usage: remote exec <host> <cmd> <timeout>\n")
    sys.exit(2)

host, cmd, timeout_s = sys.argv[2], sys.argv[3], int(sys.argv[4])
# Emit diagnostic stderr noise to ensure it does not corrupt stdout JSON parsing.
sys.stderr.write("remote-cli diagnostic notice\n")

proc = subprocess.run(["/bin/sh", "-c", cmd], capture_output=True, text=True, timeout=timeout_s)
status = "ok" if proc.returncode == 0 else "failed"
print("SUMMARY: " + json.dumps({host: status}))
print(json.dumps([{
    "system": host,
    "status": status,
    "exit_code": proc.returncode,
    "stdout": proc.stdout,
    "stderr": proc.stderr,
}]))
sys.exit(0)
`, argLog)
	if err := os.WriteFile(mockRemote, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock remote: %v", err)
	}

	origBin := shellRemoteBinary
	shellRemoteBinary = mockRemote
	t.Cleanup(func() { shellRemoteBinary = origBin })

	remoteWorkDir := filepath.Join(tmp, "remote-checkout")
	if err := os.MkdirAll(remoteWorkDir, 0o755); err != nil {
		t.Fatalf("mkdir remote-checkout: %v", err)
	}
	missingWorkDir := filepath.Join(tmp, "does-not-exist")
	canaryFile := filepath.Join(tmp, "should-never-exist")

	e, store := testNewShellEngine(t, Policy{Hosts: []string{"gpu-1"}})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-ok", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-1", Path: remoteWorkDir},
		&Task{ID: "t1", Title: "remote-ok", Status: "running"},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-missing", Role: "senior", Status: "running", TaskID: "t2", Host: "gpu-1", Path: missingWorkDir},
		&Task{ID: "t2", Title: "remote-missing", Status: "running"},
	)

	// 1. Existing workdir + multiline command succeeds and verifies argv & sanitized env.
	out, err := e.shell(context.Background(), Agent{ID: "sen-ok"}, "pwd\necho line-two\necho err-note >&2")
	if err != nil {
		t.Fatalf("expected multiline remote command in valid workdir to succeed: %v\n%s", err, out)
	}
	if !strings.Contains(out, remoteWorkDir) || !strings.Contains(out, "line-two") || !strings.Contains(out, "err-note") {
		t.Fatalf("unexpected remote multiline output:\n%s", out)
	}
	rawArgs, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("read arg log: %v", err)
	}
	if !strings.Contains(string(rawArgs), `"has_deepseek": false`) || !strings.Contains(string(rawArgs), `"has_opencode": false`) {
		t.Fatalf("remote CLI env leaked API keys: %s", string(rawArgs))
	}

	// 2. Non-existent workdir + multiline / semicolon / OR commands must fail on cd and NEVER execute body.
	for _, tc := range []struct {
		name string
		cmd  string
	}{
		{"multiline", "echo first > " + shellPOSIXQuote(canaryFile) + "\necho second > " + shellPOSIXQuote(canaryFile)},
		{"semicolon", "echo first; echo second > " + shellPOSIXQuote(canaryFile)},
		{"or_fallback", "false || echo fallback > " + shellPOSIXQuote(canaryFile)},
	} {
		t.Run("missing_cd_"+tc.name, func(t *testing.T) {
			out, err := e.shell(context.Background(), Agent{ID: "sen-missing"}, tc.cmd)
			if err == nil {
				t.Fatalf("expected failing cd to abort command, got nil error:\n%s", out)
			}
			if _, statErr := os.Stat(canaryFile); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("command body executed despite failed cd (%s)!", tc.name)
			}
			// Lease must be released cleanly because remote process exited with non-zero status.
			_ = store.View(func(st *State) error {
				if len(st.Leases) != 0 {
					t.Fatalf("expected 0 leases after clean remote exit, got %d", len(st.Leases))
				}
				return nil
			})
		})
	}

	// 3. Remote command returns exit 42 even though mock `remote` CLI exits 0 -> must report exit 42 and release lease.
	out, err = e.shell(context.Background(), Agent{ID: "sen-ok"}, "echo failing-step >&2\nexit 42")
	if err == nil || !strings.Contains(err.Error(), "status 42") {
		t.Fatalf("expected remote exit status 42 error, got err=%v\n%s", err, out)
	}
	if !strings.Contains(out, "exit_code: 42") || !strings.Contains(out, "failing-step") {
		t.Fatalf("expected exit_code 42 and stderr in output, got:\n%s", out)
	}
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 leases after clean remote failure exit, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestShellRemoteUncertainOrInterruptedRetainsRecoveryLease(t *testing.T) {
	runCase := func(t *testing.T, script string, cancelAfter time.Duration, shortTimeout bool, wantErrSub string) {
		t.Helper()
		tmp := t.TempDir()
		mockRemote := filepath.Join(tmp, "mock-remote")
		if err := os.WriteFile(mockRemote, []byte(script), 0o755); err != nil {
			t.Fatalf("write mock remote: %v", err)
		}

		origBin := shellRemoteBinary
		origTimeout := shellCommandTimeout
		origGrace := shellRemoteWaitGrace
		shellRemoteBinary = mockRemote
		if shortTimeout {
			shellCommandTimeout = 200 * time.Millisecond
			shellRemoteWaitGrace = 100 * time.Millisecond
		}
		t.Cleanup(func() {
			shellRemoteBinary = origBin
			shellCommandTimeout = origTimeout
			shellRemoteWaitGrace = origGrace
		})

		e, store := testNewShellEngine(t, Policy{Hosts: []string{"gpu-9"}})
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-1", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-9", Path: "/srv/proj"},
			&Task{ID: "t1", Title: "r1", Status: "running"},
		)
		testSeedAgentAndTask(t, store,
			&Agent{ID: "sen-2", Role: "senior", Status: "running", TaskID: "t2", Host: "gpu-9", Path: "/srv/proj"},
			&Task{ID: "t2", Title: "r2", Status: "running"},
		)

		ctx := context.Background()
		if cancelAfter > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			time.AfterFunc(cancelAfter, cancel)
			defer cancel()
		}

		_, err := e.shell(ctx, Agent{ID: "sen-1"}, "echo run")
		if err == nil {
			t.Fatalf("expected error containing %q, got nil", wantErrSub)
		}
		if wantErrSub != "" && !strings.Contains(err.Error(), wantErrSub) {
			t.Fatalf("expected error containing %q, got %q", wantErrSub, err.Error())
		}

		// Recovery lease MUST be retained and agent MUST be marked recovery.
		_ = store.View(func(st *State) error {
			l := st.Leases[leaseHostKey("gpu-9")]
			if l == nil {
				t.Fatalf("expected recovery lease for gpu-9 to be retained")
			}
			if l.Status != leaseStatusRecovery {
				t.Fatalf("expected lease status %q, got %q", leaseStatusRecovery, l.Status)
			}
			if st.Agents["sen-1"].Status != "recovery" {
				t.Fatalf("expected sen-1 status recovery, got %q", st.Agents["sen-1"].Status)
			}
			return nil
		})

		// Second agent MUST NOT silently acquire the host; must fail fast with errLeaseRecovery.
		_, err2 := e.shell(context.Background(), Agent{ID: "sen-2"}, "echo takeover")
		if !errors.Is(err2, errLeaseRecovery) {
			t.Fatalf("expected second agent to be blocked by errLeaseRecovery, got: %v", err2)
		}
	}

	t.Run("remote_status_timeout", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"gpu-9":"timeout"}\n'
printf '[{"system":"gpu-9","status":"timeout","exit_code":124,"stdout":"partial","stderr":""}]\n'
exit 0
`, 0, false, "timed out")
	})

	t.Run("remote_status_error", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"gpu-9":"error"}\n'
printf '[{"system":"gpu-9","status":"error","exit_code":255,"stdout":"","stderr":"connection reset"}]\n'
exit 0
`, 0, false, "remote execution error")
	})

	t.Run("context_cancelled_mid_remote", func(t *testing.T) {
		runCase(t, `#!/bin/sh
sleep 10
`, 150*time.Millisecond, false, "interrupted by cancellation")
	})

	t.Run("local_cli_wait_timeout", func(t *testing.T) {
		runCase(t, `#!/bin/sh
sleep 10
`, 0, true, "timed out")
	})

	t.Run("host_mismatch_in_json", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"other-host":"ok"}\n'
printf '[{"system":"other-host","status":"ok","exit_code":0,"stdout":"ok","stderr":""}]\n'
exit 0
`, 0, false, "host mismatch")
	})

	t.Run("multi_host_in_json", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"gpu-9":"ok"}\n'
printf '[{"system":"gpu-9","status":"ok","exit_code":0,"stdout":"","stderr":""},{"system":"gpu-8","status":"ok","exit_code":0,"stdout":"","stderr":""}]\n'
exit 0
`, 0, false, "returned 2 host results")
	})

	t.Run("summary_result_status_mismatch", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"gpu-9":"ok"}\n'
printf '[{"system":"gpu-9","status":"failed","exit_code":1,"stdout":"","stderr":""}]\n'
exit 0
`, 0, false, "disagrees with result status")
	})

	t.Run("malformed_output", func(t *testing.T) {
		runCase(t, `#!/bin/sh
echo "not-valid-summary-output"
exit 0
`, 0, false, "unexpected remote CLI header")
	})

	t.Run("cli_nonzero_with_ok_json", func(t *testing.T) {
		runCase(t, `#!/bin/sh
printf 'SUMMARY: {"gpu-9":"ok"}\n'
printf '[{"system":"gpu-9","status":"ok","exit_code":0,"stdout":"hi","stderr":""}]\n'
exit 1
`, 0, false, "exited with error")
	})
}

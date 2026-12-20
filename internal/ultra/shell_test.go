package ultra

import (
	"context"
	"errors"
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
	statusOut, err := e.shell(context.Background(), Agent{ID: "sen-env"}, "git status --short")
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
	fakeCLI := filepath.Join(tmp, "fake-ssh.sh")
	script := "#!/bin/sh\n" +
		"host=\"$1\"\n" +
		"rpath=\"$2\"\n" +
		"cmd=\"$3\"\n" +
		"echo \"fake-remote host=$host path=$rpath cmd=$cmd\"\n" +
		"sleep 0.25\n"
	if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ssh: %v", err)
	}

	origRemote := shellRemoteCmdFn
	shellRemoteCmdFn = func(host, remotePath, command string) (*exec.Cmd, error) {
		return exec.Command(fakeCLI, host, remotePath, command), nil
	}
	t.Cleanup(func() { shellRemoteCmdFn = origRemote })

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
		if !strings.Contains(o, "fake-remote host=gpu-node-1 path=/srv/proj") {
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

package ultra

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func testOpenLeaseStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func testSeedAgentAndTask(t *testing.T, store *Store, agent *Agent, task *Task) {
	t.Helper()
	if err := store.Update(func(st *State) error {
		if st.Agents == nil {
			st.Agents = make(map[string]*Agent)
		}
		if st.Tasks == nil {
			st.Tasks = make(map[string]*Task)
		}
		if agent != nil {
			cp := *agent
			st.Agents[cp.ID] = &cp
		}
		if task != nil {
			cp := *task
			st.Tasks[cp.ID] = &cp
		}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

func TestLeaseCanonicalPathAndOverlap(t *testing.T) {
	root := t.TempDir()
	realSub := filepath.Join(root, "repo", "sub")
	if err := os.MkdirAll(realSub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	linkPath := filepath.Join(root, "link-sub")
	if err := os.Symlink(realSub, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	canonRepo, err := leaseCanonicalPath(filepath.Join(root, "repo"))
	if err != nil {
		t.Fatalf("canonical repo: %v", err)
	}
	canonLink, err := leaseCanonicalPath(linkPath)
	if err != nil {
		t.Fatalf("canonical link: %v", err)
	}
	if !leasePathsOverlap(canonRepo, canonLink) {
		t.Fatalf("expected symlinked child %q to overlap parent %q", canonLink, canonRepo)
	}

	// Non-existent leaf beneath symlinked ancestor must still resolve symlink prefix.
	canonFuture, err := leaseCanonicalPath(filepath.Join(linkPath, "future", "file"))
	if err != nil {
		t.Fatalf("canonical future: %v", err)
	}
	if !leasePathsOverlap(canonRepo, canonFuture) {
		t.Fatalf("expected future child %q to overlap parent %q", canonFuture, canonRepo)
	}

	// Sibling prefix boundary must NOT falsely overlap.
	if leasePathsOverlap("/workspace/app", "/workspace/app-two") {
		t.Fatal("sibling paths /workspace/app and /workspace/app-two must not overlap")
	}
	if !leasePathsOverlap("/workspace/app", "/workspace/app/sub") {
		t.Fatal("parent and child must overlap")
	}
	if !leasePathsOverlap("/workspace/app/sub", "/workspace/app") {
		t.Fatal("child and parent must overlap")
	}
	if !leasePathsOverlap("/workspace/app", "/workspace/app") {
		t.Fatal("identical paths must overlap")
	}

	if _, err := leaseCanonicalPath("relative/path"); err == nil {
		t.Fatal("expected error for relative path")
	}
	if _, err := leaseCanonicalPath("/tmp/bad\x00path"); err == nil {
		t.Fatal("expected error for NUL byte in path")
	}
}

func TestLeaseAtomicWholeSetAndWaitingResource(t *testing.T) {
	store := testOpenLeaseStore(t)
	root := t.TempDir()
	p1 := filepath.Join(root, "ws1")
	p2 := filepath.Join(root, "ws2")
	for _, p := range []string{p1, p2} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	for _, id := range []string{"sen-a", "sen-b", "sen-c"} {
		testSeedAgentAndTask(t, store, &Agent{ID: id, Role: "senior", Status: "running", Path: p1}, nil)
	}

	// Agent A acquires {p1, host-1}.
	hA, err := leaseAcquire(context.Background(), store, leaseSpec{
		Owner: "sen-a",
		Job:   "job-a",
		Paths: []string{p1},
		Hosts: []string{"host-1"},
	})
	if err != nil {
		t.Fatalf("acquire A: %v", err)
	}

	// Agent B requests {p2, host-1} — host-1 is busy, so B must acquire NEITHER p2 nor host-1.
	ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelB()
	bDone := make(chan *leaseHandle, 1)
	bErr := make(chan error, 1)
	go func() {
		h, err := leaseAcquire(ctxB, store, leaseSpec{
			Owner: "sen-b",
			Job:   "job-b",
			Paths: []string{p2},
			Hosts: []string{"host-1"},
		})
		if err != nil {
			bErr <- err
			return
		}
		bDone <- h
	}()

	// Wait until Agent B is visibly in waiting_resource.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		_ = store.View(func(st *State) error {
			status = st.Agents["sen-b"].Status
			return nil
		})
		if status == "waiting_resource" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var statusB string
	var transcriptB []Line
	_ = store.View(func(st *State) error {
		statusB = st.Agents["sen-b"].Status
		transcriptB = append(transcriptB, st.Agents["sen-b"].Transcript...)
		return nil
	})
	if statusB != "waiting_resource" {
		t.Fatalf("expected sen-b status waiting_resource, got %q", statusB)
	}
	if len(transcriptB) == 0 || transcriptB[len(transcriptB)-1].Kind != "status" {
		t.Fatalf("expected status transcript line for waiting_resource, got %+v", transcriptB)
	}

	// Because B's acquisition is atomic whole-set, C MUST be able to acquire p2 right now!
	hC, err := leaseAcquire(context.Background(), store, leaseSpec{
		Owner: "sen-c",
		Job:   "job-c",
		Paths: []string{p2},
	})
	if err != nil {
		t.Fatalf("expected atomic non-holding so sen-c can acquire p2: %v", err)
	}

	// Release A (frees host-1, but p2 is still held by C -> B must still wait).
	if err := hA.release(); err != nil {
		t.Fatalf("release A: %v", err)
	}
	select {
	case <-bDone:
		t.Fatal("sen-b acquired prematurely while p2 still held by sen-c")
	case err := <-bErr:
		t.Fatalf("unexpected sen-b error: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Release C -> now both p2 and host-1 are free -> B must acquire both atomically!
	if err := hC.release(); err != nil {
		t.Fatalf("release C: %v", err)
	}
	var hB *leaseHandle
	select {
	case hB = <-bDone:
	case err := <-bErr:
		t.Fatalf("sen-b failed: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sen-b to acquire whole set")
	}
	defer func() { _ = hB.release() }()

	_ = store.View(func(st *State) error {
		if st.Agents["sen-b"].Status != "running" {
			t.Errorf("expected sen-b restored to running, got %q", st.Agents["sen-b"].Status)
		}
		if len(st.Leases) != 2 {
			t.Errorf("expected 2 leases held by sen-b, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestLeaseDeadlockFreeABBA(t *testing.T) {
	store := testOpenLeaseStore(t)
	root := t.TempDir()
	pA := filepath.Join(root, "a")
	pB := filepath.Join(root, "b")
	for _, p := range []string{pA, pB} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	const workers = 8
	const iters = 6
	for i := 0; i < workers; i++ {
		id := "w-" + string(rune('a'+i))
		testSeedAgentAndTask(t, store, &Agent{ID: id, Role: "senior", Status: "running", Path: pA}, nil)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "w-" + string(rune('a'+idx))
			for j := 0; j < iters; j++ {
				var spec leaseSpec
				switch (idx + j) % 3 {
				case 0:
					spec = leaseSpec{Owner: id, Job: newID(), Paths: []string{pA, pB}}
				case 1:
					spec = leaseSpec{Owner: id, Job: newID(), Paths: []string{pB, pA}, Hosts: []string{"h1"}}
				default:
					spec = leaseSpec{Owner: id, Job: newID(), Paths: []string{pA}, Hosts: []string{"h1"}}
				}
				h, err := leaseAcquire(ctx, store, spec)
				if err != nil {
					errCh <- err
					return
				}
				time.Sleep(2 * time.Millisecond)
				if err := h.release(); err != nil {
					errCh <- err
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("AB/BA deadlock or lease error: %v", err)
	}

	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected 0 remaining leases, got %d", len(st.Leases))
		}
		return nil
	})
}

func TestLeaseCancelWhileWaitingRestoresStatus(t *testing.T) {
	store := testOpenLeaseStore(t)
	ws := t.TempDir()
	testSeedAgentAndTask(t, store, &Agent{ID: "a1", Role: "senior", Status: "running", Path: ws}, nil)
	testSeedAgentAndTask(t, store, &Agent{ID: "a2", Role: "senior", Status: "running", Path: ws}, nil)

	h1, err := leaseAcquire(context.Background(), store, leaseSpec{
		Owner: "a1",
		Job:   "j1",
		Paths: []string{ws},
	})
	if err != nil {
		t.Fatalf("acquire a1: %v", err)
	}
	defer func() { _ = h1.release() }()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	_, err = leaseAcquire(ctx, store, leaseSpec{
		Owner: "a2",
		Job:   "j2",
		Paths: []string{ws},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	_ = store.View(func(st *State) error {
		if st.Agents["a2"].Status != "running" {
			t.Fatalf("expected a2 restored from waiting_resource to running, got %q", st.Agents["a2"].Status)
		}
		return nil
	})
}

func TestLeaseRecoveryBlocksFastWithoutHang(t *testing.T) {
	store := testOpenLeaseStore(t)
	ws := t.TempDir()
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	canonWS, _ := leaseCanonicalPath(ws)

	testSeedAgentAndTask(t, store, &Agent{ID: "sen-new", Role: "senior", Status: "running", Path: sub}, nil)
	if err := store.Update(func(st *State) error {
		st.Leases[leasePathKey(canonWS)] = &Lease{
			Owner:   "sen-old",
			Path:    canonWS,
			Job:     "job-orphan",
			Status:  leaseStatusRecovery,
			PID:     12345,
			Updated: now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed recovery lease: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := leaseAcquire(ctx, store, leaseSpec{
		Owner: "sen-new",
		Job:   "job-new",
		Paths: []string{sub},
	})
	if !errors.Is(err, errLeaseRecovery) {
		t.Fatalf("expected errLeaseRecovery fail-fast, got %v", err)
	}
}

func TestRecoverPersistedJobs(t *testing.T) {
	store := testOpenLeaseStore(t)
	root := t.TempDir()
	wsDead := filepath.Join(root, "dead")
	wsLive := filepath.Join(root, "live")
	wsLaunching := filepath.Join(root, "launching")
	wsAcquired := filepath.Join(root, "acquired")
	for _, p := range []string{wsDead, wsLive, wsLaunching, wsAcquired} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	// Spawn a short-lived exited process to obtain a guaranteed-dead PID.
	deadCmd := exec.Command("true")
	if err := deadCmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	deadPID := deadCmd.Process.Pid

	// Spawn an isolated live process in its own process group to simulate a real orphan.
	liveCmd := exec.Command("sleep", "30")
	liveCmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := liveCmd.Start(); err != nil {
		t.Fatalf("start live sleep: %v", err)
	}
	livePID := liveCmd.Process.Pid
	t.Cleanup(func() {
		_ = leaseTerminateProcessGroup(livePID, 100*time.Millisecond, time.Second)
		_ = liveCmd.Wait()
	})

	for _, id := range []string{"ag-dead", "ag-live", "ag-launch", "ag-acq", "ag-remote", "ag-wait"} {
		stName := "running"
		if id == "ag-wait" {
			stName = "waiting_resource"
		}
		testSeedAgentAndTask(t, store, &Agent{ID: id, Role: "senior", Status: stName, Path: root}, nil)
	}

	if err := store.Update(func(st *State) error {
		ts := now()
		st.Leases[leasePathKey(wsDead)] = &Lease{
			Owner: "ag-dead", Path: wsDead, Job: "job-dead", Status: leaseStatusRunning, PID: deadPID, Updated: ts,
		}
		st.Leases[leasePathKey(wsLive)] = &Lease{
			Owner: "ag-live", Path: wsLive, Job: "job-live", Status: leaseStatusRunning, PID: livePID, Updated: ts,
		}
		st.Leases[leasePathKey(wsLaunching)] = &Lease{
			Owner: "ag-launch", Path: wsLaunching, Job: "job-launch", Status: leaseStatusLaunching, PID: 0, Updated: ts,
		}
		st.Leases[leasePathKey(wsAcquired)] = &Lease{
			Owner: "ag-acq", Path: wsAcquired, Job: "job-acq", Status: leaseStatusAcquired, PID: 0, Updated: ts,
		}
		st.Leases[leaseHostKey("prod-box")] = &Lease{
			Owner: "ag-remote", Host: "prod-box", Job: "job-remote", Status: leaseStatusRunning, PID: deadPID, Updated: ts,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed persisted leases: %v", err)
	}

	if err := recoverPersistedJobs(store); err != nil {
		t.Fatalf("recoverPersistedJobs: %v", err)
	}

	_ = store.View(func(st *State) error {
		// Dead local PID and pre-launch acquired leases must be released.
		if _, exists := st.Leases[leasePathKey(wsDead)]; exists {
			t.Error("expected dead local PID lease to be released")
		}
		if _, exists := st.Leases[leasePathKey(wsAcquired)]; exists {
			t.Error("expected pre-launch acquired lease to be released")
		}

		// Live orphan, launching-window, and remote leases must be retained in recovery.
		for _, k := range []string{
			leasePathKey(wsLive),
			leasePathKey(wsLaunching),
			leaseHostKey("prod-box"),
		} {
			l := st.Leases[k]
			if l == nil {
				t.Errorf("expected potential-orphan lease %q to be retained", k)
			} else if l.Status != leaseStatusRecovery {
				t.Errorf("expected lease %q status recovery, got %q", k, l.Status)
			}
		}

		// Every affected agent must be marked recovery with zero auto-retries in inbox.
		for _, id := range []string{"ag-dead", "ag-live", "ag-launch", "ag-acq", "ag-remote", "ag-wait"} {
			ag := st.Agents[id]
			if ag.Status != "recovery" {
				t.Errorf("agent %s status = %q, want recovery", id, ag.Status)
			}
			if len(ag.Inbox) != 0 {
				t.Errorf("agent %s must not have auto-retried inbox items, got %d", id, len(ag.Inbox))
			}
			if len(ag.Transcript) == 0 {
				t.Errorf("agent %s expected reconciliation transcript notice", id)
			}
		}
		return nil
	})

	// Second invocation must be idempotent (no duplicate transcript spam).
	var beforeCount int
	_ = store.View(func(st *State) error {
		beforeCount = len(st.Agents["ag-live"].Transcript)
		return nil
	})
	if err := recoverPersistedJobs(store); err != nil {
		t.Fatalf("second recoverPersistedJobs: %v", err)
	}
	_ = store.View(func(st *State) error {
		if got := len(st.Agents["ag-live"].Transcript); got != beforeCount {
			t.Errorf("expected idempotent recovery transcript count %d, got %d", beforeCount, got)
		}
		return nil
	})
}

func TestLeaseValidateHostRejectsWildcardAndMultiHost(t *testing.T) {
	// Even if policy.Hosts mistakenly includes "all", it must never be accepted.
	allowlist := []string{"all", "ALL", "gpu-node-1", "build.box_01"}

	if err := leaseValidateHost("gpu-node-1", allowlist); err != nil {
		t.Fatalf("expected valid allowlisted host to pass: %v", err)
	}
	if err := leaseValidateHost("build.box_01", allowlist); err != nil {
		t.Fatalf("expected valid allowlisted host with dots/underscores to pass: %v", err)
	}

	rejected := []string{
		"",
		"all",
		"ALL",
		"All",
		"gpu-node-1,build.box_01",
		"gpu-node-1 build.box_01",
		"gpu-node-1;id",
		"*",
		"-gpu-node-1",
		"gpu-node-1/sub",
		"unlisted-host",
	}
	for _, host := range rejected {
		if err := leaseValidateHost(host, allowlist); err == nil {
			t.Errorf("expected host %q to be rejected", host)
		}
	}

	// leaseAcquire must also reject "all" and multi-host strings directly.
	store := testOpenLeaseStore(t)
	testSeedAgentAndTask(t, store, &Agent{ID: "sen-h", Role: "senior", Status: "running"}, nil)
	for _, badHost := range []string{"all", "ALL", "h1,h2", "h1 h2"} {
		if _, err := leaseAcquire(context.Background(), store, leaseSpec{
			Owner: "sen-h",
			Job:   "job-" + badHost,
			Hosts: []string{badHost},
		}); err == nil {
			t.Errorf("expected leaseAcquire to reject host %q", badHost)
		}
	}
}

func TestLeasePathWithin(t *testing.T) {
	if !leasePathWithin("/workspace/app", "/workspace/app") {
		t.Error("exact root must be within itself")
	}
	if !leasePathWithin("/workspace/app", "/workspace/app/sub/dir") {
		t.Error("child must be within root")
	}
	if leasePathWithin("/workspace/app", "/workspace/app-other") {
		t.Error("sibling with shared prefix must NOT be within root")
	}
	if leasePathWithin("/workspace/app", "/workspace") {
		t.Error("parent must NOT be within child")
	}
	if leasePathWithin("/workspace/app", "relative/sub") {
		t.Error("relative path must NOT be within root")
	}
}

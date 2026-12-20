package ultra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func phaseTestNewEngine(t *testing.T, policy Policy) (*Engine, *Store) {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &Engine{
		store:  store,
		policy: policy,
	}, store
}

func phaseTestSeed(t *testing.T, store *Store, ag *Agent, task *Task) {
	t.Helper()
	if err := store.Update(func(st *State) error {
		if st.Agents == nil {
			st.Agents = make(map[string]*Agent)
		}
		if st.Tasks == nil {
			st.Tasks = make(map[string]*Task)
		}
		if ag != nil {
			cp := *ag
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

func phaseTestWaitStatus(t *testing.T, store *Store, agentID, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var got string
	for time.Now().Before(deadline) {
		_ = store.View(func(st *State) error {
			if ag := st.Agents[agentID]; ag != nil {
				got = ag.Status
			}
			return nil
		})
		if got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for agent %q status %q (last=%q)", agentID, want, got)
}

func phaseTestAgentStatus(t *testing.T, store *Store, agentID string) (string, []Line) {
	t.Helper()
	var (
		status     string
		transcript []Line
	)
	if err := store.View(func(st *State) error {
		if ag := st.Agents[agentID]; ag != nil {
			status = ag.Status
			transcript = append(transcript, ag.Transcript...)
		}
		return nil
	}); err != nil {
		t.Fatalf("view agent %q: %v", agentID, err)
	}
	return status, transcript
}

func TestPhaseHybridEditReservationAcrossCommandsAndEndEdit(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-a", Role: "senior", Status: "running", TaskID: "t-a", Path: repo},
		&Task{ID: "t-a", Title: "edit-repo", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-b", Role: "senior", Status: "running", TaskID: "t-b", Path: sub},
		&Task{ID: "t-b", Title: "edit-sub", Status: "running"},
	)

	// First write command acquires edit reservation and releases physical DB lease after shell.
	if out, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-a"}, "echo step1 > log.txt"); err != nil {
		t.Fatalf("sen-a cmd1 failed: %v\n%s", err, out)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-a"); !ok {
		t.Fatal("expected sen-a to retain in-memory edit reservation after first write command")
	}
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 0 {
			t.Fatalf("expected physical DB lease released after shell, got %d leases", len(st.Leases))
		}
		return nil
	})

	// Overlapping agent sen-b must block in waiting_resource while sen-a holds the edit reservation.
	bDone := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-b"}, "echo from-b > sub.txt")
		bDone <- err
	}()

	phaseTestWaitStatus(t, store, "sen-b", "waiting_resource", 2*time.Second)
	_, transcriptB := phaseTestAgentStatus(t, store, "sen-b")
	if len(transcriptB) == 0 || transcriptB[len(transcriptB)-1].Kind != "status" {
		t.Fatalf("expected waiting_resource status line for sen-b, got %+v", transcriptB)
	}

	// Same owner sen-a runs a second command, a non-zero exit command, and a third command
	// without blocking itself while sen-b remains blocked.
	if out, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-a"}, "echo step2 >> log.txt"); err != nil {
		t.Fatalf("sen-a cmd2 failed: %v\n%s", err, out)
	}
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-a"}, "false"); err == nil {
		t.Fatal("expected non-zero exit error from false")
	}
	if _, ok := e.edits.phaseOwnerPath("sen-a"); !ok {
		t.Fatal("expected sen-a to keep edit reservation across non-zero bash exit code")
	}
	if out, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-a"}, "echo step3 >> log.txt"); err != nil {
		t.Fatalf("sen-a cmd3 failed: %v\n%s", err, out)
	}

	select {
	case err := <-bDone:
		t.Fatalf("sen-b unblocked prematurely before endEdit(sen-a): err=%v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Releasing sen-a's edit reservation unblocks sen-b and restores its DB status.
	e.endEdit("sen-a")

	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("sen-b failed after unblock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sen-b after endEdit(sen-a)")
	}

	statusB, _ := phaseTestAgentStatus(t, store, "sen-b")
	if statusB != "running" {
		t.Fatalf("expected sen-b status restored to running, got %q", statusB)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-a"); ok {
		t.Fatal("expected sen-a reservation released after endEdit")
	}
	if _, ok := e.edits.phaseOwnerPath("sen-b"); !ok {
		t.Fatal("expected sen-b to hold edit reservation until its endEdit")
	}
	e.endEdit("sen-b")
	if _, ok := e.edits.phaseOwnerPath("sen-b"); ok {
		t.Fatal("expected sen-b reservation released after endEdit")
	}

	data, err := os.ReadFile(filepath.Join(repo, "log.txt"))
	if err != nil {
		t.Fatalf("read log.txt: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "step1\nstep2\nstep3" {
		t.Fatalf("unexpected log.txt contents: %q", got)
	}
	subData, err := os.ReadFile(filepath.Join(sub, "sub.txt"))
	if err != nil || strings.TrimSpace(string(subData)) != "from-b" {
		t.Fatalf("expected sub.txt from sen-b, err=%v data=%q", err, string(subData))
	}
}

func TestPhaseIndependentNonOverlappingPathsRunConcurrently(t *testing.T) {
	root := t.TempDir()
	ws1 := filepath.Join(root, "app")
	ws2 := filepath.Join(root, "app-two")
	ws3 := filepath.Join(root, "other")
	for _, d := range []string{ws1, ws2, ws3} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-1", Role: "senior", Status: "running", TaskID: "t1", Path: ws1},
		&Task{ID: "t1", Title: "t1", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-2", Role: "senior", Status: "running", TaskID: "t2", Path: ws2},
		&Task{ID: "t2", Title: "t2", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-3", Role: "senior", Status: "running", TaskID: "t3", Path: ws3},
		&Task{ID: "t3", Title: "t3", Status: "running"},
	)

	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-1"}, "echo one > f.txt"); err != nil {
		t.Fatalf("sen-1: %v", err)
	}
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-2"}, "echo two > f.txt"); err != nil {
		t.Fatalf("sen-2: %v", err)
	}
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-3"}, "echo three > f.txt"); err != nil {
		t.Fatalf("sen-3: %v", err)
	}

	for _, id := range []string{"sen-1", "sen-2", "sen-3"} {
		if _, ok := e.edits.phaseOwnerPath(id); !ok {
			t.Fatalf("expected %s to hold independent edit reservation", id)
		}
	}

	// Releasing sen-1 must not affect sen-2 or sen-3.
	e.endEdit("sen-1")
	if _, ok := e.edits.phaseOwnerPath("sen-1"); ok {
		t.Fatal("expected sen-1 released")
	}
	if _, ok := e.edits.phaseOwnerPath("sen-2"); !ok {
		t.Fatal("expected sen-2 still reserved")
	}
	if _, ok := e.edits.phaseOwnerPath("sen-3"); !ok {
		t.Fatal("expected sen-3 still reserved")
	}
	e.endEdit("sen-2")
	e.endEdit("sen-3")
}

func TestPhaseSymlinkOverlapBlocked(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	sub := filepath.Join(repo, "sub")
	linkSub := filepath.Join(root, "link-sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(sub, linkSub); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-repo", Role: "senior", Status: "running", TaskID: "t1", Path: repo},
		&Task{ID: "t1", Title: "t1", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "jun-link", Role: "junior", Status: "running", TaskID: "t2", Path: linkSub},
		&Task{ID: "t2", Title: "t2", Status: "running"},
	)

	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-repo"}, "echo ok > a.txt"); err != nil {
		t.Fatalf("sen-repo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "jun-link"}, "echo ok > b.txt")
		done <- err
	}()

	phaseTestWaitStatus(t, store, "jun-link", "waiting_resource", 2*time.Second)
	e.endEdit("sen-repo")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("jun-link failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for jun-link")
	}
	e.endEdit("jun-link")
}

func TestPhaseReadOnlyBlockedDuringEditAndNoRetentionAfterShell(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sub, "info.txt"), []byte("hello-ro\n"), 0o644); err != nil {
		t.Fatalf("write info.txt: %v", err)
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-w", Role: "senior", Status: "running", TaskID: "t-w", Path: repo},
		&Task{ID: "t-w", Title: "write", Status: "running", ReadOnly: false},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "jun-ro", Role: "junior", Status: "running", TaskID: "t-ro", Path: sub},
		&Task{ID: "t-ro", Title: "audit", Status: "running", ReadOnly: true},
	)

	// Writer holds edit reservation; readonly command must block in waiting_resource.
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-w"}, "echo v1 > state.txt"); err != nil {
		t.Fatalf("sen-w write: %v", err)
	}

	roOut := make(chan string, 1)
	roErr := make(chan error, 1)
	go func() {
		out, err := e.runBoundCommand(context.Background(), Agent{ID: "jun-ro"}, "cat info.txt")
		if err != nil {
			roErr <- err
			return
		}
		roOut <- out
	}()

	phaseTestWaitStatus(t, store, "jun-ro", "waiting_resource", 2*time.Second)

	select {
	case <-roOut:
		t.Fatal("readonly command completed while writer still held edit reservation")
	case err := <-roErr:
		t.Fatalf("unexpected readonly error: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Releasing writer unblocks readonly; readonly holds NO reservation after shell returns.
	e.endEdit("sen-w")

	select {
	case err := <-roErr:
		t.Fatalf("jun-ro failed: %v", err)
	case out := <-roOut:
		if !strings.Contains(out, "hello-ro") {
			t.Fatalf("expected hello-ro in output, got %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for jun-ro")
	}

	statusRO, _ := phaseTestAgentStatus(t, store, "jun-ro")
	if statusRO != "running" {
		t.Fatalf("expected jun-ro status restored to running, got %q", statusRO)
	}
	if _, ok := e.edits.phaseOwnerPath("jun-ro"); ok {
		t.Fatal("readonly agent must not retain edit reservation after shell")
	}

	// Writer can immediately acquire without calling endEdit(jun-ro).
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-w"}, "echo v2 > state.txt"); err != nil {
		t.Fatalf("sen-w second write after ro: %v", err)
	}

	// If sen-w is steered to READONLY mid-turn, running a readonly command must
	// not self-deadlock and must release its prior write reservation.
	if err := store.Update(func(st *State) error {
		st.Tasks["t-w"].ReadOnly = true
		return nil
	}); err != nil {
		t.Fatalf("flip task readonly: %v", err)
	}
	if out, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-w"}, "cat state.txt"); err != nil || !strings.Contains(out, "v2") {
		t.Fatalf("steered readonly command failed: err=%v out=%q", err, out)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-w"); ok {
		t.Fatal("expected sen-w write reservation cleared after switching to readonly")
	}
}

func TestPhaseReadOnlyInFlightBlocksWriterUntilShellFinishes(t *testing.T) {
	ws := t.TempDir()
	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "jun-ro", Role: "junior", Status: "running", TaskID: "t-ro", Path: ws},
		&Task{ID: "t-ro", Title: "ro", Status: "running", ReadOnly: true},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-w", Role: "senior", Status: "running", TaskID: "t-w", Path: ws},
		&Task{ID: "t-w", Title: "w", Status: "running", ReadOnly: false},
	)

	roDone := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "jun-ro"}, "sleep 0.25 && echo ro-done")
		roDone <- err
	}()

	// Wait until jun-ro holds its physical DB lease (in-flight).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var running bool
		_ = store.View(func(st *State) error {
			for _, l := range st.Leases {
				if l != nil && l.Owner == "jun-ro" {
					running = true
				}
			}
			return nil
		})
		if running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	wDone := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-w"}, "echo wrote > out.txt")
		wDone <- err
	}()

	phaseTestWaitStatus(t, store, "sen-w", "waiting_resource", 2*time.Second)

	if err := <-roDone; err != nil {
		t.Fatalf("jun-ro failed: %v", err)
	}
	select {
	case err := <-wDone:
		if err != nil {
			t.Fatalf("sen-w failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sen-w after jun-ro finished")
	}

	statusW, _ := phaseTestAgentStatus(t, store, "sen-w")
	if statusW != "running" {
		t.Fatalf("expected sen-w restored to running, got %q", statusW)
	}
	e.endEdit("sen-w")
}

func TestPhaseWaiterCancellationAndPausedAbortRestoreCleanly(t *testing.T) {
	ws := t.TempDir()
	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-hold", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "hold", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-cancel", Role: "senior", Status: "running", TaskID: "t2", Path: ws},
		&Task{ID: "t2", Title: "cancel", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "jun-ro-cancel", Role: "junior", Status: "running", TaskID: "t3", Path: ws},
		&Task{ID: "t3", Title: "ro-cancel", Status: "running", ReadOnly: true},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-pause", Role: "senior", Status: "running", TaskID: "t4", Path: ws},
		&Task{ID: "t4", Title: "pause", Status: "running"},
	)

	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-hold"}, "echo hi > a.txt"); err != nil {
		t.Fatalf("sen-hold: %v", err)
	}

	ctxW, cancelW := context.WithCancel(context.Background())
	wErr := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(ctxW, Agent{ID: "sen-cancel"}, "echo nope")
		wErr <- err
	}()

	ctxR, cancelR := context.WithCancel(context.Background())
	rErr := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(ctxR, Agent{ID: "jun-ro-cancel"}, "ls")
		rErr <- err
	}()

	pErr := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-pause"}, "echo paused")
		pErr <- err
	}()

	phaseTestWaitStatus(t, store, "sen-cancel", "waiting_resource", 2*time.Second)
	phaseTestWaitStatus(t, store, "jun-ro-cancel", "waiting_resource", 2*time.Second)
	phaseTestWaitStatus(t, store, "sen-pause", "waiting_resource", 2*time.Second)

	cancelW()
	cancelR()

	if err := <-wErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for sen-cancel, got %v", err)
	}
	if err := <-rErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for jun-ro-cancel, got %v", err)
	}

	if st, _ := phaseTestAgentStatus(t, store, "sen-cancel"); st != "running" {
		t.Fatalf("expected sen-cancel restored to running, got %q", st)
	}
	if st, _ := phaseTestAgentStatus(t, store, "jun-ro-cancel"); st != "running" {
		t.Fatalf("expected jun-ro-cancel restored to running, got %q", st)
	}

	// Pausing sen-pause in DB while blocked must abort waiting without clobbering paused status.
	if err := store.Update(func(st *State) error {
		st.Agents["sen-pause"].Status = "paused"
		return nil
	}); err != nil {
		t.Fatalf("pause sen-pause: %v", err)
	}

	select {
	case err := <-pErr:
		if err == nil || !strings.Contains(err.Error(), "paused") {
			t.Fatalf("expected paused error for sen-pause, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for paused agent to abort")
	}

	if st, _ := phaseTestAgentStatus(t, store, "sen-pause"); st != "paused" {
		t.Fatalf("expected sen-pause to remain paused, got %q", st)
	}

	e.endEdit("sen-hold")
	e.edits.mu.Lock()
	if len(e.edits.owners) != 0 || len(e.edits.readers) != 0 || len(e.edits.pendingWriters) != 0 {
		t.Fatalf("expected empty editReservations after cleanup, got owners=%d readers=%d pending=%d",
			len(e.edits.owners), len(e.edits.readers), len(e.edits.pendingWriters))
	}
	e.edits.mu.Unlock()
}

func TestPhasePreconditionsAndIdleAgentsHoldNoResources(t *testing.T) {
	ws := t.TempDir()
	e, store := phaseTestNewEngine(t, Policy{})

	phaseTestSeed(t, store,
		&Agent{ID: "sen-idle", Role: "senior", Status: "idle", TaskID: "t1", Path: ws},
		&Task{ID: "t1", Title: "active", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-waituser", Role: "senior", Status: "waiting_user", TaskID: "t1", Path: ws},
		nil,
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-waitpeer", Role: "senior", Status: "waiting_peer", TaskID: "t1", Path: ws},
		nil,
	)
	phaseTestSeed(t, store,
		&Agent{ID: "leader", Role: "leader", Status: "running", TaskID: "t1", Path: ws},
		nil,
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-notask", Role: "senior", Status: "running", Path: ws},
		nil,
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-run", Role: "senior", Status: "running", TaskID: "t1", Path: ws},
		nil,
	)

	cases := []struct {
		id  string
		cmd string
	}{
		{"sen-idle", "echo hi"},
		{"sen-waituser", "echo hi"},
		{"sen-waitpeer", "echo hi"},
		{"leader", "echo hi"},
		{"sen-notask", "echo hi"},
		{"sen-run", "   "},
	}
	for _, tc := range cases {
		if _, err := e.runBoundCommand(context.Background(), Agent{ID: tc.id}, tc.cmd); err == nil {
			t.Fatalf("expected precondition failure for agent=%q cmd=%q", tc.id, tc.cmd)
		}
		if _, ok := e.edits.phaseOwnerPath(tc.id); ok {
			t.Fatalf("agent %q must not hold edit reservation after precondition failure", tc.id)
		}
	}

	// Recovery lease in DB must fail closed and leave no in-memory edit reservation.
	canonWS, err := leaseCanonicalPath(ws)
	if err != nil {
		t.Fatalf("canonical ws: %v", err)
	}
	if err := store.Update(func(st *State) error {
		if st.Leases == nil {
			st.Leases = make(map[string]*Lease)
		}
		st.Leases[leasePathKey(canonWS)] = &Lease{
			Owner:  "crashed-agent",
			Path:   canonWS,
			Job:    "job-old",
			Status: leaseStatusRecovery,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed recovery lease: %v", err)
	}

	_, err = e.runBoundCommand(context.Background(), Agent{ID: "sen-run"}, "echo hi")
	if !errors.Is(err, errLeaseRecovery) {
		t.Fatalf("expected errLeaseRecovery, got %v", err)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-run"); ok {
		t.Fatal("sen-run must not retain edit reservation when DB lease is in recovery")
	}

	// Clean up recovery lease and verify mid-command cancellation also releases reservation.
	if err := store.Update(func(st *State) error {
		delete(st.Leases, leasePathKey(canonWS))
		return nil
	}); err != nil {
		t.Fatalf("clear recovery lease: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := e.runBoundCommand(ctx, Agent{ID: "sen-run"}, "sleep 5"); err == nil {
		t.Fatal("expected cancellation error from sleep 5")
	}
	if _, ok := e.edits.phaseOwnerPath("sen-run"); ok {
		t.Fatal("sen-run must not retain edit reservation after command cancellation")
	}
}

func TestPhaseRemoteLeaseStaysPerCommand(t *testing.T) {
	origRemote := shellRemoteCmdFn
	shellRemoteCmdFn = func(host, remotePath, command string, timeout time.Duration) (*exec.Cmd, error) {
		payload := fmt.Sprintf("SUMMARY: {%q:\"ok\"}\n[{\"system\":%q,\"status\":\"ok\",\"exit_code\":0,\"stdout\":%q,\"stderr\":\"\"}]\n",
			host, host, fmt.Sprintf("remote:%s:%s:%s\n", host, remotePath, command))
		return exec.Command("/bin/sh", "-c", "printf '%s' "+shellPOSIXQuote(payload)), nil
	}
	t.Cleanup(func() { shellRemoteCmdFn = origRemote })

	e, store := phaseTestNewEngine(t, Policy{
		Hosts: []string{"gpu-node-1"},
	})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-r1", Role: "senior", Status: "running", TaskID: "t1", Host: "gpu-node-1", Path: "/srv/proj"},
		&Task{ID: "t1", Title: "r1", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-r2", Role: "senior", Status: "running", TaskID: "t2", Host: "gpu-node-1", Path: "/srv/proj"},
		&Task{ID: "t2", Title: "r2", Status: "running"},
	)

	out1, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-r1"}, "uname")
	if err != nil || !strings.Contains(out1, "remote:gpu-node-1:/srv/proj") {
		t.Fatalf("sen-r1 remote command failed: err=%v out=%q", err, out1)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-r1"); ok {
		t.Fatal("remote command must not acquire local edit reservation")
	}

	// Second agent on same host runs immediately without endEdit("sen-r1").
	out2, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-r2"}, "uname")
	if err != nil || !strings.Contains(out2, "remote:gpu-node-1:/srv/proj") {
		t.Fatalf("sen-r2 remote command failed: err=%v out=%q", err, out2)
	}
	if _, ok := e.edits.phaseOwnerPath("sen-r2"); ok {
		t.Fatal("remote command must not acquire local edit reservation")
	}
}

func TestPhaseNoDeadlockAcrossPathSwitchAndMultiAgentContention(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-1", Role: "senior", Status: "running", TaskID: "t1", Path: dirA},
		&Task{ID: "t1", Title: "t1", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "sen-2", Role: "senior", Status: "running", TaskID: "t2", Path: dirB},
		&Task{ID: "t2", Title: "t2", Status: "running"},
	)

	// sen-1 reserves dirA, sen-2 reserves dirB.
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-1"}, "echo a1 > f.txt"); err != nil {
		t.Fatalf("sen-1 dirA: %v", err)
	}
	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-2"}, "echo b1 > f.txt"); err != nil {
		t.Fatalf("sen-2 dirB: %v", err)
	}

	// Swap their paths (classic AB/BA scenario): because switching paths drops the
	// old reservation before waiting, both must complete cleanly without deadlocking.
	if err := store.Update(func(st *State) error {
		st.Agents["sen-1"].Path = dirB
		st.Agents["sen-1"].Branch = ""
		st.Agents["sen-2"].Path = dirA
		st.Agents["sen-2"].Branch = ""
		return nil
	}); err != nil {
		t.Fatalf("swap paths: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer e.endEdit("sen-1")
		_, err := e.runBoundCommand(ctx, Agent{ID: "sen-1"}, "echo from1 > swapped.txt")
		if err != nil {
			errCh <- fmt.Errorf("sen-1 swap: %w", err)
		}
	}()
	go func() {
		defer wg.Done()
		defer e.endEdit("sen-2")
		_, err := e.runBoundCommand(ctx, Agent{ID: "sen-2"}, "echo from2 > swapped.txt")
		if err != nil {
			errCh <- fmt.Errorf("sen-2 swap: %w", err)
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Stress test mixed overlapping writers + readonly readers across parent/child paths.
	subA := filepath.Join(dirA, "sub")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatalf("mkdir subA: %v", err)
	}
	phaseTestSeed(t, store,
		&Agent{ID: "w-parent", Role: "senior", Status: "running", TaskID: "tw1", Path: dirA},
		&Task{ID: "tw1", Title: "tw1", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "w-child", Role: "junior", Status: "running", TaskID: "tw2", Path: subA},
		&Task{ID: "tw2", Title: "tw2", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "ro-child", Role: "junior", Status: "running", TaskID: "tro", Path: subA},
		&Task{ID: "tro", Title: "tro", Status: "running", ReadOnly: true},
	)

	stressCtx, stressCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stressCancel()

	stressErr := make(chan error, 3)
	var swg sync.WaitGroup
	swg.Add(3)
	go func() {
		defer swg.Done()
		for i := 0; i < 3; i++ {
			if _, err := e.runBoundCommand(stressCtx, Agent{ID: "w-parent"}, fmt.Sprintf("echo p%d > p.txt", i)); err != nil {
				stressErr <- fmt.Errorf("w-parent iter %d: %w", i, err)
				return
			}
			e.endEdit("w-parent")
		}
	}()
	go func() {
		defer swg.Done()
		for i := 0; i < 3; i++ {
			if _, err := e.runBoundCommand(stressCtx, Agent{ID: "w-child"}, fmt.Sprintf("echo c%d > c.txt", i)); err != nil {
				stressErr <- fmt.Errorf("w-child iter %d: %w", i, err)
				return
			}
			e.endEdit("w-child")
		}
	}()
	go func() {
		defer swg.Done()
		for i := 0; i < 3; i++ {
			if _, err := e.runBoundCommand(stressCtx, Agent{ID: "ro-child"}, "ls"); err != nil {
				stressErr <- fmt.Errorf("ro-child iter %d: %w", i, err)
				return
			}
		}
	}()

	swg.Wait()
	close(stressErr)
	for err := range stressErr {
		t.Fatal(err)
	}

	e.edits.mu.Lock()
	if len(e.edits.owners) != 0 || len(e.edits.readers) != 0 || len(e.edits.pendingWriters) != 0 {
		t.Fatalf("expected clean editReservations after stress test, got owners=%d readers=%d pending=%d",
			len(e.edits.owners), len(e.edits.readers), len(e.edits.pendingWriters))
	}
	e.edits.mu.Unlock()
}

func TestPhaseParentEndEditUnblocksChild(t *testing.T) {
	repo := t.TempDir()
	childDir := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}

	e, store := phaseTestNewEngine(t, Policy{})
	phaseTestSeed(t, store,
		&Agent{ID: "sen-parent", Role: "senior", Status: "running", TaskID: "t-p", Path: repo},
		&Task{ID: "t-p", Title: "parent", Status: "running"},
	)
	phaseTestSeed(t, store,
		&Agent{ID: "jun-child", Role: "junior", Parent: "sen-parent", Status: "running", TaskID: "t-p", Path: childDir},
		nil,
	)

	if _, err := e.runBoundCommand(context.Background(), Agent{ID: "sen-parent"}, "echo setup > root.txt"); err != nil {
		t.Fatalf("parent cmd: %v", err)
	}

	childDone := make(chan error, 1)
	go func() {
		_, err := e.runBoundCommand(context.Background(), Agent{ID: "jun-child"}, "echo child > child.txt")
		childDone <- err
	}()

	phaseTestWaitStatus(t, store, "jun-child", "waiting_resource", 2*time.Second)

	// Releasing edit reservation (as wired on delegation/wait/non-shell tools) unblocks child.
	e.endEdit("sen-parent")

	select {
	case err := <-childDone:
		if err != nil {
			t.Fatalf("child failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for child after parent endEdit")
	}
	e.endEdit("jun-child")
}

package ultra

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"euler/internal/llm"
	"golang.org/x/sys/unix"
)

func testNewReconcileEngine(t *testing.T) (*Engine, *Store, string) {
	t.Helper()
	ws := t.TempDir()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, Policy{
		Hosts: []string{"remote-box", "prod-box"},
	}, nil, ws)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng, store, ws
}

func testReconcileSeed(t *testing.T, store *Store, agent *Agent, task *Task) {
	t.Helper()
	if err := store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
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

func testDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	return cmd.Process.Pid
}

func testStartLiveSleepGroup(t *testing.T) (int, func()) {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	cleaned := false
	stop := func() {
		if cleaned {
			return
		}
		cleaned = true
		_ = unix.Kill(-pid, unix.SIGKILL)
		_ = unix.Kill(pid, unix.SIGKILL)
		_ = cmd.Wait()
		_ = leaseWaitProcessGroupDead(pid, 2*time.Second)
	}
	t.Cleanup(stop)
	return pid, stop
}

func TestReconcileMalformedRequests(t *testing.T) {
	eng, store, ws := testNewReconcileEngine(t)
	canonWS, err := leaseCanonicalPath(ws)
	if err != nil {
		t.Fatalf("leaseCanonicalPath: %v", err)
	}

	testReconcileSeed(t, store, &Agent{
		ID:      "sen-1",
		Name:    "backend",
		Role:    "senior",
		Status:  "recovery",
		Summary: "quarantined",
		Path:    canonWS,
		Updated: 100,
	}, nil)
	if err := store.Update(func(st *State) error {
		st.Leases[leasePathKey(canonWS)] = &Lease{
			Owner:   "sen-1",
			Path:    canonWS,
			Job:     "job-valid",
			Status:  leaseStatusRecovery,
			PID:     0,
			Updated: 100,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed lease: %v", err)
	}

	// Nil engine and nil store must fail cleanly.
	var nilEng *Engine
	if _, err := nilEng.reconcile(Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped"}); err == nil {
		t.Fatal("expected error for nil engine")
	}
	if _, err := (&Engine{}).reconcile(Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped"}); err == nil {
		t.Fatal("expected error for nil store")
	}

	malformed := []struct {
		name string
		req  Request
	}{
		{"empty op", Request{Op: "", ID: "job-valid", Text: "confirmed-stopped"}},
		{"uppercase op", Request{Op: "RECONCILE", ID: "job-valid", Text: "confirmed-stopped"}},
		{"padded op", Request{Op: " reconcile ", ID: "job-valid", Text: "confirmed-stopped"}},
		{"other op", Request{Op: "resume", ID: "job-valid", Text: "confirmed-stopped"}},
		{"empty id", Request{Op: "reconcile", ID: "", Text: "confirmed-stopped"}},
		{"whitespace id", Request{Op: "reconcile", ID: "   ", Text: "confirmed-stopped"}},
		{"leading space id", Request{Op: "reconcile", ID: " job-valid", Text: "confirmed-stopped"}},
		{"trailing space id", Request{Op: "reconcile", ID: "job-valid ", Text: "confirmed-stopped"}},
		{"inner space id", Request{Op: "reconcile", ID: "job valid", Text: "confirmed-stopped"}},
		{"tab in id", Request{Op: "reconcile", ID: "job\tvalid", Text: "confirmed-stopped"}},
		{"newline in id", Request{Op: "reconcile", ID: "job\nvalid", Text: "confirmed-stopped"}},
		{"nul in id", Request{Op: "reconcile", ID: "job\x00valid", Text: "confirmed-stopped"}},
		{"del in id", Request{Op: "reconcile", ID: "job\x7fvalid", Text: "confirmed-stopped"}},
		{"missing confirmation", Request{Op: "reconcile", ID: "job-valid", Text: ""}},
		{"wrong case confirmation", Request{Op: "reconcile", ID: "job-valid", Text: "CONFIRMED-STOPPED"}},
		{"padded confirmation", Request{Op: "reconcile", ID: "job-valid", Text: " confirmed-stopped "}},
		{"flag-prefixed confirmation", Request{Op: "reconcile", ID: "job-valid", Text: "--confirmed-stopped"}},
		{"yes confirmation", Request{Op: "reconcile", ID: "job-valid", Text: "yes"}},
		{"unexpected agent id", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", AgentID: "sen-1"}},
		{"unexpected project", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", Project: "core"}},
		{"unexpected path", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", Path: canonWS}},
		{"unexpected host", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", Host: "remote-box"}},
		{"unexpected parent", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", Parent: "leader"}},
		{"unexpected name", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", Name: "backend"}},
		{"unexpected readonly", Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped", ReadOnly: true}},
	}

	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := eng.reconcile(tc.req); err == nil {
				t.Fatalf("expected error for malformed request %+v", tc.req)
			}
		})
	}

	// Verify zero side effects across all malformed attempts.
	_ = store.View(func(st *State) error {
		if l := st.Leases[leasePathKey(canonWS)]; l == nil || l.Job != "job-valid" || l.Status != leaseStatusRecovery {
			t.Fatalf("lease mutated by malformed requests: %+v", l)
		}
		ag := st.Agents["sen-1"]
		if ag.Status != "recovery" || ag.Updated != 100 || len(ag.Transcript) != 0 || len(ag.Inbox) != 0 {
			t.Fatalf("agent mutated by malformed requests: %+v", ag)
		}
		return nil
	})

	// Closed engine must also reject reconcile.
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-valid", Text: "confirmed-stopped"}); err == nil {
		t.Fatal("expected error when engine is closed")
	}
}

func TestReconcileExactJobIDAndNonRecoveryRejected(t *testing.T) {
	eng, store, ws := testNewReconcileEngine(t)
	deadPID := testDeadPID(t)

	dirs := make([]string, 7)
	for i := range dirs {
		d := filepath.Join(ws, "d"+string(rune('a'+i)))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		canon, err := leaseCanonicalPath(d)
		if err != nil {
			t.Fatalf("canonical: %v", err)
		}
		dirs[i] = canon
	}

	testReconcileSeed(t, store, &Agent{ID: "sen-1", Role: "senior", Status: "recovery", Path: dirs[0]}, nil)
	if err := store.Update(func(st *State) error {
		ts := now()
		st.Leases[leasePathKey(dirs[0])] = &Lease{Owner: "sen-1", Path: dirs[0], Job: "job-exact-123", Status: leaseStatusRecovery, PID: deadPID, Updated: ts}
		st.Leases[leasePathKey(dirs[1])] = &Lease{Owner: "sen-1", Path: dirs[1], Job: "job-acquired", Status: leaseStatusAcquired, PID: 0, Updated: ts}
		st.Leases[leasePathKey(dirs[2])] = &Lease{Owner: "sen-1", Path: dirs[2], Job: "job-launching", Status: leaseStatusLaunching, PID: 0, Updated: ts}
		st.Leases[leasePathKey(dirs[3])] = &Lease{Owner: "sen-1", Path: dirs[3], Job: "job-running", Status: leaseStatusRunning, PID: deadPID, Updated: ts}
		st.Leases[leasePathKey(dirs[4])] = &Lease{Owner: "sen-1", Path: dirs[4], Job: "job-blank", Status: "", PID: 0, Updated: ts}
		st.Leases[leasePathKey(dirs[5])] = &Lease{Owner: "sen-1", Path: dirs[5], Job: "job-mixed", Status: leaseStatusRecovery, PID: 0, Updated: ts}
		st.Leases[leaseHostKey("remote-box")] = &Lease{Owner: "sen-1", Host: "remote-box", Job: "job-mixed", Status: leaseStatusRunning, PID: 0, Updated: ts}
		st.Leases[leasePathKey(dirs[6])] = &Lease{Owner: "sen-1", Path: dirs[6], Job: "job-negpid", Status: leaseStatusRecovery, PID: -1, Updated: ts}
		return nil
	}); err != nil {
		t.Fatalf("seed leases: %v", err)
	}

	rejectIDs := []string{
		"job-exact",
		"job-exact-12",
		"job-*",
		"*",
		"JOB-EXACT-123",
		"job-missing",
		"job-acquired",
		"job-launching",
		"job-running",
		"job-blank",
		"job-mixed",
		"job-negpid",
	}
	for _, id := range rejectIDs {
		if _, err := eng.reconcile(Request{Op: "reconcile", ID: id, Text: "confirmed-stopped"}); err == nil {
			t.Errorf("reconcile(%q) succeeded, want rejection", id)
		}
	}

	// All 8 leases must remain intact, and sen-1 must have no transcript changes.
	_ = store.View(func(st *State) error {
		if len(st.Leases) != 8 {
			t.Fatalf("expected all 8 leases preserved, got %d", len(st.Leases))
		}
		if len(st.Agents["sen-1"].Transcript) != 0 {
			t.Fatalf("expected no transcript notes on rejected reconciles, got %+v", st.Agents["sen-1"].Transcript)
		}
		return nil
	})
}

func TestReconcileRefusesLiveLocalProcessAndProcessGroup(t *testing.T) {
	t.Run("live local process", func(t *testing.T) {
		eng, store, ws := testNewReconcileEngine(t)
		canonWS, _ := leaseCanonicalPath(ws)
		livePID, stopLive := testStartLiveSleepGroup(t)

		testReconcileSeed(t, store, &Agent{ID: "sen-live", Role: "senior", Status: "recovery", Path: canonWS}, nil)
		if err := store.Update(func(st *State) error {
			st.Leases[leasePathKey(canonWS)] = &Lease{
				Owner:   "sen-live",
				Path:    canonWS,
				Job:     "job-live-proc",
				Status:  leaseStatusRecovery,
				PID:     livePID,
				Updated: now(),
			}
			return nil
		}); err != nil {
			t.Fatalf("seed lease: %v", err)
		}

		if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-live-proc", Text: "confirmed-stopped"}); err == nil {
			t.Fatal("expected refusal while local PID is live")
		} else if !strings.Contains(err.Error(), "still live") {
			t.Fatalf("unexpected error: %v", err)
		}

		_ = store.View(func(st *State) error {
			if _, ok := st.Leases[leasePathKey(canonWS)]; !ok {
				t.Fatal("lease must remain quarantined while PID is live")
			}
			if len(st.Agents["sen-live"].Transcript) != 0 {
				t.Fatal("transcript must not be modified on refusal")
			}
			return nil
		})

		// Stop and reap the process; now reconcile must succeed.
		stopLive()
		snap, err := eng.reconcile(Request{Op: "reconcile", ID: "job-live-proc", Text: "confirmed-stopped"})
		if err != nil {
			t.Fatalf("reconcile after stop failed: %v", err)
		}
		if len(snap.Leases) != 0 {
			t.Fatalf("expected 0 leases after reconcile, got %+v", snap.Leases)
		}
	})

	t.Run("live descendant in process group after leader exits", func(t *testing.T) {
		eng, store, ws := testNewReconcileEngine(t)
		canonWS, _ := leaseCanonicalPath(ws)

		cmd := exec.Command("bash", "-c", "sleep 30 </dev/null >/dev/null 2>&1 &")
		cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start group leader: %v", err)
		}
		pgid := cmd.Process.Pid
		t.Cleanup(func() {
			_ = leaseTerminateProcessGroup(pgid, 100*time.Millisecond, 2*time.Second)
		})
		// Reap the leader while the grandchild remains alive in process group -pgid.
		if err := cmd.Wait(); err != nil {
			t.Fatalf("wait group leader: %v", err)
		}
		if !leaseProcessGroupAlive(pgid) {
			t.Fatalf("expected grandchild to keep process group %d alive", pgid)
		}

		testReconcileSeed(t, store, &Agent{ID: "sen-grp", Role: "senior", Status: "recovery", Path: canonWS}, nil)
		if err := store.Update(func(st *State) error {
			st.Leases[leasePathKey(canonWS)] = &Lease{
				Owner:   "sen-grp",
				Path:    canonWS,
				Job:     "job-live-grp",
				Status:  leaseStatusRecovery,
				PID:     pgid,
				Updated: now(),
			}
			return nil
		}); err != nil {
			t.Fatalf("seed lease: %v", err)
		}

		if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-live-grp", Text: "confirmed-stopped"}); err == nil {
			t.Fatal("expected refusal while descendant in process group is still live")
		}

		if !leaseTerminateProcessGroup(pgid, 100*time.Millisecond, 2*time.Second) {
			t.Fatalf("failed to terminate process group %d", pgid)
		}
		if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-live-grp", Text: "confirmed-stopped"}); err != nil {
			t.Fatalf("reconcile after process group exited failed: %v", err)
		}
	})

	t.Run("remote lease with live local ssh pid and multi-lease atomicity", func(t *testing.T) {
		eng, store, ws := testNewReconcileEngine(t)
		canonWS, _ := leaseCanonicalPath(ws)
		livePID, stopLive := testStartLiveSleepGroup(t)

		testReconcileSeed(t, store, &Agent{ID: "sen-rem", Role: "senior", Status: "recovery", Path: canonWS, Host: "remote-box"}, nil)
		if err := store.Update(func(st *State) error {
			ts := now()
			st.Leases[leasePathKey(canonWS)] = &Lease{
				Owner:   "sen-rem",
				Path:    canonWS,
				Job:     "job-multi-live",
				Status:  leaseStatusRecovery,
				PID:     0,
				Updated: ts,
			}
			st.Leases[leaseHostKey("remote-box")] = &Lease{
				Owner:   "sen-rem",
				Host:    "remote-box",
				Job:     "job-multi-live",
				Status:  leaseStatusRecovery,
				PID:     livePID,
				Updated: ts,
			}
			return nil
		}); err != nil {
			t.Fatalf("seed leases: %v", err)
		}

		// Must fail atomically without releasing the PID=0 sibling lease.
		if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-multi-live", Text: "confirmed-stopped"}); err == nil {
			t.Fatal("expected refusal when sibling remote lease has live local PID")
		}
		_ = store.View(func(st *State) error {
			if len(st.Leases) != 2 {
				t.Fatalf("expected atomic preservation of both leases, got %d", len(st.Leases))
			}
			return nil
		})

		stopLive()
		snap, err := eng.reconcile(Request{Op: "reconcile", ID: "job-multi-live", Text: "confirmed-stopped"})
		if err != nil {
			t.Fatalf("reconcile after stopping ssh pid failed: %v", err)
		}
		if len(snap.Leases) != 0 {
			t.Fatalf("expected both leases released, got %+v", snap.Leases)
		}
	})
}

func TestReconcileReleasesQuarantinedLeasesAndPreservesRecoveryAndRunningAgents(t *testing.T) {
	eng, store, ws := testNewReconcileEngine(t)
	deadPID := testDeadPID(t)

	wsRec := filepath.Join(ws, "rec")
	wsRun := filepath.Join(ws, "run")
	wsOther := filepath.Join(ws, "other")
	for _, p := range []string{wsRec, wsRun, wsOther} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	canonRec, _ := leaseCanonicalPath(wsRec)
	canonRun, _ := leaseCanonicalPath(wsRun)
	canonOther, _ := leaseCanonicalPath(wsOther)

	initialHistory := []llm.Message{{Role: "user", Content: "deploy fix"}}
	testReconcileSeed(t, store, &Agent{
		ID:         "sen-rec",
		Name:       "backend",
		Role:       "senior",
		TaskID:     "task-rec",
		Status:     "recovery",
		Summary:    "interrupted job",
		Path:       canonRec,
		Updated:    500,
		History:    initialHistory,
		Transcript: []Line{{Kind: "status", Text: "quarantined after restart", At: 500}},
	}, &Task{
		ID:      "task-rec",
		Title:   "Backend deploy",
		Owner:   "sen-rec",
		Project: canonRec,
		Status:  "recovery",
		Started: 400,
		Members: []string{"sen-rec"},
	})
	testReconcileSeed(t, store, &Agent{
		ID:         "sen-run",
		Name:       "frontend",
		Role:       "senior",
		Status:     "running",
		Summary:    "building ui",
		Path:       canonRun,
		Updated:    600,
		Transcript: []Line{{Kind: "status", Text: "running build", At: 600}},
	}, nil)
	testReconcileSeed(t, store, &Agent{
		ID:      "sen-other",
		Name:    "infra",
		Role:    "senior",
		Status:  "recovery",
		Summary: "other quarantine",
		Path:    canonOther,
		Updated: 700,
	}, nil)

	if err := store.Update(func(st *State) error {
		ts := now()
		st.Leases[leasePathKey(canonRec)] = &Lease{
			Owner: "sen-rec", Path: canonRec, Job: "job-stale", Status: leaseStatusRecovery, PID: deadPID, Updated: ts,
		}
		st.Leases[leaseHostKey("prod-box")] = &Lease{
			Owner: "sen-rec", Host: "prod-box", Job: "job-stale", Status: leaseStatusRecovery, PID: 0, Updated: ts,
		}
		st.Leases[leasePathKey(canonRun)] = &Lease{
			Owner: "sen-run", Path: canonRun, Job: "job-active", Status: leaseStatusRunning, PID: deadPID, Updated: ts,
		}
		st.Leases[leasePathKey(canonOther)] = &Lease{
			Owner: "sen-other", Path: canonOther, Job: "job-other", Status: leaseStatusRecovery, PID: 0, Updated: ts,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed leases: %v", err)
	}

	waitCh := globalLeaseHub.waitCh(store)

	snap, err := eng.reconcile(Request{Op: "reconcile", ID: "job-stale", Text: "confirmed-stopped"})
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}

	// Lease hub must broadcast on release.
	select {
	case <-waitCh:
	case <-time.After(time.Second):
		t.Fatal("expected globalLeaseHub broadcast after reconcile release")
	}

	// Only job-stale leases should be gone from snapshot.
	if len(snap.Leases) != 2 {
		t.Fatalf("expected 2 remaining leases, got %+v", snap.Leases)
	}
	for _, l := range snap.Leases {
		if l.Job == "job-stale" {
			t.Fatalf("job-stale lease still present: %+v", l)
		}
	}

	// Verify persisted state: sen-rec stays in recovery with transcript note, no retry;
	// sen-run and sen-other are completely untouched.
	_ = store.View(func(st *State) error {
		rec := st.Agents["sen-rec"]
		if rec.Status != "recovery" {
			t.Errorf("sen-rec status = %q, want recovery until explicit resume", rec.Status)
		}
		if len(rec.Inbox) != 0 || rec.Pending != nil {
			t.Errorf("sen-rec must not have silent retry: inbox=%d pending=%v", len(rec.Inbox), rec.Pending)
		}
		if len(rec.History) != 1 || rec.History[0].Content != "deploy fix" {
			t.Errorf("sen-rec history unexpectedly modified: %+v", rec.History)
		}
		if len(rec.Transcript) != 2 {
			t.Fatalf("sen-rec transcript len = %d, want 2: %+v", len(rec.Transcript), rec.Transcript)
		}
		note := rec.Transcript[1]
		if note.Kind != "status" || !strings.Contains(note.Text, "job-stale") || !strings.Contains(note.Text, "confirmed-stopped") || !strings.Contains(note.Text, "recovery") {
			t.Errorf("unexpected transcript note: %+v", note)
		}
		if st.Tasks["task-rec"].Status != "recovery" {
			t.Errorf("task-rec status = %q, want recovery until explicit resume", st.Tasks["task-rec"].Status)
		}

		run := st.Agents["sen-run"]
		if run.Status != "running" || run.Summary != "building ui" || run.Updated != 600 || len(run.Transcript) != 1 {
			t.Errorf("running agent was unexpectedly edited: %+v", run)
		}

		other := st.Agents["sen-other"]
		if other.Status != "recovery" || other.Summary != "other quarantine" || other.Updated != 700 || len(other.Transcript) != 0 {
			t.Errorf("unrelated recovery agent was unexpectedly edited: %+v", other)
		}
		return nil
	})

	// Re-reconciling the same job must fail cleanly without duplicating transcript entries.
	if _, err := eng.reconcile(Request{Op: "reconcile", ID: "job-stale", Text: "confirmed-stopped"}); err == nil {
		t.Fatal("expected not-found error on repeated reconcile")
	}
	_ = store.View(func(st *State) error {
		if len(st.Agents["sen-rec"].Transcript) != 2 {
			t.Fatalf("repeated reconcile modified transcript: %+v", st.Agents["sen-rec"].Transcript)
		}
		return nil
	})

	// Explicit resume transitions sen-rec out of recovery, and the freed resources can now be leased.
	if _, err := eng.Handle(context.Background(), Request{Op: "resume", AgentID: "sen-rec"}); err != nil {
		t.Fatalf("explicit resume failed: %v", err)
	}
	_ = store.View(func(st *State) error {
		if st.Agents["sen-rec"].Status == "recovery" {
			t.Fatalf("expected sen-rec out of recovery after explicit resume")
		}
		return nil
	})

	h, err := leaseAcquire(context.Background(), store, leaseSpec{
		Owner: "sen-rec",
		Job:   "job-after-reconcile",
		Paths: []string{canonRec},
		Hosts: []string{"prod-box"},
	})
	if err != nil {
		if errors.Is(err, errLeaseRecovery) {
			t.Fatalf("released resource still blocked in recovery: %v", err)
		}
		t.Fatalf("leaseAcquire after reconcile failed: %v", err)
	}
	_ = h.release()
}

func TestReconcileAvoidsEditingAlreadyRunningOwnerAgent(t *testing.T) {
	eng, store, ws := testNewReconcileEngine(t)
	canonWS, _ := leaseCanonicalPath(ws)

	testReconcileSeed(t, store, &Agent{
		ID:         "sen-busy",
		Name:       "busy",
		Role:       "senior",
		Status:     "running",
		Summary:    "already resumed and running",
		Path:       canonWS,
		Updated:    900,
		Transcript: []Line{{Kind: "status", Text: "active turn", At: 900}},
	}, nil)

	if err := store.Update(func(st *State) error {
		st.Leases[leasePathKey(canonWS)] = &Lease{
			Owner:   "sen-busy",
			Path:    canonWS,
			Job:     "job-leftover",
			Status:  leaseStatusRecovery,
			PID:     0,
			Updated: 800,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed lease: %v", err)
	}

	snap, err := eng.reconcile(Request{Op: "reconcile", ID: "job-leftover", Text: "confirmed-stopped"})
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	if len(snap.Leases) != 0 {
		t.Fatalf("expected stale lease released, got %+v", snap.Leases)
	}

	_ = store.View(func(st *State) error {
		ag := st.Agents["sen-busy"]
		if ag.Status != "running" || ag.Summary != "already resumed and running" || ag.Updated != 900 || len(ag.Transcript) != 1 {
			t.Fatalf("already-running owner agent must not be edited: %+v", ag)
		}
		return nil
	})
}

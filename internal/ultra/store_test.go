package ultra

import (
	"errors"
	"sync"
	"testing"
	"time"

	"euler/internal/llm"
	"go.etcd.io/bbolt"
)

func TestNowAndNewID(t *testing.T) {
	before := time.Now().UnixMilli()
	ts := now()
	after := time.Now().UnixMilli()
	if ts < before || ts > after {
		t.Fatalf("now() = %d outside [%d, %d]", ts, before, after)
	}

	const workers = 8
	const perWorker = 200
	var mu sync.Mutex
	seen := make(map[string]struct{}, workers*perWorker)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			local := make([]string, 0, perWorker)
			for range perWorker {
				id := newID()
				if id == "" {
					t.Error("newID() returned empty string")
				}
				local = append(local, id)
			}
			mu.Lock()
			for _, id := range local {
				if _, dup := seen[id]; dup {
					t.Errorf("duplicate ID generated: %q", id)
				}
				seen[id] = struct{}{}
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != workers*perWorker {
		t.Fatalf("unique IDs = %d, want %d", len(seen), workers*perWorker)
	}
}

func TestOpenStoreInitMapsAndLeader(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.View(func(s *State) error {
		if s.Agents == nil || s.Tasks == nil || s.Questions == nil || s.Leases == nil {
			t.Fatal("State maps must all be initialized non-nil")
		}
		l := s.Agents[Leader]
		if l == nil {
			t.Fatal("expected initial leader agent")
		}
		if l.ID != Leader || l.Role != "leader" || l.Status != "idle" {
			t.Fatalf("unexpected initial leader: %+v", l)
		}
		if l.Project != "" || l.Path != "" {
			t.Fatalf("initial leader project/path must be empty for engine assignment, got project=%q path=%q", l.Project, l.Path)
		}
		return nil
	}); err != nil {
		t.Fatalf("View failed: %v", err)
	}
}

func TestStoreAtomicUpdateRollbackAndViewIsolation(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Commit initial state.
	if err := st.Update(func(s *State) error {
		s.Project = "/srv/repo-a"
		s.Agents[Leader].Project = "/srv/repo-a"
		s.Agents[Leader].Path = "/srv/repo-a"
		s.Tasks["t1"] = &Task{ID: "t1", Title: "initial", Owner: Leader, Status: "running", Started: 100}
		return nil
	}); err != nil {
		t.Fatalf("initial Update failed: %v", err)
	}

	// Failed Update must roll back every single change across all buckets.
	sentinel := errors.New("abort transaction")
	err = st.Update(func(s *State) error {
		s.Project = "/srv/repo-broken"
		s.Agents[Leader].Status = "failed"
		s.Agents["s1"] = &Agent{
			ID:      "s1",
			Role:    "senior",
			Status:  "running",
			History: []llm.Message{{Role: "user", Content: "never commit"}},
		}
		s.Tasks["t1"].Title = "mutated"
		s.Tasks["t2"] = &Task{ID: "t2", Title: "should not exist", Status: "queued"}
		s.Questions["q1"] = &Question{ID: "q1", AgentID: Leader, Text: "rolled back?", At: 200}
		s.Leases["/srv/repo-a"] = &Lease{Owner: "s1", Path: "/srv/repo-a", Status: "running"}
		s.Messages = append(s.Messages, Envelope{ID: "m1", From: Leader, To: "s1", Text: "nope", At: 200})
		s.Knowledge = append(s.Knowledge, Memory{ID: "k1", Text: "nope", At: 200})
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Update error = %v, want %v", err, sentinel)
	}

	// Verify state is completely untouched.
	if err := st.View(func(s *State) error {
		if s.Project != "/srv/repo-a" {
			t.Errorf("Project = %q, want /srv/repo-a", s.Project)
		}
		if s.Agents[Leader].Status != "idle" {
			t.Errorf("leader status = %q, want idle", s.Agents[Leader].Status)
		}
		if _, exists := s.Agents["s1"]; exists {
			t.Error("rolled-back agent s1 should not exist")
		}
		if s.Tasks["t1"].Title != "initial" {
			t.Errorf("t1.Title = %q, want initial", s.Tasks["t1"].Title)
		}
		if s.Tasks["t1"].Handoffs == nil {
			t.Error("t1.Handoffs must be initialized non-nil")
		}
		if len(s.Tasks) != 1 || len(s.Questions) != 0 || len(s.Leases) != 0 || len(s.Messages) != 0 || len(s.Knowledge) != 0 {
			t.Errorf("unexpected rolled-back artifacts: tasks=%d q=%d leases=%d msgs=%d mem=%d",
				len(s.Tasks), len(s.Questions), len(s.Leases), len(s.Messages), len(s.Knowledge))
		}

		// Mutating state inside View must not leak to subsequent transactions.
		s.Project = "/tmp/mutated-in-view"
		s.Agents[Leader].Status = "paused"
		s.Tasks["t1"].Title = "view-mutation"
		return nil
	}); err != nil {
		t.Fatalf("View failed: %v", err)
	}

	if err := st.View(func(s *State) error {
		if s.Project != "/srv/repo-a" || s.Agents[Leader].Status != "idle" || s.Tasks["t1"].Title != "initial" {
			t.Fatalf("View mutation leaked: project=%q leader=%q task=%q",
				s.Project, s.Agents[Leader].Status, s.Tasks["t1"].Title)
		}
		return nil
	}); err != nil {
		t.Fatalf("second View failed: %v", err)
	}
}

func TestStorePersistenceAcrossRestartAndDifferentialHistoryWrites(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}

	pendingEnv := &Envelope{ID: "env-p", From: Leader, To: "s1", TaskID: "t1", Kind: "delegate", Text: "run tests", At: 1000}
	if err := st.Update(func(s *State) error {
		s.Project = "/srv/euler"
		s.Agents[Leader].Project = "/srv/euler"
		s.Agents[Leader].Path = "/srv/euler"
		s.Agents[Leader].History = []llm.Message{
			{Role: "user", Content: "plan refactor"},
			{Role: "assistant", Content: "delegating", ReasoningContent: "thinking..."},
		}
		s.Agents[Leader].Transcript = []Line{{Kind: "user", Text: "plan refactor", At: 900}}
		s.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "backend",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t1",
			Status:  "running",
			Project: "/srv/euler",
			Path:    "/srv/euler",
			Host:    "devbox-1",
			Model:   DefaultModel,
			Updated: 1000,
			History: []llm.Message{
				{
					Role:    "assistant",
					Content: "calling bash",
					ToolCalls: []llm.ToolCall{{
						ID:   "call-1",
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "bash",
							Arguments: `{"command":"go test ./..."}`,
						},
					}},
				},
				{Role: "tool", ToolCallID: "call-1", Content: "PASS"},
			},
			Transcript: []Line{{Kind: "tool", Text: "go test ./...", At: 1000}},
			Inbox:      []Envelope{{ID: "env-1", From: Leader, To: "s1", Text: "ping", At: 999}},
			Pending:    pendingEnv,
		}
		s.Tasks["t1"] = &Task{
			ID:       "t1",
			Title:    "Refactor store",
			Owner:    "s1",
			Project:  "/srv/euler",
			Status:   "running",
			ReadOnly: false,
			Started:  950,
			Members:  []string{"s1"},
			Handoffs: map[string]string{"j0": "prior notes"},
			Board:    []Entry{{ID: "e1", Author: "s1", Kind: "note", Text: "started", At: 960}},
		}
		s.Questions["q1"] = &Question{ID: "q1", AgentID: "s1", TaskID: "t1", Text: "Proceed?", Options: []string{"yes", "no"}, At: 1001}
		s.Messages = []Envelope{*pendingEnv}
		s.Knowledge = []Memory{{ID: "k1", Kind: "fact", Project: "/srv/euler", AgentID: "s1", TaskID: "t1", Text: "uses bbolt", At: 1002}}
		s.Leases["/srv/euler"] = &Lease{Owner: "s1", Path: "/srv/euler", Host: "devbox-1", Job: "job-1", Status: "running", PID: 4242, Updated: 1003}
		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	if got := st.historyWrites.Load(); got != 2 {
		t.Fatalf("initial historyWrites = %d, want 2 (leader + s1)", got)
	}

	// Update only s1's status and transcript; neither leader nor s1 history should be rewritten.
	if err := st.Update(func(s *State) error {
		s.Agents["s1"].Status = "idle"
		s.Agents["s1"].Transcript = append(s.Agents["s1"].Transcript, Line{Kind: "assistant", Text: "done", At: 1100})
		return nil
	}); err != nil {
		t.Fatalf("metadata-only Update failed: %v", err)
	}
	if got := st.historyWrites.Load(); got != 2 {
		t.Fatalf("after metadata-only update historyWrites = %d, want 2 (untouched histories must not rewrite)", got)
	}

	// Update ONLY s1's history; leader's history must NOT be rewritten (only +1 write).
	if err := st.Update(func(s *State) error {
		s.Agents["s1"].History = append(s.Agents["s1"].History, llm.Message{Role: "assistant", Content: "all tests passed"})
		return nil
	}); err != nil {
		t.Fatalf("single-history Update failed: %v", err)
	}
	if got := st.historyWrites.Load(); got != 3 {
		t.Fatalf("after s1 history update historyWrites = %d, want 3", got)
	}

	// Close and verify Close is idempotent and post-close operations error cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if err := st.View(func(*State) error { return nil }); !errors.Is(err, errStoreClosed) {
		t.Fatalf("View after Close error = %v, want %v", err, errStoreClosed)
	}
	if _, err := st.Snapshot(); !errors.Is(err, errStoreClosed) {
		t.Fatalf("Snapshot after Close error = %v, want %v", err, errStoreClosed)
	}

	// Reopen from disk and verify full persistence.
	st2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen OpenStore failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	if err := st2.View(func(s *State) error {
		if s.Project != "/srv/euler" {
			t.Errorf("Project = %q, want /srv/euler", s.Project)
		}
		l := s.Agents[Leader]
		if l == nil || l.Project != "/srv/euler" || len(l.History) != 2 || l.History[1].ReasoningContent != "thinking..." {
			t.Fatalf("leader not persisted cleanly: %+v", l)
		}
		s1 := s.Agents["s1"]
		if s1 == nil || s1.Status != "idle" || len(s1.History) != 3 || s1.History[2].Content != "all tests passed" {
			t.Fatalf("s1 history/status not persisted cleanly: %+v", s1)
		}
		if len(s1.Inbox) != 1 || s1.Pending == nil || s1.Pending.ID != "env-p" {
			t.Fatalf("s1 inbox/pending not persisted: inbox=%+v pending=%+v", s1.Inbox, s1.Pending)
		}
		if len(s1.Transcript) != 2 {
			t.Fatalf("s1 transcript len = %d, want 2", len(s1.Transcript))
		}
		tk := s.Tasks["t1"]
		if tk == nil || tk.Handoffs["j0"] != "prior notes" || len(tk.Board) != 1 {
			t.Fatalf("task not persisted: %+v", tk)
		}
		if len(s.Questions) != 1 || len(s.Messages) != 1 || len(s.Knowledge) != 1 || s.Leases["/srv/euler"].PID != 4242 {
			t.Fatalf("collections not persisted: q=%d m=%d k=%d lease=%+v",
				len(s.Questions), len(s.Messages), len(s.Knowledge), s.Leases["/srv/euler"])
		}
		return nil
	}); err != nil {
		t.Fatalf("View after restart failed: %v", err)
	}
}

func TestStoreSnapshotPrivacyAndStableOrdering(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Update(func(s *State) error {
		s.Project = "/srv/proj"
		s.Agents[Leader].History = []llm.Message{{Role: "user", Content: "secret prompt"}}
		s.Agents[Leader].Inbox = []Envelope{{ID: "i0", From: "s2", To: Leader, Text: "private inbox"}}
		s.Agents[Leader].Pending = &Envelope{ID: "p0", From: "s1", To: Leader, Text: "private pending"}
		s.Agents[Leader].Transcript = []Line{{Kind: "user", Text: "public line", At: 10}}

		s.Agents["j2"] = &Agent{ID: "j2", Role: "junior", Status: "running", History: []llm.Message{{Role: "user", Content: "h"}}, Updated: 50}
		s.Agents["s2"] = &Agent{ID: "s2", Role: "senior", Status: "idle", Inbox: []Envelope{{ID: "i1", Text: "priv"}}, Updated: 40}
		s.Agents["j1"] = &Agent{ID: "j1", Role: "junior", Status: "idle", Pending: &Envelope{ID: "p1", Text: "priv"}, Updated: 30}
		s.Agents["s1"] = &Agent{ID: "s1", Role: "senior", Status: "running", Transcript: []Line{{Kind: "status", Text: "working", At: 20}}, Updated: 20}

		s.Tasks["t-b"] = &Task{ID: "t-b", Title: "B", Started: 200, Status: "running", Members: []string{"s1"}}
		s.Tasks["t-a"] = &Task{ID: "t-a", Title: "A", Started: 100, Status: "completed", Handoffs: map[string]string{"j1": "done"}}
		s.Tasks["t-c"] = &Task{ID: "t-c", Title: "C", Started: 200, Status: "queued"}

		s.Questions["q-answered"] = &Question{ID: "q-answered", AgentID: "s1", Text: "Already answered", Answer: "yes", At: 50}
		s.Questions["q-late"] = &Question{ID: "q-late", AgentID: "s1", Text: "Second?", Options: []string{"a", "b"}, At: 300}
		s.Questions["q-early"] = &Question{ID: "q-early", AgentID: "j1", Text: "First?", At: 100}

		s.Leases["k2"] = &Lease{Owner: "s2", Host: "host-b", Path: "/b", Updated: 2}
		s.Leases["k1"] = &Lease{Owner: "s1", Host: "host-a", Path: "/z", Updated: 1}
		s.Leases["k3"] = &Lease{Owner: "j1", Host: "host-a", Path: "/a", Updated: 3}
		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	snap, err := st.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	if snap.Project != "/srv/proj" {
		t.Fatalf("snap.Project = %q, want /srv/proj", snap.Project)
	}

	// Verify agent ordering: leader, senior (by ID), junior (by ID).
	wantAgents := []string{Leader, "s1", "s2", "j1", "j2"}
	if len(snap.Agents) != len(wantAgents) {
		t.Fatalf("len(snap.Agents) = %d, want %d", len(snap.Agents), len(wantAgents))
	}
	for i, wantID := range wantAgents {
		a := snap.Agents[i]
		if a.ID != wantID {
			t.Errorf("snap.Agents[%d].ID = %q, want %q", i, a.ID, wantID)
		}
		if a.History != nil {
			t.Errorf("snap.Agents[%q].History must be nil in snapshot", a.ID)
		}
		if a.Inbox != nil {
			t.Errorf("snap.Agents[%q].Inbox must be nil in snapshot", a.ID)
		}
		if a.Pending != nil {
			t.Errorf("snap.Agents[%q].Pending must be nil in snapshot", a.ID)
		}
	}
	if len(snap.Agents[0].Transcript) != 1 || snap.Agents[0].Transcript[0].Text != "public line" {
		t.Errorf("leader Transcript not preserved in snapshot: %+v", snap.Agents[0].Transcript)
	}
	if len(snap.Agents[1].Transcript) != 1 || snap.Agents[1].Transcript[0].Text != "working" {
		t.Errorf("s1 Transcript not preserved in snapshot: %+v", snap.Agents[1].Transcript)
	}

	// Verify tasks ordering: Started asc, then ID asc.
	wantTasks := []string{"t-a", "t-b", "t-c"}
	if len(snap.Tasks) != len(wantTasks) {
		t.Fatalf("len(snap.Tasks) = %d, want %d", len(snap.Tasks), len(wantTasks))
	}
	for i, wantID := range wantTasks {
		if snap.Tasks[i].ID != wantID {
			t.Errorf("snap.Tasks[%d].ID = %q, want %q", i, snap.Tasks[i].ID, wantID)
		}
	}

	// Verify questions: only unanswered, ordered by At asc, then ID asc.
	wantQuestions := []string{"q-early", "q-late"}
	if len(snap.Questions) != len(wantQuestions) {
		t.Fatalf("len(snap.Questions) = %d, want %d (%+v)", len(snap.Questions), len(wantQuestions), snap.Questions)
	}
	for i, wantID := range wantQuestions {
		if snap.Questions[i].ID != wantID {
			t.Errorf("snap.Questions[%d].ID = %q, want %q", i, snap.Questions[i].ID, wantID)
		}
	}

	// Verify leases ordering: Host asc, Path asc.
	if len(snap.Leases) != 3 || snap.Leases[0].Path != "/a" || snap.Leases[1].Path != "/z" || snap.Leases[2].Path != "/b" {
		t.Errorf("unexpected lease ordering: %+v", snap.Leases)
	}
}

func TestStoreEvictSafeLRUAndPreservesEvidence(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Update(func(s *State) error {
		// Protected senior (idle).
		s.Agents["s1"] = &Agent{ID: "s1", Role: "senior", Status: "idle", Updated: 1}
		// Senior waiting on peer.
		s.Agents["s-wait"] = &Agent{ID: "s-wait", Role: "senior", Status: "waiting_peer", Updated: 2}

		// Eligible finished juniors (with varying Updated timestamps).
		s.Agents["j-old-1"] = &Agent{
			ID:      "j-old-1",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t-done",
			Status:  "completed",
			Updated: 10,
			History: []llm.Message{{Role: "user", Content: "evict me first"}},
		}
		s.Agents["j-old-2"] = &Agent{
			ID:      "j-old-2",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t-done",
			Status:  "failed",
			Updated: 20,
			History: []llm.Message{{Role: "user", Content: "evict me second"}},
		}
		s.Agents["j-new"] = &Agent{
			ID:      "j-new",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t-done",
			Status:  "cancelled",
			Updated: 90,
		}

		// Protected juniors (each protected by a distinct safety invariant):
		// 1. Non-terminal status.
		s.Agents["j-running"] = &Agent{ID: "j-running", Role: "junior", Parent: "s1", Status: "running", Updated: 1}
		s.Agents["j-idle"] = &Agent{ID: "j-idle", Role: "junior", Parent: "s1", Status: "idle", Updated: 2}
		// 2. Unresolved task.
		s.Agents["j-unresolved-task"] = &Agent{ID: "j-unresolved-task", Role: "junior", Parent: "s1", TaskID: "t-open", Status: "completed", Updated: 3}
		// 3. Active lease.
		s.Agents["j-leased"] = &Agent{ID: "j-leased", Role: "junior", Parent: "s1", Status: "completed", Updated: 4}
		// 4. Unresolved inbox.
		s.Agents["j-inbox"] = &Agent{
			ID: "j-inbox", Role: "junior", Parent: "s1", Status: "completed", Updated: 5,
			Inbox: []Envelope{{ID: "env-in", From: "s1", To: "j-inbox", Text: "pending msg", At: 5}},
		}
		// 5. Unresolved pending envelope.
		s.Agents["j-pending"] = &Agent{
			ID: "j-pending", Role: "junior", Parent: "s1", Status: "completed", Updated: 6,
			Pending: &Envelope{ID: "env-pend", From: "s1", To: "j-pending", Text: "in flight", At: 6},
		}
		// 6. Parent waiting_peer.
		s.Agents["j-parent-waiter"] = &Agent{ID: "j-parent-waiter", Role: "junior", Parent: "s-wait", Status: "completed", Updated: 7}
		// 7. Active group (task marked completed, but sibling junior still running).
		s.Agents["j-active-group"] = &Agent{ID: "j-active-group", Role: "junior", Parent: "s1", TaskID: "t-group", Status: "completed", Updated: 8}
		s.Agents["j-group-peer"] = &Agent{ID: "j-group-peer", Role: "junior", Parent: "s1", TaskID: "t-group", Status: "running", Updated: 8}
		// 8. Unanswered question.
		s.Agents["j-question"] = &Agent{ID: "j-question", Role: "junior", Parent: "s1", Status: "completed", Updated: 9}
		// 9. Peer waiting_peer with unanswered message to this junior.
		s.Agents["j-msg-waiter"] = &Agent{ID: "j-msg-waiter", Role: "junior", Parent: "s1", Status: "completed", Updated: 9}

		s.Tasks["t-done"] = &Task{
			ID:       "t-done",
			Title:    "Completed work",
			Owner:    "s1",
			Status:   "completed",
			Members:  []string{"s1", "j-old-1", "j-old-2", "j-new"},
			Handoffs: map[string]string{"j-old-1": "handoff evidence 1", "j-old-2": "handoff evidence 2"},
			Board:    []Entry{{ID: "b1", Author: "j-old-1", Kind: "handoff", Text: "board evidence", At: 10}},
			Report:   "final report",
		}
		s.Tasks["t-open"] = &Task{ID: "t-open", Title: "Still open", Owner: "s1", Status: "running", Members: []string{"j-unresolved-task"}}
		s.Tasks["t-group"] = &Task{ID: "t-group", Title: "Group", Owner: "s1", Status: "completed", Members: []string{"j-active-group", "j-group-peer"}}

		s.Leases["/srv/worktree"] = &Lease{Owner: "j-leased", Path: "/srv/worktree", Status: "running", Updated: 4}
		s.Questions["q-open"] = &Question{ID: "q-open", AgentID: "j-question", Text: "Need input?", At: 9}
		s.Questions["q-closed"] = &Question{ID: "q-closed", AgentID: "j-old-1", Text: "Old Q", Answer: "Answered", At: 9}

		s.Messages = []Envelope{
			{ID: "m-hist", From: "j-old-1", To: "s1", Text: "historical message", At: 10},
			{ID: "m-wait", From: "s-wait", To: "j-msg-waiter", Text: "waiting for reply", At: 11},
		}
		s.Knowledge = []Memory{
			{ID: "mem-1", Kind: "finding", AgentID: "j-old-1", TaskID: "t-done", Text: "important finding", At: 10},
		}
		return nil
	}); err != nil {
		t.Fatalf("setup Update failed: %v", err)
	}

	// Evict with max <= 0 must be a safe no-op.
	if err := st.Evict(0); err != nil {
		t.Fatalf("Evict(0) failed: %v", err)
	}

	// Currently 17 agents total (leader + 2 seniors + 11 protected juniors + 3 eligible juniors).
	// Only 3 juniors are eligible: j-old-1 (10), j-old-2 (20), j-new (90).
	// Target max=15 => should evict exactly the 2 oldest eligible juniors (j-old-1, j-old-2) and keep j-new.
	if err := st.Evict(15); err != nil {
		t.Fatalf("Evict(15) failed: %v", err)
	}

	if err := st.View(func(s *State) error {
		if _, exists := s.Agents["j-old-1"]; exists {
			t.Error("j-old-1 should have been evicted (oldest eligible)")
		}
		if _, exists := s.Agents["j-old-2"]; exists {
			t.Error("j-old-2 should have been evicted (second oldest eligible)")
		}
		if _, exists := s.Agents["j-new"]; !exists {
			t.Error("j-new should have been kept (newest eligible, target already reached)")
		}

		// Every protected agent must remain intact.
		for _, keep := range []string{
			Leader, "s1", "s-wait",
			"j-running", "j-idle", "j-unresolved-task", "j-leased",
			"j-inbox", "j-pending", "j-parent-waiter",
			"j-active-group", "j-group-peer", "j-question", "j-msg-waiter",
		} {
			if _, exists := s.Agents[keep]; !exists {
				t.Errorf("protected agent %q was wrongly evicted", keep)
			}
		}

		// Handoffs and historical evidence must remain intact even after eviction.
		tk := s.Tasks["t-done"]
		if tk == nil {
			t.Fatal("t-done task was lost")
		}
		if tk.Handoffs["j-old-1"] != "handoff evidence 1" || tk.Handoffs["j-old-2"] != "handoff evidence 2" {
			t.Errorf("task handoffs were not preserved: %+v", tk.Handoffs)
		}
		if len(tk.Board) != 1 || tk.Board[0].Author != "j-old-1" || tk.Report != "final report" {
			t.Errorf("task board/report not preserved: %+v", tk)
		}
		if len(s.Knowledge) != 1 || s.Knowledge[0].AgentID != "j-old-1" {
			t.Errorf("shared memory not preserved: %+v", s.Knowledge)
		}
		if len(s.Messages) != 2 || s.Messages[0].From != "j-old-1" {
			t.Errorf("historical messages not preserved: %+v", s.Messages)
		}
		if s.Questions["q-closed"] == nil {
			t.Error("answered question evidence not preserved")
		}
		return nil
	}); err != nil {
		t.Fatalf("View after Evict(14) failed: %v", err)
	}

	// Evict aggressively down to max=1: only j-new can be evicted; all 14 protected agents stay.
	if err := st.Evict(1); err != nil {
		t.Fatalf("Evict(1) failed: %v", err)
	}
	if err := st.View(func(s *State) error {
		if _, exists := s.Agents["j-new"]; exists {
			t.Error("j-new should have been evicted under Evict(1)")
		}
		if len(s.Agents) != 14 {
			t.Errorf("remaining protected agents = %d, want 14", len(s.Agents))
		}
		return nil
	}); err != nil {
		t.Fatalf("View after Evict(1) failed: %v", err)
	}
}

func TestStoreEvictProtectsPeerInboxRefAndCleansHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.Update(func(s *State) error {
		s.Agents["s1"] = &Agent{
			ID: "s1", Role: "senior", Status: "idle", Updated: 10,
			Inbox: []Envelope{{ID: "e1", From: "j-referenced", To: "s1", Text: "handoff", At: 10}},
		}
		s.Agents["j-referenced"] = &Agent{
			ID: "j-referenced", Role: "junior", Parent: "s1", Status: "completed", Updated: 1,
			History: []llm.Message{{Role: "user", Content: "keep while referenced"}},
		}
		s.Agents["j-evictable"] = &Agent{
			ID: "j-evictable", Role: "junior", Parent: "s1", Status: "completed", Updated: 2,
			History: []llm.Message{{Role: "user", Content: "delete with agent"}},
		}
		return nil
	}); err != nil {
		t.Fatalf("setup Update failed: %v", err)
	}

	if err := st.Evict(1); err != nil {
		t.Fatalf("Evict failed: %v", err)
	}

	if err := st.View(func(s *State) error {
		if _, ok := s.Agents["j-referenced"]; !ok {
			t.Error("j-referenced should be protected while another agent has an unread inbox envelope from it")
		}
		if _, ok := s.Agents["j-evictable"]; ok {
			t.Error("j-evictable should have been evicted")
		}
		return nil
	}); err != nil {
		t.Fatalf("View failed: %v", err)
	}

	// Verify the evicted agent's history entry was also removed from bbolt.
	if err := st.db.View(func(tx *bbolt.Tx) error {
		hb := tx.Bucket(storeBucketHistories)
		if hb.Get([]byte("j-evictable")) != nil {
			t.Error("evicted agent history was not deleted from histories bucket")
		}
		if hb.Get([]byte("j-referenced")) == nil {
			t.Error("protected agent history should remain in histories bucket")
		}
		return nil
	}); err != nil {
		t.Fatalf("raw bbolt View failed: %v", err)
	}
}

func TestStoreConcurrentUpdatesAndSnapshots(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	const writers = 6
	const opsPerWriter = 15
	var wg sync.WaitGroup
	errCh := make(chan error, writers*opsPerWriter*2)

	for w := range writers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range opsPerWriter {
				id := newID()
				if err := st.Update(func(s *State) error {
					s.Agents[id] = &Agent{
						ID:      id,
						Role:    "junior",
						Status:  "completed",
						Updated: now(),
						History: []llm.Message{{Role: "user", Content: "msg"}},
					}
					return nil
				}); err != nil {
					errCh <- err
					return
				}
				if i%3 == 0 {
					if _, err := st.Snapshot(); err != nil {
						errCh <- err
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent store error: %v", err)
	}

	snap, err := st.Snapshot()
	if err != nil {
		t.Fatalf("final Snapshot failed: %v", err)
	}
	want := 1 + writers*opsPerWriter
	if len(snap.Agents) != want {
		t.Fatalf("len(snap.Agents) = %d, want %d", len(snap.Agents), want)
	}
}

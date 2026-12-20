package ultra

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"euler/internal/llm"
	"euler/internal/termui"
)

type liveTestPlanner struct {
	chatFn func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error)
}

func (p *liveTestPlanner) Chat(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
	if p != nil && p.chatFn != nil {
		return p.chatFn(ctx, a, sys, tools, onText)
	}
	return llm.Message{Role: "assistant", Content: "ok"}, nil
}

func (p *liveTestPlanner) Route(ctx context.Context, request string, candidates []Agent) (string, error) {
	return "", nil
}

func (p *liveTestPlanner) Compact(ctx context.Context, a Agent) ([]llm.Message, error) {
	return a.History, nil
}

func liveTestWaitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func liveTestFindAgent(snap Snapshot, id string) (Agent, bool) {
	for _, a := range snap.Agents {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}

func TestLivePreviewTrimUTF8AndStaleGen(t *testing.T) {
	var lp livePreview

	gen1 := lp.begin("a1")
	lp.append("a1", gen1, "hello ")
	lp.append("a1", gen1, "world")
	if got := lp.get("a1"); got != "hello world" {
		t.Fatalf("got %q, want %q", got, "hello world")
	}

	// Clearing by matching generation drops text; stale callbacks are ignored.
	lp.clearIfGen("a1", gen1)
	lp.append("a1", gen1, "stale delta")
	if got := lp.get("a1"); got != "" {
		t.Fatalf("stale delta leaked after clear: %q", got)
	}

	// Multi-byte UTF-8 overflow stays valid UTF-8 and bounded to liveMaxBytes.
	gen2 := lp.begin("a1")
	chunk := strings.Repeat("π", 1024) // 2048 bytes per chunk
	for i := 0; i < 20; i++ {
		lp.append("a1", gen2, chunk)
	}
	got := lp.get("a1")
	if len(got) > liveMaxBytes {
		t.Fatalf("live buffer len %d exceeds max %d", len(got), liveMaxBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("trimmed live preview is not valid UTF-8")
	}
}

func TestLiveStreamPreviewStatusSpliceNoDBWritesAndClear(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	streamedReady := make(chan struct{})
	releaseChat := make(chan struct{})
	var leakedOnText func(string)
	var chatNum atomic.Int32

	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			n := chatNum.Add(1)
			if n == 1 {
				leakedOnText = onText
				onText("Streaming ")
				onText("answer ")
				for i := 0; i < 50; i++ {
					onText(".")
				}
				close(streamedReady)
				<-releaseChat
				return llm.Message{
					Role:             "assistant",
					Content:          "Streaming answer " + strings.Repeat(".", 50),
					ReasoningContent: "PRIVATE_REASONING_NEVER_EXPOSED",
				}, nil
			}
			if n == 2 {
				onText("WILL_BE_PAUSED")
				<-ctx.Done()
				return llm.Message{}, ctx.Err()
			}
			// Third turn: stream then block until cancelled.
			onText("WILL_BE_CANCELLED")
			<-ctx.Done()
			return llm.Message{}, ctx.Err()
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) { return "ok", false, nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "stream something"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	<-streamedReady
	histWritesBefore := store.historyWrites.Load()

	// Status op MUST splice live preview into Snapshot.Agent.Live.
	wantLive := "Streaming answer " + strings.Repeat(".", 50)
	snap, err := e.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	leaderSnap, ok := liveTestFindAgent(snap, Leader)
	if !ok {
		t.Fatalf("leader missing from status snapshot")
	}
	if leaderSnap.Status != "running" {
		t.Fatalf("leader status = %q, want running", leaderSnap.Status)
	}
	if leaderSnap.Live != wantLive {
		t.Fatalf("leader Live = %q, want %q", leaderSnap.Live, wantLive)
	}
	if strings.Contains(leaderSnap.Live, "PRIVATE_REASONING_NEVER_EXPOSED") {
		t.Fatalf("private reasoning leaked into Live")
	}

	// Store.Snapshot() directly MUST NOT persist or contain Agent.Live.
	dbSnap, err := store.Snapshot()
	if err != nil {
		t.Fatalf("store.Snapshot: %v", err)
	}
	if dbLeader, ok := liveTestFindAgent(dbSnap, Leader); !ok || dbLeader.Live != "" {
		t.Fatalf("store.Snapshot must not persist Agent.Live, got %q", dbLeader.Live)
	}
	if got := store.historyWrites.Load(); got != histWritesBefore {
		t.Fatalf("unexpected DB history writes during streaming: before=%d after=%d", histWritesBefore, got)
	}

	// Complete the turn and ensure Live clears and transcript commits cleanly.
	close(releaseChat)
	liveTestWaitFor(t, 3*time.Second, func() bool {
		s, err := e.Handle(context.Background(), Request{Op: "status"})
		if err != nil {
			return false
		}
		l, ok := liveTestFindAgent(s, Leader)
		return ok && l.Status == "idle"
	})

	// Stale onText delta after completion must be ignored.
	if leakedOnText != nil {
		leakedOnText("STALE_POST_COMPLETION")
	}

	afterSnap, err := e.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status after complete: %v", err)
	}
	afterLeader, _ := liveTestFindAgent(afterSnap, Leader)
	if afterLeader.Live != "" {
		t.Fatalf("expected empty Live after turn completion, got %q", afterLeader.Live)
	}
	assistantCount := 0
	for _, ln := range afterLeader.Transcript {
		if ln.Kind == "assistant" {
			assistantCount++
			if strings.Contains(ln.Text, "PRIVATE_REASONING_NEVER_EXPOSED") {
				t.Fatalf("private reasoning leaked into transcript")
			}
		}
	}
	if assistantCount != 1 {
		t.Fatalf("expected 1 committed assistant line, got %d", assistantCount)
	}

	// Turn 2: pause mid-stream clears Live immediately.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "stream then pause"}); err != nil {
		t.Fatalf("prompt 2: %v", err)
	}
	liveTestWaitFor(t, 3*time.Second, func() bool {
		s, err := e.Handle(context.Background(), Request{Op: "status"})
		if err != nil {
			return false
		}
		l, ok := liveTestFindAgent(s, Leader)
		return ok && l.Live == "WILL_BE_PAUSED"
	})
	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: Leader}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	pausedSnap, err := e.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status after pause: %v", err)
	}
	if l, _ := liveTestFindAgent(pausedSnap, Leader); l.Live != "" {
		t.Fatalf("expected empty Live after pause, got %q", l.Live)
	}

	// Turn 3: resume -> hits turn 3 stream, then cancel mid-stream clears Live immediately.
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: Leader}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	liveTestWaitFor(t, 3*time.Second, func() bool {
		s, err := e.Handle(context.Background(), Request{Op: "status"})
		if err != nil {
			return false
		}
		l, ok := liveTestFindAgent(s, Leader)
		return ok && l.Live == "WILL_BE_CANCELLED"
	})
	if _, err := e.Handle(context.Background(), Request{Op: "cancel", AgentID: Leader}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	cancelledSnap, err := e.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status after cancel: %v", err)
	}
	if l, _ := liveTestFindAgent(cancelledSnap, Leader); l.Live != "" {
		t.Fatalf("expected empty Live after cancel, got %q", l.Live)
	}
}

func TestLiveTUIAttachedOnlyTailNoDuplicateAndDraftsPreserved(t *testing.T) {
	var mu sync.Mutex
	var longLines []string
	for i := 1; i <= 30; i++ {
		longLines = append(longLines, fmt.Sprintf("LEADER_LINE_%02d", i))
	}
	snap := Snapshot{
		Project: "/workspace/demo",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "running",
				Live:   strings.Join(longLines, "\n"),
				Transcript: []Line{
					{Kind: "user", Text: "explain architecture", At: 1000},
				},
			},
			{
				ID:     "sen-1",
				Name:   "backend",
				Role:   "senior",
				Parent: Leader,
				TaskID: "t-1",
				Status: "running",
				Live:   "SENIOR_ONLY_LIVE_STREAM",
				Transcript: []Line{
					{Kind: "peer", Text: "from leader: build backend", At: 1001},
				},
			},
		},
		Tasks: []Task{
			{ID: "t-1", Title: "Backend API", Owner: "sen-1", Status: "running", Members: []string{"sen-1"}},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return snap, nil
	}

	ctx := termui.NewTestContext(80, 18)
	p := newUltraTUI(call, tuiWithPollTicks(1))
	defer p.shutdown()

	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)
	committed := tuiJoinCommitted(ctx)

	// Live preview MUST NOT be committed to scrollback.
	if strings.Contains(committed, "LEADER_LINE_30") || strings.Contains(committed, "SENIOR_ONLY_LIVE_STREAM") {
		t.Fatalf("live preview was persisted to scrollback:\n%s", committed)
	}

	// Type a draft while attached to Leader.
	tuiTypeString(p, ctx, "leader unsent draft")

	view := tuiStripANSI(p.View())
	viewLines := strings.Split(view, "\n")
	if len(viewLines) > 18 {
		t.Fatalf("view height %d exceeded terminal height 18:\n%s", len(viewLines), view)
	}
	// Attached agent's live tail MUST appear above input top bar.
	tailIdx := strings.Index(view, "LEADER_LINE_30")
	barIdx := strings.Index(view, "to: leader")
	if tailIdx < 0 || barIdx < 0 || tailIdx >= barIdx {
		t.Fatalf("expected attached leader live tail above input bar:\n%s", view)
	}
	// Earlier lines that overflow height must be trimmed (tail-only).
	if strings.Contains(view, "LEADER_LINE_01") {
		t.Fatalf("expected tail trimming on long live stream:\n%s", view)
	}
	// Unattached agent's live text MUST NOT appear while attached to Leader.
	if strings.Contains(view, "SENIOR_ONLY_LIVE_STREAM") {
		t.Fatalf("unattached agent live text leaked into leader view:\n%s", view)
	}
	if p.input.Value() != "leader unsent draft" {
		t.Fatalf("leader draft disturbed: %q", p.input.Value())
	}

	// Switch to sen-1 via Shift+Tab -> Down -> Enter.
	p.OnKey(termui.KeyEvent{Type: termui.KeyShiftTab}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	tuiPressEnter(p, ctx)
	_ = ctx.TakeResetScreen()
	_ = ctx.DrainCommitted()

	if p.activeAgent != "sen-1" {
		t.Fatalf("activeAgent = %q, want sen-1", p.activeAgent)
	}
	tuiTypeString(p, ctx, "senior unsent draft")

	seniorView := tuiStripANSI(p.View())
	senLiveIdx := strings.Index(seniorView, "SENIOR_ONLY_LIVE_STREAM")
	senBarIdx := strings.Index(seniorView, "to: backend")
	if senLiveIdx < 0 || senBarIdx < 0 || senLiveIdx >= senBarIdx {
		t.Fatalf("expected attached senior live tail above input bar:\n%s", seniorView)
	}
	if strings.Contains(seniorView, "LEADER_LINE_30") {
		t.Fatalf("leader live text leaked into senior view:\n%s", seniorView)
	}

	// Switch back to Leader -> leader draft preserved!
	p.OnKey(termui.KeyEvent{Type: termui.KeyShiftTab}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyUp}, ctx)
	tuiPressEnter(p, ctx)
	_ = ctx.TakeResetScreen()
	_ = ctx.DrainCommitted()

	if p.activeAgent != Leader || p.input.Value() != "leader unsent draft" {
		t.Fatalf("leader draft not preserved: active=%q input=%q", p.activeAgent, p.input.Value())
	}

	// Commit final assistant answer in Transcript (even if Live briefly still matches):
	// MUST commit once and NOT duplicate in live View!
	mu.Lock()
	snap.Agents[0].Transcript = append(snap.Agents[0].Transcript, Line{
		Kind: "assistant",
		Text: "FINAL_COMMITTED_ANSWER",
		At:   1005,
	})
	snap.Agents[0].Live = "FINAL_COMMITTED_ANSWER"
	mu.Unlock()

	p.OnTick(ctx)
	tuiDrainEvent(t, p, ctx)

	committedFinal := tuiJoinCommitted(ctx)
	if !strings.Contains(committedFinal, "FINAL_COMMITTED_ANSWER") {
		t.Fatalf("expected final answer committed to scrollback:\n%s", committedFinal)
	}
	postView := tuiStripANSI(p.View())
	if strings.Contains(postView, "FINAL_COMMITTED_ANSWER") {
		t.Fatalf("committed assistant answer duplicated in live View:\n%s", postView)
	}
	if p.input.Value() != "leader unsent draft" {
		t.Fatalf("draft lost after final commit poll: %q", p.input.Value())
	}
}

func TestEngineNewEngineCallsRecoverShellJobsBeforeRecoverJobs(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	deadPath := t.TempDir()

	// Seed pre-crash state with a remote running lease (on a queued agent with inbox!),
	// a dead local lease, and a waiting_resource agent.
	if err := store.Update(func(st *State) error {
		st.Project = cwd
		st.Tasks["t-remote"] = &Task{
			ID:      "t-remote",
			Title:   "Remote training",
			Owner:   "s-remote",
			Project: cwd,
			Status:  "running",
			Started: now(),
			Members: []string{"s-remote"},
		}
		st.Agents["s-remote"] = &Agent{
			ID:      "s-remote",
			Name:    "remote-worker",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t-remote",
			Status:  "queued",
			Project: cwd,
			Path:    cwd,
			Host:    "gpu-1",
			Model:   DefaultModel,
			Inbox:   []Envelope{{ID: "env-r1", From: Leader, To: "s-remote", Kind: "delegate", TaskID: "t-remote", Text: "should not auto-run", At: now()}},
			Updated: now(),
		}
		st.Leases[leaseHostKey("gpu-1")] = &Lease{
			Owner:   "s-remote",
			Host:    "gpu-1",
			Job:     "job-remote-1",
			Status:  leaseStatusRunning,
			Updated: now(),
		}

		st.Agents["s-dead"] = &Agent{
			ID:      "s-dead",
			Name:    "dead-worker",
			Role:    "senior",
			Parent:  Leader,
			Status:  "running",
			Project: cwd,
			Path:    deadPath,
			Model:   DefaultModel,
			Updated: now(),
		}
		st.Leases[leasePathKey(deadPath)] = &Lease{
			Owner:   "s-dead",
			Path:    deadPath,
			Job:     "job-dead-1",
			Status:  leaseStatusRunning,
			PID:     99999999, // non-existent PID
			Updated: now(),
		}

		st.Agents["s-wait-res"] = &Agent{
			ID:      "s-wait-res",
			Name:    "wait-res",
			Role:    "senior",
			Parent:  Leader,
			Status:  "waiting_resource",
			Project: cwd,
			Path:    cwd,
			Model:   DefaultModel,
			Updated: now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed pre-crash state: %v", err)
	}

	var ranRemote atomic.Bool
	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			if a.ID == "s-remote" {
				ranRemote.Store(true)
			}
			return llm.Message{Role: "assistant", Content: "ok"}, nil
		},
	}

	e, err := NewEngine(store, Policy{Hosts: []string{"gpu-1"}}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	time.Sleep(100 * time.Millisecond)

	if ranRemote.Load() {
		t.Fatal("s-remote must not auto-run when recoverShellJobs retains its remote lease in recovery")
	}

	_ = store.View(func(st *State) error {
		if st.Agents["s-remote"].Status != "recovery" {
			t.Fatalf("s-remote status = %q, want recovery", st.Agents["s-remote"].Status)
		}
		if st.Tasks["t-remote"].Status != "recovery" {
			t.Fatalf("t-remote status = %q, want recovery", st.Tasks["t-remote"].Status)
		}
		rl := st.Leases[leaseHostKey("gpu-1")]
		if rl == nil || rl.Status != leaseStatusRecovery {
			t.Fatalf("expected remote lease retained in recovery, got %+v", rl)
		}
		if _, exists := st.Leases[leasePathKey(deadPath)]; exists {
			t.Fatal("expected dead local lease to be released by recoverShellJobs")
		}
		if st.Agents["s-dead"].Status != "recovery" {
			t.Fatalf("s-dead status = %q, want recovery", st.Agents["s-dead"].Status)
		}
		if st.Agents["s-wait-res"].Status != "recovery" {
			t.Fatalf("s-wait-res status = %q, want recovery", st.Agents["s-wait-res"].Status)
		}
		return nil
	})
}

func TestEngineRecoveryWithRetainedLeaseCannotBeBypassedByPrompt(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	var ran atomic.Bool
	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			if a.ID == "s-rec" {
				ran.Store(true)
			}
			return llm.Message{Role: "assistant", Content: "should not run"}, nil
		},
	}

	if err := store.Update(func(st *State) error {
		st.Project = cwd
		st.Tasks["t-rec"] = &Task{
			ID:      "t-rec",
			Title:   "Retained lease task",
			Owner:   "s-rec",
			Project: cwd,
			Status:  "recovery",
			Started: now(),
			Members: []string{"s-rec"},
		}
		st.Agents["s-rec"] = &Agent{
			ID:      "s-rec",
			Name:    "rec-senior",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t-rec",
			Status:  "recovery",
			Project: cwd,
			Path:    cwd,
			Host:    "gpu-1",
			Model:   DefaultModel,
			Updated: now(),
		}
		st.Leases[leaseHostKey("gpu-1")] = &Lease{
			Owner:   "s-rec",
			Host:    "gpu-1",
			Job:     "orphan-remote-job",
			Status:  leaseStatusRecovery,
			Updated: now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed recovery state: %v", err)
	}

	e, err := NewEngine(store, Policy{Hosts: []string{"gpu-1"}}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) { return "ok", false, nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	defer e.Close()

	// New prompt MUST NOT bypass recovery with retained lease.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: "s-rec", Text: "run new command anyway"}); err == nil {
		t.Fatal("expected error when prompting agent in recovery with retained lease")
	}
	// Resume MUST ALSO NOT bypass retained recovery lease.
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: "s-rec"}); err == nil {
		t.Fatal("expected error when resuming agent with retained recovery lease")
	}

	// Direct wake must not claim work either.
	e.wake("s-rec")
	time.Sleep(100 * time.Millisecond)

	if ran.Load() {
		t.Fatal("agent in recovery with retained lease executed despite guard")
	}
	_ = store.View(func(st *State) error {
		ag := st.Agents["s-rec"]
		if ag.Status != "recovery" {
			t.Fatalf("status = %q, want recovery", ag.Status)
		}
		if len(ag.Inbox) != 0 {
			t.Fatalf("rejected prompt should not pollute inbox, got %d", len(ag.Inbox))
		}
		if l := st.Leases[leaseHostKey("gpu-1")]; l == nil || l.Status != leaseStatusRecovery {
			t.Fatalf("retained lease lost or modified: %+v", l)
		}
		return nil
	})
}

func TestWorkerWaitingUserBlockedOnPeerInputAndRestart(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	if err := store.Update(func(st *State) error {
		st.Project = cwd
		st.Tasks["t-wu"] = &Task{
			ID:      "t-wu",
			Title:   "Await user choice",
			Owner:   "s-wu",
			Project: cwd,
			Status:  "running",
			Started: now(),
			Members: []string{"s-wu"},
		}
		st.Agents["s-wu"] = &Agent{
			ID:      "s-wu",
			Name:    "waiter",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t-wu",
			Status:  "waiting_user",
			Project: cwd,
			Path:    cwd,
			Model:   DefaultModel,
			Inbox: []Envelope{
				{ID: "peer-1", From: "s-other", To: "s-wu", TaskID: "t-other", Kind: "peer", Text: "peer ping", At: now()},
				{ID: "handoff-1", From: "j-1", To: "s-wu", TaskID: "t-wu", Kind: "handoff", Text: "child done", At: now()},
				{ID: "dec-1", From: "user", To: "s-wu", TaskID: "t-wu", Kind: "decision", Text: "copied decision", At: now()},
			},
			Updated: now(),
		}
		st.Questions["q-wu"] = &Question{
			ID:      "q-wu",
			AgentID: "s-wu",
			TaskID:  "t-wu",
			Text:    "Proceed with migration?",
			Options: []string{"Yes", "No"},
			At:      now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed waiting_user state: %v", err)
	}

	var ran atomic.Bool
	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			if a.ID == "s-wu" {
				ran.Store(true)
			}
			return llm.Message{Role: "assistant", Content: "ok"}, nil
		},
	}

	// Restart (NewEngine -> recoverJobs) MUST NOT progress waiting_user on peer input.
	e, err := NewEngine(store, Policy{}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) { return "ok", false, nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	defer e.Close()

	// Explicit wake (workerClaimWork) MUST ALSO NOT progress waiting_user on peer input.
	e.wake("s-wu")
	time.Sleep(100 * time.Millisecond)

	if ran.Load() {
		t.Fatal("waiting_user agent progressed on peer input")
	}
	ag := engineTestAgentByID(t, store, "s-wu")
	if ag.Status != "waiting_user" {
		t.Fatalf("status = %q, want waiting_user", ag.Status)
	}
	if len(ag.Inbox) != 3 {
		t.Fatalf("peer messages should remain queued in inbox, got %d", len(ag.Inbox))
	}

	// Pause and resume BEFORE question is answered must still restore waiting_user.
	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: "s-wu"}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: "s-wu"}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	if ran.Load() {
		t.Fatal("resuming unresolved waiting_user with queued peer messages must not run")
	}
	if st := engineTestAgentByID(t, store, "s-wu").Status; st != "waiting_user" {
		t.Fatalf("status after pause/resume = %q, want waiting_user", st)
	}
}

func TestWorkerPendingAnswerConsumedBeforePeerMessages(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	var mu sync.Mutex
	var seenInputs []string
	var seenTaskIDs []string
	var seenRO []bool

	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			if a.ID == "s-ans" {
				var ro bool
				_ = store.View(func(st *State) error {
					if a.TaskID != "" && st.Tasks[a.TaskID] != nil {
						ro = st.Tasks[a.TaskID].ReadOnly
					}
					return nil
				})
				mu.Lock()
				seenInputs = append(seenInputs, a.History[len(a.History)-1].Content)
				seenTaskIDs = append(seenTaskIDs, a.TaskID)
				seenRO = append(seenRO, ro)
				mu.Unlock()
			}
			return llm.Message{Role: "assistant", Content: "done"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) { return "ok", false, nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	defer e.Close()

	if err := store.Update(func(st *State) error {
		st.Tasks["t-ro"] = &Task{
			ID:       "t-ro",
			Title:    "Readonly audit",
			Owner:    "s-ans",
			Project:  cwd,
			Status:   "running",
			ReadOnly: true,
			Started:  now(),
			Members:  []string{"s-ans"},
		}
		st.Tasks["t-rw"] = &Task{
			ID:       "t-rw",
			Title:    "Other RW task",
			Owner:    "s-other",
			Project:  cwd,
			Status:   "running",
			ReadOnly: false,
			Started:  now(),
			Members:  []string{"s-other"},
		}
		st.Agents["s-ans"] = &Agent{
			ID:      "s-ans",
			Name:    "auditor",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t-ro",
			Status:  "waiting_user",
			Project: cwd,
			Path:    cwd,
			Model:   DefaultModel,
			Inbox: []Envelope{
				{ID: "peer-first", From: "s-other", To: "s-ans", TaskID: "t-rw", Kind: "peer", Text: "PEER_MSG_1", At: now()},
				{ID: "peer-second", From: "s-other", To: "s-ans", TaskID: "t-rw", Kind: "peer", Text: "PEER_MSG_2", At: now()},
			},
			Updated: now(),
		}
		st.Questions["q-ans"] = &Question{
			ID:      "q-ans",
			AgentID: "s-ans",
			TaskID:  "t-ro",
			Text:    "Include hidden files?",
			At:      now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	// Answer arrives AFTER peer messages in Inbox, yet MUST be consumed FIRST.
	if _, err := e.Handle(context.Background(), Request{Op: "answer", ID: "q-ans", Text: "ANSWER_YES_HIDDEN"}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	liveTestWaitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seenInputs) == 3 && engineTestAgentByID(t, store, "s-ans").Status == "completed"
	})

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(seenInputs[0], "ANSWER_YES_HIDDEN") {
		t.Fatalf("turn 0 = %q, want question answer consumed before peer messages", seenInputs[0])
	}
	if !strings.Contains(seenInputs[1], "PEER_MSG_1") || !strings.Contains(seenInputs[2], "PEER_MSG_2") {
		t.Fatalf("expected peer messages processed after answer in FIFO order, got %v", seenInputs)
	}
	for i := range seenTaskIDs {
		if seenTaskIDs[i] != "t-ro" || !seenRO[i] {
			t.Fatalf("turn %d lost READONLY task binding: taskID=%q readOnly=%v", i, seenTaskIDs[i], seenRO[i])
		}
	}
}

func TestWorkerCrossGroupPeerAndLeaderHandoffDoNotRebindTaskOrDropReadOnly(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	var mu sync.Mutex
	observedTask := make(map[string][]string)
	observedRO := make(map[string][]bool)

	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			var ro bool
			_ = store.View(func(st *State) error {
				if a.TaskID != "" && st.Tasks[a.TaskID] != nil {
					ro = st.Tasks[a.TaskID].ReadOnly
				}
				return nil
			})
			mu.Lock()
			observedTask[a.ID] = append(observedTask[a.ID], a.TaskID)
			observedRO[a.ID] = append(observedRO[a.ID], ro)
			mu.Unlock()
			return llm.Message{Role: "assistant", Content: "ack"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) { return "ok", false, nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	defer e.Close()

	if err := store.Update(func(st *State) error {
		st.Tasks["t-ro"] = &Task{ID: "t-ro", Title: "Audit RO", Owner: "s-a", Project: cwd, Status: "running", ReadOnly: true, Started: now(), Members: []string{"s-a"}}
		st.Tasks["t-rw"] = &Task{ID: "t-rw", Title: "Build RW", Owner: "s-b", Project: cwd, Status: "running", ReadOnly: false, Started: now(), Members: []string{"s-b"}}
		st.Tasks["t-del"] = &Task{ID: "t-del", Title: "Delegated task", Owner: "s-c", Project: cwd, Status: "queued", ReadOnly: true, Started: now(), Members: []string{"s-c"}}
		st.Tasks["t-leader-ro"] = &Task{ID: "t-leader-ro", Title: "Leader RO", Owner: Leader, Project: cwd, Status: "running", ReadOnly: true, Started: now(), Members: []string{Leader}}

		// 1. Senior A on READONLY t-ro receives cross-group peer message AND unrelated-task answer -> MUST keep t-ro!
		st.Agents["s-a"] = &Agent{
			ID: "s-a", Name: "senior-a", Role: "senior", Parent: Leader, TaskID: "t-ro", Status: "waiting_peer",
			Project: cwd, Path: cwd, Model: DefaultModel, Updated: now(),
			Inbox: []Envelope{
				{ID: "e-peer", From: "s-b", To: "s-a", TaskID: "t-rw", Kind: "peer", Text: "cross-group question", At: now()},
				{ID: "e-ans-other", From: "user", To: "s-a", TaskID: "t-rw", Kind: "answer", Text: "unrelated task answer", At: now()},
			},
		}

		// 2. Leader receives senior handoff and question from t-rw while Leader has t-leader-ro -> MUST NOT bind to t-rw!
		st.Agents[Leader].TaskID = "t-leader-ro"
		st.Agents[Leader].Status = "queued"
		st.Agents[Leader].Inbox = []Envelope{
			{ID: "e-handoff", From: "s-b", To: Leader, TaskID: "t-rw", Kind: "handoff", Text: "senior b finished", At: now()},
			{ID: "e-question", From: "s-b", To: Leader, TaskID: "t-rw", Kind: "question", Text: "senior b asks user", At: now()},
		}

		// 3. Senior C (idle, TaskID=="") receives explicit delegate -> MUST bind to t-del!
		st.Agents["s-c"] = &Agent{
			ID: "s-c", Name: "senior-c", Role: "senior", Parent: Leader, TaskID: "", Status: "queued",
			Project: cwd, Path: cwd, Model: DefaultModel, Updated: now(),
			Inbox: []Envelope{
				{ID: "e-del", From: Leader, To: "s-c", TaskID: "t-del", Kind: "delegate", Text: "inspect safely", At: now()},
			},
		}

		// 4. Senior D (TaskID=="") receives answer linked to its own question on t-d -> binds to t-d!
		st.Tasks["t-d"] = &Task{ID: "t-d", Title: "Linked Answer RO", Owner: "s-d", Project: cwd, Status: "running", ReadOnly: true, Started: now(), Members: []string{"s-d"}}
		st.Questions["q-d"] = &Question{ID: "q-d", AgentID: "s-d", TaskID: "t-d", Text: "Proceed?", Answer: "Yes", At: now()}
		st.Agents["s-d"] = &Agent{
			ID: "s-d", Name: "senior-d", Role: "senior", Parent: Leader, TaskID: "", Status: "queued",
			Project: cwd, Path: cwd, Model: DefaultModel, Updated: now(),
			Inbox: []Envelope{
				{ID: "e-ans-linked", From: "user", To: "s-d", TaskID: "t-d", Kind: "answer", ReplyTo: "q-d", Text: "Yes", At: now()},
			},
		}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	e.wake("s-a")
	e.wake(Leader)
	e.wake("s-c")
	e.wake("s-d")

	liveTestWaitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(observedTask["s-a"]) == 2 && len(observedTask[Leader]) == 2 && len(observedTask["s-c"]) == 1 && len(observedTask["s-d"]) == 1
	})

	mu.Lock()
	defer mu.Unlock()

	for i, tid := range observedTask["s-a"] {
		if tid != "t-ro" || !observedRO["s-a"][i] {
			t.Fatalf("s-a turn %d rebound away from READONLY t-ro: task=%q ro=%v", i, tid, observedRO["s-a"][i])
		}
	}
	for i, tid := range observedTask[Leader] {
		if tid == "t-rw" {
			t.Fatalf("leader turn %d was erroneously rebound to senior task t-rw", i)
		}
	}
	if observedTask[Leader][0] != "t-leader-ro" || !observedRO[Leader][0] {
		t.Fatalf("leader turn 0 did not preserve t-leader-ro: task=%q ro=%v", observedTask[Leader][0], observedRO[Leader][0])
	}
	if observedTask["s-c"][0] != "t-del" || !observedRO["s-c"][0] {
		t.Fatalf("s-c delegate did not bind t-del: task=%q ro=%v", observedTask["s-c"][0], observedRO["s-c"][0])
	}
	if observedTask["s-d"][0] != "t-d" || !observedRO["s-d"][0] {
		t.Fatalf("s-d linked answer did not restore t-d: task=%q ro=%v", observedTask["s-d"][0], observedRO["s-d"][0])
	}
}

func TestWorkerNonUserUnreadMessagesDoNotSkipToolBatch(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	tool1Entered := make(chan struct{})
	releaseTool1 := make(chan struct{})
	var tool1Ran atomic.Bool
	var tool2Ran atomic.Bool
	var sawSkippedTool atomic.Bool
	var peerTurns atomic.Int32
	var chatNum atomic.Int32

	planner := &liveTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
			n := chatNum.Add(1)
			if n == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "tc-1", Type: "function", Function: llm.ToolCallFunction{Name: "t1", Arguments: `{}`}},
						{ID: "tc-2", Type: "function", Function: llm.ToolCallFunction{Name: "t2", Arguments: `{}`}},
					},
				}, nil
			}
			for _, m := range a.History {
				if m.Role == "tool" && strings.Contains(m.Content, "skipped") {
					sawSkippedTool.Store(true)
				}
			}
			last := a.History[len(a.History)-1].Content
			if strings.Contains(last, "PEER_NON_STEERING") || strings.Contains(last, "DECISION_COPY") {
				peerTurns.Add(1)
			}
			return llm.Message{Role: "assistant", Content: "done"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerFinishFn = func(a Agent, answer string) error { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		switch call.Function.Name {
		case "t1":
			tool1Ran.Store(true)
			close(tool1Entered)
			<-releaseTool1
			return "tool1-ok", false, nil
		case "t2":
			tool2Ran.Store(true)
			return "tool2-ok", false, nil
		default:
			return "ok", false, nil
		}
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "run both tools"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	<-tool1Entered

	// Deliver non-user peer message and copied decision notice while tool1 is running.
	if err := store.Update(func(st *State) error {
		st.Agents[Leader].Inbox = append(st.Agents[Leader].Inbox,
			Envelope{ID: "peer-mid", From: "senior-2", To: Leader, TaskID: "t-other", Kind: "peer", Text: "PEER_NON_STEERING", At: now()},
			Envelope{ID: "dec-mid", From: "user", To: Leader, TaskID: "t-other", Kind: "decision", Text: "DECISION_COPY", At: now()},
		)
		return nil
	}); err != nil {
		t.Fatalf("inject peer messages: %v", err)
	}
	close(releaseTool1)

	liveTestWaitFor(t, 3*time.Second, func() bool {
		return peerTurns.Load() >= 2 && engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	if !tool1Ran.Load() || !tool2Ran.Load() {
		t.Fatalf("both tools must execute when only non-user messages are unread: tool1=%v tool2=%v", tool1Ran.Load(), tool2Ran.Load())
	}
	if sawSkippedTool.Load() {
		t.Fatal("non-user unread messages must NOT skip remaining tools in batch")
	}
}

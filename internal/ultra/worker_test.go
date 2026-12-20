package ultra

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"euler/internal/llm"
)

func TestWorkerSerializedPerSessionAndConcurrentAcrossSessions(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var leaderActive atomic.Int32
	var leaderOverlap atomic.Bool

	bothEntered := make(chan struct{}, 2)
	releaseBoth := make(chan struct{})
	var seniorCalls atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if a.ID == Leader {
				if leaderActive.Add(1) > 1 {
					leaderOverlap.Store(true)
				}
				time.Sleep(40 * time.Millisecond)
				leaderActive.Add(-1)
				return llm.Message{Role: "assistant", Content: "leader reply"}, nil
			}
			// Two different seniors run concurrently and meet at the barrier.
			if seniorCalls.Add(1) <= 2 {
				bothEntered <- struct{}{}
				<-releaseBoth
			}
			return llm.Message{Role: "assistant", Content: "senior reply"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// Create two seniors.
	s1Snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "s1"})
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s2Snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "s2"})
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}
	var s1ID, s2ID string
	for _, a := range s1Snap.Agents {
		if a.Name == "s1" {
			s1ID = a.ID
		}
	}
	for _, a := range s2Snap.Agents {
		if a.Name == "s2" {
			s2ID = a.ID
		}
	}

	// Send two prompts rapidly to Leader -> must execute strictly serially.
	for i := 0; i < 3; i++ {
		if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: fmt.Sprintf("msg-%d", i)}); err != nil {
			t.Fatalf("prompt leader %d: %v", i, err)
		}
	}

	// Send prompts to s1 and s2 -> must execute concurrently!
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: s1ID, Text: "work 1"}); err != nil {
		t.Fatalf("prompt s1: %v", err)
	}
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: s2ID, Text: "work 2"}); err != nil {
		t.Fatalf("prompt s2: %v", err)
	}

	// Wait until BOTH s1 and s2 are simultaneously inside Chat!
	for i := 0; i < 2; i++ {
		select {
		case <-bothEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("expected s1 and s2 to execute concurrently")
		}
	}
	close(releaseBoth)

	engineTestWaitFor(t, 3*time.Second, func() bool {
		l := engineTestAgentByID(t, store, Leader)
		s1 := engineTestAgentByID(t, store, s1ID)
		s2 := engineTestAgentByID(t, store, s2ID)
		return l.Status == "idle" && len(l.History) >= 6 && s1.Status == "completed" && s2.Status == "completed"
	})

	if leaderOverlap.Load() {
		t.Fatal("detected concurrent turns for the same session")
	}
}

func TestWorkerLostWakePrevention(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	const totalMessages = 20
	var processed atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			processed.Add(1)
			return llm.Message{Role: "assistant", Content: "ack"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	var wg sync.WaitGroup
	for i := 0; i < totalMessages; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := e.Handle(context.Background(), Request{Op: "prompt", Text: fmt.Sprintf("burst-%d", idx)})
			if err != nil {
				t.Errorf("prompt %d: %v", idx, err)
			}
			// Extra concurrent wakes to exercise dirty-bit coalescing.
			e.wake(Leader)
		}(i)
	}
	wg.Wait()

	engineTestWaitFor(t, 5*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "idle" && len(a.Inbox) == 0 && a.Pending == nil && processed.Load() == totalMessages
	})
}

func TestWorkerReloadsAgentCheckpointsAndNoIterationCap(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	const toolSteps = 25 // Prove no low iteration cap on normal multi-step jobs.
	var step atomic.Int32
	var finishSawPersistedAnswer atomic.Bool
	var sawFreshSummary atomic.Bool

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			n := step.Add(1)
			if n == 2 && a.Summary == "updated-by-tool-1" {
				sawFreshSummary.Store(true)
			}
			if n <= toolSteps {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:   fmt.Sprintf("call-%d", n),
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "step_tool",
							Arguments: fmt.Sprintf(`{"step":%d}`, n),
						},
					}},
				}, nil
			}
			return llm.Message{Role: "assistant", Content: "all 25 steps complete"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	e.workerSystemFn = func(a Agent) string { return "sys" }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		if call.ID == "call-1" {
			_ = store.Update(func(st *State) error {
				st.Agents[a.ID].Summary = "updated-by-tool-1"
				return nil
			})
		}
		return "ok-" + call.ID, false, nil
	}
	e.workerFinishFn = func(a Agent, answer string) error {
		// Verify assistant final answer was ALREADY persisted before finish() is called!
		persisted := engineTestAgentByID(t, store, a.ID)
		if len(persisted.History) > 0 {
			last := persisted.History[len(persisted.History)-1]
			if last.Role == "assistant" && last.Content == answer {
				finishSawPersistedAnswer.Store(true)
			}
		}
		return store.Update(func(st *State) error {
			st.Agents[a.ID].Status = "idle"
			st.Agents[a.ID].Pending = nil
			return nil
		})
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "run 25 steps"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	engineTestWaitFor(t, 5*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "idle" && step.Load() == toolSteps+1
	})

	if !sawFreshSummary.Load() {
		t.Fatal("worker did not reload fresh Agent before next LLM call")
	}
	if !finishSawPersistedAnswer.Load() {
		t.Fatal("finish() was called before assistant final answer was persisted")
	}
	leader := engineTestAgentByID(t, store, Leader)
	if leader.Pending != nil {
		t.Fatalf("Pending must be cleared after finish, got %+v", leader.Pending)
	}
	// 1 user + 25*(assistant + tool) + 1 final assistant = 52 messages.
	wantMsgs := 1 + 2*toolSteps + 1
	if len(leader.History) != wantMsgs {
		t.Fatalf("len(History) = %d, want %d", len(leader.History), wantMsgs)
	}
}

func TestWorkerCooperativeMidTurnSteering(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	tool1Started := make(chan struct{})
	releaseTool1 := make(chan struct{})
	var tool1Ran atomic.Bool
	var tool2Ran atomic.Bool
	var secondChatSawSteer atomic.Bool
	var secondChatSawSkipped atomic.Bool
	var secondChatSawRO atomic.Bool
	var chatNum atomic.Int32

	planner := &engineTestPlanner{}
	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	planner.chatFn = func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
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
		// Inspect history seen on second Chat after cooperative steering.
		for _, m := range a.History {
			if m.Role == "tool" && m.ToolCallID == "tc-2" && strings.Contains(m.Content, "skipped") {
				secondChatSawSkipped.Store(true)
			}
			if m.Role == "user" && strings.Contains(m.Content, "READONLY pivot now") {
				secondChatSawSteer.Store(true)
			}
		}
		_ = store.View(func(st *State) error {
			if a.TaskID != "" && st.Tasks[a.TaskID] != nil {
				secondChatSawRO.Store(st.Tasks[a.TaskID].ReadOnly)
			}
			return nil
		})
		return llm.Message{Role: "assistant", Content: "pivoted"}, nil
	}

	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		switch call.Function.Name {
		case "t1":
			tool1Ran.Store(true)
			close(tool1Started)
			<-releaseTool1
			return "tool1-complete", false, nil
		case "t2":
			tool2Ran.Store(true)
			return "tool2-complete", false, nil
		default:
			return "ok", false, nil
		}
	}

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "start work"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	<-tool1Started

	// Send cooperative steering prompt with READONLY while tool1 is executing!
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "READONLY pivot now"}); err != nil {
		t.Fatalf("steer prompt: %v", err)
	}
	close(releaseTool1)

	engineTestWaitFor(t, 3*time.Second, func() bool {
		return chatNum.Load() >= 2 && engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	if !tool1Ran.Load() {
		t.Fatal("tool1 should have finished cleanly")
	}
	if tool2Ran.Load() {
		t.Fatal("tool2 should have been skipped after cooperative steering")
	}
	if !secondChatSawSkipped.Load() {
		t.Fatal("expected synthetic skipped tool result for tc-2")
	}
	if !secondChatSawSteer.Load() {
		t.Fatal("expected steering message injected before next Chat")
	}
	if !secondChatSawRO.Load() {
		t.Fatal("expected READONLY enforced on steered turn")
	}
}

func TestWorkerBadToolCallsAndToolErrors(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var chatNum atomic.Int32
	var execCalls atomic.Int32
	var sawErrors int

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			n := chatNum.Add(1)
			if n == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "bad-empty", Type: "function", Function: llm.ToolCallFunction{Name: "", Arguments: `{}`}},
						{ID: "bad-json", Type: "function", Function: llm.ToolCallFunction{Name: "bash", Arguments: `{not-json`}},
						{ID: "exec-err", Type: "function", Function: llm.ToolCallFunction{Name: "failing_tool", Arguments: `{}`}},
					},
				}, nil
			}
			for _, m := range a.History {
				if m.Role == "tool" && strings.Contains(m.Content, "error:") {
					sawErrors++
				}
			}
			return llm.Message{Role: "assistant", Content: "recovered from errors"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		execCalls.Add(1)
		return "", false, errors.New("permission denied")
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "try tools"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	engineTestWaitFor(t, 3*time.Second, func() bool {
		return chatNum.Load() >= 2 && engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	if execCalls.Load() != 1 {
		t.Fatalf("expected execute called only once (for failing_tool, not invalid calls), got %d", execCalls.Load())
	}
	if sawErrors != 3 {
		t.Fatalf("expected 3 tool error messages in history, got %d", sawErrors)
	}
}

func TestWorkerSuspendWaitingPeerAndWakeOnHandoff(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var chatNum atomic.Int32
	var sawHandoffWithOrigin atomic.Bool

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			n := chatNum.Add(1)
			if n == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:       "wait-1",
						Type:     "function",
						Function: llm.ToolCallFunction{Name: "wait", Arguments: `{"reason":"awaiting junior"}`},
					}},
				}, nil
			}
			last := a.History[len(a.History)-1].Content
			if strings.Contains(last, "from: junior-1") && strings.Contains(last, "kind: handoff") && strings.Contains(last, "tests passed") {
				sawHandoffWithOrigin.Store(true)
			}
			return llm.Message{Role: "assistant", Content: "consolidated report"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		// Mimic tools.go setting waiting_peer before returning suspend=true.
		_ = store.Update(func(st *State) error {
			st.Agents[a.ID].Status = "waiting_peer"
			return nil
		})
		return "waiting for junior", true, nil
	}
	defer e.Close()

	snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "senior-waiter"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var seniorID string
	for _, a := range snap.Agents {
		if a.Name == "senior-waiter" {
			seniorID = a.ID
		}
	}

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: seniorID, Text: "coordinate junior"}); err != nil {
		t.Fatalf("prompt senior: %v", err)
	}

	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, seniorID)
		return a.Status == "waiting_peer" && a.Pending == nil
	})

	// Enqueue child handoff and wake the waiting_peer senior!
	if err := store.Update(func(st *State) error {
		st.Agents[seniorID].Inbox = append(st.Agents[seniorID].Inbox, Envelope{
			ID:     newID(),
			From:   "junior-1",
			To:     seniorID,
			TaskID: st.Agents[seniorID].TaskID,
			Kind:   "handoff",
			Text:   "tests passed",
			At:     now(),
		})
		return nil
	}); err != nil {
		t.Fatalf("enqueue handoff: %v", err)
	}
	e.wake(seniorID)

	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, seniorID)
		return a.Status == "completed" && chatNum.Load() >= 2
	})

	if !sawHandoffWithOrigin.Load() {
		t.Fatal("senior did not receive handoff with origin labels")
	}
}

func TestWorkerCompactionAtThreshold(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var chatSawCompacted atomic.Bool
	planner := &engineTestPlanner{
		compactFn: func(ctx context.Context, a Agent) ([]llm.Message, error) {
			return []llm.Message{{Role: "user", Content: "COMPACTED_SUMMARY"}}, nil
		},
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if len(a.History) == 1 && a.History[0].Content == "COMPACTED_SUMMARY" {
				chatSawCompacted.Store(true)
			}
			return llm.Message{Role: "assistant", Content: strings.Repeat("x", 300)}, nil
		},
	}

	e, err := NewEngine(store, Policy{CompactTokens: 50}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// Turn 1 builds up >50 tokens in History.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: strings.Repeat("a", 250)}); err != nil {
		t.Fatalf("prompt 1: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	// Turn 2 has len(History) > 1 and estimated tokens >= 50 -> triggers Compact!
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "follow up"}); err != nil {
		t.Fatalf("prompt 2: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return chatSawCompacted.Load() && engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	planner.mu.Lock()
	runs := planner.compactRuns
	planner.mu.Unlock()
	if runs != 1 {
		t.Fatalf("compactRuns = %d, want 1", runs)
	}
}

func TestWorkerPauseMidToolBatchPreservesSideEffects(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	tool1Entered := make(chan struct{})
	releaseTool1 := make(chan struct{})
	var tool1Runs atomic.Int32
	var tool2Runs atomic.Int32
	var chatCalls atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			n := chatCalls.Add(1)
			if n == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "side-1", Type: "function", Function: llm.ToolCallFunction{Name: "side_effect", Arguments: `{}`}},
						{ID: "side-2", Type: "function", Function: llm.ToolCallFunction{Name: "second_step", Arguments: `{}`}},
					},
				}, nil
			}
			return llm.Message{Role: "assistant", Content: "finished after resume"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		switch call.Function.Name {
		case "side_effect":
			tool1Runs.Add(1)
			close(tool1Entered)
			<-releaseTool1
			return "committed-side-effect", false, nil
		case "second_step":
			tool2Runs.Add(1)
			return "second-done", false, nil
		default:
			return "ok", false, nil
		}
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "run batch"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	<-tool1Entered

	// Pause while side_effect tool is running: tool1 must finish cleanly, tool2 must be skipped.
	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: Leader}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	close(releaseTool1)

	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "paused" && len(a.History) == 4 // user + assistant + tool1 + tool2(skipped)
	})

	if tool1Runs.Load() != 1 || tool2Runs.Load() != 0 {
		t.Fatalf("tool1Runs=%d tool2Runs=%d, want 1 and 0", tool1Runs.Load(), tool2Runs.Load())
	}

	// Resume -> continues from checkpoint WITHOUT rerunning tool1!
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: Leader}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "idle" && chatCalls.Load() >= 2
	})
	if tool1Runs.Load() != 1 {
		t.Fatalf("side_effect tool was re-run after resume! runs=%d", tool1Runs.Load())
	}
}

func TestWorkerNewDeputyAutoWakesAfterTool(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	deputyID := "senior-deputy-auto"
	var deputyRan atomic.Bool
	var leaderStep atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if a.ID == deputyID {
				deputyRan.Store(true)
				return llm.Message{Role: "assistant", Content: "deputy complete"}, nil
			}
			if leaderStep.Add(1) == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:       "del-1",
						Type:     "function",
						Function: llm.ToolCallFunction{Name: "delegate", Arguments: `{}`},
					}},
				}, nil
			}
			return llm.Message{Role: "assistant", Content: "delegated"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		// Enqueue assignment to a brand-new deputy WITHOUT calling e.wake(deputyID)!
		err := store.Update(func(st *State) error {
			st.Agents[deputyID] = &Agent{
				ID:      deputyID,
				Name:    "auto-deputy",
				Role:    "senior",
				Parent:  Leader,
				Status:  "queued",
				Project: st.Project,
				Path:    st.Project,
				Model:   DefaultModel,
				Inbox: []Envelope{{
					ID:   newID(),
					From: Leader,
					To:   deputyID,
					Kind: "delegate",
					Text: "build subsystem",
					At:   now(),
				}},
				Updated: now(),
			}
			return nil
		})
		return "delegated", false, err
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "delegate work"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	engineTestWaitFor(t, 3*time.Second, func() bool {
		return deputyRan.Load() && engineTestAgentByID(t, store, deputyID).Status == "completed"
	})
}

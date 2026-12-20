package ultra

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"euler/internal/llm"
)

type workerSlot struct {
	running    bool
	dirty      bool
	done       chan struct{}
	runCancel  context.CancelFunc
	chatCancel context.CancelFunc
}

func (e *Engine) workerLoop(id string, slot *workerSlot) {
	defer e.engineWG.Done()
	defer func() {
		if slot.done != nil {
			close(slot.done)
		}
	}()

	for {
		e.engineMu.Lock()
		if e.engineClosed {
			slot.running = false
			slot.runCancel = nil
			slot.chatCancel = nil
			delete(e.engineWorkers, id)
			e.engineMu.Unlock()
			return
		}
		// Clear dirty BEFORE inspecting DB so any concurrent wake sets dirty=true.
		slot.dirty = false
		runCtx, runCancel := context.WithCancel(e.engineCtx)
		slot.runCancel = runCancel
		slot.chatCancel = nil
		e.engineMu.Unlock()

		didWork := e.workerDrainOnce(runCtx, id, slot)
		runCancel()

		e.engineMu.Lock()
		slot.runCancel = nil
		slot.chatCancel = nil
		if e.engineClosed {
			slot.running = false
			delete(e.engineWorkers, id)
			e.engineMu.Unlock()
			return
		}
		if slot.dirty || didWork {
			e.engineMu.Unlock()
			continue
		}
		slot.running = false
		delete(e.engineWorkers, id)
		e.engineMu.Unlock()
		return
	}
}

func (e *Engine) workerDrainOnce(runCtx context.Context, id string, slot *workerSlot) bool {
	if runCtx.Err() != nil {
		return false
	}
	claimed, err := e.workerClaimWork(id)
	if err != nil || !claimed {
		return false
	}
	e.workerRunTurn(runCtx, id, slot)
	return true
}

func (e *Engine) workerClaimWork(id string) (bool, error) {
	claimed := false
	ts := now()

	err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		a := st.Agents[id]
		if a == nil {
			return nil
		}

		switch a.Status {
		case "paused", "recovery", "cancelled":
			return nil
		}
		if engineHasRecoveryLease(st, a.ID) {
			a.Status = "recovery"
			a.Updated = ts
			return nil
		}

		if a.Pending != nil && a.Status != "waiting_user" {
			// Resuming a previously started turn; user message is already in History.
			a.Status = "running"
			a.Updated = ts
			if a.Model == "" {
				a.Model = e.engineModelForRole(a.Role)
			}
			if a.TaskID != "" {
				if t := st.Tasks[a.TaskID]; t != nil && (t.Status == "queued" || t.Status == "paused") {
					t.Status = "running"
				}
			}
			claimed = true
			return nil
		}

		if len(a.Inbox) == 0 {
			if a.Status == "queued" {
				nextStatus, _ := e.engineRestoreStatusFor(st, a)
				a.Status = nextStatus
				a.Updated = ts
			}
			return nil
		}

		idx, ok := workerPickNextEnvelope(st, a)
		if !ok {
			if a.Status == "queued" {
				a.Status = "waiting_user"
				a.Updated = ts
			}
			return nil
		}

		env := a.Inbox[idx]
		a.Inbox = append(a.Inbox[:idx], a.Inbox[idx+1:]...)
		envCopy := env
		a.Pending = &envCopy

		if a.Role == Leader && a.TaskID == "" && st.Project != "" {
			a.Project = st.Project
			if p := e.engineProjectPath(st.Project); p != "" {
				a.Path = p
			}
		}
		workerApplyTaskBinding(st, a, env)

		a.History = append(a.History, llm.Message{
			Role:    "user",
			Content: workerFormatEnvelope(env),
		})
		if env.From != "user" {
			a.Transcript = append(a.Transcript, Line{
				Kind: "peer",
				Text: workerFormatPeerTranscript(env),
				At:   ts,
			})
		}

		a.Status = "running"
		a.Updated = ts
		if a.Model == "" {
			a.Model = e.engineModelForRole(a.Role)
		}
		claimed = true
		return nil
	})
	return claimed, err
}

func (e *Engine) workerRunTurn(runCtx context.Context, id string, slot *workerSlot) {
	defer e.endEdit(id)
	lastCompactedLen := -1

	for {
		if runCtx.Err() != nil {
			return
		}

		// Register chatCancel BEFORE reading DB status so a concurrent pause cannot miss us.
		chatCtx, chatCancel := context.WithCancel(runCtx)
		e.workerSetChatCancel(slot, chatCancel)

		a, ok, err := e.workerLoadAgent(id)
		if err != nil || !ok || a.Status != "running" {
			e.workerSetChatCancel(slot, nil)
			chatCancel()
			return
		}

		// Compact history if estimated tokens reach policy.CompactTokens.
		if e.planner != nil && len(a.History) > 1 && len(a.History) != lastCompactedLen {
			if workerEstimateTokens(a.History) >= e.engineCompactTokens() {
				compacted, compErr := e.planner.Compact(chatCtx, a)
				if compErr == nil && len(compacted) > 0 {
					lastCompactedLen = len(compacted)
					if e.workerPersistCompaction(id, compacted) {
						a, ok, err = e.workerLoadAgent(id)
						if err != nil || !ok || a.Status != "running" {
							e.workerSetChatCancel(slot, nil)
							chatCancel()
							return
						}
					}
				} else if compErr != nil {
					if e.workerShouldAbortAfterCancel(id, chatCtx) {
						e.workerSetChatCancel(slot, nil)
						chatCancel()
						return
					}
					lastCompactedLen = len(a.History)
				}
			}
		}

		if e.planner == nil {
			e.workerSetChatCancel(slot, nil)
			chatCancel()
			e.workerFailTurn(id, "planner is not configured")
			return
		}

		// Build KV-cache-safe static system prompt (`messages[0]`) and attach the
		// live dynamic fleet snapshot ephemerally to the last message of a shallow
		// copy of History so persisted History stays clean and messages[0] + prior
		// turns stay byte-identical across turns for prefix caching.
		sys := e.workerSystem(a)
		toolDefs := e.workerTools(a)
		chatAgent := e.workerAttachEphemeralState(a)

		liveGen := e.live.begin(id)
		chatStart := time.Now()
		var thinkStart time.Time
		var thinkEnd time.Time
		liveChatCtx := withLiveThinkingCallback(chatCtx, func(delta string) {
			if delta == "" {
				return
			}
			if thinkStart.IsZero() {
				thinkStart = time.Now()
			}
			thinkEnd = time.Now()
			e.live.appendThinking(id, liveGen, delta)
		})
		reply, chatErr := e.planner.Chat(liveChatCtx, chatAgent, sys, toolDefs, func(delta string) {
			if delta == "" {
				return
			}
			e.live.append(id, liveGen, delta)
		})
		e.live.clearIfGen(id, liveGen)
		e.workerSetChatCancel(slot, nil)
		chatCancel()
		chatDur := time.Since(chatStart)
		if chatErr == nil {
			e.engineRecordTelemetry(id, chatDur.Milliseconds(), 0, 0, 0)
		}
		var thinkDur time.Duration
		if !thinkStart.IsZero() && !thinkEnd.IsZero() {
			thinkDur = thinkEnd.Sub(thinkStart)
		} else if strings.TrimSpace(reply.ReasoningContent) != "" {
			thinkDur = chatDur
		}

		if chatErr != nil {
			if e.workerShouldAbortAfterCancel(id, runCtx) {
				return
			}
			e.workerFailTurn(id, chatErr.Error())
			return
		}

		reply.Role = "assistant"

		// Final assistant answer (no tool calls).
		if len(reply.ToolCalls) == 0 {
			e.workerCompleteAnswer(id, reply, thinkDur)
			return
		}

		// Execute assistant tool calls and atomically checkpoint the complete exchange.
		continueTurn := e.workerHandleToolExchange(runCtx, id, reply, thinkDur)
		if !continueTurn {
			return
		}
	}
}

func (e *Engine) workerPersistCompaction(id string, compacted []llm.Message) bool {
	applied := false
	ts := now()
	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil || a.Status != "running" {
			return nil
		}
		a.History = append([]llm.Message(nil), compacted...)
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: "compacted context",
			At:   ts,
		})
		applied = true
		return nil
	})
	return applied
}

func (e *Engine) workerCompleteAnswer(id string, reply llm.Message, thinkDur time.Duration) {
	ts := now()
	var freshAgent Agent
	shouldFinish := false

	if err := e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil || a.Status == "cancelled" {
			return nil
		}
		a.History = append(a.History, reply)
		if tText := workerFormatThinkingLine(reply.ReasoningContent, thinkDur); tText != "" {
			a.Transcript = append(a.Transcript, Line{
				Kind: "thinking",
				Text: tText,
				At:   ts,
			})
		}
		if strings.TrimSpace(reply.Content) != "" {
			a.Transcript = append(a.Transcript, Line{
				Kind: "assistant",
				Text: reply.Content,
				At:   ts,
			})
		}
		a.Updated = ts
		if a.Status == "paused" {
			// Answer is persisted; clear Pending so resume does not replay the turn.
			a.Pending = nil
			return nil
		}
		freshAgent = workerCloneAgent(a)
		shouldFinish = true
		return nil
	}); err != nil || !shouldFinish {
		return
	}

	// Call finish() AFTER assistant final answer is persisted and outside DB lock.
	finishErr := e.workerFinish(freshAgent, reply.Content)

	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil {
			return nil
		}
		a.Pending = nil
		a.Updated = now()

		if finishErr != nil {
			a.Transcript = append(a.Transcript, Line{
				Kind: "error",
				Text: finishErr.Error(),
				At:   a.Updated,
			})
			if a.Status == "running" {
				a.Status = "failed"
			}
			return nil
		}

		if a.Status == "running" {
			if a.Role == Leader {
				a.Status = "idle"
			} else {
				a.Status = "completed"
			}
		}

		if a.Role == Leader && a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; engineIsLeaderScratchTask(t) && !workerInboxHasTask(a.Inbox, a.TaskID) {
				if (t.Status == "running" || t.Status == "queued") && len(t.Members) <= 1 {
					t.Status = "completed"
				}
				a.TaskID = ""
			}
		}

		if len(a.Inbox) > 0 && a.Status != "paused" && a.Status != "cancelled" && a.Status != "recovery" {
			if _, ok := workerPickNextEnvelope(st, a); ok {
				a.Status = "queued"
			}
		}
		return nil
	})

	e.workerWakeQueuedOthers(id)
	e.engineMaybeEvict()
}

func (e *Engine) workerHandleToolExchange(runCtx context.Context, id string, reply llm.Message, thinkDur time.Duration) bool {
	toolResults := make([]llm.Message, 0, len(reply.ToolCalls))
	toolLines := make([]Line, 0, len(reply.ToolCalls))

	suspended := false
	steered := false
	pausedMidBatch := false

	for i := range reply.ToolCalls {
		call := reply.ToolCalls[i]
		if strings.TrimSpace(call.ID) == "" {
			call.ID = newID()
			reply.ToolCalls[i].ID = call.ID
		}

		if suspended {
			toolResults = append(toolResults, llm.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    "skipped: agent suspended waiting for external input",
			})
			continue
		}
		if steered {
			toolResults = append(toolResults, llm.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    "skipped: user steered the conversation",
			})
			continue
		}
		if pausedMidBatch {
			toolResults = append(toolResults, llm.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    "skipped: agent paused",
			})
			continue
		}

		if runCtx.Err() != nil {
			return false
		}

		// Reload fresh Agent before each tool execution.
		a, ok, err := e.workerLoadAgent(id)
		if err != nil || !ok || a.Status == "cancelled" {
			return false
		}
		if a.Status == "paused" {
			if i == 0 {
				// No tool in this batch has run yet; stop without writing a partial exchange.
				return false
			}
			pausedMidBatch = true
			toolResults = append(toolResults, llm.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Name:       call.Function.Name,
				Content:    "skipped: agent paused",
			})
			continue
		}

		// Validate bad calls as tool errors without risking side effects.
		var res string
		var suspend bool
		var execErr error
		if strings.TrimSpace(call.Function.Name) == "" {
			res = "error: empty tool name"
		} else if args := strings.TrimSpace(call.Function.Arguments); args != "" && !json.Valid([]byte(args)) {
			res = "error: invalid JSON tool arguments"
		} else {
			toolGen := e.live.begin(id)
			e.live.setActivity(id, toolGen, workerFormatLiveToolActivity(call))
			toolStart := time.Now()
			res, suspend, execErr = e.workerExecute(runCtx, a, call)
			toolMS := time.Since(toolStart).Milliseconds()
			e.live.clearIfGen(id, toolGen)
			if runCtx.Err() != nil {
				// Cancelled or engine shutting down mid-tool: do not overwrite cancel or checkpoint uncertain partial state.
				return false
			}
			e.engineRecordTelemetry(id, 0, toolMS, 0, 1)
			if execErr != nil {
				if strings.TrimSpace(res) != "" {
					res = res + "\nerror: " + execErr.Error()
				} else {
					res = "error: " + execErr.Error()
				}
			}
		}

		ts := now()
		toolResults = append(toolResults, llm.Message{
			Role:       "tool",
			ToolCallID: call.ID,
			Name:       call.Function.Name,
			Content:    res,
		})
		toolLines = append(toolLines, Line{
			Kind: "tool",
			Text: workerFormatToolLine(call.Function.Name, call.Function.Arguments, res),
			At:   ts,
		})

		if suspend {
			suspended = true
		}

		// Wake any newly delegated or messaged agents immediately so they run in parallel.
		e.workerWakeQueuedOthers(id)

		// Reload fresh Agent after tool to observe suspend, pause, cancel, or cooperative steering.
		afterA, afterOK, afterErr := e.workerLoadAgent(id)
		if afterErr != nil || !afterOK || afterA.Status == "cancelled" {
			return false
		}
		if afterA.Status == "waiting_user" || afterA.Status == "waiting_peer" || afterA.Status == "waiting_resource" {
			suspended = true
		} else if afterA.Status == "paused" {
			pausedMidBatch = true
		} else if workerInboxHasHighPrioritySteer(afterA.Inbox) && !suspended {
			steered = true
		}
	}

	// Atomically checkpoint the complete assistant + tool-result exchange.
	continueTurn := false
	ts := now()
	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil || a.Status == "cancelled" {
			return nil
		}

		a.History = append(a.History, reply)
		a.History = append(a.History, toolResults...)
		if tText := workerFormatThinkingLine(reply.ReasoningContent, thinkDur); tText != "" {
			a.Transcript = append(a.Transcript, Line{
				Kind: "thinking",
				Text: tText,
				At:   ts,
			})
		}
		if strings.TrimSpace(reply.Content) != "" {
			a.Transcript = append(a.Transcript, Line{
				Kind: "assistant",
				Text: reply.Content,
				At:   ts,
			})
		}
		a.Transcript = append(a.Transcript, toolLines...)
		a.Updated = ts

		if suspended {
			a.Pending = nil
			if a.Status == "running" {
				a.Status = "waiting_peer"
			}
			// Prevent lost wake if a peer/handoff arrived while suspending in waiting_peer,
			// or if a user answer arrived while suspending in waiting_user.
			if a.Status == "waiting_peer" && len(a.Inbox) > 0 {
				a.Status = "queued"
			} else if a.Status == "waiting_user" && engineInboxHasUserOrAnswer(a.Inbox) {
				a.Status = "queued"
			}
			continueTurn = false
			return nil
		}

		if a.Status == "paused" || pausedMidBatch {
			// Leave Pending intact so resume continues cleanly at the next LLM call.
			continueTurn = false
			return nil
		}

		// Apply cooperative mid-turn steering (user prompts, answers, and Leader/Senior
		// steer messages) at the clean post-tool-output boundary. Normal peer messages
		// remain queued in Inbox for subsequent turns.
		if len(a.Inbox) > 0 {
			remaining := make([]Envelope, 0, len(a.Inbox))
			for _, steerEnv := range a.Inbox {
				if workerIsHighPrioritySteer(steerEnv) {
					workerApplyReadOnlySteering(st, a, steerEnv)
					a.History = append(a.History, llm.Message{
						Role:    "user",
						Content: workerFormatEnvelope(steerEnv),
					})
				} else {
					remaining = append(remaining, steerEnv)
				}
			}
			if len(remaining) == 0 {
				a.Inbox = nil
			} else {
				a.Inbox = remaining
			}
		}

		continueTurn = a.Status == "running"
		return nil
	})

	e.workerWakeQueuedOthers(id)
	return continueTurn
}

func workerApplyReadOnlySteering(st *State, a *Agent, env Envelope) {
	isRO := engineHasReadOnlyPrefix(env.Text)
	if !isRO && env.TaskID != "" {
		if t := st.Tasks[env.TaskID]; t != nil && t.ReadOnly {
			isRO = true
		}
	}
	if !isRO {
		return
	}
	if a.TaskID != "" {
		if t := st.Tasks[a.TaskID]; t != nil {
			t.ReadOnly = true
			return
		}
	}
	if env.TaskID != "" {
		a.TaskID = env.TaskID
		if t := st.Tasks[a.TaskID]; t != nil {
			t.ReadOnly = true
			if t.Status == "queued" {
				t.Status = "running"
			}
		}
	}
}

// workerPickNextEnvelope selects the next claimable inbox envelope.
// Pending question answers are always consumed before peer messages.
// Unresolved waiting_user sessions (or agents with an unanswered question)
// never progress on peer input.
func workerPickNextEnvelope(st *State, a *Agent) (int, bool) {
	if a == nil || len(a.Inbox) == 0 {
		return -1, false
	}

	for i, env := range a.Inbox {
		if env.Kind == "answer" {
			return i, true
		}
	}

	if a.Status == "waiting_user" || engineHasUnansweredQuestion(st, a.ID) {
		for i, env := range a.Inbox {
			if engineIsUserEnvelope(env) {
				return i, true
			}
		}
		return -1, false
	}

	for i, env := range a.Inbox {
		if env.Kind == "steer" {
			return i, true
		}
	}

	return 0, true
}

func workerIsHighPrioritySteer(env Envelope) bool {
	return env.Kind == "answer" || env.Kind == "steer" || engineIsUserEnvelope(env)
}

func workerInboxHasHighPrioritySteer(inbox []Envelope) bool {
	for _, env := range inbox {
		if workerIsHighPrioritySteer(env) {
			return true
		}
	}
	return false
}

// workerApplyTaskBinding updates Agent.TaskID ONLY on explicit user assignments,
// delegations, or question answers linked to the same task. Cross-group peer
// messages, handoffs, questions, and decision copies never rebind TaskID, and
// active READONLY tasks are preserved.
func workerApplyTaskBinding(st *State, a *Agent, env Envelope) {
	if a == nil {
		return
	}
	switch {
	case env.Kind == "delegate":
		if env.TaskID != "" {
			a.TaskID = env.TaskID
		}

	case env.From == "user" && (env.Kind == "" || env.Kind == "user"):
		if env.TaskID != "" {
			a.TaskID = env.TaskID
		} else if a.Role == Leader && a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t == nil || engineIsTerminalStatus(t.Status) {
				a.TaskID = ""
			}
		}

	case env.Kind == "answer":
		if env.TaskID != "" {
			if a.TaskID == "" {
				if workerAnswerLinksToTask(st, a, env) {
					a.TaskID = env.TaskID
				}
			} else if a.TaskID == env.TaskID {
				// Linked to the same task; preserve current binding.
			}
		}
	}

	if a.TaskID != "" {
		if t := st.Tasks[a.TaskID]; t != nil {
			if t.Status == "queued" || t.Status == "paused" {
				t.Status = "running"
			}
			if (env.From == "user" || env.Kind == "delegate") && engineHasReadOnlyPrefix(env.Text) {
				t.ReadOnly = true
			}
		}
	}
}

func workerAnswerLinksToTask(st *State, a *Agent, env Envelope) bool {
	if st == nil || a == nil || env.TaskID == "" {
		return false
	}
	t := st.Tasks[env.TaskID]
	if t == nil {
		return false
	}
	if a.Role == Leader && t.Owner != Leader {
		return false
	}
	if env.ReplyTo != "" {
		if q := st.Questions[env.ReplyTo]; q != nil {
			return q.AgentID == a.ID && q.TaskID == env.TaskID
		}
	}
	return t.Owner == a.ID || slices.Contains(t.Members, a.ID)
}

func workerInboxHasTask(inbox []Envelope, taskID string) bool {
	if taskID == "" {
		return false
	}
	for _, env := range inbox {
		if env.TaskID == taskID {
			return true
		}
	}
	return false
}

func (e *Engine) workerShouldAbortAfterCancel(id string, ctx context.Context) bool {
	if e.engineIsClosed() {
		return true
	}
	a, ok, err := e.workerLoadAgent(id)
	if err != nil || !ok {
		return true
	}
	if a.Status == "paused" || a.Status == "cancelled" {
		return true
	}
	return ctx.Err() != nil && (a.Status == "paused" || a.Status == "cancelled")
}

func (e *Engine) workerFailTurn(id, msg string) {
	ts := now()
	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil || a.Status == "cancelled" || a.Status == "paused" {
			return nil
		}
		a.Status = "failed"
		a.Pending = nil
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "error",
			Text: msg,
			At:   ts,
		})
		if a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && t.Status == "running" {
				t.Status = "failed"
			}
			if a.Role == Leader {
				a.TaskID = ""
			}
		}
		return nil
	})
	e.engineMaybeEvict()
}

func (e *Engine) workerWakeQueuedOthers(excludeID string) {
	var wakeIDs []string
	_ = e.store.View(func(st *State) error {
		for id, a := range st.Agents {
			if a == nil || id == excludeID || len(a.Inbox) == 0 {
				continue
			}
			switch a.Status {
			case "paused", "recovery", "cancelled", "waiting_user":
				continue
			default:
				if engineHasRecoveryLease(st, id) {
					continue
				}
				if engineHasUnansweredQuestion(st, id) && !engineInboxHasUserOrAnswer(a.Inbox) {
					continue
				}
				wakeIDs = append(wakeIDs, id)
			}
		}
		return nil
	})
	for _, id := range wakeIDs {
		e.wake(id)
	}
}

func (e *Engine) workerLoadAgent(id string) (Agent, bool, error) {
	var out Agent
	found := false
	err := e.store.View(func(st *State) error {
		a := st.Agents[id]
		if a == nil {
			return nil
		}
		out = workerCloneAgent(a)
		found = true
		return nil
	})
	return out, found, err
}

func (e *Engine) workerSetChatCancel(slot *workerSlot, fn context.CancelFunc) {
	e.engineMu.Lock()
	slot.chatCancel = fn
	e.engineMu.Unlock()
}

func (e *Engine) workerSystem(a Agent) string {
	if e.workerSystemFn != nil {
		return e.workerSystemFn(a)
	}
	return e.staticSystem(a)
}

// workerAttachEphemeralState returns a shallow copy of a whose last message
// carries the current <ultra_state> snapshot ephemerally for one LLM call,
// leaving a.History in storage untouched and keeping messages[0] + prior turns
// byte-identical for KV prefix caching across all wire protocols.
func (e *Engine) workerAttachEphemeralState(a Agent) Agent {
	if e.workerSystemFn != nil || len(a.History) == 0 {
		return a
	}
	dyn := e.dynamicContext(a)
	budgetNote := e.workerBudgetNote(a)
	bgNote := e.workerActiveBgNote(a)
	if dyn == "" && budgetNote == "" && bgNote == "" {
		return a
	}
	cp := a
	cp.History = append([]llm.Message(nil), a.History...)
	last := &cp.History[len(cp.History)-1]
	var suffix strings.Builder
	if dyn != "" {
		suffix.WriteString("\n\n<ultra_state>\n")
		suffix.WriteString(dyn)
		suffix.WriteString("\n</ultra_state>")
	}
	if bgNote != "" {
		suffix.WriteString("\n\n<active_background_jobs>\n")
		suffix.WriteString(bgNote)
		suffix.WriteString("\n</active_background_jobs>")
	}
	if budgetNote != "" {
		suffix.WriteString("\n\n<budget_note>\n")
		suffix.WriteString(budgetNote)
		suffix.WriteString("\n</budget_note>")
	}
	last.Content = strings.TrimRight(last.Content, "\n") + suffix.String()
	return cp
}

func (e *Engine) workerActiveBgNote(a Agent) string {
	bgs := e.engineActiveBgJobsFor(a.ID, a.TaskID)
	if len(bgs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Running background bash commands (you will be automatically woken when each finishes):\n")
	for _, bg := range bgs {
		fmt.Fprintf(&b, "- %s (pid=%d", bg.jobID, bg.pid)
		if bg.logPath != "" {
			fmt.Fprintf(&b, ", log=%s", bg.logPath)
		}
		fmt.Fprintf(&b, "): %s\n", instrOneLine(bg.command, 120))
	}
	return strings.TrimRight(b.String(), "\n")
}

// workerBudgetNote emits an adaptive soft nudge (never a hard abort) when a
// quick or standard task exceeds its target tool-call budget, preventing
// runaway 70+ call investigations on simple questions.
func (e *Engine) workerBudgetNote(a Agent) string {
	if e == nil || e.store == nil || strings.TrimSpace(a.TaskID) == "" {
		return ""
	}
	var (
		mode      string
		toolCalls int
	)
	_ = e.store.View(func(st *State) error {
		if t := st.Tasks[a.TaskID]; t != nil {
			mode = t.Mode
			toolCalls = t.ToolCalls
		}
		return nil
	})
	switch mode {
	case TaskModeQuick:
		if toolCalls >= 10 {
			return fmt.Sprintf("Soft budget note: this is a 'quick' task and %d tool calls have already run. Wrap up and deliver a concise direct answer with your current findings unless one final targeted command is strictly necessary.", toolCalls)
		}
	case TaskModeStandard:
		if toolCalls >= 35 {
			return fmt.Sprintf("Soft budget note: this 'standard' task has used %d tool calls. Reassess progress, avoid redundant commands, and consolidate toward finishing.", toolCalls)
		}
	}
	return ""
}

func (e *Engine) workerTools(a Agent) []llm.Tool {
	if e.workerToolsFn != nil {
		return e.workerToolsFn(a)
	}
	return e.tools(a)
}

func (e *Engine) workerExecute(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
	if e.workerExecuteFn != nil {
		return e.workerExecuteFn(ctx, a, call)
	}
	return e.execute(ctx, a, call)
}

func (e *Engine) workerFinish(a Agent, answer string) error {
	if e.workerFinishFn != nil {
		return e.workerFinishFn(a, answer)
	}
	return e.finish(a, answer)
}

func workerCloneAgent(a *Agent) Agent {
	if a == nil {
		return Agent{}
	}
	out := *a
	if len(a.History) > 0 {
		out.History = make([]llm.Message, len(a.History))
		for i, m := range a.History {
			mc := m
			if len(m.ToolCalls) > 0 {
				mc.ToolCalls = append([]llm.ToolCall(nil), m.ToolCalls...)
			}
			out.History[i] = mc
		}
	}
	if len(a.Transcript) > 0 {
		out.Transcript = append([]Line(nil), a.Transcript...)
	}
	if len(a.Inbox) > 0 {
		out.Inbox = append([]Envelope(nil), a.Inbox...)
	}
	if a.Pending != nil {
		p := *a.Pending
		out.Pending = &p
	}
	return out
}

func workerFormatEnvelope(env Envelope) string {
	from := strings.TrimSpace(env.From)
	if from == "" {
		from = "system"
	}
	parts := []string{"from: " + from}
	if kind := strings.TrimSpace(env.Kind); kind != "" && kind != "user" {
		parts = append(parts, "kind: "+kind)
	}
	if tid := strings.TrimSpace(env.TaskID); tid != "" {
		parts = append(parts, "task: "+tid)
	}
	if replyTo := strings.TrimSpace(env.ReplyTo); replyTo != "" {
		parts = append(parts, "reply_to: "+replyTo)
	}
	return fmt.Sprintf("[%s]\n%s", strings.Join(parts, " | "), env.Text)
}

func workerFormatPeerTranscript(env Envelope) string {
	from := strings.TrimSpace(env.From)
	if from == "" {
		from = "peer"
	}
	if kind := strings.TrimSpace(env.Kind); kind != "" {
		return fmt.Sprintf("%s (%s): %s", from, kind, env.Text)
	}
	return fmt.Sprintf("%s: %s", from, env.Text)
}

func workerFormatToolLine(name, argsJSON, result string) string {
	const maxLen = 200
	s := strings.TrimSpace(result)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	if name == "" {
		name = "tool"
	}
	label := name
	if argHint := workerToolArgSummary(name, argsJSON); argHint != "" {
		label = fmt.Sprintf("%s(%s)", name, argHint)
	}
	if s == "" {
		return label
	}
	return fmt.Sprintf("%s: %s", label, s)
}

func workerToolArgSummary(name, argsJSON string) string {
	argsJSON = strings.TrimSpace(argsJSON)
	if argsJSON == "" || !strings.HasPrefix(argsJSON, "{") {
		return ""
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &fields); err != nil {
		return ""
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if raw, ok := fields[k]; ok {
				if str, ok := raw.(string); ok {
					str = strings.Join(strings.Fields(strings.TrimSpace(str)), " ")
					if str != "" {
						const maxArg = 60
						if len(str) > maxArg {
							str = str[:maxArg] + "…"
						}
						return fmt.Sprintf("%q", str)
					}
				}
			}
		}
		return ""
	}
	switch name {
	case "memory_search":
		return pick("query", "kind", "scope")
	case "bash":
		return pick("command")
	case "send_peer":
		return pick("to")
	case "board_read":
		return pick("ref", "kind", "task_id")
	case "board_publish":
		return pick("ref", "kind")
	case "memory_publish":
		return pick("kind")
	case "delegate":
		return pick("senior", "junior", "name", "title")
	default:
		return ""
	}
}

func workerFormatThinkingLine(reasoning string, dur time.Duration) string {
	trimmed := strings.TrimSpace(reasoning)
	if trimmed == "" {
		return ""
	}
	const maxStored = 2000
	if len(trimmed) > maxStored {
		trimmed = trimmed[:maxStored] + "…"
	}
	if dur >= 100*time.Millisecond {
		return fmt.Sprintf("for %.1fs\n%s", dur.Seconds(), trimmed)
	}
	return "\n" + trimmed
}

func workerFormatLiveToolActivity(call llm.ToolCall) string {
	name := strings.TrimSpace(call.Function.Name)
	if name == "" {
		return "Tool"
	}
	arg := strings.Trim(workerToolArgSummary(name, call.Function.Arguments), `"`)
	if name == toolNameBash {
		if arg != "" {
			return "Bash: (" + arg + ")"
		}
		return "Bash"
	}
	if arg != "" {
		return name + ": (" + arg + ")"
	}
	return name
}

func workerEstimateTokens(history []llm.Message) int {
	totalChars := 0
	for _, m := range history {
		totalChars += len(m.Role) + len(m.Content) + len(m.ReasoningContent) + len(m.Name) + len(m.ToolCallID) + 16
		for _, tc := range m.ToolCalls {
			totalChars += len(tc.ID) + len(tc.Function.Name) + len(tc.Function.Arguments) + 16
		}
	}
	return (totalChars + 3) / 4
}

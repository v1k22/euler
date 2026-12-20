package ultra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"euler/internal/llm"
)

// TestUltraFlowDelegationQuestionRestartAndReplay exercises the real
// OpenStore + NewEngine + Handle + worker + collaboration + instructions stack
// end-to-end using a scripted Planner that emits actual tool calls (no engine
// hooks, no collab hooks, no external network calls).
func TestUltraFlowDelegationQuestionRestartAndReplay(t *testing.T) {
	ctx := context.Background()
	storeDir := t.TempDir()
	workDir := t.TempDir()

	canonWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		canonWorkDir = filepath.Clean(workDir)
	}

	policy, err := LoadPolicy(storeDir)
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}

	planner := newFlowScriptedPlanner(canonWorkDir)

	// Phase 1: Boot store + engine #1.
	store1, err := OpenStore(storeDir)
	if err != nil {
		t.Fatalf("OpenStore(1): %v", err)
	}
	eng1, err := NewEngine(store1, policy, planner, workDir)
	if err != nil {
		_ = store1.Close()
		t.Fatalf("NewEngine(1): %v", err)
	}
	eng1Closed := false
	store1Closed := false
	defer func() {
		if !eng1Closed {
			_ = eng1.Close()
		}
		if !store1Closed {
			_ = store1.Close()
		}
	}()

	// Send initial user request to Leader.
	// Leader delegates to auth-senior -> auth-senior delegates to parser-junior
	// and validator-junior -> parser-junior calls ask_user with choices ->
	// validator-junior finishes and hands off -> auth-senior stays waiting_peer.
	if _, err := eng1.Handle(ctx, Request{
		Op:   "prompt",
		Text: "AUTH_FEATURE_INIT: Implement auth token parser and validator modules.",
	}); err != nil {
		t.Fatalf("Handle(prompt initial): %v", err)
	}

	// Wait for the pre-restart quiescent state:
	// - Leader saw the user question notification and returned to idle.
	// - auth-senior delegated both juniors, absorbed validator-junior's handoff, and is waiting_peer.
	// - parser-junior is suspended in waiting_user with an unanswered question with choices.
	// - validator-junior completed its slice and recorded its handoff.
	var (
		authSeniorID      string
		parserJuniorID    string
		validatorJuniorID string
		authTaskID        string
		questionID        string
	)
	flowWaitForState(t, store1, planner, 10*time.Second, "pre-restart checkpoint (question pending, validator done, senior waiting_peer, leader idle)", func(st *State) bool {
		if err := planner.firstErr(); err != nil {
			return true
		}
		leader := st.Agents[Leader]
		authSenior := flowFindAgentByName(st, "auth-senior")
		parserJr := flowFindAgentByName(st, "parser-junior")
		validatorJr := flowFindAgentByName(st, "validator-junior")
		if leader == nil || authSenior == nil || parserJr == nil || validatorJr == nil {
			return false
		}
		if !planner.hasFlag("leader_saw_question") {
			return false
		}
		if leader.Status != "idle" || leader.Pending != nil || len(leader.Inbox) != 0 {
			return false
		}
		if authSenior.Status != "waiting_peer" || authSenior.Pending != nil || len(authSenior.Inbox) != 0 {
			return false
		}
		if parserJr.Status != "waiting_user" || parserJr.Pending != nil || len(parserJr.Inbox) != 0 {
			return false
		}
		if validatorJr.Status != "completed" || validatorJr.Pending != nil || len(validatorJr.Inbox) != 0 {
			return false
		}
		task := st.Tasks[authSenior.TaskID]
		if task == nil || strings.TrimSpace(task.Handoffs[validatorJr.ID]) == "" {
			return false
		}
		q := flowFirstUnansweredQuestion(st)
		if q == nil || q.AgentID != parserJr.ID {
			return false
		}
		authSeniorID = authSenior.ID
		parserJuniorID = parserJr.ID
		validatorJuniorID = validatorJr.ID
		authTaskID = task.ID
		questionID = q.ID
		return true
	})
	planner.assertNoError(t)

	// Verify public Snapshot before detach/restart.
	snapPreRestart, err := eng1.Handle(ctx, Request{Op: "status"})
	if err != nil {
		t.Fatalf("Handle(status pre-restart): %v", err)
	}
	if len(snapPreRestart.Questions) != 1 {
		t.Fatalf("pre-restart unanswered questions = %d, want 1 (%+v)", len(snapPreRestart.Questions), snapPreRestart.Questions)
	}
	qPre := snapPreRestart.Questions[0]
	if qPre.ID != questionID || qPre.AgentID != parserJuniorID || qPre.TaskID != authTaskID {
		t.Fatalf("unexpected pre-restart question: %+v (want id=%s agent=%s task=%s)", qPre, questionID, parserJuniorID, authTaskID)
	}
	if len(qPre.Options) != 2 || !slices.Contains(qPre.Options, "Use Ed25519 keys") || !slices.Contains(qPre.Options, "Use RS256 keys") {
		t.Fatalf("question choices not preserved: %+v", qPre.Options)
	}
	flowAssertSnapshotPrivacy(t, snapPreRestart)

	// Verify durable state invariants before restart:
	// - Senior owns authTask, both Juniors share authTask and Parent == authSeniorID.
	// - validator-junior has persisted summary (<=5 lines) and board evidence; parser-junior has no summary yet.
	// - authTask is still running (Senior did not complete prematurely).
	if err := store1.View(func(st *State) error {
		task := st.Tasks[authTaskID]
		if task == nil {
			return fmt.Errorf("auth task %s missing", authTaskID)
		}
		if task.Owner != authSeniorID {
			return fmt.Errorf("auth task owner = %q, want %q", task.Owner, authSeniorID)
		}
		if task.Status != "running" {
			return fmt.Errorf("auth task status = %q, want running while parser-junior waits for user", task.Status)
		}
		for _, memberID := range []string{authSeniorID, parserJuniorID, validatorJuniorID} {
			if !slices.Contains(task.Members, memberID) {
				return fmt.Errorf("auth task members %v missing %s", task.Members, memberID)
			}
		}
		parserJr := st.Agents[parserJuniorID]
		validatorJr := st.Agents[validatorJuniorID]
		if parserJr.Parent != authSeniorID || validatorJr.Parent != authSeniorID {
			return fmt.Errorf("junior parents mismatch: parser=%q validator=%q want=%q", parserJr.Parent, validatorJr.Parent, authSeniorID)
		}
		if parserJr.TaskID != authTaskID || validatorJr.TaskID != authTaskID {
			return fmt.Errorf("junior TaskIDs mismatch: parser=%q validator=%q want=%q", parserJr.TaskID, validatorJr.TaskID, authTaskID)
		}
		if strings.TrimSpace(parserJr.Summary) != "" {
			return fmt.Errorf("parser-junior summary should be empty before report, got %q", parserJr.Summary)
		}
		if strings.TrimSpace(validatorJr.Summary) == "" || flowNonEmptyLineCount(validatorJr.Summary) > 5 {
			return fmt.Errorf("validator-junior summary invalid (must be 1..5 lines): %q", validatorJr.Summary)
		}
		if !flowBoardHasAuthorAndRef(task.Board, validatorJuniorID, "validator-report@v1") {
			return fmt.Errorf("expected validator-junior board evidence validator-report@v1, got %+v", task.Board)
		}
		return nil
	}); err != nil {
		t.Fatalf("pre-restart state check: %v", err)
	}

	// Phase 2: Clean detach and full daemon/store restart.
	if err := eng1.Close(); err != nil {
		t.Fatalf("eng1.Close: %v", err)
	}
	eng1Closed = true
	if err := store1.Close(); err != nil {
		t.Fatalf("store1.Close: %v", err)
	}
	store1Closed = true

	store2, err := OpenStore(storeDir)
	if err != nil {
		t.Fatalf("OpenStore(2 after restart): %v", err)
	}
	defer store2.Close()

	eng2, err := NewEngine(store2, policy, planner, workDir)
	if err != nil {
		t.Fatalf("NewEngine(2 after restart): %v", err)
	}
	defer eng2.Close()

	// Assert question, statuses, and task state survived detach/restart cleanly.
	snapAfterRestart, err := eng2.Handle(ctx, Request{Op: "status"})
	if err != nil {
		t.Fatalf("Handle(status after restart): %v", err)
	}
	if len(snapAfterRestart.Questions) != 1 {
		t.Fatalf("post-restart unanswered questions = %d, want 1 (%+v)", len(snapAfterRestart.Questions), snapAfterRestart.Questions)
	}
	qPost := snapAfterRestart.Questions[0]
	if qPost.ID != questionID || qPost.AgentID != parserJuniorID || qPost.TaskID != authTaskID || !slices.Equal(qPost.Options, qPre.Options) {
		t.Fatalf("question changed across restart: before=%+v after=%+v", qPre, qPost)
	}
	if a := flowSnapshotAgent(snapAfterRestart, parserJuniorID); a.Status != "waiting_user" {
		t.Fatalf("parser-junior status after restart = %q, want waiting_user", a.Status)
	}
	if a := flowSnapshotAgent(snapAfterRestart, authSeniorID); a.Status != "waiting_peer" {
		t.Fatalf("auth-senior status after restart = %q, want waiting_peer", a.Status)
	}
	if a := flowSnapshotAgent(snapAfterRestart, validatorJuniorID); a.Status != "completed" {
		t.Fatalf("validator-junior status after restart = %q, want completed", a.Status)
	}
	if a := flowSnapshotAgent(snapAfterRestart, Leader); a.Status != "idle" {
		t.Fatalf("leader status after restart = %q, want idle", a.Status)
	}

	// Phase 3: Unrelated work proceeds end-to-end while parser-junior is still
	// blocked in waiting_user and auth-senior is still waiting_peer.
	// 3a. Direct Leader query completes immediately without delegation.
	if _, err := eng2.Handle(ctx, Request{
		Op:   "prompt",
		Text: "UNRELATED_DIRECT_QUERY: Confirm leader remains responsive while a junior waits.",
	}); err != nil {
		t.Fatalf("Handle(prompt unrelated direct): %v", err)
	}
	flowWaitForState(t, store2, planner, 10*time.Second, "unrelated direct leader query completed", func(st *State) bool {
		if err := planner.firstErr(); err != nil {
			return true
		}
		l := st.Agents[Leader]
		return planner.hasFlag("leader_answered_direct") && l != nil && l.Status == "idle" && l.Pending == nil && len(l.Inbox) == 0
	})
	planner.assertNoError(t)

	// 3b. Independent delegated Group (unrelated billing audit) completes on a
	// separate Senior while auth task + question remain intact.
	if _, err := eng2.Handle(ctx, Request{
		Op:   "prompt",
		Text: "UNRELATED_AUDIT_TASK: Audit billing metrics independently.",
	}); err != nil {
		t.Fatalf("Handle(prompt unrelated delegated): %v", err)
	}

	var (
		billingSeniorID string
		billingTaskID   string
	)
	flowWaitForState(t, store2, planner, 10*time.Second, "unrelated billing group completed while auth question stays pending", func(st *State) bool {
		if err := planner.firstErr(); err != nil {
			return true
		}
		if !planner.hasFlag("leader_got_billing_result") {
			return false
		}
		leader := st.Agents[Leader]
		if leader == nil || leader.Status != "idle" || leader.Pending != nil || len(leader.Inbox) != 0 {
			return false
		}
		for _, ag := range st.Agents {
			if ag != nil && ag.Role == "senior" && ag.ID != authSeniorID {
				t := st.Tasks[ag.TaskID]
				if ag.Status == "completed" && ag.Pending == nil && len(ag.Inbox) == 0 && t != nil && t.Status == "completed" {
					billingSeniorID = ag.ID
					billingTaskID = t.ID
					return true
				}
			}
		}
		return false
	})
	planner.assertNoError(t)

	if billingSeniorID == "" || billingSeniorID == authSeniorID || billingTaskID == authTaskID {
		t.Fatalf("unrelated work must use distinct senior and task: billingSenior=%q authSenior=%q billingTask=%q authTask=%q",
			billingSeniorID, authSeniorID, billingTaskID, authTaskID)
	}
	// Confirm auth group & unanswered question were undisturbed during unrelated work.
	snapMid, err := eng2.Handle(ctx, Request{Op: "status"})
	if err != nil {
		t.Fatalf("Handle(status mid): %v", err)
	}
	if len(snapMid.Questions) != 1 || snapMid.Questions[0].ID != questionID {
		t.Fatalf("expected original question %s still unanswered after unrelated work, got %+v", questionID, snapMid.Questions)
	}
	if a := flowSnapshotAgent(snapMid, parserJuniorID); a.Status != "waiting_user" {
		t.Fatalf("parser-junior disturbed during unrelated work: status=%q", a.Status)
	}
	if a := flowSnapshotAgent(snapMid, authSeniorID); a.Status != "waiting_peer" || a.TaskID != authTaskID {
		t.Fatalf("auth-senior disturbed during unrelated work: status=%q task=%q", a.Status, a.TaskID)
	}

	// Phase 4: Answer the question -> delivered to original Junior only,
	// duplicate answer rejected, both Junior reports consolidated by Senior,
	// and Leader receives the final result.
	validatorChatsBeforeAnswer := planner.chatCount(validatorJuniorID)
	billingChatsBeforeAnswer := planner.chatCount(billingSeniorID)

	snapAfterAnswer, err := eng2.Handle(ctx, Request{
		Op:   "answer",
		ID:   questionID,
		Text: "Use Ed25519 keys",
	})
	if err != nil {
		t.Fatalf("Handle(answer): %v", err)
	}
	if len(snapAfterAnswer.Questions) != 0 {
		t.Fatalf("expected 0 unanswered questions after answer, got %+v", snapAfterAnswer.Questions)
	}

	// Duplicate answer MUST be rejected.
	if _, dupErr := eng2.Handle(ctx, Request{
		Op:   "answer",
		ID:   questionID,
		Text: "Actually use RS256 keys",
	}); dupErr == nil {
		t.Fatal("expected duplicate answer for same question ID to be rejected, got nil error")
	}

	// Wait for full auth group completion and Leader synthesis.
	flowWaitForState(t, store2, planner, 10*time.Second, "auth group completed and Leader received consolidated result", func(st *State) bool {
		if err := planner.firstErr(); err != nil {
			return true
		}
		if !planner.hasFlag("leader_got_auth_result") {
			return false
		}
		leader := st.Agents[Leader]
		authSenior := st.Agents[authSeniorID]
		parserJr := st.Agents[parserJuniorID]
		validatorJr := st.Agents[validatorJuniorID]
		task := st.Tasks[authTaskID]
		if leader == nil || authSenior == nil || parserJr == nil || validatorJr == nil || task == nil {
			return false
		}
		return leader.Status == "idle" && leader.Pending == nil && len(leader.Inbox) == 0 &&
			authSenior.Status == "completed" && authSenior.Pending == nil && len(authSenior.Inbox) == 0 &&
			parserJr.Status == "completed" && parserJr.Pending == nil && len(parserJr.Inbox) == 0 &&
			validatorJr.Status == "completed" && validatorJr.Pending == nil && len(validatorJr.Inbox) == 0 &&
			task.Status == "completed"
	})
	planner.assertNoError(t)

	// Verify answer delivery, duplicate rejection, Junior reports, Senior consolidation, and Leader result.
	if err := store2.View(func(st *State) error {
		q := st.Questions[questionID]
		if q == nil {
			return fmt.Errorf("question %s missing from durable store", questionID)
		}
		if q.Answer != "Use Ed25519 keys" {
			return fmt.Errorf("question answer = %q, want %q", q.Answer, "Use Ed25519 keys")
		}

		// Answer envelope MUST go only to original Junior (parser-junior), once.
		answerEnvelopes := 0
		for _, env := range st.Messages {
			if env.ReplyTo == questionID && env.Kind == "answer" {
				answerEnvelopes++
				if env.To != parserJuniorID {
					return fmt.Errorf("answer envelope routed to %q, want original junior %q", env.To, parserJuniorID)
				}
				if strings.Contains(env.Text, "RS256") {
					return fmt.Errorf("rejected duplicate answer leaked into envelope: %q", env.Text)
				}
			}
			if env.ReplyTo == questionID && (env.To == validatorJuniorID || env.To == billingSeniorID || env.To == Leader) {
				return fmt.Errorf("unexpected question reply envelope (kind=%q) routed to %q", env.Kind, env.To)
			}
		}
		if answerEnvelopes != 1 {
			return fmt.Errorf("answer envelope count = %d, want 1", answerEnvelopes)
		}

		// Sibling Junior and unrelated Senior must not have received the answer or woken.
		if got := planner.chatCount(validatorJuniorID); got != validatorChatsBeforeAnswer {
			return fmt.Errorf("validator-junior chats changed after answer: before=%d after=%d", validatorChatsBeforeAnswer, got)
		}
		if got := planner.chatCount(billingSeniorID); got != billingChatsBeforeAnswer {
			return fmt.Errorf("billing-senior chats changed after answer: before=%d after=%d", billingChatsBeforeAnswer, got)
		}
		for _, m := range st.Agents[validatorJuniorID].History {
			if strings.Contains(m.Content, "Use Ed25519 keys") || strings.Contains(m.Content, "RS256") {
				return fmt.Errorf("answer leaked into sibling validator-junior history: %q", m.Content)
			}
		}

		// Verify both Junior reports, summaries, and Senior consolidated report on Task 1.
		task := st.Tasks[authTaskID]
		if task == nil {
			return fmt.Errorf("auth task %s missing", authTaskID)
		}
		parserJr := st.Agents[parserJuniorID]
		validatorJr := st.Agents[validatorJuniorID]
		authSenior := st.Agents[authSeniorID]

		if strings.TrimSpace(parserJr.Summary) == "" || flowNonEmptyLineCount(parserJr.Summary) > 5 {
			return fmt.Errorf("parser-junior summary must be 1..5 lines after report, got %q", parserJr.Summary)
		}
		if strings.TrimSpace(validatorJr.Summary) == "" || flowNonEmptyLineCount(validatorJr.Summary) > 5 {
			return fmt.Errorf("validator-junior summary must remain 1..5 lines, got %q", validatorJr.Summary)
		}
		if !strings.Contains(task.Handoffs[parserJuniorID], "PARSER_REPORT_DONE") || !strings.Contains(task.Handoffs[parserJuniorID], "Ed25519") {
			return fmt.Errorf("parser-junior handoff missing expected report: %q", task.Handoffs[parserJuniorID])
		}
		if !strings.Contains(task.Handoffs[validatorJuniorID], "VALIDATOR_REPORT_DONE") {
			return fmt.Errorf("validator-junior handoff missing expected report: %q", task.Handoffs[validatorJuniorID])
		}
		if strings.TrimSpace(authSenior.Summary) == "" || flowNonEmptyLineCount(authSenior.Summary) > 5 {
			return fmt.Errorf("auth-senior summary must be 1..5 lines after report, got %q", authSenior.Summary)
		}
		if !strings.Contains(task.Report, "AUTH_CONSOLIDATED_DONE") || !strings.Contains(task.Report, "Ed25519") {
			return fmt.Errorf("auth task consolidated report missing expected content: %q", task.Report)
		}
		if !strings.Contains(task.Handoffs[authSeniorID], "AUTH_CONSOLIDATED_DONE") {
			return fmt.Errorf("auth task missing senior handoff record: %+v", task.Handoffs)
		}
		if !flowBoardHasAuthorAndRef(task.Board, parserJuniorID, "parser-report@v1") {
			return fmt.Errorf("task board missing parser-report@v1: %+v", task.Board)
		}
		if !flowBoardHasAuthorAndRef(task.Board, authSeniorID, "auth-consolidated@v1") {
			return fmt.Errorf("task board missing auth-consolidated@v1: %+v", task.Board)
		}
		if !flowBoardHasDecision(task.Board, questionID, "Ed25519") {
			return fmt.Errorf("task board missing user decision entry for question %s: %+v", questionID, task.Board)
		}

		// Verify Leader received Senior's completion handoff and synthesized a response.
		leaderHandoffs := 0
		for _, env := range st.Messages {
			if env.From == authSeniorID && env.To == Leader && env.TaskID == authTaskID && env.Kind == "handoff" {
				leaderHandoffs++
			}
		}
		if leaderHandoffs != 1 {
			return fmt.Errorf("expected exactly 1 completion handoff from auth-senior to leader for task %s, got %d", authTaskID, leaderHandoffs)
		}
		leader := st.Agents[Leader]
		foundLeaderSynthesis := false
		for _, ln := range leader.Transcript {
			if ln.Kind == "assistant" && strings.Contains(ln.Text, "Ed25519") {
				foundLeaderSynthesis = true
				break
			}
		}
		if !foundLeaderSynthesis {
			return fmt.Errorf("leader transcript missing final synthesis referencing Ed25519: %+v", leader.Transcript)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-answer verification: %v", err)
	}

	// Phase 5: Replay a related follow-up request -> must reuse existing Senior
	// AND existing Junior via Planner.Route, with NO extra agents and NO lost wakes.
	var (
		agentIDsBefore         []string
		seniorHistLenBefore    int
		parserJrHistLenBefore  int
		validatorChatsAtReplay = planner.chatCount(validatorJuniorID)
		billingChatsAtReplay   = planner.chatCount(billingSeniorID)
		routeCallsBefore       = planner.routeCallCount()
	)
	if err := store2.View(func(st *State) error {
		for id := range st.Agents {
			agentIDsBefore = append(agentIDsBefore, id)
		}
		slices.Sort(agentIDsBefore)
		seniorHistLenBefore = len(st.Agents[authSeniorID].History)
		parserJrHistLenBefore = len(st.Agents[parserJuniorID].History)
		return nil
	}); err != nil {
		t.Fatalf("View before replay: %v", err)
	}

	if _, err := eng2.Handle(ctx, Request{
		Op:   "prompt",
		Text: "AUTH_FOLLOWUP_ROTATION: Add Ed25519 key rotation tests to the auth subsystem.",
	}); err != nil {
		t.Fatalf("Handle(prompt replay): %v", err)
	}

	var followupTaskID string
	flowWaitForState(t, store2, planner, 10*time.Second, "related follow-up completed by reused senior and reused junior", func(st *State) bool {
		if err := planner.firstErr(); err != nil {
			return true
		}
		if !planner.hasFlag("leader_got_followup_result") {
			return false
		}
		leader := st.Agents[Leader]
		authSenior := st.Agents[authSeniorID]
		parserJr := st.Agents[parserJuniorID]
		if leader == nil || authSenior == nil || parserJr == nil {
			return false
		}
		if authSenior.TaskID == authTaskID || authSenior.TaskID == "" {
			return false
		}
		task := st.Tasks[authSenior.TaskID]
		if task == nil || task.Status != "completed" {
			return false
		}
		followupTaskID = task.ID
		return leader.Status == "idle" && leader.Pending == nil && len(leader.Inbox) == 0 &&
			authSenior.Status == "completed" && authSenior.Pending == nil && len(authSenior.Inbox) == 0 &&
			parserJr.Status == "completed" && parserJr.Pending == nil && len(parserJr.Inbox) == 0
	})
	planner.assertNoError(t)

	// Verify session reuse, zero extra agents, router participation, shared memory lookup, and no stranded inbox/pending items.
	if err := store2.View(func(st *State) error {
		var agentIDsAfter []string
		for id, ag := range st.Agents {
			agentIDsAfter = append(agentIDsAfter, id)
			if ag.Pending != nil || len(ag.Inbox) != 0 {
				return fmt.Errorf("agent %s (%s) left with stranded work: pending=%v inbox=%d", ag.Name, ag.ID, ag.Pending != nil, len(ag.Inbox))
			}
		}
		slices.Sort(agentIDsAfter)
		if !slices.Equal(agentIDsBefore, agentIDsAfter) {
			return fmt.Errorf("replay created or removed agents: before=%v after=%v", agentIDsBefore, agentIDsAfter)
		}

		if got := planner.routeCallCount() - routeCallsBefore; got < 2 {
			return fmt.Errorf("expected Planner.Route called for both senior and junior reuse (>=2), got %d", got)
		}
		if !planner.hasFlag("reused_senior_routed") || !planner.hasFlag("reused_junior_routed") {
			return fmt.Errorf("expected both senior and junior router selections to fire")
		}
		if !planner.hasFlag("reused_senior_kept_history") || !planner.hasFlag("reused_junior_kept_history") {
			return fmt.Errorf("expected reused senior and junior sessions to retain prior conversation history")
		}
		if !planner.hasFlag("reused_junior_found_memory") {
			return fmt.Errorf("expected reused junior memory_search to find persisted Ed25519 project memory")
		}

		authSenior := st.Agents[authSeniorID]
		parserJr := st.Agents[parserJuniorID]
		if len(authSenior.History) <= seniorHistLenBefore {
			return fmt.Errorf("auth-senior history did not grow on replay: before=%d after=%d", seniorHistLenBefore, len(authSenior.History))
		}
		if len(parserJr.History) <= parserJrHistLenBefore {
			return fmt.Errorf("parser-junior history did not grow on replay: before=%d after=%d", parserJrHistLenBefore, len(parserJr.History))
		}
		if got := planner.chatCount(validatorJuniorID); got != validatorChatsAtReplay {
			return fmt.Errorf("validator-junior unexpectedly woken during replay: before=%d after=%d", validatorChatsAtReplay, got)
		}
		if got := planner.chatCount(billingSeniorID); got != billingChatsAtReplay {
			return fmt.Errorf("billing-senior unexpectedly woken during replay: before=%d after=%d", billingChatsAtReplay, got)
		}

		task3 := st.Tasks[followupTaskID]
		if task3 == nil {
			return fmt.Errorf("follow-up task %s missing", followupTaskID)
		}
		if task3.Owner != authSeniorID {
			return fmt.Errorf("follow-up task owner = %q, want reused senior %q", task3.Owner, authSeniorID)
		}
		if !slices.Contains(task3.Members, authSeniorID) || !slices.Contains(task3.Members, parserJuniorID) {
			return fmt.Errorf("follow-up task members %v missing reused senior/junior", task3.Members)
		}
		if !strings.Contains(task3.Handoffs[parserJuniorID], "ROTATION_REPORT_DONE") {
			return fmt.Errorf("follow-up task missing reused junior handoff: %+v", task3.Handoffs)
		}
		if !strings.Contains(task3.Report, "FOLLOWUP_CONSOLIDATED_DONE") {
			return fmt.Errorf("follow-up task missing consolidated report: %q", task3.Report)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-replay verification: %v", err)
	}
}

// flowScriptedPlanner drives the integration test deterministically using real
// tool schemas from collaboration.go/tools.go without engine hooks or network I/O.
type flowScriptedPlanner struct {
	mu          sync.Mutex
	expectedDir string
	notifyCh    chan struct{}
	flags       map[string]bool
	chatsByID   map[string]int
	routeCalls  int
	err         error
	callSeq     int
}

func newFlowScriptedPlanner(expectedDir string) *flowScriptedPlanner {
	return &flowScriptedPlanner{
		expectedDir: expectedDir,
		notifyCh:    make(chan struct{}, 1),
		flags:       make(map[string]bool),
		chatsByID:   make(map[string]int),
	}
}

func (p *flowScriptedPlanner) signal() {
	select {
	case p.notifyCh <- struct{}{}:
	default:
	}
}

func (p *flowScriptedPlanner) setFlag(name string) {
	p.mu.Lock()
	p.flags[name] = true
	p.mu.Unlock()
	p.signal()
}

func (p *flowScriptedPlanner) hasFlag(name string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.flags[name]
}

func (p *flowScriptedPlanner) chatCount(agentID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.chatsByID[agentID]
}

func (p *flowScriptedPlanner) routeCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.routeCalls
}

func (p *flowScriptedPlanner) recordErr(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.mu.Unlock()
	p.signal()
}

func (p *flowScriptedPlanner) firstErr() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *flowScriptedPlanner) assertNoError(t *testing.T) {
	t.Helper()
	if err := p.firstErr(); err != nil {
		t.Fatalf("planner recorded invariant/tool error: %v", err)
	}
}

func (p *flowScriptedPlanner) nextCallID(prefix string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callSeq++
	return fmt.Sprintf("%s-%d", prefix, p.callSeq)
}

func (p *flowScriptedPlanner) Compact(_ context.Context, a Agent) ([]llm.Message, error) {
	return append([]llm.Message(nil), a.History...), nil
}

func (p *flowScriptedPlanner) Route(_ context.Context, request string, candidates []Agent) (string, error) {
	p.mu.Lock()
	p.routeCalls++
	p.mu.Unlock()
	defer p.signal()

	if strings.Contains(request, "AUTH_FOLLOWUP_WORK") || strings.Contains(strings.ToLower(request), "rotation") {
		var seniorCandidates, juniorCandidates []Agent
		for _, c := range candidates {
			switch c.Role {
			case "senior":
				seniorCandidates = append(seniorCandidates, c)
			case "junior":
				juniorCandidates = append(juniorCandidates, c)
			}
		}
		if len(seniorCandidates) > 0 {
			if len(seniorCandidates) < 2 {
				p.recordErr(fmt.Errorf("expected both completed seniors offered to Route, got %d", len(seniorCandidates)))
			}
			for _, c := range seniorCandidates {
				if c.Name == "auth-senior" {
					p.setFlag("reused_senior_routed")
					return c.ID, nil
				}
			}
		}
		if len(juniorCandidates) > 0 {
			if len(juniorCandidates) < 2 {
				p.recordErr(fmt.Errorf("expected both completed juniors offered to Route, got %d", len(juniorCandidates)))
			}
			for _, c := range juniorCandidates {
				if c.Name == "parser-junior" {
					p.setFlag("reused_junior_routed")
					return c.ID, nil
				}
			}
		}
	}
	return "", nil
}

func (p *flowScriptedPlanner) Chat(ctx context.Context, a Agent, sys string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
	if ctx != nil && ctx.Err() != nil {
		return llm.Message{}, ctx.Err()
	}

	p.mu.Lock()
	p.chatsByID[a.ID]++
	p.mu.Unlock()
	defer p.signal()

	if err := p.verifyRoleContract(a, sys, tools); err != nil {
		p.recordErr(err)
		return llm.Message{}, err
	}
	if len(a.History) == 0 {
		err := fmt.Errorf("agent %s (%s) invoked Chat with empty History", a.Name, a.ID)
		p.recordErr(err)
		return llm.Message{}, err
	}

	// Ensure no previous tool call in this turn failed silently.
	last := a.History[len(a.History)-1]
	if last.Role == "tool" && strings.HasPrefix(strings.TrimSpace(last.Content), "error:") {
		err := fmt.Errorf("tool %q returned error to %s (%s): %s", last.Name, a.Name, a.Role, last.Content)
		p.recordErr(err)
		return llm.Message{}, err
	}

	var reply llm.Message
	var err error
	switch a.Role {
	case Leader:
		reply, err = p.chatLeader(a)
	case "senior":
		if a.Name == "auth-senior" {
			reply, err = p.chatAuthSenior(a)
		} else {
			reply, err = p.chatBillingSenior(a)
		}
	case "junior":
		switch a.Name {
		case "parser-junior":
			reply, err = p.chatParserJunior(a)
		case "validator-junior":
			reply, err = p.chatValidatorJunior(a)
		default:
			err = fmt.Errorf("unexpected junior session %q (%s)", a.Name, a.ID)
		}
	default:
		err = fmt.Errorf("unexpected agent role %q (%s)", a.Role, a.ID)
	}
	if err != nil {
		p.recordErr(err)
		return llm.Message{}, err
	}
	if onText != nil && reply.Content != "" {
		onText(reply.Content)
	}
	return reply, nil
}

func (p *flowScriptedPlanner) verifyRoleContract(a Agent, sys string, tools []llm.Tool) error {
	if strings.TrimSpace(sys) == "" {
		return fmt.Errorf("empty system prompt for %s (%s)", a.Name, a.Role)
	}
	if p.expectedDir != "" {
		foundPath := strings.Contains(sys, p.expectedDir)
		if !foundPath {
			for _, m := range a.History {
				if (m.Role == "user" || m.Role == "tool") && strings.Contains(m.Content, p.expectedDir) {
					foundPath = true
					break
				}
			}
		}
		if !foundPath {
			return fmt.Errorf("agent prompt/context for %s (%s) missing bound path %q", a.Name, a.Role, p.expectedDir)
		}
	}
	toolNames := make(map[string]bool, len(tools))
	for _, tl := range tools {
		toolNames[tl.Function.Name] = true
	}
	switch a.Role {
	case Leader:
		if toolNames[toolNameBash] || toolNames[toolNameWait] {
			return fmt.Errorf("leader must not receive bash or wait tools, got %v", toolNames)
		}
		if !toolNames[toolNameDelegate] || !toolNames[toolNameAskUser] {
			return fmt.Errorf("leader missing required tools, got %v", toolNames)
		}
	case "senior":
		for _, req := range []string{toolNameBash, toolNameDelegate, toolNameWait, toolNameBoardRead, toolNameBoardPublish, toolNameMemoryPublish} {
			if !toolNames[req] {
				return fmt.Errorf("senior missing tool %q", req)
			}
		}
	case "junior":
		if toolNames[toolNameDelegate] {
			return fmt.Errorf("junior must not receive delegate tool")
		}
		for _, req := range []string{toolNameBash, toolNameAskUser, toolNameBoardPublish, toolNameMemorySearch} {
			if !toolNames[req] {
				return fmt.Errorf("junior missing tool %q", req)
			}
		}
	}
	return nil
}

func (p *flowScriptedPlanner) chatLeader(a Agent) (llm.Message, error) {
	last := a.History[len(a.History)-1]
	if last.Role == "tool" {
		return llm.Message{
			Role:    "assistant",
			Content: "Launched delegated group and remaining available for additional requests.",
		}, nil
	}

	text := last.Content
	if idx := strings.Index(text, "\n\n<ultra_state>\n"); idx >= 0 {
		text = text[:idx]
	}
	switch {
	case strings.Contains(text, "AUTH_FEATURE_INIT"):
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameDelegate, collabDelegateLeaderArgs{
					Title:        "Auth token subsystem",
					Instructions: "AUTH_GROUP_WORK: Build token parser and validator using two parallel junior sessions.",
					Criteria:     "Both parser and validator reports delivered and consolidated.",
					Senior:       "auth-senior",
					Expertise:    "auth-backend",
				}),
			},
		}, nil

	case strings.Contains(text, "AUTH_SIGNING_CHOICE"):
		p.setFlag("leader_saw_question")
		return llm.Message{
			Role:    "assistant",
			Content: "Parser junior needs your decision on signing algorithm: Use Ed25519 keys or Use RS256 keys.",
		}, nil

	case strings.Contains(text, "UNRELATED_DIRECT_QUERY"):
		p.setFlag("leader_answered_direct")
		return llm.Message{
			Role:    "assistant",
			Content: "Leader is idle and responsive while the pending auth question awaits your answer.",
		}, nil

	case strings.Contains(text, "UNRELATED_AUDIT_TASK"):
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameDelegate, collabDelegateLeaderArgs{
					Title:        "Billing metrics audit",
					Instructions: "BILLING_GROUP_WORK: Audit billing metrics independently.",
					Criteria:     "Billing audit summary delivered.",
					Expertise:    "billing-audit",
				}),
			},
		}, nil

	case strings.Contains(text, "BILLING_AUDIT_DONE"):
		p.setFlag("leader_got_billing_result")
		return llm.Message{
			Role:    "assistant",
			Content: "Billing metrics audit completed independently.",
		}, nil

	case strings.Contains(text, "AUTH_CONSOLIDATED_DONE"):
		p.setFlag("leader_got_auth_result")
		return llm.Message{
			Role:    "assistant",
			Content: "Auth token subsystem completed with Ed25519 parser and claims validator consolidated.",
		}, nil

	case strings.Contains(text, "AUTH_FOLLOWUP_ROTATION"):
		// Omit Senior so collabDelegateLeader consults Planner.Route to reuse auth-senior.
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameDelegate, collabDelegateLeaderArgs{
					Title:        "Auth key rotation follow-up",
					Instructions: "AUTH_FOLLOWUP_WORK: Add Ed25519 key rotation tests via reused auth junior.",
					Criteria:     "Rotation tests verified and reported.",
					Expertise:    "auth-backend",
				}),
			},
		}, nil

	case strings.Contains(text, "FOLLOWUP_CONSOLIDATED_DONE"):
		p.setFlag("leader_got_followup_result")
		return llm.Message{
			Role:    "assistant",
			Content: "Auth key rotation follow-up completed by the reused auth sessions.",
		}, nil

	default:
		return llm.Message{}, fmt.Errorf("leader received unexpected message: %q", text)
	}
}

func (p *flowScriptedPlanner) chatAuthSenior(a Agent) (llm.Message, error) {
	// Replay phase (Task 3) takes precedence once AUTH_FOLLOWUP_WORK has arrived.
	if seg, ok := flowHistorySinceUserMarker(a.History, "AUTH_FOLLOWUP_WORK"); ok {
		if len(a.History) > len(seg) {
			p.setFlag("reused_senior_kept_history")
		}
		if !flowHasToolResult(seg, toolNameDelegate) {
			// Use a new assignment name and omit Junior so collabDelegateSenior invokes Planner.Route.
			return llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					p.makeToolCall(toolNameDelegate, collabDelegateSeniorArgs{
						Name:         "rotation-tests",
						Instructions: "ROTATION_SLICE: Add Ed25519 key rotation tests building on earlier parser work.",
						Criteria:     "Key rotation tests verified.",
						Expertise:    "auth-parser",
					}),
				},
			}, nil
		}
		if !flowHasUserMarker(seg, "ROTATION_REPORT_DONE") {
			return llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					p.makeToolCall(toolNameWait, collabWaitArgs{
						Reason: "Waiting for reused junior handoff on rotation-tests",
						Kind:   "peer",
					}),
				},
			}, nil
		}
		return llm.Message{
			Role:    "assistant",
			Content: "FOLLOWUP_CONSOLIDATED_DONE: Verified Ed25519 key rotation tests from reused parser junior.",
		}, nil
	}

	// Initial auth task phase (Task 1).
	seg, ok := flowHistorySinceUserMarker(a.History, "AUTH_GROUP_WORK")
	if !ok {
		return llm.Message{}, fmt.Errorf("auth-senior missing AUTH_GROUP_WORK context in history")
	}

	if !flowHasToolResult(seg, toolNameDelegate) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameDelegate, collabDelegateSeniorArgs{
					Name:         "parser-junior",
					Instructions: "PARSER_SLICE: Implement auth token parser; ask user which signing algorithm to enforce.",
					Criteria:     "Parser enforces user-selected signing algorithm.",
					Expertise:    "auth-parser",
				}),
				p.makeToolCall(toolNameDelegate, collabDelegateSeniorArgs{
					Name:         "validator-junior",
					Instructions: "VALIDATOR_SLICE: Implement token claims and expiry validator and publish board evidence.",
					Criteria:     "Validator checks claims and expiration.",
					Expertise:    "auth-validator",
				}),
			},
		}, nil
	}

	hasParser := flowHasUserMarker(seg, "PARSER_REPORT_DONE")
	hasValidator := flowHasUserMarker(seg, "VALIDATOR_REPORT_DONE")
	if !hasParser || !hasValidator {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameWait, collabWaitArgs{
					Reason: "Waiting for both parser-junior and validator-junior handoffs",
					Kind:   "peer",
				}),
			},
		}, nil
	}

	if !flowHasToolResult(seg, toolNameBoardRead) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameBoardRead, collabBoardReadArgs{}),
			},
		}, nil
	}

	if !flowHasToolResult(seg, toolNameBoardPublish) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameBoardPublish, collabBoardPublishArgs{
					Kind: "evidence",
					Ref:  "auth-consolidated",
					Text: "Consolidated Ed25519 parser and claims validator reports",
				}),
				p.makeToolCall(toolNameMemoryPublish, collabMemoryPublishArgs{
					Kind:  "decision",
					Scope: "project",
					Text:  "Auth token subsystem uses Ed25519 signing keys.",
				}),
			},
		}, nil
	}

	return llm.Message{
		Role: "assistant",
		Content: strings.Join([]string{
			"AUTH_CONSOLIDATED_DONE: Auth token subsystem delivered.",
			"- Parser: Ed25519 signing enforced per user decision (parser-report@v1).",
			"- Validator: Token claims and expiry checks complete (validator-report@v1).",
			"- Evidence: Consolidated verification published (auth-consolidated@v1).",
		}, "\n"),
	}, nil
}

func (p *flowScriptedPlanner) chatBillingSenior(a Agent) (llm.Message, error) {
	seg, ok := flowHistorySinceUserMarker(a.History, "BILLING_GROUP_WORK")
	if !ok {
		return llm.Message{}, fmt.Errorf("billing senior %s missing BILLING_GROUP_WORK context", a.Name)
	}
	if !flowHasToolResult(seg, toolNameBoardPublish) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameBoardPublish, collabBoardPublishArgs{
					Kind: "finding",
					Ref:  "billing-audit",
					Text: "Billing metrics counters verified consistent",
				}),
			},
		}, nil
	}
	return llm.Message{
		Role:    "assistant",
		Content: "BILLING_AUDIT_DONE: Billing metrics verified consistent with zero anomalies.",
	}, nil
}

func (p *flowScriptedPlanner) chatParserJunior(a Agent) (llm.Message, error) {
	// Replay phase (Task 3).
	if seg, ok := flowHistorySinceUserMarker(a.History, "ROTATION_SLICE"); ok {
		if len(a.History) > len(seg) {
			p.setFlag("reused_junior_kept_history")
		}
		if !flowHasToolResult(seg, toolNameMemorySearch) {
			return llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					p.makeToolCall(toolNameMemorySearch, collabMemorySearchArgs{
						Query: "Ed25519",
						Scope: "project",
					}),
				},
			}, nil
		}
		for _, m := range seg {
			if m.Role == "tool" && m.Name == toolNameMemorySearch && strings.Contains(m.Content, "Ed25519") {
				p.setFlag("reused_junior_found_memory")
			}
		}
		return llm.Message{
			Role:    "assistant",
			Content: "ROTATION_REPORT_DONE: Added Ed25519 key rotation tests in reused parser-junior session.",
		}, nil
	}

	// Initial task phase (Task 1).
	seg, ok := flowHistorySinceUserMarker(a.History, "PARSER_SLICE")
	if !ok {
		return llm.Message{}, fmt.Errorf("parser-junior missing PARSER_SLICE context")
	}
	if !flowHasToolResult(seg, toolNameAskUser) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameAskUser, collabAskUserArgs{
					Question: "AUTH_SIGNING_CHOICE: Which signing algorithm should the parser enforce?",
					Options:  []string{"Use Ed25519 keys", "Use RS256 keys"},
					Context:  "Both algorithms are supported by the API gateway.",
				}),
			},
		}, nil
	}
	if flowHasUserMarker(seg, "Actually use RS256") {
		return llm.Message{}, errors.New("parser-junior received rejected duplicate answer")
	}
	if !flowHasUserMarker(seg, "Use Ed25519 keys") {
		return llm.Message{}, fmt.Errorf("parser-junior resumed without expected user answer: %+v", seg)
	}
	if !flowHasToolResult(seg, toolNameBoardPublish) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameBoardPublish, collabBoardPublishArgs{
					Kind: "evidence",
					Ref:  "parser-report",
					Text: "Implemented Ed25519 token parser per user decision",
				}),
			},
		}, nil
	}
	// Intentionally 6 lines to verify 5-line summary condensation on report.
	return llm.Message{
		Role: "assistant",
		Content: strings.Join([]string{
			"PARSER_REPORT_DONE: Implemented auth token parser enforcing Ed25519 keys.",
			"Decision applied: Use Ed25519 keys.",
			"Artifact published: parser-report@v1.",
			"Malformed headers rejected cleanly.",
			"Invalid signature paths verified.",
			"Ready for senior consolidation.",
		}, "\n"),
	}, nil
}

func (p *flowScriptedPlanner) chatValidatorJunior(a Agent) (llm.Message, error) {
	seg, ok := flowHistorySinceUserMarker(a.History, "VALIDATOR_SLICE")
	if !ok {
		return llm.Message{}, fmt.Errorf("validator-junior missing VALIDATOR_SLICE context")
	}
	if !flowHasToolResult(seg, toolNameBoardPublish) {
		return llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{
				p.makeToolCall(toolNameBoardPublish, collabBoardPublishArgs{
					Kind: "evidence",
					Ref:  "validator-report",
					Text: "Implemented token claims and expiry validator",
				}),
			},
		}, nil
	}
	return llm.Message{
		Role: "assistant",
		Content: strings.Join([]string{
			"VALIDATOR_REPORT_DONE: Implemented token claims and expiry validator.",
			"Artifact published: validator-report@v1.",
			"Verified exp, nbf, iss, and aud enforcement.",
		}, "\n"),
	}, nil
}

func (p *flowScriptedPlanner) makeToolCall(name string, payload any) llm.ToolCall {
	raw, err := json.Marshal(payload)
	if err != nil {
		p.recordErr(fmt.Errorf("marshal args for %s: %w", name, err))
		raw = []byte("{}")
	}
	return llm.ToolCall{
		ID:   p.nextCallID(name),
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: string(raw),
		},
	}
}

// --- Test Helpers ---

func flowWaitForState(t *testing.T, store *Store, planner *flowScriptedPlanner, timeout time.Duration, desc string, cond func(*State) bool) {
	t.Helper()

	check := func() bool {
		matched := false
		if err := store.View(func(st *State) error {
			matched = cond(st)
			return nil
		}); err != nil {
			t.Fatalf("store.View while waiting for %s: %v", desc, err)
		}
		return matched
	}

	if check() {
		return
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-planner.notifyCh:
			if check() {
				return
			}
		case <-ticker.C:
			if check() {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for %s\nplannerErr=%v\n%s",
				timeout, desc, planner.firstErr(), flowFormatStateDump(store))
		}
	}
}

func flowFormatStateDump(store *Store) string {
	var b strings.Builder
	_ = store.View(func(st *State) error {
		b.WriteString("Agents:\n")
		ids := make([]string, 0, len(st.Agents))
		for id := range st.Agents {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			a := st.Agents[id]
			fmt.Fprintf(&b, "  - %s (%s, role=%s, parent=%s, status=%s, task=%s, inbox=%d, pending=%v, hist=%d)\n",
				a.Name, a.ID, a.Role, a.Parent, a.Status, a.TaskID, len(a.Inbox), a.Pending != nil, len(a.History))
		}
		b.WriteString("Tasks:\n")
		tids := make([]string, 0, len(st.Tasks))
		for id := range st.Tasks {
			tids = append(tids, id)
		}
		slices.Sort(tids)
		for _, id := range tids {
			tk := st.Tasks[id]
			fmt.Fprintf(&b, "  - %s (%q, owner=%s, status=%s, members=%v, handoffs=%d, board=%d)\n",
				tk.ID, tk.Title, tk.Owner, tk.Status, tk.Members, len(tk.Handoffs), len(tk.Board))
		}
		b.WriteString("Questions:\n")
		for _, q := range st.Questions {
			fmt.Fprintf(&b, "  - %s (agent=%s, task=%s, answer=%q, options=%v)\n",
				q.ID, q.AgentID, q.TaskID, q.Answer, q.Options)
		}
		return nil
	})
	return b.String()
}

func flowHistorySinceUserMarker(history []llm.Message, marker string) ([]llm.Message, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" && strings.Contains(history[i].Content, marker) {
			return history[i:], true
		}
	}
	return nil, false
}

func flowHasUserMarker(msgs []llm.Message, marker string) bool {
	for _, m := range msgs {
		if m.Role == "user" && strings.Contains(m.Content, marker) {
			return true
		}
	}
	return false
}

func flowHasToolResult(msgs []llm.Message, toolName string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.Name == toolName {
			return true
		}
	}
	return false
}

func flowFindAgentByName(st *State, name string) *Agent {
	for _, a := range st.Agents {
		if a != nil && a.Name == name {
			return a
		}
	}
	return nil
}

func flowFirstUnansweredQuestion(st *State) *Question {
	for _, q := range st.Questions {
		if q != nil && strings.TrimSpace(q.Answer) == "" {
			return q
		}
	}
	return nil
}

func flowSnapshotAgent(snap Snapshot, id string) Agent {
	for _, a := range snap.Agents {
		if a.ID == id {
			return a
		}
	}
	return Agent{}
}

func flowAssertSnapshotPrivacy(t *testing.T, snap Snapshot) {
	t.Helper()
	for _, a := range snap.Agents {
		if len(a.History) != 0 {
			t.Fatalf("snapshot leaked History for agent %s (%d msgs)", a.ID, len(a.History))
		}
		if len(a.Inbox) != 0 {
			t.Fatalf("snapshot leaked Inbox for agent %s (%d msgs)", a.ID, len(a.Inbox))
		}
		if a.Pending != nil {
			t.Fatalf("snapshot leaked Pending for agent %s", a.ID)
		}
	}
}

func flowNonEmptyLineCount(s string) int {
	n := 0
	for _, ln := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

func flowBoardHasAuthorAndRef(board []Entry, authorID, ref string) bool {
	for _, e := range board {
		if e.Author == authorID && e.Ref == ref {
			return true
		}
	}
	return false
}

func flowBoardHasDecision(board []Entry, questionID, substr string) bool {
	for _, e := range board {
		if e.Kind == "decision" && e.Ref == questionID && strings.Contains(e.Text, substr) {
			return true
		}
	}
	return false
}

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"euler/internal/bgjob"
	"euler/internal/config"
	"euler/internal/llm"
	"os"
	"time"
)

func TestAgentThinkingToolThinkingAnswerFlow(t *testing.T) {
	var callNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Need to run echo.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo 42\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		// Verify reasoning_content was passed back in history for DeepSeek thinking mode.
		foundReasoning := false
		foundToolResult := false
		for _, m := range req.Messages {
			if m.Role == "assistant" && m.ReasoningContent == "Need to run echo." {
				foundReasoning = true
			}
			if m.Role == "tool" && strings.Contains(m.Content, "42") {
				foundToolResult = true
			}
		}
		if !foundReasoning || !foundToolResult {
			http.Error(w, "missing reasoning_content or tool result", http.StatusBadRequest)
			return
		}

		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Got 42 from bash.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"The output is 42.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "test-key", "deepseek-flash", "high"), "You are Euler.")
	ch := make(chan Event, 32)
	go func() {
		defer close(ch)
		ag.RunTurn(context.Background(), "run echo 42", ch)
	}()

	var seq []EventType
	for ev := range ch {
		if ev.Type == EventError {
			t.Fatalf("unexpected error event: %v", ev.Err)
		}
		seq = append(seq, ev.Type)
	}

	want := []EventType{
		EventThinkingStart, EventThinkingDelta, EventThinkingEnd,
		EventToolCallStart, EventToolCallEnd,
		EventThinkingStart, EventThinkingDelta, EventThinkingEnd,
		EventAnswerStart, EventAnswerDelta, EventAnswerEnd,
		EventTurnDone,
	}
	if len(seq) != len(want) {
		t.Fatalf("event sequence len=%d (%v), want len=%d (%v)", len(seq), seq, len(want), want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("event[%d] = %v, want %v (full: %v)", i, seq[i], want[i], seq)
		}
	}
}

func TestLiveDeepSeekEndToEnd(t *testing.T) {
	if os.Getenv("EULER_LIVE_TEST") != "1" {
		t.Skip("set EULER_LIVE_TEST=1 to run live DeepSeek integration test")
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	ag := New(llm.NewClient(cfg.BaseURL, cfg.APIKey, cfg.Model, cfg.ThinkingEffort), cfg.SystemPrompt)

	runTurn := func(prompt string) []Event {
		ch := make(chan Event, 256)
		go func() {
			defer close(ch)
			ag.RunTurn(context.Background(), prompt, ch)
		}()
		var out []Event
		for ev := range ch {
			if ev.Type == EventError {
				t.Fatalf("turn %q failed: %v", prompt, ev.Err)
			}
			out = append(out, ev)
		}
		return out
	}

	// Turn 1: should think -> call bash -> think again -> answer.
	evs1 := runTurn("Inspect the Go files in this directory using bash and tell me which function handles tool calls and how many lines it spans.")
	var sawThink1, sawTool, sawThink2, sawAnswer bool
	var think1Len, think2Len, answerLen int
	for _, ev := range evs1 {
		switch ev.Type {
		case EventThinkingStart:
			if !sawTool {
				sawThink1 = true
			} else {
				sawThink2 = true
			}
		case EventThinkingDelta:
			if !sawTool {
				think1Len += len(ev.Text)
			} else {
				think2Len += len(ev.Text)
			}
		case EventToolCallEnd:
			sawTool = true
			t.Logf("Tool call: %s (exit=%d, outLen=%d)", ev.Command, ev.ExitCode, len(ev.Output))
		case EventAnswerDelta:
			sawAnswer = true
			answerLen += len(ev.Text)
		}
	}
	t.Logf("Flow summary: think1=%v (%d chars), tool=%v, think2=%v (%d chars), answer=%v (%d chars)",
		sawThink1, think1Len, sawTool, sawThink2, think2Len, sawAnswer, answerLen)
	if !sawTool || !sawAnswer || (!sawThink1 && !sawThink2) {
		t.Fatalf("expected thinking + tool + answer flow (think1=%v, tool=%v, think2=%v, answer=%v)", sawThink1, sawTool, sawThink2, sawAnswer)
	}

	// Turn 2: verify multi-turn history after a tool-call turn works cleanly.
	evs2 := runTurn("Now reply with just the word OK.")
	var answer2 strings.Builder
	for _, ev := range evs2 {
		if ev.Type == EventAnswerDelta {
			answer2.WriteString(ev.Text)
		}
	}
	t.Logf("Turn 2 answer: %q", strings.TrimSpace(answer2.String()))
	if strings.TrimSpace(answer2.String()) == "" {
		t.Fatal("expected non-empty answer on turn 2")
	}
}

func TestAgentSteerPreservesThinkingAndAnswerStream(t *testing.T) {
	var callNum atomic.Int32
	var sawFullFirstAnswer, sawSteerInReq2 atomic.Bool
	steerQueued := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Thinking undisturbed...\"},\"finish_reason\":null}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Wait until the test queues the steer during active thinking before finishing the stream.
			<-steerQueued
			// Even if the user steers while thinking/writing, the stream must finish cleanly.
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"First answer complete.\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		for _, m := range req.Messages {
			if m.Role == "assistant" && m.Content == "First answer complete." {
				sawFullFirstAnswer.Store(true)
			}
			if m.Role == "user" && m.Content == "now say 7" {
				sawSteerInReq2.Store(true)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"7\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	steerCh := make(chan string, 4)
	events := make(chan Event, 64)

	go func() {
		defer close(events)
		ag.RunTurnWithOptions(context.Background(), "initial prompt", events, TurnOptions{SteerCh: steerCh})
	}()

	var answers []string
	var curAnswer strings.Builder
	var sawInjected bool
	steered := false
	for ev := range events {
		switch ev.Type {
		case EventThinkingDelta:
			if !steered {
				steered = true
				steerCh <- "now say 7"
				close(steerQueued)
			}
		case EventAnswerStart:
			curAnswer.Reset()
		case EventAnswerDelta:
			curAnswer.WriteString(ev.Text)
		case EventAnswerEnd:
			answers = append(answers, curAnswer.String())
		case EventSteerInjected:
			if ev.Text == "now say 7" {
				sawInjected = true
			}
		case EventError:
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	if !sawInjected {
		t.Fatal("expected EventSteerInjected")
	}
	if !sawFullFirstAnswer.Load() || !sawSteerInReq2.Load() {
		t.Fatalf("expected append-only chain with first answer (%v) and steer (%v)", sawFullFirstAnswer.Load(), sawSteerInReq2.Load())
	}
	if len(answers) != 2 || answers[0] != "First answer complete." || answers[1] != "7" {
		t.Fatalf("expected undisturbed first answer + steered answer, got %v", answers)
	}
}

func TestAgentSteerMidToolBatchSkipsRemainingTools(t *testing.T) {
	var callNum atomic.Int32
	var sawSkippedTool, sawSteerMsg atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")

		if n == 1 {
			// Emit two bash calls in a single assistant batch.
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Run two commands.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"sleep 0.05 && echo first\\\"}\"}},{\"index\":1,\"id\":\"call_2\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo second-should-skip\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		for _, m := range req.Messages {
			if m.Role == "tool" && m.ToolCallID == "call_2" && strings.Contains(m.Content, "skipped") {
				sawSkippedTool.Store(true)
			}
			if m.Role == "user" && m.Content == "skip remaining" {
				sawSteerMsg.Store(true)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Steered after first.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	steerCh := make(chan string, 4)
	events := make(chan Event, 64)

	go func() {
		defer close(events)
		ag.RunTurnWithOptions(context.Background(), "run both", events, TurnOptions{SteerCh: steerCh})
	}()

	toolCallsExecuted := 0
	for ev := range events {
		switch ev.Type {
		case EventToolCallStart:
			toolCallsExecuted++
			if toolCallsExecuted == 1 {
				steerCh <- "skip remaining"
			}
		case EventError:
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	if toolCallsExecuted != 1 {
		t.Fatalf("expected only 1 tool call executed before steer skipped the rest, got %d", toolCallsExecuted)
	}
	if !sawSkippedTool.Load() {
		t.Fatal("expected synthetic skipped tool response for call_2 in history")
	}
	if !sawSteerMsg.Load() {
		t.Fatal("expected steering user message in second LLM request")
	}
}

func TestAgentBackgroundBashReturnsImmediately(t *testing.T) {
	var callNum atomic.Int32
	var sawStartedInReq2 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Run in background.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_bg\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"sleep 0.15 && echo bg-done\\\",\\\"background\\\":true}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		for _, m := range req.Messages {
			if m.Role == "tool" && strings.Contains(m.Content, "started_in_background") && strings.Contains(m.Content, "bg-1") {
				sawStartedInReq2.Store(true)
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Started bg-1.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	bgMgr := bgjob.NewManager(t.TempDir())
	defer bgMgr.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetBackgroundManager(bgMgr)

	events := make(chan Event, 32)
	go func() {
		defer close(events)
		ag.RunTurn(context.Background(), "start bg job", events)
	}()

	var sawBgToolEnd bool
	for ev := range events {
		if ev.Type == EventError {
			t.Fatalf("unexpected error: %v", ev.Err)
		}
		if ev.Type == EventToolCallEnd && ev.Background && ev.JobID == "bg-1" {
			sawBgToolEnd = true
		}
	}
	if !sawBgToolEnd || !sawStartedInReq2.Load() {
		t.Fatalf("expected background tool call start/end (sawEnd=%v, sawReq2=%v)", sawBgToolEnd, sawStartedInReq2.Load())
	}

	// Job should still finish asynchronously and notify CompletedCh.
	select {
	case job := <-bgMgr.CompletedCh():
		if job.ID != "bg-1" || job.ExitCode != 0 || strings.TrimSpace(job.Output) != "bg-done" {
			t.Fatalf("unexpected completed bg job: %+v", job)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for background job completion")
	}
}

func TestAgentNoHardToolIterationCap(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= 30 {
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_%d\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"true\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", n)
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Completed 30 tool steps.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	events := make(chan Event, 256)
	go func() {
		defer close(events)
		ag.RunTurn(context.Background(), "run 30 steps", events)
	}()

	var finalAnswer strings.Builder
	for ev := range events {
		if ev.Type == EventError {
			t.Fatalf("unexpected error after %d calls: %v", calls.Load(), ev.Err)
		}
		if ev.Type == EventAnswerDelta {
			finalAnswer.WriteString(ev.Text)
		}
	}
	if calls.Load() != 31 || finalAnswer.String() != "Completed 30 tool steps." {
		t.Fatalf("expected 31 LLM calls and final answer, got calls=%d answer=%q", calls.Load(), finalAnswer.String())
	}
}

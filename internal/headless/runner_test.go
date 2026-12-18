package headless

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"euler/internal/agent"
	"euler/internal/bgjob"
	"euler/internal/llm"
	"euler/internal/session"
)

func TestHeadlessRunAndResumeSession(t *testing.T) {
	var callNum atomic.Int32
	var lastReqModel string
	var sawPriorHistory atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastReqModel = req.Model
		w.Header().Set("Content-Type", "text/event-stream")

		switch n {
		case 1:
			// Turn 1: think + mid-chain preamble text + bash tool call (preamble must NOT leak to stdout).
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Run echo.\",\"content\":\"Let me run echo.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo hi-headless\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case 2:
			// Turn 1 final answer.
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Got output.\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Output was hi-headless.\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			// Turn 2 (resumed via -s): verify prior user/assistant messages exist.
			for _, m := range req.Messages {
				if m.Role == "user" && strings.Contains(m.Content, "first prompt") {
					sawPriorHistory.Store(true)
				}
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Resumed OK.\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Run 1: new session with "deepseek/deepseek-flash" provider-prefixed model.
	ag1 := agent.New(llm.NewClient(srv.URL, "k", "deepseek/deepseek-flash", "high"), "You are Euler.")
	var stdout1, stderr1 bytes.Buffer
	res1, err := Run(context.Background(), ag1, store, Options{
		Prompt: "first prompt",
		Stdout: &stdout1,
		Stderr: &stderr1,
	})
	if err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}
	if res1.SessionID == "" {
		t.Fatal("expected generated unique SessionID")
	}
	if lastReqModel != "deepseek-flash" {
		t.Fatalf("model sent to API = %q, want deepseek-flash", lastReqModel)
	}
	if strings.TrimSpace(stdout1.String()) != "Output was hi-headless." {
		t.Fatalf("stdout1 = %q, want %q", stdout1.String(), "Output was hi-headless.")
	}
	if !strings.Contains(stderr1.String(), "session: "+res1.SessionID) {
		t.Fatalf("expected session ID on stderr, got %q", stderr1.String())
	}

	// Run 2: fresh agent resumes session by ID prefix.
	ag2 := agent.New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	var stdout2, stderr2 bytes.Buffer
	res2, err := Run(context.Background(), ag2, store, Options{
		Prompt:    "follow-up prompt",
		SessionID: res1.SessionID[:15],
		Stdout:    &stdout2,
		Stderr:    &stderr2,
	})
	if err != nil {
		t.Fatalf("Run 2 error: %v", err)
	}
	if res2.SessionID != res1.SessionID {
		t.Fatalf("resumed SessionID = %q, want %q", res2.SessionID, res1.SessionID)
	}
	if !sawPriorHistory.Load() {
		t.Fatal("expected Turn 2 request to contain Turn 1 history")
	}
	if strings.TrimSpace(stdout2.String()) != "Resumed OK." {
		t.Fatalf("stdout2 = %q, want %q", stdout2.String(), "Resumed OK.")
	}

	// Verify saved session now has 2 turns and persisted blocks for TUI /resume.
	saved, err := store.Load(res1.SessionID)
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if saved.TurnCount != 2 {
		t.Fatalf("saved TurnCount = %d, want 2", saved.TurnCount)
	}
	if len(saved.Blocks) < 5 {
		t.Fatalf("expected saved transcript blocks for TUI compatibility, got %d", len(saved.Blocks))
	}
}

func TestHeadlessMissingSessionFails(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	_, err = Run(context.Background(), ag, store, Options{
		Prompt:    "hello",
		SessionID: "nonexistent-id",
	})
	if err == nil {
		t.Fatal("expected error when resuming unknown session ID")
	}
}

func TestHeadlessBackgroundJobAutoWakesAgent(t *testing.T) {
	var callNum atomic.Int32
	var sawWakeOutput atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_bg\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"sleep 0.05 && echo MAGIC_BG_42\\\",\\\"background\\\":true}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case 2:
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Started background job.\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			for _, m := range req.Messages {
				if m.Role == "user" && strings.Contains(m.Content, "MAGIC_BG_42") {
					sawWakeOutput.Store(true)
				}
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Background finished with MAGIC_BG_42.\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	bgMgr := bgjob.NewManager(t.TempDir())
	defer bgMgr.Close()

	ag := agent.New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetBackgroundManager(bgMgr)

	var stdout, stderr bytes.Buffer
	_, err = Run(context.Background(), ag, store, Options{
		Prompt: "run bg echo",
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("headless Run error: %v", err)
	}
	if !sawWakeOutput.Load() {
		t.Fatal("expected headless mode to automatically wake Euler with background job output")
	}
	if !strings.Contains(stdout.String(), "Background finished with MAGIC_BG_42.") {
		t.Fatalf("expected wake-up final answer on stdout, got %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[bg: bg-1] finished") {
		t.Fatalf("expected bg completion trace on stderr, got %q", stderr.String())
	}
}

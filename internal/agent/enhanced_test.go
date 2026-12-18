package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"euler/internal/llm"
)

func TestSummarizeEnhancedBatchUsesConfiguredModelAndThinkingOff(t *testing.T) {
	var gotReq llm.ChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"- \\\"I have installed pytorch version 2.15.0+xpu\\\"\\nExtra line ignored\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	// Primary agent uses deepseek-v4-pro with high thinking; summarizer must NOT mutate either.
	client := llm.NewClient(srv.URL, "test-key", "deepseek-v4-pro", "high")
	ag := New(client, "You are Euler.")
	origHistLen := len(ag.History())

	summary, err := ag.SummarizeEnhancedBatch(
		context.Background(),
		"deepseek-flash",
		"install pytorch with xpu support",
		[]string{"Checked existing python environment"},
		[]EnhancedStep{
			{Kind: "thinking", Text: "I should install pytorch xpu wheel."},
			{Kind: "tool_call", Command: "pip install torch==2.15.0+xpu", Output: "Successfully installed torch-2.15.0+xpu", ExitCode: 0},
		},
	)
	if err != nil {
		t.Fatalf("SummarizeEnhancedBatch: %v", err)
	}
	if summary != "I have installed pytorch version 2.15.0+xpu" {
		t.Fatalf("summary = %q, want sanitized single line", summary)
	}

	if gotReq.Model != "deepseek-flash" {
		t.Errorf("request model = %q, want deepseek-flash", gotReq.Model)
	}
	if gotReq.Thinking == nil || gotReq.Thinking.Type != "disabled" || gotReq.ReasoningEffort != "none" {
		t.Errorf("expected thinking disabled / effort none, got thinking=%+v effort=%q", gotReq.Thinking, gotReq.ReasoningEffort)
	}
	if len(gotReq.Messages) != 2 || !strings.Contains(gotReq.Messages[1].Content, "<user-request>") ||
		!strings.Contains(gotReq.Messages[1].Content, "<previous-updates>") ||
		!strings.Contains(gotReq.Messages[1].Content, "pip install torch==2.15.0+xpu") {
		t.Errorf("unexpected summary prompt messages: %+v", gotReq.Messages)
	}

	// Verify agent state was untouched.
	if ag.Model() != "deepseek-v4-pro" || ag.ThinkingEffort() != "high" {
		t.Errorf("agent model/effort mutated: %s/%s", ag.Model(), ag.ThinkingEffort())
	}
	if len(ag.History()) != origHistLen {
		t.Errorf("agent history mutated: len=%d, want %d", len(ag.History()), origHistLen)
	}
}

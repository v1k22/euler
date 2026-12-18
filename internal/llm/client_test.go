package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamChatReasoningAndToolCalls(t *testing.T) {
	var gotReq ChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Let me "},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning_content":"run pwd."},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":"}}]},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"pwd\"}"}}]},"finish_reason":"tool_calls"}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-key", "deepseek-flash", "high")
	var reasoning strings.Builder
	msg, finish, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "pwd"}}, nil, StreamCallbacks{
		OnReasoningDelta: func(d string) { reasoning.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if gotReq.Model != "deepseek-flash" || gotReq.ReasoningEffort != "high" || gotReq.Thinking == nil || gotReq.Thinking.Type != "enabled" {
		t.Fatalf("unexpected request payload: %+v", gotReq)
	}
	if finish != "tool_calls" {
		t.Fatalf("finish = %q, want tool_calls", finish)
	}
	if reasoning.String() != "Let me run pwd." || msg.ReasoningContent != "Let me run pwd." {
		t.Fatalf("unexpected reasoning: %q / %q", reasoning.String(), msg.ReasoningContent)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "bash" || msg.ToolCalls[0].Function.Arguments != `{"command":"pwd"}` {
		t.Fatalf("unexpected tool calls: %+v", msg.ToolCalls)
	}
}

func TestListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"object":"list","data":[{"id":"deepseek-flash","name":"DeepSeek-V4.1-Flash","context_window":1048576,"effort":{"supported_levels":["low","high","max"],"default_level":"high"}},{"id":"deepseek-v4-pro","name":"DeepSeek-V4-Pro","context_window":1048576}]}`)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-key", "deepseek-flash", "high")
	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels error: %v", err)
	}
	if len(models) != 2 || models[0].ID != "deepseek-flash" || models[1].ID != "deepseek-v4-pro" {
		t.Fatalf("unexpected models: %+v", models)
	}
}

func TestStreamChatEffortOffDisablesThinking(t *testing.T) {
	var gotReq ChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-key", "deepseek-flash", "off")
	msg, _, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChat error: %v", err)
	}
	if msg.Content != "hi" {
		t.Fatalf("content = %q, want hi", msg.Content)
	}
	if gotReq.Thinking == nil || gotReq.Thinking.Type != "disabled" || gotReq.ReasoningEffort != "none" {
		t.Fatalf("expected thinking=disabled and reasoning_effort=none for off, got %+v", gotReq)
	}
}

func TestNormalizeModelID(t *testing.T) {
	cases := map[string]string{
		"deepseek-flash":           "deepseek-flash",
		"deepseek/deepseek-flash":  "deepseek-flash",
		"DEEPSEEK/deepseek-v4-pro": "deepseek-v4-pro",
		"  deepseek-v4-pro  ":      "deepseek-v4-pro",
	}
	for in, want := range cases {
		if got := NormalizeModelID(in); got != want {
			t.Errorf("NormalizeModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

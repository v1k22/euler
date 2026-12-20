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
		"deepseek-flash":                  "deepseek-flash",
		"deepseek/deepseek-flash":         "deepseek-flash",
		"DEEPSEEK/deepseek-v4-pro":        "deepseek-v4-pro",
		"  deepseek-v4-pro  ":             "deepseek-v4-pro",
		"opencode-go/deepseek-v4.1-flash": "opencode-go/deepseek-v4.1-flash",
		"OpenCode-Go/glm-5.4":             "opencode-go/glm-5.4",
	}
	for in, want := range cases {
		if got := NormalizeModelID(in); got != want {
			t.Errorf("NormalizeModelID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpenCodeGoProviderRoutingHeadersModelsAndCacheTokens(t *testing.T) {
	var (
		gotAuth    string
		gotClient  string
		gotSession string
		gotReq     ChatRequest
		ocBaseURL  string
	)
	ocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotClient = r.Header.Get("x-opencode-client")
		gotSession = r.Header.Get("x-opencode-session")

		if r.URL.Path == "/models" {
			fmt.Fprintf(w, `{
				"object":"list",
				"data":[
					{"id":"deepseek-v4.1-flash","name":"DeepSeek V4.1 Flash 1214","type":"chat","limit":{"context":1000000},"capabilities":{"reasoning":{"supported":true,"effort":["low","high","max"]}},"api":{"chat-completions":{"base_url":%q}}},
					{"id":"glm-5.4","name":"GLM-5.4","type":"chat","limit":{"context":1000000},"api":{"chat-completions":{"base_url":%q}}},
					{"id":"claude-haiku-5-5","name":"Claude Haiku 5.5","type":"chat","limit":{"context":1000000},"api":{"messages":{"base_url":%q}}},
					{"id":"gpt-6-luna","name":"GPT-6 Luna","type":"chat","limit":{"context":1050000},"api":{"responses":{"base_url":%q}}},
					{"id":"gemini-4-argon","name":"Gemini 4 Argon","type":"chat","limit":{"context":1000000},"api":{"generate-content":{"base_url":%q}}},
					{"id":"text-embedding-3-small","name":"Embedding","type":"embedding","limit":{"context":8192}}
				]
			}`, ocBaseURL, ocBaseURL, ocBaseURL+"/anthropic/v1", ocBaseURL, ocBaseURL+"/google/v1beta")
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"Thinking.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"total_tokens\":110,\"prompt_tokens_details\":{\"cached_tokens\":64}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer ocSrv.Close()
	ocBaseURL = ocSrv.URL

	// DeepSeek has empty key; OpenCode Go has valid key.
	client := NewClient("http://unused-deepseek", "", "opencode-go/deepseek-v4.1-flash", "high")
	client.RegisterProvider(ProviderConfig{
		ID:             ProviderOpenCodeGo,
		Name:           "OpenCode Go",
		BaseURL:        ocSrv.URL,
		APIKey:         "oc-test-key",
		ExtraHeaders:   map[string]string{"x-opencode-client": "euler"},
		RequireSession: true,
	})
	client.SetSessionID("sess-abc-123")

	// ListModels includes all 4 supported chat wire protocols and prefixes them with "opencode-go/".
	models, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	wantIDs := []struct {
		id  string
		api string
	}{
		{"opencode-go/deepseek-v4.1-flash", APIChatCompletions},
		{"opencode-go/glm-5.4", APIChatCompletions},
		{"opencode-go/claude-haiku-5-5", APIAnthropicMessages},
		{"opencode-go/gpt-6-luna", APIOpenAIResponses},
		{"opencode-go/gemini-4-argon", APIGoogleGemini},
	}
	if len(models) != len(wantIDs) {
		t.Fatalf("got %d models, want %d: %+v", len(models), len(wantIDs), models)
	}
	for i, want := range wantIDs {
		if models[i].ID != want.id || models[i].API != want.api {
			t.Fatalf("model[%d] = (%q, api=%q), want (%q, api=%q)", i, models[i].ID, models[i].API, want.id, want.api)
		}
	}
	if models[0].ContextWindow != 1000000 || models[0].Effort == nil || len(models[0].Effort.SupportedLevels) != 3 {
		t.Fatalf("unexpected model metadata: %+v", models[0])
	}

	// StreamChat routes to OpenCode Go with required headers, stripped wire model ID, and DeepSeek thinking payload.
	var gotUsage Usage
	msg, finish, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, StreamCallbacks{
		OnUsage: func(u Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("StreamChat opencode-go: %v", err)
	}
	if msg.Content != "OK" || msg.ReasoningContent != "Thinking." || finish != "stop" {
		t.Fatalf("unexpected reply: msg=%+v finish=%q", msg, finish)
	}
	if gotAuth != "Bearer oc-test-key" || gotClient != "euler" || gotSession != "sess-abc-123" {
		t.Fatalf("headers auth=%q client=%q session=%q", gotAuth, gotClient, gotSession)
	}
	if gotReq.Model != "deepseek-v4.1-flash" || gotReq.Thinking == nil || gotReq.Thinking.Type != "enabled" {
		t.Fatalf("expected stripped wire model deepseek-v4.1-flash with thinking enabled, got %+v", gotReq)
	}
	if gotUsage.EffectiveCacheHitTokens() != 64 {
		t.Fatalf("EffectiveCacheHitTokens = %d, want 64", gotUsage.EffectiveCacheHitTokens())
	}

	// Non-DeepSeek chat-completions model on OpenCode Go omits DeepSeek's proprietary `thinking` field.
	gotReq = ChatRequest{}
	_, _, err = client.StreamChatWithOptions(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, ChatOptions{
		Model:          "opencode-go/glm-5.4",
		ThinkingEffort: "low",
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChatWithOptions glm-5.4: %v", err)
	}
	if gotReq.Model != "glm-5.4" || gotReq.Thinking != nil || gotReq.ReasoningEffort != "low" {
		t.Fatalf("expected glm-5.4 without DeepSeek thinking field, got %+v", gotReq)
	}
}

func TestAnthropicMessagesAdapterStreamingToolsAndHistory(t *testing.T) {
	var (
		gotPath    string
		gotAPIKey  string
		gotVersion string
		gotSession string
		gotBody    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAPIKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		gotSession = r.Header.Get("x-opencode-session")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":80,"cache_read_input_tokens":40,"cache_creation_input_tokens":10,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Check pwd."}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc123"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Running bash."}}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"pwd\"}"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":25}}`,
		}
		for _, ev := range events {
			fmt.Fprintf(w, "data: %s\n\n", ev)
		}
	}))
	defer srv.Close()

	client := NewClient("http://unused", "", "opencode-go/claude-haiku-5-5", "medium")
	client.RegisterProvider(ProviderConfig{
		ID:             ProviderOpenCodeGo,
		Name:           "OpenCode Go",
		BaseURL:        srv.URL + "/openai/v1",
		APIKey:         "oc-key",
		ExtraHeaders:   map[string]string{"x-opencode-client": "euler"},
		RequireSession: true,
	})
	client.SetSessionID("sess-anth-1")
	client.recordModelRoutes([]ModelInfo{{
		ID:      "opencode-go/claude-haiku-5-5",
		API:     APIAnthropicMessages,
		BaseURL: srv.URL + "/anthropic/v1",
	}})

	history := []Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "first"},
		{
			Role:               "assistant",
			ReasoningContent:   "prior thought",
			ReasoningSignature: "prior_sig",
			ToolCalls: []ToolCall{{
				ID:   "toolu_prev",
				Type: "function",
				Function: ToolCallFunction{
					Name:      "bash",
					Arguments: `{"command":"echo hi"}`,
				},
			}},
		},
		{Role: "tool", ToolCallID: "toolu_prev", Name: "bash", Content: "hi"},
		{Role: "user", Content: "now pwd"},
	}
	tools := []Tool{{
		Type: "function",
		Function: ToolFunction{
			Name:        "bash",
			Description: "run bash",
			Parameters:  map[string]any{"type": "object"},
		},
	}}

	var (
		gotReasoning strings.Builder
		gotContent   strings.Builder
		gotUsage     Usage
	)
	msg, finish, err := client.StreamChat(context.Background(), history, tools, StreamCallbacks{
		OnReasoningDelta: func(d string) { gotReasoning.WriteString(d) },
		OnContentDelta:   func(d string) { gotContent.WriteString(d) },
		OnUsage:          func(u Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("StreamChat anthropic: %v", err)
	}
	if gotPath != "/anthropic/v1/messages" || gotAPIKey != "oc-key" || gotVersion != "2023-06-01" || gotSession != "sess-anth-1" {
		t.Fatalf("unexpected headers/path: path=%q key=%q ver=%q sess=%q", gotPath, gotAPIKey, gotVersion, gotSession)
	}
	if gotBody["model"] != "claude-haiku-5-5" || gotBody["system"] != "You are Euler." {
		t.Fatalf("unexpected body model/system: %+v", gotBody)
	}
	thinkingCfg, _ := gotBody["thinking"].(map[string]any)
	outCfg, _ := gotBody["output_config"].(map[string]any)
	if thinkingCfg["type"] != "adaptive" || outCfg["effort"] != "medium" {
		t.Fatalf("unexpected adaptive thinking config: thinking=%+v output_config=%+v", thinkingCfg, outCfg)
	}
	// Verify signed thinking block and tool_use were replayed in assistant turn and tool_result merged with user turn.
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 merged anthropic messages (user, assistant, user[tool_result+text]), got %d: %+v", len(msgs), msgs)
	}
	assistBlocks, _ := msgs[1].(map[string]any)["content"].([]any)
	if len(assistBlocks) != 2 || assistBlocks[0].(map[string]any)["type"] != "thinking" || assistBlocks[0].(map[string]any)["signature"] != "prior_sig" {
		t.Fatalf("expected signed thinking + tool_use replay, got %+v", assistBlocks)
	}
	if finish != "tool_calls" || msg.ReasoningContent != "Check pwd." || msg.ReasoningSignature != "sig_abc123" || msg.Content != "Running bash." {
		t.Fatalf("unexpected response msg=%+v finish=%q", msg, finish)
	}
	if gotReasoning.String() != "Check pwd." || gotContent.String() != "Running bash." {
		t.Fatalf("callbacks mismatch: reasoning=%q content=%q", gotReasoning.String(), gotContent.String())
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "toolu_1" || msg.ToolCalls[0].Function.Arguments != `{"command":"pwd"}` {
		t.Fatalf("unexpected tool calls: %+v", msg.ToolCalls)
	}
	if gotUsage.PromptTokens != 130 || gotUsage.PromptCacheHitTokens != 40 || gotUsage.CompletionTokens != 25 || gotUsage.TotalTokens != 155 {
		t.Fatalf("unexpected usage: %+v", gotUsage)
	}
}

func TestOpenAIResponsesAdapterStreamingToolsAndHistory(t *testing.T) {
	var (
		gotPath    string
		gotAuth    string
		gotSession string
		gotBody    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotSession = r.Header.Get("x-opencode-session")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`{"type":"response.reasoning_summary_text.delta","delta":"Need to inspect dir."}`,
			`{"type":"response.output_text.delta","delta":"Checking."}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_resp_1","name":"bash","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_item_1","delta":"{\"command\":"}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_item_1","delta":"\"ls\"}"}`,
			`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_item_1","type":"function_call","call_id":"call_resp_1","name":"bash","arguments":"{\"command\":\"ls\"}"}}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":200,"output_tokens":30,"total_tokens":230,"input_tokens_details":{"cached_tokens":120}}}}`,
		}
		for _, ev := range events {
			fmt.Fprintf(w, "data: %s\n\n", ev)
		}
	}))
	defer srv.Close()

	client := NewClient("http://unused", "", "opencode-go/gpt-6-luna", "high")
	client.RegisterProvider(ProviderConfig{
		ID:             ProviderOpenCodeGo,
		Name:           "OpenCode Go",
		BaseURL:        srv.URL + "/openai/v1",
		APIKey:         "oc-key",
		ExtraHeaders:   map[string]string{"x-opencode-client": "euler"},
		RequireSession: true,
	})
	client.SetSessionID("sess-resp-1")
	client.recordModelRoutes([]ModelInfo{{
		ID:      "opencode-go/gpt-6-luna",
		API:     APIOpenAIResponses,
		BaseURL: srv.URL + "/openai/v1",
	}})

	history := []Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "check"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:   "call_old",
				Type: "function",
				Function: ToolCallFunction{
					Name:      "bash",
					Arguments: `{"command":"pwd"}`,
				},
			}},
		},
		{Role: "tool", ToolCallID: "call_old", Name: "bash", Content: "/tmp"},
	}

	var gotUsage Usage
	msg, finish, err := client.StreamChat(context.Background(), history, nil, StreamCallbacks{
		OnUsage: func(u Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("StreamChat responses: %v", err)
	}
	if gotPath != "/openai/v1/responses" || gotAuth != "Bearer oc-key" || gotSession != "sess-resp-1" {
		t.Fatalf("unexpected path/headers: path=%q auth=%q sess=%q", gotPath, gotAuth, gotSession)
	}
	if gotBody["model"] != "gpt-6-luna" || gotBody["prompt_cache_key"] != "sess-resp-1" {
		t.Fatalf("unexpected model/prompt_cache_key: %+v", gotBody)
	}
	if _, hasInstructions := gotBody["instructions"]; hasInstructions {
		t.Fatalf("expected system prompt as leading developer input item (not top-level instructions): %+v", gotBody)
	}
	reasoningCfg, _ := gotBody["reasoning"].(map[string]any)
	if reasoningCfg["effort"] != "high" || reasoningCfg["summary"] != "auto" {
		t.Fatalf("unexpected reasoning config: %+v", reasoningCfg)
	}
	inputItems, _ := gotBody["input"].([]any)
	if len(inputItems) != 4 ||
		inputItems[0].(map[string]any)["role"] != "developer" ||
		inputItems[0].(map[string]any)["content"] != "You are Euler." ||
		inputItems[2].(map[string]any)["type"] != "function_call" ||
		inputItems[3].(map[string]any)["type"] != "function_call_output" {
		t.Fatalf("unexpected responses input replay: %+v", inputItems)
	}
	if finish != "tool_calls" || msg.ReasoningContent != "Need to inspect dir." || msg.Content != "Checking." {
		t.Fatalf("unexpected reply msg=%+v finish=%q", msg, finish)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].ID != "call_resp_1" || msg.ToolCalls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("unexpected tool calls: %+v", msg.ToolCalls)
	}
	if gotUsage.PromptTokens != 200 || gotUsage.PromptCacheHitTokens != 120 || gotUsage.CompletionTokens != 30 {
		t.Fatalf("unexpected usage: %+v", gotUsage)
	}
}

func TestGoogleGeminiAdapterStreamingToolsAndThoughtSignature(t *testing.T) {
	var (
		gotPath    string
		gotQuery   string
		gotAPIKey  string
		gotSession string
		gotBody    map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAPIKey = r.Header.Get("x-goog-api-key")
		gotSession = r.Header.Get("x-opencode-session")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []string{
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Thinking about ls.","thought":true}]}}]}`,
			`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"bash","args":{"command":"ls"}},"thoughtSignature":"gem_sig_xyz"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":150,"candidatesTokenCount":20,"totalTokenCount":170,"cachedContentTokenCount":50}}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}))
	defer srv.Close()

	client := NewClient("http://unused", "", "opencode-go/gemini-4-argon", "low")
	client.RegisterProvider(ProviderConfig{
		ID:             ProviderOpenCodeGo,
		Name:           "OpenCode Go",
		BaseURL:        srv.URL + "/openai/v1",
		APIKey:         "oc-key",
		ExtraHeaders:   map[string]string{"x-opencode-client": "euler"},
		RequireSession: true,
	})
	client.SetSessionID("sess-gem-1")
	client.recordModelRoutes([]ModelInfo{{
		ID:      "opencode-go/gemini-4-argon",
		API:     APIGoogleGemini,
		BaseURL: srv.URL + "/google/v1beta",
	}})

	history := []Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "step 1"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:               "call_gemini_1",
				Type:             "function",
				ThoughtSignature: "prev_gem_sig",
				Function: ToolCallFunction{
					Name:      "bash",
					Arguments: `{"command":"pwd"}`,
				},
			}},
		},
		{Role: "tool", ToolCallID: "call_gemini_1", Name: "bash", Content: "/workspace"},
	}

	var gotUsage Usage
	msg, finish, err := client.StreamChat(context.Background(), history, nil, StreamCallbacks{
		OnUsage: func(u Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("StreamChat gemini: %v", err)
	}
	if gotPath != "/google/v1beta/models/gemini-4-argon:streamGenerateContent" || gotQuery != "alt=sse" || gotAPIKey != "oc-key" || gotSession != "sess-gem-1" {
		t.Fatalf("unexpected request metadata: path=%q query=%q key=%q sess=%q", gotPath, gotQuery, gotAPIKey, gotSession)
	}
	genCfg, _ := gotBody["generationConfig"].(map[string]any)
	thinkCfg, _ := genCfg["thinkingConfig"].(map[string]any)
	if thinkCfg["includeThoughts"] != true || thinkCfg["thinkingLevel"] != "LOW" {
		t.Fatalf("unexpected gemini thinkingConfig: %+v", thinkCfg)
	}
	contents, _ := gotBody["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 gemini contents turns (user, model, user[functionResponse]), got %d: %+v", len(contents), contents)
	}
	modelParts, _ := contents[1].(map[string]any)["parts"].([]any)
	if len(modelParts) != 1 || modelParts[0].(map[string]any)["thoughtSignature"] != "prev_gem_sig" {
		t.Fatalf("expected thoughtSignature preserved on replayed functionCall, got %+v", modelParts)
	}
	if finish != "tool_calls" || msg.ReasoningContent != "Thinking about ls." || msg.ReasoningSignature != "gem_sig_xyz" {
		t.Fatalf("unexpected gemini msg=%+v finish=%q", msg, finish)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "bash" || msg.ToolCalls[0].ThoughtSignature != "gem_sig_xyz" || msg.ToolCalls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("unexpected gemini tool calls: %+v", msg.ToolCalls)
	}
	if gotUsage.PromptTokens != 150 || gotUsage.PromptCacheHitTokens != 50 || gotUsage.CompletionTokens != 20 {
		t.Fatalf("unexpected gemini usage: %+v", gotUsage)
	}
}

func TestModelCostCalculationTiersAndLiveModelsParsing(t *testing.T) {
	// DeepSeek direct: 1M prompt (600K cached @ $0.006/M, 400K uncached @ $0.30/M) + 500K output @ $1.20/M
	// = 0.4*0.30 + 0.6*0.006 + 0.5*1.20 = 0.12 + 0.0036 + 0.60 = $0.7236
	dsCost := DefaultModelCost("deepseek-flash")
	got := CalculateCost(dsCost, Usage{
		PromptTokens:         1_000_000,
		PromptCacheHitTokens: 600_000,
		CompletionTokens:     500_000,
	})
	if diff := got - 0.7236; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("deepseek-flash cost = %.6f, want 0.7236", got)
	}
	if FormatCost(got) != "$0.724" {
		t.Fatalf("FormatCost(%.6f) = %q, want $0.724", got, FormatCost(got))
	}

	// Tiered long-context pricing: claude-haiku-5-5 switches from $0.10/$0.50 to $0.50/$2.50 above 100K prompt tokens.
	haiku := DefaultModelCost("opencode-go/claude-haiku-5-5")
	highTier := CalculateCost(haiku, Usage{
		PromptTokens:           200_000, // 100K uncached @ $0.50 + 50K cacheRead @ $0.05 + 50K cacheWrite @ $0.625
		PromptCacheHitTokens:   50_000,
		PromptCacheWriteTokens: 50_000,
		CompletionTokens:       100_000, // 100K output @ $2.50
	})
	wantHigh := (100_000*0.50 + 50_000*0.05 + 50_000*0.625 + 100_000*2.50) / 1_000_000.0
	if diff := highTier - wantHigh; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("haiku high-tier cost = %.6f, want %.6f", highTier, wantHigh)
	}

	// Parse OpenCode Go live /models payload including TTL-map cache.write and overrides.
	raw := []byte(`{"object":"list","data":[{
		"id":"gpt-6-luna","name":"GPT-6 Luna","type":"chat","limit":{"context":1050000},
		"api":{"responses":{"base_url":"https://opencode.ai/inference/go/openai/v1"}},
		"cost":{"text":{
			"input":{"price":0.1,"cache":{"read":0.01,"write":{"30m":0.125,"12h":0.25}},
				"overrides":[{"when":{"context":{"gt":272000}},"price":0.2,"cache":{"read":0.02,"write":{"30m":0.25}}}]},
			"output":{"price":0.5,"overrides":[{"when":{"context":{"gt":272000}},"price":0.75}]}
		}}
	}]}`)
	models, err := parseModelsPayload(ProviderOpenCodeGo, DefaultOpenCodeGoBaseURL, "", raw)
	if err != nil || len(models) != 1 || models[0].Cost == nil {
		t.Fatalf("parseModelsPayload cost failed: models=%+v err=%v", models, err)
	}
	mc := models[0].Cost
	if mc.Input != 0.1 || mc.Output != 0.5 || mc.CacheRead != 0.01 || mc.CacheWrite != 0.125 || len(mc.Tiers) != 1 || mc.Tiers[0].InputTokensAbove != 272000 || mc.Tiers[0].Output != 0.75 {
		t.Fatalf("unexpected parsed ModelCost: %+v", mc)
	}
}

func TestChatGPTProviderDynamicTokenStoreFalseAndModels(t *testing.T) {
	var (
		gotAuth string
		gotBody map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ChatGPT OK\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":50,\"output_tokens\":10,\"total_tokens\":60}}}\n\n")
	}))
	defer srv.Close()

	client := NewClient("http://unused", "", "chatgpt/gpt-5.4", "max")
	client.RegisterProvider(ProviderConfig{
		ID:           ProviderChatGPT,
		Name:         "ChatGPT (Plus / Pro)",
		BaseURL:      srv.URL,
		DefaultAPI:   APIOpenAIResponses,
		DisableStore: true,
		HasAuth:      func() bool { return true },
		TokenSource:  func(context.Context) (string, error) { return "oauth-live-token", nil },
		ListModelsFunc: func(context.Context) ([]ModelInfo, error) {
			return []ModelInfo{{
				ID:            "chatgpt/gpt-5.4",
				Provider:      ProviderChatGPT,
				API:           APIOpenAIResponses,
				BaseURL:       srv.URL,
				Name:          "GPT-5.4 (ChatGPT)",
				ContextWindow: 272000,
			}}, nil
		},
	})

	if !client.HasAPIKey() || !client.HasProviderAPIKey(ProviderChatGPT) {
		t.Fatal("expected HasAPIKey=true for authenticated dynamic OAuth provider")
	}
	models, err := client.ListModels(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "chatgpt/gpt-5.4" {
		t.Fatalf("unexpected ChatGPT models: %+v err=%v", models, err)
	}

	msg, finish, err := client.StreamChat(context.Background(), []Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "hi"},
	}, nil, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChat chatgpt: %v", err)
	}
	if msg.Content != "ChatGPT OK" || finish != "stop" {
		t.Fatalf("unexpected reply: msg=%+v finish=%q", msg, finish)
	}
	if gotAuth != "Bearer oauth-live-token" {
		t.Fatalf("Authorization = %q, want Bearer oauth-live-token", gotAuth)
	}
	if gotBody["store"] != false || gotBody["stream"] != true || gotBody["model"] != "gpt-5.4" {
		t.Fatalf("expected store=false, stream=true, model=gpt-5.4; got %+v", gotBody)
	}
	reasoningCfg, _ := gotBody["reasoning"].(map[string]any)
	if reasoningCfg["effort"] != "max" {
		t.Fatalf("expected chatgpt effort max passed through natively, got %+v", reasoningCfg)
	}
}

func TestModelCatalogSaveLoadAndFormatTable(t *testing.T) {
	path := t.TempDir() + "/models.json"
	models := []ModelInfo{
		{
			ID:               "deepseek-v4-pro",
			Provider:         ProviderDeepSeek,
			ContextWindow:    1048576,
			MaxOutputTokens:  393216,
			SupportsThinking: true,
			SupportsImages:   false,
		},
		{
			ID:               "chatgpt/gpt-6.3-astra",
			Provider:         ProviderChatGPT,
			ContextWindow:    272000,
			SupportsThinking: true,
			SupportsImages:   true,
		},
		{
			ID:               "deepseek-flash",
			Provider:         ProviderDeepSeek,
			ContextWindow:    1048576,
			MaxOutputTokens:  393216,
			SupportsThinking: true,
			SupportsImages:   true,
		},
	}

	if err := SaveCatalog(path, models); err != nil {
		t.Fatalf("SaveCatalog: %v", err)
	}
	loaded, err := LoadCatalog(path)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	if len(loaded.Models) != 3 || loaded.Models[0].ID != "chatgpt/gpt-6.3-astra" || loaded.Models[1].ID != "deepseek-flash" || loaded.Models[2].ID != "deepseek-v4-pro" {
		t.Fatalf("unexpected sorted catalog: %+v", loaded.Models)
	}

	table := FormatCatalogTable(loaded.Models, "")
	for _, want := range []string{
		"provider", "model", "context", "max-out", "thinking", "images",
		"chatgpt", "gpt-6.3-astra", "272K", "-", "yes",
		"deepseek", "deepseek-flash", "1M", "384K",
		"deepseek-v4-pro", "no",
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("expected %q in catalog table:\n%s", want, table)
		}
	}

	filtered := FormatCatalogTable(loaded.Models, "astra")
	if !strings.Contains(filtered, "gpt-6.3-astra") || strings.Contains(filtered, "deepseek-flash") {
		t.Fatalf("unexpected filtered catalog table:\n%s", filtered)
	}
}

func TestOpenAIResponsesHandlesMultiMegabyteSSELine(t *testing.T) {
	// Simulates a >3MB response.completed SSE event (e.g., large encrypted reasoning /
	// tool output payload) that previously tripped bufio.Scanner's 2MB token limit.
	hugePadding := strings.Repeat("x", 3*1024*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"encrypted_blob\":%q,\"usage\":{\"input_tokens\":5000,\"output_tokens\":200,\"total_tokens\":5200,\"input_tokens_details\":{\"cached_tokens\":4500}}}}\n\n", hugePadding)
	}))
	defer srv.Close()

	client := NewClient("https://unused.example", "", "chatgpt/gpt-6.3-astra", "high")
	client.RegisterProvider(ProviderConfig{
		ID:           ProviderChatGPT,
		Name:         "ChatGPT",
		BaseURL:      srv.URL,
		APIKey:       "tok",
		DefaultAPI:   APIOpenAIResponses,
		DisableStore: true,
	})

	var gotUsage Usage
	msg, finish, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, StreamCallbacks{
		OnUsage: func(u Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("expected >3MB SSE line to succeed without bufio.Scanner error, got: %v", err)
	}
	if finish != "stop" || msg.Content != "done" || gotUsage.PromptCacheHitTokens != 4500 {
		t.Fatalf("unexpected result: msg=%+v finish=%q usage=%+v", msg, finish, gotUsage)
	}
}

func TestChatCompletionsOnUsageEmitsOnceForMultiChunkUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":5,\"total_tokens\":1005}}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" there\"}}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":10,\"total_tokens\":1010}}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":12,\"total_tokens\":1012,\"prompt_tokens_details\":{\"cached_tokens\":900}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-key", "deepseek-flash", "high")
	calls := 0
	var got Usage
	msg, _, err := client.StreamChat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, StreamCallbacks{
		OnUsage: func(u Usage) {
			calls++
			got = u
		},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	if msg.Content != "hi there" {
		t.Fatalf("unexpected content: %q", msg.Content)
	}
	if calls != 1 {
		t.Fatalf("expected OnUsage called once per stream, got %d", calls)
	}
	if got.TotalTokens != 1012 || got.EffectiveCacheHitTokens() != 900 {
		t.Fatalf("expected final chunk usage, got %+v", got)
	}
}

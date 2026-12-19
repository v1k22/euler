package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadCustomProvidersMissingAndInvalid(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "providers.json")

	cfg, err := LoadCustomProviders(missing)
	if err != nil {
		t.Fatalf("missing providers.json should not error, got: %v", err)
	}
	if len(cfg.Providers) != 0 {
		t.Fatalf("expected 0 providers, got %d", len(cfg.Providers))
	}

	if err := os.WriteFile(missing, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCustomProviders(missing); err == nil {
		t.Fatal("expected parse error for malformed providers.json")
	}
}

func TestCustomProviderPiSchemaWireOptionsAndStreaming(t *testing.T) {
	var capturedPayloads []map[string]any
	var capturedAuthHeaders []string
	var capturedCustomHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		capturedAuthHeaders = append(capturedAuthHeaders, r.Header.Get("Authorization"))
		capturedCustomHeaders = append(capturedCustomHeaders, r.Header.Get("X-Local-Client"))

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		capturedPayloads = append(capturedPayloads, body)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"checking\",\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	dir := t.TempDir()
	provPath := filepath.Join(dir, "providers.json")
	raw := fmt.Sprintf(`{
  "providers": {
    "vllm-local": {
      "baseUrl": "%s/v1",
      "api": "openai-completions",
      "apiKey": "",
      "headers": {
        "X-Local-Client": "euler-test"
      },
      "compat": {
        "supportsDeveloperRole": false,
        "supportsReasoningEffort": true,
        "maxTokensField": "max_tokens"
      },
      "models": [
        {
          "id": "gpt-5.4",
          "name": "DeepSeek-V4.1-Flash-1214 (ds)",
          "reasoning": true,
          "thinkingLevelMap": {
            "low": "low",
            "medium": "medium",
            "high": "high",
            "xhigh": "xhigh",
            "max": "max"
          },
          "samplingParamsByThinkingLevel": {
            "off": {
              "chat_template_kwargs": {
                "enable_thinking": false
              }
            }
          },
          "input": ["text"],
          "contextWindow": 524288,
          "maxTokens": 131072,
          "cost": {
            "input": 0,
            "output": 0,
            "cacheRead": 0,
            "cacheWrite": 0
          }
        },
        {
          "id": "plain-instruct",
          "reasoning": false,
          "contextWindow": 32768
        }
      ]
    }
  }
}`, srv.URL)

	if err := os.WriteFile(provPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadCustomProviders(provPath)
	if err != nil {
		t.Fatalf("LoadCustomProviders failed: %v", err)
	}

	client := NewClient("https://unused.example", "", "vllm-local/gpt-5.4", "high")
	reg := client.RegisterCustomProviders(cfg)

	if len(reg.ExplicitModels) != 2 {
		t.Fatalf("expected 2 explicit models, got %d", len(reg.ExplicitModels))
	}
	if !client.HasProvider("vllm-local") || !client.HasAPIKey() {
		t.Fatal("expected vllm-local to be registered and ready without an API key")
	}

	m0 := reg.ExplicitModels[0]
	if m0.ID != "vllm-local/gpt-5.4" || m0.ContextWindow != 524288 || m0.MaxOutputTokens != 131072 || !m0.SupportsThinking || m0.SupportsImages {
		t.Fatalf("unexpected model info: %+v", m0)
	}
	if cost := client.CalculateUsageCost("vllm-local/gpt-5.4", Usage{PromptTokens: 10000, CompletionTokens: 2000}); cost != 0 {
		t.Fatalf("expected $0 cost for local model, got %f", cost)
	}

	// 1. High effort -> sends reasoning_effort="high", no chat_template_kwargs, no Authorization header.
	msg, _, err := client.StreamChatWithOptions(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, ChatOptions{
		Model:          "vllm-local/gpt-5.4",
		ThinkingEffort: "high",
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChat high failed: %v", err)
	}
	if msg.Content != "hello" || msg.ReasoningContent != "checking" {
		t.Fatalf("unexpected message: %+v", msg)
	}
	if capturedAuthHeaders[0] != "" {
		t.Fatalf("expected empty Authorization header when apiKey omitted, got %q", capturedAuthHeaders[0])
	}
	if capturedCustomHeaders[0] != "euler-test" {
		t.Fatalf("expected X-Local-Client header, got %q", capturedCustomHeaders[0])
	}
	if got := capturedPayloads[0]["reasoning_effort"]; got != "high" {
		t.Fatalf("expected reasoning_effort=high, got %#v", got)
	}
	if _, hasKwargs := capturedPayloads[0]["chat_template_kwargs"]; hasKwargs {
		t.Fatalf("did not expect chat_template_kwargs on high effort: %#v", capturedPayloads[0])
	}

	// 2. Off effort -> injects chat_template_kwargs.enable_thinking=false and omits reasoning_effort.
	_, _, err = client.StreamChatWithOptions(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, ChatOptions{
		Model:          "vllm-local/gpt-5.4",
		ThinkingEffort: "off",
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChat off failed: %v", err)
	}
	if _, hasEffort := capturedPayloads[1]["reasoning_effort"]; hasEffort {
		t.Fatalf("expected reasoning_effort omitted on off with samplingParamsByThinkingLevel, got %#v", capturedPayloads[1]["reasoning_effort"])
	}
	kwargs, ok := capturedPayloads[1]["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("expected chat_template_kwargs.enable_thinking=false, got %#v", capturedPayloads[1]["chat_template_kwargs"])
	}

	// 2b. Non-reasoning model (reasoning: false) omits reasoning_effort even when effort="high".
	_, _, err = client.StreamChatWithOptions(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, ChatOptions{
		Model:          "vllm-local/plain-instruct",
		ThinkingEffort: "high",
	}, StreamCallbacks{})
	if err != nil {
		t.Fatalf("StreamChat plain-instruct failed: %v", err)
	}
	if _, hasEffort := capturedPayloads[2]["reasoning_effort"]; hasEffort {
		t.Fatalf("expected reasoning_effort omitted when reasoning=false, got %#v", capturedPayloads[2]["reasoning_effort"])
	}

	// 3. Explicit ListModelsDetailed returns inline custom models without hitting GET /models.
	listed, _, err := client.ListModelsDetailed(context.Background())
	if err != nil {
		t.Fatalf("ListModelsDetailed failed: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 listed models, got %d", len(listed))
	}
}

func TestCustomProviderAutoDiscoveryAndEnvKey(t *testing.T) {
	t.Setenv("LOCAL_TEST_KEY", "secret-local-tok")
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"qwen3-32b","context_window":131072}]}`)
	}))
	defer srv.Close()

	client := NewClient("https://unused.example", "", "ollama/qwen3-32b", "high")
	client.RegisterCustomProviders(CustomProvidersFile{
		Providers: map[string]CustomProviderSpec{
			"ollama": {
				BaseURL: srv.URL + "/v1",
				API:     "openai-completions",
				APIKey:  "$LOCAL_TEST_KEY",
			},
		},
	})

	models, err := client.ListProviderModels(context.Background(), "ollama")
	if err != nil {
		t.Fatalf("ListProviderModels failed: %v", err)
	}
	if gotAuth != "Bearer secret-local-tok" {
		t.Fatalf("expected expanded env key Bearer header, got %q", gotAuth)
	}
	if len(models) != 1 || models[0].ID != "ollama/qwen3-32b" || models[0].ContextWindow != 131072 {
		t.Fatalf("unexpected discovered models: %+v", models)
	}
}

func TestMergeCustomModelsReconcilesEditsAndRemovals(t *testing.T) {
	cached := []ModelInfo{
		{ID: "deepseek-flash", Provider: ProviderDeepSeek},
		{ID: "vllm-local/old-model", Provider: "vllm-local"},
		{ID: "removed-provider/ghost", Provider: "removed-provider"},
	}
	reg := CustomProvidersRegistration{
		ProviderIDs:       []string{"vllm-local"},
		ExplicitProviders: map[string]bool{"vllm-local": true},
		ExplicitModels: []ModelInfo{
			{ID: "vllm-local/gpt-5.4", Provider: "vllm-local", ContextWindow: 524288},
		},
	}
	hasProv := func(pid string) bool {
		return pid == ProviderDeepSeek || pid == "vllm-local"
	}

	merged := MergeCustomModels(cached, reg, hasProv)
	var ids []string
	for _, m := range merged {
		ids = append(ids, m.ID)
	}
	got := strings.Join(ids, ",")
	want := "deepseek-flash,vllm-local/gpt-5.4"
	if got != want {
		t.Fatalf("merged models mismatch:\n got: %s\nwant: %s", got, want)
	}
}

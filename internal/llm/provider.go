package llm

import (
	"context"
	"strings"
)

const (
	ProviderDeepSeek   = "deepseek"
	ProviderOpenCodeGo = "opencode-go"
	ProviderChatGPT    = "chatgpt"

	DefaultDeepSeekBaseURL            = "https://api.deepseek.com"
	DefaultOpenCodeGoBaseURL          = "https://opencode.ai/inference/go/openai/v1"
	DefaultOpenCodeGoAnthropicBaseURL = "https://opencode.ai/inference/go/anthropic/v1"
	DefaultOpenCodeGoGoogleBaseURL    = "https://opencode.ai/inference/go/google/v1beta"
	DefaultChatGPTBaseURL             = "https://api.openai.com/v1"

	// Wire protocol identifiers advertised by OpenCode Go /models and used for adapter dispatch.
	APIChatCompletions   = "chat-completions"
	APIAnthropicMessages = "messages"
	APIOpenAIResponses   = "responses"
	APIGoogleGemini      = "generate-content"
)

// ProviderConfig describes a model provider registered on Client.
type ProviderConfig struct {
	ID             string
	Name           string
	BaseURL        string
	APIKey         string
	DefaultAPI     string // optional default wire protocol (e.g. APIOpenAIResponses)
	DisableStore   bool   // sends store=false on Responses API requests (required by ChatGPT OAuth)
	AllowNoAuth    bool   // permits requests without an API key (e.g., local vLLM / Ollama / llama.cpp)
	ExtraHeaders   map[string]string
	RequireSession bool                                           // sends x-opencode-session header for routing & KV affinity
	HasAuth        func() bool                                    // optional non-network readiness check for dynamic OAuth providers
	TokenSource    func(ctx context.Context) (string, error)      // optional dynamic Bearer token provider (e.g. OAuth auto-refresh)
	ListModelsFunc func(ctx context.Context) ([]ModelInfo, error) // optional custom model catalog loader
}

func (p ProviderConfig) isAuthenticated() bool {
	if p.APIKey != "" || p.AllowNoAuth {
		return true
	}
	if p.HasAuth != nil {
		return p.HasAuth()
	}
	return false
}

// ModelRoute specifies the wire API protocol and endpoint base URL for a model.
type ModelRoute struct {
	API     string
	BaseURL string
}

// SplitModelRef parses a model reference into (providerID, rawModelID).
// Bare model IDs (e.g. "deepseek-flash") and "deepseek/..." map to ProviderDeepSeek.
// Explicit provider prefixes (e.g. "opencode-go/claude-haiku-5-5") route to that provider.
func SplitModelRef(raw string) (providerID, modelID string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ProviderDeepSeek, ""
	}
	if idx := strings.IndexByte(s, '/'); idx > 0 {
		p := strings.ToLower(strings.TrimSpace(s[:idx]))
		id := strings.TrimSpace(s[idx+1:])
		if p != "" && id != "" {
			return p, id
		}
	}
	return ProviderDeepSeek, s
}

// FormatModelRef formats (providerID, rawModelID) into Euler's canonical model ID:
//   - ProviderDeepSeek -> bare model ID (e.g. "deepseek-flash") for backward compatibility
//   - Other providers  -> "<provider>/<modelID>" (e.g. "opencode-go/claude-haiku-5-5")
func FormatModelRef(providerID, modelID string) string {
	p := strings.ToLower(strings.TrimSpace(providerID))
	id := strings.TrimSpace(modelID)
	if id == "" {
		return ""
	}
	if p == "" || p == ProviderDeepSeek {
		return id
	}
	return p + "/" + id
}

// NormalizeModelID canonicalizes a model identifier:
//   - "deepseek/deepseek-flash" -> "deepseek-flash"
//   - "opencode-go/claude-haiku-5-5" -> "opencode-go/claude-haiku-5-5"
func NormalizeModelID(raw string) string {
	p, id := SplitModelRef(raw)
	return FormatModelRef(p, id)
}

// inferOpenCodeGoRoute returns the known wire protocol and endpoint base URL for
// OpenCode Go models even before GET /models has been called (e.g., headless -p runs).
func inferOpenCodeGoRoute(wireModel, openAIBaseURL string) ModelRoute {
	id := strings.ToLower(strings.TrimSpace(wireModel))
	openAIBase := strings.TrimRight(openAIBaseURL, "/")
	if openAIBase == "" {
		openAIBase = DefaultOpenCodeGoBaseURL
	}
	// Derive sibling protocol base URLs if user overrode OPENCODE_GO_BASE_URL (or default).
	anthBase := DefaultOpenCodeGoAnthropicBaseURL
	googBase := DefaultOpenCodeGoGoogleBaseURL
	if strings.HasSuffix(openAIBase, "/openai/v1") {
		root := strings.TrimSuffix(openAIBase, "/openai/v1")
		anthBase = root + "/anthropic/v1"
		googBase = root + "/google/v1beta"
	}

	switch {
	case strings.HasPrefix(id, "claude-"),
		strings.HasPrefix(id, "qwen"),
		id == "minimax-m3":
		return ModelRoute{API: APIAnthropicMessages, BaseURL: anthBase}

	case strings.HasPrefix(id, "gpt-"),
		strings.HasPrefix(id, "grok-"),
		strings.HasPrefix(id, "muse-"),
		strings.HasPrefix(id, "subq-"):
		return ModelRoute{API: APIOpenAIResponses, BaseURL: openAIBase}

	case strings.HasPrefix(id, "gemini-"):
		return ModelRoute{API: APIGoogleGemini, BaseURL: googBase}

	default:
		return ModelRoute{API: APIChatCompletions, BaseURL: openAIBase}
	}
}

// DefaultOpenCodeGoModels returns built-in fallback OpenCode Go chat models if
// live GET /models discovery is temporarily unavailable.
func DefaultOpenCodeGoModels() []ModelInfo {
	return []ModelInfo{
		{
			ID:            "opencode-go/deepseek-v4.1-flash",
			Provider:      ProviderOpenCodeGo,
			API:           APIChatCompletions,
			BaseURL:       DefaultOpenCodeGoBaseURL,
			Name:          "DeepSeek V4.1 Flash (OpenCode Go)",
			ContextWindow: 1000000,
			Effort:        &ModelEffortCfg{SupportedLevels: []string{"low", "high", "max"}, DefaultLevel: "high"},
		},
		{
			ID:            "opencode-go/deepseek-v4-pro",
			Provider:      ProviderOpenCodeGo,
			API:           APIChatCompletions,
			BaseURL:       DefaultOpenCodeGoBaseURL,
			Name:          "DeepSeek V4 Pro (OpenCode Go)",
			ContextWindow: 1000000,
			Effort:        &ModelEffortCfg{SupportedLevels: []string{"high", "max"}, DefaultLevel: "high"},
		},
		{
			ID:            "opencode-go/claude-haiku-5-5",
			Provider:      ProviderOpenCodeGo,
			API:           APIAnthropicMessages,
			BaseURL:       DefaultOpenCodeGoAnthropicBaseURL,
			Name:          "Claude Haiku 5.5 (OpenCode Go)",
			ContextWindow: 1000000,
			Effort:        &ModelEffortCfg{SupportedLevels: []string{"low", "medium", "high", "xhigh", "max"}, DefaultLevel: "high"},
		},
		{
			ID:            "opencode-go/gpt-6-luna",
			Provider:      ProviderOpenCodeGo,
			API:           APIOpenAIResponses,
			BaseURL:       DefaultOpenCodeGoBaseURL,
			Name:          "GPT-6 Luna (OpenCode Go)",
			ContextWindow: 1050000,
			Effort:        &ModelEffortCfg{SupportedLevels: []string{"none", "low", "medium", "high", "xhigh", "max"}, DefaultLevel: "high"},
		},
		{
			ID:            "opencode-go/gemini-4-argon",
			Provider:      ProviderOpenCodeGo,
			API:           APIGoogleGemini,
			BaseURL:       DefaultOpenCodeGoGoogleBaseURL,
			Name:          "Gemini 4 Argon (OpenCode Go)",
			ContextWindow: 1048576,
			Effort:        &ModelEffortCfg{SupportedLevels: []string{"low", "medium", "high"}, DefaultLevel: "high"},
		},
	}
}

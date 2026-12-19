package llm

// Message represents a chat message in Euler's canonical conversation chain.
type Message struct {
	Role               string     `json:"role"`
	Content            string     `json:"content"`
	ReasoningContent   string     `json:"reasoning_content,omitempty"`
	ReasoningSignature string     `json:"reasoning_signature,omitempty"`
	ToolCalls          []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID         string     `json:"tool_call_id,omitempty"`
	Name               string     `json:"name,omitempty"`
}

// Tool describes a callable function tool for the model.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a function signature and JSON schema parameters.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCall represents an assistant's invocation of a tool.
type ToolCall struct {
	ID               string           `json:"id"`
	Type             string           `json:"type"`
	Function         ToolCallFunction `json:"function"`
	ThoughtSignature string           `json:"thought_signature,omitempty"`
}

// ToolCallFunction holds the tool name and JSON-encoded arguments.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ThinkingConfig enables DeepSeek thinking mode explicitly.
type ThinkingConfig struct {
	Type string `json:"type"`
}

// StreamOptions requests token usage stats on the final SSE stream chunk.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// PromptTokensDetails captures OpenAI-compatible cached token metrics (used by OpenCode Go).
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// Usage reports token counts returned by /chat/completions.
type Usage struct {
	PromptTokens           int                  `json:"prompt_tokens"`
	CompletionTokens       int                  `json:"completion_tokens"`
	TotalTokens            int                  `json:"total_tokens"`
	PromptCacheHitTokens   int                  `json:"prompt_cache_hit_tokens,omitempty"`
	PromptCacheWriteTokens int                  `json:"prompt_cache_write_tokens,omitempty"`
	PromptTokensDetails    *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// EffectiveCacheHitTokens returns cached prompt tokens across both DeepSeek's
// top-level prompt_cache_hit_tokens and OpenAI's prompt_tokens_details.cached_tokens.
func (u Usage) EffectiveCacheHitTokens() int {
	if u.PromptCacheHitTokens > 0 {
		return u.PromptCacheHitTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return 0
}

// ChatRequest is the request body sent to /chat/completions.
type ChatRequest struct {
	Model           string          `json:"model"`
	Messages        []Message       `json:"messages"`
	Tools           []Tool          `json:"tools,omitempty"`
	Thinking        *ThinkingConfig `json:"thinking,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	Stream          bool            `json:"stream"`
	StreamOptions   *StreamOptions  `json:"stream_options,omitempty"`
}

// ModelInfo describes an available model returned by GET /models or stored in ~/.euler/models.json.
type ModelInfo struct {
	ID               string          `json:"id"`
	Provider         string          `json:"provider,omitempty"`
	API              string          `json:"api,omitempty"`
	BaseURL          string          `json:"base_url,omitempty"`
	Name             string          `json:"name,omitempty"`
	ContextWindow    int             `json:"context_window,omitempty"`
	MaxOutputTokens  int             `json:"max_output_tokens,omitempty"`
	SupportsThinking bool            `json:"supports_thinking,omitempty"`
	SupportsImages   bool            `json:"supports_images,omitempty"`
	Effort           *ModelEffortCfg `json:"effort,omitempty"`
	Cost             *ModelCost      `json:"cost,omitempty"`
}

// ModelEffortCfg lists supported reasoning effort levels for a model.
type ModelEffortCfg struct {
	SupportedLevels []string `json:"supported_levels,omitempty"`
	DefaultLevel    string   `json:"default_level,omitempty"`
}

// ModelsResponse wraps the /models list payload.
type ModelsResponse struct {
	Data []ModelInfo `json:"data"`
}

// StreamChunk represents a single SSE data payload from /chat/completions.
type StreamChunk struct {
	ID      string         `json:"id"`
	Model   string         `json:"model"`
	Choices []StreamChoice `json:"choices"`
	Usage   *Usage         `json:"usage,omitempty"`
}

// StreamChoice is a choice delta inside a StreamChunk.
type StreamChoice struct {
	Index        int         `json:"index"`
	Delta        StreamDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
}

// StreamDelta holds incremental text, reasoning, or tool call updates.
type StreamDelta struct {
	Role             string                `json:"role,omitempty"`
	Content          string                `json:"content,omitempty"`
	ReasoningContent string                `json:"reasoning_content,omitempty"`
	ToolCalls        []StreamToolCallDelta `json:"tool_calls,omitempty"`
}

// StreamToolCallDelta holds an incremental chunk of a streamed tool call.
type StreamToolCallDelta struct {
	Index    int                     `json:"index"`
	ID       string                  `json:"id,omitempty"`
	Type     string                  `json:"type,omitempty"`
	Function StreamToolCallFuncDelta `json:"function,omitempty"`
}

// StreamToolCallFuncDelta holds incremental tool name/arguments fragments.
type StreamToolCallFuncDelta struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// StreamCallbacks receives live deltas while streaming a completion.
type StreamCallbacks struct {
	OnReasoningDelta func(delta string)
	OnContentDelta   func(delta string)
	OnUsage          func(usage Usage)
}

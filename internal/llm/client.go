package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// Client communicates with the DeepSeek OpenAI-compatible Chat Completions API.
type Client struct {
	httpClient     *http.Client
	baseURL        string
	apiKey         string
	mu             sync.RWMutex
	model          string
	thinkingEffort string
}

// NormalizeModelID trims whitespace and strips an optional "deepseek/" provider
// prefix so CLI flags like "--model deepseek/deepseek-flash" work seamlessly.
func NormalizeModelID(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) > len("deepseek/") && strings.EqualFold(s[:len("deepseek/")], "deepseek/") {
		s = strings.TrimSpace(s[len("deepseek/"):])
	}
	return s
}

// NormalizeEffort canonicalizes a thinking effort level string.
func NormalizeEffort(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none":
		return "off"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return "high"
	}
}

// NewClient constructs a new DeepSeek API client.
func NewClient(baseURL, apiKey, model, thinkingEffort string) *Client {
	return &Client{
		httpClient:     &http.Client{},
		baseURL:        strings.TrimRight(baseURL, "/"),
		apiKey:         strings.TrimSpace(apiKey),
		model:          NormalizeModelID(model),
		thinkingEffort: NormalizeEffort(thinkingEffort),
	}
}

// APIKey returns the currently configured API bearer token.
func (c *Client) APIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey
}

// HasAPIKey reports whether a non-empty API key is currently configured.
func (c *Client) HasAPIKey() bool {
	return c.APIKey() != ""
}

// SetAPIKey updates the API bearer token used for subsequent requests.
func (c *Client) SetAPIKey(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.apiKey = strings.TrimSpace(key)
}

// Model returns the currently selected model ID.
func (c *Client) Model() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.model
}

// SetModel updates the active model ID used for subsequent requests.
func (c *Client) SetModel(model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.model = NormalizeModelID(model)
}

// ThinkingEffort returns the currently selected reasoning effort level.
func (c *Client) ThinkingEffort() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.thinkingEffort
}

// SetThinkingEffort updates the reasoning effort level (off, low, medium, high, xhigh, max).
func (c *Client) SetThinkingEffort(level string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.thinkingEffort = NormalizeEffort(level)
}

// DefaultModels returns built-in fallback options if GET /models is unavailable.
func DefaultModels() []ModelInfo {
	return []ModelInfo{
		{
			ID:            "deepseek-flash",
			Name:          "DeepSeek-V4.1-Flash",
			ContextWindow: 1048576,
			Effort: &ModelEffortCfg{
				SupportedLevels: []string{"low", "high", "max"},
				DefaultLevel:    "high",
			},
		},
		{
			ID:            "deepseek-v4-pro",
			Name:          "DeepSeek-V4-Pro",
			ContextWindow: 1048576,
			Effort: &ModelEffortCfg{
				SupportedLevels: []string{"low", "high", "max"},
				DefaultLevel:    "high",
			},
		},
	}
}

// ListModels fetches available models from GET /models.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	apiKey := c.APIKey()
	if apiKey == "" {
		return nil, fmt.Errorf("no DeepSeek API key configured — run /login or set DEEPSEEK_API_KEY")
	}
	url := c.baseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create models request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list models request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("list models error (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed ModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	return parsed.Data, nil
}

// ChatOptions overrides per-request parameters without mutating Client defaults,
// making concurrent auxiliary calls (e.g., Enhanced background summaries) safe.
type ChatOptions struct {
	Model          string
	ThinkingEffort string
}

// StreamChat sends a streaming chat completion request and returns the assembled
// assistant message (including reasoning_content and tool_calls) plus finish_reason.
func (c *Client) StreamChat(
	ctx context.Context,
	messages []Message,
	tools []Tool,
	cb StreamCallbacks,
) (Message, string, error) {
	return c.StreamChatWithOptions(ctx, messages, tools, ChatOptions{}, cb)
}

// StreamChatWithOptions sends a streaming chat completion request with optional
// per-request model and thinking-effort overrides.
func (c *Client) StreamChatWithOptions(
	ctx context.Context,
	messages []Message,
	tools []Tool,
	opts ChatOptions,
	cb StreamCallbacks,
) (Message, string, error) {
	model := c.Model()
	if norm := NormalizeModelID(opts.Model); norm != "" {
		model = norm
	}
	effort := c.ThinkingEffort()
	if strings.TrimSpace(opts.ThinkingEffort) != "" {
		effort = NormalizeEffort(opts.ThinkingEffort)
	}

	var thinkingCfg *ThinkingConfig
	apiEffort := effort
	if effort == "off" || effort == "none" {
		thinkingCfg = &ThinkingConfig{Type: "disabled"}
		apiEffort = "none"
	} else {
		thinkingCfg = &ThinkingConfig{Type: "enabled"}
	}

	reqBody := ChatRequest{
		Model:           model,
		Messages:        messages,
		Tools:           tools,
		Thinking:        thinkingCfg,
		ReasoningEffort: apiEffort,
		Stream:          true,
		StreamOptions:   &StreamOptions{IncludeUsage: true},
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return Message{}, "", fmt.Errorf("marshal chat request: %w", err)
	}

	apiKey := c.APIKey()
	if apiKey == "" {
		return Message{}, "", fmt.Errorf("no DeepSeek API key configured — run /login or set DEEPSEEK_API_KEY")
	}

	url := c.baseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Message{}, "", fmt.Errorf("create http request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Message{}, "", fmt.Errorf("deepseek api request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, "", fmt.Errorf("deepseek api error (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var (
		reasoningBuf strings.Builder
		contentBuf   strings.Builder
		finishReason string
		toolCallsMap = make(map[int]*ToolCall)
	)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}

		var chunk StreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if chunk.Usage != nil && cb.OnUsage != nil {
			cb.OnUsage(*chunk.Usage)
		}

		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		delta := choice.Delta

		if delta.ReasoningContent != "" {
			reasoningBuf.WriteString(delta.ReasoningContent)
			if cb.OnReasoningDelta != nil {
				cb.OnReasoningDelta(delta.ReasoningContent)
			}
		}

		if delta.Content != "" {
			contentBuf.WriteString(delta.Content)
			if cb.OnContentDelta != nil {
				cb.OnContentDelta(delta.Content)
			}
		}

		for _, tcDelta := range delta.ToolCalls {
			tc, ok := toolCallsMap[tcDelta.Index]
			if !ok {
				tc = &ToolCall{Type: "function"}
				toolCallsMap[tcDelta.Index] = tc
			}
			if tcDelta.ID != "" {
				tc.ID = tcDelta.ID
			}
			if tcDelta.Type != "" {
				tc.Type = tcDelta.Type
			}
			if tcDelta.Function.Name != "" {
				tc.Function.Name += tcDelta.Function.Name
			}
			if tcDelta.Function.Arguments != "" {
				tc.Function.Arguments += tcDelta.Function.Arguments
			}
		}

		if choice.FinishReason != nil && *choice.FinishReason != "" {
			finishReason = *choice.FinishReason
		}
	}

	if err := scanner.Err(); err != nil {
		return Message{}, "", fmt.Errorf("read stream: %w", err)
	}

	var toolCalls []ToolCall
	if len(toolCallsMap) > 0 {
		indices := make([]int, 0, len(toolCallsMap))
		for idx := range toolCallsMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			toolCalls = append(toolCalls, *toolCallsMap[idx])
		}
	}

	msg := Message{
		Role:             "assistant",
		Content:          contentBuf.String(),
		ReasoningContent: reasoningBuf.String(),
		ToolCalls:        toolCalls,
	}

	return msg, finishReason, nil
}

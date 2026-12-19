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
)

type anthropicMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type anthropicTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type anthropicRequest struct {
	Model        string                 `json:"model"`
	System       string                 `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	Tools        []anthropicTool        `json:"tools,omitempty"`
	MaxTokens    int                    `json:"max_tokens"`
	Thinking     *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
	Stream       bool                   `json:"stream"`
}

func anthropicThinkingBudget(effort string) int {
	switch NormalizeEffort(effort) {
	case "low":
		return 2048
	case "medium":
		return 4096
	case "high":
		return 8192
	case "xhigh", "max":
		return 12288
	default:
		return 0
	}
}

func buildAnthropicMessages(messages []Message) (string, []anthropicMessage) {
	var sysParts []string
	var out []anthropicMessage

	appendBlocks := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if len(out) > 0 && out[len(out)-1].Role == role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, blocks...)
			return
		}
		out = append(out, anthropicMessage{Role: role, Content: blocks})
	}

	for _, m := range messages {
		switch m.Role {
		case "system":
			if s := strings.TrimSpace(m.Content); s != "" {
				sysParts = append(sysParts, s)
			}

		case "user":
			appendBlocks("user", []any{
				map[string]any{"type": "text", "text": m.Content},
			})

		case "assistant":
			var blocks []any
			// Only include thinking blocks on assistant history when signed (required by Anthropic).
			if m.ReasoningContent != "" && m.ReasoningSignature != "" {
				blocks = append(blocks, map[string]any{
					"type":      "thinking",
					"thinking":  m.ReasoningContent,
					"signature": m.ReasoningSignature,
				})
			}
			if m.Content != "" {
				blocks = append(blocks, map[string]any{
					"type": "text",
					"text": m.Content,
				})
			}
			for _, tc := range m.ToolCalls {
				var inputObj any
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &inputObj); err != nil || inputObj == nil {
					inputObj = map[string]any{}
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Function.Name,
					"input": inputObj,
				})
			}
			appendBlocks("assistant", blocks)

		case "tool":
			appendBlocks("user", []any{
				map[string]any{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				},
			})
		}
	}

	return strings.Join(sysParts, "\n\n"), out
}

func (c *Client) streamAnthropicMessages(
	ctx context.Context,
	prov ProviderConfig,
	baseURL string,
	sessionID string,
	wireModel string,
	effort string,
	messages []Message,
	tools []Tool,
	cb StreamCallbacks,
) (Message, string, error) {
	systemText, anthMsgs := buildAnthropicMessages(messages)

	var anthTools []anthropicTool
	for _, t := range tools {
		anthTools = append(anthTools, anthropicTool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: t.Function.Parameters,
		})
	}

	maxTokens := 16384
	var thinking *anthropicThinking
	var outCfg *anthropicOutputConfig

	normEffort := NormalizeEffort(effort)
	if normEffort != "off" {
		if strings.HasPrefix(strings.ToLower(wireModel), "claude-") {
			thinking = &anthropicThinking{Type: "adaptive"}
			outCfg = &anthropicOutputConfig{Effort: normEffort}
		} else {
			budget := anthropicThinkingBudget(normEffort)
			if budget > 0 {
				thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget}
				if maxTokens <= budget {
					maxTokens = budget + 8192
				}
			}
		}
	}

	reqBody := anthropicRequest{
		Model:        wireModel,
		System:       systemText,
		Messages:     anthMsgs,
		Tools:        anthTools,
		MaxTokens:    maxTokens,
		Thinking:     thinking,
		OutputConfig: outCfg,
		Stream:       true,
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return Message{}, "", fmt.Errorf("marshal anthropic request: %w", err)
	}

	url := strings.TrimRight(baseURL, "/") + "/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Message{}, "", fmt.Errorf("create http request: %w", err)
	}
	if prov.APIKey != "" {
		req.Header.Set("x-api-key", prov.APIKey)
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	applyProviderHeaders(req, prov, sessionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Message{}, "", fmt.Errorf("%s anthropic request failed: %w", prov.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, "", fmt.Errorf("%s api error (%d): %s", prov.ID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var (
		reasoningBuf       strings.Builder
		reasoningSignature strings.Builder
		contentBuf         strings.Builder
		finishReason       string
		toolCallsMap       = make(map[int]*ToolCall)
		usage              Usage
		hasUsage           bool
	)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}

		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				Usage *struct {
					InputTokens              int `json:"input_tokens"`
					OutputTokens             int `json:"output_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type     string         `json:"type"`
				ID       string         `json:"id"`
				Name     string         `json:"name"`
				Text     string         `json:"text"`
				Thinking string         `json:"thinking"`
				Input    map[string]any `json:"input"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				Signature   string `json:"signature"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				InputTokens          int `json:"input_tokens"`
				OutputTokens         int `json:"output_tokens"`
				CacheReadInputTokens int `json:"cache_read_input_tokens"`
			} `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}

		switch ev.Type {
		case "error":
			if ev.Error != nil && ev.Error.Message != "" {
				return Message{}, "", fmt.Errorf("%s api error: %s", prov.ID, ev.Error.Message)
			}

		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				u := ev.Message.Usage
				usage.PromptTokens = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
				usage.PromptCacheHitTokens = u.CacheReadInputTokens
				usage.PromptCacheWriteTokens = u.CacheCreationInputTokens
				usage.CompletionTokens = u.OutputTokens
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				hasUsage = true
			}

		case "content_block_start":
			if ev.ContentBlock == nil {
				continue
			}
			switch ev.ContentBlock.Type {
			case "tool_use":
				tc := &ToolCall{
					ID:   ev.ContentBlock.ID,
					Type: "function",
					Function: ToolCallFunction{
						Name: ev.ContentBlock.Name,
					},
				}
				if len(ev.ContentBlock.Input) > 0 {
					if rawArgs, err := json.Marshal(ev.ContentBlock.Input); err == nil {
						tc.Function.Arguments = string(rawArgs)
					}
				}
				toolCallsMap[ev.Index] = tc
			case "text":
				if ev.ContentBlock.Text != "" {
					contentBuf.WriteString(ev.ContentBlock.Text)
					if cb.OnContentDelta != nil {
						cb.OnContentDelta(ev.ContentBlock.Text)
					}
				}
			case "thinking":
				if ev.ContentBlock.Thinking != "" {
					reasoningBuf.WriteString(ev.ContentBlock.Thinking)
					if cb.OnReasoningDelta != nil {
						cb.OnReasoningDelta(ev.ContentBlock.Thinking)
					}
				}
			}

		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "thinking_delta":
				if ev.Delta.Thinking != "" {
					reasoningBuf.WriteString(ev.Delta.Thinking)
					if cb.OnReasoningDelta != nil {
						cb.OnReasoningDelta(ev.Delta.Thinking)
					}
				}
			case "signature_delta":
				if ev.Delta.Signature != "" {
					reasoningSignature.WriteString(ev.Delta.Signature)
				}
			case "text_delta":
				if ev.Delta.Text != "" {
					contentBuf.WriteString(ev.Delta.Text)
					if cb.OnContentDelta != nil {
						cb.OnContentDelta(ev.Delta.Text)
					}
				}
			case "input_json_delta":
				if tc, ok := toolCallsMap[ev.Index]; ok && ev.Delta.PartialJSON != "" {
					tc.Function.Arguments += ev.Delta.PartialJSON
				}
			}

		case "message_delta":
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				switch ev.Delta.StopReason {
				case "tool_use":
					finishReason = "tool_calls"
				case "max_tokens":
					finishReason = "length"
				default:
					finishReason = "stop"
				}
			}
			if ev.Usage != nil {
				if ev.Usage.InputTokens > 0 {
					usage.PromptTokens = ev.Usage.InputTokens + ev.Usage.CacheReadInputTokens
				}
				if ev.Usage.CacheReadInputTokens > 0 {
					usage.PromptCacheHitTokens = ev.Usage.CacheReadInputTokens
				}
				if ev.Usage.OutputTokens > 0 {
					usage.CompletionTokens = ev.Usage.OutputTokens
				}
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				hasUsage = true
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return Message{}, "", fmt.Errorf("read anthropic stream: %w", err)
	}

	if hasUsage && cb.OnUsage != nil {
		cb.OnUsage(usage)
	}

	var toolCalls []ToolCall
	if len(toolCallsMap) > 0 {
		indices := make([]int, 0, len(toolCallsMap))
		for idx := range toolCallsMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			tc := *toolCallsMap[idx]
			if strings.TrimSpace(tc.Function.Arguments) == "" {
				tc.Function.Arguments = "{}"
			}
			toolCalls = append(toolCalls, tc)
		}
	}
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	} else if finishReason == "" {
		finishReason = "stop"
	}

	msg := Message{
		Role:               "assistant",
		Content:            contentBuf.String(),
		ReasoningContent:   reasoningBuf.String(),
		ReasoningSignature: reasoningSignature.String(),
		ToolCalls:          toolCalls,
	}
	return msg, finishReason, nil
}

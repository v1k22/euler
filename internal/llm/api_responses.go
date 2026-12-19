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

type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type responsesReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

type responsesRequest struct {
	Model          string              `json:"model"`
	Instructions   string              `json:"instructions,omitempty"`
	Input          []any               `json:"input"`
	Tools          []responsesTool     `json:"tools,omitempty"`
	Reasoning      *responsesReasoning `json:"reasoning,omitempty"`
	PromptCacheKey string              `json:"prompt_cache_key,omitempty"`
	Store          *bool               `json:"store,omitempty"`
	Stream         bool                `json:"stream"`
}

// buildResponsesInput converts Euler's canonical message chain into Responses API input items.
// System messages are placed as a leading "developer" input item rather than top-level
// `instructions`, because GPT-6.2+ / GPT-6.3 appends top-level `instructions` after `input`,
// which defeats KV prefix caching across turns (matching Pi's openai-codex-responses adapter).
func buildResponsesInput(messages []Message) []any {
	var sysParts []string
	var items []any

	for _, m := range messages {
		switch m.Role {
		case "system":
			if s := strings.TrimSpace(m.Content); s != "" {
				sysParts = append(sysParts, s)
			}

		case "user":
			items = append(items, map[string]any{
				"role":    "user",
				"content": m.Content,
			})

		case "assistant":
			if m.Content != "" {
				items = append(items, map[string]any{
					"type": "message",
					"role": "assistant",
					"content": []map[string]any{
						{"type": "output_text", "text": m.Content},
					},
				})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				items = append(items, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": args,
				})
			}

		case "tool":
			items = append(items, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		}
	}

	if len(sysParts) > 0 {
		devItem := map[string]any{
			"role":    "developer",
			"content": strings.Join(sysParts, "\n\n"),
		}
		items = append([]any{devItem}, items...)
	}
	return items
}

func clampPromptCacheKey(sessionID string) string {
	s := strings.TrimSpace(sessionID)
	if len(s) > 64 {
		return s[:64]
	}
	return s
}

func (c *Client) streamOpenAIResponses(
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
	inputItems := buildResponsesInput(messages)

	var respTools []responsesTool
	for _, t := range tools {
		respTools = append(respTools, responsesTool{
			Type:        "function",
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
		})
	}

	var reasoningCfg *responsesReasoning
	normEffort := NormalizeEffort(effort)
	if normEffort != "off" {
		reasoningCfg = &responsesReasoning{
			Effort:  normEffort,
			Summary: "auto",
		}
	}

	var storePtr *bool
	if prov.DisableStore {
		f := false
		storePtr = &f
	}

	cacheKey := clampPromptCacheKey(sessionID)

	reqBody := responsesRequest{
		Model:          wireModel,
		Input:          inputItems,
		Tools:          respTools,
		Reasoning:      reasoningCfg,
		PromptCacheKey: cacheKey,
		Store:          storePtr,
		Stream:         true,
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return Message{}, "", fmt.Errorf("marshal responses request: %w", err)
	}

	url := strings.TrimRight(baseURL, "/") + "/responses"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Message{}, "", fmt.Errorf("create http request: %w", err)
	}
	if prov.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+prov.APIKey)
	}
	if cacheKey != "" {
		req.Header.Set("session_id", cacheKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	applyProviderHeaders(req, prov, sessionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Message{}, "", fmt.Errorf("%s responses request failed: %w", prov.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, "", fmt.Errorf("%s api error (%d): %s", prov.ID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var (
		reasoningBuf  strings.Builder
		contentBuf    strings.Builder
		finishReason  string
		callsByOutIdx = make(map[int]*ToolCall)
		callsByItemID = make(map[string]*ToolCall)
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
			Type        string `json:"type"`
			OutputIndex int    `json:"output_index"`
			ItemID      string `json:"item_id"`
			Delta       string `json:"delta"`
			Arguments   string `json:"arguments"`
			Item        *struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response *struct {
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					OutputTokens       int `json:"output_tokens"`
					TotalTokens        int `json:"total_tokens"`
					InputTokensDetails *struct {
						CachedTokens     int `json:"cached_tokens"`
						CacheWriteTokens int `json:"cache_write_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}

		switch ev.Type {
		case "error":
			if ev.Error != nil && ev.Error.Message != "" {
				return Message{}, "", fmt.Errorf("%s responses error: %s", prov.ID, ev.Error.Message)
			}

		case "response.failed":
			if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
				return Message{}, "", fmt.Errorf("%s responses failed: %s", prov.ID, ev.Response.Error.Message)
			}
			return Message{}, "", fmt.Errorf("%s responses failed", prov.ID)

		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if ev.Delta != "" {
				reasoningBuf.WriteString(ev.Delta)
				if cb.OnReasoningDelta != nil {
					cb.OnReasoningDelta(ev.Delta)
				}
			}

		case "response.output_text.delta":
			if ev.Delta != "" {
				contentBuf.WriteString(ev.Delta)
				if cb.OnContentDelta != nil {
					cb.OnContentDelta(ev.Delta)
				}
			}

		case "response.output_item.added":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				callID := ev.Item.CallID
				if callID == "" {
					callID = ev.Item.ID
				}
				tc := &ToolCall{
					ID:   callID,
					Type: "function",
					Function: ToolCallFunction{
						Name:      ev.Item.Name,
						Arguments: ev.Item.Arguments,
					},
				}
				callsByOutIdx[ev.OutputIndex] = tc
				if ev.Item.ID != "" {
					callsByItemID[ev.Item.ID] = tc
				}
			}

		case "response.function_call_arguments.delta":
			tc := callsByItemID[ev.ItemID]
			if tc == nil {
				tc = callsByOutIdx[ev.OutputIndex]
			}
			if tc != nil && ev.Delta != "" {
				tc.Function.Arguments += ev.Delta
			}

		case "response.function_call_arguments.done":
			tc := callsByItemID[ev.ItemID]
			if tc == nil {
				tc = callsByOutIdx[ev.OutputIndex]
			}
			if tc != nil && ev.Arguments != "" {
				tc.Function.Arguments = ev.Arguments
			}

		case "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				tc := callsByItemID[ev.Item.ID]
				if tc == nil {
					tc = callsByOutIdx[ev.OutputIndex]
				}
				callID := ev.Item.CallID
				if callID == "" {
					callID = ev.Item.ID
				}
				if tc == nil {
					tc = &ToolCall{ID: callID, Type: "function"}
					callsByOutIdx[ev.OutputIndex] = tc
				}
				if callID != "" {
					tc.ID = callID
				}
				if ev.Item.Name != "" {
					tc.Function.Name = ev.Item.Name
				}
				if ev.Item.Arguments != "" {
					tc.Function.Arguments = ev.Item.Arguments
				}
			}

		case "response.completed", "response.done", "response.incomplete":
			if ev.Response != nil {
				if ev.Response.Status == "incomplete" {
					finishReason = "length"
				} else {
					finishReason = "stop"
				}
				if ev.Response.Usage != nil && cb.OnUsage != nil {
					u := ev.Response.Usage
					cached := 0
					cacheWrite := 0
					if u.InputTokensDetails != nil {
						cached = u.InputTokensDetails.CachedTokens
						cacheWrite = u.InputTokensDetails.CacheWriteTokens
					}
					total := u.TotalTokens
					if total == 0 {
						total = u.InputTokens + u.OutputTokens
					}
					cb.OnUsage(Usage{
						PromptTokens:           u.InputTokens,
						CompletionTokens:       u.OutputTokens,
						TotalTokens:            total,
						PromptCacheHitTokens:   cached,
						PromptCacheWriteTokens: cacheWrite,
					})
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return Message{}, "", fmt.Errorf("read responses stream: %w", err)
	}

	var toolCalls []ToolCall
	if len(callsByOutIdx) > 0 {
		indices := make([]int, 0, len(callsByOutIdx))
		for idx := range callsByOutIdx {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			tc := *callsByOutIdx[idx]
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
		Role:             "assistant",
		Content:          contentBuf.String(),
		ReasoningContent: reasoningBuf.String(),
		ToolCalls:        toolCalls,
	}
	return msg, finishReason, nil
}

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

type chatWireMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []chatWireCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	Name             string         `json:"name,omitempty"`
}

type chatWireCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

type chatWireRequest struct {
	Model           string            `json:"model"`
	Messages        []chatWireMessage `json:"messages"`
	Tools           []Tool            `json:"tools,omitempty"`
	Thinking        *ThinkingConfig   `json:"thinking,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	Stream          bool              `json:"stream"`
	StreamOptions   *StreamOptions    `json:"stream_options,omitempty"`
}

func (c *Client) streamChatCompletions(
	ctx context.Context,
	prov ProviderConfig,
	baseURL string,
	sessionID string,
	wireModel string,
	effort string,
	wireOpts ModelWireOptions,
	messages []Message,
	tools []Tool,
	cb StreamCallbacks,
) (Message, string, error) {
	// Send DeepSeek's explicit `thinking` object for DeepSeek models (direct or via OpenCode Go);
	// other OpenAI-compatible reasoning models use standard `reasoning_effort` (unless disabled by compat).
	isDeepSeekModel := prov.ID == ProviderDeepSeek || strings.HasPrefix(strings.ToLower(wireModel), "deepseek")
	var thinkingCfg *ThinkingConfig
	normEffort := NormalizeEffort(effort)
	apiEffort := normEffort
	if normEffort == "off" {
		if isDeepSeekModel {
			thinkingCfg = &ThinkingConfig{Type: "disabled"}
		}
		apiEffort = "none"
	} else if isDeepSeekModel {
		thinkingCfg = &ThinkingConfig{Type: "enabled"}
	}

	if mapped, ok := wireOpts.ThinkingLevelMap[normEffort]; ok && mapped != "" {
		apiEffort = mapped
	}
	if wireOpts.SupportsReasoningEffort != nil && !*wireOpts.SupportsReasoningEffort {
		apiEffort = ""
	}
	// If custom samplingParamsByThinkingLevel defines an explicit override for "off"
	// (e.g. chat_template_kwargs.enable_thinking=false on vLLM) and no explicit "off"
	// entry exists in thinkingLevelMap, omit reasoning_effort="none" so vLLM doesn't reject it.
	if normEffort == "off" && len(wireOpts.ExtraBodyByEffort["off"]) > 0 {
		if _, explicitOff := wireOpts.ThinkingLevelMap["off"]; !explicitOff {
			apiEffort = ""
		}
	}

	wireMsgs := make([]chatWireMessage, len(messages))
	for i, m := range messages {
		wm := chatWireMessage{
			Role:             m.Role,
			Content:          m.Content,
			ReasoningContent: m.ReasoningContent,
			ToolCallID:       m.ToolCallID,
			Name:             m.Name,
		}
		if len(m.ToolCalls) > 0 {
			wm.ToolCalls = make([]chatWireCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				wm.ToolCalls[j] = chatWireCall{
					ID:       tc.ID,
					Type:     tc.Type,
					Function: tc.Function,
				}
			}
		}
		wireMsgs[i] = wm
	}

	reqBody := chatWireRequest{
		Model:           wireModel,
		Messages:        wireMsgs,
		Tools:           tools,
		Thinking:        thinkingCfg,
		ReasoningEffort: apiEffort,
		Stream:          true,
		StreamOptions:   &StreamOptions{IncludeUsage: true},
	}

	payload, err := marshalChatWireRequest(reqBody, wireOpts.ExtraBodyByEffort[normEffort])
	if err != nil {
		return Message{}, "", fmt.Errorf("marshal chat request: %w", err)
	}

	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Message{}, "", fmt.Errorf("create http request: %w", err)
	}
	if prov.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+prov.APIKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	applyProviderHeaders(req, prov, sessionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Message{}, "", fmt.Errorf("%s api request failed: %w", prov.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, "", fmt.Errorf("%s api error (%d): %s", prov.ID, resp.StatusCode, strings.TrimSpace(string(body)))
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
		if line == "" || strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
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

// marshalChatWireRequest marshals reqBody, merging optional extra top-level JSON
// fields (e.g. vLLM chat_template_kwargs from samplingParamsByThinkingLevel) when present.
func marshalChatWireRequest(reqBody chatWireRequest, extra map[string]any) ([]byte, error) {
	base, err := json.Marshal(reqBody)
	if err != nil || len(extra) == 0 {
		return base, err
	}
	var merged map[string]any
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for k, v := range extra {
		merged[k] = v
	}
	return json.Marshal(merged)
}

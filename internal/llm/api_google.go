package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type geminiContent struct {
	Role  string `json:"role,omitempty"`
	Parts []any  `json:"parts"`
}

type geminiFuncDecl struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFuncDecl `json:"functionDeclarations,omitempty"`
}

type geminiThinkingConfig struct {
	IncludeThoughts bool   `json:"includeThoughts"`
	ThinkingLevel   string `json:"thinkingLevel,omitempty"`
}

type geminiGenConfig struct {
	ThinkingConfig *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent   `json:"systemInstruction,omitempty"`
	Contents          []geminiContent  `json:"contents"`
	Tools             []geminiTool     `json:"tools,omitempty"`
	GenerationConfig  *geminiGenConfig `json:"generationConfig,omitempty"`
}

func geminiThinkingLevel(effort string) string {
	switch NormalizeEffort(effort) {
	case "low":
		return "LOW"
	case "medium":
		return "MEDIUM"
	case "high", "xhigh", "max":
		return "HIGH"
	default:
		return ""
	}
}

func buildGeminiContents(messages []Message) (*geminiContent, []geminiContent) {
	var sysParts []string
	var contents []geminiContent
	callNameByID := make(map[string]string)

	for _, m := range messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				if tc.ID != "" {
					callNameByID[tc.ID] = tc.Function.Name
				}
			}
		}
	}

	appendParts := func(role string, parts []any) {
		if len(parts) == 0 {
			return
		}
		if len(contents) > 0 && contents[len(contents)-1].Role == role {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, parts...)
			return
		}
		contents = append(contents, geminiContent{Role: role, Parts: parts})
	}

	for _, m := range messages {
		switch m.Role {
		case "system":
			if s := strings.TrimSpace(m.Content); s != "" {
				sysParts = append(sysParts, s)
			}

		case "user":
			appendParts("user", []any{
				map[string]any{"text": m.Content},
			})

		case "assistant":
			var parts []any
			if m.Content != "" {
				p := map[string]any{"text": m.Content}
				if len(m.ToolCalls) == 0 && m.ReasoningSignature != "" {
					p["thoughtSignature"] = m.ReasoningSignature
				}
				parts = append(parts, p)
			}
			for _, tc := range m.ToolCalls {
				var argsObj map[string]any
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &argsObj); err != nil || argsObj == nil {
					argsObj = map[string]any{}
				}
				fc := map[string]any{
					"name": tc.Function.Name,
					"args": argsObj,
				}
				part := map[string]any{"functionCall": fc}
				sig := tc.ThoughtSignature
				if sig == "" {
					sig = m.ReasoningSignature
				}
				if sig != "" {
					part["thoughtSignature"] = sig
				}
				parts = append(parts, part)
			}
			appendParts("model", parts)

		case "tool":
			fnName := m.Name
			if fnName == "" {
				fnName = callNameByID[m.ToolCallID]
			}
			if fnName == "" {
				fnName = "bash"
			}
			appendParts("user", []any{
				map[string]any{
					"functionResponse": map[string]any{
						"name":     fnName,
						"response": map[string]any{"result": m.Content},
					},
				},
			})
		}
	}

	var sys *geminiContent
	if len(sysParts) > 0 {
		sys = &geminiContent{
			Parts: []any{map[string]any{"text": strings.Join(sysParts, "\n\n")}},
		}
	}
	return sys, contents
}

func (c *Client) streamGoogleGemini(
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
	sysInst, contents := buildGeminiContents(messages)

	var gemTools []geminiTool
	if len(tools) > 0 {
		decls := make([]geminiFuncDecl, 0, len(tools))
		for _, t := range tools {
			decls = append(decls, geminiFuncDecl{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			})
		}
		gemTools = []geminiTool{{FunctionDeclarations: decls}}
	}

	var genCfg *geminiGenConfig
	if lvl := geminiThinkingLevel(effort); lvl != "" {
		genCfg = &geminiGenConfig{
			ThinkingConfig: &geminiThinkingConfig{
				IncludeThoughts: true,
				ThinkingLevel:   lvl,
			},
		}
	}

	reqBody := geminiRequest{
		SystemInstruction: sysInst,
		Contents:          contents,
		Tools:             gemTools,
		GenerationConfig:  genCfg,
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return Message{}, "", fmt.Errorf("marshal gemini request: %w", err)
	}

	url := strings.TrimRight(baseURL, "/") + "/models/" + wireModel + ":streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Message{}, "", fmt.Errorf("create http request: %w", err)
	}
	if prov.APIKey != "" {
		req.Header.Set("x-goog-api-key", prov.APIKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	applyProviderHeaders(req, prov, sessionID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Message{}, "", fmt.Errorf("%s gemini request failed: %w", prov.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return Message{}, "", fmt.Errorf("%s api error (%d): %s", prov.ID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var (
		reasoningBuf   strings.Builder
		contentBuf     strings.Builder
		lastThoughtSig string
		finishReason   string
		toolCalls      []ToolCall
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

		var chunk struct {
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      *struct {
					Parts []struct {
						Text             string `json:"text"`
						Thought          bool   `json:"thought"`
						ThoughtSignature string `json:"thoughtSignature"`
						FunctionCall     *struct {
							ID   string         `json:"id"`
							Name string         `json:"name"`
							Args map[string]any `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CandidatesTokenCount    int `json:"candidatesTokenCount"`
				TotalTokenCount         int `json:"totalTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if chunk.Error != nil && chunk.Error.Message != "" {
			return Message{}, "", fmt.Errorf("%s gemini error: %s", prov.ID, chunk.Error.Message)
		}

		if chunk.UsageMetadata != nil && cb.OnUsage != nil {
			u := chunk.UsageMetadata
			cb.OnUsage(Usage{
				PromptTokens:         u.PromptTokenCount,
				CompletionTokens:     u.CandidatesTokenCount,
				TotalTokens:          u.TotalTokenCount,
				PromptCacheHitTokens: u.CachedContentTokenCount,
			})
		}

		if len(chunk.Candidates) == 0 {
			continue
		}
		cand := chunk.Candidates[0]
		if cand.Content != nil {
			for _, part := range cand.Content.Parts {
				if part.ThoughtSignature != "" {
					lastThoughtSig = part.ThoughtSignature
				}
				if part.Thought {
					if part.Text != "" {
						reasoningBuf.WriteString(part.Text)
						if cb.OnReasoningDelta != nil {
							cb.OnReasoningDelta(part.Text)
						}
					}
					continue
				}
				if part.FunctionCall != nil {
					argsJSON := "{}"
					if len(part.FunctionCall.Args) > 0 {
						if b, err := json.Marshal(part.FunctionCall.Args); err == nil {
							argsJSON = string(b)
						}
					}
					callID := part.FunctionCall.ID
					if callID == "" {
						callID = fmt.Sprintf("call_gemini_%d", len(toolCalls)+1)
					}
					sig := part.ThoughtSignature
					if sig == "" {
						sig = lastThoughtSig
					}
					toolCalls = append(toolCalls, ToolCall{
						ID:   callID,
						Type: "function",
						Function: ToolCallFunction{
							Name:      part.FunctionCall.Name,
							Arguments: argsJSON,
						},
						ThoughtSignature: sig,
					})
					continue
				}
				if part.Text != "" {
					contentBuf.WriteString(part.Text)
					if cb.OnContentDelta != nil {
						cb.OnContentDelta(part.Text)
					}
				}
			}
		}

		if cand.FinishReason != "" {
			switch cand.FinishReason {
			case "MAX_TOKENS":
				finishReason = "length"
			default:
				finishReason = "stop"
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return Message{}, "", fmt.Errorf("read gemini stream: %w", err)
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
		ReasoningSignature: lastThoughtSig,
		ToolCalls:          toolCalls,
	}
	return msg, finishReason, nil
}

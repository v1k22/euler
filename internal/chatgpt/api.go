package chatgpt

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ReasoningLevel describes a supported reasoning effort level advertised by OpenAI /v1/models.
type ReasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description,omitempty"`
}

// Model describes an eligible ChatGPT plan model returned by GET /v1/models.
type Model struct {
	Slug                     string           `json:"slug"`
	Name                     string           `json:"display_name"`
	Visibility               string           `json:"visibility"`
	Context                  int64            `json:"context_window"`
	MaxOutputTokens          int64            `json:"max_output_tokens,omitempty"`
	InputModalities          []string         `json:"input_modalities,omitempty"`
	DefaultReasoningLevel    string           `json:"default_reasoning_level,omitempty"`
	SupportedReasoningLevels []ReasoningLevel `json:"supported_reasoning_levels,omitempty"`
}

func (p *Profile) request(ctx context.Context, path string, payload []byte) (io.ReadCloser, error) {
	access, err := p.access(ctx)
	if err != nil {
		return nil, err
	}
	method := http.MethodGet
	if payload != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, resource+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
	}
	c := *client
	c.Timeout = 0
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return nil, errors.New("HTTP 401, run /login chatgpt again")
		case http.StatusForbidden:
			return nil, errors.New("HTTP 403, review ChatGPT plan permission and model eligibility")
		case http.StatusTooManyRequests:
			return nil, errors.New("HTTP 429, check plan limits in ChatGPT Settings > Usage")
		}
		return nil, fmt.Errorf("OpenAI returned HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

// Models fetches visible models eligible under the user's ChatGPT plan.
func (p *Profile) Models(ctx context.Context) ([]Model, error) {
	body, err := p.request(ctx, "/models", nil)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	var catalog struct {
		Models []Model `json:"models"`
	}
	if err = json.NewDecoder(io.LimitReader(body, 8<<20)).Decode(&catalog); err != nil {
		return nil, err
	}
	var visible []Model
	for _, m := range catalog.Models {
		if m.Visibility == "list" && m.Slug != "" {
			visible = append(visible, m)
		}
	}
	if len(visible) == 0 {
		return nil, errors.New("no visible models returned for this ChatGPT profile")
	}
	return visible, nil
}

// Responses sends a streaming Responses API request (forcing stream=true and store=false).
// The caller owns the returned stream and must close it.
func (p *Profile) Responses(ctx context.Context, req map[string]any) (io.ReadCloser, error) {
	v := make(map[string]any, len(req)+2)
	for k, val := range req {
		v[k] = val
	}
	v["stream"] = true
	v["store"] = false
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return p.request(ctx, "/responses", payload)
}

// Check sends one small inference test using plan allowance and returns the reply text.
func (p *Profile) Check(ctx context.Context, model string) (string, error) {
	body, err := p.Responses(ctx, map[string]any{
		"model": model,
		"input": []map[string]string{{"role": "user", "content": "Reply with just the two letters OK."}},
	})
	if err != nil {
		return "", err
	}
	defer body.Close()

	br := bufio.NewReaderSize(body, 64*1024)
	var text strings.Builder
	for {
		rawLine, readErr := br.ReadString('\n')
		if len(rawLine) > 0 {
			if line, ok := strings.CutPrefix(strings.TrimSpace(rawLine), "data:"); ok {
				var event struct{ Type, Delta string }
				if json.Unmarshal([]byte(strings.TrimSpace(line)), &event) != nil {
					return "", errors.New("invalid event before response.completed")
				}
				switch event.Type {
				case "response.output_text.delta":
					text.WriteString(event.Delta)
				case "response.completed", "response.done":
					return strings.TrimSpace(text.String()), nil
				case "response.failed", "response.incomplete", "error":
					return "", fmt.Errorf("inference stopped with %s", event.Type)
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", readErr
		}
	}
	return "", errors.New("stream ended before response.completed")
}

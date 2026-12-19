package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"euler/internal/config"
	"euler/internal/llm"
)

const (
	enhancedStepTextLimit   = 1200
	enhancedStepOutputLimit = 1200
)

// EnhancedStep captures one completed inner-chain step (thinking, bash call, or
// background completion) passed to the background Enhanced status summarizer.
type EnhancedStep struct {
	Kind     string // "thinking", "tool_call", "bg_done"
	Text     string
	Command  string
	Output   string
	ExitCode int
	TimedOut bool
	JobID    string
}

// SetEnhancedPrompt sets the system instruction used for Enhanced view status summaries
// (loaded at runtime from prompt/enhanced.md).
func (a *Agent) SetEnhancedPrompt(prompt string) {
	a.enhancedPrompt = strings.TrimSpace(prompt)
}

// SummarizeEnhancedBatch performs a fast, non-thinking background LLM call on model
// (defaulting to deepseek-flash) to summarize a batch of inner-chain steps into a
// single short first-person status line.
//
// It does NOT mutate conversation history, active model, thinking effort, or context usage.
func (a *Agent) SummarizeEnhancedBatch(
	ctx context.Context,
	model string,
	userPrompt string,
	priorSummaries []string,
	steps []EnhancedStep,
) (string, error) {
	if a.client == nil {
		return "", errors.New("llm client is not configured")
	}
	if len(steps) == 0 {
		return "", nil
	}

	targetModel := llm.NormalizeModelID(model)
	if targetModel == "" {
		targetModel = config.DefaultModel
	}

	sysPrompt := strings.TrimSpace(a.enhancedPrompt)
	if sysPrompt == "" {
		sysPrompt = config.DefaultEnhancedPromptText
	}

	userMsg := buildEnhancedSummaryUserMessage(userPrompt, priorSummaries, steps)
	msgs := []llm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userMsg},
	}

	reply, _, err := a.client.StreamChatWithOptions(ctx, msgs, nil, llm.ChatOptions{
		Model:          targetModel,
		ThinkingEffort: "off",
	}, llm.StreamCallbacks{
		OnUsage: func(u llm.Usage) {
			a.recordUsageCost(targetModel, u)
		},
	})
	if err != nil {
		return "", err
	}

	return sanitizeEnhancedSummaryLine(reply.Content), nil
}

func buildEnhancedSummaryUserMessage(userPrompt string, priorSummaries []string, steps []EnhancedStep) string {
	var sb strings.Builder
	if up := strings.TrimSpace(userPrompt); up != "" {
		sb.WriteString("<user-request>\n")
		sb.WriteString(truncateChars(up, 600))
		sb.WriteString("\n</user-request>\n\n")
	}
	if len(priorSummaries) > 0 {
		sb.WriteString("<previous-updates>\n")
		for _, prev := range priorSummaries {
			if p := strings.TrimSpace(prev); p != "" {
				sb.WriteString("- ")
				sb.WriteString(p)
				sb.WriteByte('\n')
			}
		}
		sb.WriteString("</previous-updates>\n\n")
	}

	sb.WriteString("<steps>\n")
	for i, st := range steps {
		switch st.Kind {
		case "thinking":
			fmt.Fprintf(&sb, "%d. [Thinking] %s\n", i+1, truncateChars(strings.TrimSpace(st.Text), enhancedStepTextLimit))
		case "tool_call":
			status := fmt.Sprintf("exit %d", st.ExitCode)
			if st.TimedOut {
				status = "timed out"
			}
			fmt.Fprintf(&sb, "%d. [Bash (%s)] $ %s\n", i+1, status, strings.TrimSpace(st.Command))
			if out := strings.TrimSpace(st.Output); out != "" {
				fmt.Fprintf(&sb, "   output: %s\n", truncateChars(out, enhancedStepOutputLimit))
			}
		case "bg_done":
			fmt.Fprintf(&sb, "%d. [Background %s (exit %d)] $ %s\n", i+1, st.JobID, st.ExitCode, strings.TrimSpace(st.Command))
			if out := strings.TrimSpace(st.Output); out != "" {
				fmt.Fprintf(&sb, "   output: %s\n", truncateChars(out, enhancedStepOutputLimit))
			}
		default:
			if txt := strings.TrimSpace(st.Text); txt != "" {
				fmt.Fprintf(&sb, "%d. %s\n", i+1, truncateChars(txt, enhancedStepTextLimit))
			}
		}
	}
	sb.WriteString("</steps>\n\nWrite one short single-line first-person status update summarizing what these steps just accomplished.")
	return sb.String()
}

func sanitizeEnhancedSummaryLine(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Keep only the first non-empty line if the model emitted multiple lines.
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			s = line
			break
		}
	}
	// Strip common markdown/bullet prefixes or label prefixes.
	for _, pfx := range []string{"- ", "* ", "• ", "✦ ", "▸ ", "Summary:", "Status:", "Update:"} {
		if len(s) >= len(pfx) && strings.EqualFold(s[:len(pfx)], pfx) {
			s = strings.TrimSpace(s[len(pfx):])
		}
	}
	s = strings.Trim(s, `"'`+"`")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

func truncateChars(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return string(r[:maxChars])
	}
	return string(r[:maxChars-3]) + "..."
}

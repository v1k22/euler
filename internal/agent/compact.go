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
	// DefaultContextWindow matches DeepSeek-V4's 1M context window (1,048,576 tokens).
	DefaultContextWindow = 1_048_576

	// HardAutoCompactPercent forces post-turn auto-compaction whenever context
	// exceeds 95% of the active model's supported context window, even when the
	// user disabled soft auto-compaction.
	HardAutoCompactPercent = 95

	defaultAutoCompactThreshold = 500_000

	// keepRecentTokens mirrors Pi's default recent-tail budget preserved verbatim during compaction.
	keepRecentTokens = 20_000

	compactionSummaryOpenTag  = "<compaction-summary>"
	compactionSummaryCloseTag = "</compaction-summary>"

	// compactionSystemPrompt matches Newton/Pi's standalone summarization system prompt.
	compactionSystemPrompt = "You are a context summarization assistant. Your task is to read a conversation between a user and an AI assistant, then produce a structured summary following the exact format specified.\n\n" +
		"Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary."

	compactionAckText = "Understood. I have the compacted session context and am ready to continue."
)

// CompactionResult summarizes the outcome of a session compaction pass.
type CompactionResult struct {
	TokensBefore int
	TokensAfter  int
	Summary      string
	KeptMessages int
}

// ContextStats provides a snapshot of current context occupancy vs total model window.
type ContextStats struct {
	Model              string
	ContextWindow      int
	UsedTokens         int
	FreeTokens         int
	Percent            float64
	ExactUsage         bool
	LastPromptTokens   int
	CacheHitTokens     int
	SystemTokens       int
	SummaryTokens      int
	UserTokens         int
	ThinkingTokens     int
	AssistantTokens    int
	ToolResultTokens   int
	MessageCount       int
	TurnCount          int
	AutoCompactEnabled bool
	AutoCompactTokens  int
	HardLimitTokens    int
	SessionCostUSD     float64
}

// SetCompactPrompt sets the summarization instructions (typically loaded from prompt/compact.md).
func (a *Agent) SetCompactPrompt(prompt string) {
	a.compactPrompt = strings.TrimSpace(prompt)
}

// SetAutoCompact configures both the user toggle (enabled) and soft token threshold.
func (a *Agent) SetAutoCompact(enabled bool, thresholdTokens int) {
	a.autoCompactEnabled = enabled
	if thresholdTokens > 0 {
		a.autoCompactTokens = thresholdTokens
	}
}

// SetAutoCompactTokens updates the soft token threshold (kept for direct callers).
func (a *Agent) SetAutoCompactTokens(tokens int) {
	if tokens <= 0 {
		a.autoCompactEnabled = false
		return
	}
	a.autoCompactTokens = tokens
}

// AutoCompactEnabled reports whether user-configured soft auto-compaction is enabled.
func (a *Agent) AutoCompactEnabled() bool {
	return a.autoCompactEnabled
}

// AutoCompactTokens returns the configured soft auto-compaction threshold.
func (a *Agent) AutoCompactTokens() int {
	return a.autoCompactTokens
}

// SetContextWindow updates the active model's total context window (in tokens).
func (a *Agent) SetContextWindow(tokens int) {
	if tokens > 0 {
		a.contextWindow = tokens
	}
}

// ContextWindow returns the active model's context window (defaulting to 1M / 1,048,576).
func (a *Agent) ContextWindow() int {
	if a.contextWindow > 0 {
		return a.contextWindow
	}
	return DefaultContextWindow
}

// HardAutoCompactLimit returns 95% of the active model's supported context window.
// Exceeding this limit (>95%) unconditionally triggers post-turn auto-compaction.
func (a *Agent) HardAutoCompactLimit() int {
	return a.ContextWindow() * HardAutoCompactPercent / 100
}

// ContextTokens returns the latest known context token size (API-reported usage when available,
// falling back to a conservative chars/4 estimate of the current chain).
func (a *Agent) ContextTokens() int {
	est := EstimateHistoryTokens(a.history)
	if a.lastContextTokens > est {
		return a.lastContextTokens
	}
	return est
}

// ShouldAutoCompact reports whether post-turn auto-compaction should run now.
// It triggers either when the user-configured soft threshold is reached (while auto-compact is true),
// OR unconditionally when context exceeds 95% of the model's supported context window.
func (a *Agent) ShouldAutoCompact() bool {
	if len(a.history) <= 2 {
		return false
	}
	used := a.ContextTokens()
	if limit := a.HardAutoCompactLimit(); limit > 0 && used > limit {
		return true
	}
	return a.autoCompactEnabled && a.autoCompactTokens > 0 && used >= a.autoCompactTokens
}

// ContextStats returns a detailed breakdown of occupied vs total context window.
func (a *Agent) ContextStats() ContextStats {
	cw := a.ContextWindow()
	used := a.ContextTokens()
	free := cw - used
	if free < 0 {
		free = 0
	}
	pct := 0.0
	if cw > 0 {
		pct = float64(used) * 100.0 / float64(cw)
		if pct > 100 {
			pct = 100
		}
	}

	stats := ContextStats{
		Model:              a.Model(),
		ContextWindow:      cw,
		UsedTokens:         used,
		FreeTokens:         free,
		Percent:            pct,
		ExactUsage:         a.hasExactUsage,
		LastPromptTokens:   a.lastPromptTokens,
		CacheHitTokens:     a.lastCacheHitTokens,
		MessageCount:       len(a.history),
		AutoCompactEnabled: a.autoCompactEnabled,
		AutoCompactTokens:  a.autoCompactTokens,
		HardLimitTokens:    a.HardAutoCompactLimit(),
		SessionCostUSD:     a.SessionCostUSD(),
	}

	skipNextAck := false
	for _, m := range a.history {
		switch m.Role {
		case "system":
			stats.SystemTokens += estimateMessageTokens(m)
		case "user":
			if isCompactionSummaryMessage(m) {
				stats.SummaryTokens += estimateMessageTokens(m)
				skipNextAck = true
			} else {
				stats.UserTokens += estimateMessageTokens(m)
				stats.TurnCount++
				skipNextAck = false
			}
		case "assistant":
			if skipNextAck && m.Content == compactionAckText {
				stats.SummaryTokens += estimateMessageTokens(m)
				skipNextAck = false
				continue
			}
			skipNextAck = false
			if len(m.ReasoningContent) > 0 {
				stats.ThinkingTokens += (len(m.ReasoningContent) + 3) / 4
			}
			asstChars := len(m.Content)
			for _, tc := range m.ToolCalls {
				asstChars += len(tc.Function.Name) + len(tc.Function.Arguments) + 16
			}
			if asstChars > 0 {
				stats.AssistantTokens += (asstChars + 3) / 4
			}
		case "tool":
			stats.ToolResultTokens += estimateMessageTokens(m)
		}
	}

	return stats
}

// EstimateHistoryTokens estimates token count for a slice of messages (~4 chars per token).
func EstimateHistoryTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateMessageTokens(m)
	}
	return total
}

func estimateMessageTokens(m llm.Message) int {
	chars := len(m.Role) + len(m.Content) + len(m.ReasoningContent) + len(m.Name)
	for _, tc := range m.ToolCalls {
		chars += len(tc.Function.Name) + len(tc.Function.Arguments) + 16
	}
	if chars == 0 {
		return 0
	}
	return (chars + 3) / 4
}

// Compact summarizes older messages in the session chain using prompt/compact.md
// while preserving recent user-bounded turns verbatim, mirroring Newton/Pi's
// compaction flow. Always called AFTER a run completes (never mid-turn).
func (a *Agent) Compact(ctx context.Context) (CompactionResult, error) {
	if len(a.history) <= 1 {
		return CompactionResult{}, errors.New("nothing to compact")
	}

	tokensBefore := a.ContextTokens()

	// Preserve index 0 (system prompt); partition a.history[1:] into toSummarize and kept.
	body := a.history[1:]
	cutIdx := findCompactionCutPoint(body, keepRecentTokens)

	var toSummarize, kept []llm.Message
	if cutIdx <= 0 {
		// Entire body fits in keepRecentTokens (or single giant turn): compact all of it.
		toSummarize = body
	} else {
		toSummarize = body[:cutIdx]
		kept = body[cutIdx:]
	}

	prevSummary, filtered := extractPreviousSummary(toSummarize)
	serialized := serializeConversationForCompaction(filtered)
	if strings.TrimSpace(serialized) == "" && prevSummary == "" {
		return CompactionResult{}, errors.New("no conversation content to compact")
	}

	instructions := a.compactPrompt
	if instructions == "" {
		instructions = config.DefaultCompactPromptText
	}

	var userPrompt strings.Builder
	if prevSummary != "" {
		userPrompt.WriteString("<previous-summary>\n")
		userPrompt.WriteString(prevSummary)
		userPrompt.WriteString("\n</previous-summary>\n\n")
	}
	userPrompt.WriteString("<conversation>\n")
	userPrompt.WriteString(serialized)
	userPrompt.WriteString("\n</conversation>\n\n")
	userPrompt.WriteString(instructions)

	reqMsgs := []llm.Message{
		{Role: "system", Content: compactionSystemPrompt},
		{Role: "user", Content: userPrompt.String()},
	}

	msg, finishReason, err := a.client.StreamChat(ctx, reqMsgs, nil, llm.StreamCallbacks{
		OnUsage: func(u llm.Usage) {
			a.recordUsageCost(a.Model(), u)
		},
	})
	if err != nil {
		return CompactionResult{}, fmt.Errorf("compaction llm call: %w", err)
	}
	if finishReason == "length" {
		return CompactionResult{}, errors.New("compaction failed: summary hit output token limit")
	}
	summary := strings.TrimSpace(msg.Content)
	if summary == "" {
		return CompactionResult{}, errors.New("compaction failed: model returned empty summary")
	}

	// Refresh system prompt on compaction (cache after index 0 resets anyway, so
	// re-reading EULER.md/AGENTS.md/CLAUDE.md here keeps post-compaction instructions fresh).
	sysMsg := a.history[0]
	if a.systemPromptBuilder != nil {
		if fresh := a.refreshSystemPrompt(); fresh != "" {
			sysMsg = llm.Message{Role: "system", Content: fresh}
		}
	}

	// Rebuild session chain: [system, compaction summary user msg, ack assistant msg, ...kept].
	rebuilt := make([]llm.Message, 0, 3+len(kept))
	rebuilt = append(rebuilt, sysMsg)
	rebuilt = append(rebuilt,
		llm.Message{
			Role: "user",
			Content: compactionSummaryOpenTag + "\n" + summary + "\n" + compactionSummaryCloseTag +
				"\n\nContinue assisting the user seamlessly using the context summary above.",
		},
		llm.Message{
			Role:    "assistant",
			Content: compactionAckText,
		},
	)
	for _, m := range kept {
		copied := m
		if len(m.ToolCalls) > 0 {
			copied.ToolCalls = append([]llm.ToolCall(nil), m.ToolCalls...)
		}
		rebuilt = append(rebuilt, copied)
	}

	a.history = rebuilt
	a.lastContextTokens = EstimateHistoryTokens(a.history)
	a.lastPromptTokens = 0
	a.lastCacheHitTokens = 0
	a.hasExactUsage = false

	return CompactionResult{
		TokensBefore: tokensBefore,
		TokensAfter:  a.lastContextTokens,
		Summary:      summary,
		KeptMessages: len(kept),
	}, nil
}

// findCompactionCutPoint walks backwards through body (non-system messages) accumulating
// estimated tokens up to budget and returns the index of a clean user-message boundary
// so kept messages never start with an orphaned assistant or tool message.
func findCompactionCutPoint(body []llm.Message, budget int) int {
	if len(body) <= 1 || budget <= 0 {
		return 0
	}

	// Collect all valid user-message boundaries (excluding an existing compaction summary wrapper).
	var cutPoints []int
	for i, m := range body {
		if m.Role == "user" && !isCompactionSummaryMessage(m) {
			cutPoints = append(cutPoints, i)
		}
	}
	if len(cutPoints) <= 1 {
		return 0
	}

	accum := 0
	for i := len(body) - 1; i >= 0; i-- {
		accum += estimateMessageTokens(body[i])
		if accum >= budget {
			// Prefer the first valid user cut point at or after i (so we keep <= budget
			// without cutting mid-tool-call).
			for _, cp := range cutPoints {
				if cp >= i {
					return cp
				}
			}
			return cutPoints[len(cutPoints)-1]
		}
	}
	return 0
}

func isCompactionSummaryMessage(m llm.Message) bool {
	return m.Role == "user" && strings.Contains(m.Content, compactionSummaryOpenTag)
}

func extractPreviousSummary(msgs []llm.Message) (string, []llm.Message) {
	var prev string
	out := make([]llm.Message, 0, len(msgs))
	skipNextAck := false
	for _, m := range msgs {
		if isCompactionSummaryMessage(m) {
			start := strings.Index(m.Content, compactionSummaryOpenTag)
			end := strings.Index(m.Content, compactionSummaryCloseTag)
			if start >= 0 && end > start {
				prev = strings.TrimSpace(m.Content[start+len(compactionSummaryOpenTag) : end])
			}
			skipNextAck = true
			continue
		}
		if skipNextAck && m.Role == "assistant" && m.Content == compactionAckText {
			skipNextAck = false
			continue
		}
		skipNextAck = false
		out = append(out, m)
	}
	return prev, out
}

func serializeConversationForCompaction(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "[User]: %s\n\n", strings.TrimSpace(m.Content))
		case "assistant":
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "[Assistant]: %s\n", strings.TrimSpace(m.Content))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "[Assistant tool call · %s]: %s\n", tc.Function.Name, tc.Function.Arguments)
			}
			b.WriteByte('\n')
		case "tool":
			content := strings.TrimSpace(m.Content)
			if len(content) > 4000 {
				content = content[:4000] + "\n... (truncated for summary)"
			}
			name := m.Name
			if name == "" {
				name = "tool"
			}
			fmt.Fprintf(&b, "[Tool result · %s]:\n%s\n\n", name, content)
		}
	}
	return strings.TrimSpace(b.String())
}

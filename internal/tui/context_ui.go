package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/agent"
	"euler/internal/llm"
	"euler/internal/settings"
	"euler/internal/termui"
)

func (m *App) handleContextCommand(ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	if m.agent == nil {
		return
	}
	m.syncModelContextWindow()
	stats := m.agent.ContextStats()
	if ctx != nil {
		ctx.Commit(m.renderContextReport(stats) + "\n")
	}
}

func (m *App) syncModelContextWindow() {
	if m.agent == nil {
		return
	}
	for _, info := range m.models {
		if info.ID == m.modelName && info.ContextWindow > 0 {
			m.agent.SetContextWindow(info.ContextWindow)
			return
		}
	}
}

func (m *App) renderContextReport(s agent.ContextStats) string {
	cw := m.contentWidth()
	padBlock := lipgloss.NewStyle().PaddingLeft(1)

	// Colorize bar & percentage like Pi/Newton: blue <60%, amber 60–80%, red >=80%.
	barColor := styleSliderFilled
	pctStyle := stylePickerSelected
	switch {
	case s.Percent >= 80:
		barColor = styleSliderFilledHighCost
		pctStyle = styleSliderLabelHighCost
	case s.Percent >= 60:
		barColor = styleToolHeader
		pctStyle = styleToolHeader
	}

	const barWidth = 30
	filled := int(math.Round(s.Percent / 100.0 * float64(barWidth)))
	if filled < 0 {
		filled = 0
	}
	if filled > barWidth {
		filled = barWidth
	}
	if s.UsedTokens > 0 && filled == 0 {
		filled = 1
	}

	bar := barColor.Render(strings.Repeat("█", filled)) +
		styleSliderEmpty.Render(strings.Repeat("░", barWidth-filled))

	usedPrefix := ""
	if !s.ExactUsage {
		usedPrefix = "~"
	}
	usedStr := usedPrefix + settings.FormatTokensCompact(s.UsedTokens)
	totalStr := settings.FormatTokensCompact(s.ContextWindow)
	freeStr := settings.FormatTokensCompact(s.FreeTokens)

	usageDetail := fmt.Sprintf("(%s / %s · %s free)", usedStr, totalStr, freeStr)
	if s.LastPromptTokens > 0 && s.CacheHitTokens > 0 {
		hitPct := float64(s.CacheHitTokens) * 100.0 / float64(s.LastPromptTokens)
		usageDetail += fmt.Sprintf(" · cache hit %.0f%%", hitPct)
	}
	usageDetail += " · " + llm.FormatCost(s.SessionCostUSD)

	header := stylePickerTitle.Render("Context") + styleHeaderMeta.Render(" · "+s.Model)
	meterLine := bar + "  " + pctStyle.Render(fmt.Sprintf("%.1f%%", s.Percent)) + "  " + styleAnswerBody.Render(usageDetail)

	var parts []string
	parts = append(parts, "system "+settings.FormatTokensCompact(s.SystemTokens))
	if s.SummaryTokens > 0 {
		parts = append(parts, "summary "+settings.FormatTokensCompact(s.SummaryTokens))
	}
	parts = append(parts,
		"user "+settings.FormatTokensCompact(s.UserTokens),
		"thinking "+settings.FormatTokensCompact(s.ThinkingTokens),
		"assistant "+settings.FormatTokensCompact(s.AssistantTokens),
		"tools "+settings.FormatTokensCompact(s.ToolResultTokens),
	)
	turnLabel := "turns"
	if s.TurnCount == 1 {
		turnLabel = "turn"
	}
	breakdownLine := styleHeaderMeta.Width(cw).Render(
		fmt.Sprintf("Breakdown: %s  (%d %s, %d msgs)", strings.Join(parts, " · "), s.TurnCount, turnLabel, s.MessageCount),
	)

	var compactPolicy string
	if s.AutoCompactEnabled {
		compactPolicy = fmt.Sprintf("auto-compact true (%s)", settings.FormatTokens(s.AutoCompactTokens))
	} else {
		compactPolicy = fmt.Sprintf("auto-compact false (threshold %s paused)", settings.FormatTokens(s.AutoCompactTokens))
	}
	compactLine := styleHeaderMeta.Width(cw).Render(
		fmt.Sprintf("Compaction: %s · hard safety limit >%d%% (%s)",
			compactPolicy, agent.HardAutoCompactPercent, settings.FormatTokensCompact(s.HardLimitTokens)),
	)

	return padBlock.Render(lipgloss.JoinVertical(
		lipgloss.Left,
		header,
		meterLine,
		breakdownLine,
		compactLine,
	))
}

package tui

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/bgjob"
	"euler/internal/termui"
)

var eulerWordmarkRows = []string{
	" ████████  ██    ██  ██        ████████  ███████▄",
	" ██        ██    ██  ██        ██        ██    ██",
	" ██████    ██    ██  ██        ██████    ███████▀",
	" ██        ██    ██  ██        ██        ██   ██▄",
	" ████████  ▀██████▀  ████████  ████████  ██    ██",
}

// renderStartupBanner renders Euler's 8-bit pixel-art wordmark and session summary.
// Committed once on new session startup so it naturally scrolls away as context grows.
func (m *App) renderStartupBanner() string {
	var header string
	if m.width >= 52 {
		styled := make([]string, len(eulerWordmarkRows))
		for i, row := range eulerWordmarkRows {
			styled[i] = wordmarkRowStyles[i%len(wordmarkRowStyles)].Render(row)
		}
		header = strings.Join(styled, "\n")
	} else {
		header = " " + styleHeaderTitle.Render("EULER")
	}

	ctxPart := ""
	if len(m.projectContext) == 1 {
		ctxPart = "  ·  " + filepath.Base(m.projectContext[0].Path)
	} else if len(m.projectContext) > 1 {
		ctxPart = fmt.Sprintf("  ·  %d context files", len(m.projectContext))
	}

	skillsPart := ""
	if len(m.skills) == 1 {
		skillsPart = "  ·  1 skill"
	} else if len(m.skills) > 1 {
		skillsPart = fmt.Sprintf("  ·  %d skills", len(m.skills))
	}

	cw := m.contentWidth()
	hintText := "Type a prompt below and press Enter (/login, /model, /effort, /views, /skills, /q)."
	if m.agent != nil && !m.agent.HasAPIKey() {
		hintText = "No credentials configured for active provider — run /login (DeepSeek, OpenCode Go, or ChatGPT Plus/Pro)."
	}

	metaLine := styleHeaderMeta.Render(" "+m.modelName+"  ·  thinking: ") +
		renderFooterEffortValue(m.thinkingEffort) +
		styleHeaderMeta.Render("  ·  tool: bash"+ctxPart+skillsPart)
	hintLine := indentBlock(styleHeaderMeta.Width(cw).Render(hintText))

	return strings.Join([]string{
		header,
		"",
		metaLine,
		hintLine,
	}, "\n")
}

func (m *App) contentWidth() int {
	w := m.width - 4
	if w < 20 {
		return 20
	}
	return w
}

func (m *App) isExpandedView() bool {
	return m.viewMode == "expanded"
}

func (m *App) isMinimalisticView() bool {
	return m.viewMode == "minimalistic"
}

func (m *App) isEnhancedView() bool {
	return m.viewMode == "enhanced"
}

type innerChainSummary struct {
	thoughts      int
	tools         int
	bgDone        int
	totalDuration time.Duration
	active        bool
	activeKind    blockKind
	activePreview string
}

func summarizeInnerChain(blocks []transcriptBlock, live *transcriptBlock, running bool) innerChainSummary {
	var s innerChainSummary
	for i := range blocks {
		b := &blocks[i]
		switch b.kind {
		case blockThinking:
			s.thoughts++
			s.totalDuration += b.duration
		case blockToolCall:
			s.tools++
			s.totalDuration += b.duration
		case blockBgDone:
			s.bgDone++
			s.totalDuration += b.duration
		}
	}
	if live != nil && isInnerChainBlock(live.kind) {
		s.active = true
		s.activeKind = live.kind
		switch live.kind {
		case blockThinking:
			s.thoughts++
			s.activePreview = bgjob.OneLineCommand(live.text)
		case blockToolCall:
			s.tools++
			s.activePreview = bgjob.OneLineCommand(live.command)
		case blockBgDone:
			s.bgDone++
			s.activePreview = bgjob.OneLineCommand(live.command)
		}
		if !live.startedAt.IsZero() {
			s.totalDuration += time.Since(live.startedAt)
		}
	} else if running && (s.thoughts > 0 || s.tools > 0 || s.bgDone > 0) {
		s.active = true
	}
	return s
}

func formatTimes(n int) string {
	if n == 1 {
		return "1 time"
	}
	return fmt.Sprintf("%d times", n)
}

func formatChainCounts(s innerChainSummary) string {
	var parts []string
	if s.active {
		parts = append(parts,
			"Thought "+formatTimes(s.thoughts),
			"Tool call "+formatTimes(s.tools),
		)
		if s.bgDone > 0 {
			parts = append(parts, fmt.Sprintf("Background %d done", s.bgDone))
		}
		return strings.Join(parts, ", ")
	}
	if s.thoughts > 0 {
		parts = append(parts, "Thought "+formatTimes(s.thoughts))
	}
	if s.tools > 0 {
		parts = append(parts, "Tool call "+formatTimes(s.tools))
	}
	if s.bgDone > 0 {
		parts = append(parts, fmt.Sprintf("Background %d done", s.bgDone))
	}
	if len(parts) == 0 {
		return "Thought 0 times, Tool call 0 times"
	}
	return strings.Join(parts, ", ")
}

// renderMinimalisticChain formats an entire inner-chain run (all thinking steps
// and tool calls before a final answer) as a single summary line:
//
//	Finished: ▸ Thought 3 times, Tool call 2 times · 18.4s
//	Live:     ⠋ Thought 2 times, Tool call 1 time · 7.2s, Currently Bash: (go test ./...)
func (m *App) renderMinimalisticChain(s innerChainSummary, cw int, spin string) string {
	counts := formatChainCounts(s)
	durStr := ""
	if s.totalDuration > 0 {
		durStr = " · " + formatThoughtDuration(s.totalDuration)
	}

	if !s.active {
		return indentBlock("▸ " + styleHeaderMeta.Render(counts+durStr))
	}

	basePlain := "⠋ " + counts + durStr
	var line string
	switch s.activeKind {
	case blockToolCall:
		label := ", Currently Bash: ("
		avail := cw - len([]rune(basePlain)) - len([]rune(label)) - 1
		if avail >= 10 && s.activePreview != "" {
			trimmed := truncateRunes(s.activePreview, avail)
			line = spin + " " + styleHeaderMeta.Render(counts+durStr+", ") +
				styleAnswerBody.Render("Currently Bash:") +
				styleHeaderMeta.Render(" ("+trimmed+")")
		} else {
			line = spin + " " + styleHeaderMeta.Render(counts+durStr+", ") +
				styleAnswerBody.Render("Currently Bash...")
		}
	case blockThinking:
		label := ", Currently Thinking: ("
		avail := cw - len([]rune(basePlain)) - len([]rune(label)) - 1
		if avail >= 10 && s.activePreview != "" {
			trimmed := truncateRunes(s.activePreview, avail)
			line = spin + " " + styleHeaderMeta.Render(counts+durStr+", Currently Thinking: ("+trimmed+")")
		} else {
			line = spin + " " + styleHeaderMeta.Render(counts+durStr+", Currently Thinking...")
		}
	case blockEnhancedSummary:
		line = spin + " " + styleHeaderMeta.Render(counts+durStr+", Summarizing...")
	default:
		line = spin + " " + styleHeaderMeta.Render(counts+durStr)
	}
	return indentBlock(line)
}

func (m *App) renderEnhancedSummary(b *transcriptBlock, cw int) string {
	text := bgjob.OneLineCommand(b.text)
	avail := cw - 2 // "✦ "
	if avail < 12 {
		avail = 12
	}
	trimmed := truncateRunes(text, avail)
	return styleEnhancedStar.Render("✦") + " " + styleAnswerBody.Render(trimmed)
}

// indentBlock strips invisible trailing spaces (including ANSI-wrapped padding from
// Glamour or Lipgloss) and prefixes each non-empty line with a single leading space
// without right-padding shorter lines into a rectangular space block.
func indentBlock(s string) string {
	trimmed := termui.TrimLinesRightSpacesANSI(s)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	for i, ln := range lines {
		if ln != "" {
			lines[i] = " " + ln
		}
	}
	return strings.Join(lines, "\n")
}

// renderBlock formats a single transcriptBlock for either live preview or permanent scrollback commit.
func (m *App) renderBlock(b *transcriptBlock, showTurnDivider bool) string {
	cw := m.contentWidth()
	spin := m.spinnerView()

	switch b.kind {
	case blockUser:
		wrapped := styleUserText.Width(cw - 2).Render(b.text)
		line := indentBlock(lipgloss.JoinHorizontal(lipgloss.Top, styleUserPrefix.Render("❯ "), wrapped))
		if showTurnDivider {
			divWidth := cw * 30 / 100
			if divWidth < 1 {
				divWidth = 1
			}
			divider := indentBlock(styleTurnDivider.Render(strings.Repeat("─", divWidth)))
			return divider + "\n" + line
		}
		return line

	case blockThinking:
		if !m.isExpandedView() {
			return indentBlock(m.renderCompactThinking(b, cw, spin))
		}
		label := "Thinking ..."
		if b.iteration > 1 {
			label = "Thinking again ..."
		}
		if !b.active {
			label = "Thought"
			if b.iteration > 1 {
				label = "Thought again"
			}
		}
		header := styleThinkingHeader.Render(label)
		if b.active {
			header = spin + " " + header
		}
		bodyText := strings.TrimSpace(b.text)
		if bodyText == "" {
			return indentBlock(header)
		}
		body := styleThinkingBody.Width(cw - 2).Render(bodyText)
		return indentBlock(header + "\n" + body)

	case blockToolCall:
		if !m.isExpandedView() {
			return indentBlock(m.renderCompactToolCall(b, cw, spin))
		}
		var status string
		if b.background {
			if b.active {
				status = spin + " " + styleToolHeader.Render("Tool call · "+b.toolName+" (background)")
			} else if b.exitCode == 0 {
				label := "started in background"
				if b.jobID != "" {
					label = fmt.Sprintf("started %s in background", b.jobID)
				}
				status = styleToolHeader.Render("Tool call · "+b.toolName) + " " + styleToolOK.Render("⟳ "+label)
			} else {
				status = styleToolHeader.Render("Tool call · "+b.toolName) + " " + styleToolFail.Render(fmt.Sprintf("✗ exit %d", b.exitCode))
			}
			cmdLine := styleToolCommand.Width(cw - 2).Render("$ " + b.command)
			if !b.active && b.exitCode != 0 && strings.TrimSpace(b.output) != "" {
				outBox := styleToolOutput.Width(cw - 2).Render(truncateLines(strings.TrimRight(b.output, "\n"), maxDisplayToolLines))
				return indentBlock(strings.Join([]string{status, cmdLine, outBox}, "\n"))
			}
			return indentBlock(status + "\n" + cmdLine)
		}

		if b.active {
			status = spin + " " + styleToolHeader.Render("Tool call · "+b.toolName)
		} else if b.timedOut {
			status = styleToolHeader.Render("Tool call · "+b.toolName) + " " +
				styleToolFail.Render(fmt.Sprintf("✗ timed out (%s)", b.duration.Round(time.Millisecond)))
		} else if b.exitCode == 0 {
			status = styleToolHeader.Render("Tool call · "+b.toolName) + " " +
				styleToolOK.Render(fmt.Sprintf("✓ exit 0 (%s)", b.duration.Round(time.Millisecond)))
		} else {
			status = styleToolHeader.Render("Tool call · "+b.toolName) + " " +
				styleToolFail.Render(fmt.Sprintf("✗ exit %d (%s)", b.exitCode, b.duration.Round(time.Millisecond)))
		}

		cmdLine := styleToolCommand.Width(cw - 2).Render("$ " + b.command)
		parts := []string{status, cmdLine}
		if !b.active {
			outText := truncateLines(strings.TrimRight(b.output, "\n"), maxDisplayToolLines)
			if outText == "" {
				outText = "(no output)"
			}
			outBox := styleToolOutput.Width(cw - 2).Render(outText)
			parts = append(parts, outBox)
		}
		return indentBlock(strings.Join(parts, "\n"))

	case blockBgDone:
		if !m.isExpandedView() {
			return indentBlock(m.renderCompactBgDone(b, cw))
		}
		var status string
		title := "Background · " + b.jobID
		if b.exitCode == 0 {
			status = styleToolHeader.Render(title) + " " +
				styleToolOK.Render(fmt.Sprintf("✓ exit 0 (%s)", b.duration.Round(time.Millisecond)))
		} else {
			status = styleToolHeader.Render(title) + " " +
				styleToolFail.Render(fmt.Sprintf("✗ exit %d (%s)", b.exitCode, b.duration.Round(time.Millisecond)))
		}
		cmdLine := styleToolCommand.Width(cw - 2).Render("$ " + bgjob.OneLineCommand(b.command))
		outText := truncateLines(strings.TrimRight(b.output, "\n"), maxDisplayToolLines)
		if outText == "" {
			outText = "(no output)"
		}
		outBox := styleToolOutput.Width(cw - 2).Render(outText)
		return indentBlock(strings.Join([]string{status, cmdLine, outBox}, "\n"))

	case blockEnhancedSummary:
		return indentBlock(m.renderEnhancedSummary(b, cw))

	case blockAnswer:
		header := styleAnswerHeader.Render("ℯuler")
		if b.active {
			header = spin + " " + header
		}
		body := m.renderAnswerMarkdown(b, cw)
		if body == "" {
			return indentBlock(header)
		}
		return indentBlock(header + "\n" + body)

	case blockError:
		return indentBlock(styleErrorBlock.Width(cw).Render("Error: " + b.text))

	case blockSystem:
		return indentBlock(styleSystemNotice.Width(cw).Render("• " + b.text))

	case blockCompacted:
		return indentBlock(styleTurnDivider.Render("-------- compacted -------"))
	}

	return ""
}

// renderCompactThinking formats a thinking step as a single trimmed line with a colorless ○:
//
//	○ Thought for 16.2s (Hardcoding the threshold at a fixed value...)
func (m *App) renderCompactThinking(b *transcriptBlock, cw int, spin string) string {
	preview := bgjob.OneLineCommand(b.text)

	if b.active {
		prefixPlain := "⠋ Thinking"
		dur := time.Duration(0)
		if !b.startedAt.IsZero() {
			dur = time.Since(b.startedAt)
		}
		if dur >= 100*time.Millisecond {
			prefixPlain += " " + formatThoughtDuration(dur)
		}
		if preview == "" {
			return spin + " " + styleHeaderMeta.Render(strings.TrimPrefix(prefixPlain, "⠋ ")+"...")
		}
		avail := cw - len([]rune(prefixPlain)) - 4
		if avail < 12 {
			avail = 12
		}
		trimmed := truncateRunes(preview, avail)
		return spin + " " + styleHeaderMeta.Render(strings.TrimPrefix(prefixPlain, "⠋ ")+" ("+trimmed+")")
	}

	// Colorless circle ○ as requested.
	prefixPlain := "○ Thought"
	if b.duration > 0 {
		prefixPlain = "○ Thought for " + formatThoughtDuration(b.duration)
	}
	if preview == "" {
		return "○ " + styleHeaderMeta.Render(strings.TrimPrefix(prefixPlain, "○ "))
	}
	avail := cw - len([]rune(prefixPlain)) - 3
	if avail < 12 {
		avail = 12
	}
	trimmed := truncateRunes(preview, avail)
	return "○ " + styleHeaderMeta.Render(strings.TrimPrefix(prefixPlain, "○ ")+" ("+trimmed+")")
}

// renderCompactToolCall formats a Bash tool call as a single trimmed line with a
// green ● (success) or red ● (error/timeout):
//
//	● Bash (go test ./...)
func (m *App) renderCompactToolCall(b *transcriptBlock, cw int, spin string) string {
	cmd := bgjob.OneLineCommand(b.command)
	suffix := ""
	if b.background && b.jobID != "" {
		suffix = " [" + b.jobID + "]"
	}

	if b.active {
		prefixPlain := "⠋ Bash ("
		avail := cw - len([]rune(prefixPlain)) - len([]rune(suffix)) - 1
		if avail < 12 {
			avail = 12
		}
		trimmed := truncateRunes(cmd, avail)
		return spin + " " + styleAnswerBody.Render("Bash") + styleHeaderMeta.Render(" ("+trimmed+")"+suffix)
	}

	dot := styleToolOK.Render("●")
	if b.exitCode != 0 || b.timedOut {
		dot = styleToolFail.Render("●")
	}

	prefixPlain := "● Bash ("
	avail := cw - len([]rune(prefixPlain)) - len([]rune(suffix)) - 1
	if avail < 12 {
		avail = 12
	}
	trimmed := truncateRunes(cmd, avail)
	return dot + " " + styleAnswerBody.Render("Bash") + styleHeaderMeta.Render(" ("+trimmed+")"+suffix)
}

func (m *App) renderCompactBgDone(b *transcriptBlock, cw int) string {
	dot := styleToolOK.Render("●")
	if b.exitCode != 0 {
		dot = styleToolFail.Render("●")
	}
	label := "Background " + b.jobID
	cmd := bgjob.OneLineCommand(b.command)
	prefixPlain := "● " + label + " ("
	avail := cw - len([]rune(prefixPlain)) - 1
	if avail < 12 {
		avail = 12
	}
	trimmed := truncateRunes(cmd, avail)
	return dot + " " + styleAnswerBody.Render(label) + styleHeaderMeta.Render(" ("+trimmed+")")
}

func formatThoughtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := d.Seconds()
	if secs < 60 {
		return fmt.Sprintf("%.1fs", secs)
	}
	mins := int(secs) / 60
	rem := secs - float64(mins*60)
	return fmt.Sprintf("%dm%.1fs", mins, rem)
}

func (m *App) renderAnswerMarkdown(b *transcriptBlock, width int) string {
	if strings.TrimSpace(b.text) == "" {
		return ""
	}
	if b.renderedWidth == width && b.renderedLen == len(b.text) && b.renderedActive == b.active && b.rendered != "" {
		return b.rendered
	}
	if b.active && b.renderedWidth == width && b.rendered != "" &&
		time.Since(b.lastRender) < streamMarkdownThrottle && !strings.HasSuffix(b.text, "\n") {
		return b.rendered
	}
	if m.md == nil {
		m.md = newMarkdownRenderer()
	}
	out := m.md.Render(b.text, width, b.active)
	b.rendered = out
	b.renderedLen = len(b.text)
	b.renderedWidth = width
	b.renderedActive = b.active
	b.lastRender = time.Now()
	return out
}

func formatContextWindow(tokens int) string {
	if tokens >= 1000000 {
		return fmt.Sprintf("%dM ctx", tokens/1000000)
	}
	if tokens >= 1000 {
		return fmt.Sprintf("%dK ctx", tokens/1000)
	}
	return fmt.Sprintf("%d ctx", tokens)
}

func truncateLines(s string, maxLines int) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	remaining := len(lines) - maxLines
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... (%d more lines)", remaining)
}

const maxVisibleBgJobs = 5

// renderBackgroundJobsBar renders running background bash commands as 1 trimmed line
// per job directly below the prompt's bottom bar, closed by a single horizontal bar (─)
// before the footer:  | ❯ input ... | bg-1 \n bg-2 | footer
func (m *App) renderBackgroundJobsBar(closingBar string) string {
	if m.bgMgr == nil {
		return ""
	}
	running := m.bgMgr.Running()
	if len(running) == 0 {
		return ""
	}

	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	spin := m.spinnerView()
	now := time.Now()

	shown := running
	extra := 0
	if len(running) > maxVisibleBgJobs {
		shown = running[:maxVisibleBgJobs]
		extra = len(running) - maxVisibleBgJobs
	}

	lines := make([]string, 0, len(shown)+2)
	for _, job := range shown {
		elapsed := formatElapsedShort(now.Sub(job.StartedAt))
		prefixPlain := fmt.Sprintf(" %s %s · %s · ", "⠋", job.ID, elapsed)
		maxCmdCols := m.width - len([]rune(prefixPlain)) - 1
		if maxCmdCols < 8 {
			maxCmdCols = 8
		}
		cmdTrimmed := truncateRunes(bgjob.OneLineCommand(job.Command), maxCmdCols)
		row := " " + spin + " " + styleBgJobID.Render(job.ID) +
			styleHeaderMeta.Render(" · "+elapsed+" · ") +
			styleAnswerBody.Render(cmdTrimmed)
		lines = append(lines, rowStyle.Render(row))
	}
	if extra > 0 {
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render(fmt.Sprintf("... (+%d more background jobs)", extra))))
	}
	lines = append(lines, closingBar)

	return strings.Join(lines, "\n")
}

func formatElapsedShort(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int(d.Seconds())
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	if mins < 60 {
		return fmt.Sprintf("%dm%ds", mins, secs%60)
	}
	return fmt.Sprintf("%dh%dm", mins/60, mins%60)
}

package ultra

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"

	"euler/internal/termui"
	"euler/internal/theme"
)

const (
	tuiMaxToolLines = 24
	tuiMaxPeerLines = 16
)

var tuiSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

var tuiWordmarkRows = []string{
	" ████████  ██    ██  ██        ████████  ███████▄",
	" ██        ██    ██  ██        ██        ██    ██",
	" ██████    ██    ██  ██        ██████    ███████▀",
	" ██        ██    ██  ██        ██        ██   ██▄",
	" ████████  ▀██████▀  ████████  ████████  ██    ██",
}

type tuiStyles struct {
	theme theme.Theme

	colorUser     lipgloss.TerminalColor
	colorAccent   lipgloss.TerminalColor
	colorBarFocus lipgloss.TerminalColor
	colorBarDim   lipgloss.TerminalColor
	colorMuted    lipgloss.TerminalColor
	colorSubtle   lipgloss.TerminalColor
	colorTool     lipgloss.TerminalColor
	colorSuccess  lipgloss.TerminalColor
	colorAnswer   lipgloss.TerminalColor
	colorAnswerHd lipgloss.TerminalColor
	colorError    lipgloss.TerminalColor

	headerTitle    lipgloss.Style
	headerMeta     lipgloss.Style
	barActive      lipgloss.Style
	barInactive    lipgloss.Style
	turnDivider    lipgloss.Style
	userPrefix     lipgloss.Style
	userText       lipgloss.Style
	statusLine     lipgloss.Style
	toolHeader     lipgloss.Style
	toolOutput     lipgloss.Style
	peerHeader     lipgloss.Style
	peerBody       lipgloss.Style
	answerHeader   lipgloss.Style
	answerBody     lipgloss.Style
	errorBlock     lipgloss.Style
	noticeBlock    lipgloss.Style
	footer         lipgloss.Style
	spinner        lipgloss.Style
	pickerSelected lipgloss.Style
	attachedBadge  lipgloss.Style
	warnBadge      lipgloss.Style
	okBadge        lipgloss.Style
	failBadge      lipgloss.Style
	placeholder    lipgloss.Style
	wordmarkRows   []lipgloss.Style
}

func newTUIStyles() tuiStyles {
	_, us := tuiLoadUserSettings()
	return newTUIStylesFromTheme(tuiLoadActiveTheme(us.Theme))
}

func newTUIStylesFromTheme(t theme.Theme) tuiStyles {
	t = theme.MergeWithDefault(t)
	mode := theme.NormalizeMode(t.Mode)

	s := tuiStyles{
		theme:         t,
		colorUser:     t.User.TerminalColor(mode),
		colorAccent:   t.Accent.TerminalColor(mode),
		colorBarFocus: t.BarActive.TerminalColor(mode),
		colorBarDim:   t.BarInactive.TerminalColor(mode),
		colorMuted:    t.Muted.TerminalColor(mode),
		colorSubtle:   t.Subtle.TerminalColor(mode),
		colorTool:     t.Tool.TerminalColor(mode),
		colorSuccess:  t.Success.TerminalColor(mode),
		colorAnswer:   t.Answer.TerminalColor(mode),
		colorAnswerHd: t.AnswerHeader.TerminalColor(mode),
		colorError:    t.Error.TerminalColor(mode),
	}

	s.headerTitle = lipgloss.NewStyle().Bold(true).Foreground(s.colorAccent)
	s.headerMeta = lipgloss.NewStyle().Foreground(s.colorMuted)
	s.barActive = lipgloss.NewStyle().Foreground(s.colorBarFocus)
	s.barInactive = lipgloss.NewStyle().Foreground(s.colorBarDim)
	s.turnDivider = lipgloss.NewStyle().Foreground(s.colorBarDim)
	s.userPrefix = lipgloss.NewStyle().Bold(true).Foreground(s.colorAccent)
	s.userText = lipgloss.NewStyle().Foreground(s.colorUser)
	s.statusLine = lipgloss.NewStyle().Foreground(s.colorMuted)
	s.toolHeader = lipgloss.NewStyle().Bold(true).Foreground(s.colorTool)
	s.toolOutput = lipgloss.NewStyle().
		Foreground(s.colorMuted).
		Border(lipgloss.Border{Left: "│"}, false, false, false, true).
		BorderForeground(s.colorTool).
		PaddingLeft(1)
	s.peerHeader = lipgloss.NewStyle().Bold(true).Foreground(s.colorAccent)
	s.peerBody = lipgloss.NewStyle().
		Foreground(s.colorMuted).
		Border(lipgloss.Border{Left: "│"}, false, false, false, true).
		BorderForeground(s.colorBarDim).
		PaddingLeft(1)
	s.answerHeader = lipgloss.NewStyle().Bold(true).Underline(true).Foreground(s.colorAnswerHd)
	s.answerBody = lipgloss.NewStyle().Foreground(s.colorAnswer)
	s.errorBlock = lipgloss.NewStyle().Bold(true).Foreground(s.colorError)
	s.noticeBlock = lipgloss.NewStyle().Italic(true).Foreground(s.colorMuted)
	s.footer = lipgloss.NewStyle().Foreground(s.colorMuted)
	s.spinner = lipgloss.NewStyle().Foreground(s.colorAccent)
	s.pickerSelected = lipgloss.NewStyle().Bold(true).Foreground(s.colorAccent)
	s.attachedBadge = lipgloss.NewStyle().Foreground(s.colorSuccess)
	s.warnBadge = lipgloss.NewStyle().Bold(true).Foreground(s.colorTool)
	s.okBadge = lipgloss.NewStyle().Foreground(s.colorSuccess)
	s.failBadge = lipgloss.NewStyle().Foreground(s.colorError)
	s.placeholder = lipgloss.NewStyle().Foreground(s.colorSubtle)

	s.wordmarkRows = make([]lipgloss.Style, len(t.Wordmark))
	for i, c := range t.Wordmark {
		s.wordmarkRows[i] = lipgloss.NewStyle().Foreground(c.TerminalColor(mode))
	}
	return s
}

// tuiMarkdown wraps glamour with Euler's compact chat stylesheet, cached per wrap width.
type tuiMarkdown struct {
	dark          bool
	theme         theme.Theme
	width         int
	renderer      *glamour.TermRenderer
	liveCacheText string
	liveCacheW    int
	liveCacheOut  string
}

func newTUIMarkdown(t theme.Theme) *tuiMarkdown {
	return &tuiMarkdown{
		dark:  lipgloss.HasDarkBackground(),
		theme: theme.MergeWithDefault(t),
	}
}

func (r *tuiMarkdown) styleConfig() ansi.StyleConfig {
	t := theme.MergeWithDefault(r.theme)
	mode := theme.NormalizeMode(t.Mode)
	useDark := r.dark
	if mode == "dark" {
		useDark = true
	} else if mode == "light" {
		useDark = false
	}

	var cfg ansi.StyleConfig
	if useDark {
		cfg = styles.DarkStyleConfig
	} else {
		cfg = styles.LightStyleConfig
	}

	codeColor := t.InlineCode.ResolveHex(mode, useDark)
	zero := uint(0)
	truth := true
	cfg.Document.Margin = &zero
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""
	cfg.CodeBlock.Margin = &zero
	cfg.Code.Color = &codeColor
	cfg.Code.BackgroundColor = nil
	cfg.Code.Prefix = ""
	cfg.Code.Suffix = ""
	cfg.H1.Prefix = ""
	cfg.H1.Suffix = ""
	cfg.H1.BackgroundColor = nil
	cfg.H1.Bold = &truth
	cfg.H1.Underline = &truth
	cfg.H2.Prefix = ""
	cfg.H3.Prefix = ""
	cfg.H4.Prefix = ""
	cfg.H5.Prefix = ""
	cfg.H6.Prefix = ""
	return cfg
}

func (r *tuiMarkdown) render(md string, width int, fallback lipgloss.Style) string {
	trimmed := strings.TrimLeft(md, "\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	if width < 20 {
		if width < 10 {
			width = 10
		}
		return termui.TrimLinesRightSpacesANSI(fallback.Width(width).Render(trimmed))
	}
	if r.renderer == nil || r.width != width {
		tr, err := glamour.NewTermRenderer(
			glamour.WithStyles(r.styleConfig()),
			glamour.WithWordWrap(width),
			glamour.WithTableWrap(true),
			glamour.WithInlineTableLinks(true),
			glamour.WithPreservedNewLines(),
		)
		if err != nil {
			return termui.TrimLinesRightSpacesANSI(fallback.Width(width).Render(trimmed))
		}
		r.renderer = tr
		r.width = width
	}
	out, err := r.renderer.Render(trimmed)
	if err != nil {
		return termui.TrimLinesRightSpacesANSI(fallback.Width(width).Render(trimmed))
	}
	return termui.TrimLinesRightSpacesANSI(strings.Trim(out, "\n"))
}

// renderStreaming renders live streaming Markdown via Glamour (auto-closing any
// unclosed code fences so code blocks highlight smoothly mid-stream) with a
// 1-entry cache so tick re-renders don't re-run Glamour when text hasn't changed.
func (r *tuiMarkdown) renderStreaming(md string, width int, fallback lipgloss.Style) string {
	if r.liveCacheText == md && r.liveCacheW == width && r.liveCacheOut != "" {
		return r.liveCacheOut
	}
	out := r.render(tuiCloseOpenFences(md), width, fallback)
	r.liveCacheText = md
	r.liveCacheW = width
	r.liveCacheOut = out
	return out
}

func tuiCloseOpenFences(md string) string {
	var openMarker string
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if openMarker == "" {
			if strings.HasPrefix(trimmed, "```") {
				openMarker = "```"
			} else if strings.HasPrefix(trimmed, "~~~") {
				openMarker = "~~~"
			}
		} else if strings.HasPrefix(trimmed, openMarker) {
			openMarker = ""
		}
	}
	if openMarker == "" {
		return md
	}
	if strings.HasSuffix(md, "\n") {
		return md + openMarker
	}
	return md + "\n" + openMarker
}

func tuiIndentBlock(s string) string {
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

func tuiIndentLines(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}

func tuiOneLine(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

func tuiTruncateCols(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	if runewidth.StringWidth(s) <= maxCols {
		return s
	}
	if maxCols == 1 {
		return "…"
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		rw := runewidth.RuneWidth(r)
		if used+rw > maxCols-1 {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	b.WriteRune('…')
	return b.String()
}

func tuiTruncateLines(s string, maxLines int) string {
	if s == "" || maxLines <= 0 {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	rem := len(lines) - maxLines
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... (%d more lines)", rem)
}

func tuiShortProject(project string) string {
	project = strings.TrimSpace(project)
	if project == "" {
		return ""
	}
	if strings.ContainsRune(project, filepath.Separator) {
		base := filepath.Base(project)
		if base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return project
}

func tuiAgentLabel(a Agent) string {
	if a.ID == Leader || a.Role == Leader {
		return Leader
	}
	if strings.TrimSpace(a.Name) != "" {
		return strings.TrimSpace(a.Name)
	}
	return a.ID
}

func tuiAgentSpeaker(a Agent) string {
	if a.ID == Leader || a.Role == Leader {
		return "ℯuler · leader"
	}
	lbl := tuiAgentLabel(a)
	if a.Role != "" {
		return fmt.Sprintf("%s · %s", lbl, a.Role)
	}
	return lbl
}

func (m *ultraTUI) renderStartupHeader(a Agent, task *Task) string {
	cw := m.contentWidth()

	if a.ID == Leader {
		var header string
		if m.width >= 52 {
			styled := make([]string, len(tuiWordmarkRows))
			for i, row := range tuiWordmarkRows {
				styled[i] = m.styles.wordmarkRows[i%len(m.styles.wordmarkRows)].Render(row)
			}
			header = strings.Join(styled, "\n")
		} else {
			header = " " + m.styles.headerTitle.Render("EULER ULTRA")
		}

		metaParts := []string{"ultra"}
		if a.Model != "" {
			metaParts = append(metaParts, a.Model)
		}
		if proj := m.effectiveProject(a); proj != "" {
			metaParts = append(metaParts, "project: "+tuiShortProject(proj))
		}
		if ctxFiles := m.discoverActiveProjectContext(a); len(ctxFiles) == 1 {
			metaParts = append(metaParts, filepath.Base(ctxFiles[0].Path))
		} else if len(ctxFiles) > 1 {
			metaParts = append(metaParts, fmt.Sprintf("%d context files", len(ctxFiles)))
		}
		if skList := m.discoverActiveSkills(a); len(skList) == 1 {
			metaParts = append(metaParts, "1 skill")
		} else if len(skList) > 1 {
			metaParts = append(metaParts, fmt.Sprintf("%d skills", len(skList)))
		}
		if a.Status != "" {
			metaParts = append(metaParts, "status: "+a.Status)
		}
		metaLine := tuiIndentBlock(m.styles.headerMeta.Width(cw).Render(strings.Join(metaParts, "  ·  ")))
		hintLine := tuiIndentBlock(m.styles.headerMeta.Width(cw).Render("Type a prompt below (/agent-view, /skills, /model, /views, /pause, /questions, /help, /quit · Esc pauses)."))
		bannerLines := []string{header, "", metaLine, hintLine}
		clientVer := BuildFingerprint()
		if m.snap.DaemonVersion != "" && clientVer != "" && m.snap.DaemonVersion != clientVer {
			warn := fmt.Sprintf("⚠ Daemon is running an older build (%s, pid %d vs client %s) — run 'euler ultra restart' to update.", m.snap.DaemonVersion, m.snap.DaemonPID, clientVer)
			bannerLines = append(bannerLines, tuiIndentBlock(m.styles.warnBadge.Width(cw).Render(warn)))
		}
		return strings.Join(bannerLines, "\n")
	}

	title := tuiAgentLabel(a)
	if a.Name != "" && a.ID != "" && a.Name != a.ID {
		title += " (" + a.ID + ")"
	}
	meta := []string{a.Role}
	if a.Status != "" {
		meta = append(meta, a.Status)
	}
	if a.Host != "" {
		meta = append(meta, "host:"+a.Host)
	}
	if proj := m.effectiveProject(a); proj != "" {
		meta = append(meta, tuiShortProject(proj))
	}
	lines := []string{
		tuiIndentBlock(m.styles.headerTitle.Render("Attached · "+title) + "  " + m.styles.headerMeta.Render(strings.Join(meta, " · "))),
	}
	if task != nil && strings.TrimSpace(task.Title) != "" {
		tline := "Task: " + strings.TrimSpace(task.Title)
		if task.ReadOnly {
			tline += " [READONLY]"
		}
		lines = append(lines, tuiIndentBlock(m.styles.headerMeta.Width(cw).Render(tline)))
	} else if strings.TrimSpace(a.Summary) != "" {
		lines = append(lines, tuiIndentBlock(m.styles.headerMeta.Width(cw).Render(strings.TrimSpace(a.Summary))))
	}
	lines = append(lines, tuiIndentBlock(m.styles.headerMeta.Width(cw).Render("Input directs to "+tuiAgentLabel(a)+" · /agent-view to switch or return to leader.")))
	return strings.Join(lines, "\n")
}

func (m *ultraTUI) renderTranscriptLine(a Agent, ln Line, showTurnDivider bool) string {
	cw := m.contentWidth()
	text := strings.TrimRight(ln.Text, "\n")

	switch ln.Kind {
	case "user":
		textWidth := cw - 2
		if textWidth < 10 {
			textWidth = 10
		}
		wrapped := m.styles.userText.Width(textWidth).Render(text)
		line := tuiIndentBlock(lipgloss.JoinHorizontal(lipgloss.Top, m.styles.userPrefix.Render("❯ "), wrapped))
		if showTurnDivider {
			divW := cw * 30 / 100
			if divW < 3 {
				divW = 3
			}
			divider := tuiIndentBlock(m.styles.turnDivider.Render(strings.Repeat("─", divW)))
			return divider + "\n" + line
		}
		return line

	case "assistant":
		hdr := m.styles.answerHeader.Render(tuiAgentSpeaker(a))
		body := m.md.render(text, cw, m.styles.answerBody)
		if body == "" {
			return tuiIndentBlock(hdr)
		}
		return tuiIndentBlock(hdr + "\n" + body)

	case "thinking":
		trimmed := strings.TrimSpace(text)
		if trimmed == "" {
			return ""
		}
		parts := strings.SplitN(text, "\n", 2)
		durLabel := strings.TrimSpace(parts[0])
		body := trimmed
		if len(parts) == 2 {
			body = strings.TrimSpace(parts[1])
		}
		hdrLabel := "Thought"
		if strings.HasPrefix(durLabel, "for ") {
			hdrLabel = "Thought " + durLabel
		}
		if m.effectiveViewMode(a) != "expanded" {
			one := tuiOneLine(body)
			avail := cw - len(hdrLabel) - 5
			if avail < 10 {
				avail = 10
			}
			line := hdrLabel
			if one != "" {
				line += " (" + tuiTruncateCols(one, avail) + ")"
			}
			return tuiIndentBlock("○ " + m.styles.statusLine.Render(line))
		}
		outW := cw - 2
		if outW < 10 {
			outW = 10
		}
		renderedBody := m.styles.statusLine.Width(outW).Render(tuiTruncateLines(body, tuiMaxToolLines))
		return tuiIndentBlock(m.styles.headerMeta.Render("○ "+hdrLabel) + "\n" + renderedBody)

	case "status":
		one := tuiOneLine(text)
		if one == "" {
			return ""
		}
		avail := cw - 2
		if avail < 10 {
			avail = 10
		}
		return tuiIndentBlock("○ " + m.styles.statusLine.Render(tuiTruncateCols(one, avail)))

	case "tool":
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || m.shouldHideDelegationPlumbing(a, ln.Kind, trimmed) {
			return ""
		}
		parts := strings.SplitN(trimmed, "\n", 2)
		head := tuiOneLine(parts[0])
		avail := cw - 9
		if avail < 10 {
			avail = 10
		}
		hdr := m.styles.toolHeader.Render("● tool") + m.styles.headerMeta.Render(" · "+tuiTruncateCols(head, avail))
		if m.effectiveViewMode(a) != "expanded" || len(parts) == 1 || strings.TrimSpace(parts[1]) == "" {
			return tuiIndentBlock(hdr)
		}
		outW := cw - 2
		if outW < 10 {
			outW = 10
		}
		body := m.styles.toolOutput.Width(outW).Render(tuiTruncateLines(strings.TrimRight(parts[1], "\n"), tuiMaxToolLines))
		return tuiIndentBlock(hdr + "\n" + body)

	case "peer":
		trimmed := strings.TrimSpace(text)
		if trimmed == "" || m.shouldHideDelegationPlumbing(a, ln.Kind, trimmed) {
			return ""
		}
		outgoing := strings.HasPrefix(trimmed, "-> ")
		avail := cw - 9
		if avail < 10 {
			avail = 10
		}
		outW := cw - 2
		if outW < 10 {
			outW = 10
		}

		if outgoing {
			parts := strings.SplitN(trimmed, "\n", 2)
			head := tuiOneLine(parts[0])
			hdr := m.styles.peerHeader.Render("⇄ peer") + m.styles.headerMeta.Render(" · "+tuiTruncateCols(head, avail))
			if m.effectiveViewMode(a) != "expanded" || len(parts) == 1 || strings.TrimSpace(parts[1]) == "" {
				return tuiIndentBlock(hdr)
			}
			body := m.styles.peerBody.Width(outW).Render(tuiTruncateLines(strings.TrimRight(parts[1], "\n"), tuiMaxToolLines))
			return tuiIndentBlock(hdr + "\n" + body)
		}

		// Incoming peer message (delegation, steer, peer request, handoff, bg_done):
		// keep short single-line notices compact on the header line; for multiline
		// or longer messages, split "sender (kind): body" so header and full readable
		// body show clearly across minimalistic, default, and expanded views.
		// Incoming handoff messages collapse to a single `⇄ peer` line by default
		// unless `/settings handoff-visible true` is enabled.
		head := ""
		bodyText := ""
		firstNL := strings.IndexByte(trimmed, '\n')
		firstLine := trimmed
		if firstNL >= 0 {
			firstLine = trimmed[:firstNL]
		}
		if colonIdx := strings.Index(firstLine, ": "); colonIdx > 0 {
			head = tuiOneLine(firstLine[:colonIdx])
			bodyText = strings.TrimSpace(trimmed[colonIdx+2:])
		} else {
			parts := strings.SplitN(trimmed, "\n", 2)
			head = tuiOneLine(parts[0])
			if len(parts) == 2 {
				bodyText = strings.TrimSpace(parts[1])
			}
		}

		isHandoff := tuiIsIncomingHandoffHeader(head)
		displayHead := m.formatIncomingPeerHeader(head)
		if isHandoff && !m.userSettings.HandoffVisible {
			hdr := m.styles.peerHeader.Render("⇄ peer") + m.styles.headerMeta.Render(" · "+tuiTruncateCols(displayHead, avail))
			return tuiIndentBlock(hdr)
		}

		if !strings.Contains(trimmed, "\n") && runewidth.StringWidth(trimmed) <= avail {
			hdr := m.styles.peerHeader.Render("⇄ peer") + m.styles.headerMeta.Render(" · "+tuiTruncateCols(trimmed, avail))
			return tuiIndentBlock(hdr)
		}

		hdr := m.styles.peerHeader.Render("⇄ peer") + m.styles.headerMeta.Render(" · "+tuiTruncateCols(displayHead, avail))
		block := hdr
		if bodyText != "" {
			maxLines := tuiMaxPeerLines
			if m.effectiveViewMode(a) == "expanded" {
				maxLines = tuiMaxToolLines
			}
			body := m.styles.peerBody.Width(outW).Render(tuiTruncateLines(strings.TrimRight(bodyText, "\n"), maxLines))
			block = hdr + "\n" + body
		}
		rendered := tuiIndentBlock(block)
		if showTurnDivider {
			divW := cw * 30 / 100
			if divW < 3 {
				divW = 3
			}
			divider := tuiIndentBlock(m.styles.turnDivider.Render(strings.Repeat("─", divW)))
			return divider + "\n" + rendered
		}
		return rendered

	case "error":
		return tuiIndentBlock(m.styles.errorBlock.Width(cw).Render("Error: " + strings.TrimSpace(text)))

	default:
		if strings.TrimSpace(text) == "" {
			return ""
		}
		return tuiIndentBlock(m.styles.noticeBlock.Width(cw).Render("• " + strings.TrimSpace(text)))
	}
}

// shouldHideDelegationPlumbing suppresses internal delegation protocol lines on
// Leader in default view so launching an agent reads as Leader's single natural
// human acknowledgement (while /views expanded still shows all raw plumbing).
func (m *ultraTUI) shouldHideDelegationPlumbing(a Agent, kind, text string) bool {
	if m.effectiveViewMode(a) == "expanded" {
		return false
	}
	if a.ID != Leader && a.Role != Leader {
		return false
	}
	switch kind {
	case "peer":
		return strings.HasPrefix(text, "-> ") && strings.Contains(text, "(delegate")
	case "tool":
		return strings.HasPrefix(text, "delegate:") || strings.HasPrefix(text, "delegate(")
	default:
		return false
	}
}

// tuiIsIncomingHandoffHeader reports whether a parsed incoming peer header
// (e.g. "e0c062a3757e1856 (handoff)" or "Nova (handoff)") represents a handoff.
func tuiIsIncomingHandoffHeader(head string) bool {
	lower := strings.ToLower(strings.TrimSpace(head))
	return strings.HasSuffix(lower, "(handoff)")
}

// formatIncomingPeerHeader resolves raw agent IDs in incoming peer headers
// (e.g. "e0c062a3757e1856 (handoff)") into their friendly agent label ("Nova (handoff)")
// when present in the current snapshot.
func (m *ultraTUI) formatIncomingPeerHeader(head string) string {
	trimmed := strings.TrimSpace(head)
	if trimmed == "" {
		return ""
	}
	if idx := strings.Index(trimmed, " ("); idx > 0 {
		rawID := strings.TrimSpace(trimmed[:idx])
		if ag, ok := m.agentByID(rawID); ok {
			lbl := tuiAgentLabel(ag)
			if lbl != "" && lbl != rawID {
				return lbl + trimmed[idx:]
			}
		}
	}
	return trimmed
}

func (m *ultraTUI) renderNotice(text string) string {
	return tuiIndentBlock(m.styles.noticeBlock.Width(m.contentWidth()).Render("• " + text))
}

func (m *ultraTUI) renderError(text string) string {
	return tuiIndentBlock(m.styles.errorBlock.Width(m.contentWidth()).Render("Error: " + text))
}

// renderTopBar renders Euler's horizontal top bar with an inline label naming the
// active recipient (plus role/status and steering/readonly hints when applicable).
func (m *ultraTUI) renderTopBar(a Agent, focused bool, readonly bool) string {
	barStyle := m.styles.barActive
	if !focused {
		barStyle = m.styles.barInactive
	}
	if m.width <= 0 {
		return ""
	}

	label := tuiAgentLabel(a)
	var meta []string
	if a.ID != Leader && a.Role != "" {
		meta = append(meta, a.Role)
	}
	if a.Status != "" {
		meta = append(meta, a.Status)
	}
	if tuiStatusRunning(a.Status) {
		meta = append(meta, "steer")
	}
	if readonly {
		meta = append(meta, "READONLY")
	}

	plainTag := " to: " + label
	if len(meta) > 0 {
		plainTag += " [" + strings.Join(meta, " · ") + "]"
	}
	plainTag += " "

	maxTag := m.width - 4
	if maxTag < 6 {
		return barStyle.Render(strings.Repeat("─", m.width))
	}
	if runewidth.StringWidth(plainTag) > maxTag {
		plainTag = " " + tuiTruncateCols(strings.TrimSpace(plainTag), maxTag-2) + " "
	}

	tagW := runewidth.StringWidth(plainTag)
	leftFill := 2
	rightFill := m.width - leftFill - tagW
	if rightFill < 0 {
		rightFill = 0
	}

	var styledTag string
	if focused {
		styledTag = m.styles.userPrefix.Render(plainTag)
	} else {
		styledTag = m.styles.headerMeta.Render(plainTag)
	}
	line := barStyle.Render(strings.Repeat("─", leftFill)) + styledTag + barStyle.Render(strings.Repeat("─", rightFill))
	return xansi.Truncate(line, m.width, "")
}

func (m *ultraTUI) renderQuestionAlert() string {
	if len(m.snap.Questions) == 0 {
		return ""
	}
	q := m.snap.Questions[0]
	who := q.AgentID
	if ag, ok := m.agentByID(q.AgentID); ok {
		who = tuiAgentLabel(ag)
	}
	if who == "" {
		who = Leader
	}

	var prefix string
	if len(m.snap.Questions) == 1 {
		prefix = fmt.Sprintf(" ? question %s (%s): ", q.ID, who)
	} else {
		prefix = fmt.Sprintf(" ? %d questions · %s (%s): ", len(m.snap.Questions), q.ID, who)
	}
	suffix := " · /questions · /answer " + q.ID + " <n|text>"
	avail := m.width - runewidth.StringWidth(prefix) - runewidth.StringWidth(suffix) - 1
	var line string
	if avail >= 10 {
		line = m.styles.warnBadge.Render(prefix) +
			m.styles.answerBody.Render(tuiTruncateCols(tuiOneLine(q.Text), avail)) +
			m.styles.headerMeta.Render(suffix)
	} else {
		compact := fmt.Sprintf(" ? %d pending question(s) · /questions · /answer %s <n|text>", len(m.snap.Questions), q.ID)
		line = m.styles.warnBadge.Render(tuiTruncateCols(compact, m.width))
	}
	return xansi.Truncate(line, m.width, "")
}

func (m *ultraTUI) renderBackgroundStatusLines() []string {
	var lines []string
	if m.connErr != "" {
		errLine := " " + m.styles.errorBlock.Render("✗ "+tuiTruncateCols(tuiOneLine(m.connErr), max(m.width-4, 8)))
		lines = append(lines, xansi.Truncate(errLine, m.width, ""))
	}

	// Show compact running/active leases (max 3) in the optional background strip.
	const maxInlineLeases = 3
	shown := 0
	extra := 0
	for _, l := range m.snap.Leases {
		if tuiStatusTerminal(l.Status) {
			continue
		}
		if shown >= maxInlineLeases {
			extra++
			continue
		}
		owner := l.Owner
		if ag, ok := m.agentByID(l.Owner); ok {
			owner = tuiAgentLabel(ag)
		}
		desc := tuiOneLine(l.Job)
		if desc == "" {
			desc = tuiShortProject(l.Path)
		}
		if l.Host != "" {
			desc = l.Host + ":" + desc
		}
		spin := m.spinnerView()
		prefix := " " + spin + " " + m.styles.toolHeader.Render("lease") + m.styles.headerMeta.Render(" · "+owner+" · ")
		rem := m.width - lipgloss.Width(prefix) - 1
		if rem < 8 {
			rem = 8
		}
		row := prefix + m.styles.answerBody.Render(tuiTruncateCols(desc, rem))
		lines = append(lines, xansi.Truncate(row, m.width, ""))
		shown++
	}
	if extra > 0 {
		more := "   " + m.styles.headerMeta.Render(fmt.Sprintf("... (+%d more active leases)", extra))
		lines = append(lines, xansi.Truncate(more, m.width, ""))
	}
	return lines
}

func (m *ultraTUI) renderQuestionsReport() string {
	if len(m.snap.Questions) == 0 {
		return m.renderNotice("No pending questions.")
	}
	cw := m.contentWidth()
	var parts []string
	parts = append(parts, tuiIndentBlock(m.styles.headerTitle.Render(fmt.Sprintf("Pending Questions (%d)", len(m.snap.Questions)))))
	for _, q := range m.snap.Questions {
		who := q.AgentID
		if ag, ok := m.agentByID(q.AgentID); ok {
			who = tuiAgentLabel(ag)
		}
		meta := who
		if q.TaskID != "" {
			if t, ok := m.taskByID(q.TaskID); ok && t.Title != "" {
				meta += " · " + t.Title
			} else {
				meta += " · " + q.TaskID
			}
		}
		header := m.styles.warnBadge.Render("? "+q.ID) + "  " + m.styles.headerMeta.Render(meta)
		body := m.styles.answerBody.Width(cw - 2).Render(strings.TrimSpace(q.Text))
		block := []string{
			tuiIndentBlock(header),
			tuiIndentBlock("  " + strings.ReplaceAll(body, "\n", "\n  ")),
		}
		if len(q.Options) > 0 {
			for i, opt := range q.Options {
				num := fmt.Sprintf("  %d. ", i+1)
				if tuiIsRecommendedOption(opt) {
					block = append(block, tuiIndentBlock(m.styles.okBadge.Render(num+opt)))
				} else {
					block = append(block, tuiIndentBlock(m.styles.answerBody.Render(num+opt)))
				}
			}
			block = append(block, tuiIndentBlock(m.styles.headerMeta.Render(fmt.Sprintf("  Reply: /answer %s <1-%d or free text>", q.ID, len(q.Options)))))
		} else {
			block = append(block, tuiIndentBlock(m.styles.headerMeta.Render(fmt.Sprintf("  Reply: /answer %s <text>", q.ID))))
		}
		parts = append(parts, strings.Join(block, "\n"))
	}
	return strings.Join(parts, "\n\n")
}

func (m *ultraTUI) renderAgentsReport() string {
	agents := m.allAgentsSorted()
	cw := m.contentWidth()
	var lines []string
	lines = append(lines, tuiIndentBlock(m.styles.headerTitle.Render(fmt.Sprintf("Agents (%d)", len(agents)))))
	for _, a := range agents {
		icon := tuiStatusIcon(a.Status, m.spinnerView(), m.styles)
		lbl := tuiAgentLabel(a)
		if a.Name != "" && a.Name != a.ID {
			lbl += " (" + a.ID + ")"
		}
		marker := ""
		if a.ID == m.activeAgent {
			marker = " " + m.styles.attachedBadge.Render("[attached]")
		}
		meta := []string{a.Role, tuiDefaultStatus(a.Status)}
		if a.Host != "" {
			meta = append(meta, "host:"+a.Host)
		}
		if proj := m.effectiveProject(a); proj != "" {
			meta = append(meta, tuiShortProject(proj))
		}
		if a.TaskID != "" {
			if t, ok := m.taskByID(a.TaskID); ok && t.Title != "" {
				meta = append(meta, "task:"+t.Title)
			} else {
				meta = append(meta, "task:"+a.TaskID)
			}
		}
		row := fmt.Sprintf("%s %s%s  %s", icon, m.styles.answerBody.Render(lbl), marker, m.styles.headerMeta.Render(strings.Join(meta, " · ")))
		lines = append(lines, tuiIndentBlock(xansi.Truncate(row, cw, "…")))
		if sum := tuiOneLine(a.Summary); sum != "" {
			lines = append(lines, tuiIndentBlock("  "+m.styles.headerMeta.Render(tuiTruncateCols(sum, max(cw-2, 10)))))
		}
	}
	return strings.Join(lines, "\n")
}

func (m *ultraTUI) renderLeasesReport() string {
	if len(m.snap.Leases) == 0 {
		return m.renderNotice("No active leases.")
	}
	cw := m.contentWidth()
	var lines []string
	lines = append(lines, tuiIndentBlock(m.styles.headerTitle.Render(fmt.Sprintf("Leases (%d)", len(m.snap.Leases)))))
	for _, l := range m.snap.Leases {
		owner := l.Owner
		if ag, ok := m.agentByID(l.Owner); ok {
			owner = tuiAgentLabel(ag) + " (" + l.Owner + ")"
		}
		meta := []string{tuiDefaultStatus(l.Status)}
		if l.Host != "" {
			meta = append(meta, "host:"+l.Host)
		}
		if l.Path != "" {
			meta = append(meta, l.Path)
		}
		if l.PID > 0 {
			meta = append(meta, fmt.Sprintf("pid:%d", l.PID))
		}
		row := m.styles.toolHeader.Render("● "+owner) + "  " + m.styles.headerMeta.Render(strings.Join(meta, " · "))
		lines = append(lines, tuiIndentBlock(xansi.Truncate(row, cw, "…")))
		if job := tuiOneLine(l.Job); job != "" {
			lines = append(lines, tuiIndentBlock("  "+m.styles.answerBody.Render(tuiTruncateCols(job, max(cw-2, 10)))))
		}
	}
	return strings.Join(lines, "\n")
}

func (m *ultraTUI) renderHelpReport() string {
	cw := m.contentWidth()
	lines := []string{
		tuiIndentBlock(m.styles.headerTitle.Render("Euler Ultra Commands")),
	}
	for _, cmd := range tuiSlashCommands {
		lbl := cmd.name
		if cmd.usage != "" {
			lbl += " " + cmd.usage
		}
		row := m.styles.userPrefix.Render(lbl) + "  " + m.styles.headerMeta.Render(cmd.description)
		lines = append(lines, tuiIndentBlock(xansi.Truncate(row, cw, "…")))
	}
	lines = append(lines,
		tuiIndentBlock(m.styles.headerMeta.Width(cw).Render("Tips: Prefix a prompt with READONLY to enforce read-only execution. Typing while an agent is running steers it directly.")),
	)
	return strings.Join(lines, "\n")
}

func tuiIsRecommendedOption(opt string) bool {
	return strings.Contains(strings.ToLower(opt), "recommended")
}

package ultra

import (
	"fmt"
	"math"
	"os"
	"strings"

	"euler/internal/agent"
	"euler/internal/llm"
	"euler/internal/projectctx"
	"euler/internal/settings"
	"euler/internal/skills"
	"euler/internal/termui"
	"euler/internal/theme"
)

func tuiLoadUserSettings() (*settings.Store, settings.Settings) {
	stStore, err := settings.NewStore("")
	if err != nil {
		return nil, settings.Default()
	}
	cur, err := stStore.Load()
	if err != nil {
		return stStore, settings.Default()
	}
	return stStore, cur
}

func tuiLoadActiveTheme(themeName string) theme.Theme {
	dir, err := theme.DefaultDir()
	if err == nil {
		_ = theme.EnsureBuiltinFiles(dir)
		if loaded, lerr := theme.Load(dir, themeName); lerr == nil {
			return theme.MergeWithDefault(loaded)
		}
	}
	return theme.DefaultTheme()
}

func tuiNormalizeUltraViewMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "expanded", "full":
		return "expanded"
	case "minimalistic", "minimal", "min":
		return "minimalistic"
	case "default", "compact", "enhanced":
		return "default"
	default:
		return "default"
	}
}

func tuiFormatFooterModel(modelName string) string {
	m := strings.TrimSpace(modelName)
	if m == "" {
		m = DefaultModel
	}
	prov, slug := llm.SplitModelRef(m)
	if slug == "" {
		return m
	}
	return prov + "/" + slug
}

func tuiIsHighCostEffort(level string) bool {
	l := strings.ToLower(strings.TrimSpace(level))
	return l == "xhigh" || l == "max"
}

func (m *ultraTUI) totalCostUSD() float64 {
	var total float64
	for _, a := range m.snap.Agents {
		if a.CostUSD > 0 {
			total += a.CostUSD
		}
	}
	return total
}

func (m *ultraTUI) applyTheme(t theme.Theme, ctx *termui.Context) {
	m.styles = newTUIStylesFromTheme(t)
	m.md = newTUIMarkdown(m.styles.theme)
	m.refreshInputStyles()
	if ctx != nil {
		m.resetAndRenderActive(ctx)
	}
}

func (m *ultraTUI) refreshInputStyles() {
	applyTo := func(ti *termui.TextInput) {
		ti.PromptStyle = m.styles.userPrefix
		ti.TextStyle = m.styles.userText
		ti.PasteStyle = m.styles.headerMeta
		ti.PlaceholderStyle = m.styles.placeholder
		ti.CursorStyle = m.styles.userPrefix
	}
	applyTo(&m.input)
	for id, draft := range m.drafts {
		applyTo(&draft)
		m.drafts[id] = draft
	}
}

// effectiveViewMode returns the active transcript detail mode for ag.
// Any explicit per-agent selection made via /views takes precedence; otherwise
// Seniors and Juniors default to "minimalistic" (single-line counter summary)
// and Leader uses m.viewMode (defaulting to "default").
func (m *ultraTUI) effectiveViewMode(ag Agent) string {
	if m.agentViews != nil && ag.ID != "" {
		if mode, ok := m.agentViews[ag.ID]; ok && mode != "" {
			return mode
		}
	}
	if ag.ID != "" && ag.ID != Leader && ag.Role != Leader {
		return "minimalistic"
	}
	return m.viewMode
}

func (m *ultraTUI) applyViewModeSelection(mode string, ctx *termui.Context) {
	targetID := m.activeAgent
	if targetID == "" {
		targetID = Leader
	}
	if m.agentViews == nil {
		m.agentViews = make(map[string]string)
	}
	m.agentViews[targetID] = mode
	if targetID == Leader {
		m.viewMode = mode
		if m.settingsStore != nil {
			m.userSettings.ViewMode = mode
			_ = m.settingsStore.Save(m.userSettings)
		}
	}
	if ctx != nil {
		m.resetAndRenderActive(ctx)
		ag := m.activeAgentInfo(targetID)
		ctx.Commit(m.renderNotice(fmt.Sprintf("Switched view (%s) to %s", tuiAgentLabel(ag), mode)) + "\n")
	}
}

func (m *ultraTUI) handleViewsCommand(rest string, ctx *termui.Context) {
	if strings.TrimSpace(rest) == "" {
		m.openViewPicker()
		return
	}
	lower := strings.ToLower(strings.TrimSpace(rest))
	switch lower {
	case "minimalistic", "minimal", "min", "default", "compact", "expanded", "full":
	default:
		if ctx != nil {
			ctx.Commit(m.renderError(fmt.Sprintf("unknown view %q (valid: minimalistic, default, expanded)", rest)) + "\n")
		}
		return
	}
	m.applyViewModeSelection(tuiNormalizeUltraViewMode(lower), ctx)
}

func (m *ultraTUI) handleThemeCommand(rest string, ctx *termui.Context) {
	dir, _ := theme.DefaultDir()
	if dir != "" {
		_ = theme.EnsureBuiltinFiles(dir)
	}
	target := strings.TrimSpace(rest)
	if target == "" {
		m.openThemePicker()
		return
	}
	loaded, err := theme.Load(dir, target)
	if err != nil {
		if ctx != nil {
			ctx.Commit(m.renderError(fmt.Sprintf("load theme %q: %v", target, err)) + "\n")
		}
		return
	}
	if m.settingsStore != nil {
		m.userSettings.Theme = loaded.Name
		_ = m.settingsStore.Save(m.userSettings)
	}
	m.applyTheme(loaded, ctx)
	if ctx != nil {
		ctx.Commit(m.renderNotice("Switched theme to "+loaded.Name) + "\n")
	}
}

func (m *ultraTUI) handleModelCommand(rest string, ctx *termui.Context) {
	fields := strings.Fields(rest)
	ag := m.activeAgentInfo(m.activeAgent)
	if len(fields) == 0 {
		m.openModelPicker()
		return
	}
	modelID := fields[0]
	effort := ""
	if len(fields) >= 2 {
		effort = strings.ToLower(strings.TrimSpace(fields[1]))
	} else if idx := strings.LastIndexByte(modelID, ':'); idx > 0 {
		cand := strings.ToLower(strings.TrimSpace(modelID[idx+1:]))
		if _, ok := policyValidEfforts[cand]; ok {
			effort = cand
			modelID = modelID[:idx]
		}
	}
	label := fmt.Sprintf("Switched %s model to %s", tuiAgentLabel(ag), modelID)
	if effort != "" {
		label += " (thinking: " + effort + ")"
	}
	m.dispatchAction(Request{
		Op:      "model",
		AgentID: m.activeAgent,
		Text:    modelID,
		Name:    effort,
	}, label, ctx)
}

func (m *ultraTUI) handleEffortCommand(rest string, ctx *termui.Context) {
	ag := m.activeAgentInfo(m.activeAgent)
	curEffort := ag.Effort
	if curEffort == "" {
		curEffort = policyDefaultEffort
	}
	level := strings.ToLower(strings.TrimSpace(rest))
	if level == "" {
		m.openEffortPicker()
		return
	}
	if level == "none" {
		level = "off"
	}
	if _, ok := policyValidEfforts[level]; !ok {
		if ctx != nil {
			ctx.Commit(m.renderError(fmt.Sprintf("unknown effort %q (valid: off, low, medium, high, xhigh, max)", rest)) + "\n")
		}
		return
	}
	m.dispatchAction(Request{
		Op:      "effort",
		AgentID: m.activeAgent,
		Text:    level,
	}, fmt.Sprintf("Switched %s thinking effort to %s", tuiAgentLabel(ag), level), ctx)
}

func (m *ultraTUI) renderModelsReport(ag Agent) string {
	var models []llm.ModelInfo
	if catPath, err := llm.DefaultCatalogPath(); err == nil {
		if cat, err := llm.LoadCatalog(catPath); err == nil {
			models = append(models, cat.Models...)
		}
	}
	if provPath, err := llm.DefaultProvidersPath(); err == nil {
		if cfg, err := llm.LoadCustomProviders(provPath); err == nil && len(cfg.Providers) > 0 {
			tmpClient := llm.NewClient("", "", DefaultModel, "high")
			reg := tmpClient.RegisterCustomProviders(cfg)
			models = llm.MergeCustomModels(models, reg, nil)
		}
	}
	if len(models) == 0 {
		models = append(llm.DefaultModels(), llm.DefaultOpenCodeGoModels()...)
	}
	models = llm.SortModelsForDisplay(models)

	activeModel := ag.Model
	if activeModel == "" {
		activeModel = DefaultModel
	}
	activeNorm := llm.NormalizeModelID(activeModel)
	activeEffort := ag.Effort
	if activeEffort == "" {
		activeEffort = policyDefaultEffort
	}

	var lines []string
	lines = append(lines, m.styles.headerTitle.Render("Models")+m.styles.headerMeta.Render(fmt.Sprintf(" · %s active: %s:%s", tuiAgentLabel(ag), tuiFormatFooterModel(activeModel), activeEffort)))
	maxShow := 20
	for i, info := range models {
		if i >= maxShow {
			lines = append(lines, m.styles.headerMeta.Render(fmt.Sprintf("  ... +%d more (run `euler --list-models` for full list)", len(models)-maxShow)))
			break
		}
		mark := "  "
		if llm.NormalizeModelID(info.ID) == activeNorm {
			mark = "● "
		}
		meta := ""
		if info.ContextWindow > 0 {
			meta = "  " + settings.FormatTokensCompact(info.ContextWindow)
		}
		lines = append(lines, fmt.Sprintf("%s%s%s", mark, tuiFormatFooterModel(info.ID), m.styles.headerMeta.Render(meta)))
	}
	lines = append(lines, m.styles.headerMeta.Render("Switch attached agent: /model <provider/model> [effort]"))
	return tuiIndentBlock(strings.Join(lines, "\n"))
}

func (m *ultraTUI) renderContextReport(ag Agent) string {
	cw := m.contentWidth()
	ctxWindow := ag.ContextWindow
	if ctxWindow <= 0 {
		ctxWindow = agent.DefaultContextWindow
	}
	used := ag.ContextTokens
	exact := used > 0
	if !exact {
		// Estimate from transcript chars if no LLM usage has been recorded yet.
		chars := 0
		for _, ln := range ag.Transcript {
			chars += len(ln.Text) + 16
		}
		used = (chars + 3) / 4
	}
	free := ctxWindow - used
	if free < 0 {
		free = 0
	}
	pct := 0.0
	if ctxWindow > 0 {
		pct = float64(used) * 100.0 / float64(ctxWindow)
		if pct > 100 {
			pct = 100
		}
	}

	barColor := m.styles.okBadge
	pctStyle := m.styles.headerTitle
	switch {
	case pct >= 80:
		barColor = m.styles.failBadge
		pctStyle = m.styles.failBadge
	case pct >= 60:
		barColor = m.styles.warnBadge
		pctStyle = m.styles.warnBadge
	}

	const barWidth = 30
	filled := int(math.Round(pct / 100.0 * float64(barWidth)))
	if filled < 0 {
		filled = 0
	}
	if filled > barWidth {
		filled = barWidth
	}
	if used > 0 && filled == 0 {
		filled = 1
	}

	bar := barColor.Render(strings.Repeat("█", filled)) +
		m.styles.headerMeta.Render(strings.Repeat("░", barWidth-filled))

	usedPrefix := ""
	if !exact {
		usedPrefix = "~"
	}
	usageDetail := fmt.Sprintf("(%s%s / %s · %s free)",
		usedPrefix,
		settings.FormatTokensCompact(used),
		settings.FormatTokensCompact(ctxWindow),
		settings.FormatTokensCompact(free),
	)
	if ag.LastPromptTokens > 0 {
		hitPct := float64(ag.LastCacheHitTokens) * 100.0 / float64(ag.LastPromptTokens)
		usageDetail += fmt.Sprintf(" · cache hit %.0f%%", hitPct)
	}
	fleetCost := m.totalCostUSD()
	if fleetCost > ag.CostUSD+0.0005 {
		usageDetail += fmt.Sprintf(" · %s (total %s)", llm.FormatCost(ag.CostUSD), llm.FormatCost(fleetCost))
	} else {
		usageDetail += " · " + llm.FormatCost(ag.CostUSD)
	}

	effort := ag.Effort
	if effort == "" {
		effort = policyDefaultEffort
	}
	header := m.styles.headerTitle.Render("Context") +
		m.styles.headerMeta.Render(fmt.Sprintf(" · %s · %s:%s", tuiAgentLabel(ag), tuiFormatFooterModel(ag.Model), effort))
	meterLine := bar + "  " + pctStyle.Render(fmt.Sprintf("%.1f%%", pct)) + "  " + m.styles.answerBody.Render(usageDetail)

	var detailParts []string
	detailParts = append(detailParts, fmt.Sprintf("role %s", instrOrDefault(ag.Role, Leader)))
	detailParts = append(detailParts, fmt.Sprintf("status %s", tuiDefaultStatus(ag.Status)))
	detailParts = append(detailParts, fmt.Sprintf("%d transcript entries", len(ag.Transcript)))
	if proj := tuiShortProject(m.effectiveProject(ag)); proj != "" {
		detailParts = append(detailParts, "project "+proj)
	}
	if ag.Host != "" {
		detailParts = append(detailParts, "host "+ag.Host)
	}
	detailLine := m.styles.headerMeta.Width(cw).Render("Agent: " + strings.Join(detailParts, " · "))

	outLines := []string{header, meterLine, detailLine}
	var telParts []string
	if ag.LLMCalls > 0 {
		telParts = append(telParts, fmt.Sprintf("%d llm", ag.LLMCalls))
	}
	if ag.ToolCalls > 0 {
		telParts = append(telParts, fmt.Sprintf("%d tools", ag.ToolCalls))
	}
	if ag.TotalInputTokens > 0 {
		cumHit := float64(ag.TotalCachedTokens) * 100.0 / float64(ag.TotalInputTokens)
		telParts = append(telParts, fmt.Sprintf("cum cache %.0f%% (%s in / %s out)",
			cumHit,
			settings.FormatTokensCompact(ag.TotalInputTokens),
			settings.FormatTokensCompact(ag.TotalOutputTokens),
		))
	}
	if ag.InferenceMS > 0 {
		telParts = append(telParts, fmt.Sprintf("llm %.1fs", float64(ag.InferenceMS)/1000.0))
	}
	if ag.ToolMS > 0 {
		telParts = append(telParts, fmt.Sprintf("tool %.1fs", float64(ag.ToolMS)/1000.0))
	}
	if ag.LeaseWaitMS > 0 {
		telParts = append(telParts, fmt.Sprintf("wait %.1fs", float64(ag.LeaseWaitMS)/1000.0))
	}
	if len(telParts) > 0 {
		outLines = append(outLines, m.styles.headerMeta.Width(cw).Render("Telemetry: "+strings.Join(telParts, " · ")))
	}

	return tuiIndentBlock(strings.Join(outLines, "\n"))
}

type tuiInnerRunStats struct {
	thoughtCount int
	toolCount    int
	peerCount    int
	statusCount  int
	firstAt      int64
	lastAt       int64
}

func (s *tuiInnerRunStats) add(ln Line) {
	switch ln.Kind {
	case "thinking":
		s.thoughtCount++
	case "tool":
		s.toolCount++
	case "peer":
		s.peerCount++
	case "status":
		s.statusCount++
	}
	if ln.At > 0 {
		if s.firstAt == 0 || ln.At < s.firstAt {
			s.firstAt = ln.At
		}
		if ln.At > s.lastAt {
			s.lastAt = ln.At
		}
	}
}

func (s tuiInnerRunStats) empty() bool {
	return s.thoughtCount == 0 && s.toolCount == 0 && s.peerCount == 0 && s.statusCount == 0
}

func (s tuiInnerRunStats) formatSummary(liveNow int64) string {
	var parts []string
	if s.thoughtCount == 1 {
		parts = append(parts, "Thought 1 time")
	} else if s.thoughtCount > 1 {
		parts = append(parts, fmt.Sprintf("Thought %d times", s.thoughtCount))
	}
	if s.toolCount == 1 {
		parts = append(parts, "Tool call 1 time")
	} else if s.toolCount > 1 {
		parts = append(parts, fmt.Sprintf("Tool call %d times", s.toolCount))
	}
	if s.peerCount == 1 {
		parts = append(parts, "1 peer msg")
	} else if s.peerCount > 1 {
		parts = append(parts, fmt.Sprintf("%d peer msgs", s.peerCount))
	}
	if s.statusCount == 1 {
		parts = append(parts, "1 update")
	} else if s.statusCount > 1 {
		parts = append(parts, fmt.Sprintf("%d updates", s.statusCount))
	}
	summary := strings.Join(parts, ", ")
	endAt := s.lastAt
	if liveNow > endAt {
		endAt = liveNow
	}
	if s.firstAt > 0 && endAt > s.firstAt && endAt-s.firstAt >= 100 {
		dur := float64(endAt-s.firstAt) / 1000.0
		if summary != "" {
			summary += fmt.Sprintf(" · %.1fs", dur)
		} else {
			summary = fmt.Sprintf("%.1fs", dur)
		}
	}
	return summary
}

// tuiIsIncomingPeerLine reports whether ln is an incoming peer message
// (delegation, steer, peer request, handoff, or background completion) rather
// than an outgoing "-> ..." send record.
func tuiIsIncomingPeerLine(ln Line) bool {
	if ln.Kind != "peer" {
		return false
	}
	trimmed := strings.TrimSpace(ln.Text)
	return trimmed != "" && !strings.HasPrefix(trimmed, "-> ")
}

// tuiIsRedundantLegacyIncomingPeer suppresses duplicate truncated "<- sender (kind): ..."
// lines from older persisted sessions when immediately followed by the full
// workerClaimWork "sender (kind): ..." entry for the same message.
func tuiIsRedundantLegacyIncomingPeer(lines []Line, idx int) bool {
	if idx < 0 || idx+1 >= len(lines) {
		return false
	}
	cur := lines[idx]
	next := lines[idx+1]
	if cur.Kind != "peer" || next.Kind != "peer" {
		return false
	}
	curText := strings.TrimSpace(cur.Text)
	if !strings.HasPrefix(curText, "<- ") {
		return false
	}
	stripped := strings.TrimSpace(strings.TrimPrefix(curText, "<- "))
	nextText := strings.TrimSpace(next.Text)
	curColon := strings.Index(stripped, ":")
	nextColon := strings.Index(nextText, ":")
	if curColon <= 0 || nextColon <= 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(stripped[:curColon]), strings.TrimSpace(nextText[:nextColon]))
}

func tuiIsMinimalisticInnerLine(ln Line) bool {
	switch ln.Kind {
	case "thinking", "tool", "status":
		return true
	case "peer":
		// Keep incoming peer prompts/delegations/steers visible even in minimalistic
		// view so users can verify what instructions an agent received; only collapse
		// outgoing "-> ..." send lines into the compact inner-run summary.
		return strings.HasPrefix(strings.TrimSpace(ln.Text), "-> ")
	default:
		return false
	}
}

// commitTranscriptSlice renders lines[startIdx:] incrementally according to the
// effective view mode for ag without resetting the screen:
//   - "expanded": full thinking blocks, tool outputs, and peer bodies
//   - "default": compact 1-line thinking/tool/status headers + full incoming peer prompts & Markdown answers
//   - "minimalistic": collapses contiguous inner-chain (thinking/tool/outgoing-peer/status) runs
//     into a single Classic-Euler-style summary line via m.minPendingRun while keeping incoming
//     peer prompts visible (holding the active trailing run for live spinner rendering while the
//     agent is still running, and flushing it incrementally once a non-inner line arrives or the
//     agent stops running).
func (m *ultraTUI) commitTranscriptSlice(ag Agent, lines []Line, startIdx int, ctx *termui.Context) {
	if ctx == nil {
		return
	}
	if startIdx < 0 {
		startIdx = 0
	}
	if startIdx > len(lines) {
		startIdx = len(lines)
	}
	if m.effectiveViewMode(ag) != "minimalistic" {
		for i := startIdx; i < len(lines); i++ {
			if tuiIsRedundantLegacyIncomingPeer(lines, i) {
				continue
			}
			m.commitTranscriptLine(ag, lines[i], ctx)
		}
		return
	}

	flushRun := func() {
		if m.minPendingRun.empty() {
			return
		}
		summary := tuiIndentBlock(m.styles.headerMeta.Render("▸ " + m.minPendingRun.formatSummary(0)))
		ctx.Commit(summary + "\n")
		m.lastLineKind = "status"
		m.minPendingRun = tuiInnerRunStats{}
	}

	for i := startIdx; i < len(lines); i++ {
		ln := lines[i]
		if tuiIsRedundantLegacyIncomingPeer(lines, i) {
			continue
		}
		if m.shouldHideDelegationPlumbing(ag, ln.Kind, strings.TrimSpace(ln.Text)) {
			continue
		}
		if tuiIsMinimalisticInnerLine(ln) {
			m.minPendingRun.add(ln)
			continue
		}
		flushRun()
		m.commitTranscriptLine(ag, ln, ctx)
	}

	// While an agent is actively running in minimalistic view, keep the trailing
	// in-progress inner-chain run in the live spinner line rather than committing it early.
	if tuiDefaultStatus(ag.Status) != "running" {
		flushRun()
	}
}

// renderMinimalisticLiveLine renders the Classic-Euler-style single live spinner line
// for a running agent in minimalistic view:
//
//	⠋ Thought 2 times, Tool call 3 times · 9.1s, Currently Thinking: (...)
func (m *ultraTUI) renderMinimalisticLiveLine(ag Agent) string {
	var run tuiInnerRunStats
	for i := len(ag.Transcript) - 1; i >= 0; i-- {
		ln := ag.Transcript[i]
		if m.shouldHideDelegationPlumbing(ag, ln.Kind, strings.TrimSpace(ln.Text)) {
			continue
		}
		if !tuiIsMinimalisticInnerLine(ln) {
			break
		}
		run.add(ln)
	}

	act := strings.TrimSpace(ag.LiveActivity)
	if run.empty() && act == "" {
		return ""
	}
	var text string
	if !run.empty() {
		text = run.formatSummary(now())
	}
	if act != "" {
		if text != "" {
			text += ", Currently " + act
		} else {
			text = "Currently " + act
		}
	}
	cw := m.contentWidth()
	avail := cw - 2
	if avail < 10 {
		avail = 10
	}
	return tuiIndentBlock(m.spinnerView() + " " + m.styles.headerMeta.Render(tuiTruncateCols(text, avail)))
}

func (m *ultraTUI) discoverActiveSkills(a Agent) []skills.Skill {
	dir := strings.TrimSpace(a.Path)
	if dir == "" {
		dir = strings.TrimSpace(m.effectiveProject(a))
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return collabDiscoverSkills(dir)
}

func (m *ultraTUI) discoverActiveProjectContext(a Agent) []projectctx.File {
	dir := strings.TrimSpace(a.Path)
	if dir == "" {
		dir = strings.TrimSpace(m.effectiveProject(a))
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return collabDiscoverProjectContext(dir)
}

func (m *ultraTUI) handleSkillsCommand(rest string, ctx *termui.Context) {
	ag := m.activeAgentInfo(m.activeAgent)
	found := m.discoverActiveSkills(ag)
	trimmed := strings.TrimSpace(rest)
	if trimmed == "" {
		if ctx != nil {
			ctx.Commit(m.renderSkillsReport(found) + "\n")
		}
		return
	}

	targetName, extraTask, _ := tuiSplitFirstToken(trimmed)
	sk, err := skills.FindByName(found, targetName)
	if err != nil {
		if ctx != nil {
			ctx.Commit(m.renderError(err.Error()) + "\n")
		}
		return
	}

	prompt := fmt.Sprintf("Use the skill %q by reading its full instructions at %s first, then follow it carefully.", sk.Name, sk.FilePath)
	if strings.TrimSpace(extraTask) != "" {
		prompt += "\n\nTask: " + strings.TrimSpace(extraTask)
	}
	m.submitPrompt("/skills "+trimmed, prompt, ctx)
}

func (m *ultraTUI) renderSkillsReport(list []skills.Skill) string {
	scopeNote := "~/.euler/skills only"
	if ultraImportSkillsEnabled() {
		scopeNote = "all harnesses via import-skills"
	}
	header := m.styles.headerTitle.Render("Skills") +
		m.styles.headerMeta.Render(fmt.Sprintf(" · %d loaded (%s)", len(list), scopeNote))
	if len(list) == 0 {
		return tuiIndentBlock(header + "\n" + m.styles.headerMeta.Render("No skills found. Add SKILL.md under ~/.euler/skills/ or .euler/skills/ (or enable import-skills in Classic Euler /settings)."))
	}

	maxName := 0
	for _, sk := range list {
		if len(sk.Name) > maxName {
			maxName = len(sk.Name)
		}
	}
	if maxName > 36 {
		maxName = 36
	}
	cw := m.contentWidth()
	var lines []string
	lines = append(lines, header)
	for _, sk := range list {
		badge := fmt.Sprintf("[%s]", sk.Source)
		pad := max(1, maxName-len(sk.Name)+2)
		descBudget := cw - maxName - len(badge) - 6
		if descBudget < 20 {
			descBudget = 20
		}
		desc := tuiTruncateCols(tuiOneLine(sk.Description), descBudget)
		lines = append(lines, fmt.Sprintf("%s%s%s  %s",
			m.styles.userText.Render(sk.Name),
			strings.Repeat(" ", pad),
			m.styles.headerMeta.Render(badge),
			m.styles.headerMeta.Render(desc),
		))
	}
	lines = append(lines, m.styles.headerMeta.Render("Invoke explicitly with /skills <name> [task] · Primary dir: ~/.euler/skills"))
	return tuiIndentBlock(strings.Join(lines, "\n"))
}

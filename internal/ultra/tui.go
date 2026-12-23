package ultra

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/llm"
	"euler/internal/settings"
	"euler/internal/termui"
	"euler/internal/theme"
)

const (
	tuiDefaultPollTicks     = 6 // ~480ms at termui's 80ms tick period
	tuiDefaultPollTimeout   = 5 * time.Second
	tuiDefaultActionTimeout = 15 * time.Second
	tuiMaxSlashVisible      = 6
)

// RunTUI attaches an interactive Euler inline terminal UI to an Ultra daemon Call.
func RunTUI(call Call) error {
	if call == nil {
		return errors.New("ultra tui: nil call")
	}
	prog := newUltraTUI(call)
	defer prog.shutdown()
	return termui.Run(prog)
}

type tuiMode int

const (
	tuiModePrompt tuiMode = iota
	tuiModeAgentPicker
	tuiModeViewPicker
	tuiModeEffortPicker
	tuiModeThemePicker
	tuiModeModelPicker
	tuiModeSettingsPicker
)

type tuiPollResultMsg struct {
	seq  uint64
	snap Snapshot
	err  error
}

type tuiActionResultMsg struct {
	seq   uint64
	op    string
	label string
	snap  Snapshot
	err   error
}

type tuiSlashCommand struct {
	name        string
	aliases     []string
	usage       string
	description string
}

var tuiSlashCommands = []tuiSlashCommand{
	{
		name:        "/agent-view",
		aliases:     []string{"/av"},
		usage:       "[agent]",
		description: "Toggle task-group tree picker or attach to an agent",
	},
	{
		name:        "/questions",
		aliases:     []string{"/qs", "/question"},
		description: "List pending questions and numbered choices",
	},
	{
		name:        "/answer",
		aliases:     []string{"/ans"},
		usage:       "<id> <choice#|text>",
		description: "Answer a pending question (choice number or free text)",
	},
	{
		name:        "/model",
		usage:       "[provider/model [effort]]",
		description: "List models or switch the attached agent's model live",
	},
	{
		name:        "/effort",
		usage:       "[off|low|medium|high|xhigh|max]",
		description: "Show or switch the attached agent's thinking effort",
	},
	{
		name:        "/views",
		aliases:     []string{"/view"},
		usage:       "[minimalistic|default|expanded]",
		description: "Switch transcript detail view in place",
	},
	{
		name:        "/context",
		description: "Show attached agent context usage, cache hit %, and $ cost",
	},
	{
		name:        "/skills",
		aliases:     []string{"/skill"},
		usage:       "[name [task]]",
		description: "List loaded skills or invoke a skill on the attached agent",
	},
	{
		name:        "/theme",
		aliases:     []string{"/themes"},
		usage:       "[name]",
		description: "List or switch Euler color theme",
	},
	{
		name:        "/settings",
		aliases:     []string{"/setting"},
		usage:       "[handoff-visible|import-skills|themes [value]]",
		description: "Configure Ultra settings (handoff visibility, skills import, themes)",
	},
	{
		name:        "/project",
		usage:       "[name|path]",
		description: "Show or switch the active project",
	},
	{
		name:        "/pause",
		usage:       "[agent|all]",
		description: "Pause the attached agent, specified agent, or all active work",
	},
	{
		name:        "/resume",
		usage:       "[agent|all]",
		description: "Resume the attached agent, specified agent, or all paused work",
	},
	{
		name:        "/cancel",
		usage:       "[agent|all]",
		description: "Cancel the attached agent, specified agent, or all active work",
	},
	{
		name:        "/agents",
		description: "List all agents and their statuses",
	},
	{
		name:        "/leases",
		description: "List active resource leases",
	},
	{
		name:        "/help",
		aliases:     []string{"/?"},
		description: "Show Euler Ultra commands and tips",
	},
	{
		name:        "/quit",
		aliases:     []string{"/q", "/exit"},
		description: "Detach TUI (leaves daemon running)",
	},
}

func (c tuiSlashCommand) matchesPrefix(prefix string) bool {
	if strings.HasPrefix(c.name, prefix) {
		return true
	}
	for _, a := range c.aliases {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func (c tuiSlashCommand) matchesExact(token string) bool {
	if c.name == token {
		return true
	}
	for _, a := range c.aliases {
		if a == token {
			return true
		}
	}
	return false
}

type tuiOption func(*ultraTUI)

func tuiWithPollTicks(ticks int) tuiOption {
	return func(m *ultraTUI) {
		if ticks > 0 {
			m.pollTicks = ticks
		}
	}
}

func tuiWithTimeouts(poll, action time.Duration) tuiOption {
	return func(m *ultraTUI) {
		if poll > 0 {
			m.pollTimeout = poll
		}
		if action > 0 {
			m.actionTimeout = action
		}
	}
}

// ultraTUI implements termui.Program for Euler Ultra.
type ultraTUI struct {
	call          Call
	baseCtx       context.Context
	cancelBase    context.CancelFunc
	pollTicks     int
	pollTimeout   time.Duration
	actionTimeout time.Duration

	styles          tuiStyles
	md              *tuiMarkdown
	settingsStore   *settings.Store
	userSettings    settings.Settings
	viewMode        string
	agentViews      map[string]string
	sliderIdx       int
	themeItems      []theme.Info
	themeIdx        int
	themeScroll     int
	modelItems      []llm.ModelInfo
	modelQuery      string
	modelIdx        int
	modelScroll     int
	settingsIdx     int
	settingsDraft   settings.Settings
	renderedRunning bool

	width       int
	height      int
	initialized bool

	mode           tuiMode
	activeAgent    string
	renderedAgent  string
	renderedLines  []Line
	userTurns      int
	lastLineKind   string
	snap           Snapshot
	hasSnap        bool
	drafts         map[string]termui.TextInput
	input          termui.TextInput
	promptHist     []string
	histIdx        int
	slashIdx       int
	slashDismissed bool
	lastEscAt      time.Time
	pickerIdx      int

	nextSeq         uint64
	lastSnapSeq     uint64
	pollInFlight    bool
	actionsInFlight int
	activeAction    string
	tickCount       int
	spinnerIdx      int
	connErr         string
	lastPollErr     string
	lastSnapErr     string
}

func newUltraTUI(call Call, opts ...tuiOption) *ultraTUI {
	baseCtx, cancel := context.WithCancel(context.Background())
	stStore, userSettings := tuiLoadUserSettings()
	styles := newTUIStylesFromTheme(tuiLoadActiveTheme(userSettings.Theme))
	viewMode := tuiNormalizeUltraViewMode(userSettings.ViewMode)
	m := &ultraTUI{
		call:          call,
		baseCtx:       baseCtx,
		cancelBase:    cancel,
		pollTicks:     tuiDefaultPollTicks,
		pollTimeout:   tuiDefaultPollTimeout,
		actionTimeout: tuiDefaultActionTimeout,
		styles:        styles,
		md:            newTUIMarkdown(styles.theme),
		settingsStore: stStore,
		userSettings:  userSettings,
		viewMode:      viewMode,
		agentViews:    make(map[string]string),
		width:         80,
		height:        24,
		mode:          tuiModePrompt,
		activeAgent:   Leader,
		drafts:        make(map[string]termui.TextInput),
		histIdx:       -1,
	}
	for _, opt := range opts {
		opt(m)
	}
	m.input = m.newInput(Leader)
	return m
}

func (m *ultraTUI) shutdown() {
	if m.cancelBase != nil {
		m.cancelBase()
	}
}

func (m *ultraTUI) newInput(agentID string) termui.TextInput {
	ti := termui.NewTextInput()
	ti.Prompt = "❯ "
	ti.Placeholder = m.placeholderFor(agentID)
	ti.PromptStyle = m.styles.userPrefix
	ti.TextStyle = m.styles.userText
	ti.PasteStyle = m.styles.headerMeta
	ti.PlaceholderStyle = m.styles.placeholder
	ti.CursorStyle = m.styles.userPrefix
	ti.CollapseLargePastes = true
	ti.Wrap = true
	ti.CharLimit = 8192
	ti.Width = m.inputWidth()
	ti.MaxVisibleLines = m.inputMaxLines()
	ti.Focus()
	return ti
}

func (m *ultraTUI) placeholderFor(agentID string) string {
	ag := m.activeAgentInfo(agentID)
	lbl := tuiAgentLabel(ag)
	if tuiStatusRunning(ag.Status) {
		return fmt.Sprintf("Steer %s (Enter send · /agent-view switch)...", lbl)
	}
	return fmt.Sprintf("Message %s (/agent-view, /questions, /help)...", lbl)
}

func (m *ultraTUI) contentWidth() int {
	w := m.width - 4
	if w < 16 {
		return 16
	}
	return w
}

func (m *ultraTUI) inputWidth() int {
	w := m.width - 5
	if w < 8 {
		return 8
	}
	return w
}

func (m *ultraTUI) inputMaxLines() int {
	maxLines := m.height / 4
	if maxLines < 2 {
		maxLines = 2
	}
	if maxLines > 6 {
		maxLines = 6
	}
	return maxLines
}

func (m *ultraTUI) resizeInput() {
	m.input.Width = m.inputWidth()
	m.input.MaxVisibleLines = m.inputMaxLines()
	m.input.Placeholder = tuiTruncateCols(m.placeholderFor(m.activeAgent), m.input.Width)
}

func (m *ultraTUI) spinnerView() string {
	return m.styles.spinner.Render(tuiSpinnerFrames[m.spinnerIdx%len(tuiSpinnerFrames)])
}

// Init commits the startup banner and triggers the initial non-blocking status poll.
func (m *ultraTUI) Init(ctx *termui.Context) {
	if ctx != nil && ctx.Width() > 0 && ctx.Height() > 0 {
		m.width = ctx.Width()
		m.height = ctx.Height()
	}
	m.resizeInput()
	m.initialized = true
	m.renderedAgent = m.activeAgent
	m.renderedLines = nil
	m.userTurns = 0
	m.lastLineKind = ""
	if ctx != nil {
		ag := m.activeAgentInfo(m.activeAgent)
		ctx.Commit(m.renderStartupHeader(ag, m.taskForAgent(ag)) + "\n")
	}
	m.dispatchStatusPoll(ctx)
}

// OnResize updates terminal dimensions and cleanly reflows the active agent's transcript.
func (m *ultraTUI) OnResize(width, height int, ctx *termui.Context) {
	widthChanged := width != m.width
	if width > 0 {
		m.width = width
	}
	if height > 0 {
		m.height = height
	}
	m.resizeInput()
	if m.initialized && widthChanged && ctx != nil {
		m.resetAndRenderActive(ctx)
	}
}

// OnTick advances spinner animations and schedules non-blocking status polls.
func (m *ultraTUI) OnTick(ctx *termui.Context) {
	if m.anyActivityRunning() {
		m.spinnerIdx = (m.spinnerIdx + 1) % len(tuiSpinnerFrames)
	}
	m.tickCount++
	if m.tickCount >= m.pollTicks {
		m.tickCount = 0
		m.dispatchStatusPoll(ctx)
	}
}

// OnEvent processes asynchronous poll and action results without blocking input.
func (m *ultraTUI) OnEvent(ev any, ctx *termui.Context) {
	switch msg := ev.(type) {
	case tuiPollResultMsg:
		m.pollInFlight = false
		if msg.err != nil {
			if errors.Is(msg.err, context.Canceled) {
				return
			}
			m.connErr = msg.err.Error()
			if m.connErr != m.lastPollErr && ctx != nil {
				m.lastPollErr = m.connErr
				ctx.Commit(m.renderError("status poll failed: "+m.connErr) + "\n")
			}
			return
		}
		m.connErr = ""
		m.lastPollErr = ""
		if msg.seq >= m.lastSnapSeq {
			m.lastSnapSeq = msg.seq
			m.applySnapshot(msg.snap, false, ctx)
		}

	case tuiActionResultMsg:
		if m.actionsInFlight > 0 {
			m.actionsInFlight--
		}
		if m.actionsInFlight == 0 {
			m.activeAction = ""
		}
		if msg.err != nil {
			if errors.Is(msg.err, context.Canceled) {
				return
			}
			if ctx != nil {
				ctx.Commit(m.renderError(fmt.Sprintf("%s failed: %v", msg.op, msg.err)) + "\n")
			}
			return
		}
		m.connErr = ""
		m.lastPollErr = ""
		if msg.seq >= m.lastSnapSeq {
			m.lastSnapSeq = msg.seq
			m.applySnapshot(msg.snap, true, ctx)
		} else if msg.snap.Error != "" && ctx != nil {
			ctx.Commit(m.renderError(msg.snap.Error) + "\n")
		}
		if msg.snap.Error == "" && msg.label != "" && ctx != nil {
			ctx.Commit(m.renderNotice(msg.label) + "\n")
		}
	}
}

// OnKey handles keyboard and bracketed paste input across prompt and agent-picker modes.
func (m *ultraTUI) OnKey(ev termui.KeyEvent, ctx *termui.Context) {
	if ev.Type == termui.KeyCtrlC {
		m.detach(ctx)
		return
	}

	if m.mode == tuiModeAgentPicker {
		m.handlePickerKey(ev, ctx)
		return
	}
	if m.mode == tuiModeViewPicker {
		m.handleViewPickerKey(ev, ctx)
		return
	}
	if m.mode == tuiModeEffortPicker {
		m.handleEffortPickerKey(ev, ctx)
		return
	}
	if m.mode == tuiModeThemePicker {
		m.handleThemePickerKey(ev, ctx)
		return
	}
	if m.mode == tuiModeModelPicker {
		m.handleModelPickerKey(ev, ctx)
		return
	}
	if m.mode == tuiModeSettingsPicker {
		m.handleSettingsPickerKey(ev, ctx)
		return
	}

	switch ev.Type {
	case termui.KeyShiftTab:
		m.openAgentPicker()
		return

	case termui.KeyEsc:
		if len(m.slashSuggestions()) > 0 {
			m.slashDismissed = true
			return
		}
		m.handleEscPause(ctx)
		return

	case termui.KeyTab:
		if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
			m.input.SetValue(suggestions[m.slashIdx].name)
			m.input.CursorEnd()
			m.syncSlashSelection()
			return
		}

	case termui.KeyEnter:
		displayPrompt := strings.TrimSpace(m.input.Value())
		expandedPrompt := strings.TrimSpace(m.input.ExpandedValue())
		if displayPrompt == "" {
			return
		}
		if strings.HasPrefix(displayPrompt, "/") {
			cmdText := expandedPrompt
			if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
				fields := strings.Fields(cmdText)
				if len(fields) == 1 {
					if _, exact := tuiFindSlashCommand(fields[0]); !exact {
						cmdText = suggestions[m.slashIdx].name
					}
				}
			}
			m.slashDismissed = false
			m.slashIdx = 0
			m.dispatchSlashCommand(cmdText, ctx)
			return
		}
		m.submitPrompt(displayPrompt, expandedPrompt, ctx)
		return

	case termui.KeyUp:
		if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
			m.slashIdx = (m.slashIdx - 1 + len(suggestions)) % len(suggestions)
			return
		}
		if m.input.MoveUp() {
			return
		}
		if len(m.promptHist) > 0 {
			if m.histIdx == -1 {
				m.histIdx = len(m.promptHist) - 1
			} else if m.histIdx > 0 {
				m.histIdx--
			}
			m.slashDismissed = false
			m.input.SetValue(m.promptHist[m.histIdx])
			m.input.CursorEnd()
			m.syncSlashSelection()
		}
		return

	case termui.KeyDown:
		if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
			m.slashIdx = (m.slashIdx + 1) % len(suggestions)
			return
		}
		if m.input.MoveDown() {
			return
		}
		if m.histIdx != -1 {
			if m.histIdx < len(m.promptHist)-1 {
				m.histIdx++
				m.input.SetValue(m.promptHist[m.histIdx])
			} else {
				m.histIdx = -1
				m.input.SetValue("")
			}
			m.slashDismissed = false
			m.input.CursorEnd()
			m.syncSlashSelection()
		}
		return
	}

	prevVal := m.input.Value()
	m.input.HandleKey(ev)
	if m.input.Value() != prevVal {
		m.slashDismissed = false
		m.syncSlashSelection()
	}
}

func (m *ultraTUI) detach(ctx *termui.Context) {
	m.shutdown()
	if ctx != nil {
		ctx.Quit()
	}
}

func (m *ultraTUI) dispatchStatusPoll(ctx *termui.Context) {
	if ctx == nil || m.call == nil || m.pollInFlight {
		return
	}
	m.pollInFlight = true
	m.nextSeq++
	seq := m.nextSeq
	baseCtx := m.baseCtx
	timeout := m.pollTimeout
	call := m.call

	go func() {
		reqCtx, cancel := context.WithTimeout(baseCtx, timeout)
		defer cancel()
		snap, err := call(reqCtx, Request{Op: "status"})
		ctx.Post(tuiPollResultMsg{seq: seq, snap: snap, err: err})
	}()
}

func (m *ultraTUI) dispatchAction(req Request, label string, ctx *termui.Context) {
	if ctx == nil || m.call == nil {
		return
	}
	m.actionsInFlight++
	m.activeAction = req.Op
	m.nextSeq++
	seq := m.nextSeq
	baseCtx := m.baseCtx
	timeout := m.actionTimeout
	call := m.call

	go func() {
		reqCtx, cancel := context.WithTimeout(baseCtx, timeout)
		defer cancel()
		snap, err := call(reqCtx, req)
		ctx.Post(tuiActionResultMsg{
			seq:   seq,
			op:    req.Op,
			label: label,
			snap:  snap,
			err:   err,
		})
	}()
}

func (m *ultraTUI) submitPrompt(displayPrompt, expandedPrompt string, ctx *termui.Context) {
	m.recordPromptHistory(displayPrompt)
	m.input.SetValue("")
	delete(m.drafts, m.activeAgent)
	m.histIdx = -1
	m.slashDismissed = false
	m.slashIdx = 0

	readOnly := tuiHasReadOnlyPrefix(expandedPrompt)
	target := m.activeAgent
	if target == "" {
		target = Leader
	}
	m.dispatchAction(Request{
		Op:       "prompt",
		AgentID:  target,
		Text:     expandedPrompt,
		ReadOnly: readOnly,
	}, "", ctx)
}

func tuiHasReadOnlyPrefix(text string) bool {
	trimmed := strings.TrimSpace(text)
	return trimmed == "READONLY" || strings.HasPrefix(trimmed, "READONLY ") || strings.HasPrefix(trimmed, "READONLY\n") || strings.HasPrefix(trimmed, "READONLY\t")
}

func (m *ultraTUI) recordPromptHistory(entry string) {
	if entry == "" {
		return
	}
	if len(m.promptHist) > 0 && m.promptHist[len(m.promptHist)-1] == entry {
		return
	}
	m.promptHist = append(m.promptHist, entry)
	if len(m.promptHist) > 100 {
		m.promptHist = m.promptHist[len(m.promptHist)-100:]
	}
}

func (m *ultraTUI) applySnapshot(snap Snapshot, fromAction bool, ctx *termui.Context) {
	selectedBefore := ""
	if m.mode == tuiModeAgentPicker {
		selectedBefore = m.selectedPickerAgentID()
	}

	m.snap = snap
	m.hasSnap = true
	m.input.Placeholder = tuiTruncateCols(m.placeholderFor(m.activeAgent), m.input.Width)

	if snap.Error != "" {
		if (fromAction || snap.Error != m.lastSnapErr) && ctx != nil {
			ctx.Commit(m.renderError(snap.Error) + "\n")
		}
		m.lastSnapErr = snap.Error
	} else {
		m.lastSnapErr = ""
	}

	if m.mode == tuiModeAgentPicker {
		m.restorePickerSelection(selectedBefore)
	}

	m.syncActiveTranscript(ctx)
}

func (m *ultraTUI) syncActiveTranscript(ctx *termui.Context) {
	if ctx == nil {
		return
	}
	if m.renderedAgent != m.activeAgent {
		m.resetAndRenderActive(ctx)
		return
	}
	ag, ok := m.agentByID(m.activeAgent)
	if !ok {
		return
	}
	if tuiLinesHavePrefix(ag.Transcript, m.renderedLines) {
		isMin := m.effectiveViewMode(ag) == "minimalistic"
		isRunning := tuiDefaultStatus(ag.Status) == "running"
		if isMin && (len(ag.Transcript) > len(m.renderedLines) || m.renderedRunning != isRunning) {
			m.resetAndRenderActive(ctx)
			return
		}
		m.commitTranscriptSlice(ag, ag.Transcript[len(m.renderedLines):], ctx)
		m.renderedLines = slices.Clone(ag.Transcript)
		m.renderedRunning = isRunning
		return
	}
	m.resetAndRenderActive(ctx)
}

func (m *ultraTUI) resetAndRenderActive(ctx *termui.Context) {
	if ctx == nil {
		return
	}
	ctx.ResetScreen()
	m.renderedAgent = m.activeAgent
	m.renderedLines = nil
	m.userTurns = 0
	m.lastLineKind = ""

	ag := m.activeAgentInfo(m.activeAgent)
	ctx.Commit(m.renderStartupHeader(ag, m.taskForAgent(ag)) + "\n")

	if liveAg, ok := m.agentByID(m.activeAgent); ok {
		m.commitTranscriptSlice(liveAg, liveAg.Transcript, ctx)
		m.renderedLines = slices.Clone(liveAg.Transcript)
		m.renderedRunning = tuiDefaultStatus(liveAg.Status) == "running"
		if len(liveAg.Transcript) == 0 && m.activeAgent != Leader && !m.renderedRunning {
			ctx.Commit(m.renderNotice("No transcript activity yet for "+tuiAgentLabel(liveAg)+".") + "\n")
		}
	} else if m.activeAgent != Leader {
		m.renderedRunning = false
		ctx.Commit(m.renderNotice("Agent "+m.activeAgent+" is no longer present (use /agent-view to return to leader).") + "\n")
	}
}

func (m *ultraTUI) commitTranscriptLine(ag Agent, ln Line, ctx *termui.Context) {
	isTurnStart := ln.Kind == "user" || (ag.ID != Leader && tuiIsIncomingPeerLine(ln))
	showDivider := isTurnStart && m.userTurns > 0
	if isTurnStart {
		m.userTurns++
	}
	rendered := m.renderTranscriptLine(ag, ln, showDivider)
	if rendered == "" {
		return
	}
	prefix := ""
	if tuiIsCompactLineKind(m.lastLineKind) && !tuiIsCompactLineKind(ln.Kind) {
		prefix = "\n"
	}
	suffix := "\n"
	if tuiIsCompactLineKind(ln.Kind) {
		suffix = ""
	}
	ctx.Commit(prefix + rendered + suffix)
	m.lastLineKind = ln.Kind
}

func tuiIsCompactLineKind(kind string) bool {
	return kind == "status"
}

func tuiLinesHavePrefix(full, prefix []Line) bool {
	if len(full) < len(prefix) {
		return false
	}
	for i := range prefix {
		if full[i] != prefix[i] {
			return false
		}
	}
	return true
}

func (m *ultraTUI) switchAgent(targetID string, ctx *termui.Context) {
	if targetID == "" {
		targetID = Leader
	}
	if targetID == m.activeAgent {
		return
	}
	// Preserve current agent's draft (including cursor and collapsed paste chips).
	m.drafts[m.activeAgent] = m.input

	m.activeAgent = targetID
	m.histIdx = -1
	m.slashDismissed = false
	m.slashIdx = 0

	if saved, ok := m.drafts[targetID]; ok {
		delete(m.drafts, targetID)
		m.input = saved
	} else {
		m.input = m.newInput(targetID)
	}
	m.input.Placeholder = tuiTruncateCols(m.placeholderFor(targetID), m.input.Width)
	m.resizeInput()
	m.input.Focus()

	m.resetAndRenderActive(ctx)
}

func (m *ultraTUI) openAgentPicker() {
	m.mode = tuiModeAgentPicker
	m.slashDismissed = false
	m.slashIdx = 0
	m.input.Blur()
	m.restorePickerSelection(m.activeAgent)
}

func (m *ultraTUI) closeAgentPicker() {
	m.mode = tuiModePrompt
	m.input.Focus()
}

func (m *ultraTUI) pickerTreeRows() []tuiTreeRow {
	return tuiBuildAgentTree(m.snap, m.activeAgent, true)
}

func (m *ultraTUI) selectedPickerAgentID() string {
	rows := m.pickerTreeRows()
	if m.pickerIdx >= 0 && m.pickerIdx < len(rows) && rows[m.pickerIdx].Selectable {
		return rows[m.pickerIdx].AgentID
	}
	return ""
}

func (m *ultraTUI) restorePickerSelection(preferredID string) {
	rows := m.pickerTreeRows()
	if len(rows) == 0 {
		m.pickerIdx = 0
		return
	}
	if preferredID != "" {
		for i, r := range rows {
			if r.Selectable && r.AgentID == preferredID {
				m.pickerIdx = i
				return
			}
		}
	}
	for i, r := range rows {
		if r.Selectable {
			m.pickerIdx = i
			return
		}
	}
	m.pickerIdx = 0
}

func (m *ultraTUI) movePickerSelection(delta int) {
	rows := m.pickerTreeRows()
	n := len(rows)
	if n == 0 {
		m.pickerIdx = 0
		return
	}
	idx := m.pickerIdx
	if idx < 0 || idx >= n {
		idx = 0
	}
	for step := 0; step < n; step++ {
		idx = (idx + delta + n) % n
		if rows[idx].Selectable {
			m.pickerIdx = idx
			return
		}
	}
}

func (m *ultraTUI) handlePickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc, termui.KeyShiftTab:
		m.closeAgentPicker()
		return

	case termui.KeyUp, termui.KeyCtrlP:
		m.movePickerSelection(-1)
		return

	case termui.KeyDown, termui.KeyCtrlN:
		m.movePickerSelection(1)
		return

	case termui.KeyHome:
		rows := m.pickerTreeRows()
		for i, r := range rows {
			if r.Selectable {
				m.pickerIdx = i
				return
			}
		}
		return

	case termui.KeyEnd:
		rows := m.pickerTreeRows()
		for i := len(rows) - 1; i >= 0; i-- {
			if rows[i].Selectable {
				m.pickerIdx = i
				return
			}
		}
		return

	case termui.KeyEnter:
		rows := m.pickerTreeRows()
		if m.pickerIdx >= 0 && m.pickerIdx < len(rows) && rows[m.pickerIdx].Selectable {
			target := rows[m.pickerIdx].AgentID
			m.closeAgentPicker()
			m.switchAgent(target, ctx)
			return
		}
		m.closeAgentPicker()
		return

	case termui.KeyRune:
		switch ev.Rune {
		case 'k', 'K':
			m.movePickerSelection(-1)
		case 'j', 'J':
			m.movePickerSelection(1)
		}
	}
}

// Slash command matching & dispatch.

func tuiMatchSlashCommands(input string) []tuiSlashCommand {
	trimmedLeft := strings.TrimLeft(input, " ")
	if !strings.HasPrefix(trimmedLeft, "/") || strings.ContainsAny(trimmedLeft, " \t") {
		return nil
	}
	prefix := strings.ToLower(trimmedLeft)
	var out []tuiSlashCommand
	for _, cmd := range tuiSlashCommands {
		if cmd.matchesPrefix(prefix) {
			out = append(out, cmd)
		}
	}
	return out
}

func tuiFindSlashCommand(token string) (tuiSlashCommand, bool) {
	lower := strings.ToLower(strings.TrimSpace(token))
	for _, cmd := range tuiSlashCommands {
		if cmd.matchesExact(lower) {
			return cmd, true
		}
	}
	return tuiSlashCommand{}, false
}

func (m *ultraTUI) slashSuggestions() []tuiSlashCommand {
	if m.mode != tuiModePrompt || m.slashDismissed {
		return nil
	}
	return tuiMatchSlashCommands(m.input.Value())
}

func (m *ultraTUI) syncSlashSelection() {
	sugs := m.slashSuggestions()
	if len(sugs) == 0 {
		m.slashIdx = 0
		return
	}
	if m.slashIdx >= len(sugs) {
		m.slashIdx = 0
	}
}

func (m *ultraTUI) dispatchSlashCommand(raw string, ctx *termui.Context) {
	trimmed := strings.TrimSpace(raw)
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return
	}

	m.input.SetValue("")
	m.histIdx = -1
	m.slashDismissed = false
	m.slashIdx = 0

	cmd, ok := tuiFindSlashCommand(fields[0])
	if !ok {
		if ctx != nil {
			ctx.Commit(m.renderError(fmt.Sprintf("unknown command %q (try /help)", fields[0])) + "\n")
		}
		return
	}

	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, fields[0]))

	switch cmd.name {
	case "/quit":
		m.detach(ctx)

	case "/agent-view":
		if rest != "" {
			target, found := m.resolveAgentArg(rest)
			if !found {
				if ctx != nil {
					ctx.Commit(m.renderError(fmt.Sprintf("agent %q not found (run /agents or /agent-view)", rest)) + "\n")
				}
				return
			}
			m.switchAgent(target, ctx)
			return
		}
		m.openAgentPicker()

	case "/questions":
		if ctx != nil {
			ctx.Commit(m.renderQuestionsReport() + "\n")
		}

	case "/answer":
		m.handleAnswerCommand(rest, ctx)

	case "/model":
		m.handleModelCommand(rest, ctx)

	case "/effort":
		m.handleEffortCommand(rest, ctx)

	case "/views":
		m.handleViewsCommand(rest, ctx)

	case "/context":
		if ctx != nil {
			ctx.Commit(m.renderContextReport(m.activeAgentInfo(m.activeAgent)) + "\n")
		}

	case "/skills":
		m.handleSkillsCommand(rest, ctx)

	case "/theme":
		m.handleThemeCommand(rest, ctx)

	case "/settings":
		m.handleSettingsCommand(rest, ctx)

	case "/project":
		if rest == "" {
			proj := m.snap.Project
			if proj == "" {
				proj = "(none)"
			}
			if ctx != nil {
				ctx.Commit(m.renderNotice("Active project: "+proj+" (usage: /project <name|abs-path>)") + "\n")
			}
			return
		}
		m.dispatchAction(Request{Op: "project", Project: rest}, "Switched project to "+rest, ctx)

	case "/pause":
		target := m.resolveTargetForControl(rest)
		m.dispatchAction(Request{Op: "pause", AgentID: target}, "Paused "+target, ctx)

	case "/resume":
		target := m.resolveTargetForControl(rest)
		m.dispatchAction(Request{Op: "resume", AgentID: target}, "Resumed "+target, ctx)

	case "/cancel":
		target := m.resolveTargetForControl(rest)
		m.dispatchAction(Request{Op: "cancel", AgentID: target}, "Cancelled "+target, ctx)

	case "/agents":
		if ctx != nil {
			ctx.Commit(m.renderAgentsReport() + "\n")
		}

	case "/leases":
		if ctx != nil {
			ctx.Commit(m.renderLeasesReport() + "\n")
		}

	case "/help":
		if ctx != nil {
			ctx.Commit(m.renderHelpReport() + "\n")
		}
	}
}

func (m *ultraTUI) handleAnswerCommand(rest string, ctx *termui.Context) {
	if rest == "" {
		if ctx != nil {
			ctx.Commit(m.renderError("usage: /answer <question-id> <choice#|text>") + "\n")
			if len(m.snap.Questions) > 0 {
				ctx.Commit(m.renderQuestionsReport() + "\n")
			}
		}
		return
	}

	idToken, answerRaw, hasAnswer := tuiSplitFirstToken(rest)
	if !hasAnswer {
		if ctx != nil {
			ctx.Commit(m.renderError("usage: /answer <question-id> <choice#|text>") + "\n")
		}
		return
	}

	q, matched, ambiguous := m.findQuestion(idToken)
	if ambiguous {
		if ctx != nil {
			ctx.Commit(m.renderError(fmt.Sprintf("ambiguous question id prefix %q (run /questions)", idToken)) + "\n")
		}
		return
	}

	targetID := idToken
	resolvedAnswer := answerRaw
	if matched {
		targetID = q.ID
		resolvedAnswer = tuiResolveQuestionAnswer(q, answerRaw)
	}

	m.dispatchAction(
		Request{Op: "answer", ID: targetID, Text: resolvedAnswer},
		fmt.Sprintf("Answered %s: %s", targetID, tuiTruncateCols(tuiOneLine(resolvedAnswer), 60)),
		ctx,
	)
}

func tuiSplitFirstToken(s string) (first, rest string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	idx := strings.IndexAny(s, " \t\n")
	if idx < 0 {
		return s, "", false
	}
	first = s[:idx]
	rest = strings.TrimSpace(s[idx+1:])
	return first, rest, rest != ""
}

func (m *ultraTUI) findQuestion(idOrPrefix string) (Question, bool, bool) {
	for _, q := range m.snap.Questions {
		if q.ID == idOrPrefix {
			return q, true, false
		}
	}
	var matches []Question
	for _, q := range m.snap.Questions {
		if strings.HasPrefix(q.ID, idOrPrefix) {
			matches = append(matches, q)
		}
	}
	if len(matches) == 1 {
		return matches[0], true, false
	}
	if len(matches) > 1 {
		return Question{}, false, true
	}
	return Question{}, false, false
}

func tuiResolveQuestionAnswer(q Question, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(q.Options) == 0 {
		return trimmed
	}
	if n, err := strconv.Atoi(trimmed); err == nil && n >= 1 && n <= len(q.Options) {
		return q.Options[n-1]
	}
	if strings.EqualFold(trimmed, "recommended") || strings.EqualFold(trimmed, "rec") {
		for _, opt := range q.Options {
			if tuiIsRecommendedOption(opt) {
				return opt
			}
		}
	}
	return trimmed
}

func (m *ultraTUI) resolveTargetForControl(arg string) string {
	trimmed := strings.TrimSpace(arg)
	if trimmed == "" {
		if m.activeAgent != "" {
			return m.activeAgent
		}
		return Leader
	}
	if strings.EqualFold(trimmed, "all") {
		return "all"
	}
	if id, ok := m.resolveAgentArg(trimmed); ok {
		return id
	}
	return trimmed
}

func (m *ultraTUI) handleEscPause(ctx *termui.Context) {
	nowTime := time.Now()
	doubleEsc := !m.lastEscAt.IsZero() && nowTime.Sub(m.lastEscAt) <= 750*time.Millisecond
	m.lastEscAt = nowTime

	hasActiveWorker := false
	for _, a := range m.snap.Agents {
		if a.ID != Leader && engineIsActiveStatus(a.Status) {
			hasActiveWorker = true
			break
		}
	}

	if doubleEsc {
		if hasActiveWorker {
			m.dispatchAction(Request{Op: "pause", AgentID: "all"}, "Paused all active agents", ctx)
		}
		return
	}

	ag := m.activeAgentInfo(m.activeAgent)
	if engineIsActiveStatus(ag.Status) {
		m.dispatchAction(Request{Op: "pause", AgentID: ag.ID}, "Paused "+tuiAgentLabel(ag), ctx)
		return
	}
	if m.activeAgent == Leader && hasActiveWorker {
		m.dispatchAction(Request{Op: "pause", AgentID: "all"}, "Paused all active agents", ctx)
	}
}

func (m *ultraTUI) resolveAgentArg(arg string) (string, bool) {
	q := strings.TrimSpace(arg)
	if q == "" {
		return m.activeAgent, true
	}
	if strings.EqualFold(q, Leader) {
		return Leader, true
	}
	for _, a := range m.snap.Agents {
		if a.ID == q {
			return a.ID, true
		}
	}
	var nameMatches []string
	for _, a := range m.snap.Agents {
		if strings.EqualFold(a.Name, q) {
			nameMatches = append(nameMatches, a.ID)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0], true
	}
	var prefixMatches []string
	for _, a := range m.snap.Agents {
		if strings.HasPrefix(a.ID, q) {
			prefixMatches = append(prefixMatches, a.ID)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], true
	}
	return "", false
}

// Snapshot lookup helpers.

func (m *ultraTUI) agentByID(id string) (Agent, bool) {
	for _, a := range m.snap.Agents {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}

func (m *ultraTUI) activeAgentInfo(id string) Agent {
	if id == "" {
		id = Leader
	}
	if a, ok := m.agentByID(id); ok {
		return a
	}
	if id == Leader {
		return Agent{
			ID:      Leader,
			Name:    Leader,
			Role:    Leader,
			Status:  "idle",
			Project: m.snap.Project,
		}
	}
	return Agent{
		ID:     id,
		Name:   id,
		Status: "idle",
	}
}

func (m *ultraTUI) taskByID(id string) (Task, bool) {
	if id == "" {
		return Task{}, false
	}
	for _, t := range m.snap.Tasks {
		if t.ID == id {
			return t, true
		}
	}
	return Task{}, false
}

func (m *ultraTUI) taskForAgent(a Agent) *Task {
	if a.TaskID != "" {
		if t, ok := m.taskByID(a.TaskID); ok {
			return &t
		}
	}
	for i := range m.snap.Tasks {
		t := m.snap.Tasks[i]
		if t.Owner == a.ID && !tuiStatusTerminal(t.Status) {
			return &t
		}
	}
	return nil
}

func (m *ultraTUI) effectiveProject(a Agent) string {
	if strings.TrimSpace(a.Project) != "" {
		return a.Project
	}
	return m.snap.Project
}

func (m *ultraTUI) allAgentsSorted() []Agent {
	out := make([]Agent, 0, len(m.snap.Agents)+1)
	hasLeader := false
	for _, a := range m.snap.Agents {
		if a.ID == Leader {
			hasLeader = true
		}
		out = append(out, a)
	}
	if !hasLeader {
		out = append(out, m.activeAgentInfo(Leader))
	}
	sort.Slice(out, func(i, j int) bool {
		ri := tuiRoleRank(out[i].Role)
		rj := tuiRoleRank(out[j].Role)
		if ri != rj {
			return ri < rj
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (m *ultraTUI) anyActivityRunning() bool {
	if m.actionsInFlight > 0 {
		return true
	}
	for _, a := range m.snap.Agents {
		if tuiStatusRunning(a.Status) {
			return true
		}
	}
	for _, l := range m.snap.Leases {
		if !tuiStatusTerminal(l.Status) {
			return true
		}
	}
	return false
}

func (m *ultraTUI) renderSlashSuggestions(suggestions []tuiSlashCommand, maxRows int) string {
	if len(suggestions) == 0 || maxRows <= 0 {
		return ""
	}
	start := 0
	end := len(suggestions)
	if len(suggestions) > maxRows {
		start = m.slashIdx - maxRows/2
		if start < 0 {
			start = 0
		}
		if start+maxRows > len(suggestions) {
			start = len(suggestions) - maxRows
		}
		end = start + maxRows
	}

	maxLabel := 0
	labels := make([]string, end-start)
	for i := start; i < end; i++ {
		cmd := suggestions[i]
		lbl := cmd.name
		if cmd.usage != "" {
			lbl += " " + cmd.usage
		}
		labels[i-start] = lbl
		if len(lbl) > maxLabel {
			maxLabel = len(lbl)
		}
	}
	colW := maxLabel + 2
	if colW < 18 {
		colW = 18
	}

	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		cmd := suggestions[i]
		lbl := labels[i-start]
		cursor := "   "
		labelStr := lbl
		if i == m.slashIdx {
			cursor = " " + m.styles.userPrefix.Render("❯ ")
			labelStr = m.styles.pickerSelected.Render(lbl)
		}
		pad := strings.Repeat(" ", max(colW-len(lbl), 1))
		row := cursor + labelStr + pad + m.styles.headerMeta.Render(cmd.description)
		lines = append(lines, xansi.Truncate(row, m.width, "…"))
	}
	return strings.Join(lines, "\n")
}

func (m *ultraTUI) activeLiveText(a Agent) string {
	if tuiDefaultStatus(a.Status) != "running" {
		return ""
	}
	trimmed := strings.TrimRight(a.Live, "\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	if n := len(a.Transcript); n > 0 {
		last := a.Transcript[n-1]
		if last.Kind == "assistant" && strings.TrimSpace(last.Text) == strings.TrimSpace(trimmed) {
			return ""
		}
	}
	return trimmed
}

func (m *ultraTUI) renderLivePreview(a Agent, text string, maxRows int) string {
	if maxRows <= 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	cw := m.contentWidth()
	hdr := tuiIndentBlock(m.spinnerView() + " " + m.styles.answerHeader.Render(tuiAgentSpeaker(a)))
	body := tuiIndentBlock(m.md.renderStreaming(text, cw, m.styles.answerBody))
	if body == "" {
		return xansi.Truncate(hdr, m.width, "")
	}
	bodyLines := strings.Split(body, "\n")
	if maxRows == 1 {
		return xansi.Truncate(bodyLines[len(bodyLines)-1], m.width, "")
	}
	bodyBudget := maxRows - 1
	if len(bodyLines) > bodyBudget {
		bodyLines = bodyLines[len(bodyLines)-bodyBudget:]
	}
	out := make([]string, 0, len(bodyLines)+1)
	out = append(out, xansi.Truncate(hdr, m.width, ""))
	for _, ln := range bodyLines {
		out = append(out, xansi.Truncate(ln, m.width, ""))
	}
	return strings.Join(out, "\n")
}

// View renders Euler's inline live bottom chrome: optional streaming live tail
// for the attached agent, top recipient bar, input box, bottom bar, optional
// question/background status lines, task group tree (or interactive /agent-view
// tree picker), and compact footer.
func (m *ultraTUI) View() string {
	if m.width <= 0 {
		m.width = 80
	}
	if m.height <= 0 {
		m.height = 24
	}

	activeAg := m.activeAgentInfo(m.activeAgent)
	promptFocused := m.mode == tuiModePrompt
	readOnlyDraft := tuiHasReadOnlyPrefix(m.input.ExpandedValue())
	liveText := m.activeLiveText(activeAg)

	topBar := m.renderTopBar(activeAg, promptFocused, readOnlyDraft)
	bottomBarStyle := m.styles.barActive
	if !promptFocused {
		bottomBarStyle = m.styles.barInactive
	}
	bottomBar := bottomBarStyle.Render(strings.Repeat("─", m.width))
	inputRow := tuiIndentLines(m.input.View(), " ")
	if !promptFocused {
		lines := strings.Split(inputRow, "\n")
		for i, ln := range lines {
			lines[i] = xansi.Truncate(ln, m.width, "")
		}
		inputRow = strings.Join(lines, "\n")
	}
	footer := m.renderFooter(activeAg)

	fixedLines := 3 + strings.Count(inputRow, "\n") + 1 // topBar + input + bottomBar + footer
	budget := m.height - fixedLines
	if budget < 0 {
		budget = 0
	}

	var below []string

	if m.mode == tuiModeViewPicker {
		if slider := m.renderViewSlider(); slider != "" {
			below = append(below, slider)
		}
	} else if m.mode == tuiModeEffortPicker {
		if slider := m.renderEffortSlider(); slider != "" {
			below = append(below, slider)
		}
	} else if m.mode == tuiModeThemePicker {
		if picker := m.renderThemePicker(); picker != "" {
			below = append(below, picker)
		}
	} else if m.mode == tuiModeModelPicker {
		if picker := m.renderModelPicker(); picker != "" {
			below = append(below, picker)
		}
	} else if m.mode == tuiModeSettingsPicker {
		if picker := m.renderSettingsPicker(); picker != "" {
			below = append(below, picker)
		}
	} else if m.mode == tuiModeAgentPicker {
		// In /agent-view picker mode, prioritize the tree picker within budget so it
		// stays usable even on short/narrow terminals.
		rows := m.pickerTreeRows()
		alert := m.renderQuestionAlert()
		pickerBudget := budget
		if alert != "" && pickerBudget > 3 {
			below = append(below, alert)
			pickerBudget--
		}
		if pickerBudget > 0 {
			if tree := tuiRenderAgentTree(rows, m.pickerIdx, true, m.width, pickerBudget, m.spinnerView(), m.styles); tree != "" {
				below = append(below, tree)
			}
		}
	} else {
		belowBudget := budget
		if liveText != "" && belowBudget > 3 {
			reserve := min(max(belowBudget/3, 3), belowBudget)
			belowBudget -= reserve
		}

		// 1. Slash command suggestions (when typing / in prompt mode).
		if sugs := m.slashSuggestions(); len(sugs) > 0 && belowBudget > 0 {
			capRows := min(len(sugs), min(tuiMaxSlashVisible, belowBudget))
			if rendered := m.renderSlashSuggestions(sugs, capRows); rendered != "" {
				below = append(below, rendered)
				belowBudget -= strings.Count(rendered, "\n") + 1
			}
		}

		// 2. Non-focus-stealing pending question notification.
		if alert := m.renderQuestionAlert(); alert != "" && belowBudget > 0 {
			below = append(below, alert)
			belowBudget--
		}

		// 3. Optional background / connection error / lease status lines.
		if bgLines := m.renderBackgroundStatusLines(); len(bgLines) > 0 && belowBudget > 0 {
			if len(bgLines) > belowBudget {
				bgLines = bgLines[:belowBudget]
			}
			below = append(below, strings.Join(bgLines, "\n"))
			belowBudget -= len(bgLines)
		}

		// 4. Optional passive task group tree directly below input.
		if belowBudget > 0 && tuiHasPassiveTreeActivity(m.snap, m.activeAgent) {
			rows := tuiBuildAgentTree(m.snap, m.activeAgent, false)
			maxTree := min(belowBudget, 8)
			if tree := tuiRenderAgentTree(rows, -1, false, m.width, maxTree, m.spinnerView(), m.styles); tree != "" {
				below = append(below, tree)
			}
		}
	}

	parts := []string{topBar, inputRow, bottomBar}
	parts = append(parts, below...)
	if footer != "" {
		parts = append(parts, footer)
	}
	chrome := strings.Join(parts, "\n")
	chromeLines := strings.Count(chrome, "\n") + 1
	avail := m.height - chromeLines

	var liveHeader string
	if m.effectiveViewMode(activeAg) == "minimalistic" && tuiDefaultStatus(activeAg.Status) == "running" {
		if minLine := m.renderMinimalisticLiveLine(activeAg); minLine != "" {
			liveHeader = minLine
		}
	}

	if liveText != "" {
		budget := avail
		prefix := ""
		if liveHeader != "" && budget >= 3 {
			prefix = liveHeader + "\n"
			budget--
		}
		if budget >= 2 {
			if liveBlock := m.renderLivePreview(activeAg, liveText, budget-1); liveBlock != "" {
				return prefix + liveBlock + "\n\n" + chrome
			}
		} else if budget == 1 {
			if liveBlock := m.renderLivePreview(activeAg, liveText, 1); liveBlock != "" {
				return liveBlock + "\n" + chrome
			}
		}
	} else if liveHeader != "" && avail >= 2 {
		return liveHeader + "\n\n" + chrome
	} else if liveHeader != "" && avail == 1 {
		return liveHeader + "\n" + chrome
	}
	return chrome
}

func (m *ultraTUI) renderFooter(activeAg Agent) string {
	var leftStatus string
	var hint string

	switch {
	case m.mode == tuiModeViewPicker:
		leftStatus = "views"
		hint = "←/→ slide · Enter select · Esc back"
	case m.mode == tuiModeEffortPicker:
		leftStatus = "effort"
		hint = "←/→ slide · Enter select · Esc back"
	case m.mode == tuiModeThemePicker:
		leftStatus = "themes"
		hint = "↑/↓ select · Enter apply · Esc back"
	case m.mode == tuiModeModelPicker:
		leftStatus = "models"
		hint = "↑/↓ select · type to filter · Enter apply · Esc back"
	case m.mode == tuiModeAgentPicker:
		leftStatus = "agent-view"
		hint = "↑/↓ select · Enter attach · Esc dismiss"
	case m.actionsInFlight > 0:
		op := m.activeAction
		if op == "" {
			op = "working"
		}
		leftStatus = m.spinnerView() + " " + op + "..."
		hint = "Shift+Tab agents · /help"
	case m.connErr != "":
		leftStatus = m.styles.failBadge.Render("disconnected")
		hint = "retrying status..."
	case tuiStatusRunning(activeAg.Status):
		leftStatus = m.spinnerView() + " " + tuiAgentLabel(activeAg) + " " + activeAg.Status
		hint = "Enter steer · Shift+Tab agents"
	case len(m.slashSuggestions()) > 0:
		leftStatus = tuiDefaultStatus(activeAg.Status)
		hint = "↑/↓ select · Tab complete · Enter run · Esc dismiss"
	default:
		leftStatus = tuiDefaultStatus(activeAg.Status)
		hint = ""
	}

	var rightParts []string
	if len(m.snap.Questions) > 0 {
		rightParts = append(rightParts, m.styles.warnBadge.Render(fmt.Sprintf("?%d", len(m.snap.Questions))))
	}
	if activeAg.ID != "" && activeAg.ID != Leader {
		rightParts = append(rightParts, m.styles.footer.Render("to:"+tuiAgentLabel(activeAg)))
	}
	effort := activeAg.Effort
	if effort == "" {
		effort = policyDefaultEffort
	}
	effortRendered := m.styles.footer.Render(effort)
	if tuiIsHighCostEffort(effort) {
		effortRendered = m.styles.failBadge.Render(effort)
	}
	rightParts = append(rightParts, m.styles.footer.Render(llm.FormatCost(m.totalCostUSD())))
	rightParts = append(rightParts, m.styles.footer.Render(tuiFormatFooterModel(activeAg.Model)+":")+effortRendered)
	rightFooter := strings.Join(rightParts, m.styles.footer.Render("  ·  ")) + " "

	leftCompact := " " + m.styles.footer.Render(leftStatus)
	leftFull := leftCompact
	if hint != "" {
		leftFull = " " + m.styles.footer.Render(leftStatus+"  ·  "+hint)
	}

	gap := m.width - lipgloss.Width(leftFull) - lipgloss.Width(rightFooter)
	if gap >= 1 {
		return leftFull + strings.Repeat(" ", gap) + rightFooter
	}
	gap = m.width - lipgloss.Width(leftCompact) - lipgloss.Width(rightFooter)
	if gap >= 1 {
		return leftCompact + strings.Repeat(" ", gap) + rightFooter
	}
	return xansi.Truncate(leftCompact+" "+rightFooter, m.width, "")
}

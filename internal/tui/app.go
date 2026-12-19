package tui

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/agent"
	"euler/internal/auth"
	"euler/internal/bgjob"
	"euler/internal/chatgpt"
	"euler/internal/llm"
	"euler/internal/projectctx"
	"euler/internal/session"
	"euler/internal/settings"
	"euler/internal/skills"
	"euler/internal/termui"
	"euler/internal/theme"
)

const (
	maxDisplayToolLines      = 24
	streamMarkdownThrottle   = 60 * time.Millisecond
	defaultInputPlaceholder  = "Enter a prompt, /model, /effort, or /resume..."
	steeringInputPlaceholder = "Type to steer Euler mid-run (Enter steer · Esc cancel)..."
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type blockKind int

const (
	blockUser blockKind = iota
	blockThinking
	blockToolCall
	blockBgDone
	blockEnhancedSummary
	blockAnswer
	blockError
	blockSystem
	blockCompacted
)

type uiMode int

const (
	modePrompt uiMode = iota
	modeLoginPicker
	modeModelPicker
	modeEffortPicker
	modeViewPicker
	modeSettingsPicker
	modeSessionPicker
)

type transcriptBlock struct {
	kind           blockKind
	iteration      int
	text           string
	toolName       string
	command        string
	output         string
	exitCode       int
	startedAt      time.Time
	duration       time.Duration
	timedOut       bool
	background     bool
	jobID          string
	intermediate   bool
	active         bool
	rendered       string
	renderedLen    int
	renderedWidth  int
	renderedActive bool
	lastRender     time.Time
}

type agentEventMsg struct {
	event agent.Event
}

type modelsLoadedMsg struct {
	models []llm.ModelInfo
	err    error
}

type bgJobCompletedMsg struct {
	job bgjob.Job
}

type compactionDoneMsg struct {
	res agent.CompactionResult
	err error
}

// App implements termui.Program for the Euler AI terminal harness.
// Completed transcript blocks flush permanently into native terminal scrollback
// while only the active streaming block and bottom chrome live in View().
type App struct {
	agent             *agent.Agent
	bgMgr             *bgjob.Manager
	bgWatchStop       chan struct{}
	store             *session.Store
	authStore         *auth.Store
	chatgptProfile    *chatgpt.Profile
	settingsStore     *settings.Store
	userSettings      settings.Settings
	settingsDraft     settings.Settings
	settingsIdx       int
	settingsStep      settingsStep
	themesDir         string
	activeTheme       theme.Theme
	themeItems        []theme.Info
	themeIdx          int
	themeScroll       int
	sessionID         string
	sessionTitle      string
	sessionCreatedAt  time.Time
	workDir           string
	modelName         string
	thinkingEffort    string
	models            []llm.ModelInfo
	catalogPath       string
	catalogLoaded     bool
	projectContext    []projectctx.File
	skills            []skills.Skill
	baseSystemPrompt  string
	skillsDirOverride string
	importSkillsFlag  atomic.Bool
	mode              uiMode
	loginStep         loginStep
	loginIdx          int
	loginInput        termui.TextInput
	oauthCancel       context.CancelFunc
	oauthManualCh     chan string
	oauthBrowserOpen  bool
	oauthURLShown     bool
	pickerIdx         int
	pickerScroll      int
	pickerEffort      string
	pickerInput       termui.TextInput
	effortIdx         int
	viewMode          string
	viewIdx           int
	sessions          []session.Summary
	sessionIdx        int
	sessionScroll     int
	slashIdx          int
	slashDismissed    bool
	input             termui.TextInput
	md                *markdownRenderer
	blocks            []transcriptBlock
	liveBlock         *transcriptBlock
	chainGroupStart   int
	enhanced          *enhancedTurnState
	enhancedRunSeq    int
	enhancedAnswerGap bool
	userTurns         int
	promptHist        []string
	histIdx           int
	width             int
	height            int
	initialized       bool
	busy              bool
	compacting        bool
	spinnerIdx        int
	statusLabel       string
	cancelTurn        context.CancelFunc
	steerCh           chan string
	pendingSteers     []string
	initialSession    *session.Session
	initialModelOvr   string
	initialEffortOvr  string
}

// New creates the Euler TUI application wired to the given Agent and session Store.
func New(ag *agent.Agent, store *session.Store, modelName, thinkingEffort string) *App {
	thinkingEffort = llm.NormalizeEffort(thinkingEffort)

	ti := termui.NewTextInput()
	ti.Placeholder = defaultInputPlaceholder
	ti.Prompt = "❯ "
	ti.PromptStyle = styleUserPrefix
	ti.TextStyle = styleUserText
	ti.PasteStyle = styleHeaderMeta
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(colorSubtle)
	ti.CursorStyle = styleUserPrefix
	ti.CollapseLargePastes = true
	ti.Wrap = true
	ti.MaxVisibleLines = 8
	ti.Focus()
	ti.CharLimit = 4096

	models := llm.DefaultModels()
	if ag != nil && ag.HasProviderAPIKey(llm.ProviderOpenCodeGo) {
		models = append(models, llm.DefaultOpenCodeGoModels()...)
	}
	models = ensureModelInList(models, modelName)
	wd, _ := os.Getwd()

	return &App{
		agent:           ag,
		bgMgr:           ag.BackgroundManager(),
		store:           store,
		userSettings:    settings.Default(),
		activeTheme:     theme.DefaultTheme(),
		viewMode:        settings.DefaultViewMode,
		workDir:         wd,
		modelName:       modelName,
		thinkingEffort:  thinkingEffort,
		models:          models,
		loginInput:      newLoginKeyInput(),
		pickerEffort:    thinkingEffort,
		pickerInput:     newModelSearchInput(),
		input:           ti,
		md:              newMarkdownRenderer(),
		chainGroupStart: -1,
		histIdx:         -1,
		width:           80,
		height:          24,
		statusLabel:     "ready",
	}
}

func ensureModelInList(models []llm.ModelInfo, currentID string) []llm.ModelInfo {
	if currentID == "" {
		return models
	}
	for _, m := range models {
		if m.ID == currentID {
			return models
		}
	}
	return append([]llm.ModelInfo{{
		ID: currentID,
		Effort: &llm.ModelEffortCfg{
			SupportedLevels: []string{"low", "high", "max"},
			DefaultLevel:    "high",
		},
	}}, models...)
}

func (m *App) spinnerView() string {
	frame := spinnerFrames[m.spinnerIdx%len(spinnerFrames)]
	return styleSpinner.Render(frame)
}

func (m *App) fetchModelsAsync(ctx *termui.Context) {
	if ctx == nil || m.agent == nil || !m.agent.HasAnyAPIKey() {
		return
	}
	go func() {
		reqCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		models, err := m.agent.ListModels(reqCtx)
		ctx.Post(modelsLoadedMsg{models: models, err: err})
	}()
}

// SetSettingsStore binds persistent user settings to the TUI and syncs the agent policy.
func (m *App) SetSettingsStore(store *settings.Store, current settings.Settings) {
	m.settingsStore = store
	m.userSettings = current
	m.importSkillsFlag.Store(current.ImportSkills)
	m.viewMode = settings.NormalizeViewMode(current.ViewMode)
	if m.agent != nil {
		m.agent.SetAutoCompact(current.AutoCompact, current.AutoCompactTokens)
	}
	m.loadAndApplyTheme(current.Theme)
}

// SetThemesDir sets the directory scanned for ~/.euler/themes/*.json files and
// reloads the active theme from it.
func (m *App) SetThemesDir(dir string) {
	m.themesDir = dir
	m.loadAndApplyTheme(m.userSettings.Theme)
}

// SetCatalogPath configures the local ~/.euler/models.json path written whenever
// live model discovery runs (first launch or after /login).
func (m *App) SetCatalogPath(path string) {
	m.catalogPath = path
}

// SetInitialModels seeds the TUI model picker from ~/.euler/models.json and marks
// the catalog loaded so Init() does not hit provider /models APIs on every startup.
func (m *App) SetInitialModels(models []llm.ModelInfo) {
	if len(models) == 0 {
		return
	}
	m.models = ensureModelInList(append([]llm.ModelInfo(nil), models...), m.modelName)
	m.catalogLoaded = true
	m.syncModelContextWindow()
}

// SetCatalogLoaded explicitly marks whether ~/.euler/models.json was already populated.
func (m *App) SetCatalogLoaded(loaded bool) {
	m.catalogLoaded = loaded
}

func (m *App) saveCatalogAsync(models []llm.ModelInfo) {
	if m.catalogPath == "" || len(models) == 0 {
		return
	}
	path := m.catalogPath
	copied := append([]llm.ModelInfo(nil), models...)
	go func() {
		_ = llm.SaveCatalog(path, copied)
	}()
}

func (m *App) loadAndApplyTheme(name string) {
	loaded, err := theme.Load(m.themesDir, name)
	if err != nil {
		loaded = theme.DefaultTheme()
	}
	m.applyActiveTheme(loaded)
}

func (m *App) applyActiveTheme(t theme.Theme) {
	t = theme.MergeWithDefault(t)
	m.activeTheme = t
	applyThemeStyles(t)
	m.refreshInputStyles()
	m.md = newMarkdownRendererWithTheme(t)
	for i := range m.blocks {
		m.blocks[i].rendered = ""
		m.blocks[i].renderedWidth = 0
	}
	if m.liveBlock != nil {
		m.liveBlock.rendered = ""
		m.liveBlock.renderedWidth = 0
	}
}

func (m *App) refreshInputStyles() {
	ph := lipgloss.NewStyle().Foreground(colorSubtle)
	m.input.PromptStyle = styleUserPrefix
	m.input.TextStyle = styleUserText
	m.input.PasteStyle = styleHeaderMeta
	m.input.PlaceholderStyle = ph
	m.input.CursorStyle = styleUserPrefix

	m.pickerInput.PromptStyle = styleUserPrefix
	m.pickerInput.TextStyle = styleUserText
	m.pickerInput.PlaceholderStyle = ph
	m.pickerInput.CursorStyle = styleUserPrefix

	m.loginInput.PromptStyle = styleUserPrefix
	m.loginInput.TextStyle = styleAnswerBody
	m.loginInput.PlaceholderStyle = ph
	m.loginInput.CursorStyle = styleUserPrefix
}

// SetInitialSession configures a saved session to be restored immediately on Init.
func (m *App) SetInitialSession(sess session.Session, modelOverride, effortOverride string) {
	copied := sess
	m.initialSession = &copied
	m.initialModelOvr = modelOverride
	m.initialEffortOvr = effortOverride
}

// Init prints the startup 8-bit wordmark banner into native scrollback and starts background model discovery.
func (m *App) Init(ctx *termui.Context) {
	m.width = ctx.Width()
	m.height = ctx.Height()
	m.resizeInputs()

	ctx.Commit(m.renderStartupBanner() + "\n")
	if m.initialSession != nil {
		sess := *m.initialSession
		m.initialSession = nil
		if m.initialModelOvr != "" {
			sess.Model = llm.NormalizeModelID(m.initialModelOvr)
		}
		if m.initialEffortOvr != "" {
			sess.ThinkingEffort = llm.NormalizeEffort(m.initialEffortOvr)
		}
		m.applyResumedSession(sess, ctx)
	}
	m.initialized = true
	m.startBgWatcher(ctx)
	if !m.catalogLoaded {
		m.fetchModelsAsync(ctx)
	}
}

func (m *App) startBgWatcher(ctx *termui.Context) {
	if m.bgMgr == nil || ctx == nil || m.bgWatchStop != nil {
		return
	}
	stop := make(chan struct{})
	m.bgWatchStop = stop
	go func() {
		for {
			select {
			case job, ok := <-m.bgMgr.CompletedCh():
				if !ok {
					return
				}
				ctx.Post(bgJobCompletedMsg{job: job})
			case <-stop:
				return
			}
		}
	}()
}

func (m *App) stopBgWatcher() {
	if m.bgWatchStop != nil {
		close(m.bgWatchStop)
		m.bgWatchStop = nil
	}
}

// OnResize updates terminal width/height and input widths, and reflows the entire
// committed session transcript whenever the terminal width changes after startup.
func (m *App) OnResize(width, height int, ctx *termui.Context) {
	widthChanged := width != m.width
	m.width = width
	m.height = height
	m.resizeInputs()
	if m.initialized && widthChanged && ctx != nil {
		m.rerenderTranscript(ctx)
	}
}

func (m *App) resizeInputs() {
	inputWidth := m.width - 5
	if inputWidth < 10 {
		inputWidth = 10
	}
	m.input.Width = inputWidth
	maxLines := m.height / 3
	if maxLines < 3 {
		maxLines = 3
	}
	if maxLines > 10 {
		maxLines = 10
	}
	m.input.MaxVisibleLines = maxLines

	pickerWidth := m.width - 11
	if pickerWidth < 10 {
		pickerWidth = 10
	}
	m.pickerInput.Width = pickerWidth

	loginWidth := m.width - 16
	if loginWidth < 10 {
		loginWidth = 10
	}
	m.loginInput.Width = loginWidth
}

// OnTick advances the spinner animation while a turn or any background job is running.
func (m *App) OnTick(ctx *termui.Context) {
	if m.busy || (m.bgMgr != nil && m.bgMgr.HasRunning()) || (m.mode == modeLoginPicker && m.loginStep == loginStepOAuthWait) {
		m.spinnerIdx = (m.spinnerIdx + 1) % len(spinnerFrames)
	}
}

// OnEvent handles async background messages (streamed agent events, model updates, and finished bg jobs).
func (m *App) OnEvent(ev any, ctx *termui.Context) {
	switch msg := ev.(type) {
	case modelsLoadedMsg:
		if msg.err == nil && len(msg.models) > 0 {
			m.models = ensureModelInList(msg.models, m.modelName)
			m.catalogLoaded = true
			m.syncModelContextWindow()
			m.adjustModelScroll(len(m.filteredModels()))
			m.saveCatalogAsync(msg.models)
		}
	case agentEventMsg:
		m.handleAgentEvent(msg.event, ctx)
	case bgJobCompletedMsg:
		m.tryWakeFromBackgroundJobs(ctx)
	case compactionDoneMsg:
		m.handleCompactionDone(msg, ctx)
	case loginVerifiedMsg:
		m.handleLoginVerified(msg, ctx)
	case chatgptOAuthURLMsg:
		m.handleChatGPTOAuthURL(msg, ctx)
	case chatgptOAuthDoneMsg:
		m.handleChatGPTOAuthDone(msg, ctx)
	case chatgptLogoutDoneMsg:
		m.handleChatGPTLogoutDone(msg, ctx)
	case enhancedSummaryMsg:
		m.handleEnhancedSummary(msg, ctx)
	}
}

// OnKey dispatches keyboard and paste events based on active uiMode.
func (m *App) OnKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch m.mode {
	case modeLoginPicker:
		m.handleLoginPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	case modeModelPicker:
		m.handleModelPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	case modeEffortPicker:
		m.handleEffortPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	case modeViewPicker:
		m.handleViewPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	case modeSettingsPicker:
		m.handleSettingsPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	case modeSessionPicker:
		m.handleSessionPickerKey(ev, ctx)
		if m.mode == modePrompt {
			m.tryWakeFromBackgroundJobs(ctx)
		}
		return
	}

	switch ev.Type {
	case termui.KeyEsc:
		if m.busy {
			if m.cancelTurn != nil {
				m.cancelTurn()
			}
			if m.enhancedTurnActive() && m.enhanced.holdingAnswer && m.enhanced.turnDone {
				// User cancelled while waiting for a slow Enhanced summary after the turn finished.
				m.releaseQueuedAnswer(ctx)
				return
			}
			m.cancelEnhancedTurn()
			m.statusLabel = "cancelling..."
			return
		}
		if len(m.slashSuggestions()) > 0 {
			m.slashDismissed = true
		}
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
		if m.busy {
			if cmd, ok := findSlashCommand(strings.Fields(displayPrompt)[0]); ok && cmd.name == "/quit" {
				if m.cancelTurn != nil {
					m.cancelTurn()
				}
				m.stopBgWatcher()
				m.saveCurrentSession(ctx)
				ctx.Quit()
				return
			}
			if m.compacting {
				return
			}
			m.sendSteer(displayPrompt, expandedPrompt)
			return
		}
		if strings.HasPrefix(displayPrompt, "/") {
			prompt := displayPrompt
			if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
				fields := strings.Fields(prompt)
				if len(fields) == 1 {
					if _, exact := findSlashCommand(fields[0]); !exact {
						prompt = suggestions[m.slashIdx].name
					}
				}
			}
			m.slashDismissed = false
			m.slashIdx = 0
			m.dispatchSlashCommand(prompt, ctx)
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

func isInnerChainBlock(kind blockKind) bool {
	return kind == blockThinking || kind == blockToolCall || kind == blockBgDone
}

func isInnerChainOrEnhanced(kind blockKind) bool {
	return isInnerChainBlock(kind) || kind == blockEnhancedSummary
}

func isEnhancedInnerBlock(b *transcriptBlock) bool {
	return isInnerChainOrEnhanced(b.kind) || (b.kind == blockAnswer && b.intermediate)
}

func (m *App) commitSuffix(kind blockKind) string {
	if kind == blockSystem || kind == blockCompacted || kind == blockEnhancedSummary {
		return ""
	}
	if !m.isExpandedView() && isInnerChainBlock(kind) {
		return ""
	}
	return "\n"
}

func (m *App) commitBlock(b transcriptBlock, ctx *termui.Context) {
	b.active = false

	// In active Enhanced turns, individual inner-chain steps (thinking, bash, bg) are
	// recorded losslessly in m.blocks and batched into background AI summaries rather
	// than committed individually.
	if m.enhancedTurnActive() && isInnerChainBlock(b.kind) {
		m.blocks = append(m.blocks, b)
		m.recordEnhancedStep(b, ctx)
		return
	}

	// In minimalistic view, inner-chain blocks (thinking, bash, bg completions) accumulate
	// into m.blocks without committing individually; they flush as one summary line when
	// the inner chain ends (final answer, steering user prompt, error, or turn done).
	if m.isMinimalisticView() {
		if isInnerChainBlock(b.kind) {
			if m.chainGroupStart < 0 {
				m.chainGroupStart = len(m.blocks)
			}
			m.blocks = append(m.blocks, b)
			return
		}
		m.flushInnerChainGroup(ctx)
	}

	prevKind := blockSystem
	hasPrev := len(m.blocks) > 0
	if hasPrev {
		prevKind = m.blocks[len(m.blocks)-1].kind
	}
	showDivider := b.kind == blockUser && m.userTurns > 0
	if b.kind == blockUser {
		m.userTurns++
	}
	m.blocks = append(m.blocks, b)
	if ctx != nil {
		if rendered := m.renderBlock(&m.blocks[len(m.blocks)-1], showDivider); rendered != "" {
			prefix := ""
			// In compact default or Enhanced view, inner-chain / ✦ lines stack tightly
			// without blank lines, so add a single blank line before the final Euler answer
			// (or next user turn).
			if !m.isExpandedView() && !m.isMinimalisticView() && hasPrev && isInnerChainOrEnhanced(prevKind) && !isInnerChainOrEnhanced(b.kind) {
				if !m.isEnhancedView() || prevKind == blockEnhancedSummary || !m.enhancedTurnActive() {
					prefix = "\n"
				}
			}
			ctx.Commit(prefix + rendered + m.commitSuffix(b.kind))
		}
	}
}

func (m *App) flushInnerChainGroup(ctx *termui.Context) {
	if m.chainGroupStart < 0 {
		return
	}
	start := m.chainGroupStart
	m.chainGroupStart = -1
	if ctx == nil || start >= len(m.blocks) {
		return
	}
	summary := summarizeInnerChain(m.blocks[start:], nil, false)
	if rendered := m.renderMinimalisticChain(summary, m.contentWidth(), m.spinnerView()); rendered != "" {
		ctx.Commit(rendered + "\n")
	}
}

func (m *App) flushLiveBlock(ctx *termui.Context) {
	if m.liveBlock == nil {
		return
	}
	b := *m.liveBlock
	m.liveBlock = nil
	m.commitBlock(b, ctx)
}

// replayBlocks commits every block in m.blocks to ctx under the current viewMode,
// preserving turn dividers and compact/minimalistic/Enhanced inner-chain grouping.
func (m *App) replayBlocks(ctx *termui.Context) {
	if ctx == nil {
		return
	}
	m.chainGroupStart = -1
	seenUser := false

	if m.isMinimalisticView() {
		// If a minimalistic inner-chain is actively running, preserve its live group
		// in View() and only replay blocks preceding it into scrollback.
		replayEnd := len(m.blocks)
		savedGroupStart := -1
		if m.busy && m.chainGroupStart >= 0 && m.chainGroupStart <= len(m.blocks) {
			replayEnd = m.chainGroupStart
			savedGroupStart = m.chainGroupStart
		}
		cw := m.contentWidth()
		spin := m.spinnerView()
		for i := 0; i < replayEnd; {
			if isInnerChainOrEnhanced(m.blocks[i].kind) {
				j := i
				for j < replayEnd && isInnerChainOrEnhanced(m.blocks[j].kind) {
					j++
				}
				summary := summarizeInnerChain(m.blocks[i:j], nil, false)
				if rendered := m.renderMinimalisticChain(summary, cw, spin); rendered != "" {
					ctx.Commit(rendered + "\n")
				}
				i = j
				continue
			}
			b := &m.blocks[i]
			showDiv := b.kind == blockUser && seenUser
			if b.kind == blockUser {
				seenUser = true
			}
			if rendered := m.renderBlock(b, showDiv); rendered != "" {
				ctx.Commit(rendered + m.commitSuffix(b.kind))
			}
			i++
		}
		if savedGroupStart >= 0 {
			m.chainGroupStart = savedGroupStart
		}
		return
	}

	if m.isEnhancedView() {
		for i := 0; i < len(m.blocks); {
			if isEnhancedInnerBlock(&m.blocks[i]) {
				j := i
				var summaries []*transcriptBlock
				for j < len(m.blocks) && isEnhancedInnerBlock(&m.blocks[j]) {
					if m.blocks[j].kind == blockEnhancedSummary {
						summaries = append(summaries, &m.blocks[j])
					}
					j++
				}
				if len(summaries) > 0 {
					for idx, sb := range summaries {
						if rendered := m.renderBlock(sb, false); rendered != "" {
							suffix := ""
							if idx == len(summaries)-1 && j < len(m.blocks) {
								suffix = "\n"
							}
							ctx.Commit(rendered + suffix)
						}
					}
				} else {
					// Earlier turns that did not start in Enhanced view fall back cleanly to default view,
					// including any intermediate narration blocks.
					prevKind := blockSystem
					hasPrev := false
					for k := i; k < j; k++ {
						bk := &m.blocks[k]
						if bk.kind == blockEnhancedSummary {
							continue
						}
						if rendered := m.renderBlock(bk, false); rendered != "" {
							prefix := ""
							if hasPrev && isInnerChainBlock(prevKind) && !isInnerChainBlock(bk.kind) {
								prefix = "\n"
							}
							suffix := m.commitSuffix(bk.kind)
							if k == j-1 && j < len(m.blocks) && isInnerChainBlock(bk.kind) {
								suffix = "\n"
							}
							ctx.Commit(prefix + rendered + suffix)
							prevKind = bk.kind
							hasPrev = true
						}
					}
				}
				i = j
				continue
			}
			b := &m.blocks[i]
			showDiv := b.kind == blockUser && seenUser
			if b.kind == blockUser {
				seenUser = true
			}
			if rendered := m.renderBlock(b, showDiv); rendered != "" {
				ctx.Commit(rendered + m.commitSuffix(b.kind))
			}
			i++
		}
		return
	}

	prevRenderedKind := blockSystem
	hasPrevRendered := false
	for i := range m.blocks {
		b := &m.blocks[i]
		// Enhanced summary lines belong exclusively to Enhanced view; skip them in default/expanded.
		if b.kind == blockEnhancedSummary {
			continue
		}
		showDiv := b.kind == blockUser && seenUser
		if b.kind == blockUser {
			seenUser = true
		}
		if rendered := m.renderBlock(b, showDiv); rendered != "" {
			prefix := ""
			if !m.isExpandedView() && hasPrevRendered && isInnerChainBlock(prevRenderedKind) && !isInnerChainBlock(b.kind) {
				prefix = "\n"
			}
			ctx.Commit(prefix + rendered + m.commitSuffix(b.kind))
			prevRenderedKind = b.kind
			hasPrevRendered = true
		}
	}
}

// rerenderTranscript clears native scrollback and replays the current session
// under the active viewMode so already-displayed thoughts and tool calls update immediately.
func (m *App) rerenderTranscript(ctx *termui.Context) {
	if ctx == nil {
		return
	}
	ctx.ResetScreen()
	ctx.Commit(m.renderStartupBanner() + "\n")
	m.replayBlocks(ctx)
}

func (m *App) submitPrompt(displayPrompt, expandedPrompt string, ctx *termui.Context) {
	if m.agent != nil && !m.agent.HasAPIKey() {
		prov, _ := llm.SplitModelRef(m.modelName)
		m.input.SetValue("")
		m.histIdx = -1
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("no %s API key configured — run /login %s to add your API key", prov, prov),
		}, ctx)
		return
	}
	m.promptHist = append(m.promptHist, displayPrompt)
	m.histIdx = -1
	m.input.SetValue("")
	m.commitBlock(transcriptBlock{
		kind: blockUser,
		text: displayPrompt,
	}, ctx)
	m.startTurn(expandedPrompt, false, ctx)
}

func (m *App) startTurn(prompt string, commitUser bool, ctx *termui.Context) {
	m.input.Placeholder = steeringInputPlaceholder
	m.input.Focus()

	if commitUser {
		m.commitBlock(transcriptBlock{
			kind: blockUser,
			text: prompt,
		}, ctx)
	}

	m.beginEnhancedTurn(prompt)

	m.busy = true
	m.statusLabel = "thinking..."
	m.liveBlock = nil
	m.pendingSteers = nil

	turnCtx, cancel := context.WithCancel(context.Background())
	m.cancelTurn = cancel

	steerCh := make(chan string, 16)
	m.steerCh = steerCh

	go func() {
		ch := make(chan agent.Event, 128)
		go func() {
			defer close(ch)
			m.agent.RunTurnWithOptions(turnCtx, prompt, ch, agent.TurnOptions{SteerCh: steerCh})
		}()
		for ev := range ch {
			ctx.Post(agentEventMsg{event: ev})
		}
	}()
}

// tryWakeFromBackgroundJobs drains any completed background jobs and automatically wakes
// Euler in a single batched turn once idle, not compacting, and not inside a modal picker.
func (m *App) tryWakeFromBackgroundJobs(ctx *termui.Context) {
	if m.bgMgr == nil || m.busy || m.compacting || m.mode != modePrompt {
		return
	}
	done := m.bgMgr.DrainUnnotifiedFinished()
	if len(done) == 0 {
		return
	}
	for _, j := range done {
		m.commitBlock(transcriptBlock{
			kind:     blockBgDone,
			jobID:    j.ID,
			toolName: "bg:" + j.ID,
			command:  j.Command,
			output:   j.Output,
			exitCode: j.ExitCode,
			duration: j.Duration,
		}, ctx)
	}
	m.startTurn(agent.FormatBackgroundWakePrompt(done), false, ctx)
}

func (m *App) sendSteer(displayText, expandedText string) {
	m.promptHist = append(m.promptHist, displayText)
	m.histIdx = -1
	m.input.SetValue("")
	m.pendingSteers = append(m.pendingSteers, displayText)
	m.statusLabel = "steering..."
	if m.steerCh != nil {
		select {
		case m.steerCh <- expandedText:
		default:
		}
	}
}

func (m *App) handleAgentEvent(ev agent.Event, ctx *termui.Context) {
	switch ev.Type {
	case agent.EventThinkingStart:
		m.flushLiveBlock(ctx)
		m.statusLabel = "thinking..."
		if ev.Iteration > 1 {
			m.statusLabel = "thinking again..."
		}
		m.liveBlock = &transcriptBlock{
			kind:      blockThinking,
			iteration: ev.Iteration,
			startedAt: time.Now(),
			active:    true,
		}

	case agent.EventThinkingDelta:
		if m.liveBlock != nil && m.liveBlock.kind == blockThinking {
			m.liveBlock.text += ev.Text
		}

	case agent.EventThinkingEnd:
		if m.liveBlock != nil && m.liveBlock.kind == blockThinking {
			if ev.Duration > 0 {
				m.liveBlock.duration = ev.Duration
			} else if !m.liveBlock.startedAt.IsZero() {
				m.liveBlock.duration = time.Since(m.liveBlock.startedAt)
			}
			m.flushLiveBlock(ctx)
		}

	case agent.EventToolCallStart:
		m.flushLiveBlock(ctx)
		if ev.Background {
			m.statusLabel = fmt.Sprintf("starting %s in background...", ev.ToolName)
		} else {
			m.statusLabel = fmt.Sprintf("running %s...", ev.ToolName)
		}
		m.liveBlock = &transcriptBlock{
			kind:       blockToolCall,
			toolName:   ev.ToolName,
			command:    ev.Command,
			background: ev.Background,
			startedAt:  time.Now(),
			active:     true,
		}

	case agent.EventToolCallEnd:
		if m.liveBlock != nil && m.liveBlock.kind == blockToolCall {
			m.liveBlock.output = ev.Output
			m.liveBlock.exitCode = ev.ExitCode
			if ev.Duration > 0 {
				m.liveBlock.duration = ev.Duration
			} else if !m.liveBlock.startedAt.IsZero() {
				m.liveBlock.duration = time.Since(m.liveBlock.startedAt)
			}
			m.liveBlock.timedOut = ev.TimedOut
			m.liveBlock.background = ev.Background
			m.liveBlock.jobID = ev.JobID
			m.flushLiveBlock(ctx)
		}
		m.statusLabel = "thinking again..."

	case agent.EventAnswerStart:
		m.flushLiveBlock(ctx)
		if m.onEnhancedAnswerStart(ev.Iteration, ctx) {
			return
		}
		m.statusLabel = "answering..."
		m.liveBlock = &transcriptBlock{
			kind:      blockAnswer,
			iteration: ev.Iteration,
			active:    true,
		}

	case agent.EventAnswerDelta:
		if m.onEnhancedAnswerDelta(ev.Text) {
			return
		}
		if m.liveBlock != nil && m.liveBlock.kind == blockAnswer {
			m.liveBlock.text += ev.Text
		}

	case agent.EventAnswerEnd:
		if m.onEnhancedAnswerEnd(ev.HasToolCalls, ctx) {
			return
		}
		// In minimalistic, default, and expanded views, intermediate assistant messages
		// emitted alongside tool_calls ARE shown in place; mark intermediate=true so
		// switching into Enhanced view can still hide them cleanly when summaries exist.
		m.flushInnerChainGroup(ctx)
		if m.liveBlock != nil && m.liveBlock.kind == blockAnswer {
			m.liveBlock.intermediate = ev.HasToolCalls
			m.enhancedAnswerGap = false
			m.flushLiveBlock(ctx)
		}

	case agent.EventSteerInjected:
		if len(m.pendingSteers) > 0 {
			m.pendingSteers = m.pendingSteers[1:]
		}
		wasEnhanced := m.enhancedTurnActive()
		if wasEnhanced {
			m.cancelEnhancedTurn()
		}
		m.commitBlock(transcriptBlock{
			kind: blockUser,
			text: ev.Text,
		}, ctx)
		if wasEnhanced {
			m.beginEnhancedTurn(ev.Text)
		}
		m.statusLabel = "thinking..."

	case agent.EventError:
		m.flushLiveBlock(ctx)
		m.cancelEnhancedTurn()
		errText := "unknown error"
		if ev.Err != nil {
			errText = ev.Err.Error()
		}
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: errText,
		}, ctx)
		m.finishTurn()

	case agent.EventTurnDone:
		m.flushLiveBlock(ctx)
		m.flushInnerChainGroup(ctx)
		if m.onEnhancedTurnDone(ctx) {
			return
		}
		m.cancelEnhancedTurn()
		m.completeTurn(ctx)
	}
}

func (m *App) completeTurn(ctx *termui.Context) {
	m.finishTurn()
	m.saveCurrentSession(ctx)
	if m.agent != nil && m.agent.ShouldAutoCompact() {
		m.startAutoCompaction(ctx)
		return
	}
	m.tryWakeFromBackgroundJobs(ctx)
}

func (m *App) startAutoCompaction(ctx *termui.Context) {
	m.compacting = true
	m.busy = true
	m.statusLabel = "compacting..."
	m.liveBlock = nil

	compactCtx, cancel := context.WithCancel(context.Background())
	m.cancelTurn = cancel

	go func() {
		res, err := m.agent.Compact(compactCtx)
		ctx.Post(compactionDoneMsg{res: res, err: err})
	}()
}

func (m *App) handleCompactionDone(msg compactionDoneMsg, ctx *termui.Context) {
	m.compacting = false
	m.finishTurn()
	if msg.err != nil {
		if msg.err != context.Canceled {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("auto-compaction failed: %v", msg.err),
			}, ctx)
		}
	} else {
		m.commitBlock(transcriptBlock{
			kind: blockCompacted,
		}, ctx)
		m.saveCurrentSession(ctx)
	}
	m.tryWakeFromBackgroundJobs(ctx)
}

func (m *App) finishTurn() {
	m.busy = false
	m.statusLabel = "ready"
	if m.cancelTurn != nil {
		m.cancelTurn()
		m.cancelTurn = nil
	}
	m.steerCh = nil
	m.pendingSteers = nil
	m.input.Placeholder = defaultInputPlaceholder
	m.input.Focus()
}

func (m *App) bottomPanel() string {
	switch m.mode {
	case modeLoginPicker:
		return m.renderLoginPicker()
	case modeModelPicker:
		return m.renderModelPicker()
	case modeEffortPicker:
		return m.renderEffortPicker()
	case modeViewPicker:
		return m.renderViewPicker()
	case modeSettingsPicker:
		return m.renderSettingsPicker()
	case modeSessionPicker:
		return m.renderSessionPicker()
	default:
		if suggestions := m.slashSuggestions(); len(suggestions) > 0 {
			return m.renderSlashSuggestions(suggestions)
		}
		return ""
	}
}

func (m *App) showFooter() bool {
	return m.mode != modeEffortPicker && m.mode != modeViewPicker
}

func formatFooterModelDisplay(modelName string) string {
	prov, slug := llm.SplitModelRef(modelName)
	if slug == "" {
		return modelName
	}
	return prov + "/" + slug
}

// View renders only the live bottom area: active streaming block (if any),
// two horizontal bars framing the prompt/search input, optional bottom panel, and status footer.
func (m *App) View() string {
	barLine := strings.Repeat("─", m.width)
	var bar string
	if m.mode == modeSessionPicker || m.mode == modeSettingsPicker || (m.mode == modeLoginPicker && m.loginStep == loginStepProvider) {
		bar = styleBarInactive.Render(barLine)
	} else {
		bar = styleBarActive.Render(barLine)
	}

	inputRow := indentLines(m.input.View(), " ")
	if m.mode == modeModelPicker {
		inputRow = " " + m.pickerInput.View()
	} else if m.mode == modeLoginPicker && (m.loginStep == loginStepAPIKey || m.loginStep == loginStepOAuthWait) {
		inputRow = " " + m.loginInput.View()
	}

	bottom := m.bottomPanel()

	var footer string
	if m.showFooter() {
		statusPart := m.statusLabel
		if !m.busy && m.agent != nil && !m.agent.HasAPIKey() {
			statusPart = "not logged in"
		}
		modeHint := ""
		switch {
		case m.mode == modeLoginPicker && m.loginStep == loginStepOAuthWait:
			statusPart = m.spinnerView() + " ChatGPT OAuth"
			modeHint = "finish in browser or paste callback URL + Enter · Esc cancel"
		case m.mode == modeLoginPicker && m.loginStep == loginStepAPIKey:
			statusPart = "enter API key"
			modeHint = "paste key · Enter save & verify · Esc back"
		case m.mode == modeLoginPicker:
			statusPart = "login"
			modeHint = "↑/↓ provider · Enter configure · Esc cancel"
		case m.mode == modeModelPicker:
			statusPart = "select model"
			modeHint = "type to search · ↑/↓ select · Tab thinking · Enter confirm · Esc cancel"
		case m.mode == modeSettingsPicker && m.settingsStep == settingsStepThemes:
			statusPart = "select theme"
			modeHint = "↑/↓ select · Enter apply · Esc back"
		case m.mode == modeSettingsPicker:
			statusPart = "settings"
			modeHint = "↑/↓ option · ←/→ value · Enter open/save · Esc cancel"
		case m.mode == modeSessionPicker:
			statusPart = "resume session"
			modeHint = "↑/↓ select · Enter resume · Esc cancel"
		case m.compacting:
			statusPart = m.spinnerView() + " compacting..."
			modeHint = "Esc cancel"
		case m.busy:
			statusPart = m.spinnerView() + " " + m.statusLabel
			modeHint = "Enter steer · Esc cancel"
		case bottom != "":
			modeHint = "↑/↓ select · Tab complete · Enter run · Esc dismiss"
		}
		costUSD := 0.0
		if m.agent != nil {
			costUSD = m.agent.SessionCostUSD()
		}

		leftCompact := " " + styleFooter.Render(statusPart)
		leftFooter := leftCompact
		if modeHint != "" {
			leftFooter = " " + styleFooter.Render(statusPart+"  ·  "+modeHint)
		}

		rightFooter := styleFooter.Render(llm.FormatCost(costUSD)+"  ·  "+formatFooterModelDisplay(m.modelName)+":") +
			renderFooterEffortValue(m.thinkingEffort) +
			styleFooter.Render(" ")

		gap := m.width - lipgloss.Width(leftFooter) - lipgloss.Width(rightFooter)
		if gap < 1 && modeHint != "" {
			leftFooter = leftCompact
			gap = m.width - lipgloss.Width(leftFooter) - lipgloss.Width(rightFooter)
		}
		if gap >= 1 {
			footer = leftFooter + strings.Repeat(" ", gap) + rightFooter
		} else {
			footer = lipgloss.NewStyle().MaxWidth(m.width).Render(rightFooter)
		}
	}

	var chromeParts []string
	if len(m.pendingSteers) > 0 {
		last := m.pendingSteers[len(m.pendingSteers)-1]
		chromeParts = append(chromeParts, lipgloss.NewStyle().MaxWidth(m.width).Render(" "+styleUserPrefix.Render("↳ steering: ")+styleHeaderMeta.Render(last)))
	}
	chromeParts = append(chromeParts, bar, inputRow, bar)
	if bgBar := m.renderBackgroundJobsBar(bar); bgBar != "" {
		chromeParts = append(chromeParts, bgBar)
	}
	if bottom != "" {
		chromeParts = append(chromeParts, bottom)
	}
	if footer != "" {
		chromeParts = append(chromeParts, footer)
	}
	chrome := strings.Join(chromeParts, "\n")

	if m.enhancedTurnActive() && (m.enhanced.holdingAnswer || (m.liveBlock != nil && isInnerChainBlock(m.liveBlock.kind)) || (m.liveBlock == nil && m.busy)) {
		liveStr := m.renderEnhancedLiveLine()
		if liveStr == "" {
			return chrome
		}
		return liveStr + "\n\n" + chrome
	}

	if m.isMinimalisticView() && m.chainGroupStart >= 0 && (m.liveBlock == nil || isInnerChainBlock(m.liveBlock.kind)) {
		var group []transcriptBlock
		if m.chainGroupStart >= 0 && m.chainGroupStart <= len(m.blocks) {
			group = m.blocks[m.chainGroupStart:]
		}
		summary := summarizeInnerChain(group, m.liveBlock, m.busy)
		liveStr := m.renderMinimalisticChain(summary, m.contentWidth(), m.spinnerView())
		if liveStr == "" {
			return chrome
		}
		return liveStr + "\n\n" + chrome
	}
	if m.isMinimalisticView() && m.liveBlock != nil && isInnerChainBlock(m.liveBlock.kind) {
		summary := summarizeInnerChain(nil, m.liveBlock, m.busy)
		liveStr := m.renderMinimalisticChain(summary, m.contentWidth(), m.spinnerView())
		if liveStr == "" {
			return chrome
		}
		return liveStr + "\n\n" + chrome
	}

	if m.liveBlock == nil {
		return chrome
	}

	liveStr := m.renderBlock(m.liveBlock, false)
	if liveStr == "" {
		return chrome
	}
	if m.isMinimalisticView() && m.chainGroupStart >= 0 && m.liveBlock.kind == blockAnswer {
		summary := summarizeInnerChain(m.blocks[m.chainGroupStart:], nil, false)
		if hdr := m.renderMinimalisticChain(summary, m.contentWidth(), m.spinnerView()); hdr != "" {
			liveStr = hdr + "\n\n" + liveStr
		}
	}
	if m.enhancedAnswerGap && m.liveBlock.kind == blockAnswer {
		liveStr = "\n" + liveStr
	}

	// Keep the streaming preview bounded so the live region never exceeds terminal height;
	// the complete block is committed in full to native scrollback when finished.
	chromeLines := strings.Count(chrome, "\n") + 1
	maxLiveRows := m.height - chromeLines - 1
	if maxLiveRows < 3 {
		maxLiveRows = 3
	}
	liveLines := strings.Split(liveStr, "\n")
	if len(liveLines) > maxLiveRows {
		liveLines = liveLines[len(liveLines)-maxLiveRows:]
		liveStr = strings.Join(liveLines, "\n")
	}

	return liveStr + "\n\n" + chrome
}

func indentLines(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}

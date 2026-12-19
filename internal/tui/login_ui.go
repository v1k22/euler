package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/auth"
	"euler/internal/llm"
	"euler/internal/termui"
)

type loginStep int

const (
	loginStepProvider loginStep = iota
	loginStepAPIKey
)

type loginProvider struct {
	id       string
	name     string
	envVar   string
	authType string
	keyURL   string
}

// loginProviders is the extensible registry of providers supported by /login.
var loginProviders = []loginProvider{
	{
		id:       auth.ProviderDeepSeek,
		name:     "DeepSeek",
		envVar:   "DEEPSEEK_API_KEY",
		authType: "API key",
		keyURL:   "https://platform.deepseek.com/api_keys",
	},
	{
		id:       auth.ProviderOpenCodeGo,
		name:     "OpenCode Go",
		envVar:   "OPENCODE_API_KEY",
		authType: "API key",
		keyURL:   "https://opencode.ai/auth",
	},
}

type loginVerifiedMsg struct {
	providerID   string
	providerName string
	models       []llm.ModelInfo
	err          error
}

func newLoginKeyInput() termui.TextInput {
	ti := termui.NewTextInput()
	ti.Prompt = "api key ❯ "
	ti.Placeholder = "Paste your DeepSeek API key and press Enter..."
	ti.PromptStyle = styleUserPrefix
	ti.TextStyle = styleAnswerBody
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(colorSubtle)
	ti.CursorStyle = styleUserPrefix
	ti.EchoMask = '•'
	ti.CharLimit = 512
	ti.Blur()
	return ti
}

// SetAuthStore binds persistent API key storage (~/.euler/auth.json) to the TUI.
func (m *App) SetAuthStore(store *auth.Store) {
	m.authStore = store
}

func (m *App) providerStatus(p loginProvider) auth.Status {
	if m.authStore != nil {
		return m.authStore.ProviderStatus(p.id, p.envVar)
	}
	if m.agent != nil && m.agent.HasProviderAPIKey(p.id) {
		return auth.Status{Configured: true, Source: "env: " + p.envVar}
	}
	return auth.Status{}
}

func (m *App) handleLoginCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		query := strings.ToLower(fields[1])
		for i, p := range loginProviders {
			if p.id == query || strings.EqualFold(p.name, query) || (p.id == auth.ProviderOpenCodeGo && query == "opencode") {
				m.loginIdx = i
				m.enterLoginAPIKeyStep()
				return
			}
		}
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("unknown provider %q (available: deepseek, opencode-go)", fields[1]),
		}, ctx)
		return
	}

	m.loginIdx = 0
	m.loginStep = loginStepProvider
	m.loginInput.SetValue("")
	m.loginInput.Blur()
	m.mode = modeLoginPicker
	m.input.Blur()
}

func (m *App) enterLoginAPIKeyStep() {
	p := loginProviders[m.loginIdx]
	m.loginStep = loginStepAPIKey
	m.loginInput.Prompt = p.id + " key ❯ "
	m.loginInput.Placeholder = fmt.Sprintf("Paste your %s API key and press Enter...", p.name)
	m.loginInput.SetValue("")
	m.loginInput.Focus()
	m.mode = modeLoginPicker
	m.input.Blur()
}

func (m *App) handleLogoutCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	p := loginProviders[0]
	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		query := strings.ToLower(fields[1])
		found := false
		for _, cand := range loginProviders {
			if cand.id == query || strings.EqualFold(cand.name, query) || (cand.id == auth.ProviderOpenCodeGo && query == "opencode") {
				p = cand
				found = true
				break
			}
		}
		if !found {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("unknown provider %q (available: deepseek, opencode-go)", fields[1]),
			}, ctx)
			return
		}
	}

	if m.authStore != nil {
		if err := m.authStore.Delete(p.id); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to remove stored key for %s: %v", p.name, err),
			}, ctx)
			return
		}
		fallbackKey, fallbackSrc := m.authStore.ResolveAPIKey(p.id, p.envVar)
		if m.agent != nil {
			m.agent.SetProviderAPIKey(p.id, fallbackKey)
		}
		if fallbackKey != "" {
			m.commitBlock(transcriptBlock{
				kind: blockSystem,
				text: fmt.Sprintf("Removed stored %s API key from auth.json (still using %s)", p.name, fallbackSrc),
			}, ctx)
			return
		}
	} else if m.agent != nil {
		m.agent.SetProviderAPIKey(p.id, "")
	}

	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Logged out of %s (run /login to configure a new API key)", p.name),
	}, ctx)
}

func (m *App) handleLoginPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	if m.loginStep == loginStepAPIKey {
		switch ev.Type {
		case termui.KeyEsc:
			m.loginInput.SetValue("")
			m.loginInput.Blur()
			m.loginStep = loginStepProvider

		case termui.KeyEnter:
			key := strings.TrimSpace(m.loginInput.Value())
			if key == "" {
				return
			}
			p := loginProviders[m.loginIdx]
			m.loginInput.SetValue("")
			m.loginInput.Blur()
			m.mode = modePrompt
			m.input.Focus()
			m.saveAndVerifyAPIKey(p, key, ctx)

		default:
			m.loginInput.HandleKey(ev)
		}
		return
	}

	// Step 0: provider selection.
	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.input.Focus()

	case termui.KeyUp, termui.KeyCtrlP:
		if len(loginProviders) > 0 {
			m.loginIdx = (m.loginIdx - 1 + len(loginProviders)) % len(loginProviders)
		}

	case termui.KeyDown, termui.KeyCtrlN:
		if len(loginProviders) > 0 {
			m.loginIdx = (m.loginIdx + 1) % len(loginProviders)
		}

	case termui.KeyRune:
		switch ev.Rune {
		case 'q':
			m.mode = modePrompt
			m.input.Focus()
		case 'k':
			if len(loginProviders) > 0 {
				m.loginIdx = (m.loginIdx - 1 + len(loginProviders)) % len(loginProviders)
			}
		case 'j':
			if len(loginProviders) > 0 {
				m.loginIdx = (m.loginIdx + 1) % len(loginProviders)
			}
		}

	case termui.KeyEnter:
		if m.loginIdx >= 0 && m.loginIdx < len(loginProviders) {
			m.enterLoginAPIKeyStep()
		}
	}
}

func (m *App) saveAndVerifyAPIKey(p loginProvider, key string, ctx *termui.Context) {
	if m.authStore != nil {
		if err := m.authStore.SetAPIKey(p.id, key); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to save %s API key: %v", p.name, err),
			}, ctx)
			return
		}
	}
	if m.agent != nil {
		m.agent.SetProviderAPIKey(p.id, key)
	}

	masked := auth.MaskKey(key)
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Saved %s API key (%s) — verifying...", p.name, masked),
	}, ctx)

	if ctx == nil || m.agent == nil {
		return
	}
	go func() {
		reqCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		models, err := m.agent.ListProviderModels(reqCtx, p.id)
		ctx.Post(loginVerifiedMsg{
			providerID:   p.id,
			providerName: p.name,
			models:       models,
			err:          err,
		})
	}()
}

func (m *App) handleLoginVerified(msg loginVerifiedMsg, ctx *termui.Context) {
	if msg.err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("%s key saved, but verification failed: %v", msg.providerName, msg.err),
		}, ctx)
		return
	}
	if len(msg.models) > 0 {
		m.models = mergeProviderModels(m.models, msg.providerID, msg.models, m.modelName)
		m.syncModelContextWindow()
		m.adjustModelScroll(len(m.filteredModels()))
	}
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Verified %s login (%d models available)", msg.providerName, len(msg.models)),
	}, ctx)
}

func mergeProviderModels(existing []llm.ModelInfo, providerID string, incoming []llm.ModelInfo, currentModel string) []llm.ModelInfo {
	var merged []llm.ModelInfo
	for _, info := range existing {
		p, _ := llm.SplitModelRef(info.ID)
		if p != providerID {
			merged = append(merged, info)
		}
	}
	merged = append(merged, incoming...)
	return ensureModelInList(merged, currentModel)
}

func (m *App) renderLoginPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)

	if m.loginStep == loginStepAPIKey {
		p := loginProviders[m.loginIdx]
		authPath := "~/.euler/auth.json"
		if m.authStore != nil && m.authStore.Path() != "" {
			authPath = m.authStore.Path()
		}
		lines := []string{
			rowStyle.Render(" " + stylePickerTitle.Render(p.name+" · "+p.authType)),
			rowStyle.Render("   " + styleHeaderMeta.Render("Paste your "+p.name+" API key above (saved with 0600 permissions in "+authPath+").")),
			rowStyle.Render("   " + styleHeaderMeta.Render("Get an API key: "+p.keyURL)),
		}
		return strings.Join(lines, "\n")
	}

	lines := []string{
		rowStyle.Render(" " + stylePickerTitle.Render("Select provider to configure:")),
	}
	for i, p := range loginProviders {
		cursor := "   "
		nameText := p.name
		if i == m.loginIdx {
			cursor = " " + styleUserPrefix.Render("❯ ")
			nameText = stylePickerSelected.Render(nameText)
		}
		st := m.providerStatus(p)
		var badge string
		if st.Configured {
			detail := st.Source
			if st.MaskedKey != "" {
				detail += " · " + st.MaskedKey
			}
			badge = stylePickerActiveBadge.Render("✓ " + detail)
		} else {
			badge = styleHeaderMeta.Render("• not configured")
		}
		row := cursor + nameText + "  " + styleHeaderMeta.Render("("+p.authType+")") + "  " + badge
		lines = append(lines, rowStyle.Render(row))
	}
	return strings.Join(lines, "\n")
}

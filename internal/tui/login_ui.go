package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/auth"
	"euler/internal/chatgpt"
	"euler/internal/llm"
	"euler/internal/termui"
)

type loginStep int

const (
	loginStepProvider loginStep = iota
	loginStepAPIKey
	loginStepOAuthWait
)

type loginProvider struct {
	id       string
	name     string
	envVar   string
	authType string
	isOAuth  bool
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
	{
		id:       llm.ProviderChatGPT,
		name:     "ChatGPT (Plus / Pro)",
		authType: "OAuth",
		isOAuth:  true,
		keyURL:   "https://chatgpt.com/#settings/Usage",
	},
}

type loginVerifiedMsg struct {
	providerID   string
	providerName string
	models       []llm.ModelInfo
	err          error
}

type chatgptOAuthURLMsg struct {
	url           string
	browserOpened bool
}

type chatgptOAuthDoneMsg struct {
	models []llm.ModelInfo
	err    error
}

type chatgptLogoutDoneMsg struct {
	err error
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
	ti.CharLimit = 2048
	ti.Blur()
	return ti
}

// SetAuthStore binds persistent API key storage (~/.euler/auth.json) to the TUI.
func (m *App) SetAuthStore(store *auth.Store) {
	m.authStore = store
}

// SetChatGPTProfile binds the local Sign-in-with-ChatGPT OAuth profile (~/.euler/chatgpt).
func (m *App) SetChatGPTProfile(p *chatgpt.Profile) {
	m.chatgptProfile = p
}

func (m *App) providerStatus(p loginProvider) auth.Status {
	if p.isOAuth && p.id == llm.ProviderChatGPT {
		if m.chatgptProfile != nil && m.chatgptProfile.IsLoggedIn() {
			return auth.Status{Configured: true, Source: "OAuth (~/.euler/chatgpt)"}
		}
		if m.agent != nil && m.agent.HasProviderAPIKey(p.id) {
			return auth.Status{Configured: true, Source: "OAuth"}
		}
		return auth.Status{}
	}
	if m.authStore != nil {
		return m.authStore.ProviderStatus(p.id, p.envVar)
	}
	if m.agent != nil && m.agent.HasProviderAPIKey(p.id) {
		return auth.Status{Configured: true, Source: "env: " + p.envVar}
	}
	return auth.Status{}
}

func matchLoginProvider(query string) (int, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	for i, p := range loginProviders {
		if p.id == q || strings.EqualFold(p.name, q) {
			return i, true
		}
		if p.id == auth.ProviderOpenCodeGo && q == "opencode" {
			return i, true
		}
		if p.id == llm.ProviderChatGPT && (q == "openai" || q == "chatgpt-plus" || q == "plus") {
			return i, true
		}
	}
	return -1, false
}

func (m *App) handleLoginCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		if idx, ok := matchLoginProvider(fields[1]); ok {
			m.loginIdx = idx
			if loginProviders[idx].isOAuth {
				m.startChatGPTLogin(ctx)
			} else {
				m.enterLoginAPIKeyStep()
			}
			return
		}
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("unknown provider %q (available: deepseek, opencode-go, chatgpt)", fields[1]),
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

func (m *App) cancelChatGPTLogin() {
	if m.oauthCancel != nil {
		m.oauthCancel()
		m.oauthCancel = nil
	}
	m.oauthManualCh = nil
	m.oauthBrowserOpen = false
	m.oauthURLShown = false
}

func tryOpenBrowser(link string) bool {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", link)
	case "darwin":
		cmd = exec.Command("open", link)
	default:
		// Only launch xdg-open on Linux when a GUI display is available (avoids hanging/noise on SSH).
		if strings.TrimSpace(os.Getenv("DISPLAY")) == "" && strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) == "" {
			return false
		}
		cmd = exec.Command("xdg-open", link)
	}
	return cmd.Start() == nil
}

func (m *App) startChatGPTLogin(ctx *termui.Context) {
	if m.chatgptProfile == nil {
		prof, err := chatgpt.Open("default")
		if err != nil {
			m.mode = modePrompt
			m.input.Focus()
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to initialize ChatGPT profile: %v", err),
			}, ctx)
			return
		}
		m.chatgptProfile = prof
	}

	m.cancelChatGPTLogin()
	oauthCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	manualCh := make(chan string, 1)
	m.oauthCancel = cancel
	m.oauthManualCh = manualCh
	m.oauthBrowserOpen = false
	m.oauthURLShown = false

	m.loginStep = loginStepOAuthWait
	m.loginInput.Prompt = "callback ❯ "
	m.loginInput.Placeholder = "Waiting for browser callback (or paste http://127.0.0.1:... URL + Enter)..."
	m.loginInput.SetValue("")
	m.loginInput.Focus()
	m.mode = modeLoginPicker
	m.input.Blur()

	prof := m.chatgptProfile
	ag := m.agent
	go func() {
		defer cancel()
		err := prof.LoginWithManualCallback(oauthCtx, func(link string) error {
			opened := tryOpenBrowser(link)
			if ctx != nil {
				ctx.Post(chatgptOAuthURLMsg{url: link, browserOpened: opened})
			}
			return nil
		}, manualCh)
		if err != nil {
			if ctx != nil {
				ctx.Post(chatgptOAuthDoneMsg{err: err})
			}
			return
		}
		var models []llm.ModelInfo
		if ag != nil {
			fetchCtx, fetchCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer fetchCancel()
			models, err = ag.ListProviderModels(fetchCtx, llm.ProviderChatGPT)
		}
		if ctx != nil {
			ctx.Post(chatgptOAuthDoneMsg{models: models, err: err})
		}
	}()
}

func (m *App) handleChatGPTOAuthURL(msg chatgptOAuthURLMsg, ctx *termui.Context) {
	if m.mode != modeLoginPicker || m.loginStep != loginStepOAuthWait {
		return
	}
	m.oauthBrowserOpen = msg.browserOpened
	m.oauthURLShown = true
	if ctx != nil {
		// Commit the temporary OAuth URL directly to terminal output without adding it
		// to m.blocks or persisted session history so temporary tokens/state stay ephemeral.
		var lines []string
		lines = append(lines, indentBlock(stylePickerTitle.Render("Sign in with ChatGPT (Plus / Pro)")))
		if msg.browserOpened {
			lines = append(lines, indentBlock(styleHeaderMeta.Render("Opened sign-in link in your browser (expires in 5 minutes). If needed, open manually:")))
		} else {
			lines = append(lines, indentBlock(styleHeaderMeta.Render("Open this temporary link privately in your browser (expires in 5 minutes; do not share it):")))
		}
		lines = append(lines, " "+msg.url)
		lines = append(lines, indentBlock(styleHeaderMeta.Render("On a remote SSH machine: after signing in, copy the full http://127.0.0.1:... callback URL from your browser address bar and paste it below.")))
		ctx.Commit(strings.Join(lines, "\n") + "\n\n")
	}
}

func (m *App) handleChatGPTOAuthDone(msg chatgptOAuthDoneMsg, ctx *termui.Context) {
	if m.loginStep == loginStepOAuthWait {
		m.loginInput.SetValue("")
		m.loginInput.Blur()
		m.loginStep = loginStepProvider
		m.mode = modePrompt
		m.input.Focus()
	}
	m.cancelChatGPTLogin()

	if msg.err != nil {
		if msg.err == context.Canceled {
			m.commitBlock(transcriptBlock{
				kind: blockSystem,
				text: "Cancelled ChatGPT sign-in.",
			}, ctx)
			return
		}
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("ChatGPT sign-in failed: %v", msg.err),
		}, ctx)
		return
	}

	if len(msg.models) > 0 {
		m.models = mergeProviderModels(m.models, llm.ProviderChatGPT, msg.models, m.modelName)
		m.catalogLoaded = true
		m.syncModelContextWindow()
		m.adjustModelScroll(len(m.filteredModels()))
		m.saveCatalogAsync(m.models)
	}
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("ChatGPT plan access granted (%d models available — open /model to select chatgpt/*)", len(msg.models)),
	}, ctx)
}

func (m *App) handleChatGPTLogoutDone(msg chatgptLogoutDoneMsg, ctx *termui.Context) {
	if msg.err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("ChatGPT logout warning: %v", msg.err),
		}, ctx)
		return
	}
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: "Logged out of ChatGPT (Plus / Pro). Remote refresh token revoked.",
	}, ctx)
}

func (m *App) handleLogoutCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	p := loginProviders[0]
	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		idx, ok := matchLoginProvider(fields[1])
		if !ok {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("unknown provider %q (available: deepseek, opencode-go, chatgpt)", fields[1]),
			}, ctx)
			return
		}
		p = loginProviders[idx]
	}

	if p.isOAuth && p.id == llm.ProviderChatGPT {
		if m.chatgptProfile == nil || !m.chatgptProfile.IsLoggedIn() {
			m.commitBlock(transcriptBlock{
				kind: blockSystem,
				text: "ChatGPT (Plus / Pro) is not currently signed in.",
			}, ctx)
			return
		}
		m.models = removeProviderModels(m.models, llm.ProviderChatGPT, m.modelName)
		prof := m.chatgptProfile
		if ctx == nil {
			err := prof.Logout(context.Background())
			m.handleChatGPTLogoutDone(chatgptLogoutDoneMsg{err: err}, ctx)
			return
		}
		m.commitBlock(transcriptBlock{
			kind: blockSystem,
			text: "Signing out of ChatGPT (revoking refresh token)...",
		}, ctx)
		go func() {
			reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := prof.Logout(reqCtx)
			ctx.Post(chatgptLogoutDoneMsg{err: err})
		}()
		return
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
	if m.loginStep == loginStepOAuthWait {
		switch ev.Type {
		case termui.KeyEsc:
			m.cancelChatGPTLogin()
			m.loginInput.SetValue("")
			m.loginInput.Blur()
			m.loginStep = loginStepProvider
			m.mode = modePrompt
			m.input.Focus()
			m.commitBlock(transcriptBlock{
				kind: blockSystem,
				text: "Cancelled ChatGPT sign-in.",
			}, ctx)

		case termui.KeyEnter:
			raw := strings.TrimSpace(m.loginInput.Value())
			if raw == "" || m.oauthManualCh == nil {
				return
			}
			m.loginInput.SetValue("")
			select {
			case m.oauthManualCh <- raw:
			default:
			}

		default:
			m.loginInput.HandleKey(ev)
		}
		return
	}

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
			if loginProviders[m.loginIdx].isOAuth {
				m.startChatGPTLogin(ctx)
			} else {
				m.enterLoginAPIKeyStep()
			}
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
		m.catalogLoaded = true
		m.syncModelContextWindow()
		m.adjustModelScroll(len(m.filteredModels()))
		m.saveCatalogAsync(m.models)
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

func removeProviderModels(existing []llm.ModelInfo, providerID string, currentModel string) []llm.ModelInfo {
	var kept []llm.ModelInfo
	for _, info := range existing {
		p, _ := llm.SplitModelRef(info.ID)
		if p != providerID {
			kept = append(kept, info)
		}
	}
	return ensureModelInList(kept, currentModel)
}

func (m *App) renderLoginPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)

	if m.loginStep == loginStepOAuthWait {
		lines := []string{
			rowStyle.Render(" " + m.spinnerView() + " " + stylePickerTitle.Render("Waiting for ChatGPT (Plus / Pro) OAuth sign-in...")),
			rowStyle.Render("   " + styleHeaderMeta.Render("Local machine: finish in browser (callback hits 127.0.0.1 automatically).")),
			rowStyle.Render("   " + styleHeaderMeta.Render("Remote SSH: paste the final http://127.0.0.1:... callback URL above and press Enter. Press Esc to cancel.")),
		}
		return strings.Join(lines, "\n")
	}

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

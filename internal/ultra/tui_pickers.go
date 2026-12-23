package ultra

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/llm"
	"euler/internal/settings"
	"euler/internal/termui"
	"euler/internal/theme"
)

const (
	ultraMaxVisibleThemes = 7
	ultraMaxVisibleModels = 5
)

func (m *ultraTUI) openThemePicker() {
	dir, _ := theme.DefaultDir()
	if dir != "" {
		_ = theme.EnsureBuiltinFiles(dir)
	}
	m.themeItems = theme.List(dir)
	m.themeIdx = 0
	m.themeScroll = 0
	active := theme.NormalizeName(m.styles.theme.Name)
	for i, info := range m.themeItems {
		if strings.EqualFold(info.Name, active) {
			m.themeIdx = i
			break
		}
	}
	m.adjustUltraThemeScroll()
	m.mode = tuiModeThemePicker
	m.slashDismissed = true
	m.input.Blur()
}

func (m *ultraTUI) adjustUltraThemeScroll() {
	if len(m.themeItems) <= ultraMaxVisibleThemes {
		m.themeScroll = 0
		return
	}
	if m.themeIdx < m.themeScroll {
		m.themeScroll = m.themeIdx
	} else if m.themeIdx >= m.themeScroll+ultraMaxVisibleThemes {
		m.themeScroll = m.themeIdx - ultraMaxVisibleThemes + 1
	}
}

func (m *ultraTUI) handleThemePickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.closeSliderPicker()
	case termui.KeyUp, termui.KeyCtrlP:
		if len(m.themeItems) > 0 {
			m.themeIdx = (m.themeIdx - 1 + len(m.themeItems)) % len(m.themeItems)
			m.adjustUltraThemeScroll()
		}
	case termui.KeyDown, termui.KeyCtrlN:
		if len(m.themeItems) > 0 {
			m.themeIdx = (m.themeIdx + 1) % len(m.themeItems)
			m.adjustUltraThemeScroll()
		}
	case termui.KeyHome:
		m.themeIdx = 0
		m.adjustUltraThemeScroll()
	case termui.KeyEnd:
		if len(m.themeItems) > 0 {
			m.themeIdx = len(m.themeItems) - 1
			m.adjustUltraThemeScroll()
		}
	case termui.KeyEnter:
		if len(m.themeItems) == 0 {
			m.closeSliderPicker()
			return
		}
		chosen := m.themeItems[m.themeIdx].Name
		m.closeSliderPicker()
		m.handleThemeCommand(chosen, ctx)
	case termui.KeyRune:
		switch ev.Rune {
		case 'k', 'K':
			if len(m.themeItems) > 0 {
				m.themeIdx = (m.themeIdx - 1 + len(m.themeItems)) % len(m.themeItems)
				m.adjustUltraThemeScroll()
			}
		case 'j', 'J':
			if len(m.themeItems) > 0 {
				m.themeIdx = (m.themeIdx + 1) % len(m.themeItems)
				m.adjustUltraThemeScroll()
			}
		}
	}
}

func ultraRenderThemeSwatches(t theme.Theme) string {
	mode := theme.NormalizeMode(t.Mode)
	colors := []theme.ColorSpec{t.User, t.Accent, t.Tool, t.AnswerHeader}
	parts := make([]string, 0, len(colors))
	for _, c := range colors {
		parts = append(parts, lipgloss.NewStyle().Foreground(c.TerminalColor(mode)).Render("■"))
	}
	return strings.Join(parts, "")
}

func (m *ultraTUI) renderThemePicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	lines := []string{
		rowStyle.Render(" " + m.styles.headerTitle.Render("Themes") + "  " + m.styles.headerMeta.Render("(edit or add *.json in ~/.euler/themes/)")),
	}
	if len(m.themeItems) == 0 {
		lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render("No themes found.")))
		return strings.Join(lines, "\n")
	}

	end := m.themeScroll + ultraMaxVisibleThemes
	if end > len(m.themeItems) {
		end = len(m.themeItems)
	}

	maxName := 0
	for i := m.themeScroll; i < end; i++ {
		if l := len(m.themeItems[i].Name); l > maxName {
			maxName = l
		}
	}
	nameCol := max(maxName+3, 16)
	activeName := theme.NormalizeName(m.styles.theme.Name)

	for i := m.themeScroll; i < end; i++ {
		info := m.themeItems[i]
		cursor := "   "
		nameText := info.Name
		if i == m.themeIdx {
			cursor = " " + m.styles.userPrefix.Render("❯ ")
			nameText = m.styles.pickerSelected.Render(nameText)
		}
		pad := strings.Repeat(" ", max(nameCol-len(info.Name), 1))
		swatches := ultraRenderThemeSwatches(info.Theme)
		modeTag := m.styles.headerMeta.Render("[" + theme.NormalizeMode(info.Theme.Mode) + "]")
		curTag := ""
		if strings.EqualFold(info.Name, activeName) {
			curTag = " " + m.styles.okBadge.Render("(current)")
		}
		desc := ""
		if info.Description != "" {
			desc = "  " + m.styles.headerMeta.Render(info.Description)
		}
		row := cursor + swatches + " " + nameText + pad + modeTag + curTag + desc
		lines = append(lines, rowStyle.Render(row))
	}

	if len(m.themeItems) > ultraMaxVisibleThemes {
		lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render(fmt.Sprintf("%d/%d · ↑/↓ scroll · Enter apply · Esc back", m.themeIdx+1, len(m.themeItems)))))
	} else {
		lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render("↑/↓ select · Enter apply · Esc back")))
	}
	return strings.Join(lines, "\n")
}

// --- Searchable /model picker ---

func (m *ultraTUI) loadUltraModelCatalog() []llm.ModelInfo {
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
	return llm.SortModelsForDisplay(models)
}

func (m *ultraTUI) openModelPicker() {
	m.modelItems = m.loadUltraModelCatalog()
	m.modelQuery = ""
	m.modelIdx = 0
	m.modelScroll = 0

	ag := m.activeAgentInfo(m.activeAgent)
	activeNorm := llm.NormalizeModelID(ag.Model)
	if activeNorm == "" {
		activeNorm = llm.NormalizeModelID(DefaultModel)
	}
	filtered := m.filteredUltraModels()
	for i, info := range filtered {
		if llm.NormalizeModelID(info.ID) == activeNorm {
			m.modelIdx = i
			break
		}
	}
	m.adjustUltraModelScroll(len(filtered))
	m.mode = tuiModeModelPicker
	m.slashDismissed = true
	m.input.Blur()
}

func (m *ultraTUI) filteredUltraModels() []llm.ModelInfo {
	q := strings.ToLower(strings.TrimSpace(m.modelQuery))
	if q == "" {
		return m.modelItems
	}
	tokens := strings.Fields(q)
	var out []llm.ModelInfo
	for _, info := range m.modelItems {
		hay := strings.ToLower(info.ID + " " + info.Name + " " + info.Provider)
		ok := true
		for _, tok := range tokens {
			if !strings.Contains(hay, tok) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, info)
		}
	}
	return out
}

func (m *ultraTUI) adjustUltraModelScroll(n int) {
	if n <= ultraMaxVisibleModels {
		m.modelScroll = 0
		if m.modelIdx >= n && n > 0 {
			m.modelIdx = n - 1
		}
		if m.modelIdx < 0 {
			m.modelIdx = 0
		}
		return
	}
	if m.modelIdx < 0 {
		m.modelIdx = 0
	}
	if m.modelIdx >= n {
		m.modelIdx = n - 1
	}
	if m.modelIdx < m.modelScroll {
		m.modelScroll = m.modelIdx
	} else if m.modelIdx >= m.modelScroll+ultraMaxVisibleModels {
		m.modelScroll = m.modelIdx - ultraMaxVisibleModels + 1
	}
}

func (m *ultraTUI) handleModelPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	filtered := m.filteredUltraModels()
	switch ev.Type {
	case termui.KeyEsc:
		m.closeSliderPicker()
	case termui.KeyUp, termui.KeyCtrlP:
		if len(filtered) > 0 {
			m.modelIdx = (m.modelIdx - 1 + len(filtered)) % len(filtered)
			m.adjustUltraModelScroll(len(filtered))
		}
	case termui.KeyDown, termui.KeyCtrlN:
		if len(filtered) > 0 {
			m.modelIdx = (m.modelIdx + 1) % len(filtered)
			m.adjustUltraModelScroll(len(filtered))
		}
	case termui.KeyBackspace:
		if len(m.modelQuery) > 0 {
			r := []rune(m.modelQuery)
			m.modelQuery = string(r[:len(r)-1])
			m.modelIdx = 0
			m.modelScroll = 0
		}
	case termui.KeyCtrlU:
		m.modelQuery = ""
		m.modelIdx = 0
		m.modelScroll = 0
	case termui.KeyEnter:
		if len(filtered) == 0 || m.modelIdx >= len(filtered) {
			m.closeSliderPicker()
			return
		}
		chosen := filtered[m.modelIdx].ID
		m.closeSliderPicker()
		m.handleModelCommand(chosen, ctx)
	case termui.KeyRune:
		m.modelQuery += string(ev.Rune)
		m.modelIdx = 0
		m.modelScroll = 0
	}
}

func (m *ultraTUI) renderModelPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	ag := m.activeAgentInfo(m.activeAgent)
	filtered := m.filteredUltraModels()
	m.adjustUltraModelScroll(len(filtered))

	searchText := m.modelQuery
	if searchText == "" {
		searchText = m.styles.headerMeta.Render("type to filter...")
	}
	lines := []string{
		rowStyle.Render(" " + m.styles.headerTitle.Render("Models · "+tuiAgentLabel(ag)) + "  " + m.styles.headerMeta.Render("Filter: ") + searchText),
	}
	if len(filtered) == 0 {
		lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render("No matching models.")))
		return strings.Join(lines, "\n")
	}

	end := m.modelScroll + ultraMaxVisibleModels
	if end > len(filtered) {
		end = len(filtered)
	}
	activeNorm := llm.NormalizeModelID(ag.Model)
	if activeNorm == "" {
		activeNorm = llm.NormalizeModelID(DefaultModel)
	}

	for i := m.modelScroll; i < end; i++ {
		info := filtered[i]
		cursor := "   "
		idText := info.ID
		if i == m.modelIdx {
			cursor = " " + m.styles.userPrefix.Render("❯ ")
			idText = m.styles.pickerSelected.Render(idText)
		}
		meta := ""
		if info.ContextWindow > 0 {
			meta += "  " + settings.FormatTokensCompact(info.ContextWindow)
		}
		if llm.NormalizeModelID(info.ID) == activeNorm {
			meta += " " + m.styles.okBadge.Render("(current)")
		}
		lines = append(lines, rowStyle.Render(cursor+idText+m.styles.headerMeta.Render(meta)))
	}
	lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render(fmt.Sprintf("%d/%d · ↑/↓ select · type to search · Enter apply · Esc back", m.modelIdx+1, len(filtered)))))
	return strings.Join(lines, "\n")
}

// --- Interactive /settings picker & shorthand handler ---

const (
	ultraSettingHandoffVisibleKey = "handoff-visible"
	ultraSettingImportSkillsKey   = "import-skills"
	ultraSettingThemesKey         = "themes"
)

type ultraSettingItem struct {
	key         string
	description string
	formatValue func(s settings.Settings) string
	cycle       func(m *ultraTUI, s *settings.Settings, delta int)
	opensThemes bool
}

var ultraSettingItems = []ultraSettingItem{
	{
		key:         ultraSettingHandoffVisibleKey,
		description: "Show full handoff message body in peer blocks (false = compact 1-line ⇄ peer only)",
		formatValue: func(s settings.Settings) string {
			return strconv.FormatBool(s.HandoffVisible)
		},
		cycle: func(_ *ultraTUI, s *settings.Settings, _ int) {
			s.HandoffVisible = !s.HandoffVisible
		},
	},
	{
		key:         ultraSettingImportSkillsKey,
		description: "Import skills from other harnesses (Pi, Claude, Codex, OpenCode, AGY); false = ~/.euler/skills only",
		formatValue: func(s settings.Settings) string {
			return strconv.FormatBool(s.ImportSkills)
		},
		cycle: func(_ *ultraTUI, s *settings.Settings, _ int) {
			s.ImportSkills = !s.ImportSkills
		},
	},
	{
		key:         ultraSettingThemesKey,
		description: "Color themes (Enter to open list; edit JSON files in ~/.euler/themes/)",
		opensThemes: true,
		formatValue: func(s settings.Settings) string {
			return theme.NormalizeName(s.Theme) + " ▸"
		},
		cycle: func(_ *ultraTUI, s *settings.Settings, delta int) {
			dir, _ := theme.DefaultDir()
			if dir != "" {
				_ = theme.EnsureBuiltinFiles(dir)
			}
			list := theme.List(dir)
			if len(list) == 0 {
				s.Theme = theme.DefaultName
				return
			}
			cur := theme.NormalizeName(s.Theme)
			idx := 0
			for i, info := range list {
				if info.Name == cur {
					idx = i
					break
				}
			}
			next := (idx + delta + len(list)) % len(list)
			s.Theme = list[next].Name
		},
	},
}

func (m *ultraTUI) openSettingsPicker() {
	m.settingsDraft = m.userSettings
	m.settingsIdx = 0
	m.mode = tuiModeSettingsPicker
	m.slashDismissed = true
	m.input.Blur()
}

func (m *ultraTUI) handleSettingsCommand(rest string, ctx *termui.Context) {
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		m.openSettingsPicker()
		return
	}

	key := strings.ToLower(strings.TrimSpace(fields[0]))
	if len(fields) == 1 && (key == ultraSettingThemesKey || key == "theme") {
		m.openThemePicker()
		return
	}

	if len(fields) >= 2 {
		rawVal := fields[1]
		draft := m.userSettings
		switch key {
		case ultraSettingHandoffVisibleKey:
			b, err := settings.ParseBool(rawVal)
			if err != nil {
				if ctx != nil {
					ctx.Commit(m.renderError(err.Error()) + "\n")
				}
				return
			}
			draft.HandoffVisible = b
			m.applyUltraSettings(draft, ctx)
			return

		case ultraSettingImportSkillsKey:
			b, err := settings.ParseBool(rawVal)
			if err != nil {
				if ctx != nil {
					ctx.Commit(m.renderError(err.Error()) + "\n")
				}
				return
			}
			draft.ImportSkills = b
			m.applyUltraSettings(draft, ctx)
			return

		case ultraSettingThemesKey, "theme":
			m.handleThemeCommand(rawVal, ctx)
			return
		}
	}

	if ctx != nil {
		ctx.Commit(m.renderError(fmt.Sprintf("usage: /settings | /settings %s <true|false> | /settings %s <true|false> | /settings %s [name]",
			ultraSettingHandoffVisibleKey, ultraSettingImportSkillsKey, ultraSettingThemesKey)) + "\n")
	}
}

func (m *ultraTUI) handleSettingsPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	n := len(ultraSettingItems)
	if n == 0 {
		m.closeSliderPicker()
		return
	}
	switch ev.Type {
	case termui.KeyEsc:
		m.closeSliderPicker()
	case termui.KeyUp, termui.KeyCtrlP:
		m.settingsIdx = (m.settingsIdx - 1 + n) % n
	case termui.KeyDown, termui.KeyCtrlN:
		m.settingsIdx = (m.settingsIdx + 1) % n
	case termui.KeyLeft:
		ultraSettingItems[m.settingsIdx].cycle(m, &m.settingsDraft, -1)
	case termui.KeyRight, termui.KeyTab:
		ultraSettingItems[m.settingsIdx].cycle(m, &m.settingsDraft, +1)
	case termui.KeyRune:
		switch ev.Rune {
		case 'k', 'K':
			m.settingsIdx = (m.settingsIdx - 1 + n) % n
		case 'j', 'J':
			m.settingsIdx = (m.settingsIdx + 1) % n
		case 'h', 'H':
			ultraSettingItems[m.settingsIdx].cycle(m, &m.settingsDraft, -1)
		case 'l', 'L', ' ':
			ultraSettingItems[m.settingsIdx].cycle(m, &m.settingsDraft, +1)
		}
	case termui.KeyEnter:
		if ultraSettingItems[m.settingsIdx].opensThemes {
			m.openThemePicker()
			return
		}
		draft := m.settingsDraft
		m.closeSliderPicker()
		m.applyUltraSettings(draft, ctx)
	}
}

func (m *ultraTUI) applyUltraSettings(draft settings.Settings, ctx *termui.Context) {
	prev := m.userSettings
	draft.Theme = theme.NormalizeName(draft.Theme)
	m.userSettings = draft
	if m.settingsStore != nil {
		_ = m.settingsStore.Save(draft)
	}

	if draft.Theme != "" && !strings.EqualFold(draft.Theme, theme.NormalizeName(prev.Theme)) {
		loaded := tuiLoadActiveTheme(draft.Theme)
		m.applyTheme(loaded, ctx)
	} else if draft.HandoffVisible != prev.HandoffVisible || draft.ImportSkills != prev.ImportSkills {
		if ctx != nil {
			m.resetAndRenderActive(ctx)
		}
	}

	if ctx != nil {
		ctx.Commit(m.renderNotice(fmt.Sprintf("Settings saved (handoff-visible: %v · import-skills: %v · theme: %s)",
			draft.HandoffVisible, draft.ImportSkills, theme.NormalizeName(draft.Theme))) + "\n")
	}
}

func (m *ultraTUI) renderSettingsPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	lines := []string{
		rowStyle.Render(" " + m.styles.headerTitle.Render("Settings") + "  " + m.styles.headerMeta.Render("(saved to ~/.euler/settings.json)")),
	}

	maxKey := 0
	for _, it := range ultraSettingItems {
		if len(it.key) > maxKey {
			maxKey = len(it.key)
		}
	}
	keyCol := max(maxKey+2, 18)

	for i, it := range ultraSettingItems {
		cursor := "   "
		keyText := it.key
		valText := "[" + it.formatValue(m.settingsDraft) + "]"
		if i == m.settingsIdx {
			cursor = " " + m.styles.userPrefix.Render("❯ ")
			keyText = m.styles.pickerSelected.Render(keyText)
			valText = m.styles.userPrefix.Render(valText)
		} else {
			valText = m.styles.headerMeta.Render(valText)
		}
		pad := strings.Repeat(" ", max(keyCol-len(it.key), 1))
		desc := "  " + m.styles.headerMeta.Render(it.description)
		lines = append(lines, rowStyle.Render(cursor+keyText+pad+valText+desc))
	}
	lines = append(lines, rowStyle.Render("   "+m.styles.headerMeta.Render("↑/↓ select · ←/→ or Space toggle · Enter save/open · Esc cancel")))
	return strings.Join(lines, "\n")
}

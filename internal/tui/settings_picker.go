package tui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/llm"
	"euler/internal/settings"
	"euler/internal/termui"
	"euler/internal/theme"
)

const (
	settingAutoCompactEnabledKey = "auto-compact"
	settingAutoCompactContextKey = "auto-compaction-context"
	settingEnhancedStepsKey      = "enhanced-steps"
	settingEnhancedModelKey      = "enhanced-model"
	settingImportSkillsKey       = "import-skills"
	settingThemesKey             = "themes"

	maxVisibleThemes = 10
)

type settingsStep int

const (
	settingsStepMain settingsStep = iota
	settingsStepThemes
)

var autoCompactPresets = []int{
	100_000,
	200_000,
	300_000,
	500_000,
	750_000,
	900_000,
}

var enhancedStepsPresets = []int{3, 5, 8, 10, 15}

type settingItem struct {
	key         string
	description string
	formatValue func(s settings.Settings) string
	cycle       func(m *App, s *settings.Settings, delta int)
	opensList   bool
}

// settingItems defines the extensible list of options displayed under /settings.
var settingItems = []settingItem{
	{
		key:         settingAutoCompactEnabledKey,
		description: "Auto-compact after run finishes (hard safety limit >95% always active)",
		formatValue: func(s settings.Settings) string {
			return strconv.FormatBool(s.AutoCompact)
		},
		cycle: func(_ *App, s *settings.Settings, _ int) {
			s.AutoCompact = !s.AutoCompact
		},
	},
	{
		key:         settingAutoCompactContextKey,
		description: "Soft auto-compaction context threshold when auto-compact is true (500K default)",
		formatValue: func(s settings.Settings) string {
			return settings.FormatTokens(s.AutoCompactTokens)
		},
		cycle: func(_ *App, s *settings.Settings, delta int) {
			s.AutoCompactTokens = cycleIntPreset(autoCompactPresets, s.AutoCompactTokens, delta)
		},
	},
	{
		key:         settingEnhancedStepsKey,
		description: "Inner-chain steps batched per Enhanced summary call (5 default)",
		formatValue: func(s settings.Settings) string {
			return strconv.Itoa(settings.NormalizeEnhancedSteps(s.EnhancedSteps))
		},
		cycle: func(_ *App, s *settings.Settings, delta int) {
			s.EnhancedSteps = cycleIntPreset(enhancedStepsPresets, settings.NormalizeEnhancedSteps(s.EnhancedSteps), delta)
		},
	},
	{
		key:         settingEnhancedModelKey,
		description: "Model used for Enhanced background summaries (thinking off, deepseek-flash default)",
		formatValue: func(s settings.Settings) string {
			if strings.TrimSpace(s.EnhancedModel) == "" {
				return settings.DefaultEnhancedModel
			}
			return s.EnhancedModel
		},
		cycle: func(m *App, s *settings.Settings, delta int) {
			ids := make([]string, 0, len(m.models)+1)
			seen := make(map[string]bool)
			for _, info := range m.models {
				if info.ID != "" && !seen[info.ID] {
					seen[info.ID] = true
					ids = append(ids, info.ID)
				}
			}
			cur := llm.NormalizeModelID(s.EnhancedModel)
			if cur == "" {
				cur = settings.DefaultEnhancedModel
			}
			if !seen[cur] {
				ids = append(ids, cur)
			}
			if len(ids) == 0 {
				s.EnhancedModel = settings.DefaultEnhancedModel
				return
			}
			idx := 0
			for i, id := range ids {
				if id == cur {
					idx = i
					break
				}
			}
			next := (idx + delta + len(ids)) % len(ids)
			s.EnhancedModel = ids[next]
		},
	},
	{
		key:         settingImportSkillsKey,
		description: "Import skills from other harnesses (Pi, Claude, Codex, OpenCode, AGY); false = ~/.euler/skills only",
		formatValue: func(s settings.Settings) string {
			return strconv.FormatBool(s.ImportSkills)
		},
		cycle: func(_ *App, s *settings.Settings, _ int) {
			s.ImportSkills = !s.ImportSkills
		},
	},
	{
		key:         settingThemesKey,
		description: "Color themes (Enter to open list; edit JSON files in ~/.euler/themes/)",
		opensList:   true,
		formatValue: func(s settings.Settings) string {
			return theme.NormalizeName(s.Theme) + " ▸"
		},
		cycle: func(m *App, s *settings.Settings, delta int) {
			list := theme.List(m.themesDir)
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

func cycleIntPreset(presets []int, cur, delta int) int {
	idx := 0
	bestDiff := -1
	for i, preset := range presets {
		diff := preset - cur
		if diff < 0 {
			diff = -diff
		}
		if bestDiff < 0 || diff < bestDiff {
			bestDiff = diff
			idx = i
		}
	}
	next := (idx + delta + len(presets)) % len(presets)
	return presets[next]
}

func (m *App) openThemesList() {
	m.themeItems = theme.List(m.themesDir)
	m.themeIdx = 0
	m.themeScroll = 0
	active := theme.NormalizeName(m.settingsDraft.Theme)
	if active == "" {
		active = theme.NormalizeName(m.userSettings.Theme)
	}
	for i, info := range m.themeItems {
		if info.Name == active {
			m.themeIdx = i
			break
		}
	}
	m.adjustThemeScroll()
	m.settingsStep = settingsStepThemes
}

func (m *App) adjustThemeScroll() {
	if len(m.themeItems) <= maxVisibleThemes {
		m.themeScroll = 0
		return
	}
	if m.themeIdx < m.themeScroll {
		m.themeScroll = m.themeIdx
	} else if m.themeIdx >= m.themeScroll+maxVisibleThemes {
		m.themeScroll = m.themeIdx - maxVisibleThemes + 1
	}
}

func (m *App) handleSettingsCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) == 2 {
		key := strings.ToLower(fields[1])
		if key == settingThemesKey || key == "theme" {
			m.settingsDraft = m.userSettings
			m.mode = modeSettingsPicker
			m.input.Blur()
			m.openThemesList()
			return
		}
	}

	if len(fields) >= 3 {
		key := strings.ToLower(fields[1])
		rawVal := fields[2]
		draft := m.userSettings

		switch key {
		case settingAutoCompactEnabledKey:
			b, err := settings.ParseBool(rawVal)
			if err != nil {
				m.commitBlock(transcriptBlock{kind: blockError, text: err.Error()}, ctx)
				return
			}
			draft.AutoCompact = b
			m.applySettings(draft, ctx)
			return

		case settingAutoCompactContextKey:
			val, err := settings.ParseTokens(rawVal)
			if err != nil {
				m.commitBlock(transcriptBlock{kind: blockError, text: err.Error()}, ctx)
				return
			}
			draft.AutoCompactTokens = val
			m.applySettings(draft, ctx)
			return

		case settingEnhancedStepsKey:
			val, err := settings.ParseEnhancedSteps(rawVal)
			if err != nil {
				m.commitBlock(transcriptBlock{kind: blockError, text: err.Error()}, ctx)
				return
			}
			draft.EnhancedSteps = val
			m.applySettings(draft, ctx)
			return

		case settingEnhancedModelKey:
			modelID := llm.NormalizeModelID(rawVal)
			if modelID == "" {
				m.commitBlock(transcriptBlock{kind: blockError, text: "enhanced-model cannot be empty"}, ctx)
				return
			}
			draft.EnhancedModel = modelID
			m.applySettings(draft, ctx)
			return

		case settingImportSkillsKey:
			b, err := settings.ParseBool(rawVal)
			if err != nil {
				m.commitBlock(transcriptBlock{kind: blockError, text: err.Error()}, ctx)
				return
			}
			draft.ImportSkills = b
			m.applySettings(draft, ctx)
			return

		case settingThemesKey, "theme":
			loaded, err := theme.Load(m.themesDir, rawVal)
			if err != nil {
				m.commitBlock(transcriptBlock{kind: blockError, text: err.Error()}, ctx)
				return
			}
			draft.Theme = loaded.Name
			m.applySettings(draft, ctx)
			return
		}
	}

	if len(fields) >= 2 {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("usage: /settings | /settings %s <true|false> | /settings %s <200K|500K|...> | /settings %s <1..50> | /settings %s <model-id> | /settings %s <true|false> | /settings %s [name]",
				settingAutoCompactEnabledKey, settingAutoCompactContextKey, settingEnhancedStepsKey, settingEnhancedModelKey, settingImportSkillsKey, settingThemesKey),
		}, ctx)
		return
	}

	// Open borderless bottom /settings panel.
	m.settingsDraft = m.userSettings
	m.settingsIdx = 0
	m.settingsStep = settingsStepMain
	m.mode = modeSettingsPicker
	m.input.Blur()
}

func (m *App) handleSettingsPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	if m.settingsStep == settingsStepThemes {
		m.handleThemeListKey(ev, ctx)
		return
	}

	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.input.Focus()

	case termui.KeyUp, termui.KeyCtrlP:
		if len(settingItems) > 0 {
			m.settingsIdx = (m.settingsIdx - 1 + len(settingItems)) % len(settingItems)
		}

	case termui.KeyDown, termui.KeyCtrlN:
		if len(settingItems) > 0 {
			m.settingsIdx = (m.settingsIdx + 1) % len(settingItems)
		}

	case termui.KeyLeft, termui.KeyShiftTab:
		if len(settingItems) > 0 {
			settingItems[m.settingsIdx].cycle(m, &m.settingsDraft, -1)
		}

	case termui.KeyRight, termui.KeyTab:
		if len(settingItems) > 0 {
			settingItems[m.settingsIdx].cycle(m, &m.settingsDraft, 1)
		}

	case termui.KeyRune:
		switch ev.Rune {
		case 'q':
			m.mode = modePrompt
			m.input.Focus()
		case 'k':
			if len(settingItems) > 0 {
				m.settingsIdx = (m.settingsIdx - 1 + len(settingItems)) % len(settingItems)
			}
		case 'j':
			if len(settingItems) > 0 {
				m.settingsIdx = (m.settingsIdx + 1) % len(settingItems)
			}
		case 'h':
			if len(settingItems) > 0 {
				settingItems[m.settingsIdx].cycle(m, &m.settingsDraft, -1)
			}
		case 'l':
			if len(settingItems) > 0 {
				settingItems[m.settingsIdx].cycle(m, &m.settingsDraft, 1)
			}
		}

	case termui.KeyEnter:
		if len(settingItems) > 0 && settingItems[m.settingsIdx].opensList {
			m.openThemesList()
			return
		}
		m.mode = modePrompt
		m.input.Focus()
		m.applySettings(m.settingsDraft, ctx)
	}
}

func (m *App) handleThemeListKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc, termui.KeyLeft:
		m.settingsStep = settingsStepMain

	case termui.KeyUp, termui.KeyCtrlP:
		if len(m.themeItems) > 0 {
			m.themeIdx = (m.themeIdx - 1 + len(m.themeItems)) % len(m.themeItems)
			m.adjustThemeScroll()
		}

	case termui.KeyDown, termui.KeyCtrlN:
		if len(m.themeItems) > 0 {
			m.themeIdx = (m.themeIdx + 1) % len(m.themeItems)
			m.adjustThemeScroll()
		}

	case termui.KeyRune:
		switch ev.Rune {
		case 'q', 'h':
			m.settingsStep = settingsStepMain
		case 'k':
			if len(m.themeItems) > 0 {
				m.themeIdx = (m.themeIdx - 1 + len(m.themeItems)) % len(m.themeItems)
				m.adjustThemeScroll()
			}
		case 'j':
			if len(m.themeItems) > 0 {
				m.themeIdx = (m.themeIdx + 1) % len(m.themeItems)
				m.adjustThemeScroll()
			}
		}

	case termui.KeyEnter:
		if len(m.themeItems) == 0 || m.themeIdx < 0 || m.themeIdx >= len(m.themeItems) {
			m.settingsStep = settingsStepMain
			return
		}
		chosen := m.themeItems[m.themeIdx]
		m.settingsDraft.Theme = chosen.Name
		m.settingsStep = settingsStepMain
		m.mode = modePrompt
		m.input.Focus()
		m.applyThemeChoice(m.settingsDraft, chosen.Name, ctx)
	}
}

func (m *App) applyThemeChoice(next settings.Settings, themeName string, ctx *termui.Context) {
	loaded, err := theme.Load(m.themesDir, themeName)
	if err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("failed to load theme %q: %v", themeName, err),
		}, ctx)
		return
	}
	next.Theme = loaded.Name
	importChanged := next.ImportSkills != m.userSettings.ImportSkills
	m.userSettings = next
	if m.agent != nil {
		m.agent.SetAutoCompact(next.AutoCompact, next.AutoCompactTokens)
	}
	if importChanged {
		m.reloadSkills()
	}
	m.applyActiveTheme(loaded)

	if m.settingsStore != nil {
		if err := m.settingsStore.Save(next); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to save settings: %v", err),
			}, ctx)
			return
		}
	}

	m.rerenderTranscript(ctx)
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Switched theme to %s (edit colors in ~/.euler/themes/%s.json)", loaded.Name, loaded.Name),
	}, ctx)
}

func (m *App) applySettings(next settings.Settings, ctx *termui.Context) {
	importChanged := next.ImportSkills != m.userSettings.ImportSkills
	themeChanged := theme.NormalizeName(next.Theme) != theme.NormalizeName(m.userSettings.Theme)
	next.Theme = theme.NormalizeName(next.Theme)

	var loadedTheme theme.Theme
	if themeChanged {
		var err error
		loadedTheme, err = theme.Load(m.themesDir, next.Theme)
		if err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to load theme %q: %v", next.Theme, err),
			}, ctx)
			return
		}
		next.Theme = loadedTheme.Name
	}

	m.userSettings = next
	if m.agent != nil {
		m.agent.SetAutoCompact(next.AutoCompact, next.AutoCompactTokens)
	}
	if importChanged {
		m.reloadSkills()
	}
	if themeChanged {
		m.applyActiveTheme(loadedTheme)
	}
	if m.settingsStore != nil {
		if err := m.settingsStore.Save(next); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to save settings: %v", err),
			}, ctx)
			return
		}
	}
	if themeChanged {
		m.rerenderTranscript(ctx)
	}
	msg := fmt.Sprintf("Updated settings: %s=%v, %s=%s, %s=%d, %s=%s, %s=%v, theme=%s",
		settingAutoCompactEnabledKey, next.AutoCompact,
		settingAutoCompactContextKey, settings.FormatTokens(next.AutoCompactTokens),
		settingEnhancedStepsKey, settings.NormalizeEnhancedSteps(next.EnhancedSteps),
		settingEnhancedModelKey, next.EnhancedModel,
		settingImportSkillsKey, next.ImportSkills,
		next.Theme)
	if importChanged {
		msg += fmt.Sprintf(" (%d skills loaded)", len(m.skills))
	}
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: msg,
	}, ctx)
}

func (m *App) renderSettingsPicker() string {
	if m.settingsStep == settingsStepThemes {
		return m.renderThemeListPicker()
	}

	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)

	maxKey := 0
	for _, item := range settingItems {
		if len(item.key) > maxKey {
			maxKey = len(item.key)
		}
	}
	keyCol := maxKey + 3
	if keyCol < 24 {
		keyCol = 24
	}

	lines := make([]string, 0, len(settingItems))
	for i, item := range settingItems {
		cursor := "   "
		keyText := item.key
		valText := "[" + item.formatValue(m.settingsDraft) + "]"
		if i == m.settingsIdx {
			cursor = " " + styleUserPrefix.Render("❯ ")
			keyText = stylePickerSelected.Render(keyText)
			valText = styleEffortSelected.Render(valText)
		} else {
			valText = styleHeaderMeta.Render(valText)
		}
		pad := strings.Repeat(" ", keyCol-len(item.key))
		row := cursor + keyText + pad + valText + "   " + styleHeaderMeta.Render(item.description)
		lines = append(lines, rowStyle.Render(row))
	}

	return strings.Join(lines, "\n")
}

func renderThemeSwatches(t theme.Theme) string {
	mode := theme.NormalizeMode(t.Mode)
	colors := []theme.ColorSpec{t.User, t.Accent, t.Tool, t.AnswerHeader}
	parts := make([]string, 0, len(colors))
	for _, c := range colors {
		parts = append(parts, lipgloss.NewStyle().Foreground(c.TerminalColor(mode)).Render("■"))
	}
	return strings.Join(parts, "")
}

func (m *App) renderThemeListPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	var lines []string
	lines = append(lines, rowStyle.Render(" "+stylePickerTitle.Render("Themes")+"  "+styleHeaderMeta.Render("(edit or add *.json in ~/.euler/themes/)")))

	if len(m.themeItems) == 0 {
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render("No themes found.")))
		return strings.Join(lines, "\n")
	}

	end := m.themeScroll + maxVisibleThemes
	if end > len(m.themeItems) {
		end = len(m.themeItems)
	}

	maxName := 0
	for i := m.themeScroll; i < end; i++ {
		if l := len(m.themeItems[i].Name); l > maxName {
			maxName = l
		}
	}
	nameCol := maxName + 3
	if nameCol < 16 {
		nameCol = 16
	}

	activeName := theme.NormalizeName(m.userSettings.Theme)
	for i := m.themeScroll; i < end; i++ {
		info := m.themeItems[i]
		cursor := "   "
		nameText := info.Name
		if i == m.themeIdx {
			cursor = " " + styleUserPrefix.Render("❯ ")
			nameText = stylePickerSelected.Render(nameText)
		}

		activeDot := "  "
		if info.Name == activeName {
			activeDot = stylePickerActiveBadge.Render("● ")
		}

		swatches := renderThemeSwatches(info.Theme)
		modeTag := "[" + theme.NormalizeMode(info.Theme.Mode) + "]"
		meta := modeTag + " " + info.Description
		if info.Source != "" && info.Source != "built-in" {
			meta += " · " + filepath.Base(info.Source)
		}
		if info.Name == activeName {
			meta += " (active)"
		}

		pad := strings.Repeat(" ", nameCol-len(info.Name))
		row := cursor + activeDot + nameText + pad + swatches + "  " + styleHeaderMeta.Render(meta)
		lines = append(lines, rowStyle.Render(row))
	}

	if len(m.themeItems) > maxVisibleThemes {
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render(fmt.Sprintf("Showing %d–%d of %d themes", m.themeScroll+1, end, len(m.themeItems)))))
	}
	return strings.Join(lines, "\n")
}

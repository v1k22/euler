package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/llm"
	"euler/internal/termui"
)

const maxVisibleModels = 5

func newModelSearchInput() termui.TextInput {
	ti := termui.NewTextInput()
	ti.Placeholder = "Search models..."
	ti.Prompt = "model ❯ "
	ti.PromptStyle = styleUserPrefix
	ti.TextStyle = styleUserText
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(colorSubtle)
	ti.CursorStyle = styleUserPrefix
	ti.CharLimit = 128
	ti.Blur()
	return ti
}

func (m *App) handleModelCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		targetModel := fields[1]
		targetEffort := m.thinkingEffort
		if len(fields) >= 3 {
			targetEffort = strings.ToLower(fields[2])
		}
		m.applyModelSelection(targetModel, targetEffort, ctx)
		return
	}

	// Open searchable bottom model picker.
	m.mode = modeModelPicker
	m.pickerEffort = m.thinkingEffort
	m.pickerInput.SetValue("")
	m.pickerInput.Focus()
	m.input.Blur()

	m.pickerIdx = 0
	m.pickerScroll = 0
	for i, info := range m.models {
		if info.ID == m.modelName {
			m.pickerIdx = i
			break
		}
	}
	m.adjustModelScroll(len(m.models))
	if !m.catalogLoaded {
		m.fetchModelsAsync(ctx)
	}
}

func (m *App) filteredModels() []llm.ModelInfo {
	query := strings.ToLower(strings.TrimSpace(m.pickerInput.Value()))
	if query == "" {
		return m.models
	}
	var out []llm.ModelInfo
	for _, info := range m.models {
		if strings.Contains(strings.ToLower(info.ID), query) ||
			strings.Contains(strings.ToLower(info.Name), query) {
			out = append(out, info)
		}
	}
	return out
}

func (m *App) adjustModelScroll(total int) {
	if total <= 0 {
		m.pickerIdx = 0
		m.pickerScroll = 0
		return
	}
	if m.pickerIdx >= total {
		m.pickerIdx = total - 1
	}
	if m.pickerIdx < 0 {
		m.pickerIdx = 0
	}
	if total <= maxVisibleModels {
		m.pickerScroll = 0
		return
	}
	if m.pickerIdx < m.pickerScroll {
		m.pickerScroll = m.pickerIdx
	} else if m.pickerIdx >= m.pickerScroll+maxVisibleModels {
		m.pickerScroll = m.pickerIdx - maxVisibleModels + 1
	}
	maxScroll := total - maxVisibleModels
	if m.pickerScroll > maxScroll {
		m.pickerScroll = maxScroll
	}
	if m.pickerScroll < 0 {
		m.pickerScroll = 0
	}
}

func (m *App) handleModelPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	filtered := m.filteredModels()

	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.pickerInput.Blur()
		m.pickerInput.SetValue("")
		m.input.Focus()
		return

	case termui.KeyUp, termui.KeyCtrlP:
		if len(filtered) > 0 {
			m.pickerIdx = (m.pickerIdx - 1 + len(filtered)) % len(filtered)
			m.adjustModelScroll(len(filtered))
		}
		return

	case termui.KeyDown, termui.KeyCtrlN:
		if len(filtered) > 0 {
			m.pickerIdx = (m.pickerIdx + 1) % len(filtered)
			m.adjustModelScroll(len(filtered))
		}
		return

	case termui.KeyTab:
		m.cyclePickerEffort(1)
		return

	case termui.KeyShiftTab:
		m.cyclePickerEffort(-1)
		return

	case termui.KeyLeft:
		if m.pickerInput.Value() == "" {
			m.cyclePickerEffort(-1)
			return
		}

	case termui.KeyRight:
		if m.pickerInput.Value() == "" {
			m.cyclePickerEffort(1)
			return
		}

	case termui.KeyEnter:
		if len(filtered) > 0 && m.pickerIdx >= 0 && m.pickerIdx < len(filtered) {
			selected := filtered[m.pickerIdx]
			m.mode = modePrompt
			m.pickerInput.Blur()
			m.pickerInput.SetValue("")
			m.input.Focus()
			m.applyModelSelection(selected.ID, m.pickerEffort, ctx)
		}
		return
	}

	prevQuery := m.pickerInput.Value()
	m.pickerInput.HandleKey(ev)
	if m.pickerInput.Value() != prevQuery {
		m.pickerIdx = 0
		m.pickerScroll = 0
		m.adjustModelScroll(len(m.filteredModels()))
	}
}

func (m *App) supportedEffortsForSelected() []string {
	return effortLevels()
}

func (m *App) cyclePickerEffort(delta int) {
	levels := m.supportedEffortsForSelected()
	idx := 0
	for i, lvl := range levels {
		if lvl == m.pickerEffort {
			idx = i
			break
		}
	}
	idx = (idx + delta + len(levels)) % len(levels)
	m.pickerEffort = levels[idx]
}

func (m *App) applyModelSelection(modelID, effort string, ctx *termui.Context) {
	modelID = llm.NormalizeModelID(modelID)
	effort = llm.NormalizeEffort(effort)
	m.modelName = modelID
	m.thinkingEffort = effort
	m.pickerEffort = effort
	m.models = ensureModelInList(m.models, modelID)
	m.agent.SetModel(modelID)
	m.agent.SetThinkingEffort(effort)
	m.syncModelContextWindow()

	// Persist as sticky default model for future new sessions (never overwritten by /resume).
	m.userSettings.DefaultModel = modelID
	if m.settingsStore != nil {
		if err := m.settingsStore.Save(m.userSettings); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to save default model: %v", err),
			}, ctx)
		}
	}

	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Switched model to %s (thinking: %s)", modelID, effort),
	}, ctx)
	m.saveCurrentSession(ctx)
}

func (m *App) renderModelPicker() string {
	filtered := m.filteredModels()
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	var lines []string

	if len(filtered) == 0 {
		query := strings.TrimSpace(m.pickerInput.Value())
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render(fmt.Sprintf("No models matching %q", query))))
	} else {
		start := m.pickerScroll
		if start < 0 {
			start = 0
		}
		end := start + maxVisibleModels
		if end > len(filtered) {
			end = len(filtered)
		}

		maxID := 0
		for i := start; i < end; i++ {
			if l := len(filtered[i].ID); l > maxID {
				maxID = l
			}
		}
		colWidth := maxID + 3
		if colWidth < 20 {
			colWidth = 20
		}

		for i := start; i < end; i++ {
			info := filtered[i]
			cursor := "   "
			label := info.ID
			if i == m.pickerIdx {
				cursor = " " + styleUserPrefix.Render("❯ ")
				label = stylePickerSelected.Render(label)
			}

			activeDot := "  "
			if info.ID == m.modelName {
				activeDot = stylePickerActiveBadge.Render("● ")
			}

			var meta []string
			if info.Name != "" && info.Name != info.ID {
				meta = append(meta, info.Name)
			}
			if info.ContextWindow > 0 {
				meta = append(meta, formatContextWindow(info.ContextWindow))
			}
			if info.ID == m.modelName {
				meta = append(meta, "active")
			}

			pad := strings.Repeat(" ", colWidth-len(info.ID))
			row := cursor + activeDot + label
			if len(meta) > 0 {
				row += pad + styleHeaderMeta.Render(strings.Join(meta, " · "))
			}
			lines = append(lines, rowStyle.Render(row))
		}
	}

	levels := m.supportedEffortsForSelected()
	var effortParts []string
	for _, lvl := range levels {
		if lvl == m.pickerEffort {
			effortParts = append(effortParts, styleEffortSelected.Render("["+lvl+"]"))
		} else {
			effortParts = append(effortParts, styleHeaderMeta.Render(" "+lvl+" "))
		}
	}
	effortRow := "   " + styleHeaderMeta.Render("Thinking: ") + strings.Join(effortParts, " ")
	if len(filtered) > maxVisibleModels {
		effortRow += "   " + styleHeaderMeta.Render(fmt.Sprintf("(%d/%d)", m.pickerIdx+1, len(filtered)))
	}
	lines = append(lines, rowStyle.Render(effortRow))

	return strings.Join(lines, "\n")
}

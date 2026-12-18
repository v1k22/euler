package tui

import (
	"fmt"
	"strings"

	"euler/internal/settings"
	"euler/internal/termui"
)

type viewOption struct {
	mode        string
	label       string
	description string
}

// viewOptions defines the 4 ordered stops on the /views slider controlling how
// the inner chain (thinking & tool calls, excluding final answers) is displayed.
var viewOptions = []viewOption{
	{
		mode:        "enhanced",
		label:       "Enhanced",
		description: "AI 1-line status summaries every N steps (new turns; /settings to configure)",
	},
	{
		mode:        "minimalistic",
		label:       "minimalistic",
		description: "Collapse entire inner chain into one summary line with live counter & total time",
	},
	{
		mode:        "default",
		label:       "default",
		description: "Compact 1-line thoughts and Bash commands with green/red status dots",
	},
	{
		mode:        "expanded",
		label:       "expanded",
		description: "Full thoughts, Bash commands, and tool outputs expanded inline",
	},
}

func viewModeNames() []string {
	out := make([]string, len(viewOptions))
	for i, opt := range viewOptions {
		out[i] = opt.mode
	}
	return out
}

func viewIndex(mode string) int {
	norm := strings.ToLower(strings.TrimSpace(mode))
	for i, opt := range viewOptions {
		if opt.mode == norm {
			return i
		}
	}
	return -1
}

func (m *App) handleViewsCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		idx := viewIndex(fields[1])
		if idx < 0 {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("unknown view %q (valid: %s)", fields[1], strings.Join(viewModeNames(), ", ")),
			}, ctx)
			return
		}
		m.applyViewSelection(viewOptions[idx].mode, ctx)
		return
	}

	idx := viewIndex(m.viewMode)
	if idx < 0 {
		idx = viewIndex(settings.DefaultViewMode)
	}
	m.viewIdx = idx
	m.mode = modeViewPicker
	m.input.Blur()
}

func (m *App) handleViewPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.input.Focus()

	case termui.KeyLeft, termui.KeyShiftTab:
		if m.viewIdx > 0 {
			m.viewIdx--
		}

	case termui.KeyRight, termui.KeyTab:
		if m.viewIdx < len(viewOptions)-1 {
			m.viewIdx++
		}

	case termui.KeyHome:
		m.viewIdx = 0

	case termui.KeyEnd:
		m.viewIdx = len(viewOptions) - 1

	case termui.KeyRune:
		switch ev.Rune {
		case 'q':
			m.mode = modePrompt
			m.input.Focus()
		case 'h':
			if m.viewIdx > 0 {
				m.viewIdx--
			}
		case 'l':
			if m.viewIdx < len(viewOptions)-1 {
				m.viewIdx++
			}
		case '0':
			m.viewIdx = 0
		}

	case termui.KeyEnter:
		if m.viewIdx >= 0 && m.viewIdx < len(viewOptions) {
			chosen := viewOptions[m.viewIdx].mode
			m.mode = modePrompt
			m.input.Focus()
			m.applyViewSelection(chosen, ctx)
		}
	}
}

func (m *App) applyViewSelection(mode string, ctx *termui.Context) {
	prevMode := m.viewMode
	norm := settings.NormalizeViewMode(mode)
	m.viewMode = norm
	m.userSettings.ViewMode = norm
	if m.settingsStore != nil {
		if err := m.settingsStore.Save(m.userSettings); err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to save view setting: %v", err),
			}, ctx)
			return
		}
	}

	if prevMode != norm && len(m.blocks) > 0 {
		m.rerenderTranscript(ctx)
	}

	if ctx != nil {
		notice := transcriptBlock{
			kind: blockSystem,
			text: fmt.Sprintf("Switched view to %s", norm),
		}
		ctx.Commit(m.renderBlock(&notice, false))
	}
}

func (m *App) renderViewPicker() string {
	stops := make([]sliderStop, len(viewOptions))
	for i, opt := range viewOptions {
		stops[i] = sliderStop{
			label:       opt.label,
			description: opt.description,
		}
	}
	return renderSlider(sliderSpec{
		title:       "Set View",
		actionLabel: "View",
		stops:       stops,
		selectedIdx: m.viewIdx,
		currentIdx:  viewIndex(m.viewMode),
		width:       m.width,
	})
}

package tui

import (
	"fmt"
	"strings"

	"euler/internal/termui"
)

type effortOption struct {
	level       string
	description string
}

// effortOptions defines the ordered thinking effort stops shown in the /effort slider.
var effortOptions = []effortOption{
	{level: "off", description: "Thinking disabled — fastest responses with no reasoning chain"},
	{level: "low", description: "Light reasoning for quick, straightforward tasks"},
	{level: "medium", description: "Balanced reasoning speed and depth for everyday tasks"},
	{level: "high", description: "Deeper reasoning for complex problems — slower but stronger"},
	{level: "xhigh", description: "Extended reasoning for hard debugging and multi-step design"},
	{level: "max", description: "Maximum reasoning budget for the toughest problems"},
}

func effortLevels() []string {
	out := make([]string, len(effortOptions))
	for i, opt := range effortOptions {
		out[i] = opt.level
	}
	return out
}

func effortIndex(level string) int {
	norm := strings.ToLower(strings.TrimSpace(level))
	if norm == "none" {
		norm = "off"
	}
	for i, opt := range effortOptions {
		if opt.level == norm {
			return i
		}
	}
	return -1
}

func isHighCostEffort(level string) bool {
	return level == "xhigh" || level == "max"
}

func renderFooterEffortValue(level string) string {
	if isHighCostEffort(level) {
		return styleSliderLabelHighCost.Render(level)
	}
	return styleFooter.Render(level)
}

func (m *App) handleEffortCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		idx := effortIndex(fields[1])
		if idx < 0 {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("unknown effort %q (valid: %s)", fields[1], strings.Join(effortLevels(), ", ")),
			}, ctx)
			return
		}
		m.applyEffortSelection(effortOptions[idx].level, ctx)
		return
	}

	idx := effortIndex(m.thinkingEffort)
	if idx < 0 {
		idx = effortIndex("high")
	}
	m.effortIdx = idx
	m.mode = modeEffortPicker
	m.input.Blur()
}

func (m *App) handleEffortPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.input.Focus()

	case termui.KeyLeft, termui.KeyShiftTab:
		if m.effortIdx > 0 {
			m.effortIdx--
		}

	case termui.KeyRight, termui.KeyTab:
		if m.effortIdx < len(effortOptions)-1 {
			m.effortIdx++
		}

	case termui.KeyHome:
		m.effortIdx = 0

	case termui.KeyEnd:
		m.effortIdx = len(effortOptions) - 1

	case termui.KeyRune:
		switch ev.Rune {
		case 'q':
			m.mode = modePrompt
			m.input.Focus()
		case 'h':
			if m.effortIdx > 0 {
				m.effortIdx--
			}
		case 'l':
			if m.effortIdx < len(effortOptions)-1 {
				m.effortIdx++
			}
		case '0':
			m.effortIdx = 0
		}

	case termui.KeyEnter:
		if m.effortIdx >= 0 && m.effortIdx < len(effortOptions) {
			chosen := effortOptions[m.effortIdx].level
			m.mode = modePrompt
			m.input.Focus()
			m.applyEffortSelection(chosen, ctx)
		}
	}
}

func (m *App) applyEffortSelection(level string, ctx *termui.Context) {
	idx := effortIndex(level)
	if idx < 0 {
		level = "high"
	} else {
		level = effortOptions[idx].level
	}
	m.thinkingEffort = level
	m.pickerEffort = level
	m.agent.SetThinkingEffort(level)
	m.commitBlock(transcriptBlock{
		kind: blockSystem,
		text: fmt.Sprintf("Switched thinking effort to %s", level),
	}, ctx)
	m.saveCurrentSession(ctx)
}

func (m *App) renderEffortPicker() string {
	stops := make([]sliderStop, len(effortOptions))
	for i, opt := range effortOptions {
		stops[i] = sliderStop{
			label:       opt.level,
			description: opt.description,
			highCost:    isHighCostEffort(opt.level),
		}
	}
	return renderSlider(sliderSpec{
		title:       "Set Effort",
		actionLabel: "Effort",
		stops:       stops,
		selectedIdx: m.effortIdx,
		currentIdx:  effortIndex(m.thinkingEffort),
		width:       m.width,
	})
}

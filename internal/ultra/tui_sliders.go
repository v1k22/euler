package ultra

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/termui"
)

type tuiSliderStop struct {
	value       string
	label       string
	description string
	highCost    bool
}

var ultraViewStops = []tuiSliderStop{
	{
		value:       "minimalistic",
		label:       "minimalistic",
		description: "Collapse inner chain into one summary line with live counter & total time",
	},
	{
		value:       "default",
		label:       "default",
		description: "Compact 1-line thoughts and tool calls above final Markdown answers",
	},
	{
		value:       "expanded",
		label:       "expanded",
		description: "Full thoughts, tool outputs, and peer messages expanded inline",
	},
}

var ultraEffortStops = []tuiSliderStop{
	{value: "off", label: "off", description: "Disable extended thinking for fastest responses"},
	{value: "low", label: "low", description: "Light reasoning for quick tasks"},
	{value: "medium", label: "medium", description: "Balanced reasoning depth and latency"},
	{value: "high", label: "high", description: "Deep reasoning for complex engineering tasks"},
	{value: "xhigh", label: "xhigh", description: "Extra-high reasoning budget (higher latency & cost)", highCost: true},
	{value: "max", label: "max", description: "Maximum reasoning budget (highest latency & cost)", highCost: true},
}

func tuiSliderIndex(stops []tuiSliderStop, value string) int {
	norm := strings.ToLower(strings.TrimSpace(value))
	for i, s := range stops {
		if s.value == norm {
			return i
		}
	}
	return 0
}

func (m *ultraTUI) openViewPicker() {
	ag := m.activeAgentInfo(m.activeAgent)
	cur := m.effectiveViewMode(ag)
	m.sliderIdx = tuiSliderIndex(ultraViewStops, cur)
	m.mode = tuiModeViewPicker
	m.slashDismissed = true
	m.input.Blur()
}

func (m *ultraTUI) openEffortPicker() {
	ag := m.activeAgentInfo(m.activeAgent)
	cur := ag.Effort
	if cur == "" {
		cur = policyDefaultEffort
	}
	m.sliderIdx = tuiSliderIndex(ultraEffortStops, cur)
	m.mode = tuiModeEffortPicker
	m.slashDismissed = true
	m.input.Blur()
}

func (m *ultraTUI) closeSliderPicker() {
	m.mode = tuiModePrompt
	m.input.Focus()
}

func (m *ultraTUI) handleViewPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.closeSliderPicker()
	case termui.KeyLeft, termui.KeyShiftTab:
		if m.sliderIdx > 0 {
			m.sliderIdx--
		}
	case termui.KeyRight, termui.KeyTab:
		if m.sliderIdx < len(ultraViewStops)-1 {
			m.sliderIdx++
		}
	case termui.KeyHome:
		m.sliderIdx = 0
	case termui.KeyEnd:
		m.sliderIdx = len(ultraViewStops) - 1
	case termui.KeyEnter:
		chosen := ultraViewStops[m.sliderIdx].value
		m.closeSliderPicker()
		m.applyViewModeSelection(chosen, ctx)
	case termui.KeyRune:
		switch ev.Rune {
		case 'h', 'H':
			if m.sliderIdx > 0 {
				m.sliderIdx--
			}
		case 'l', 'L':
			if m.sliderIdx < len(ultraViewStops)-1 {
				m.sliderIdx++
			}
		case '1', '2', '3':
			idx := int(ev.Rune - '1')
			if idx >= 0 && idx < len(ultraViewStops) {
				m.sliderIdx = idx
			}
		}
	}
}

func (m *ultraTUI) handleEffortPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.closeSliderPicker()
	case termui.KeyLeft, termui.KeyShiftTab:
		if m.sliderIdx > 0 {
			m.sliderIdx--
		}
	case termui.KeyRight, termui.KeyTab:
		if m.sliderIdx < len(ultraEffortStops)-1 {
			m.sliderIdx++
		}
	case termui.KeyHome:
		m.sliderIdx = 0
	case termui.KeyEnd:
		m.sliderIdx = len(ultraEffortStops) - 1
	case termui.KeyEnter:
		chosen := ultraEffortStops[m.sliderIdx].value
		m.closeSliderPicker()
		target := m.activeAgent
		if target == "" {
			target = Leader
		}
		m.dispatchAction(Request{
			Op:      "effort",
			AgentID: target,
			Text:    chosen,
		}, fmt.Sprintf("Set %s effort -> %s", target, chosen), ctx)
	case termui.KeyRune:
		switch ev.Rune {
		case 'h', 'H':
			if m.sliderIdx > 0 {
				m.sliderIdx--
			}
		case 'l', 'L':
			if m.sliderIdx < len(ultraEffortStops)-1 {
				m.sliderIdx++
			}
		case '1', '2', '3', '4', '5', '6':
			idx := int(ev.Rune - '1')
			if idx >= 0 && idx < len(ultraEffortStops) {
				m.sliderIdx = idx
			}
		}
	}
}

func (m *ultraTUI) renderViewSlider() string {
	ag := m.activeAgentInfo(m.activeAgent)
	curIdx := tuiSliderIndex(ultraViewStops, m.effectiveViewMode(ag))
	return m.renderUltraSlider(
		fmt.Sprintf("Views · %s", tuiAgentLabel(ag)),
		"Slide view",
		ultraViewStops,
		m.sliderIdx,
		curIdx,
	)
}

func (m *ultraTUI) renderEffortSlider() string {
	ag := m.activeAgentInfo(m.activeAgent)
	cur := ag.Effort
	if cur == "" {
		cur = policyDefaultEffort
	}
	curIdx := tuiSliderIndex(ultraEffortStops, cur)
	return m.renderUltraSlider(
		fmt.Sprintf("Thinking Effort · %s", tuiAgentLabel(ag)),
		"Slide effort",
		ultraEffortStops,
		m.sliderIdx,
		curIdx,
	)
}

func (m *ultraTUI) renderUltraSlider(title, actionLabel string, stops []tuiSliderStop, selectedIdx, currentIdx int) string {
	n := len(stops)
	if n == 0 {
		return ""
	}
	sel := selectedIdx
	if sel < 0 {
		sel = 0
	}
	if sel >= n {
		sel = n - 1
	}

	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	filledStyle := m.styles.barActive
	thumbStyle := m.styles.pickerSelected
	arrowActiveStyle := m.styles.userPrefix
	selectedLabelStyle := m.styles.pickerSelected
	if stops[sel].highCost {
		filledStyle = m.styles.failBadge
		thumbStyle = m.styles.failBadge
		arrowActiveStyle = m.styles.failBadge
		selectedLabelStyle = m.styles.failBadge
	}

	maxLabelLen := 0
	for _, st := range stops {
		if len(st.label) > maxLabelLen {
			maxLabelLen = len(st.label)
		}
	}
	segLen := 10
	if minSeg := maxLabelLen + 2; minSeg > segLen {
		segLen = minSeg
	}
	arrowPad := 6
	leftMargin := 2
	needed := leftMargin + 1 + arrowPad + (n + (n-1)*segLen) + arrowPad + 1 + 2
	if m.width > 0 && needed > m.width {
		segLen = 8
		arrowPad = 3
		needed = leftMargin + 1 + arrowPad + (n + (n-1)*segLen) + arrowPad + 1 + 2
	}
	if m.width > 0 && needed > m.width {
		segLen = 6
		arrowPad = 2
	}

	leftArrow := m.styles.headerMeta.Render("◂")
	if sel > 0 {
		leftArrow = arrowActiveStyle.Render("◂")
	}
	rightArrow := m.styles.headerMeta.Render("▸")
	if sel < n-1 {
		rightArrow = arrowActiveStyle.Render("▸")
	}

	var track strings.Builder
	track.WriteString(strings.Repeat(" ", leftMargin))
	track.WriteString(leftArrow)
	track.WriteString(strings.Repeat(" ", arrowPad))

	for i := 0; i < n; i++ {
		if i > 0 {
			if i <= sel {
				track.WriteString(filledStyle.Render(strings.Repeat("━", segLen)))
			} else {
				track.WriteString(m.styles.headerMeta.Render(strings.Repeat("─", segLen)))
			}
		}
		switch {
		case i < sel:
			track.WriteString(filledStyle.Render("●"))
		case i == sel:
			track.WriteString(thumbStyle.Render("◉"))
		default:
			track.WriteString(m.styles.headerMeta.Render("○"))
		}
	}
	track.WriteString(strings.Repeat(" ", arrowPad))
	track.WriteString(rightArrow)

	firstDotCol := leftMargin + 1 + arrowPad
	var labelLine strings.Builder
	curCol := 0
	for i, st := range stops {
		dotCol := firstDotCol + i*(segLen+1)
		lbl := st.label
		startCol := dotCol - len(lbl)/2
		if startCol < curCol+1 && i > 0 {
			startCol = curCol + 1
		}
		if startCol > curCol {
			labelLine.WriteString(strings.Repeat(" ", startCol-curCol))
			curCol = startCol
		}
		if i == sel {
			labelLine.WriteString(selectedLabelStyle.Render(lbl))
		} else {
			labelLine.WriteString(m.styles.headerMeta.Render(lbl))
		}
		curCol += len(lbl)
	}

	st := stops[sel]
	desc := "    " + m.styles.answerBody.Render(st.description)
	if sel == currentIdx {
		desc += "  " + m.styles.okBadge.Render("(current)")
	}

	legend := m.styles.headerMeta.Render("Keyboard: ") +
		m.styles.headerTitle.Render("←/→") + m.styles.headerMeta.Render(" "+actionLabel+"  ") +
		m.styles.headerTitle.Render("enter") + m.styles.headerMeta.Render(" Select  ") +
		m.styles.headerTitle.Render("esc") + m.styles.headerMeta.Render(" Go Back")

	lines := []string{
		rowStyle.Render(" " + m.styles.headerTitle.Render(title)),
		"",
		rowStyle.Render(track.String()),
		rowStyle.Render(labelLine.String()),
		rowStyle.Render(desc),
		"",
		rowStyle.Render(" " + legend),
	}
	return strings.Join(lines, "\n")
}

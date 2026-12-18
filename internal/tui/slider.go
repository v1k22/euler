package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

type sliderStop struct {
	label       string
	description string
	highCost    bool
}

type sliderSpec struct {
	title       string
	actionLabel string
	stops       []sliderStop
	selectedIdx int
	currentIdx  int
	width       int
}

// renderSlider draws a horizontal multi-stop interactive slider with centered
// stop labels, per-stop descriptions, a "(current)" badge, and keyboard legend.
func renderSlider(spec sliderSpec) string {
	rowStyle := lipgloss.NewStyle().MaxWidth(spec.width)
	n := len(spec.stops)
	if n == 0 {
		return ""
	}
	sel := spec.selectedIdx
	if sel < 0 {
		sel = 0
	}
	if sel >= n {
		sel = n - 1
	}

	filledStyle := styleSliderFilled
	thumbStyle := styleSliderThumb
	arrowActiveStyle := styleSliderArrowActive
	selectedLabelStyle := stylePickerSelected
	if spec.stops[sel].highCost {
		filledStyle = styleSliderFilledHighCost
		thumbStyle = styleSliderThumbHighCost
		arrowActiveStyle = styleSliderArrowHighCost
		selectedLabelStyle = styleSliderLabelHighCost
	}

	// Ensure segment spacing comfortably accommodates the longest label without collisions.
	maxLabelLen := 0
	for _, st := range spec.stops {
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
	if spec.width > 0 && needed > spec.width {
		segLen = 8
		arrowPad = 3
		needed = leftMargin + 1 + arrowPad + (n + (n-1)*segLen) + arrowPad + 1 + 2
	}
	if spec.width > 0 && needed > spec.width {
		segLen = 6
		arrowPad = 2
	}

	leftArrow := styleSliderArrowDim.Render("◂")
	if sel > 0 {
		leftArrow = arrowActiveStyle.Render("◂")
	}
	rightArrow := styleSliderArrowDim.Render("▸")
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
				track.WriteString(styleSliderEmpty.Render(strings.Repeat("─", segLen)))
			}
		}
		switch {
		case i < sel:
			track.WriteString(filledStyle.Render("●"))
		case i == sel:
			track.WriteString(thumbStyle.Render("◉"))
		default:
			track.WriteString(styleSliderEmpty.Render("○"))
		}
	}

	track.WriteString(strings.Repeat(" ", arrowPad))
	track.WriteString(rightArrow)

	firstDotCol := leftMargin + 1 + arrowPad
	var labelLine strings.Builder
	curCol := 0
	for i, st := range spec.stops {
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
			labelLine.WriteString(styleHeaderMeta.Render(lbl))
		}
		curCol += len(lbl)
	}

	st := spec.stops[sel]
	desc := "    " + styleAnswerBody.Render(st.description)
	if sel == spec.currentIdx {
		desc += "  " + stylePickerActiveBadge.Render("(current)")
	}

	legend := styleHeaderMeta.Render("Keyboard: ") +
		styleKeyHint.Render("←/→") + styleHeaderMeta.Render(" "+spec.actionLabel+"  ") +
		styleKeyHint.Render("enter") + styleHeaderMeta.Render(" Select  ") +
		styleKeyHint.Render("esc") + styleHeaderMeta.Render(" Go Back")

	lines := []string{
		rowStyle.Render(" " + stylePickerTitle.Render(spec.title)),
		"",
		rowStyle.Render(track.String()),
		rowStyle.Render(labelLine.String()),
		rowStyle.Render(desc),
		"",
		rowStyle.Render(" " + legend),
	}
	return strings.Join(lines, "\n")
}

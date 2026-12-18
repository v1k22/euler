package tui

import "github.com/charmbracelet/lipgloss"

var (
	// Primary blue for user prompts (both in input bar and transcript).
	colorUserBlue = lipgloss.AdaptiveColor{Light: "#1D4ED8", Dark: "#60A5FA"}
	colorBarFocus = lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#3B82F6"}
	colorBarDim   = lipgloss.AdaptiveColor{Light: "#9CA3AF", Dark: "#4B5563"}
	colorMuted    = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#9CA3AF"}
	colorSubtle   = lipgloss.AdaptiveColor{Light: "#9CA3AF", Dark: "#6B7280"}
	colorTool     = lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}
	colorSuccess  = lipgloss.AdaptiveColor{Light: "#047857", Dark: "#34D399"}
	colorError    = lipgloss.AdaptiveColor{Light: "#B91C1C", Dark: "#F87171"}
	colorAnswer   = lipgloss.AdaptiveColor{Light: "#111827", Dark: "#F3F4F6"}

	styleHeaderTitle = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	styleHeaderMeta = lipgloss.NewStyle().
			Foreground(colorMuted)

	styleBarActive = lipgloss.NewStyle().
			Foreground(colorBarFocus)

	styleBarInactive = lipgloss.NewStyle().
				Foreground(colorBarDim)

	styleBgJobID = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorTool)

	styleEnhancedStar = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.AdaptiveColor{Light: "#6D28D9", Dark: "#A78BFA"})

	styleTurnDivider = lipgloss.NewStyle().
				Foreground(colorBarDim)

	styleUserPrefix = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorUserBlue)

	styleUserText = lipgloss.NewStyle().
			Foreground(colorUserBlue)

	styleThinkingHeader = lipgloss.NewStyle().
				Italic(true).
				Foreground(colorMuted)

	styleThinkingBody = lipgloss.NewStyle().
				Italic(true).
				Foreground(colorSubtle).
				Border(lipgloss.Border{Left: "│"}, false, false, false, true).
				BorderForeground(colorBarDim).
				PaddingLeft(1)

	styleToolHeader = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorTool)

	styleToolCommand = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorAnswer)

	styleToolOutput = lipgloss.NewStyle().
			Foreground(colorMuted).
			Border(lipgloss.Border{Left: "│"}, false, false, false, true).
			BorderForeground(colorTool).
			PaddingLeft(1)

	styleToolOK = lipgloss.NewStyle().
			Foreground(colorSuccess)

	styleToolFail = lipgloss.NewStyle().
			Foreground(colorError)

	styleAnswerHeader = lipgloss.NewStyle().
				Bold(true).
				Underline(true).
				Foreground(colorSuccess)

	styleAnswerBody = lipgloss.NewStyle().
			Foreground(colorAnswer)

	styleErrorBlock = lipgloss.NewStyle().
			Foreground(colorError).
			Bold(true)

	styleFooter = lipgloss.NewStyle().
			Foreground(colorMuted)

	styleSpinner = lipgloss.NewStyle().
			Foreground(colorUserBlue)

	styleSystemNotice = lipgloss.NewStyle().
				Foreground(colorMuted).
				Italic(true)

	stylePickerBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(colorBarFocus).
			Padding(0, 1)

	stylePickerTitle = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	stylePickerSelected = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	stylePickerActiveBadge = lipgloss.NewStyle().
				Foreground(colorSuccess)

	styleEffortSelected = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	styleSliderFilled = lipgloss.NewStyle().
				Foreground(colorUserBlue)

	styleSliderThumb = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	styleSliderEmpty = lipgloss.NewStyle().
				Foreground(colorBarDim)

	styleSliderArrowActive = lipgloss.NewStyle().
				Bold(true).
				Foreground(colorUserBlue)

	styleSliderArrowDim = lipgloss.NewStyle().
				Foreground(colorBarDim)

	styleSliderFilledHighCost = lipgloss.NewStyle().
					Foreground(colorError)

	styleSliderThumbHighCost = lipgloss.NewStyle().
					Bold(true).
					Foreground(colorError)

	styleSliderArrowHighCost = lipgloss.NewStyle().
					Bold(true).
					Foreground(colorError)

	styleSliderLabelHighCost = lipgloss.NewStyle().
					Bold(true).
					Foreground(colorError)

	styleKeyHint = lipgloss.NewStyle().
			Bold(true).
			Foreground(colorAnswer)

	wordmarkRowStyles = []lipgloss.Style{
		lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#93C5FD"}),
		lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#2563EB", Dark: "#60A5FA"}),
		lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#1D4ED8", Dark: "#60A5FA"}),
		lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#1D4ED8", Dark: "#3B82F6"}),
		lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#1E40AF", Dark: "#3B82F6"}),
	}
)

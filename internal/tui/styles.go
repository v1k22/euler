package tui

import (
	"github.com/charmbracelet/lipgloss"

	"euler/internal/theme"
)

var (
	colorUserBlue     lipgloss.TerminalColor
	colorAccent       lipgloss.TerminalColor
	colorBarFocus     lipgloss.TerminalColor
	colorBarDim       lipgloss.TerminalColor
	colorMuted        lipgloss.TerminalColor
	colorSubtle       lipgloss.TerminalColor
	colorTool         lipgloss.TerminalColor
	colorSuccess      lipgloss.TerminalColor
	colorAnswerHeader lipgloss.TerminalColor
	colorError        lipgloss.TerminalColor
	colorAnswer       lipgloss.TerminalColor
	colorEnhancedStar lipgloss.TerminalColor

	styleHeaderTitle          lipgloss.Style
	styleHeaderMeta           lipgloss.Style
	styleBarActive            lipgloss.Style
	styleBarInactive          lipgloss.Style
	styleBgJobID              lipgloss.Style
	styleEnhancedStar         lipgloss.Style
	styleTurnDivider          lipgloss.Style
	styleUserPrefix           lipgloss.Style
	styleUserText             lipgloss.Style
	styleThinkingHeader       lipgloss.Style
	styleThinkingBody         lipgloss.Style
	styleToolHeader           lipgloss.Style
	styleToolCommand          lipgloss.Style
	styleToolOutput           lipgloss.Style
	styleToolOK               lipgloss.Style
	styleToolFail             lipgloss.Style
	styleAnswerHeader         lipgloss.Style
	styleAnswerBody           lipgloss.Style
	styleErrorBlock           lipgloss.Style
	styleFooter               lipgloss.Style
	styleSpinner              lipgloss.Style
	styleSystemNotice         lipgloss.Style
	stylePickerBox            lipgloss.Style
	stylePickerTitle          lipgloss.Style
	stylePickerSelected       lipgloss.Style
	stylePickerActiveBadge    lipgloss.Style
	styleEffortSelected       lipgloss.Style
	styleSliderFilled         lipgloss.Style
	styleSliderThumb          lipgloss.Style
	styleSliderEmpty          lipgloss.Style
	styleSliderArrowActive    lipgloss.Style
	styleSliderArrowDim       lipgloss.Style
	styleSliderFilledHighCost lipgloss.Style
	styleSliderThumbHighCost  lipgloss.Style
	styleSliderArrowHighCost  lipgloss.Style
	styleSliderLabelHighCost  lipgloss.Style
	styleKeyHint              lipgloss.Style
	wordmarkRowStyles         []lipgloss.Style
)

func init() {
	applyThemeStyles(theme.DefaultTheme())
}

// applyThemeStyles rebuilds every TUI lipgloss style from the given theme.
func applyThemeStyles(t theme.Theme) {
	t = theme.MergeWithDefault(t)
	mode := theme.NormalizeMode(t.Mode)

	colorUserBlue = t.User.TerminalColor(mode)
	colorAccent = t.Accent.TerminalColor(mode)
	colorBarFocus = t.BarActive.TerminalColor(mode)
	colorBarDim = t.BarInactive.TerminalColor(mode)
	colorMuted = t.Muted.TerminalColor(mode)
	colorSubtle = t.Subtle.TerminalColor(mode)
	colorTool = t.Tool.TerminalColor(mode)
	colorSuccess = t.Success.TerminalColor(mode)
	colorAnswerHeader = t.AnswerHeader.TerminalColor(mode)
	colorError = t.Error.TerminalColor(mode)
	colorAnswer = t.Answer.TerminalColor(mode)
	colorEnhancedStar = t.EnhancedStar.TerminalColor(mode)

	styleHeaderTitle = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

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
		Foreground(colorEnhancedStar)

	styleTurnDivider = lipgloss.NewStyle().
		Foreground(colorBarDim)

	styleUserPrefix = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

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
		Foreground(colorAnswerHeader)

	styleAnswerBody = lipgloss.NewStyle().
		Foreground(colorAnswer)

	styleErrorBlock = lipgloss.NewStyle().
		Foreground(colorError).
		Bold(true)

	styleFooter = lipgloss.NewStyle().
		Foreground(colorMuted)

	styleSpinner = lipgloss.NewStyle().
		Foreground(colorAccent)

	styleSystemNotice = lipgloss.NewStyle().
		Foreground(colorMuted).
		Italic(true)

	stylePickerBox = lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorBarFocus).
		Padding(0, 1)

	stylePickerTitle = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

	stylePickerSelected = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

	stylePickerActiveBadge = lipgloss.NewStyle().
		Foreground(colorSuccess)

	styleEffortSelected = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

	styleSliderFilled = lipgloss.NewStyle().
		Foreground(colorAccent)

	styleSliderThumb = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

	styleSliderEmpty = lipgloss.NewStyle().
		Foreground(colorBarDim)

	styleSliderArrowActive = lipgloss.NewStyle().
		Bold(true).
		Foreground(colorAccent)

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

	wordmarkRowStyles = make([]lipgloss.Style, len(t.Wordmark))
	for i, c := range t.Wordmark {
		wordmarkRowStyles[i] = lipgloss.NewStyle().Foreground(c.TerminalColor(mode))
	}
}

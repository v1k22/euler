package tui

import (
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"

	"euler/internal/termui"
)

// markdownRenderer wraps charmbracelet/glamour with a compact chat-friendly
// stylesheet and caches the TermRenderer instance per terminal wrap width.
type markdownRenderer struct {
	dark     bool
	width    int
	renderer *glamour.TermRenderer
}

func newMarkdownRenderer() *markdownRenderer {
	return &markdownRenderer{
		dark: lipgloss.HasDarkBackground(),
	}
}

func (r *markdownRenderer) styleConfig() ansi.StyleConfig {
	var cfg ansi.StyleConfig
	codeColor := colorUserBlue.Dark
	if r.dark {
		cfg = styles.DarkStyleConfig
	} else {
		cfg = styles.LightStyleConfig
		codeColor = colorUserBlue.Light
	}

	// Remove default outer document padding/blank-line wrappers so answers sit
	// cleanly right beneath the "Euler" header inside the transcript viewport.
	zero := uint(0)
	truth := true
	cfg.Document.Margin = &zero
	cfg.Document.BlockPrefix = ""
	cfg.Document.BlockSuffix = ""
	cfg.CodeBlock.Margin = &zero
	cfg.Code.Color = &codeColor
	cfg.Code.BackgroundColor = nil
	cfg.Code.Prefix = ""
	cfg.Code.Suffix = ""

	// Strip Glamour's raw "## ".."###### " heading prefixes and H1 background box so
	// headings render cleanly via bold/underline/color instead of literal hash marks.
	cfg.H1.Prefix = ""
	cfg.H1.Suffix = ""
	cfg.H1.BackgroundColor = nil
	cfg.H1.Color = cfg.Heading.Color
	cfg.H1.Bold = &truth
	cfg.H1.Underline = &truth
	cfg.H2.Prefix = ""
	cfg.H3.Prefix = ""
	cfg.H4.Prefix = ""
	cfg.H5.Prefix = ""
	cfg.H6.Prefix = ""
	return cfg
}

func (r *markdownRenderer) ensureRenderer(width int) (*glamour.TermRenderer, error) {
	if width < 20 {
		width = 20
	}
	if r.renderer != nil && r.width == width {
		return r.renderer, nil
	}

	tr, err := glamour.NewTermRenderer(
		glamour.WithStyles(r.styleConfig()),
		glamour.WithWordWrap(width),
		glamour.WithTableWrap(true),
		glamour.WithInlineTableLinks(true),
		glamour.WithPreservedNewLines(),
	)
	if err != nil {
		return nil, err
	}
	r.renderer = tr
	r.width = width
	return tr, nil
}

// Render converts Markdown to terminal ANSI text wrapped to width.
// When streaming is true, any unclosed fenced code block is temporarily closed
// so code syntax-highlights cleanly while tokens are still arriving.
func (r *markdownRenderer) Render(md string, width int, streaming bool) string {
	trimmed := strings.TrimLeft(md, "\n")
	if strings.TrimSpace(trimmed) == "" {
		return ""
	}
	if streaming {
		trimmed = closeOpenFences(trimmed)
	}

	tr, err := r.ensureRenderer(width)
	if err != nil {
		return styleAnswerBody.Width(width).Render(trimmed)
	}

	out, err := tr.Render(trimmed)
	if err != nil {
		return termui.TrimLinesRightSpacesANSI(styleAnswerBody.Width(width).Render(trimmed))
	}
	return termui.TrimLinesRightSpacesANSI(strings.Trim(out, "\n"))
}

// closeOpenFences appends a closing code fence if md currently contains an
// unclosed triple-backtick or triple-tilde block during live streaming.
func closeOpenFences(md string) string {
	var openMarker string
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if openMarker == "" {
			if strings.HasPrefix(trimmed, "```") {
				openMarker = "```"
			} else if strings.HasPrefix(trimmed, "~~~") {
				openMarker = "~~~"
			}
		} else if strings.HasPrefix(trimmed, openMarker) {
			openMarker = ""
		}
	}
	if openMarker == "" {
		return md
	}
	if strings.HasSuffix(md, "\n") {
		return md + openMarker
	}
	return md + "\n" + openMarker
}

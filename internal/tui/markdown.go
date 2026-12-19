package tui

import (
	"strings"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"

	"euler/internal/termui"
	"euler/internal/theme"
)

// markdownRenderer wraps charmbracelet/glamour with a compact chat-friendly
// stylesheet and caches the TermRenderer instance per terminal wrap width.
type markdownRenderer struct {
	dark     bool
	theme    theme.Theme
	width    int
	renderer *glamour.TermRenderer
}

func newMarkdownRenderer() *markdownRenderer {
	return newMarkdownRendererWithTheme(theme.DefaultTheme())
}

func newMarkdownRendererWithTheme(t theme.Theme) *markdownRenderer {
	return &markdownRenderer{
		dark:  lipgloss.HasDarkBackground(),
		theme: theme.MergeWithDefault(t),
	}
}

func (r *markdownRenderer) styleConfig() ansi.StyleConfig {
	t := theme.MergeWithDefault(r.theme)
	mode := theme.NormalizeMode(t.Mode)
	useDark := r.dark
	if mode == "dark" {
		useDark = true
	} else if mode == "light" {
		useDark = false
	}

	var cfg ansi.StyleConfig
	if useDark {
		cfg = styles.DarkStyleConfig
	} else {
		cfg = styles.LightStyleConfig
	}

	codeColor := t.InlineCode.ResolveHex(mode, useDark)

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

	if t.IsMonochrome() {
		mono := t.Answer.ResolveHex(mode, useDark)
		cfg.Document.Color = &mono
		cfg.Heading.Color = &mono
		cfg.H1.Color = &mono
		cfg.H2.Color = &mono
		cfg.H3.Color = &mono
		cfg.H4.Color = &mono
		cfg.H5.Color = &mono
		cfg.H6.Color = &mono
		cfg.Code.Color = &mono
		cfg.CodeBlock.Color = &mono
		cfg.CodeBlock.Chroma = nil
		cfg.Link.Color = &mono
		cfg.LinkText.Color = &mono
		cfg.Strong.Color = &mono
		cfg.Strong.Bold = &truth
		cfg.Emph.Color = &mono
		cfg.Emph.Italic = &truth
		cfg.BlockQuote.Color = &mono
		cfg.HorizontalRule.Color = &mono
		cfg.List.Color = &mono
		cfg.Item.Color = &mono
		cfg.Enumeration.Color = &mono
	} else if t.Name != theme.DefaultName {
		if ansColor := t.Answer.ResolveHex(mode, useDark); ansColor != "" {
			cfg.Document.Color = &ansColor
		}
		if accentColor := t.Accent.ResolveHex(mode, useDark); accentColor != "" {
			cfg.Link.Color = &accentColor
			cfg.LinkText.Color = &accentColor
		}
	}

	// Strip Glamour's raw "## ".."###### " heading prefixes and H1 background box so
	// headings render cleanly via bold/underline/color instead of literal hash marks.
	if !t.Heading.IsEmpty() {
		headColor := t.Heading.ResolveHex(mode, useDark)
		cfg.Heading.Color = &headColor
		cfg.H2.Color = &headColor
		cfg.H3.Color = &headColor
		cfg.H4.Color = &headColor
		cfg.H5.Color = &headColor
		cfg.H6.Color = &headColor
	}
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

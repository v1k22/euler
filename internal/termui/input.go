package termui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

const (
	pasteSentinelBase     rune = 0xE000
	pasteSentinelMaxCount      = 4096
	largeSingleLineRunes       = 200
)

type pasteChunk struct {
	label   string
	content string
}

// TextInput is a lightweight, UTF-8-aware single-line terminal input widget.
type TextInput struct {
	Prompt              string
	Placeholder         string
	PromptStyle         lipgloss.Style
	TextStyle           lipgloss.Style
	PasteStyle          lipgloss.Style
	PlaceholderStyle    lipgloss.Style
	CursorStyle         lipgloss.Style
	EchoMask            rune // when non-zero (e.g. '•'), masks rendered characters in View()
	CollapseLargePastes bool // when true, multi-line or long pastes collapse into atomic "[pasted N lines]" chips
	Wrap                bool // when true, soft-wraps long text across multiple visual lines instead of horizontal scrolling
	MaxVisibleLines     int  // optional cap on visible wrapped lines when Wrap is true (0 = unlimited)
	CharLimit           int
	Width               int

	runes      []rune
	pastes     []pasteChunk
	cursor     int
	offset     int
	scrollLine int
	focused    bool
}

// NewTextInput creates a TextInput with sensible defaults.
func NewTextInput() TextInput {
	return TextInput{
		Prompt:    "❯ ",
		CharLimit: 4096,
		Width:     40,
		focused:   true,
	}
}

func (t *TextInput) Focus()        { t.focused = true }
func (t *TextInput) Blur()         { t.focused = false }
func (t *TextInput) Focused() bool { return t.focused }

// Value returns the display representation of the input (with collapsed paste chips
// rendered as "[pasted N lines]"). Use ExpandedValue() to obtain full verbatim pasted text.
func (t *TextInput) Value() string {
	return t.DisplayValue()
}

// DisplayValue returns the compact display text, substituting paste markers with their labels.
func (t *TextInput) DisplayValue() string {
	if len(t.pastes) == 0 {
		return string(t.runes)
	}
	var b strings.Builder
	for _, r := range t.runes {
		if ch, ok := t.pasteAt(r); ok {
			b.WriteString(ch.label)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ExpandedValue returns the full text with every collapsed paste chip expanded back
// to its exact original multi-line content.
func (t *TextInput) ExpandedValue() string {
	if len(t.pastes) == 0 {
		return string(t.runes)
	}
	var b strings.Builder
	for _, r := range t.runes {
		if ch, ok := t.pasteAt(r); ok {
			b.WriteString(ch.content)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (t *TextInput) pasteAt(r rune) (pasteChunk, bool) {
	if r < pasteSentinelBase {
		return pasteChunk{}, false
	}
	idx := int(r - pasteSentinelBase)
	if idx < 0 || idx >= len(t.pastes) {
		return pasteChunk{}, false
	}
	return t.pastes[idx], true
}

func (t *TextInput) SetValue(s string) {
	t.pastes = nil
	t.scrollLine = 0
	r := []rune(s)
	if t.CharLimit > 0 && len(r) > t.CharLimit {
		r = r[:t.CharLimit]
	}
	t.runes = r
	if t.cursor > len(t.runes) {
		t.cursor = len(t.runes)
	}
	t.clampOffset()
}

func (t *TextInput) CursorEnd() {
	t.cursor = len(t.runes)
	t.clampOffset()
}

// MoveUp moves the cursor up one wrapped visual line (preserving visual column) when
// Wrap is enabled and the cursor is below the first line. Returns true if moved.
func (t *TextInput) MoveUp() bool {
	if !t.Wrap || len(t.runes) == 0 {
		return false
	}
	lines := t.wrapLines()
	curLine, curCol := t.cursorLineCol(lines)
	if curLine <= 0 {
		return false
	}
	t.cursor = t.indexAtVisualCol(lines[curLine-1], curCol)
	t.clampOffset()
	return true
}

// MoveDown moves the cursor down one wrapped visual line (preserving visual column) when
// Wrap is enabled and the cursor is above the last line. Returns true if moved.
func (t *TextInput) MoveDown() bool {
	if !t.Wrap || len(t.runes) == 0 {
		return false
	}
	lines := t.wrapLines()
	curLine, curCol := t.cursorLineCol(lines)
	if curLine >= len(lines)-1 {
		return false
	}
	t.cursor = t.indexAtVisualCol(lines[curLine+1], curCol)
	t.clampOffset()
	return true
}

// HandleKey applies a KeyEvent to the text input. Returns true if state changed.
func (t *TextInput) HandleKey(ev KeyEvent) bool {
	if !t.focused {
		return false
	}

	switch ev.Type {
	case KeyRune:
		if unicode.IsControl(ev.Rune) {
			return false
		}
		t.insertRunes([]rune{ev.Rune})
		return true

	case KeyPaste:
		if ev.Text == "" {
			return false
		}
		if t.CollapseLargePastes && len(t.pastes) < pasteSentinelMaxCount {
			norm := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(ev.Text)
			lineCount := countPastedLines(norm)
			if lineCount >= 2 || len([]rune(norm)) >= largeSingleLineRunes {
				label := fmt.Sprintf("[pasted %d chars]", len([]rune(norm)))
				if lineCount >= 2 {
					label = fmt.Sprintf("[pasted %d lines]", lineCount)
				}
				sentinel := pasteSentinelBase + rune(len(t.pastes))
				t.pastes = append(t.pastes, pasteChunk{
					label:   label,
					content: norm,
				})
				t.insertRunes([]rune{sentinel})
				return true
			}
		}
		// Flatten short single-line pasted newlines/tabs into single spaces.
		clean := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(ev.Text)
		if clean == "" {
			return false
		}
		t.insertRunes([]rune(clean))
		return true

	case KeyBackspace:
		if t.cursor > 0 {
			t.runes = append(t.runes[:t.cursor-1], t.runes[t.cursor:]...)
			t.cursor--
			t.clampOffset()
			return true
		}
		return false

	case KeyDelete, KeyCtrlD:
		if t.cursor < len(t.runes) {
			t.runes = append(t.runes[:t.cursor], t.runes[t.cursor+1:]...)
			t.clampOffset()
			return true
		}
		return false

	case KeyLeft:
		if t.cursor > 0 {
			t.cursor--
			t.clampOffset()
			return true
		}
		return false

	case KeyRight:
		if t.cursor < len(t.runes) {
			t.cursor++
			t.clampOffset()
			return true
		}
		return false

	case KeyHome, KeyCtrlA:
		if t.cursor != 0 {
			t.cursor = 0
			t.clampOffset()
			return true
		}
		return false

	case KeyEnd, KeyCtrlE:
		if t.cursor != len(t.runes) {
			t.cursor = len(t.runes)
			t.clampOffset()
			return true
		}
		return false

	case KeyAltLeft:
		prev := t.prevWordBoundary()
		if prev != t.cursor {
			t.cursor = prev
			t.clampOffset()
			return true
		}
		return false

	case KeyAltRight:
		next := t.nextWordBoundary()
		if next != t.cursor {
			t.cursor = next
			t.clampOffset()
			return true
		}
		return false

	case KeyCtrlW, KeyAltBackspace:
		prev := t.prevWordBoundary()
		if prev < t.cursor {
			t.runes = append(t.runes[:prev], t.runes[t.cursor:]...)
			t.cursor = prev
			t.clampOffset()
			return true
		}
		return false

	case KeyCtrlU:
		if t.cursor > 0 {
			t.runes = t.runes[t.cursor:]
			t.cursor = 0
			t.clampOffset()
			return true
		}
		return false

	case KeyCtrlK:
		if t.cursor < len(t.runes) {
			t.runes = t.runes[:t.cursor]
			t.clampOffset()
			return true
		}
		return false
	}

	return false
}

func (t *TextInput) insertRunes(in []rune) {
	if t.CharLimit > 0 {
		remaining := t.CharLimit - len(t.runes)
		if remaining <= 0 {
			return
		}
		if len(in) > remaining {
			in = in[:remaining]
		}
	}
	next := make([]rune, 0, len(t.runes)+len(in))
	next = append(next, t.runes[:t.cursor]...)
	next = append(next, in...)
	next = append(next, t.runes[t.cursor:]...)
	t.runes = next
	t.cursor += len(in)
	t.clampOffset()
}

func (t *TextInput) prevWordBoundary() int {
	i := t.cursor
	for i > 0 && unicode.IsSpace(t.runes[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(t.runes[i-1]) {
		i--
	}
	return i
}

func (t *TextInput) nextWordBoundary() int {
	i := t.cursor
	n := len(t.runes)
	for i < n && !unicode.IsSpace(t.runes[i]) {
		i++
	}
	for i < n && unicode.IsSpace(t.runes[i]) {
		i++
	}
	return i
}

func (t *TextInput) visibleCols() int {
	if t.Width <= 4 {
		return 4
	}
	return t.Width
}

func countPastedLines(s string) int {
	trimmed := strings.TrimSuffix(s, "\n")
	if trimmed == "" {
		return 1
	}
	return strings.Count(trimmed, "\n") + 1
}

func (t *TextInput) tokenDisplay(r rune) (text string, isPaste bool) {
	if t.EchoMask != 0 {
		return string(t.EchoMask), false
	}
	if ch, ok := t.pasteAt(r); ok {
		return ch.label, true
	}
	return string(r), false
}

func (t *TextInput) tokenWidth(r rune) int {
	text, _ := t.tokenDisplay(r)
	return runewidth.StringWidth(text)
}

func (t *TextInput) sliceDisplayWidth(rs []rune) int {
	w := 0
	for _, r := range rs {
		w += t.tokenWidth(r)
	}
	return w
}

type wrappedLine struct {
	start int
	end   int
}

func (t *TextInput) wrapLines() []wrappedLine {
	if len(t.runes) == 0 {
		return []wrappedLine{{start: 0, end: 0}}
	}
	maxCols := t.visibleCols()
	var lines []wrappedLine

	for pos := 0; pos < len(t.runes); {
		i := pos
		used := 0
		lastBreak := -1
		for i < len(t.runes) {
			rw := t.tokenWidth(t.runes[i])
			if used+rw > maxCols {
				if i == pos {
					// Single token wider than maxCols: consume it so progress is guaranteed.
					i++
				} else if lastBreak > pos {
					i = lastBreak
				}
				break
			}
			used += rw
			i++
			if unicode.IsSpace(t.runes[i-1]) {
				lastBreak = i
			}
		}
		lines = append(lines, wrappedLine{start: pos, end: i})
		pos = i
	}

	// If the final visual line is completely full, open a fresh trailing line for the
	// cursor at len(t.runes) so the cursor moves cleanly onto column 0 of the next line.
	last := lines[len(lines)-1]
	if t.sliceDisplayWidth(t.runes[last.start:last.end]) >= maxCols {
		lines = append(lines, wrappedLine{start: len(t.runes), end: len(t.runes)})
	}
	return lines
}

func (t *TextInput) cursorLineCol(lines []wrappedLine) (lineIdx, col int) {
	if len(lines) == 0 {
		return 0, 0
	}
	for i, ln := range lines {
		if t.cursor >= ln.start && t.cursor < ln.end {
			return i, t.sliceDisplayWidth(t.runes[ln.start:t.cursor])
		}
		if i == len(lines)-1 && t.cursor == ln.end {
			return i, t.sliceDisplayWidth(t.runes[ln.start:ln.end])
		}
	}
	last := lines[len(lines)-1]
	return len(lines) - 1, t.sliceDisplayWidth(t.runes[last.start:last.end])
}

func (t *TextInput) indexAtVisualCol(ln wrappedLine, targetCol int) int {
	used := 0
	for i := ln.start; i < ln.end; i++ {
		rw := t.tokenWidth(t.runes[i])
		if used+rw > targetCol {
			return i
		}
		used += rw
	}
	// If this is not the end of the entire buffer, keep cursor on this line rather than
	// landing on the first rune of the next line (ln.end == next.start).
	if ln.end < len(t.runes) && ln.end > ln.start {
		return ln.end - 1
	}
	return ln.end
}

func (t *TextInput) clampOffset() {
	if t.Wrap {
		lines := t.wrapLines()
		curLine, _ := t.cursorLineCol(lines)
		if t.MaxVisibleLines > 0 && len(lines) > t.MaxVisibleLines {
			if curLine < t.scrollLine {
				t.scrollLine = curLine
			} else if curLine >= t.scrollLine+t.MaxVisibleLines {
				t.scrollLine = curLine - t.MaxVisibleLines + 1
			}
			maxScroll := len(lines) - t.MaxVisibleLines
			if t.scrollLine > maxScroll {
				t.scrollLine = maxScroll
			}
			if t.scrollLine < 0 {
				t.scrollLine = 0
			}
		} else {
			t.scrollLine = 0
		}
		return
	}

	if t.offset > t.cursor {
		t.offset = t.cursor
	}
	if t.offset < 0 {
		t.offset = 0
	}
	maxCols := t.visibleCols() - 1 // reserve 1 cell for trailing cursor block
	for t.offset < t.cursor && t.sliceDisplayWidth(t.runes[t.offset:t.cursor]) > maxCols {
		t.offset++
	}
}

func (t TextInput) renderRange(start, stop int) string {
	var out strings.Builder
	var plain strings.Builder
	flushPlain := func() {
		if plain.Len() > 0 {
			out.WriteString(t.TextStyle.Render(plain.String()))
			plain.Reset()
		}
	}
	for i := start; i < stop; i++ {
		txt, isPaste := t.tokenDisplay(t.runes[i])
		if isPaste {
			flushPlain()
			out.WriteString(t.PasteStyle.Render(txt))
		} else {
			plain.WriteString(txt)
		}
	}
	flushPlain()
	return out.String()
}

// View renders the prompt, visible text (or placeholder), collapsed paste chips, and styled block cursor.
// When Wrap is enabled, long text soft-wraps cleanly across multiple lines aligned under the prompt.
func (t TextInput) View() string {
	prompt := t.PromptStyle.Render(t.Prompt)

	if len(t.runes) == 0 {
		if !t.focused {
			return prompt + t.PlaceholderStyle.Render(t.Placeholder)
		}
		ph := []rune(t.Placeholder)
		if len(ph) == 0 {
			return prompt + t.CursorStyle.Reverse(true).Render(" ")
		}
		first := t.CursorStyle.Reverse(true).Render(string(ph[0]))
		rest := t.PlaceholderStyle.Render(truncateRunesToCols(ph[1:], t.visibleCols()-runewidth.RuneWidth(ph[0])))
		return prompt + first + rest
	}

	if t.Wrap {
		return t.viewWrapped(prompt)
	}

	t.clampOffset()
	maxCols := t.visibleCols()

	// Determine the visible slice starting at t.offset.
	end := t.offset
	used := 0
	for end < len(t.runes) {
		rw := t.tokenWidth(t.runes[end])
		if used+rw > maxCols {
			if end == t.offset {
				// Always show at least one token even if terminal is narrower than a chip.
				end++
			}
			break
		}
		used += rw
		end++
	}

	if !t.focused {
		return prompt + t.renderRange(t.offset, end)
	}

	cursorIdx := t.cursor
	if cursorIdx < t.offset {
		cursorIdx = t.offset
	}
	if cursorIdx > end {
		cursorIdx = end
	}

	before := t.renderRange(t.offset, cursorIdx)
	var cursorCell, after string
	if cursorIdx < len(t.runes) && cursorIdx < end {
		txt, _ := t.tokenDisplay(t.runes[cursorIdx])
		cursorCell = t.CursorStyle.Reverse(true).Render(txt)
		after = t.renderRange(cursorIdx+1, end)
	} else {
		cursorCell = t.CursorStyle.Reverse(true).Render(" ")
	}

	return prompt + before + cursorCell + after
}

func (t TextInput) viewWrapped(prompt string) string {
	t.clampOffset()
	lines := t.wrapLines()
	curLine, _ := t.cursorLineCol(lines)

	startLine := 0
	endLine := len(lines)
	if t.MaxVisibleLines > 0 && len(lines) > t.MaxVisibleLines {
		startLine = t.scrollLine
		if startLine < 0 {
			startLine = 0
		}
		if startLine+t.MaxVisibleLines > len(lines) {
			startLine = len(lines) - t.MaxVisibleLines
		}
		endLine = startLine + t.MaxVisibleLines
	}

	indent := strings.Repeat(" ", runewidth.StringWidth(t.Prompt))
	rendered := make([]string, 0, endLine-startLine)
	for li := startLine; li < endLine; li++ {
		ln := lines[li]
		prefix := indent
		if li == 0 {
			prefix = prompt
		}

		if !t.focused || li != curLine {
			rendered = append(rendered, prefix+t.renderRange(ln.start, ln.end))
			continue
		}

		cursorIdx := t.cursor
		if cursorIdx < ln.start {
			cursorIdx = ln.start
		}
		if cursorIdx > ln.end {
			cursorIdx = ln.end
		}

		before := t.renderRange(ln.start, cursorIdx)
		var cursorCell, after string
		if cursorIdx < ln.end {
			txt, _ := t.tokenDisplay(t.runes[cursorIdx])
			cursorCell = t.CursorStyle.Reverse(true).Render(txt)
			after = t.renderRange(cursorIdx+1, ln.end)
		} else {
			cursorCell = t.CursorStyle.Reverse(true).Render(" ")
		}
		rendered = append(rendered, prefix+before+cursorCell+after)
	}
	return strings.Join(rendered, "\n")
}

func truncateRunesToCols(rs []rune, maxCols int) string {
	if maxCols <= 0 || len(rs) == 0 {
		return ""
	}
	var b strings.Builder
	used := 0
	for _, r := range rs {
		rw := runewidth.RuneWidth(r)
		if used+rw > maxCols {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	return b.String()
}

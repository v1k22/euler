package termui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
)

// TextInput is a lightweight, UTF-8-aware single-line terminal input widget.
type TextInput struct {
	Prompt           string
	Placeholder      string
	PromptStyle      lipgloss.Style
	TextStyle        lipgloss.Style
	PlaceholderStyle lipgloss.Style
	CursorStyle      lipgloss.Style
	CharLimit        int
	Width            int

	runes   []rune
	cursor  int
	offset  int
	focused bool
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

func (t *TextInput) Value() string {
	return string(t.runes)
}

func (t *TextInput) SetValue(s string) {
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
		// Flatten pasted newlines/tabs into single spaces for single-line prompt input.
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

func (t *TextInput) clampOffset() {
	if t.offset > t.cursor {
		t.offset = t.cursor
	}
	if t.offset < 0 {
		t.offset = 0
	}
	maxCols := t.visibleCols() - 1 // reserve 1 cell for trailing cursor block
	for t.offset < t.cursor && runesDisplayWidth(t.runes[t.offset:t.cursor]) > maxCols {
		t.offset++
	}
}

func runesDisplayWidth(rs []rune) int {
	w := 0
	for _, r := range rs {
		w += runewidth.RuneWidth(r)
	}
	return w
}

// View renders the prompt, visible text (or placeholder), and styled block cursor.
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

	t.clampOffset()
	maxCols := t.visibleCols()

	// Determine the visible slice starting at t.offset.
	end := t.offset
	used := 0
	for end < len(t.runes) {
		rw := runewidth.RuneWidth(t.runes[end])
		if used+rw > maxCols {
			break
		}
		used += rw
		end++
	}

	if !t.focused {
		return prompt + t.TextStyle.Render(string(t.runes[t.offset:end]))
	}

	cursorIdx := t.cursor
	if cursorIdx < t.offset {
		cursorIdx = t.offset
	}
	if cursorIdx > end {
		cursorIdx = end
	}

	before := string(t.runes[t.offset:cursorIdx])
	var cursorCell, after string
	if cursorIdx < len(t.runes) && cursorIdx < end {
		cursorCell = t.CursorStyle.Reverse(true).Render(string(t.runes[cursorIdx]))
		after = string(t.runes[cursorIdx+1 : end])
	} else {
		cursorCell = t.CursorStyle.Reverse(true).Render(" ")
	}

	return prompt + t.TextStyle.Render(before) + cursorCell + t.TextStyle.Render(after)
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

package termui

import (
	"strings"
	"testing"
)

func TestTextInputEditingAndPaste(t *testing.T) {
	ti := NewTextInput()
	ti.Width = 20

	for _, r := range "hello world" {
		ti.HandleKey(KeyEvent{Type: KeyRune, Rune: r})
	}
	if ti.Value() != "hello world" {
		t.Fatalf("got %q, want %q", ti.Value(), "hello world")
	}

	// Ctrl+W deletes previous word ("world").
	ti.HandleKey(KeyEvent{Type: KeyCtrlW})
	if ti.Value() != "hello " {
		t.Fatalf("after Ctrl+W got %q, want %q", ti.Value(), "hello ")
	}

	// Paste with newlines flattens into spaces cleanly.
	ti.HandleKey(KeyEvent{Type: KeyPaste, Text: "euler\ntui"})
	if ti.Value() != "hello euler tui" {
		t.Fatalf("after paste got %q, want %q", ti.Value(), "hello euler tui")
	}

	// Home + Ctrl+K clears everything after cursor.
	ti.HandleKey(KeyEvent{Type: KeyHome})
	ti.HandleKey(KeyEvent{Type: KeyRight})
	ti.HandleKey(KeyEvent{Type: KeyCtrlK})
	if ti.Value() != "h" {
		t.Fatalf("after Home+Right+CtrlK got %q, want %q", ti.Value(), "h")
	}

	// Backspace clears last character and View shows placeholder.
	ti.Placeholder = "Type here..."
	ti.HandleKey(KeyEvent{Type: KeyBackspace})
	if ti.Value() != "" {
		t.Fatalf("expected empty value, got %q", ti.Value())
	}
	if !strings.Contains(ti.View(), "ype here...") {
		t.Fatalf("expected placeholder in view, got %q", ti.View())
	}

	// EchoMask hides characters in View() while preserving underlying Value().
	ti.EchoMask = '•'
	ti.HandleKey(KeyEvent{Type: KeyPaste, Text: "sk-secret-1234"})
	if ti.Value() != "sk-secret-1234" {
		t.Fatalf("masked Value() = %q, want sk-secret-1234", ti.Value())
	}
	view := ti.View()
	if strings.Contains(view, "sk-secret") || !strings.Contains(view, "••••") {
		t.Fatalf("expected masked bullets in View(), got %q", view)
	}
}

func TestTextInputCollapsedLargePasteAtomicEditingAndExpansion(t *testing.T) {
	ti := NewTextInput()
	ti.Width = 60
	ti.CollapseLargePastes = true

	// Short single-line paste stays inline.
	ti.HandleKey(KeyEvent{Type: KeyPaste, Text: "analyze: "})
	if ti.Value() != "analyze: " || ti.ExpandedValue() != "analyze: " {
		t.Fatalf("short paste got Value=%q Expanded=%q", ti.Value(), ti.ExpandedValue())
	}

	// Big 449-line paste collapses into an atomic "[pasted 449 lines]" chip while preserving full content.
	var lines []string
	for i := 1; i <= 449; i++ {
		lines = append(lines, "log line content")
	}
	big := strings.Join(lines, "\n") + "\n"
	ti.HandleKey(KeyEvent{Type: KeyPaste, Text: big})

	if got := ti.Value(); got != "analyze: [pasted 449 lines]" {
		t.Fatalf("Display Value = %q, want %q", got, "analyze: [pasted 449 lines]")
	}
	if !strings.Contains(ti.View(), "[pasted 449 lines]") {
		t.Fatalf("expected View() to render [pasted 449 lines], got %q", ti.View())
	}
	if got := ti.ExpandedValue(); got != "analyze: "+big {
		t.Fatalf("ExpandedValue did not preserve full 449-line paste (len=%d want=%d)", len(got), len("analyze: "+big))
	}

	// Single Backspace deletes the entire "[pasted 449 lines]" chip atomically.
	ti.HandleKey(KeyEvent{Type: KeyBackspace})
	if ti.Value() != "analyze: " || ti.ExpandedValue() != "analyze: " {
		t.Fatalf("expected single Backspace to delete entire paste chip, got Value=%q Expanded=%q", ti.Value(), ti.ExpandedValue())
	}
}

func TestTextInputWordWrapAndVerticalCursorMovement(t *testing.T) {
	ti := NewTextInput()
	ti.Width = 20
	ti.Wrap = true
	ti.MaxVisibleLines = 5

	text := "hello world this prompt wraps cleanly onto multiple lines"
	for _, r := range text {
		ti.HandleKey(KeyEvent{Type: KeyRune, Rune: r})
	}

	view := ti.View()
	lines := strings.Split(view, "\n")
	if len(lines) < 3 {
		t.Fatalf("expected wrapped input to span >=3 lines at width 20, got %d:\n%s", len(lines), view)
	}
	if !strings.HasPrefix(lines[0], "❯ ") {
		t.Fatalf("expected first line to start with prompt '❯ ', got %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "  ") {
		t.Fatalf("expected continuation line to align under prompt with 2 spaces, got %q", lines[1])
	}
	// Word wrap must not split "multiple" across lines.
	if !strings.Contains(view, "multiple") {
		t.Fatalf("expected whole word 'multiple' preserved without mid-word split:\n%s", view)
	}

	// MoveUp navigates up through wrapped lines; returns false once on line 0.
	moved := 0
	for ti.MoveUp() {
		moved++
	}
	if moved != len(lines)-1 {
		t.Fatalf("MoveUp moved %d times, want %d", moved, len(lines)-1)
	}
	if ti.MoveUp() {
		t.Fatal("expected MoveUp on top line to return false")
	}

	// MoveDown navigates back down to the bottom line; returns false once at bottom.
	movedDown := 0
	for ti.MoveDown() {
		movedDown++
	}
	if movedDown != len(lines)-1 {
		t.Fatalf("MoveDown moved %d times, want %d", movedDown, len(lines)-1)
	}
	if ti.MoveDown() {
		t.Fatal("expected MoveDown on bottom line to return false")
	}
}

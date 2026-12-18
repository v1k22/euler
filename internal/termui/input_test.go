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
}

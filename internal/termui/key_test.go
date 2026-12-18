package termui

import "testing"

func TestKeyReaderDecodesSequencesAndPaste(t *testing.T) {
	input := "" +
		"a" +
		"λ" +
		"\r" +
		"\x03" +
		"\x1b[A" +
		"\x1b[B" +
		"\x1b[C" +
		"\x1b[D" +
		"\x1b[Z" +
		"\x1b[3~" +
		"\x1bOH" +
		"\x1bOF" +
		"\x1b[200~hello\nworld\x1b[201~" +
		"\x1b"

	kr := newKeyReaderFromBytes([]byte(input))

	want := []KeyEvent{
		{Type: KeyRune, Rune: 'a'},
		{Type: KeyRune, Rune: 'λ'},
		{Type: KeyEnter},
		{Type: KeyCtrlC},
		{Type: KeyUp},
		{Type: KeyDown},
		{Type: KeyRight},
		{Type: KeyLeft},
		{Type: KeyShiftTab},
		{Type: KeyDelete},
		{Type: KeyHome},
		{Type: KeyEnd},
		{Type: KeyPaste, Text: "hello\nworld"},
		{Type: KeyEsc},
	}

	for i, w := range want {
		got, ok := kr.Next()
		if !ok {
			t.Fatalf("event[%d]: unexpected EOF (want %+v)", i, w)
		}
		if got != w {
			t.Fatalf("event[%d] = %+v, want %+v", i, got, w)
		}
	}

	if extra, ok := kr.Next(); ok {
		t.Fatalf("expected EOF, got extra event %+v", extra)
	}
}

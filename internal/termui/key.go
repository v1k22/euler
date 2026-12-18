package termui

import (
	"bytes"
	"io"
	"time"
	"unicode/utf8"
)

// KeyType identifies a normalized terminal keyboard or paste event.
type KeyType int

const (
	KeyUnknown KeyType = iota
	KeyRune
	KeyPaste
	KeyEnter
	KeyTab
	KeyShiftTab
	KeyBackspace
	KeyDelete
	KeyEsc
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyPgUp
	KeyPgDn
	KeyCtrlA
	KeyCtrlC
	KeyCtrlD
	KeyCtrlE
	KeyCtrlK
	KeyCtrlN
	KeyCtrlP
	KeyCtrlU
	KeyCtrlW
	KeyAltLeft
	KeyAltRight
	KeyAltBackspace
)

// KeyEvent represents a decoded user keystroke or bracketed paste payload.
type KeyEvent struct {
	Type KeyType
	Rune rune
	Text string
}

var (
	pasteStartSeq = []byte("\x1b[200~")
	pasteEndSeq   = []byte("\x1b[201~")
)

const escSequenceTimeout = 25 * time.Millisecond

// keyReader decodes raw terminal bytes from a byte channel into KeyEvents.
type keyReader struct {
	ch  <-chan byte
	buf []byte
}

func newKeyReader(r io.Reader, done <-chan struct{}) *keyReader {
	ch := make(chan byte, 256)
	go func() {
		defer close(ch)
		var tmp [256]byte
		for {
			n, err := r.Read(tmp[:])
			for i := 0; i < n; i++ {
				select {
				case ch <- tmp[i]:
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return &keyReader{ch: ch}
}

func newKeyReaderFromBytes(data []byte) *keyReader {
	ch := make(chan byte, len(data))
	for _, b := range data {
		ch <- b
	}
	close(ch)
	return &keyReader{ch: ch}
}

func (k *keyReader) readByte() (byte, bool) {
	if len(k.buf) > 0 {
		b := k.buf[0]
		k.buf = k.buf[1:]
		return b, true
	}
	b, ok := <-k.ch
	return b, ok
}

func (k *keyReader) readByteTimeout(d time.Duration) (byte, bool) {
	if len(k.buf) > 0 {
		b := k.buf[0]
		k.buf = k.buf[1:]
		return b, true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case b, ok := <-k.ch:
		return b, ok
	case <-timer.C:
		return 0, false
	}
}

func (k *keyReader) unread(b ...byte) {
	k.buf = append(b, k.buf...)
}

// Next reads and decodes the next KeyEvent. Returns false on EOF.
func (k *keyReader) Next() (KeyEvent, bool) {
	b, ok := k.readByte()
	if !ok {
		return KeyEvent{}, false
	}

	switch b {
	case 0x01:
		return KeyEvent{Type: KeyCtrlA}, true
	case 0x03:
		return KeyEvent{Type: KeyCtrlC}, true
	case 0x04:
		return KeyEvent{Type: KeyCtrlD}, true
	case 0x05:
		return KeyEvent{Type: KeyCtrlE}, true
	case 0x08, 0x7f:
		return KeyEvent{Type: KeyBackspace}, true
	case 0x09:
		return KeyEvent{Type: KeyTab}, true
	case 0x0a, 0x0d:
		return KeyEvent{Type: KeyEnter}, true
	case 0x0b:
		return KeyEvent{Type: KeyCtrlK}, true
	case 0x0e:
		return KeyEvent{Type: KeyCtrlN}, true
	case 0x10:
		return KeyEvent{Type: KeyCtrlP}, true
	case 0x15:
		return KeyEvent{Type: KeyCtrlU}, true
	case 0x17:
		return KeyEvent{Type: KeyCtrlW}, true
	case 0x1b:
		return k.decodeEscape(), true
	}

	// Printable ASCII.
	if b >= 0x20 && b < 0x7f {
		return KeyEvent{Type: KeyRune, Rune: rune(b)}, true
	}

	// Multi-byte UTF-8 sequence.
	if b >= 0x80 {
		seq := []byte{b}
		for len(seq) < utf8.UTFMax && !utf8.FullRune(seq) {
			nb, ok := k.readByteTimeout(escSequenceTimeout)
			if !ok {
				break
			}
			seq = append(seq, nb)
		}
		r, _ := utf8.DecodeRune(seq)
		if r != utf8.RuneError {
			return KeyEvent{Type: KeyRune, Rune: r}, true
		}
	}

	return KeyEvent{Type: KeyUnknown}, true
}

func (k *keyReader) decodeEscape() KeyEvent {
	b2, ok := k.readByteTimeout(escSequenceTimeout)
	if !ok {
		return KeyEvent{Type: KeyEsc}
	}

	switch b2 {
	case '[':
		return k.decodeCSI()
	case 'O':
		return k.decodeSS3()
	case 0x7f, 0x08:
		return KeyEvent{Type: KeyAltBackspace}
	case 'b':
		return KeyEvent{Type: KeyAltLeft}
	case 'f':
		return KeyEvent{Type: KeyAltRight}
	default:
		return KeyEvent{Type: KeyEsc}
	}
}

func (k *keyReader) decodeSS3() KeyEvent {
	b, ok := k.readByteTimeout(escSequenceTimeout)
	if !ok {
		return KeyEvent{Type: KeyEsc}
	}
	switch b {
	case 'A':
		return KeyEvent{Type: KeyUp}
	case 'B':
		return KeyEvent{Type: KeyDown}
	case 'C':
		return KeyEvent{Type: KeyRight}
	case 'D':
		return KeyEvent{Type: KeyLeft}
	case 'H':
		return KeyEvent{Type: KeyHome}
	case 'F':
		return KeyEvent{Type: KeyEnd}
	default:
		return KeyEvent{Type: KeyUnknown}
	}
}

func (k *keyReader) decodeCSI() KeyEvent {
	var seq []byte
	for len(seq) < 32 {
		b, ok := k.readByteTimeout(escSequenceTimeout)
		if !ok {
			break
		}
		seq = append(seq, b)
		// CSI final byte is in 0x40..0x7E.
		if b >= 0x40 && b <= 0x7e {
			break
		}
	}
	if len(seq) == 0 {
		return KeyEvent{Type: KeyEsc}
	}

	// Bracketed paste start: \x1b[200~
	if string(seq) == "200~" {
		return k.decodeBracketedPaste()
	}

	switch string(seq) {
	case "A":
		return KeyEvent{Type: KeyUp}
	case "B":
		return KeyEvent{Type: KeyDown}
	case "C":
		return KeyEvent{Type: KeyRight}
	case "D":
		return KeyEvent{Type: KeyLeft}
	case "H", "1~", "7~":
		return KeyEvent{Type: KeyHome}
	case "F", "4~", "8~":
		return KeyEvent{Type: KeyEnd}
	case "Z":
		return KeyEvent{Type: KeyShiftTab}
	case "3~":
		return KeyEvent{Type: KeyDelete}
	case "5~":
		return KeyEvent{Type: KeyPgUp}
	case "6~":
		return KeyEvent{Type: KeyPgDn}
	case "1;3D", "1;5D":
		return KeyEvent{Type: KeyAltLeft}
	case "1;3C", "1;5C":
		return KeyEvent{Type: KeyAltRight}
	// Common Kitty keyboard protocol CSI u equivalents.
	case "27u":
		return KeyEvent{Type: KeyEsc}
	case "13u":
		return KeyEvent{Type: KeyEnter}
	case "9u":
		return KeyEvent{Type: KeyTab}
	case "9;2u":
		return KeyEvent{Type: KeyShiftTab}
	case "127u":
		return KeyEvent{Type: KeyBackspace}
	default:
		return KeyEvent{Type: KeyUnknown}
	}
}

func (k *keyReader) decodeBracketedPaste() KeyEvent {
	var out bytes.Buffer
	const maxPasteBytes = 1024 * 1024

	for out.Len() < maxPasteBytes {
		b, ok := k.readByte()
		if !ok {
			break
		}
		out.WriteByte(b)
		if bytes.HasSuffix(out.Bytes(), pasteEndSeq) {
			trimmed := bytes.TrimSuffix(out.Bytes(), pasteEndSeq)
			return KeyEvent{Type: KeyPaste, Text: string(trimmed)}
		}
	}
	return KeyEvent{Type: KeyPaste, Text: out.String()}
}

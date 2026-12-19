package termui

import (
	"bytes"
	"strings"
	"testing"
)

func TestRendererDiffCommitAndShrink(t *testing.T) {
	var out bytes.Buffer
	r := NewRenderer(&out, 40, 20)

	// Initial frame draws all 3 lines inside CSI 2026 synchronized output.
	if err := r.CommitAndRender(nil, "line1\nline2\nline3"); err != nil {
		t.Fatalf("initial render: %v", err)
	}
	first := out.String()
	if !strings.HasPrefix(first, syncStart) || !strings.HasSuffix(first, syncEnd) {
		t.Fatalf("expected synchronized output markers, got %q", first)
	}
	if !strings.Contains(first, "line1") || !strings.Contains(first, "line3") {
		t.Fatalf("expected lines in initial output, got %q", first)
	}

	// Identical frame writes 0 bytes.
	out.Reset()
	if err := r.CommitAndRender(nil, "line1\nline2\nline3"); err != nil {
		t.Fatalf("noop render: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected 0 bytes for unchanged frame, wrote %q", out.String())
	}

	// Single-line change should NOT rewrite unchanged line1 or line3.
	out.Reset()
	if err := r.CommitAndRender(nil, "line1\nLINE_TWO\nline3"); err != nil {
		t.Fatalf("diff render: %v", err)
	}
	diff := out.String()
	if strings.Contains(diff, "line1") || strings.Contains(diff, "line3") {
		t.Fatalf("expected only line2 to be rewritten, got %q", diff)
	}
	if !strings.Contains(diff, "LINE_TWO") {
		t.Fatalf("expected updated line2 in diff, got %q", diff)
	}

	// Shrinking from 3 lines to 1 line emits clearEOS to erase stale rows.
	out.Reset()
	if err := r.CommitAndRender(nil, "line1"); err != nil {
		t.Fatalf("shrink render: %v", err)
	}
	if !strings.Contains(out.String(), clearEOS) {
		t.Fatalf("expected clearEOS when shrinking, got %q", out.String())
	}

	// Commit flushes permanent scrollback with \r\n and draws fresh live region below.
	out.Reset()
	if err := r.CommitAndRender([]string{"Committed answer"}, "prompt bar"); err != nil {
		t.Fatalf("commit render: %v", err)
	}
	committed := out.String()
	if !strings.Contains(committed, "Committed answer"+clearEOL+"\r\n") {
		t.Fatalf("expected CRLF scrollback commit, got %q", committed)
	}
	if !strings.Contains(committed, "prompt bar") {
		t.Fatalf("expected live prompt after commit, got %q", committed)
	}

	// ResetAndCommitAndRender clears scrollback + screen and redraws cleanly inside CSI 2026.
	out.Reset()
	if err := r.ResetAndCommitAndRender([]string{"Expanded block"}, "fresh prompt"); err != nil {
		t.Fatalf("reset render: %v", err)
	}
	resetOut := out.String()
	if !strings.HasPrefix(resetOut, syncStart+clearScrollbackAndScreen) || !strings.HasSuffix(resetOut, syncEnd) {
		t.Fatalf("expected CSI 2026 + scrollback/screen clear, got %q", resetOut)
	}
	if !strings.Contains(resetOut, "Expanded block"+clearEOL+"\r\n") || !strings.Contains(resetOut, "fresh prompt") {
		t.Fatalf("expected replayed block and live prompt after reset, got %q", resetOut)
	}
}

func TestTrimRightSpacesANSIAndCommittedNoPhantomBlankLines(t *testing.T) {
	// Glamour-style ANSI-wrapped trailing spaces must be stripped completely.
	glamourLine := "\x1b[38;5;252mHello world.\x1b[0m\x1b[38;5;252m \x1b[0m\x1b[38;5;252m \x1b[0m\x1b[38;5;252m \x1b[0m"
	if got := TrimRightSpacesANSI(glamourLine); got != "\x1b[38;5;252mHello world.\x1b[0m" {
		t.Fatalf("TrimRightSpacesANSI(glamourLine) = %q", got)
	}

	// Whitespace-only styled line collapses to genuinely empty "".
	glamourBlank := "\x1b[38;5;252m \x1b[0m\x1b[38;5;252m \x1b[0m"
	if got := TrimRightSpacesANSI(glamourBlank); got != "" {
		t.Fatalf("TrimRightSpacesANSI(glamourBlank) = %q, want empty", got)
	}

	// Unclosed ANSI color before trailing spaces appends SGR reset.
	unclosed := "\x1b[32mgreen text   "
	if got := TrimRightSpacesANSI(unclosed); got != "\x1b[32mgreen text\x1b[0m" {
		t.Fatalf("TrimRightSpacesANSI(unclosed) = %q", got)
	}

	// Reverse-video block cursor at end of input line must be preserved in both
	// TrimRightSpacesANSI and live rendering.
	cursorLine := " ❯ hello\x1b[7m \x1b[0m"
	if got := TrimRightSpacesANSI(cursorLine); got != cursorLine {
		t.Fatalf("TrimRightSpacesANSI stripped reverse-video cursor: got %q, want %q", got, cursorLine)
	}
	var liveOut bytes.Buffer
	liveR := NewRenderer(&liveOut, 40, 20)
	if err := liveR.CommitAndRender(nil, cursorLine); err != nil {
		t.Fatalf("live cursor render: %v", err)
	}
	if !strings.Contains(liveOut.String(), "\x1b[7m \x1b[0m") {
		t.Fatalf("expected live renderer to preserve reverse-video cursor, got %q", liveOut.String())
	}

	// Committed block with lines right-padded past terminal width must NOT wrap
	// invisible trailing spaces onto phantom blank lines.
	var out bytes.Buffer
	r := NewRenderer(&out, 40, 20)
	padded := "Line one" + strings.Repeat(" ", 40) + "\nLine two" + strings.Repeat(" ", 40)
	if err := r.CommitOnly([]string{padded}); err != nil {
		t.Fatalf("CommitOnly: %v", err)
	}
	want := syncStart + "Line one" + clearEOL + "\r\nLine two" + clearEOL + "\r\n" + syncEnd
	if out.String() != want {
		t.Fatalf("CommitOnly padded =\n%q\nwant:\n%q", out.String(), want)
	}
}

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

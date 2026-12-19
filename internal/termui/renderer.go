package termui

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
)

const (
	syncStart                = "\x1b[?2026h"
	syncEnd                  = "\x1b[?2026l"
	clearEOL                 = "\x1b[K"
	clearEOS                 = "\x1b[J"
	clearScrollbackAndScreen = "\x1b[3J\x1b[2J\x1b[H"
)

// Renderer draws a live inline region at the bottom of the terminal using
// synchronized differential updates (CSI 2026) and flushes finalized blocks
// permanently into the terminal's native scrollback buffer.
type Renderer struct {
	out       io.Writer
	width     int
	height    int
	prevLines []string
	cursorRow int
}

// NewRenderer creates a Renderer writing to out with the given terminal dimensions.
func NewRenderer(out io.Writer, width, height int) *Renderer {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	return &Renderer{
		out:    out,
		width:  width,
		height: height,
	}
}

// SetSize updates the renderer's tracked terminal dimensions without emitting
// any terminal output (used before an atomic ResetAndCommitAndRender).
func (r *Renderer) SetSize(width, height int) {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	r.width = width
	r.height = height
}

// Resize updates terminal dimensions and clears the existing live region so the
// next Render starts cleanly without stale wrapped rows.
func (r *Renderer) Resize(width, height int) error {
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	var buf bytes.Buffer
	buf.WriteString(syncStart)
	r.clearLiveInto(&buf)
	buf.WriteString(syncEnd)
	r.width = width
	r.height = height
	_, err := r.out.Write(buf.Bytes())
	return err
}

// ClearLive erases the live bottom region and parks the cursor at row 0 of the
// cleared area (used on clean exit so scrollback stays uncluttered).
func (r *Renderer) ClearLive() error {
	if len(r.prevLines) == 0 {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(syncStart)
	r.clearLiveInto(&buf)
	buf.WriteString(syncEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

// CommitAndRender atomically:
//  1. Flushes any committed blocks into native terminal scrollback (if non-empty)
//  2. Diff-renders the live inline view right underneath.
func (r *Renderer) CommitAndRender(committed []string, liveView string) error {
	newLines := r.prepareLiveLines(liveView)

	if len(committed) == 0 {
		return r.diffRender(newLines)
	}

	var buf bytes.Buffer
	buf.WriteString(syncStart)

	// Erase current live region so committed blocks append seamlessly to scrollback.
	r.clearLiveInto(&buf)

	for _, block := range committed {
		writeCommittedBlock(&buf, block, r.width)
	}

	// Draw fresh live region below the committed scrollback output.
	r.drawFullLiveInto(&buf, newLines)

	buf.WriteString(syncEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

// ResetAndCommitAndRender atomically erases the terminal's scrollback and visible
// screen, commits all blocks from the top, and draws the live inline view underneath
// inside a single synchronized (CSI 2026) frame.
func (r *Renderer) ResetAndCommitAndRender(committed []string, liveView string) error {
	newLines := r.prepareLiveLines(liveView)

	var buf bytes.Buffer
	buf.WriteString(syncStart)
	buf.WriteString(clearScrollbackAndScreen)
	r.prevLines = nil
	r.cursorRow = 0

	for _, block := range committed {
		writeCommittedBlock(&buf, block, r.width)
	}
	r.drawFullLiveInto(&buf, newLines)

	buf.WriteString(syncEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

// CommitOnly flushes blocks permanently to native scrollback without drawing a live view.
func (r *Renderer) CommitOnly(committed []string) error {
	if len(committed) == 0 {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(syncStart)
	r.clearLiveInto(&buf)
	for _, block := range committed {
		writeCommittedBlock(&buf, block, r.width)
	}
	buf.WriteString(syncEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

func (r *Renderer) prepareLiveLines(liveView string) []string {
	if liveView == "" {
		return nil
	}
	raw := strings.Split(liveView, "\n")
	lines := make([]string, len(raw))
	for i, line := range raw {
		// Strip stray CR and clamp each live line to terminal width so auto-wrap
		// never desynchronizes our tracked row offsets. Do NOT trim trailing spaces
		// here because interactive widgets (e.g. the reverse-video input cursor
		// `\x1b[7m \x1b[0m`) rely on styled trailing spaces.
		clean := strings.TrimRight(line, "\r")
		if r.width > 0 {
			clean = xansi.Truncate(clean, r.width, "")
		}
		lines[i] = clean
	}
	// Never exceed terminal height in the live region (keep the bottom lines).
	if r.height > 0 && len(lines) > r.height {
		lines = lines[len(lines)-r.height:]
	}
	return lines
}

func (r *Renderer) diffRender(newLines []string) error {
	if slices.Equal(r.prevLines, newLines) {
		return nil
	}

	var buf bytes.Buffer
	buf.WriteString(syncStart)

	if len(r.prevLines) == 0 {
		r.drawFullLiveInto(&buf, newLines)
		buf.WriteString(syncEnd)
		_, err := r.out.Write(buf.Bytes())
		return err
	}

	if len(newLines) == 0 {
		r.clearLiveInto(&buf)
		buf.WriteString(syncEnd)
		_, err := r.out.Write(buf.Bytes())
		return err
	}

	// Find first row where previous and new live frames diverge.
	commonMin := min(len(r.prevLines), len(newLines))
	firstDiff := 0
	for firstDiff < commonMin && r.prevLines[firstDiff] == newLines[firstDiff] {
		firstDiff++
	}

	// Determine the last row in newLines that must be written.
	// If the live region grew or shrank, we walk through the end of newLines so
	// growth allocates rows via \r\n and shrink can cleanly clear the tail with \x1b[J.
	lastWrite := len(newLines) - 1
	if len(newLines) == len(r.prevLines) {
		for lastWrite > firstDiff && r.prevLines[lastWrite] == newLines[lastWrite] {
			lastWrite--
		}
	}

	// Handle pure shrink where all surviving lines matched: move to last surviving line and clear below.
	if firstDiff >= len(newLines) {
		target := len(newLines) - 1
		r.moveToRow(&buf, target)
		buf.WriteString(newLines[target])
		buf.WriteString(clearEOS)
		r.cursorRow = target
		r.prevLines = slices.Clone(newLines)
		buf.WriteString(syncEnd)
		_, err := r.out.Write(buf.Bytes())
		return err
	}

	r.moveToRow(&buf, firstDiff)
	for i := firstDiff; i <= lastWrite; i++ {
		buf.WriteString(newLines[i])
		if i == len(newLines)-1 && len(newLines) < len(r.prevLines) {
			// Clear remainder of this line AND every stale line below it.
			buf.WriteString(clearEOS)
		} else {
			buf.WriteString(clearEOL)
		}
		if i < lastWrite {
			buf.WriteString("\r\n")
		}
	}

	r.cursorRow = lastWrite
	r.prevLines = slices.Clone(newLines)

	buf.WriteString(syncEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

func (r *Renderer) moveToRow(buf *bytes.Buffer, target int) {
	if target < r.cursorRow {
		fmt.Fprintf(buf, "\x1b[%dA", r.cursorRow-target)
	} else if target > r.cursorRow {
		fmt.Fprintf(buf, "\x1b[%dB", target-r.cursorRow)
	}
	buf.WriteByte('\r')
	r.cursorRow = target
}

func (r *Renderer) clearLiveInto(buf *bytes.Buffer) {
	if len(r.prevLines) == 0 {
		return
	}
	if r.cursorRow > 0 {
		fmt.Fprintf(buf, "\x1b[%dA", r.cursorRow)
	}
	buf.WriteByte('\r')
	buf.WriteString(clearEOS)
	r.prevLines = nil
	r.cursorRow = 0
}

func (r *Renderer) drawFullLiveInto(buf *bytes.Buffer, lines []string) {
	if len(lines) == 0 {
		r.prevLines = nil
		r.cursorRow = 0
		return
	}
	for i, line := range lines {
		buf.WriteString(line)
		buf.WriteString(clearEOL)
		if i < len(lines)-1 {
			buf.WriteString("\r\n")
		}
	}
	r.prevLines = slices.Clone(lines)
	r.cursorRow = len(lines) - 1
}

func writeCommittedBlock(buf *bytes.Buffer, block string, width int) {
	if block == "" {
		return
	}
	// Strip right-padded spaces before wrapping so invisible trailing padding
	// never wraps onto phantom blank lines in terminal scrollback or copy-paste.
	block = TrimLinesRightSpacesANSI(block)
	if width > 0 {
		block = xansi.Wrap(block, width, "")
	}
	lines := strings.Split(block, "\n")
	for _, line := range lines {
		buf.WriteString(TrimRightSpacesANSI(line))
		buf.WriteString(clearEOL)
		buf.WriteString("\r\n")
	}
}

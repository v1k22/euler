package termui

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/term"
)

const (
	hideCursor         = "\x1b[?25l"
	showCursor         = "\x1b[?25h"
	enableBracketPaste = "\x1b[?2004h"
	disableBrktPaste   = "\x1b[?2004l"
	defaultTickPeriod  = 80 * time.Millisecond
)

// Program is implemented by an application running on top of termui.
type Program interface {
	Init(ctx *Context)
	OnKey(ev KeyEvent, ctx *Context)
	OnResize(width, height int, ctx *Context)
	OnTick(ctx *Context)
	OnEvent(ev any, ctx *Context)
	View() string
}

// Context provides terminal dimensions, scrollback commit, async event posting,
// and clean shutdown control to a Program.
type Context struct {
	width       int
	height      int
	committed   []string
	resetScreen bool
	eventsCh    chan any
	quit        bool
}

// NewTestContext creates a Context suitable for deterministic unit testing.
func NewTestContext(width, height int) *Context {
	return &Context{
		width:    width,
		height:   height,
		eventsCh: make(chan any, 256),
	}
}

func (c *Context) Width() int  { return c.width }
func (c *Context) Height() int { return c.height }

// Commit queues a rendered block to flush permanently into native terminal scrollback.
func (c *Context) Commit(block string) {
	if block == "" {
		return
	}
	c.committed = append(c.committed, block)
}

// DrainCommitted returns and clears queued scrollback blocks (also useful in tests).
func (c *Context) DrainCommitted() []string {
	if len(c.committed) == 0 {
		return nil
	}
	out := c.committed
	c.committed = nil
	return out
}

// ResetScreen requests clearing the visible terminal and native scrollback buffer
// before flushing subsequent Commit() calls (e.g., to re-render the transcript in a new view).
func (c *Context) ResetScreen() {
	c.resetScreen = true
	c.committed = nil
}

// TakeResetScreen reports and clears any pending ResetScreen request.
func (c *Context) TakeResetScreen() bool {
	v := c.resetScreen
	c.resetScreen = false
	return v
}

// Post sends an asynchronous event from a background goroutine to Program.OnEvent.
func (c *Context) Post(ev any) {
	if c.eventsCh == nil {
		return
	}
	c.eventsCh <- ev
}

// WaitEvent blocks until an async event posted via Post() arrives or timeout elapses (for tests).
func (c *Context) WaitEvent(timeout time.Duration) (any, bool) {
	if c.eventsCh == nil {
		return nil, false
	}
	select {
	case ev := <-c.eventsCh:
		return ev, true
	case <-time.After(timeout):
		return nil, false
	}
}

// Quit requests clean termination of the event loop after the current handler returns.
func (c *Context) Quit() {
	c.quit = true
}

// Quitting reports whether Quit() has been called.
func (c *Context) Quitting() bool {
	return c.quit
}

// Run starts the raw-mode terminal loop for prog using os.Stdin and os.Stdout.
// Native click-and-drag text selection and native scrollback remain enabled by default.
func Run(prog Program) error {
	inFd := int(os.Stdin.Fd())
	outFd := int(os.Stdout.Fd())

	if !term.IsTerminal(inFd) || !term.IsTerminal(outFd) {
		return fmt.Errorf("euler requires an interactive terminal (TTY)")
	}

	origState, err := term.MakeRaw(inFd)
	if err != nil {
		return fmt.Errorf("enter raw mode: %w", err)
	}

	restoreTerminal := func() {
		_, _ = io.WriteString(os.Stdout, disableBrktPaste+showCursor)
		_ = term.Restore(inFd, origState)
	}
	defer func() {
		if r := recover(); r != nil {
			restoreTerminal()
			panic(r)
		}
		restoreTerminal()
	}()

	width, height, err := term.GetSize(outFd)
	if err != nil || width <= 0 || height <= 0 {
		width, height = 80, 24
	}

	_, _ = io.WriteString(os.Stdout, hideCursor+enableBracketPaste)

	renderer := NewRenderer(os.Stdout, width, height)
	ctx := &Context{
		width:    width,
		height:   height,
		eventsCh: make(chan any, 256),
	}

	done := make(chan struct{})
	defer close(done)

	// Decode keyboard & paste events in background.
	keysCh := make(chan KeyEvent, 64)
	kr := newKeyReader(os.Stdin, done)
	go func() {
		defer close(keysCh)
		for {
			ev, ok := kr.Next()
			if !ok {
				return
			}
			select {
			case keysCh <- ev:
			case <-done:
				return
			}
		}
	}()

	// Listen for terminal resize signals and debounce rapid window-drag bursts
	// so scrollback reflow renders once cleanly per resize gesture.
	winchCh := make(chan os.Signal, 8)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	const resizeDebounce = 35 * time.Millisecond
	var (
		resizeTimer *time.Timer
		resizeCh    <-chan time.Time
	)
	defer func() {
		if resizeTimer != nil {
			resizeTimer.Stop()
		}
	}()

	ticker := time.NewTicker(defaultTickPeriod)
	defer ticker.Stop()

	// Initialize and draw first frame.
	prog.Init(ctx)
	prog.OnResize(width, height, ctx)
	if err := renderFrame(renderer, ctx, prog.View()); err != nil {
		return err
	}

	for !ctx.quit {
		select {
		case keyEv, ok := <-keysCh:
			if !ok {
				ctx.quit = true
				break
			}
			prog.OnKey(keyEv, ctx)

		case ev := <-ctx.eventsCh:
			prog.OnEvent(ev, ctx)
			// Coalesce bursty events (e.g. rapid SSE deltas) before rendering once.
		drain:
			for !ctx.quit {
				select {
				case nextEv := <-ctx.eventsCh:
					prog.OnEvent(nextEv, ctx)
				default:
					break drain
				}
			}

		case <-winchCh:
			if resizeTimer == nil {
				resizeTimer = time.NewTimer(resizeDebounce)
			} else {
				if !resizeTimer.Stop() {
					select {
					case <-resizeTimer.C:
					default:
					}
				}
				resizeTimer.Reset(resizeDebounce)
			}
			resizeCh = resizeTimer.C
			continue

		case <-resizeCh:
			resizeCh = nil
			w, h, err := term.GetSize(outFd)
			if err == nil && w > 0 && h > 0 && (w != ctx.width || h != ctx.height) {
				ctx.width = w
				ctx.height = h
				prog.OnResize(w, h, ctx)
				if ctx.TakeResetScreen() {
					renderer.SetSize(w, h)
					if err := renderer.ResetAndCommitAndRender(ctx.DrainCommitted(), prog.View()); err != nil {
						return err
					}
					continue
				}
				if err := renderer.Resize(w, h); err != nil {
					return err
				}
			}

		case <-ticker.C:
			prog.OnTick(ctx)
		}

		if ctx.quit {
			break
		}

		if err := renderFrame(renderer, ctx, prog.View()); err != nil {
			return err
		}
	}

	// Flush any final committed lines and clear the temporary prompt chrome cleanly.
	if final := ctx.DrainCommitted(); len(final) > 0 {
		_ = renderer.CommitOnly(final)
	} else {
		_ = renderer.ClearLive()
	}

	return nil
}

func renderFrame(renderer *Renderer, ctx *Context, view string) error {
	if ctx.TakeResetScreen() {
		return renderer.ResetAndCommitAndRender(ctx.DrainCommitted(), view)
	}
	return renderer.CommitAndRender(ctx.DrainCommitted(), view)
}

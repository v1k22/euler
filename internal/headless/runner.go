package headless

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"euler/internal/agent"
	"euler/internal/bgjob"
	"euler/internal/llm"
	"euler/internal/session"
)

// Options configures a single non-interactive (headless) Euler run.
type Options struct {
	Prompt         string
	SessionID      string
	ModelOverride  string
	EffortOverride string
	WorkDir        string
	Stdout         io.Writer
	Stderr         io.Writer
}

// Result describes the completed headless turn and its persisted session metadata.
type Result struct {
	SessionID      string
	Answer         string
	Model          string
	ThinkingEffort string
	CostUSD        float64
}

// Run executes a prompt turn without a TTY, streaming final answer text to Stdout,
// lightweight progress/session metadata to Stderr, and persisting full conversation
// history + transcript blocks to store. If the model spawns background bash commands,
// Run waits for them to complete and automatically wakes Euler to act on their results.
func Run(ctx context.Context, ag *agent.Agent, store *session.Store, opts Options) (Result, error) {
	prompt := strings.TrimSpace(opts.Prompt)
	if prompt == "" {
		return Result{}, errors.New("prompt cannot be empty in headless mode")
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}

	var (
		sessID    string
		title     string
		createdAt time.Time
		blocks    []session.Block
	)

	if strings.TrimSpace(opts.SessionID) != "" {
		if store == nil {
			return Result{}, errors.New("session store is not configured")
		}
		loaded, err := store.Load(strings.TrimSpace(opts.SessionID))
		if err != nil {
			return Result{}, fmt.Errorf("resume session: %w", err)
		}
		sessID = loaded.ID
		title = loaded.Title
		createdAt = loaded.CreatedAt
		blocks = append(blocks, loaded.Blocks...)
		ag.SetHistory(loaded.Messages)
		ag.SetSessionCostUSD(loaded.CostUSD)

		if opts.ModelOverride == "" && loaded.Model != "" {
			ag.SetModel(loaded.Model)
		}
		if opts.EffortOverride == "" && loaded.ThinkingEffort != "" {
			ag.SetThinkingEffort(loaded.ThinkingEffort)
		}
	} else {
		now := time.Now()
		sessID = session.NewID(now)
		createdAt = now
		title = session.DeriveTitle(prompt)
	}

	if opts.ModelOverride != "" {
		ag.SetModel(opts.ModelOverride)
	}
	if opts.EffortOverride != "" {
		ag.SetThinkingEffort(opts.EffortOverride)
	}

	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	if title == "" {
		title = session.DeriveTitle(prompt)
	}

	ag.SetSessionID(sessID)
	fmt.Fprintf(stderr, "session: %s (%s, thinking: %s)\n", sessID, ag.Model(), ag.ThinkingEffort())

	var allAnswers strings.Builder

	runOneTurn := func(turnPrompt string, recordUserBlock bool) error {
		if recordUserBlock {
			blocks = append(blocks, session.Block{
				Kind: "user",
				Text: turnPrompt,
			})
		}

		events := make(chan agent.Event, 128)
		go func() {
			defer close(events)
			ag.RunTurn(ctx, turnPrompt, events)
		}()

		var (
			activeBlock *session.Block
			answerBuf   strings.Builder
			turnErr     error
		)

		flushActive := func() {
			if activeBlock != nil {
				blocks = append(blocks, *activeBlock)
				activeBlock = nil
			}
		}

		for ev := range events {
			switch ev.Type {
			case agent.EventThinkingStart:
				flushActive()
				if ev.Iteration > 1 {
					fmt.Fprintln(stderr, "[thinking again ...]")
				} else {
					fmt.Fprintln(stderr, "[thinking ...]")
				}
				activeBlock = &session.Block{
					Kind:      "thinking",
					Iteration: ev.Iteration,
				}

			case agent.EventThinkingDelta:
				if activeBlock != nil && activeBlock.Kind == "thinking" {
					activeBlock.Text += ev.Text
				}

			case agent.EventThinkingEnd:
				if activeBlock != nil && activeBlock.Kind == "thinking" {
					activeBlock.Duration = ev.Duration
					flushActive()
				}

			case agent.EventToolCallStart:
				flushActive()
				if ev.Background {
					fmt.Fprintf(stderr, "[tool: %s (background)] $ %s\n", ev.ToolName, ev.Command)
				} else {
					fmt.Fprintf(stderr, "[tool: %s] $ %s\n", ev.ToolName, ev.Command)
				}
				activeBlock = &session.Block{
					Kind:       "tool_call",
					ToolName:   ev.ToolName,
					Command:    ev.Command,
					Background: ev.Background,
				}

			case agent.EventToolCallEnd:
				if activeBlock != nil && activeBlock.Kind == "tool_call" {
					activeBlock.Output = ev.Output
					activeBlock.ExitCode = ev.ExitCode
					activeBlock.Duration = ev.Duration
					activeBlock.TimedOut = ev.TimedOut
					activeBlock.Background = ev.Background
					activeBlock.JobID = ev.JobID
					flushActive()
				}
				if ev.Background {
					if ev.ExitCode == 0 {
						fmt.Fprintf(stderr, "[tool: %s] started %s in background\n", ev.ToolName, ev.JobID)
					} else {
						fmt.Fprintf(stderr, "[tool: %s] failed to start background job (exit %d)\n", ev.ToolName, ev.ExitCode)
					}
				} else if ev.TimedOut {
					fmt.Fprintf(stderr, "[tool: %s] timed out (%s)\n", ev.ToolName, ev.Duration.Round(time.Millisecond))
				} else {
					fmt.Fprintf(stderr, "[tool: %s] exit %d (%s)\n", ev.ToolName, ev.ExitCode, ev.Duration.Round(time.Millisecond))
				}

			case agent.EventAnswerStart:
				flushActive()
				activeBlock = &session.Block{
					Kind: "answer",
				}

			case agent.EventAnswerDelta:
				if activeBlock != nil && activeBlock.Kind == "answer" {
					activeBlock.Text += ev.Text
				}

			case agent.EventAnswerEnd:
				if activeBlock != nil && activeBlock.Kind == "answer" {
					if ev.HasToolCalls {
						// Mid-chain tool narration: preserve in session blocks for TUI views,
						// while keeping headless stdout strictly pure final answer.
						activeBlock.Intermediate = true
						flushActive()
					} else {
						answerBuf.WriteString(activeBlock.Text)
						_, _ = io.WriteString(stdout, activeBlock.Text)
						flushActive()
					}
				}

			case agent.EventError:
				flushActive()
				if ev.Err != nil {
					turnErr = ev.Err
				} else {
					turnErr = errors.New("unknown agent error")
				}

			case agent.EventTurnDone:
				flushActive()
			}
		}

		ans := answerBuf.String()
		if ans != "" {
			if !strings.HasSuffix(ans, "\n") {
				_, _ = io.WriteString(stdout, "\n")
				ans += "\n"
			}
			allAnswers.WriteString(ans)
		}

		return turnErr
	}

	if err := runOneTurn(prompt, true); err != nil {
		return Result{
			SessionID:      sessID,
			Answer:         allAnswers.String(),
			Model:          ag.Model(),
			ThinkingEffort: ag.ThinkingEffort(),
		}, err
	}

	// If any background bash jobs were spawned, wait for them and automatically wake Euler.
	if bgMgr := ag.BackgroundManager(); bgMgr != nil {
		for {
			done := bgMgr.DrainUnnotifiedFinished()
			if len(done) > 0 {
				for _, j := range done {
					fmt.Fprintf(stderr, "[bg: %s] finished (exit %d, %s) $ %s\n",
						j.ID, j.ExitCode, j.Duration.Round(time.Millisecond), bgjob.OneLineCommand(j.Command))
					blocks = append(blocks, session.Block{
						Kind:     "bg_done",
						ToolName: "bg:" + j.ID,
						JobID:    j.ID,
						Command:  j.Command,
						Output:   j.Output,
						ExitCode: j.ExitCode,
						Duration: j.Duration,
					})
				}
				wakePrompt := agent.FormatBackgroundWakePrompt(done)
				if err := runOneTurn(wakePrompt, false); err != nil {
					return Result{
						SessionID:      sessID,
						Answer:         allAnswers.String(),
						Model:          ag.Model(),
						ThinkingEffort: ag.ThinkingEffort(),
					}, err
				}
				continue
			}
			if !bgMgr.HasRunning() {
				break
			}
			select {
			case <-bgMgr.CompletedCh():
			case <-ctx.Done():
				return Result{
					SessionID:      sessID,
					Answer:         allAnswers.String(),
					Model:          ag.Model(),
					ThinkingEffort: ag.ThinkingEffort(),
				}, ctx.Err()
			}
		}
	}

	// Post-run auto-compaction (only after the current run and any background wake-ups finish).
	if ag.ShouldAutoCompact() {
		if _, err := ag.Compact(ctx); err != nil {
			fmt.Fprintf(stderr, "euler: auto-compaction warning: %v\n", err)
		} else {
			fmt.Fprintln(stderr, "-------- compacted -------")
			blocks = append(blocks, session.Block{Kind: "compacted"})
		}
	}

	if store != nil {
		history := ag.History()
		sess := session.Session{
			ID:             sessID,
			Title:          title,
			CreatedAt:      createdAt,
			UpdatedAt:      time.Now(),
			WorkDir:        opts.WorkDir,
			Model:          ag.Model(),
			ThinkingEffort: ag.ThinkingEffort(),
			TurnCount:      countUserTurns(history),
			CostUSD:        ag.SessionCostUSD(),
			Messages:       history,
			Blocks:         blocks,
		}
		if err := store.Save(sess); err != nil {
			return Result{SessionID: sessID, Answer: allAnswers.String(), Model: ag.Model(), ThinkingEffort: ag.ThinkingEffort()},
				fmt.Errorf("save session: %w", err)
		}
	}

	return Result{
		SessionID:      sessID,
		Answer:         allAnswers.String(),
		Model:          ag.Model(),
		ThinkingEffort: ag.ThinkingEffort(),
		CostUSD:        ag.SessionCostUSD(),
	}, nil
}

func countUserTurns(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

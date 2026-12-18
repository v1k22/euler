package tui

import (
	"context"
	"strings"
	"time"

	"euler/internal/agent"
	"euler/internal/settings"
	"euler/internal/termui"
)

const enhancedSummaryTimeout = 20 * time.Second

type enhancedSummaryMsg struct {
	runID   int
	seq     int
	summary string
	err     error
}

type enhancedBatchJob struct {
	seq     int
	summary string
	done    bool
	err     error
}

// enhancedTurnState tracks background step-batch summarization for a single turn
// that began while Enhanced view was active.
type enhancedTurnState struct {
	runID          int
	active         bool
	userPrompt     string
	stepStartIdx   int
	unsummarized   []transcriptBlock
	nextSeq        int
	flushedSeq     int
	committedCount int
	batches        map[int]*enhancedBatchJob
	priorSummaries []string
	batchCtx       context.Context
	batchCancel    context.CancelFunc

	// Queued final answer state while waiting for pending Enhanced summaries.
	holdingAnswer bool
	answerIter    int
	answerBuf     strings.Builder
	answerEnded   bool
	turnDone      bool
}

func (m *App) enhancedBatchSteps() int {
	return settings.NormalizeEnhancedSteps(m.userSettings.EnhancedSteps)
}

func (m *App) enhancedModelName() string {
	if s := strings.TrimSpace(m.userSettings.EnhancedModel); s != "" {
		return s
	}
	return settings.DefaultEnhancedModel
}

func (m *App) beginEnhancedTurn(userPrompt string) {
	m.cancelEnhancedTurn()
	if !m.isEnhancedView() {
		return
	}
	m.enhancedRunSeq++
	batchCtx, cancel := context.WithCancel(context.Background())
	m.enhanced = &enhancedTurnState{
		runID:        m.enhancedRunSeq,
		active:       true,
		userPrompt:   userPrompt,
		stepStartIdx: len(m.blocks),
		batches:      make(map[int]*enhancedBatchJob),
		batchCtx:     batchCtx,
		batchCancel:  cancel,
	}
	m.enhancedAnswerGap = false
}

func (m *App) cancelEnhancedTurn() {
	if m.enhanced != nil {
		if m.enhanced.batchCancel != nil {
			m.enhanced.batchCancel()
		}
		m.enhanced = nil
	}
	m.enhancedAnswerGap = false
}

func (m *App) enhancedTurnActive() bool {
	return m.enhanced != nil && m.enhanced.active
}

func (m *App) hasPendingEnhancedBatches() bool {
	return m.enhanced != nil && m.enhanced.active && m.enhanced.flushedSeq < m.enhanced.nextSeq
}

// recordEnhancedStep appends a completed inner-chain step to the current Enhanced
// turn's buffer and dispatches a non-blocking background summary call whenever the
// configured batch size (default 5 steps) is reached.
func (m *App) recordEnhancedStep(b transcriptBlock, ctx *termui.Context) {
	if !m.enhancedTurnActive() {
		return
	}
	m.enhanced.unsummarized = append(m.enhanced.unsummarized, b)
	if len(m.enhanced.unsummarized) >= m.enhancedBatchSteps() {
		m.dispatchEnhancedBatch(ctx)
	}
}

func (m *App) dispatchEnhancedBatch(ctx *termui.Context) {
	st := m.enhanced
	if st == nil || !st.active || len(st.unsummarized) == 0 || m.agent == nil || ctx == nil {
		return
	}

	steps := make([]agent.EnhancedStep, 0, len(st.unsummarized))
	for _, b := range st.unsummarized {
		steps = append(steps, agent.EnhancedStep{
			Kind:     blockKindToString(b.kind),
			Text:     b.text,
			Command:  b.command,
			Output:   b.output,
			ExitCode: b.exitCode,
			TimedOut: b.timedOut,
			JobID:    b.jobID,
		})
	}
	st.unsummarized = nil

	seq := st.nextSeq
	st.nextSeq++
	st.batches[seq] = &enhancedBatchJob{seq: seq}

	runID := st.runID
	userPrompt := st.userPrompt
	prior := append([]string(nil), st.priorSummaries...)
	model := m.enhancedModelName()
	parentCtx := st.batchCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	go func() {
		reqCtx, cancel := context.WithTimeout(parentCtx, enhancedSummaryTimeout)
		defer cancel()
		summary, err := m.agent.SummarizeEnhancedBatch(reqCtx, model, userPrompt, prior, steps)
		ctx.Post(enhancedSummaryMsg{
			runID:   runID,
			seq:     seq,
			summary: summary,
			err:     err,
		})
	}()
}

func (m *App) handleEnhancedSummary(msg enhancedSummaryMsg, ctx *termui.Context) {
	st := m.enhanced
	if st == nil || !st.active || msg.runID != st.runID {
		return
	}
	job, ok := st.batches[msg.seq]
	if !ok {
		return
	}
	job.done = true
	job.err = msg.err
	if msg.err == nil {
		job.summary = strings.TrimSpace(msg.summary)
	}

	m.drainReadyEnhancedSummaries(ctx)

	// Only release the queued final answer once the answer stream itself has ended
	// (confirming HasToolCalls==false and dispatching any leftover unsummarized steps),
	// OR the turn ended without an answer, AND zero unsummarized/in-flight batches remain.
	if ((st.holdingAnswer && st.answerEnded) || st.turnDone) && len(st.unsummarized) == 0 && !m.hasPendingEnhancedBatches() {
		m.releaseQueuedAnswer(ctx)
	}
}

func (m *App) drainReadyEnhancedSummaries(ctx *termui.Context) {
	st := m.enhanced
	if st == nil || !st.active {
		return
	}
	for {
		job, ok := st.batches[st.flushedSeq]
		if !ok || !job.done {
			break
		}
		if job.summary != "" {
			sb := transcriptBlock{
				kind: blockEnhancedSummary,
				text: job.summary,
			}
			m.blocks = append(m.blocks, sb)
			st.priorSummaries = append(st.priorSummaries, job.summary)
			st.committedCount++
			if ctx != nil && m.isEnhancedView() {
				if rendered := m.renderBlock(&m.blocks[len(m.blocks)-1], false); rendered != "" {
					ctx.Commit(rendered)
				}
			}
		}
		st.flushedSeq++
	}
}

// onEnhancedAnswerStart buffers incoming assistant text without dispatching a
// final batch yet, because the model may follow short preamble text with tool_calls
// (mid-chain narration) rather than ending the turn.
func (m *App) onEnhancedAnswerStart(iter int, ctx *termui.Context) bool {
	if !m.enhancedTurnActive() {
		return false
	}
	m.enhanced.holdingAnswer = true
	m.enhanced.answerIter = iter
	m.enhanced.answerBuf.Reset()
	m.enhanced.answerEnded = false
	return true
}

func (m *App) onEnhancedAnswerDelta(text string) bool {
	if m.enhanced != nil && m.enhanced.holdingAnswer {
		m.enhanced.answerBuf.WriteString(text)
		return true
	}
	return false
}

// onEnhancedAnswerEnd handles the end of an assistant content stream in Enhanced mode:
//   - If hasToolCalls is true, the text was mid-chain preamble before tool calls, so we
//     discard it cleanly without printing an intermediate Euler block or flushing a batch.
//   - If hasToolCalls is false, it is the true final answer: dispatch any leftover (< N)
//     steps, wait for all pending summaries to flush in order, and then print the answer.
func (m *App) onEnhancedAnswerEnd(hasToolCalls bool, ctx *termui.Context) bool {
	if m.enhanced == nil || !m.enhanced.holdingAnswer {
		return false
	}
	if hasToolCalls {
		// Record intermediate narration losslessly in m.blocks (visible if user later
		// switches to minimalistic/default/expanded), without displaying it in Enhanced
		// or prematurely flushing an Enhanced summary batch.
		if txt := strings.TrimSpace(m.enhanced.answerBuf.String()); txt != "" {
			m.blocks = append(m.blocks, transcriptBlock{
				kind:         blockAnswer,
				iteration:    m.enhanced.answerIter,
				text:         m.enhanced.answerBuf.String(),
				intermediate: true,
			})
		}
		m.enhanced.holdingAnswer = false
		m.enhanced.answerBuf.Reset()
		m.enhanced.answerEnded = false
		return true
	}

	m.enhanced.answerEnded = true
	if len(m.enhanced.unsummarized) > 0 {
		m.dispatchEnhancedBatch(ctx)
	}
	if m.hasPendingEnhancedBatches() {
		m.statusLabel = "summarizing..."
		return true
	}
	m.releaseQueuedAnswer(ctx)
	return true
}

func (m *App) onEnhancedTurnDone(ctx *termui.Context) bool {
	if !m.enhancedTurnActive() {
		return false
	}
	if len(m.enhanced.unsummarized) > 0 {
		m.dispatchEnhancedBatch(ctx)
	}
	if m.enhanced.holdingAnswer || m.hasPendingEnhancedBatches() {
		m.enhanced.turnDone = true
		m.statusLabel = "summarizing..."
		return true
	}
	return false
}

func (m *App) releaseQueuedAnswer(ctx *termui.Context) {
	st := m.enhanced
	if st == nil {
		return
	}
	wasHolding := st.holdingAnswer
	answerText := st.answerBuf.String()
	answerIter := st.answerIter
	answerEnded := st.answerEnded
	turnDone := st.turnDone
	hasSummaries := st.committedCount > 0

	st.holdingAnswer = false
	st.answerBuf.Reset()
	st.answerEnded = false

	if wasHolding {
		if answerEnded {
			m.enhancedAnswerGap = false
			m.commitBlock(transcriptBlock{
				kind:      blockAnswer,
				iteration: answerIter,
				text:      answerText,
			}, ctx)
		} else {
			m.enhancedAnswerGap = hasSummaries
			m.statusLabel = "answering..."
			m.liveBlock = &transcriptBlock{
				kind:      blockAnswer,
				iteration: answerIter,
				text:      answerText,
				active:    true,
			}
		}
	}

	if turnDone {
		m.cancelEnhancedTurn()
		m.completeTurn(ctx)
	}
}

func (m *App) renderEnhancedLiveLine() string {
	st := m.enhanced
	if st == nil || !st.active {
		return ""
	}
	var group []transcriptBlock
	if st.stepStartIdx >= 0 && st.stepStartIdx <= len(m.blocks) {
		group = m.blocks[st.stepStartIdx:]
	}
	summary := summarizeInnerChain(group, m.liveBlock, m.busy)
	if !summary.active && !st.holdingAnswer {
		return ""
	}
	if st.holdingAnswer && st.answerEnded {
		summary.active = true
		summary.activeKind = blockEnhancedSummary // signals "Summarizing..." suffix
		summary.activePreview = ""
	}
	return m.renderMinimalisticChain(summary, m.contentWidth(), m.spinnerView())
}

package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/llm"
	"euler/internal/projectctx"
	"euler/internal/session"
	"euler/internal/termui"
	"euler/internal/tool"
)

const maxVisibleSessions = 8

func blockKindToString(k blockKind) string {
	switch k {
	case blockUser:
		return "user"
	case blockThinking:
		return "thinking"
	case blockToolCall:
		return "tool_call"
	case blockBgDone:
		return "bg_done"
	case blockEnhancedSummary:
		return "enhanced_summary"
	case blockAnswer:
		return "answer"
	case blockError:
		return "error"
	case blockSystem:
		return "system"
	case blockCompacted:
		return "compacted"
	default:
		return "system"
	}
}

func stringToBlockKind(s string) blockKind {
	switch s {
	case "user":
		return blockUser
	case "thinking":
		return blockThinking
	case "tool_call":
		return blockToolCall
	case "bg_done":
		return blockBgDone
	case "enhanced_summary":
		return blockEnhancedSummary
	case "answer":
		return blockAnswer
	case "error":
		return blockError
	case "compacted":
		return blockCompacted
	default:
		return blockSystem
	}
}

func blocksToSession(blocks []transcriptBlock) []session.Block {
	out := make([]session.Block, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, session.Block{
			Kind:         blockKindToString(b.kind),
			Iteration:    b.iteration,
			Text:         b.text,
			ToolName:     b.toolName,
			Command:      b.command,
			Output:       b.output,
			ExitCode:     b.exitCode,
			Duration:     b.duration,
			TimedOut:     b.timedOut,
			Background:   b.background,
			JobID:        b.jobID,
			Intermediate: b.intermediate,
		})
	}
	return out
}

func blocksFromSession(sess session.Session) []transcriptBlock {
	if len(sess.Blocks) > 0 {
		out := make([]transcriptBlock, 0, len(sess.Blocks))
		for _, b := range sess.Blocks {
			out = append(out, transcriptBlock{
				kind:         stringToBlockKind(b.Kind),
				iteration:    b.Iteration,
				text:         b.Text,
				toolName:     b.ToolName,
				command:      b.Command,
				output:       b.Output,
				exitCode:     b.ExitCode,
				duration:     b.Duration,
				timedOut:     b.TimedOut,
				background:   b.Background,
				jobID:        b.JobID,
				intermediate: b.Intermediate,
			})
		}
		return out
	}

	return reconstructBlocksFromMessages(sess.Messages)
}

func reconstructBlocksFromMessages(msgs []llm.Message) []transcriptBlock {
	var out []transcriptBlock
	toolIdxByID := make(map[string]int)
	iter := 0

	for _, msg := range msgs {
		switch msg.Role {
		case "user":
			iter = 0
			out = append(out, transcriptBlock{
				kind: blockUser,
				text: msg.Content,
			})
		case "assistant":
			iter++
			if strings.TrimSpace(msg.ReasoningContent) != "" {
				out = append(out, transcriptBlock{
					kind:      blockThinking,
					iteration: iter,
					text:      msg.ReasoningContent,
				})
			}
			for _, tc := range msg.ToolCalls {
				cmd := tc.Function.Arguments
				if tc.Function.Name == tool.BashToolName {
					if parsed, err := tool.ParseBashArgs(tc.Function.Arguments); err == nil {
						cmd = parsed
					}
				}
				out = append(out, transcriptBlock{
					kind:     blockToolCall,
					toolName: tc.Function.Name,
					command:  cmd,
				})
				if tc.ID != "" {
					toolIdxByID[tc.ID] = len(out) - 1
				}
			}
			if strings.TrimSpace(msg.Content) != "" {
				out = append(out, transcriptBlock{
					kind:         blockAnswer,
					text:         msg.Content,
					intermediate: len(msg.ToolCalls) > 0,
				})
			}
		case "tool":
			if idx, ok := toolIdxByID[msg.ToolCallID]; ok && idx >= 0 && idx < len(out) {
				out[idx].output = msg.Content
			}
		}
	}
	return out
}

func countUserTurns(msgs []llm.Message) int {
	n := 0
	for _, msg := range msgs {
		if msg.Role == "user" {
			n++
		}
	}
	return n
}

func firstUserPrompt(msgs []llm.Message) string {
	for _, msg := range msgs {
		if msg.Role == "user" && strings.TrimSpace(msg.Content) != "" {
			return msg.Content
		}
	}
	return ""
}

func (m *App) saveCurrentSession(ctx *termui.Context) {
	if m.store == nil {
		return
	}
	history := m.agent.History()
	turns := countUserTurns(history)
	if turns == 0 {
		return
	}

	now := time.Now()
	if m.sessionID == "" {
		m.sessionID = session.NewID(now)
		m.sessionCreatedAt = now
		if m.agent != nil {
			m.agent.SetSessionID(m.sessionID)
		}
	}
	if m.sessionCreatedAt.IsZero() {
		m.sessionCreatedAt = now
	}
	if m.sessionTitle == "" {
		m.sessionTitle = session.DeriveTitle(firstUserPrompt(history))
	}

	sess := session.Session{
		ID:             m.sessionID,
		Title:          m.sessionTitle,
		CreatedAt:      m.sessionCreatedAt,
		UpdatedAt:      now,
		WorkDir:        m.workDir,
		Model:          m.modelName,
		ThinkingEffort: m.thinkingEffort,
		TurnCount:      turns,
		CostUSD:        m.agent.SessionCostUSD(),
		Messages:       history,
		Blocks:         blocksToSession(m.blocks),
	}

	if err := m.store.Save(sess); err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("failed to save session: %v", err),
		}, ctx)
	}
}

func (m *App) handleNewCommand(ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1
	m.slashDismissed = false
	m.slashIdx = 0

	// Persist the outgoing session first so it stays resumable via /resume (no-op if empty).
	m.saveCurrentSession(ctx)

	m.cancelEnhancedTurn()
	if m.bgMgr != nil {
		_ = m.bgMgr.DrainUnnotifiedFinished()
	}
	if m.workDir != "" {
		m.SetProjectContext(projectctx.Discover(m.workDir, projectctx.DefaultGlobalDir()))
	}
	if m.agent != nil {
		m.agent.Reset()
		m.agent.SetSessionID("")
	}

	// Restore sticky default model for the new session (so resuming an older session
	// with a different model does not leak into subsequent new sessions).
	if defModel := llm.NormalizeModelID(m.userSettings.DefaultModel); defModel != "" && defModel != m.modelName {
		m.modelName = defModel
		m.models = ensureModelInList(m.models, defModel)
		if m.agent != nil {
			m.agent.SetModel(defModel)
		}
		m.syncModelContextWindow()
	}

	m.sessionID = ""
	m.sessionTitle = ""
	m.sessionCreatedAt = time.Time{}
	m.blocks = nil
	m.liveBlock = nil
	m.chainGroupStart = -1
	m.userTurns = 0
	m.promptHist = nil
	m.pendingSteers = nil
	m.mode = modePrompt
	m.input.Placeholder = defaultInputPlaceholder
	m.input.Focus()

	if ctx != nil {
		ctx.ResetScreen()
		ctx.Commit(m.renderStartupBanner() + "\n")
	}
}

func (m *App) handleResumeCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	if m.store == nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: "session storage is not configured",
		}, ctx)
		return
	}

	fields := strings.Fields(cmdText)
	if len(fields) >= 2 {
		sess, err := m.store.Load(fields[1])
		if err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: err.Error(),
			}, ctx)
			return
		}
		m.applyResumedSession(sess, ctx)
		return
	}

	summaries, err := m.store.List()
	if err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("failed to list sessions: %v", err),
		}, ctx)
		return
	}

	m.sessions = summaries
	m.mode = modeSessionPicker
	m.sessionIdx = 0
	m.sessionScroll = 0
	for i, s := range summaries {
		if s.ID == m.sessionID {
			m.sessionIdx = i
			break
		}
	}
	m.adjustSessionScroll()
	m.input.Blur()
}

func (m *App) handleSessionPickerKey(ev termui.KeyEvent, ctx *termui.Context) {
	switch ev.Type {
	case termui.KeyEsc:
		m.mode = modePrompt
		m.input.Focus()

	case termui.KeyUp, termui.KeyCtrlP:
		if len(m.sessions) > 0 {
			m.sessionIdx = (m.sessionIdx - 1 + len(m.sessions)) % len(m.sessions)
			m.adjustSessionScroll()
		}

	case termui.KeyDown, termui.KeyCtrlN:
		if len(m.sessions) > 0 {
			m.sessionIdx = (m.sessionIdx + 1) % len(m.sessions)
			m.adjustSessionScroll()
		}

	case termui.KeyRune:
		switch ev.Rune {
		case 'q':
			m.mode = modePrompt
			m.input.Focus()
		case 'k':
			if len(m.sessions) > 0 {
				m.sessionIdx = (m.sessionIdx - 1 + len(m.sessions)) % len(m.sessions)
				m.adjustSessionScroll()
			}
		case 'j':
			if len(m.sessions) > 0 {
				m.sessionIdx = (m.sessionIdx + 1) % len(m.sessions)
				m.adjustSessionScroll()
			}
		}

	case termui.KeyEnter:
		if len(m.sessions) == 0 || m.sessionIdx < 0 || m.sessionIdx >= len(m.sessions) {
			m.mode = modePrompt
			m.input.Focus()
			return
		}
		chosen := m.sessions[m.sessionIdx]
		sess, err := m.store.Load(chosen.ID)
		m.mode = modePrompt
		m.input.Focus()
		if err != nil {
			m.commitBlock(transcriptBlock{
				kind: blockError,
				text: fmt.Sprintf("failed to resume session %s: %v", chosen.ID, err),
			}, ctx)
		} else {
			m.applyResumedSession(sess, ctx)
		}
	}
}

func (m *App) adjustSessionScroll() {
	if len(m.sessions) <= maxVisibleSessions {
		m.sessionScroll = 0
		return
	}
	if m.sessionIdx < m.sessionScroll {
		m.sessionScroll = m.sessionIdx
	} else if m.sessionIdx >= m.sessionScroll+maxVisibleSessions {
		m.sessionScroll = m.sessionIdx - maxVisibleSessions + 1
	}
}

func (m *App) applyResumedSession(sess session.Session, ctx *termui.Context) {
	m.cancelEnhancedTurn()
	m.sessionID = sess.ID
	m.sessionTitle = sess.Title
	m.sessionCreatedAt = sess.CreatedAt

	m.agent.SetSessionID(sess.ID)
	m.agent.SetHistory(sess.Messages)
	m.agent.SetSessionCostUSD(sess.CostUSD)
	if sess.Model != "" {
		m.modelName = sess.Model
		m.agent.SetModel(sess.Model)
		m.models = ensureModelInList(m.models, sess.Model)
		m.syncModelContextWindow()
	}
	if sess.ThinkingEffort != "" {
		norm := llm.NormalizeEffort(sess.ThinkingEffort)
		m.thinkingEffort = norm
		m.pickerEffort = norm
		m.agent.SetThinkingEffort(norm)
	}

	restored := blocksFromSession(sess)
	m.blocks = restored
	m.promptHist = nil
	m.userTurns = 0
	for _, b := range restored {
		if b.kind == blockUser && strings.TrimSpace(b.text) != "" {
			m.promptHist = append(m.promptHist, b.text)
			m.userTurns++
		}
	}
	m.histIdx = -1

	// Flush restored session blocks into native scrollback so the user can scroll & select them freely.
	if ctx != nil {
		label := sess.Title
		if label == "" {
			label = sess.ID
		}
		headerNotice := transcriptBlock{
			kind: blockSystem,
			text: fmt.Sprintf("Resumed session %s · %s (%s, thinking: %s)", shortSessionID(sess.ID), label, m.modelName, m.thinkingEffort),
		}
		ctx.Commit(m.renderBlock(&headerNotice, false) + "\n")
		m.replayBlocks(ctx)
	}
}

// renderSessionPicker renders the borderless bottom /resume picker matching /model and /.
func (m *App) renderSessionPicker() string {
	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	var lines []string

	if len(m.sessions) == 0 {
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render("No saved sessions yet. Send a prompt to start one.")))
		return strings.Join(lines, "\n")
	}

	end := m.sessionScroll + maxVisibleSessions
	if end > len(m.sessions) {
		end = len(m.sessions)
	}

	innerWidth := m.width - 4
	if innerWidth < 24 {
		innerWidth = 24
	}

	now := time.Now()
	for i := m.sessionScroll; i < end; i++ {
		s := m.sessions[i]
		cursor := "   "
		if i == m.sessionIdx {
			cursor = " " + styleUserPrefix.Render("❯ ")
		}

		activeDot := "  "
		if s.ID == m.sessionID {
			activeDot = stylePickerActiveBadge.Render("● ")
		}

		var meta []string
		meta = append(meta, formatRelativeTime(now, s.UpdatedAt))
		if s.TurnCount == 1 {
			meta = append(meta, "1 turn")
		} else if s.TurnCount > 1 {
			meta = append(meta, fmt.Sprintf("%d turns", s.TurnCount))
		}
		if s.Model != "" {
			meta = append(meta, s.Model)
		}
		if s.ID == m.sessionID {
			meta = append(meta, "active")
		}
		metaStr := strings.Join(meta, " · ")

		maxTitleRunes := innerWidth - len([]rune(metaStr)) - 8
		if maxTitleRunes < 14 {
			maxTitleRunes = 14
		}
		titleText := truncateRunes(s.Title, maxTitleRunes)
		if i == m.sessionIdx {
			titleText = stylePickerSelected.Render(titleText)
		}

		row := cursor + activeDot + titleText + "  " + styleHeaderMeta.Render(metaStr)
		lines = append(lines, rowStyle.Render(row))
	}

	if len(m.sessions) > maxVisibleSessions {
		lines = append(lines, rowStyle.Render("   "+styleHeaderMeta.Render(fmt.Sprintf("(%d/%d)", m.sessionIdx+1, len(m.sessions)))))
	}

	return strings.Join(lines, "\n")
}

func shortSessionID(id string) string {
	if len(id) <= 15 {
		return id
	}
	return id[:15]
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

func formatRelativeTime(now, t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Local().Format("Jan 02")
	}
}

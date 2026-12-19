package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/projectctx"
	"euler/internal/skills"
	"euler/internal/termui"
)

// SetProjectContext records the project/global instruction files (EULER.md, AGENTS.md, CLAUDE.md)
// injected into <project_context> so the banner and prompt rebuilds stay in sync.
func (m *App) SetProjectContext(files []projectctx.File) {
	m.projectContext = append([]projectctx.File(nil), files...)
}

// SetSkills registers the deduplicated skills discovered across Euler and other harnesses.
func (m *App) SetSkills(list []skills.Skill) {
	m.skills = append([]skills.Skill(nil), list...)
}

// SetSkillsConfig binds the base system prompt, optional skills directory override,
// and initial discovered skills so toggling /settings import-skills reloads live
// and /new + post-compaction rebuild <project_context> freshly from disk.
func (m *App) SetSkillsConfig(baseSystemPrompt, skillsDirOverride string, list []skills.Skill) {
	m.baseSystemPrompt = baseSystemPrompt
	m.skillsDirOverride = skillsDirOverride
	m.SetSkills(list)
	if m.agent != nil && baseSystemPrompt != "" {
		wd := m.workDir
		globalDir := projectctx.DefaultGlobalDir()
		m.agent.SetSystemPromptBuilder(func() string {
			freshCtx := projectctx.Discover(wd, globalDir)
			freshSkills := skills.DiscoverAll(wd, skillsDirOverride, m.importSkillsFlag.Load())
			return baseSystemPrompt +
				projectctx.FormatForSystemPrompt(freshCtx) +
				skills.FormatForSystemPrompt(freshSkills)
		})
	}
}

func (m *App) reloadSkills() {
	m.importSkillsFlag.Store(m.userSettings.ImportSkills)
	discovered := skills.DiscoverAll(m.workDir, m.skillsDirOverride, m.userSettings.ImportSkills)
	m.SetSkills(discovered)
	if m.agent != nil && m.baseSystemPrompt != "" {
		m.agent.SetSystemPrompt(
			m.baseSystemPrompt +
				projectctx.FormatForSystemPrompt(m.projectContext) +
				skills.FormatForSystemPrompt(discovered),
		)
	}
}

func (m *App) handleSkillsCommand(cmdText string, ctx *termui.Context) {
	m.input.SetValue("")
	m.histIdx = -1

	fields := strings.Fields(cmdText)
	if len(fields) == 1 {
		if ctx != nil {
			ctx.Commit(m.renderSkillsList() + "\n")
		}
		return
	}

	targetName := fields[1]
	extraTask := ""
	if len(fields) > 2 {
		// Preserve original spacing of the task text after the skill name.
		idx := strings.Index(cmdText, targetName)
		if idx >= 0 {
			extraTask = strings.TrimSpace(cmdText[idx+len(targetName):])
		}
	}

	sk, err := skills.FindByName(m.skills, targetName)
	if err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: err.Error(),
		}, ctx)
		return
	}

	body, err := skills.LoadBody(sk.FilePath)
	if err != nil {
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("failed to read skill %q: %v", sk.Name, err),
		}, ctx)
		return
	}

	var prompt strings.Builder
	fmt.Fprintf(&prompt, "<skill name=%q location=%q>\n", sk.Name, sk.FilePath)
	fmt.Fprintf(&prompt, "References are relative to %s.\n\n", sk.BaseDir)
	prompt.WriteString(body)
	prompt.WriteString("\n</skill>")
	if extraTask != "" {
		prompt.WriteString("\n\n")
		prompt.WriteString(extraTask)
	}

	display := fmt.Sprintf("/skills %s", sk.Name)
	if extraTask != "" {
		display += " " + extraTask
	}
	m.promptHist = append(m.promptHist, display)
	m.histIdx = -1
	m.commitBlock(transcriptBlock{
		kind: blockUser,
		text: display,
	}, ctx)
	m.startTurn(prompt.String(), false, ctx)
}

func (m *App) renderSkillsList() string {
	cw := m.contentWidth()
	padBlock := lipgloss.NewStyle().PaddingLeft(1)

	if len(m.skills) == 0 {
		header := stylePickerTitle.Render("Skills") + styleHeaderMeta.Render(" · 0 loaded")
		hintText := "Add skills under ~/.euler/skills/<name>/SKILL.md or .euler/skills/<name>/SKILL.md."
		if !m.userSettings.ImportSkills {
			hintText += " Run /settings import-skills true to also import from Pi, Claude, Codex, OpenCode & Antigravity."
		}
		hint := styleHeaderMeta.Width(cw).Render(hintText)
		return padBlock.Render(lipgloss.JoinVertical(lipgloss.Left, header, hint))
	}

	scopeNote := "~/.euler/skills only"
	if m.userSettings.ImportSkills {
		scopeNote = "all harnesses, deduplicated"
	}
	header := stylePickerTitle.Render("Skills") + styleHeaderMeta.Render(fmt.Sprintf(" · %d loaded (%s)", len(m.skills), scopeNote))
	lines := make([]string, 0, len(m.skills)+2)
	lines = append(lines, header)

	maxName := 0
	for _, s := range m.skills {
		if len(s.Name) > maxName {
			maxName = len(s.Name)
		}
	}
	nameCol := maxName + 2
	if nameCol < 18 {
		nameCol = 18
	}

	for _, s := range m.skills {
		badge := "[" + s.Source + "]"
		pad := strings.Repeat(" ", max(1, nameCol-len(s.Name)))
		prefixPlain := "  " + s.Name + pad + badge + "  "
		avail := cw - len([]rune(prefixPlain))
		if avail < 16 {
			avail = 16
		}
		desc := truncateRunes(s.Description, avail)
		row := "  " + styleAnswerBody.Render(s.Name) + pad + stylePickerActiveBadge.Render(badge) + "  " + styleHeaderMeta.Render(desc)
		lines = append(lines, lipgloss.NewStyle().MaxWidth(cw).Render(row))
	}

	lines = append(lines, styleHeaderMeta.Width(cw).Render("Invoke explicitly with /skills <name> [task] · Primary dir: ~/.euler/skills"))
	return padBlock.Render(lipgloss.JoinVertical(lipgloss.Left, lines...))
}

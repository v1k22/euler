package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/skills"
	"euler/internal/termui"
)

// SetSkills registers the deduplicated skills discovered across Euler and other harnesses.
func (m *App) SetSkills(list []skills.Skill) {
	m.skills = append([]skills.Skill(nil), list...)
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
		hint := styleHeaderMeta.Width(cw).Render("Add skills under ~/.euler/skills/<name>/SKILL.md or .euler/skills/<name>/SKILL.md (also scans .agents, .pi, .claude, .codex, .opencode, and Antigravity).")
		return padBlock.Render(lipgloss.JoinVertical(lipgloss.Left, header, hint))
	}

	header := stylePickerTitle.Render("Skills") + styleHeaderMeta.Render(fmt.Sprintf(" · %d loaded (deduplicated)", len(m.skills)))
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

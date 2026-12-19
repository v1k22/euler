package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"euler/internal/termui"
)

// slashCommand defines a single TUI slash command and its aliases.
type slashCommand struct {
	name        string
	aliases     []string
	usage       string
	description string
}

// slashCommands is the single source of truth for all supported slash commands.
var slashCommands = []slashCommand{
	{
		name:        "/login",
		usage:       "[provider]",
		description: "Configure provider API key (DeepSeek, OpenCode Go)",
	},
	{
		name:        "/logout",
		usage:       "[provider]",
		description: "Remove stored provider API key",
	},
	{
		name:        "/model",
		usage:       "[id [effort]]",
		description: "Switch model and thinking effort",
	},
	{
		name:        "/effort",
		usage:       "[off|low|medium|high|xhigh|max]",
		description: "Adjust thinking effort slider",
	},
	{
		name:        "/views",
		aliases:     []string{"/view"},
		usage:       "[mode]",
		description: "Switch inner-chain display view slider",
	},
	{
		name:        "/skills",
		aliases:     []string{"/skill"},
		usage:       "[name [task]]",
		description: "List or invoke discovered agent skills",
	},
	{
		name:        "/context",
		description: "Show occupied vs total context window and breakdown",
	},
	{
		name:        "/settings",
		usage:       "[option value]",
		description: "Configure harness settings (auto-compact, threshold)",
	},
	{
		name:        "/new",
		description: "Save current session and start a new session",
	},
	{
		name:        "/resume",
		usage:       "[id-prefix]",
		description: "Resume a previous session",
	},
	{
		name:        "/quit",
		aliases:     []string{"/q", "/exit"},
		description: "Save session and quit Euler",
	},
}

func (c slashCommand) matchesPrefix(prefix string) bool {
	if strings.HasPrefix(c.name, prefix) {
		return true
	}
	for _, a := range c.aliases {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func (c slashCommand) matchesExact(token string) bool {
	if c.name == token {
		return true
	}
	for _, a := range c.aliases {
		if a == token {
			return true
		}
	}
	return false
}

func (c slashCommand) displayName() string {
	if len(c.aliases) == 0 {
		return c.name
	}
	return fmt.Sprintf("%s (%s)", c.name, strings.Join(c.aliases, ", "))
}

// matchSlashCommands returns commands matching the current input when the user
// is typing a slash command token (before any arguments/whitespace).
func matchSlashCommands(input string) []slashCommand {
	trimmedLeft := strings.TrimLeft(input, " ")
	if !strings.HasPrefix(trimmedLeft, "/") {
		return nil
	}
	if strings.ContainsAny(trimmedLeft, " \t") {
		return nil
	}
	prefix := strings.ToLower(trimmedLeft)
	var matches []slashCommand
	for _, cmd := range slashCommands {
		if cmd.matchesPrefix(prefix) {
			matches = append(matches, cmd)
		}
	}
	return matches
}

func findSlashCommand(token string) (slashCommand, bool) {
	lower := strings.ToLower(token)
	for _, cmd := range slashCommands {
		if cmd.matchesExact(lower) {
			return cmd, true
		}
	}
	return slashCommand{}, false
}

func (m *App) slashSuggestions() []slashCommand {
	if m.busy || m.mode != modePrompt || m.slashDismissed {
		return nil
	}
	return matchSlashCommands(m.input.Value())
}

func (m *App) syncSlashSelection() {
	suggestions := m.slashSuggestions()
	if len(suggestions) == 0 {
		m.slashIdx = 0
		return
	}
	if m.slashIdx >= len(suggestions) {
		m.slashIdx = 0
	}
}

func (m *App) dispatchSlashCommand(raw string, ctx *termui.Context) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return
	}

	cmd, ok := findSlashCommand(fields[0])
	if !ok {
		m.input.SetValue("")
		m.histIdx = -1
		m.slashDismissed = false
		m.commitBlock(transcriptBlock{
			kind: blockError,
			text: fmt.Sprintf("unknown command %q (try /login, /model, /effort, /views, /skills, /context, /settings, /new, /resume, or /quit)", fields[0]),
		}, ctx)
		return
	}

	normalized := cmd.name
	if len(fields) > 1 {
		normalized += " " + strings.Join(fields[1:], " ")
	}

	switch cmd.name {
	case "/quit":
		m.cancelChatGPTLogin()
		m.stopBgWatcher()
		m.saveCurrentSession(ctx)
		ctx.Quit()
	case "/login":
		m.handleLoginCommand(normalized, ctx)
	case "/logout":
		m.handleLogoutCommand(normalized, ctx)
	case "/model":
		m.handleModelCommand(normalized, ctx)
	case "/effort":
		m.handleEffortCommand(normalized, ctx)
	case "/views":
		m.handleViewsCommand(normalized, ctx)
	case "/skills":
		m.handleSkillsCommand(normalized, ctx)
	case "/context":
		m.handleContextCommand(ctx)
	case "/settings":
		m.handleSettingsCommand(normalized, ctx)
	case "/new":
		m.handleNewCommand(ctx)
	case "/resume":
		m.handleResumeCommand(normalized, ctx)
	}
}

func (m *App) renderSlashSuggestions(suggestions []slashCommand) string {
	maxLabel := 0
	labels := make([]string, len(suggestions))
	for i, cmd := range suggestions {
		lbl := cmd.displayName()
		if cmd.usage != "" {
			lbl += " " + cmd.usage
		}
		labels[i] = lbl
		if len(lbl) > maxLabel {
			maxLabel = len(lbl)
		}
	}

	colWidth := maxLabel + 3
	if colWidth < 20 {
		colWidth = 20
	}

	rowStyle := lipgloss.NewStyle().MaxWidth(m.width)
	var lines []string
	for i, cmd := range suggestions {
		cursor := "   "
		labelText := labels[i]
		if i == m.slashIdx {
			cursor = " " + styleUserPrefix.Render("❯ ")
			labelText = stylePickerSelected.Render(labelText)
		}
		pad := strings.Repeat(" ", colWidth-len(labels[i]))
		row := cursor + labelText + pad + styleHeaderMeta.Render(cmd.description)
		lines = append(lines, rowStyle.Render(row))
	}

	return strings.Join(lines, "\n")
}

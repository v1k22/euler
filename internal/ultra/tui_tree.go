package ultra

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
)

type tuiTreeRow struct {
	AgentID      string
	TaskID       string
	Name         string
	Role         string
	TaskTitle    string
	TaskReadOnly bool
	Status       string
	Prefix       string
	Selectable   bool
	Attached     bool
	Questions    int
}

type tuiTreeNode struct {
	row      tuiTreeRow
	children []*tuiTreeNode
}

func tuiDefaultStatus(status string) string {
	s := strings.TrimSpace(strings.ToLower(status))
	if s == "" {
		return "idle"
	}
	return s
}

func tuiStatusTerminal(status string) bool {
	switch tuiDefaultStatus(status) {
	case "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func tuiStatusRunning(status string) bool {
	switch tuiDefaultStatus(status) {
	case "running", "queued", "recovery":
		return true
	default:
		return false
	}
}

func tuiStatusActive(status string) bool {
	s := tuiDefaultStatus(status)
	return s != "idle" && !tuiStatusTerminal(s)
}

func tuiStatusIcon(status string, spin string, styles tuiStyles) string {
	switch tuiDefaultStatus(status) {
	case "running", "recovery":
		if spin != "" {
			return spin
		}
		return styles.spinner.Render("●")
	case "queued":
		return styles.spinner.Render("◌")
	case "waiting_user":
		return styles.warnBadge.Render("?")
	case "waiting_peer", "waiting_resource":
		return styles.warnBadge.Render("◔")
	case "paused":
		return styles.warnBadge.Render("‖")
	case "completed":
		return styles.okBadge.Render("✓")
	case "failed":
		return styles.failBadge.Render("✗")
	case "cancelled":
		return styles.headerMeta.Render("⊘")
	default:
		return styles.headerMeta.Render("○")
	}
}

// tuiHasPassiveTreeActivity reports whether the optional below-input task group tree
// should be displayed in normal prompt mode.
func tuiHasPassiveTreeActivity(snap Snapshot, activeAgent string) bool {
	if activeAgent != "" && activeAgent != Leader {
		return true
	}
	for _, t := range snap.Tasks {
		if !tuiStatusTerminal(t.Status) {
			return true
		}
	}
	for _, a := range snap.Agents {
		if a.ID != Leader && tuiStatusActive(a.Status) {
			return true
		}
	}
	return false
}

// tuiBuildAgentTree constructs the hierarchical Leader -> Senior/Task -> Junior tree.
// When includeInactive is false (passive below-input overview), it shows Leader,
// all active task groups (including completed members of active groups), any active
// non-leader agents, and the currently attached agent if non-leader.
// When includeInactive is true (/agent-view picker), it also appends remaining existing
// agents so any existing agent transcript can be attached.
func tuiBuildAgentTree(snap Snapshot, activeAgent string, includeInactive bool) []tuiTreeRow {
	agentMap := make(map[string]Agent, len(snap.Agents)+1)
	nameCounts := make(map[string]int, len(snap.Agents))
	for _, a := range snap.Agents {
		if a.ID == "" {
			continue
		}
		agentMap[a.ID] = a
		lbl := tuiAgentLabel(a)
		nameCounts[lbl]++
	}
	leaderAgent, hasLeader := agentMap[Leader]
	if !hasLeader {
		leaderAgent = Agent{
			ID:      Leader,
			Name:    Leader,
			Role:    Leader,
			Status:  "idle",
			Project: snap.Project,
		}
		agentMap[Leader] = leaderAgent
	}

	taskMap := make(map[string]Task, len(snap.Tasks))
	for _, t := range snap.Tasks {
		if t.ID != "" {
			taskMap[t.ID] = t
		}
	}

	qCounts := make(map[string]int, len(snap.Questions))
	for _, q := range snap.Questions {
		if q.AgentID != "" {
			qCounts[q.AgentID]++
		} else if q.TaskID != "" {
			if t, ok := taskMap[q.TaskID]; ok && t.Owner != "" {
				qCounts[t.Owner]++
			} else {
				qCounts[Leader]++
			}
		} else {
			qCounts[Leader]++
		}
	}

	displayName := func(a Agent) string {
		lbl := tuiAgentLabel(a)
		if a.ID != Leader && nameCounts[lbl] > 1 {
			return lbl + "#" + a.ID
		}
		return lbl
	}

	makeAgentNode := func(a Agent, task *Task) *tuiTreeNode {
		row := tuiTreeRow{
			AgentID:    a.ID,
			Name:       displayName(a),
			Role:       a.Role,
			Status:     tuiDefaultStatus(a.Status),
			Selectable: true,
			Attached:   a.ID == activeAgent,
			Questions:  qCounts[a.ID],
		}
		if task != nil {
			row.TaskID = task.ID
			row.TaskTitle = strings.TrimSpace(task.Title)
			row.TaskReadOnly = task.ReadOnly
			if row.Status == "idle" && task.Status != "" {
				row.Status = tuiDefaultStatus(task.Status)
			}
		} else if a.TaskID != "" {
			if t, ok := taskMap[a.TaskID]; ok {
				row.TaskID = t.ID
				row.TaskTitle = strings.TrimSpace(t.Title)
				row.TaskReadOnly = t.ReadOnly
			}
		}
		return &tuiTreeNode{row: row}
	}

	root := makeAgentNode(leaderAgent, nil)
	root.row.Role = Leader
	seen := map[string]bool{Leader: true}

	// Deterministic task ordering: active tasks first (by Started, then ID).
	sortedTasks := make([]Task, 0, len(snap.Tasks))
	for _, t := range snap.Tasks {
		sortedTasks = append(sortedTasks, t)
	}
	sort.Slice(sortedTasks, func(i, j int) bool {
		ai := !tuiStatusTerminal(sortedTasks[i].Status)
		aj := !tuiStatusTerminal(sortedTasks[j].Status)
		if ai != aj {
			return ai
		}
		if sortedTasks[i].Started != sortedTasks[j].Started {
			return sortedTasks[i].Started < sortedTasks[j].Started
		}
		return sortedTasks[i].ID < sortedTasks[j].ID
	})

	// Collect active task groups (plus any inactive group containing the activeAgent).
	for i := range sortedTasks {
		t := sortedTasks[i]
		activeTask := !tuiStatusTerminal(t.Status)
		containsAttached := t.Owner == activeAgent
		if !containsAttached {
			for _, mid := range t.Members {
				if mid == activeAgent {
					containsAttached = true
					break
				}
			}
		}
		if !activeTask && !includeInactive && !containsAttached {
			continue
		}

		// Gather group member IDs (preserving task.Members order, plus any agent bound to this task or parent).
		memberIDs := make([]string, 0, len(t.Members))
		memberSet := make(map[string]bool)
		addMember := func(id string) {
			if id == "" || id == Leader || id == t.Owner || memberSet[id] {
				return
			}
			if _, ok := agentMap[id]; !ok {
				return
			}
			memberSet[id] = true
			memberIDs = append(memberIDs, id)
		}
		for _, mid := range t.Members {
			addMember(mid)
		}
		var extras []string
		for _, a := range snap.Agents {
			if a.ID == "" || a.ID == Leader || a.ID == t.Owner {
				continue
			}
			if a.TaskID == t.ID || (t.Owner != "" && t.Owner != Leader && a.Parent == t.Owner && (a.TaskID == "" || a.TaskID == t.ID)) {
				if !memberSet[a.ID] {
					extras = append(extras, a.ID)
				}
			}
		}
		sort.Strings(extras)
		for _, id := range extras {
			addMember(id)
		}

		var groupNode *tuiTreeNode
		if owner, ok := agentMap[t.Owner]; ok && owner.ID != "" && owner.ID != Leader && !seen[owner.ID] {
			seen[owner.ID] = true
			tCopy := t
			groupNode = makeAgentNode(owner, &tCopy)
		} else if len(memberIDs) > 0 || activeTask {
			// Task owned by leader or owner absent: render a non-selectable task group header if there are members or title.
			title := strings.TrimSpace(t.Title)
			if title == "" {
				title = t.ID
			}
			if title == "" {
				continue
			}
			groupNode = &tuiTreeNode{
				row: tuiTreeRow{
					TaskID:       t.ID,
					Name:         title,
					Role:         "task",
					TaskReadOnly: t.ReadOnly,
					Status:       tuiDefaultStatus(t.Status),
					Selectable:   false,
				},
			}
		} else {
			continue
		}

		for _, mid := range memberIDs {
			if seen[mid] {
				continue
			}
			seen[mid] = true
			child := makeAgentNode(agentMap[mid], nil)
			// Avoid duplicating parent's task title on every junior line.
			if child.row.TaskID == t.ID {
				child.row.TaskTitle = ""
			}
			groupNode.children = append(groupNode.children, child)
		}
		root.children = append(root.children, groupNode)
	}

	// Collect remaining agents not placed in a task group above.
	remaining := make([]Agent, 0, len(snap.Agents))
	for _, a := range snap.Agents {
		if a.ID == "" || seen[a.ID] {
			continue
		}
		if !includeInactive && !tuiStatusActive(a.Status) && a.ID != activeAgent {
			continue
		}
		remaining = append(remaining, a)
	}
	sort.Slice(remaining, func(i, j int) bool {
		ri := tuiRoleRank(remaining[i].Role)
		rj := tuiRoleRank(remaining[j].Role)
		if ri != rj {
			return ri < rj
		}
		if remaining[i].Name != remaining[j].Name {
			return remaining[i].Name < remaining[j].Name
		}
		return remaining[i].ID < remaining[j].ID
	})

	nodeByAgent := map[string]*tuiTreeNode{Leader: root}
	var collectNodes func(n *tuiTreeNode)
	collectNodes = func(n *tuiTreeNode) {
		if n.row.AgentID != "" {
			nodeByAgent[n.row.AgentID] = n
		}
		for _, ch := range n.children {
			collectNodes(ch)
		}
	}
	collectNodes(root)

	// First pass: seniors (or agents without a non-leader parent in remaining).
	var juniors []Agent
	for _, a := range remaining {
		if a.Role == "junior" && a.Parent != "" && a.Parent != Leader {
			juniors = append(juniors, a)
			continue
		}
		seen[a.ID] = true
		n := makeAgentNode(a, nil)
		root.children = append(root.children, n)
		nodeByAgent[a.ID] = n
	}
	// Second pass: attach juniors under their parent senior if present, else under root.
	for _, a := range juniors {
		if seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		n := makeAgentNode(a, nil)
		if parent, ok := nodeByAgent[a.Parent]; ok {
			parent.children = append(parent.children, n)
		} else {
			root.children = append(root.children, n)
		}
		nodeByAgent[a.ID] = n
	}

	// Flatten tree with deterministic box-drawing prefixes.
	var rows []tuiTreeRow
	rows = append(rows, root.row)
	var flatten func(children []*tuiTreeNode, indent string)
	flatten = func(children []*tuiTreeNode, indent string) {
		for i, ch := range children {
			last := i == len(children)-1
			branch := "├─ "
			nextIndent := indent + "│  "
			if last {
				branch = "└─ "
				nextIndent = indent + "   "
			}
			r := ch.row
			r.Prefix = indent + branch
			rows = append(rows, r)
			if len(ch.children) > 0 {
				flatten(ch.children, nextIndent)
			}
		}
	}
	flatten(root.children, "")
	return rows
}

func tuiRoleRank(role string) int {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case Leader:
		return 0
	case "senior":
		return 1
	case "junior":
		return 2
	default:
		return 3
	}
}

func tuiRenderAgentTree(rows []tuiTreeRow, selectedIdx int, pickerOpen bool, width int, maxRows int, spin string, styles tuiStyles) string {
	if len(rows) == 0 || width <= 0 {
		return ""
	}
	if maxRows <= 0 {
		maxRows = len(rows)
	}

	start := 0
	end := len(rows)
	if len(rows) > maxRows {
		if pickerOpen {
			if selectedIdx < 0 {
				selectedIdx = 0
			}
			if selectedIdx >= len(rows) {
				selectedIdx = len(rows) - 1
			}
			// Reserve space for scroll indicators if needed so total lines stay within maxRows.
			window := maxRows
			if window >= 4 {
				window -= 2
			} else if window >= 2 {
				window--
			}
			start = selectedIdx - window/2
			if start < 0 {
				start = 0
			}
			if start+window > len(rows) {
				start = len(rows) - window
			}
			if start < 0 {
				start = 0
			}
			end = min(start+window, len(rows))
		} else {
			if maxRows >= 2 {
				end = maxRows - 1
			} else {
				end = maxRows
			}
		}
	}

	out := make([]string, 0, end-start+2)
	if pickerOpen && start > 0 {
		out = append(out, xansi.Truncate("   "+styles.headerMeta.Render(fmt.Sprintf("↑ %d above", start)), width, ""))
	}

	for i := start; i < end; i++ {
		r := rows[i]
		isSelected := pickerOpen && i == selectedIdx && r.Selectable

		var cursor string
		if pickerOpen {
			if isSelected {
				cursor = " " + styles.userPrefix.Render("❯ ")
			} else {
				cursor = "   "
			}
		} else {
			cursor = " "
		}

		prefix := styles.turnDivider.Render(r.Prefix)
		icon := tuiStatusIcon(r.Status, spin, styles)

		nameStyle := styles.answerBody
		if !r.Selectable {
			nameStyle = styles.headerMeta
		} else if isSelected {
			nameStyle = styles.pickerSelected
		}

		var desc strings.Builder
		desc.WriteString(nameStyle.Render(r.Name))
		if r.Role != "" && r.Role != Leader && r.Role != "task" {
			desc.WriteString(styles.headerMeta.Render(" [" + r.Role + "]"))
		}
		if r.TaskTitle != "" {
			desc.WriteString(styles.headerMeta.Render(" · " + r.TaskTitle))
		}
		if r.TaskReadOnly {
			desc.WriteString(styles.warnBadge.Render(" [RO]"))
		}
		desc.WriteString(styles.headerMeta.Render(" (" + r.Status + ")"))
		if r.Attached {
			desc.WriteString(" " + styles.attachedBadge.Render("[attached]"))
		}
		if r.Questions > 0 {
			desc.WriteString(" " + styles.warnBadge.Render(fmt.Sprintf("[?%d]", r.Questions)))
		}

		line := cursor + prefix + icon + " " + desc.String()
		if lipgloss.Width(line) > width {
			line = xansi.Truncate(line, width, "…")
		}
		out = append(out, line)
	}

	if rem := len(rows) - end; rem > 0 {
		label := fmt.Sprintf("... (+%d more)", rem)
		if pickerOpen {
			label = fmt.Sprintf("↓ %d below", rem)
		}
		out = append(out, xansi.Truncate("   "+styles.headerMeta.Render(label), width, ""))
	}

	return strings.Join(out, "\n")
}

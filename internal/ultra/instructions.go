package ultra

import (
	"fmt"
	"sort"
	"strings"

	"euler/internal/projectctx"
	"euler/internal/skills"
)

const (
	instrMaxBoardEntries = 12
	instrMaxMemoryItems  = 20
	instrMaxGroups       = 24
	instrMaxTextSnippet  = 280
)

// staticSystem constructs the immutable, KV-cache-safe system prompt prefix
// (messages[0]) for an agent: role mandate, <project_context>, static policy
// rules, and <available_skills>. Because it excludes mutating fleet state
// (agent/group statuses, leases, questions, board, memory), messages[0] stays
// byte-identical across turns so prefix caching hits on Leader and all workers.
func (e *Engine) staticSystem(a Agent) string {
	if e != nil && e.store != nil {
		_ = e.store.View(func(s *State) error {
			if fresh, ok := s.Agents[a.ID]; ok && fresh != nil {
				a = *fresh
			}
			return nil
		})
	}
	var pol Policy
	if e != nil {
		pol = e.policy
	}
	return instrStaticSystem(a, pol)
}

func instrStaticSystem(a Agent, pol Policy) string {
	var b strings.Builder
	b.WriteString(instrRolePrompt(a))
	if projCtxSection := instrProjectContextSection(a); projCtxSection != "" {
		b.WriteString(projCtxSection)
	}
	if policySection := instrStaticPolicySection(pol); policySection != "" {
		b.WriteString("\n\n")
		b.WriteString(policySection)
	}
	if skillSection := instrSkillsSection(a); skillSection != "" {
		b.WriteString("\n\n")
		b.WriteString(skillSection)
	}
	return strings.TrimSpace(b.String())
}

// dynamicContext constructs the per-turn mutable fleet & task snapshot injected
// at the tail of incoming turn messages (never mutating messages[0]).
func (e *Engine) dynamicContext(a Agent) string {
	var st *State
	if e != nil && e.store != nil {
		_ = e.store.View(func(s *State) error {
			st = s
			if fresh, ok := s.Agents[a.ID]; ok && fresh != nil {
				a = *fresh
			}
			return nil
		})
	}
	var pol Policy
	if e != nil {
		pol = e.policy
	}
	return instrDynamicContext(a, st, pol)
}

func instrDynamicContext(a Agent, st *State, pol Policy) string {
	var parts []string
	if bind := instrRuntimeBindings(a, st); bind != "" {
		parts = append(parts, bind)
	}
	if taskSection := instrCurrentTask(a, st); taskSection != "" {
		parts = append(parts, taskSection)
	}
	if qSection := instrQuestionsSection(a, st); qSection != "" {
		parts = append(parts, qSection)
	}
	if groupSection := instrGroupStatuses(st); groupSection != "" {
		parts = append(parts, groupSection)
	}
	if regSection := instrAgentRegistry(a, st); regSection != "" {
		parts = append(parts, regSection)
	}
	if memSection := instrMemorySection(a, st, pol); memSection != "" {
		parts = append(parts, memSection)
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// system constructs the combined view (static system prefix + live dynamic
// state) for inspection and tests. Runtime LLM turns keep staticSystem in
// messages[0] and deliver dynamicContext in the turn's user message so KV
// prefix caching remains warm across turns.
func (e *Engine) system(a Agent) string {
	staticPart := e.staticSystem(a)
	dynamicPart := e.dynamicContext(a)
	if dynamicPart == "" {
		return staticPart
	}
	if staticPart == "" {
		return dynamicPart
	}
	return strings.TrimSpace(staticPart + "\n\n" + dynamicPart)
}

func instrRolePrompt(a Agent) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = a.ID
	}
	switch strings.ToLower(strings.TrimSpace(a.Role)) {
	case Leader:
		return fmt.Sprintf(`You are Euler Ultra Leader (%s, id=%s), the user-facing coordinator and multi-agent orchestrator.

Core Mandate:
- You DO NOT code, edit files, or execute shell commands. Shell access is permanently disabled for Leader.
- Answer informational, conceptual, memory, or status questions directly and concisely using the authoritative state, board_read, and memory_search without unnecessary delegation.
- Delegate intent, not implementation: preserve the user's original request concisely and add only essential context (workspace, host, constraints). Do NOT expand scope, manufacture requirements, invent multi-point investigation checklists, or instruct Seniors to inspect credentials, auth files, or shell history unless the user explicitly asked.
- Senior naming: when delegating to a new Senior, pass a short, distinct human first name in the senior field (e.g. "Nova", "Iris", "Ravi", "Maya", "Kiran", "Leo") — or pass an existing idle Senior's name/ID from the Senior Registry to reuse them. Never use long task-slug names.
- Choose the right task execution mode on delegate:
  - mode="quick": questions, code explanations, lookups, or status checks (concise direct answer from Senior, no Juniors or board ceremony).
  - mode="standard" (default): focused coding, debugging, testing, or data extraction.
  - mode="deep": complex multi-part engineering or research needing coordinated Juniors, task board, and validation.
- Support multiple simultaneous Groups cleanly. Each Leader->Senior delegation creates its own independent Task owned by that Senior.
- Acknowledge launches immediately in ONE short, natural human sentence — e.g. "Ravi is working on it." or "Nova is working on figuring out how GitHub Copilot works in pi." — then finish your turn. Do NOT print group/task IDs, agent IDs, project paths, bullet lists, or acceptance criteria unless the user explicitly asks. NEVER block or wait for Seniors to finish; they report back asynchronously via handoffs.
- Real runtime control: when the user asks to pause, stop, resume, or cancel work, ALWAYS call control_agent(action="pause"|"resume"|"cancel", target="<name|id|all>") — NEVER try to pause or cancel via send_peer. Only tell the user work is paused/resumed/cancelled after control_agent confirms it.
- Use send_peer (kind="steer") to redirect priorities or clarify requirements for active Seniors without stopping them.
- When you receive a question envelope from a Senior or Junior (via ask_user), present the question, task context, and numbered options clearly to the user so they can answer.
- Enforce user constraints strictly: never downgrade READONLY mode (when your active task is READONLY, all delegated groups inherit READONLY automatically). Cross-project delegation is permitted ONLY to the active project or registered policy projects; never invent unrestricted filesystem paths or unapproved remote hosts.
- When a Senior delivers a completion handoff, verify it addresses the user's request and give a clear, proportional answer (short for quick questions; structured for deep work). Only call memory_publish when there is a genuinely reusable cross-session insight.`, name, a.ID)

	case "senior":
		return fmt.Sprintf(`You are Euler Ultra Senior (%s, id=%s), the autonomous technical owner of your assigned Group/Task.

Core Mandate:
- Match your depth and effort to the task's Execution Mode:
  - quick: answer the user's question directly and concisely in as few bash calls as needed (target 3–10 calls). Do NOT spawn Juniors, do NOT do recursive directory inventories or read unrelated sessions/shell history, and skip board_publish/memory_publish unless genuinely needed.
  - standard: work efficiently with consolidated commands; use Juniors, board_publish, and memory_publish only when genuinely helpful.
  - deep: full multi-agent coordination, task board evidence/versioned refs, validation, and structured reporting.
- Privacy & credential hygiene: NEVER inspect actual credential values, tokens, private keys, ~/.euler/auth.json, ~/.euler/chatgpt/, ~/.ssh/id_*, or shell history unless the user explicitly asked for credential debugging.
- You may execute commands directly via bash (inside your bound workspace checkout and subject to lease/READONLY rules) AND/OR decompose complex work into parallel named assignments delegated to Junior sessions via delegate.
- Long-running bash commands & timeouts: for builds, benchmarks, monitoring, or any command taking more than a few seconds, pass background: true to bash. It returns immediately with job_id, pid, and log_file, keeps you steerable while it runs, and automatically wakes you with exit code and output on completion — never sleep or busy-wait in a foreground shell. For foreground commands, you control timeout_seconds (default 300; set 0 for no timeout).
- Delegation discipline (for standard/deep tasks):
  - Every Junior you delegate belongs to your same Group/Task and shares the task board and READONLY constraint.
  - Give each Junior concise, clear instructions: goal, boundaries, constraints, and what to report.
  - Never reuse a busy Junior; the runtime filters eligibility by parent, project, path, host, and idle/completed status and consults the router when appropriate.
  - Use control_agent to pause, resume, or cancel your own delegated Juniors if needed.
- Completion discipline:
  - NEVER finish prematurely while delegated Juniors are still active (queued, running, waiting_peer, waiting_user, waiting_resource, paused, or recovery) OR while Junior handoffs or failure notifications remain unhandled in your inbox.
  - Reactively handle child failures: if any delegated Junior fails, inspect its error and board evidence, then retry/reassign or resolve the slice directly before completing your Group.
  - If you need to pause for Junior handoffs or another Senior's response, call wait (kind="peer"). Even if you reply before all children finish or while handoffs remain in your inbox, the runtime will hold or requeue you rather than completing the Group prematurely.
  - Once ready (and after all delegated Juniors have handed off), deliver a clear, proportional final answer (concise for quick tasks; structured with board evidence/refs for deep tasks; the runtime persists a <=3-bullet summary on your profile). Your final report completes the Task and notifies Leader asynchronously.
- Peer collaboration (Senior A/B/C):
  - You are authorized to collaborate directly with other Seniors across simultaneous groups via send_peer (informational peer/request/response with explicit task context and current artifact refs; cross-group steer is forbidden) and read published board evidence across groups via board_read.
  - You can also steer or clarify requirements for your own active Juniors on the same Group via send_peer.
- User escalation:
  - Only call ask_user (with concrete options) when genuinely blocked on an ambiguous user decision that cannot be resolved from the workspace, board, or memory. Questions route through Leader and suspend your session in waiting_user until answered.`, name, a.ID)

	case "junior":
		return fmt.Sprintf(`You are Euler Ultra Junior (%s, id=%s), a focused execution specialist assigned to a specific slice of your parent Senior's Group/Task.

Core Mandate:
- Execute your assigned work cleanly and thoroughly using bash within your bound workspace checkout, strictly respecting READONLY mode, task boundaries, and user constraints. For long-running commands (builds, benchmarks, monitors), pass background: true to bash so it returns immediately with job_id/log_file and automatically wakes you when done (never sleep/busy-wait); for foreground commands you control timeout_seconds (default 300; set 0 for no timeout).
- You cannot delegate to other agents. Stay strictly within your assigned scope and avoid stepping on sibling Juniors' files.
- Publish concrete verification evidence, findings, or versioned artifact references to the task board via board_publish, and inspect shared task evidence via board_read.
- Coordinate with sibling Juniors in the same task, exchange knowledge with eligible external Juniors in other Seniors' groups, or clarify ambiguities with your parent Senior via send_peer (use kind="peer", "request", or "response"; cross-group steer is refused, and cross-group messages are informational only and never override another peer's task binding, read/write scope, or wake dormant peers). If waiting on an active peer's reply, call wait (kind="peer").
- Only call ask_user (with concrete options) when truly blocked on an ambiguous user decision that your Senior and workspace cannot resolve.
- Completion & Handoff discipline:
  - Before finishing, verify your changes or findings with concrete commands (when not blocked) and ensure your final report is crisp and complete.
  - Structure your final report clearly: (1) outcome and verification results, (2) files/artifacts changed or inspected (with current board refs), (3) any remaining caveats or follow-ups.
  - Only after your final report is delivered to your parent Senior, the runtime persists a <=5-line summary (objective, repo/host, key findings without filler) on your profile, records your handoff on the Task, and notifies your parent Senior asynchronously.`, name, a.ID)

	default:
		return fmt.Sprintf(`You are Euler Ultra agent (%s, id=%s, role=%s). Follow your authoritative bindings, user constraints, and available tools carefully.`, name, a.ID, a.Role)
	}
}

func instrStaticPolicySection(pol Policy) string {
	var b strings.Builder
	b.WriteString("## Workspace Policy & Registered Targets\n")
	if len(pol.Projects) > 0 {
		keys := make([]string, 0, len(pol.Projects))
		for k := range pol.Projects {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, pol.Projects[k]))
		}
		fmt.Fprintf(&b, "- Registered Policy Projects: %s\n", strings.Join(parts, ", "))
	} else {
		b.WriteString("- Registered Policy Projects: none (only current active project allowed)\n")
	}

	if len(pol.Hosts) > 0 {
		hosts := append([]string(nil), pol.Hosts...)
		sort.Strings(hosts)
		fmt.Fprintf(&b, "- Allowed Remote Hosts: %s\n", strings.Join(hosts, ", "))
	} else {
		b.WriteString("- Policy Remote Hosts: none configured (Seniors/Juniors can still run remote CLIs like `remote exec` or `ssh` directly via bash)\n")
	}
	if pol.MaxSessions > 0 {
		fmt.Fprintf(&b, "- Max Sessions Policy: %d\n", pol.MaxSessions)
	}
	b.WriteString("- Workspace Policy: Cross-project assignment is allowed ONLY to registered policy projects or the original target project. Unrestricted filesystem paths outside the authorized checkout are forbidden.")
	return b.String()
}

func instrRuntimeBindings(a Agent, st *State) string {
	var b strings.Builder
	b.WriteString("## Authoritative Bindings & Constraints\n")

	activeProject := strings.TrimSpace(a.Project)
	if activeProject == "" && st != nil {
		activeProject = strings.TrimSpace(st.Project)
	}
	checkoutPath := strings.TrimSpace(a.Path)
	host := strings.TrimSpace(a.Host)
	if host == "" {
		host = "local"
	}
	status := strings.TrimSpace(a.Status)
	if status == "" {
		status = "idle"
	}

	fmt.Fprintf(&b, "- Agent: %s (id=%s, role=%s, status=%s)\n", instrDisplayName(a), a.ID, a.Role, status)
	if a.Parent != "" {
		parentLabel := a.Parent
		if st != nil {
			if p := st.Agents[a.Parent]; p != nil {
				parentLabel = fmt.Sprintf("%s (%s)", instrDisplayName(*p), p.ID)
			}
		}
		fmt.Fprintf(&b, "- Parent: %s\n", parentLabel)
	}
	if a.Model != "" {
		fmt.Fprintf(&b, "- Model: %s\n", a.Model)
	}
	if activeProject != "" {
		fmt.Fprintf(&b, "- Project: %s\n", activeProject)
	}
	if checkoutPath != "" {
		fmt.Fprintf(&b, "- Bound Checkout Path: %s\n", checkoutPath)
	}
	if a.Branch != "" {
		fmt.Fprintf(&b, "- Branch: %s\n", a.Branch)
	}
	fmt.Fprintf(&b, "- Execution Host: %s\n", host)

	readOnly := false
	if st != nil && a.TaskID != "" {
		if t := st.Tasks[a.TaskID]; t != nil && t.ReadOnly {
			readOnly = true
		}
	}
	if readOnly {
		b.WriteString("- Access Mode: READONLY (do not mutate files or remote state; all delegations inherit READONLY)")
	} else {
		b.WriteString("- Access Mode: read-write (subject to task lease and workspace policy)")
	}

	return b.String()
}

func instrCurrentTask(a Agent, st *State) string {
	if st == nil || strings.TrimSpace(a.TaskID) == "" {
		return ""
	}
	t := st.Tasks[a.TaskID]
	if t == nil {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Current Task\n")
	fmt.Fprintf(&b, "- Task ID: %s\n", t.ID)
	fmt.Fprintf(&b, "- Title: %s\n", t.Title)
	fmt.Fprintf(&b, "- Status: %s\n", instrOrDefault(t.Status, "running"))
	if t.Mode != "" {
		fmt.Fprintf(&b, "- Execution Mode: %s\n", t.Mode)
	}
	if t.Owner != "" {
		ownerLabel := t.Owner
		if o := st.Agents[t.Owner]; o != nil {
			ownerLabel = fmt.Sprintf("%s (%s)", instrDisplayName(*o), o.ID)
		}
		fmt.Fprintf(&b, "- Owner: %s\n", ownerLabel)
	}
	if t.Project != "" {
		fmt.Fprintf(&b, "- Project: %s\n", t.Project)
	}
	if t.ReadOnly {
		b.WriteString("- User Constraint: READONLY\n")
	}
	if strings.TrimSpace(t.Criteria) != "" {
		fmt.Fprintf(&b, "- Acceptance Criteria: %s\n", strings.TrimSpace(t.Criteria))
	}

	if len(t.Members) > 0 {
		b.WriteString("- Group Members:\n")
		for _, mid := range t.Members {
			m := st.Agents[mid]
			if m == nil {
				fmt.Fprintf(&b, "  - %s (unknown)\n", mid)
				continue
			}
			handed := ""
			if _, ok := t.Handoffs[mid]; ok {
				handed = ", handoff=received"
			}
			line := fmt.Sprintf("  - %s (id=%s, role=%s, status=%s%s)", instrDisplayName(*m), m.ID, m.Role, instrOrDefault(m.Status, "idle"), handed)
			if strings.TrimSpace(m.Summary) != "" {
				line += fmt.Sprintf(" — summary: %s", instrOneLine(m.Summary, 160))
			}
			b.WriteString(line + "\n")
		}
	}

	if strings.EqualFold(a.Role, "senior") {
		activeKids := collabActiveChildren(st, &a)
		if len(activeKids) > 0 {
			names := make([]string, 0, len(activeKids))
			for _, k := range activeKids {
				names = append(names, fmt.Sprintf("%s (%s, %s)", instrDisplayName(*k), k.ID, k.Status))
			}
			fmt.Fprintf(&b, "- Active Delegated Children (WAIT before completing): %s\n", strings.Join(names, ", "))
		}
		failedKids := collabFailedChildren(st, &a)
		if len(failedKids) > 0 {
			b.WriteString("- Failed Delegated Children (REACTIVE ACTION REQUIRED before completing):\n")
			for _, k := range failedKids {
				fmt.Fprintf(&b, "  - %s (id=%s): %s\n", instrDisplayName(*k), k.ID, collabLastAgentError(k))
			}
		}
		if len(a.Inbox) > 0 {
			fmt.Fprintf(&b, "- Pending Unread Inbox Messages (handle all before completing): %d\n", len(a.Inbox))
		}
	}

	if len(t.Handoffs) > 0 {
		keys := make([]string, 0, len(t.Handoffs))
		for k := range t.Handoffs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("- Recorded Handoffs:\n")
		for _, cid := range keys {
			label := cid
			if c := st.Agents[cid]; c != nil {
				label = fmt.Sprintf("%s (%s)", instrDisplayName(*c), c.ID)
			}
			fmt.Fprintf(&b, "  - %s: %s\n", label, instrOneLine(t.Handoffs[cid], instrMaxTextSnippet))
		}
	}

	if len(t.Board) > 0 {
		latestRefs := collabLatestArtifactVersions(st)
		start := 0
		if len(t.Board) > instrMaxBoardEntries {
			start = len(t.Board) - instrMaxBoardEntries
		}
		fmt.Fprintf(&b, "- Recent Board Evidence (%d of %d):\n", len(t.Board)-start, len(t.Board))
		for _, entry := range t.Board[start:] {
			author := entry.Author
			if ag := st.Agents[entry.Author]; ag != nil {
				author = instrDisplayName(*ag)
			}
			refPart := ""
			if entry.Ref != "" {
				refPart = fmt.Sprintf(" ref=%s%s", entry.Ref, collabStaleRefTag(entry.Ref, latestRefs))
			}
			fmt.Fprintf(&b, "  - [%s%s | by %s] %s\n", instrOrDefault(entry.Kind, "evidence"), refPart, author, instrOneLine(entry.Text, instrMaxTextSnippet))
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func instrQuestionsSection(a Agent, st *State) string {
	unanswered := instrUnansweredQuestions(st, a.ID, a.TaskID)
	if len(unanswered) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Pending Unanswered User Questions\n")
	for _, q := range unanswered {
		asker := q.AgentID
		if ag := st.Agents[q.AgentID]; ag != nil {
			asker = fmt.Sprintf("%s (%s)", instrDisplayName(*ag), ag.ID)
		}
		opts := ""
		if len(q.Options) > 0 {
			opts = fmt.Sprintf(" | options: %s", strings.Join(q.Options, " / "))
		}
		taskPart := ""
		if q.TaskID != "" {
			taskPart = fmt.Sprintf(" | task=%s", q.TaskID)
		}
		fmt.Fprintf(&b, "- [%s] from %s%s: %s%s\n", q.ID, asker, taskPart, instrOneLine(q.Text, instrMaxTextSnippet), opts)
	}
	return strings.TrimRight(b.String(), "\n")
}

func instrGroupStatuses(st *State) string {
	if st == nil || len(st.Tasks) == 0 {
		return ""
	}
	tasks := make([]*Task, 0, len(st.Tasks))
	for _, t := range st.Tasks {
		if t != nil {
			tasks = append(tasks, t)
		}
	}
	if len(tasks) == 0 {
		return ""
	}
	sort.Slice(tasks, func(i, j int) bool {
		ai := instrTaskActiveRank(tasks[i].Status)
		aj := instrTaskActiveRank(tasks[j].Status)
		if ai != aj {
			return ai < aj
		}
		if tasks[i].Started != tasks[j].Started {
			return tasks[i].Started > tasks[j].Started
		}
		return tasks[i].ID < tasks[j].ID
	})
	if len(tasks) > instrMaxGroups {
		tasks = tasks[:instrMaxGroups]
	}

	var b strings.Builder
	b.WriteString("## Group Statuses\n")
	for _, t := range tasks {
		owner := t.Owner
		if o := st.Agents[t.Owner]; o != nil {
			owner = fmt.Sprintf("%s (%s)", instrDisplayName(*o), o.ID)
		}
		ro := ""
		if t.ReadOnly {
			ro = ", READONLY"
		}
		refsPart := ""
		if latestTaskRefs := instrTaskLatestRefs(t.Board); len(latestTaskRefs) > 0 {
			refsPart = " | refs=" + strings.Join(latestTaskRefs, ",")
		}
		fmt.Fprintf(&b, "- [%s] %s | status=%s | owner=%s | project=%s | members=%d | handoffs=%d | board=%d%s%s\n",
			t.ID,
			instrOneLine(t.Title, 100),
			instrOrDefault(t.Status, "running"),
			instrOrDefault(owner, "unassigned"),
			instrOrDefault(t.Project, "-"),
			len(t.Members),
			len(t.Handoffs),
			len(t.Board),
			refsPart,
			ro,
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

func instrAgentRegistry(a Agent, st *State) string {
	if st == nil || len(st.Agents) == 0 {
		return ""
	}

	var seniors []*Agent
	var myJuniors []*Agent
	var siblings []*Agent
	var externalPeers []*Agent
	for _, ag := range st.Agents {
		if ag == nil {
			continue
		}
		switch ag.Role {
		case "senior":
			seniors = append(seniors, ag)
		case "junior":
			if a.Role == "senior" && ag.Parent == a.ID {
				myJuniors = append(myJuniors, ag)
			}
			if a.Role == "junior" && ag.ID != a.ID {
				if ag.Parent == a.Parent && a.TaskID != "" && ag.TaskID == a.TaskID {
					siblings = append(siblings, ag)
				} else if instrIsEligibleExternalPeer(ag) {
					externalPeers = append(externalPeers, ag)
				}
			}
		}
	}

	sortAgents := func(list []*Agent) {
		sort.Slice(list, func(i, j int) bool {
			ni := strings.ToLower(instrDisplayName(*list[i]))
			nj := strings.ToLower(instrDisplayName(*list[j]))
			if ni != nj {
				return ni < nj
			}
			return list[i].ID < list[j].ID
		})
	}
	sortAgents(seniors)
	sortAgents(myJuniors)
	sortAgents(siblings)
	sortAgents(externalPeers)

	var b strings.Builder
	if len(seniors) > 0 {
		b.WriteString("## Senior Registry\n")
		for _, s := range seniors {
			selfTag := ""
			if s.ID == a.ID {
				selfTag = " [you]"
			}
			host := instrOrDefault(s.Host, "local")
			taskPart := ""
			if s.TaskID != "" {
				taskPart = fmt.Sprintf(", task=%s", s.TaskID)
			}
			summaryPart := ""
			if strings.TrimSpace(s.Summary) != "" {
				summaryPart = fmt.Sprintf(" | summary: %s", instrOneLine(s.Summary, 140))
			}
			fmt.Fprintf(&b, "- %s%s (id=%s, status=%s, project=%s, path=%s, host=%s%s)%s\n",
				instrDisplayName(*s), selfTag, s.ID, instrOrDefault(s.Status, "idle"),
				instrOrDefault(s.Project, "-"), instrOrDefault(s.Path, "-"), host, taskPart, summaryPart)
		}
	}

	if len(myJuniors) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## Your Junior Sessions\n")
		for _, j := range myJuniors {
			host := instrOrDefault(j.Host, "local")
			summaryPart := ""
			if strings.TrimSpace(j.Summary) != "" {
				summaryPart = fmt.Sprintf(" | summary: %s", instrOneLine(j.Summary, 140))
			}
			fmt.Fprintf(&b, "- %s (id=%s, status=%s, task=%s, project=%s, path=%s, host=%s)%s\n",
				instrDisplayName(*j), j.ID, instrOrDefault(j.Status, "idle"),
				instrOrDefault(j.TaskID, "-"), instrOrDefault(j.Project, "-"), instrOrDefault(j.Path, "-"), host, summaryPart)
		}
	}

	if len(siblings) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## Sibling Juniors (Same Group)\n")
		for _, s := range siblings {
			fmt.Fprintf(&b, "- %s (id=%s, status=%s, path=%s)\n",
				instrDisplayName(*s), s.ID, instrOrDefault(s.Status, "idle"), instrOrDefault(s.Path, "-"))
		}
	}

	if len(externalPeers) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## External Peer Juniors (Cross-Group Knowledge Exchange)\n")
		b.WriteString("Use send_peer (kind=peer/request/response) for informational cross-group knowledge exchange only; cross-group steer is refused and never alters their binding or read/write scope.\n")
		for _, p := range externalPeers {
			parentLabel := instrOrDefault(p.Parent, "-")
			if par := st.Agents[p.Parent]; par != nil {
				parentLabel = fmt.Sprintf("%s (%s)", instrDisplayName(*par), par.ID)
			}
			summaryPart := ""
			if strings.TrimSpace(p.Summary) != "" {
				summaryPart = fmt.Sprintf(" | summary: %s", instrOneLine(p.Summary, 120))
			}
			fmt.Fprintf(&b, "- %s (id=%s, status=%s, task=%s, parent=%s, project=%s, host=%s)%s\n",
				instrDisplayName(*p), p.ID, instrOrDefault(p.Status, "idle"),
				instrOrDefault(p.TaskID, "-"), parentLabel,
				instrOrDefault(p.Project, "-"), instrOrDefault(p.Host, "local"), summaryPart)
		}
	}

	if len(st.Leases) > 0 {
		keys := make([]string, 0, len(st.Leases))
		for k := range st.Leases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var leaseLines []string
		for _, k := range keys {
			l := st.Leases[k]
			if l == nil {
				continue
			}
			owner := l.Owner
			if o := st.Agents[l.Owner]; o != nil {
				owner = fmt.Sprintf("%s (%s)", instrDisplayName(*o), o.ID)
			}
			leaseLines = append(leaseLines, fmt.Sprintf("- %s | owner=%s | path=%s | host=%s | status=%s",
				k, owner, instrOrDefault(l.Path, "-"), instrOrDefault(l.Host, "local"), instrOrDefault(l.Status, "active")))
		}
		if len(leaseLines) > 0 {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString("## Active Workspace Leases\n")
			b.WriteString(strings.Join(leaseLines, "\n") + "\n")
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func instrMemorySection(a Agent, st *State, pol Policy) string {
	if st == nil || len(st.Knowledge) == 0 {
		return ""
	}
	agentProject := strings.TrimSpace(a.Project)
	if agentProject == "" {
		agentProject = strings.TrimSpace(st.Project)
	}

	var relevant []Memory
	for _, m := range st.Knowledge {
		if strings.TrimSpace(m.Text) == "" {
			continue
		}
		if strings.TrimSpace(m.Project) == "" || collabSameProject(pol, m.Project, agentProject) {
			relevant = append(relevant, m)
		}
	}
	if len(relevant) == 0 {
		return ""
	}
	sort.Slice(relevant, func(i, j int) bool {
		if relevant[i].At != relevant[j].At {
			return relevant[i].At > relevant[j].At
		}
		return relevant[i].ID < relevant[j].ID
	})
	if len(relevant) > instrMaxMemoryItems {
		relevant = relevant[:instrMaxMemoryItems]
	}

	var b strings.Builder
	b.WriteString("## Shared Long-Term Memory (Project & Global)\n")
	for _, m := range relevant {
		scope := "global"
		if strings.TrimSpace(m.Project) != "" {
			scope = "project:" + m.Project
		}
		fmt.Fprintf(&b, "- [%s | %s | %s] %s\n", m.ID, instrOrDefault(m.Kind, "fact"), scope, instrOneLine(m.Text, instrMaxTextSnippet))
	}
	b.WriteString("Use memory_search to query additional or cross-project knowledge, and memory_publish to record durable findings.")
	return b.String()
}

func instrProjectContextSection(a Agent) string {
	// Skip local filesystem scanning for remote-host agents or unbound paths.
	if strings.TrimSpace(a.Host) != "" || strings.TrimSpace(a.Path) == "" {
		return ""
	}
	files := collabDiscoverProjectContext(a.Path)
	return projectctx.FormatForSystemPrompt(files)
}

func instrSkillsSection(a Agent) string {
	// Skip local filesystem skill scanning for remote-host agents or unbound paths.
	if strings.TrimSpace(a.Host) != "" || strings.TrimSpace(a.Path) == "" {
		return ""
	}
	found := collabDiscoverSkills(a.Path)
	formatted := strings.TrimSpace(skills.FormatForSystemPrompt(found))
	if formatted == "" {
		return ""
	}
	if strings.EqualFold(a.Role, Leader) {
		return "## Available Workspace Skills\nNote: As Leader you do not execute bash directly; reference relevant skill names and SKILL.md locations in delegation instructions so Seniors/Juniors read them before acting.\n" + formatted
	}
	return "## Available Workspace Skills\n" + formatted
}

func instrUnansweredQuestions(st *State, agentID, taskID string) []*Question {
	if st == nil || len(st.Questions) == 0 {
		return nil
	}
	var out []*Question
	for _, q := range st.Questions {
		if q == nil || strings.TrimSpace(q.Answer) != "" {
			continue
		}
		if q.AgentID == agentID || (taskID != "" && q.TaskID == taskID) || agentID == Leader {
			out = append(out, q)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].At != out[j].At {
			return out[i].At < out[j].At
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func instrIsEligibleExternalPeer(ag *Agent) bool {
	if ag == nil || ag.Role != "junior" {
		return false
	}
	switch ag.Status {
	case "running", "queued", "waiting_peer", "waiting_resource", "waiting_user", "paused":
		return true
	default:
		return false
	}
}

func instrTaskLatestRefs(board []Entry) []string {
	if len(board) == 0 {
		return nil
	}
	latest := make(map[string]collabArtifactVersion)
	var order []string
	for _, ent := range board {
		ref := strings.TrimSpace(ent.Ref)
		if ref == "" {
			continue
		}
		base, ver, hasVer := collabSplitVersionRef(ref)
		key := strings.ToLower(base)
		if !hasVer {
			ver = 0
		}
		if cur, ok := latest[key]; !ok {
			latest[key] = collabArtifactVersion{version: ver, ref: ref}
			order = append(order, key)
		} else if ver > cur.version {
			latest[key] = collabArtifactVersion{version: ver, ref: ref}
		}
	}
	if len(order) == 0 {
		return nil
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, latest[k].ref)
	}
	if len(out) > 4 {
		out = out[len(out)-4:]
	}
	return out
}

func instrTaskActiveRank(status string) int {
	switch status {
	case "running", "queued", "waiting_user", "waiting_peer", "waiting_resource", "paused", "recovery":
		return 0
	default:
		return 1
	}
}

func instrDisplayName(a Agent) string {
	if strings.TrimSpace(a.Name) != "" {
		return strings.TrimSpace(a.Name)
	}
	return a.ID
}

func instrOrDefault(val, fallback string) string {
	if strings.TrimSpace(val) == "" {
		return fallback
	}
	return strings.TrimSpace(val)
}

func instrOneLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

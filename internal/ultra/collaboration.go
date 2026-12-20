package ultra

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"euler/internal/skills"
)

// Test hooks (nil in production). Setting these in unit tests avoids spawning
// background engine goroutines, shelling out, or scanning host workspaces.
var (
	collabWakeHook           func(id string)
	collabShellHook          func(ctx context.Context, a Agent, command string) (string, error)
	collabDiscoverSkillsHook func(path string) []skills.Skill
)

type collabBashArgs struct {
	Command string `json:"command"`
}

type collabDelegateLeaderArgs struct {
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
	Criteria     string `json:"criteria"`
	Senior       string `json:"senior,omitempty"`
	Expertise    string `json:"expertise,omitempty"`
	Project      string `json:"project,omitempty"`
	Path         string `json:"path,omitempty"`
	Host         string `json:"host,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
}

type collabDelegateSeniorArgs struct {
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	Criteria     string `json:"criteria,omitempty"`
	Junior       string `json:"junior,omitempty"`
	Expertise    string `json:"expertise,omitempty"`
	Project      string `json:"project,omitempty"`
	Path         string `json:"path,omitempty"`
	Host         string `json:"host,omitempty"`
}

type collabSendPeerArgs struct {
	To      string   `json:"to"`
	Message string   `json:"message"`
	Kind    string   `json:"kind,omitempty"`
	TaskID  string   `json:"task_id,omitempty"`
	ReplyTo string   `json:"reply_to,omitempty"`
	Refs    []string `json:"refs,omitempty"`
}

type collabBoardPublishArgs struct {
	Text   string `json:"text"`
	Kind   string `json:"kind,omitempty"`
	Ref    string `json:"ref,omitempty"`
	TaskID string `json:"task_id,omitempty"`
}

type collabBoardReadArgs struct {
	TaskID string `json:"task_id,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

type collabWaitArgs struct {
	Reason    string   `json:"reason"`
	Kind      string   `json:"kind,omitempty"`
	ForAgents []string `json:"for_agents,omitempty"`
}

type collabAskUserArgs struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Context  string   `json:"context,omitempty"`
}

type collabMemoryPublishArgs struct {
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	Scope string `json:"scope,omitempty"`
}

type collabMemorySearchArgs struct {
	Query string `json:"query,omitempty"`
	Scope string `json:"scope,omitempty"`
	Kind  string `json:"kind,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

func collabWake(e *Engine, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if collabWakeHook != nil {
		collabWakeHook(id)
		return
	}
	if e != nil {
		e.wake(id)
	}
}

func collabWakeMany(e *Engine, ids []string) {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		collabWake(e, id)
	}
}

func collabShell(e *Engine, ctx context.Context, a Agent, command string) (string, error) {
	if collabShellHook != nil {
		return collabShellHook(ctx, a, command)
	}
	return e.shell(ctx, a, command)
}

func collabDiscoverSkills(path string) []skills.Skill {
	if collabDiscoverSkillsHook != nil {
		return collabDiscoverSkillsHook(path)
	}
	return skills.DiscoverAll(path, "", false)
}

// finish is called by the engine worker AFTER the assistant's final answer has
// been persisted. It clears Pending, transitions agent status cleanly without
// ever overwriting cancelled/paused, persists 5-line summaries on report,
// prevents Seniors from completing prematurely while children remain active,
// and delivers durable handoff envelopes asynchronously outside the transaction.
func (e *Engine) finish(a Agent, answer string) error {
	if e == nil || e.store == nil {
		return errors.New("ultra engine store is nil")
	}

	var wakeIDs []string
	trimmedAnswer := strings.TrimSpace(answer)

	err := e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}

		ts := now()
		cur.Pending = nil
		cur.Updated = ts

		// Never overwrite cancelled or paused statuses.
		if cur.Status == "cancelled" || cur.Status == "paused" {
			return nil
		}
		// Preserve waiting_user if an ask_user question suspended this agent.
		if cur.Status == "waiting_user" {
			return nil
		}

		role := collabEffectiveRole(*cur)
		switch role {
		case Leader:
			cur.Status = "idle"
			if cur.TaskID != "" {
				if t := st.Tasks[cur.TaskID]; t != nil && t.Owner == cur.ID {
					t.Status = "completed"
					if trimmedAnswer != "" {
						t.Report = trimmedAnswer
					}
				}
			}
			if len(cur.Inbox) > 0 {
				wakeIDs = append(wakeIDs, cur.ID)
			}

		case "senior":
			activeKids := collabActiveChildren(st, cur)
			if len(activeKids) > 0 {
				// Senior must wait for delegated children before completing its Group.
				cur.Status = "waiting_peer"
				labels := make([]string, 0, len(activeKids))
				for _, k := range activeKids {
					labels = append(labels, fmt.Sprintf("%s (%s)", instrDisplayName(*k), k.Status))
				}
				collabAppendTranscript(cur, "status", fmt.Sprintf("Waiting for active child sessions before completion: %s", strings.Join(labels, ", ")), ts)
				if len(cur.Inbox) > 0 {
					wakeIDs = append(wakeIDs, cur.ID)
				}
				return nil
			}

			if trimmedAnswer != "" {
				cur.Summary = collabSummarizeFiveLines(trimmedAnswer)
			}

			var task *Task
			if cur.TaskID != "" {
				task = st.Tasks[cur.TaskID]
			}
			if task != nil && task.Owner == cur.ID {
				task.Status = "completed"
				task.Report = trimmedAnswer
				if task.Handoffs == nil {
					task.Handoffs = make(map[string]string)
				}
				if trimmedAnswer != "" {
					task.Handoffs[cur.ID] = trimmedAnswer
				}
				cur.Status = "completed"
				collabAppendTranscript(cur, "status", fmt.Sprintf("Completed group task %s (%s)", task.ID, task.Title), ts)

				parentID := strings.TrimSpace(cur.Parent)
				if parentID == "" {
					parentID = Leader
				}
				if parent := st.Agents[parentID]; parent != nil && parent.ID != cur.ID {
					handoffText := collabFormatSeniorHandoff(st, cur, task, trimmedAnswer)
					if _, wake := collabDeliverEnvelope(st, cur, parent, task.ID, "handoff", handoffText, ""); wake {
						wakeIDs = append(wakeIDs, parent.ID)
					}
				}
			} else {
				cur.Status = "idle"
			}
			if len(cur.Inbox) > 0 {
				wakeIDs = append(wakeIDs, cur.ID)
			}

		case "junior":
			// Persist 5-line summary ONLY AFTER Junior sends a non-empty report.
			if trimmedAnswer != "" {
				cur.Summary = collabSummarizeFiveLines(trimmedAnswer)
			}

			var task *Task
			if cur.TaskID != "" {
				task = st.Tasks[cur.TaskID]
				if task != nil {
					if task.Handoffs == nil {
						task.Handoffs = make(map[string]string)
					}
					if trimmedAnswer != "" {
						task.Handoffs[cur.ID] = trimmedAnswer
					}
				}
			}

			cur.Status = "completed"
			collabAppendTranscript(cur, "status", fmt.Sprintf("Completed assignment (task=%s)", instrOrDefault(cur.TaskID, "-")), ts)

			if cur.Parent != "" {
				if parent := st.Agents[cur.Parent]; parent != nil && parent.ID != cur.ID {
					remaining := collabActiveChildren(st, parent)
					handoffText := collabFormatJuniorHandoff(cur, task, trimmedAnswer, remaining)
					if _, wake := collabDeliverEnvelope(st, cur, parent, cur.TaskID, "handoff", handoffText, ""); wake {
						wakeIDs = append(wakeIDs, parent.ID)
					}
				}
			}
			if len(cur.Inbox) > 0 {
				wakeIDs = append(wakeIDs, cur.ID)
			}

		default:
			cur.Status = "idle"
			if len(cur.Inbox) > 0 {
				wakeIDs = append(wakeIDs, cur.ID)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	collabWakeMany(e, wakeIDs)
	return nil
}

func collabDelegateLeader(ctx context.Context, e *Engine, a Agent, args collabDelegateLeaderArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	title := strings.TrimSpace(args.Title)
	instructions := strings.TrimSpace(args.Instructions)
	criteria := strings.TrimSpace(args.Criteria)
	if title == "" {
		return "", errors.New("delegate requires a non-empty title")
	}
	if instructions == "" {
		return "", errors.New("delegate requires non-empty instructions")
	}
	if criteria == "" {
		return "", errors.New("delegate requires concrete acceptance criteria")
	}

	requestedSenior := strings.TrimSpace(args.Senior)
	expertise := strings.TrimSpace(args.Expertise)

	var (
		explicitTargetID string
		eligible         []Agent
		targetProject    string
		targetPath       string
		targetHost       string
		readOnly         bool
	)

	// Phase 1: Inspect state, validate workspace/host policy, and gather routing candidates.
	err := e.store.View(func(st *State) error {
		sender := st.Agents[a.ID]
		if sender == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		var senderTask *Task
		if sender.TaskID != "" {
			senderTask = st.Tasks[sender.TaskID]
		}
		var rerr error
		targetProject, targetPath, targetHost, rerr = collabResolveWorkspace(e.policy, st, sender, senderTask, args.Project, args.Path, args.Host)
		if rerr != nil {
			return rerr
		}
		readOnly = collabEffectiveReadOnly(senderTask, args.ReadOnly)

		if requestedSenior != "" {
			if existing, err := collabFindSeniorByRef(st, requestedSenior); err != nil {
				return err
			} else if existing != nil {
				if !collabIsAgentAvailable(existing) {
					return fmt.Errorf("senior %s (%s) is busy (status=%s); use send_peer to steer, pick an idle senior, or choose a distinct senior name",
						instrDisplayName(*existing), existing.ID, existing.Status)
				}
				explicitTargetID = existing.ID
				return nil
			}
		} else {
			eligible = collabEligibleSeniors(st, e.policy, targetProject)
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	// Phase 2: Optionally consult Planner.Route outside the DB transaction.
	var routedID string
	if explicitTargetID == "" && requestedSenior == "" && len(eligible) > 0 {
		routeReq := fmt.Sprintf("Select an eligible idle Senior for Group %q (expertise=%q, project=%q, path=%q, host=%q). Return agent ID or empty to create a new Senior.\nInstructions: %s",
			title, expertise, targetProject, targetPath, targetHost, instrOneLine(instructions, 300))
		routedID = collabConsultRouter(ctx, e.planner, routeReq, eligible)
	}

	// Phase 3: Atomically create Task, bind/create Senior, and enqueue durable Envelope.
	var (
		createdTask   Task
		assignedAgent Agent
		reused        bool
		wakeID        string
	)
	err = e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		sender := st.Agents[a.ID]
		if sender == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		var senderTask *Task
		if sender.TaskID != "" {
			senderTask = st.Tasks[sender.TaskID]
		}
		var rerr error
		targetProject, targetPath, targetHost, rerr = collabResolveWorkspace(e.policy, st, sender, senderTask, args.Project, args.Path, args.Host)
		if rerr != nil {
			return rerr
		}
		readOnly = collabEffectiveReadOnly(senderTask, args.ReadOnly)

		var senior *Agent
		if explicitTargetID != "" {
			cand := st.Agents[explicitTargetID]
			if cand == nil || cand.Role != "senior" || !collabIsAgentAvailable(cand) {
				return fmt.Errorf("senior %q is no longer available; retry or choose another senior", explicitTargetID)
			}
			senior = cand
			reused = true
		} else if routedID != "" {
			if cand := st.Agents[routedID]; cand != nil && cand.Role == "senior" && collabIsAgentAvailable(cand) {
				senior = cand
				reused = true
			}
		}

		if senior == nil && requestedSenior != "" {
			existing, ferr := collabFindSeniorByRef(st, requestedSenior)
			if ferr != nil {
				return ferr
			}
			if existing != nil {
				if !collabIsAgentAvailable(existing) {
					return fmt.Errorf("senior %s (%s) is busy (status=%s)", instrDisplayName(*existing), existing.ID, existing.Status)
				}
				senior = existing
				reused = true
			}
		}

		ts := now()
		if senior == nil {
			if err := collabCheckMaxSessions(e.policy, st); err != nil {
				return err
			}
			displayName := requestedSenior
			if displayName == "" {
				displayName = collabDeriveAgentName("senior", expertise, title)
			}
			senior = &Agent{
				ID:      newID(),
				Name:    displayName,
				Role:    "senior",
				Parent:  sender.ID,
				Model:   collabModelForRole(e.policy, "senior"),
				Updated: ts,
			}
			st.Agents[senior.ID] = senior
		}

		task := &Task{
			ID:       newID(),
			Title:    title,
			Owner:    senior.ID,
			Project:  targetProject,
			Status:   "queued",
			Criteria: criteria,
			ReadOnly: readOnly,
			Started:  ts,
			Members:  []string{senior.ID},
			Handoffs: make(map[string]string),
		}
		st.Tasks[task.ID] = task

		senior.Parent = sender.ID
		senior.TaskID = task.ID
		senior.Project = targetProject
		senior.Path = targetPath
		senior.Host = targetHost
		if collabSameProject(e.policy, sender.Project, targetProject) && sender.Path == targetPath && sender.Branch != "" {
			senior.Branch = sender.Branch
		}
		senior.Summary = ""
		senior.Status = "queued"
		senior.Updated = ts

		envText := collabFormatDelegationEnvelope(sender, senior, task, title, expertise, instructions, criteria, targetProject, targetPath, targetHost, readOnly)
		_, wake := collabDeliverEnvelope(st, sender, senior, task.ID, "delegate", envText, "")
		if wake {
			wakeID = senior.ID
		}

		createdTask = *task
		assignedAgent = *senior
		return nil
	})
	if err != nil {
		return "", err
	}

	// Phase 4: Wake delegated Senior asynchronously after transaction commit.
	collabWake(e, wakeID)

	mode := "created"
	if reused {
		mode = "reused"
	}
	roLabel := "read-write"
	if createdTask.ReadOnly {
		roLabel = "READONLY"
	}
	return fmt.Sprintf("Launched Group %s (%q) -> Senior %s (id=%s, %s) | project=%s | path=%s | host=%s | mode=%s | criteria=%s. Acknowledge this launch immediately to the user without blocking.",
		createdTask.ID, createdTask.Title, instrDisplayName(assignedAgent), assignedAgent.ID, mode,
		createdTask.Project, assignedAgent.Path, instrOrDefault(assignedAgent.Host, "local"), roLabel, createdTask.Criteria), nil
}

func collabDelegateSenior(ctx context.Context, e *Engine, a Agent, args collabDelegateSeniorArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	assignName := strings.TrimSpace(args.Name)
	instructions := strings.TrimSpace(args.Instructions)
	if assignName == "" {
		return "", errors.New("delegate requires a non-empty assignment name")
	}
	if instructions == "" {
		return "", errors.New("delegate requires non-empty instructions")
	}

	requestedJunior := strings.TrimSpace(args.Junior)
	expertise := strings.TrimSpace(args.Expertise)

	var (
		explicitTargetID string
		eligible         []Agent
		targetProject    string
		targetPath       string
		targetHost       string
		taskTitle        string
	)

	// Phase 1: Validate workspace/host policy and filter eligible Juniors.
	err := e.store.View(func(st *State) error {
		sender := st.Agents[a.ID]
		if sender == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		var senderTask *Task
		if sender.TaskID != "" {
			senderTask = st.Tasks[sender.TaskID]
		}
		if senderTask != nil {
			taskTitle = senderTask.Title
		}

		var rerr error
		targetProject, targetPath, targetHost, rerr = collabResolveWorkspace(e.policy, st, sender, senderTask, args.Project, args.Path, args.Host)
		if rerr != nil {
			return rerr
		}

		if requestedJunior != "" {
			cand, ferr := collabFindJuniorByRef(st, sender.ID, requestedJunior)
			if ferr != nil {
				return ferr
			}
			if cand == nil {
				return fmt.Errorf("junior %q not found under senior %s", requestedJunior, sender.ID)
			}
			if err := collabValidateJuniorEligibility(e.policy, sender.ID, cand, targetProject, targetPath, targetHost); err != nil {
				return err
			}
			explicitTargetID = cand.ID
			return nil
		}

		// If an existing Junior under this Senior has the exact requested assignment name,
		// either reuse it (if eligible) or reject if busy (never reuse busy Juniors).
		if existing, ferr := collabFindJuniorByRef(st, sender.ID, assignName); ferr != nil {
			return ferr
		} else if existing != nil {
			if !collabIsAgentAvailable(existing) {
				return fmt.Errorf("junior %s (%s) is busy (status=%s); never reuse a busy junior — pick a distinct name or steer via send_peer",
					instrDisplayName(*existing), existing.ID, existing.Status)
			}
			if collabValidateJuniorEligibility(e.policy, sender.ID, existing, targetProject, targetPath, targetHost) == nil {
				explicitTargetID = existing.ID
				return nil
			}
		}

		eligible = collabEligibleJuniors(st, e.policy, sender.ID, targetProject, targetPath, targetHost)
		return nil
	})
	if err != nil {
		return "", err
	}

	// Phase 2: Consult Planner.Route when eligible Juniors exist (outside transaction).
	var routedID string
	if explicitTargetID == "" && len(eligible) > 0 {
		routeReq := fmt.Sprintf("Select an eligible idle Junior for assignment %q on group %q (expertise=%q, project=%q, path=%q, host=%q). Return agent ID or empty to create a new Junior.\nInstructions: %s",
			assignName, taskTitle, expertise, targetProject, targetPath, targetHost, instrOneLine(instructions, 300))
		routedID = collabConsultRouter(ctx, e.planner, routeReq, eligible)
	}

	// Phase 3: Atomically attach/create Junior on Senior's Task and enqueue durable Envelope.
	var (
		taskID        string
		readOnly      bool
		assignedAgent Agent
		reused        bool
		activeCount   int
		wakeID        string
	)
	err = e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		sender := st.Agents[a.ID]
		if sender == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		ts := now()

		var senderTask *Task
		if sender.TaskID != "" {
			senderTask = st.Tasks[sender.TaskID]
		}
		var rerr error
		targetProject, targetPath, targetHost, rerr = collabResolveWorkspace(e.policy, st, sender, senderTask, args.Project, args.Path, args.Host)
		if rerr != nil {
			return rerr
		}

		// Ensure Senior owns an active Group Task that Juniors belong to.
		if senderTask == nil {
			senderTask = &Task{
				ID:       newID(),
				Title:    assignName,
				Owner:    sender.ID,
				Project:  targetProject,
				Status:   "running",
				Criteria: strings.TrimSpace(args.Criteria),
				Started:  ts,
				Members:  []string{sender.ID},
				Handoffs: make(map[string]string),
			}
			st.Tasks[senderTask.ID] = senderTask
			sender.TaskID = senderTask.ID
		}
		if senderTask.Handoffs == nil {
			senderTask.Handoffs = make(map[string]string)
		}
		if senderTask.Status == "" || senderTask.Status == "queued" || senderTask.Status == "completed" {
			senderTask.Status = "running"
		}

		var junior *Agent
		if explicitTargetID != "" {
			cand := st.Agents[explicitTargetID]
			if cand == nil {
				return fmt.Errorf("junior %q no longer exists", explicitTargetID)
			}
			if err := collabValidateJuniorEligibility(e.policy, sender.ID, cand, targetProject, targetPath, targetHost); err != nil {
				return err
			}
			junior = cand
			reused = true
		} else if routedID != "" {
			if cand := st.Agents[routedID]; cand != nil && collabValidateJuniorEligibility(e.policy, sender.ID, cand, targetProject, targetPath, targetHost) == nil {
				junior = cand
				reused = true
			}
		}

		if junior == nil {
			if err := collabCheckMaxSessions(e.policy, st); err != nil {
				return err
			}
			junior = &Agent{
				ID:      newID(),
				Name:    assignName,
				Role:    "junior",
				Parent:  sender.ID,
				Model:   collabModelForRole(e.policy, "junior"),
				Updated: ts,
			}
			st.Agents[junior.ID] = junior
		}

		// Bind Junior to the exact same Group Task and authorized workspace.
		junior.Parent = sender.ID
		junior.TaskID = senderTask.ID
		junior.Project = targetProject
		junior.Path = targetPath
		junior.Host = targetHost
		if collabSameProject(e.policy, sender.Project, targetProject) && sender.Path == targetPath && sender.Branch != "" {
			junior.Branch = sender.Branch
		}
		// Summary MUST remain empty until Junior actually sends its report.
		junior.Summary = ""
		junior.Status = "queued"
		junior.Updated = ts

		if !slices.Contains(senderTask.Members, junior.ID) {
			senderTask.Members = append(senderTask.Members, junior.ID)
		}
		delete(senderTask.Handoffs, junior.ID)

		sliceCriteria := strings.TrimSpace(args.Criteria)
		if sliceCriteria == "" {
			sliceCriteria = senderTask.Criteria
		}
		envText := collabFormatDelegationEnvelope(sender, junior, senderTask, assignName, expertise, instructions, sliceCriteria, targetProject, targetPath, targetHost, senderTask.ReadOnly)
		_, wake := collabDeliverEnvelope(st, sender, junior, senderTask.ID, "delegate", envText, "")
		if wake {
			wakeID = junior.ID
		}

		taskID = senderTask.ID
		readOnly = senderTask.ReadOnly
		assignedAgent = *junior
		activeCount = len(collabActiveChildren(st, sender))
		return nil
	})
	if err != nil {
		return "", err
	}

	// Phase 4: Wake Junior asynchronously after commit.
	collabWake(e, wakeID)

	mode := "created"
	if reused {
		mode = "reused"
	}
	roLabel := "read-write"
	if readOnly {
		roLabel = "READONLY"
	}
	return fmt.Sprintf("Delegated assignment %q on Task %s -> Junior %s (id=%s, %s) | project=%s | path=%s | host=%s | mode=%s | active_children=%d",
		assignName, taskID, instrDisplayName(assignedAgent), assignedAgent.ID, mode,
		assignedAgent.Project, assignedAgent.Path, instrOrDefault(assignedAgent.Host, "local"), roLabel, activeCount), nil
}

func collabSendPeer(e *Engine, a Agent, args collabSendPeerArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	toRef := strings.TrimSpace(args.To)
	msgBody := strings.TrimSpace(args.Message)
	if toRef == "" {
		return "", errors.New("send_peer requires recipient 'to'")
	}
	if msgBody == "" {
		return "", errors.New("send_peer requires non-empty 'message'")
	}

	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	switch kind {
	case "", "peer", "steer", "request", "response":
		if kind == "" {
			kind = "peer"
		}
	default:
		return "", fmt.Errorf("invalid send_peer kind %q; allowed: peer, steer, request, response", kind)
	}

	var (
		env        Envelope
		targetName string
		targetID   string
		wakeID     string
	)
	err := e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		sender := st.Agents[a.ID]
		if sender == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		target, err := collabResolveAgentRef(st, toRef)
		if err != nil {
			return err
		}
		if err := collabCanMessagePeer(sender, target); err != nil {
			return err
		}

		taskID := strings.TrimSpace(args.TaskID)
		if taskID == "" {
			if sender.TaskID != "" {
				taskID = sender.TaskID
			} else {
				taskID = target.TaskID
			}
		}
		var task *Task
		if taskID != "" {
			task = st.Tasks[taskID]
		}

		formatted := collabFormatPeerEnvelope(sender, target, task, kind, msgBody, args.ReplyTo, args.Refs)
		var shouldWake bool
		env, shouldWake = collabDeliverEnvelope(st, sender, target, taskID, kind, formatted, strings.TrimSpace(args.ReplyTo))
		if shouldWake {
			wakeID = target.ID
		}
		targetName = instrDisplayName(*target)
		targetID = target.ID
		return nil
	})
	if err != nil {
		return "", err
	}

	collabWake(e, wakeID)
	return fmt.Sprintf("Delivered %s message %s to %s (id=%s, task=%s)",
		env.Kind, env.ID, targetName, targetID, instrOrDefault(env.TaskID, "-")), nil
}

func collabBoardPublish(e *Engine, a Agent, args collabBoardPublishArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	text := strings.TrimSpace(args.Text)
	if text == "" {
		return "", errors.New("board_publish requires non-empty text")
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if kind == "" {
		kind = "evidence"
	}
	switch kind {
	case "evidence", "artifact", "decision", "finding", "test_result", "blocker", "note":
	default:
		return "", fmt.Errorf("invalid board kind %q", kind)
	}

	var (
		taskID string
		entry  Entry
	)
	err := e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		taskID = strings.TrimSpace(args.TaskID)
		if taskID == "" {
			taskID = cur.TaskID
		}
		if taskID == "" {
			return errors.New("board_publish requires an active task or explicit task_id")
		}
		task := st.Tasks[taskID]
		if task == nil {
			return fmt.Errorf("task %q not found", taskID)
		}

		role := collabEffectiveRole(*cur)
		if role == "junior" && cur.TaskID != task.ID && !slices.Contains(task.Members, cur.ID) {
			return fmt.Errorf("junior %s cannot publish to unrelated task %s", cur.ID, task.ID)
		}

		versionedRef := collabVersionArtifactRef(task.Board, args.Ref)
		ts := now()
		entry = Entry{
			ID:     newID(),
			Author: cur.ID,
			Kind:   kind,
			Text:   text,
			Ref:    versionedRef,
			At:     ts,
		}
		task.Board = append(task.Board, entry)
		collabAppendTranscript(cur, "status", fmt.Sprintf("Published %s to board %s%s", kind, task.ID, collabOptionalRefSuffix(versionedRef)), ts)
		return nil
	})
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("Published board entry %s on task %s (kind=%s%s)",
		entry.ID, taskID, entry.Kind, collabOptionalRefSuffix(entry.Ref)), nil
}

func collabBoardRead(e *Engine, a Agent, args collabBoardReadArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	kindFilter := strings.ToLower(strings.TrimSpace(args.Kind))
	refFilter := strings.TrimSpace(args.Ref)

	var out string
	err := e.store.View(func(st *State) error {
		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		role := collabEffectiveRole(*cur)

		reqTaskID := strings.TrimSpace(args.TaskID)
		var tasks []*Task
		switch {
		case reqTaskID == "" && cur.TaskID != "":
			if t := st.Tasks[cur.TaskID]; t != nil {
				tasks = append(tasks, t)
			}
		case reqTaskID == "" && role == Leader, strings.EqualFold(reqTaskID, "all"):
			if role == "junior" {
				if t := st.Tasks[cur.TaskID]; t != nil {
					tasks = append(tasks, t)
				}
			} else {
				for _, t := range st.Tasks {
					if t != nil {
						tasks = append(tasks, t)
					}
				}
			}
		case reqTaskID != "":
			t := st.Tasks[reqTaskID]
			if t == nil {
				return fmt.Errorf("task %q not found", reqTaskID)
			}
			if role == "junior" && cur.TaskID != t.ID && !slices.Contains(t.Members, cur.ID) && !collabSameProject(e.policy, cur.Project, t.Project) {
				return fmt.Errorf("junior %s cannot read board of task %s in another project", cur.ID, t.ID)
			}
			tasks = append(tasks, t)
		default:
			out = "No active task board available."
			return nil
		}

		if len(tasks) == 0 {
			out = "No task boards found."
			return nil
		}

		sort.Slice(tasks, func(i, j int) bool {
			if tasks[i].Started != tasks[j].Started {
				return tasks[i].Started > tasks[j].Started
			}
			return tasks[i].ID < tasks[j].ID
		})

		var b strings.Builder
		for idx, t := range tasks {
			if idx > 0 {
				b.WriteString("\n\n")
			}
			owner := t.Owner
			if o := st.Agents[t.Owner]; o != nil {
				owner = fmt.Sprintf("%s (%s)", instrDisplayName(*o), o.ID)
			}
			ro := "read-write"
			if t.ReadOnly {
				ro = "READONLY"
			}
			fmt.Fprintf(&b, "Task %s: %s\n", t.ID, t.Title)
			fmt.Fprintf(&b, "Status: %s | Owner: %s | Project: %s | Mode: %s\n", instrOrDefault(t.Status, "running"), instrOrDefault(owner, "-"), instrOrDefault(t.Project, "-"), ro)
			if strings.TrimSpace(t.Criteria) != "" {
				fmt.Fprintf(&b, "Criteria: %s\n", strings.TrimSpace(t.Criteria))
			}

			var matched []Entry
			for _, ent := range t.Board {
				if kindFilter != "" && !strings.EqualFold(ent.Kind, kindFilter) {
					continue
				}
				if refFilter != "" && !collabRefMatches(ent.Ref, refFilter) {
					continue
				}
				matched = append(matched, ent)
			}
			if len(matched) > limit {
				matched = matched[len(matched)-limit:]
			}

			if len(matched) == 0 {
				b.WriteString("Board Entries: (none matching filter)\n")
			} else {
				fmt.Fprintf(&b, "Board Entries (%d):\n", len(matched))
				for _, ent := range matched {
					author := ent.Author
					if ag := st.Agents[ent.Author]; ag != nil {
						author = fmt.Sprintf("%s (%s)", instrDisplayName(*ag), ag.ID)
					}
					fmt.Fprintf(&b, "- [%s | %s%s | by %s] %s\n",
						ent.ID, instrOrDefault(ent.Kind, "evidence"), collabOptionalRefSuffix(ent.Ref), author, ent.Text)
				}
			}

			if len(t.Handoffs) > 0 && kindFilter == "" && refFilter == "" {
				keys := make([]string, 0, len(t.Handoffs))
				for k := range t.Handoffs {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				fmt.Fprintf(&b, "Handoffs (%d):\n", len(keys))
				for _, cid := range keys {
					label := cid
					if ag := st.Agents[cid]; ag != nil {
						label = fmt.Sprintf("%s (%s, %s)", instrDisplayName(*ag), ag.ID, ag.Role)
					}
					fmt.Fprintf(&b, "- %s: %s\n", label, t.Handoffs[cid])
				}
			}
		}

		out = strings.TrimRight(b.String(), "\n")
		return nil
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

func collabWait(e *Engine, a Agent, args collabWaitArgs) (string, bool, error) {
	if e.store == nil {
		return "", false, errors.New("ultra engine store is nil")
	}
	reason := strings.TrimSpace(args.Reason)
	if reason == "" {
		return "", false, errors.New("wait requires a non-empty reason")
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	targetStatus := "waiting_peer"
	switch kind {
	case "", "peer":
		targetStatus = "waiting_peer"
	case "resource":
		targetStatus = "waiting_resource"
	default:
		return "", false, fmt.Errorf("invalid wait kind %q; allowed: peer, resource", kind)
	}

	var wakeSelf bool
	err := e.store.Update(func(st *State) error {
		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		if cur.Status == "cancelled" || cur.Status == "paused" {
			return fmt.Errorf("cannot enter %s while agent status is %s", targetStatus, cur.Status)
		}

		ts := now()
		cur.Status = targetStatus
		cur.Updated = ts

		waitNote := fmt.Sprintf("Waiting (%s): %s", targetStatus, reason)
		if len(args.ForAgents) > 0 {
			waitNote += fmt.Sprintf(" [for: %s]", strings.Join(args.ForAgents, ", "))
		}
		collabAppendTranscript(cur, "status", waitNote, ts)

		// If messages already arrived in inbox before wait committed, wake self
		// so the engine immediately delivers them instead of stranding this agent.
		if len(cur.Inbox) > 0 {
			wakeSelf = true
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}

	if wakeSelf {
		collabWake(e, a.ID)
	}
	return fmt.Sprintf("Suspended in %s: %s", targetStatus, reason), true, nil
}

func collabAskUser(e *Engine, a Agent, args collabAskUserArgs) (string, bool, error) {
	if e.store == nil {
		return "", false, errors.New("ultra engine store is nil")
	}
	questionText := strings.TrimSpace(args.Question)
	if questionText == "" {
		return "", false, errors.New("ask_user requires a non-empty question")
	}
	if ctxText := strings.TrimSpace(args.Context); ctxText != "" {
		questionText = questionText + "\nContext: " + ctxText
	}

	var options []string
	seenOpt := make(map[string]struct{}, len(args.Options))
	for _, opt := range args.Options {
		cleaned := strings.TrimSpace(opt)
		if cleaned == "" {
			continue
		}
		key := strings.ToLower(cleaned)
		if _, dup := seenOpt[key]; dup {
			continue
		}
		seenOpt[key] = struct{}{}
		options = append(options, cleaned)
	}

	var (
		q      Question
		wakeID string
	)
	err := e.store.Update(func(st *State) error {
		collabEnsureStateMaps(st)

		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		if cur.Status == "cancelled" || cur.Status == "paused" {
			return fmt.Errorf("cannot ask_user while agent status is %s", cur.Status)
		}

		ts := now()
		q = Question{
			ID:      newID(),
			AgentID: cur.ID,
			TaskID:  cur.TaskID,
			Text:    questionText,
			Options: options,
			At:      ts,
		}
		st.Questions[q.ID] = &q

		cur.Status = "waiting_user"
		cur.Updated = ts
		collabAppendTranscript(cur, "status", fmt.Sprintf("Waiting for user answer (question %s): %s", q.ID, instrOneLine(args.Question, 160)), ts)

		// Route non-Leader questions through Leader so Leader presents them to the user.
		if cur.ID != Leader {
			if leader := st.Agents[Leader]; leader != nil {
				var task *Task
				if cur.TaskID != "" {
					task = st.Tasks[cur.TaskID]
				}
				envText := collabFormatQuestionEnvelope(cur, task, q)
				if _, wake := collabDeliverEnvelope(st, cur, leader, cur.TaskID, "question", envText, ""); wake {
					wakeID = leader.ID
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}

	collabWake(e, wakeID)
	optNote := ""
	if len(q.Options) > 0 {
		optNote = fmt.Sprintf(" (options: %s)", strings.Join(q.Options, " | "))
	}
	return fmt.Sprintf("Asked user (question %s)%s; suspended in waiting_user until answered.", q.ID, optNote), true, nil
}

func collabMemoryPublish(e *Engine, a Agent, args collabMemoryPublishArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	text := strings.TrimSpace(args.Text)
	if kind == "" {
		return "", errors.New("memory_publish requires non-empty kind")
	}
	if text == "" {
		return "", errors.New("memory_publish requires non-empty text")
	}
	scope := strings.ToLower(strings.TrimSpace(args.Scope))
	if scope == "" {
		scope = "project"
	}
	if scope != "project" && scope != "global" {
		return "", fmt.Errorf("invalid memory scope %q; allowed: project, global", scope)
	}

	var saved Memory
	err := e.store.Update(func(st *State) error {
		cur := st.Agents[a.ID]
		if cur == nil {
			return fmt.Errorf("agent %q not found", a.ID)
		}
		project := ""
		if scope == "project" {
			project = strings.TrimSpace(cur.Project)
			if project == "" {
				project = strings.TrimSpace(st.Project)
			}
		}

		ts := now()
		// Deduplicate exact (kind, project, text) match by updating timestamp.
		for i := range st.Knowledge {
			m := &st.Knowledge[i]
			if strings.EqualFold(m.Kind, kind) && m.Text == text &&
				((project == "" && m.Project == "") || (project != "" && collabSameProject(e.policy, m.Project, project))) {
				m.At = ts
				saved = *m
				return nil
			}
		}

		saved = Memory{
			ID:      newID(),
			Kind:    kind,
			Project: project,
			AgentID: cur.ID,
			TaskID:  cur.TaskID,
			Text:    text,
			At:      ts,
		}
		st.Knowledge = append(st.Knowledge, saved)
		return nil
	})
	if err != nil {
		return "", err
	}

	scopeLabel := "global"
	if saved.Project != "" {
		scopeLabel = "project:" + saved.Project
	}
	return fmt.Sprintf("Published memory %s (kind=%s, scope=%s)", saved.ID, saved.Kind, scopeLabel), nil
}

func collabMemorySearch(e *Engine, a Agent, args collabMemorySearchArgs) (string, error) {
	if e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	scope := strings.ToLower(strings.TrimSpace(args.Scope))
	if scope == "" {
		scope = "project"
	}
	if scope != "project" && scope != "global" && scope != "all" {
		return "", fmt.Errorf("invalid memory search scope %q; allowed: project, global, all", scope)
	}
	kindFilter := strings.ToLower(strings.TrimSpace(args.Kind))
	query := strings.ToLower(strings.TrimSpace(args.Query))
	tokens := strings.Fields(query)
	limit := args.Limit
	if limit <= 0 {
		limit = 15
	}
	if limit > 50 {
		limit = 50
	}

	var result string
	err := e.store.View(func(st *State) error {
		cur := st.Agents[a.ID]
		agentProject := strings.TrimSpace(a.Project)
		if cur != nil && strings.TrimSpace(cur.Project) != "" {
			agentProject = strings.TrimSpace(cur.Project)
		}
		if agentProject == "" {
			agentProject = strings.TrimSpace(st.Project)
		}

		type scoredMem struct {
			mem   Memory
			score int
		}
		var matches []scoredMem
		for _, m := range st.Knowledge {
			if kindFilter != "" && !strings.EqualFold(m.Kind, kindFilter) {
				continue
			}
			switch scope {
			case "global":
				if strings.TrimSpace(m.Project) != "" {
					continue
				}
			case "project":
				if strings.TrimSpace(m.Project) != "" && !collabSameProject(e.policy, m.Project, agentProject) {
					continue
				}
			case "all":
				// include all
			}

			score := 1
			if len(tokens) > 0 {
				score = 0
				haystack := strings.ToLower(m.Kind + " " + m.Project + " " + m.TaskID + " " + m.Text)
				if strings.Contains(haystack, query) {
					score += 4
				}
				for _, tok := range tokens {
					if strings.Contains(haystack, tok) {
						score += 2
					}
					if strings.EqualFold(m.Kind, tok) {
						score++
					}
				}
				if score == 0 {
					continue
				}
			}
			matches = append(matches, scoredMem{mem: m, score: score})
		}

		if len(matches) == 0 {
			result = "No matching shared memories found."
			return nil
		}

		sort.Slice(matches, func(i, j int) bool {
			if matches[i].score != matches[j].score {
				return matches[i].score > matches[j].score
			}
			if matches[i].mem.At != matches[j].mem.At {
				return matches[i].mem.At > matches[j].mem.At
			}
			return matches[i].mem.ID < matches[j].mem.ID
		})
		if len(matches) > limit {
			matches = matches[:limit]
		}

		var b strings.Builder
		fmt.Fprintf(&b, "Shared Memory Results (%d):\n", len(matches))
		for _, sm := range matches {
			m := sm.mem
			scopeLabel := "global"
			if strings.TrimSpace(m.Project) != "" {
				scopeLabel = "project:" + m.Project
			}
			fmt.Fprintf(&b, "- [%s | %s | %s | by %s] %s\n",
				m.ID, instrOrDefault(m.Kind, "fact"), scopeLabel, instrOrDefault(m.AgentID, "-"), m.Text)
		}
		result = strings.TrimRight(b.String(), "\n")
		return nil
	})
	if err != nil {
		return "", err
	}
	return result, nil
}

// --- Policy, Workspace, Routing & Collaboration Helpers ---

func collabEnsureStateMaps(st *State) {
	if st.Agents == nil {
		st.Agents = make(map[string]*Agent)
	}
	if st.Tasks == nil {
		st.Tasks = make(map[string]*Task)
	}
	if st.Questions == nil {
		st.Questions = make(map[string]*Question)
	}
	if st.Leases == nil {
		st.Leases = make(map[string]*Lease)
	}
}

func collabEffectiveRole(a Agent) string {
	role := strings.ToLower(strings.TrimSpace(a.Role))
	if role == "" && a.ID == Leader {
		return Leader
	}
	return role
}

func collabModelForRole(pol Policy, role string) string {
	if len(pol.Models) > 0 {
		if m := strings.TrimSpace(pol.Models[role]); m != "" {
			return m
		}
		if m := strings.TrimSpace(pol.Models["default"]); m != "" {
			return m
		}
	}
	return DefaultModel
}

func collabCheckMaxSessions(pol Policy, st *State) error {
	if pol.MaxSessions > 0 && len(st.Agents) >= pol.MaxSessions {
		return fmt.Errorf("max_sessions policy limit (%d) reached; reuse an idle session or run gc", pol.MaxSessions)
	}
	return nil
}

func collabEffectiveReadOnly(senderTask *Task, requested bool) bool {
	if senderTask != nil && senderTask.ReadOnly {
		return true
	}
	return requested
}

func collabValidateHost(pol Policy, host string) error {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil
	}
	for _, allowed := range pol.Hosts {
		if strings.TrimSpace(allowed) == host {
			return nil
		}
	}
	return fmt.Errorf("host %q is not in policy.Hosts allowlist", host)
}

// collabResolveProjectRoot maps a project identifier (policy name or abs path)
// to its canonical absolute checkout root if registered in policy.Projects.
func collabResolveProjectRoot(pol Policy, project string) (string, bool) {
	project = strings.TrimSpace(project)
	if project == "" {
		return "", false
	}
	if abs, ok := pol.Projects[project]; ok && strings.TrimSpace(abs) != "" {
		return filepath.Clean(abs), true
	}
	if filepath.IsAbs(project) {
		clean := filepath.Clean(project)
		for _, abs := range pol.Projects {
			if strings.TrimSpace(abs) != "" && filepath.Clean(abs) == clean {
				return clean, true
			}
		}
	}
	return "", false
}

func collabCanonicalProjectPath(pol Policy, project string) string {
	project = strings.TrimSpace(project)
	if project == "" {
		return ""
	}
	if root, ok := collabResolveProjectRoot(pol, project); ok {
		return root
	}
	if filepath.IsAbs(project) {
		return filepath.Clean(project)
	}
	return project
}

func collabSameProject(pol Policy, a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return collabCanonicalProjectPath(pol, a) == collabCanonicalProjectPath(pol, b)
}

// collabResolveWorkspace enforces project, checkout path, and remote host rules:
//   - Cross-project delegation is allowed ONLY to a registered policy project or original target.
//   - Agent-provided unrestricted paths outside the authorized checkout root are rejected.
//   - Optional remote host must be in policy.Hosts allowlist.
func collabResolveWorkspace(pol Policy, st *State, sender *Agent, senderTask *Task, reqProject, reqPath, reqHost string) (project, path, host string, err error) {
	origProject := strings.TrimSpace(sender.Project)
	if origProject == "" && senderTask != nil {
		origProject = strings.TrimSpace(senderTask.Project)
	}
	if origProject == "" && st != nil {
		origProject = strings.TrimSpace(st.Project)
	}

	origRoot := strings.TrimSpace(sender.Path)
	if origRoot == "" {
		if root, ok := collabResolveProjectRoot(pol, origProject); ok {
			origRoot = root
		} else if filepath.IsAbs(origProject) {
			origRoot = filepath.Clean(origProject)
		}
	} else if filepath.IsAbs(origRoot) {
		origRoot = filepath.Clean(origRoot)
	}

	reqProject = strings.TrimSpace(reqProject)
	var authorizedRoot string
	if reqProject == "" {
		project = origProject
		authorizedRoot = origRoot
	} else if abs, ok := pol.Projects[reqProject]; ok && strings.TrimSpace(abs) != "" {
		project = reqProject
		authorizedRoot = filepath.Clean(abs)
	} else if root, ok := collabResolveProjectRoot(pol, reqProject); ok {
		project = root
		authorizedRoot = root
	} else if origProject != "" && collabSameProject(pol, reqProject, origProject) {
		project = origProject
		authorizedRoot = origRoot
	} else {
		return "", "", "", fmt.Errorf("cross-project assignment to %q is forbidden; must match active project or a registered policy project", reqProject)
	}

	if authorizedRoot == "" || !filepath.IsAbs(authorizedRoot) {
		return "", "", "", fmt.Errorf("cannot resolve authorized checkout path for project %q", project)
	}
	authorizedRoot = filepath.Clean(authorizedRoot)
	if project == "" {
		project = authorizedRoot
	}

	// Host validation.
	reqHost = strings.TrimSpace(reqHost)
	if reqHost != "" {
		if err := collabValidateHost(pol, reqHost); err != nil {
			return "", "", "", err
		}
		host = reqHost
	} else if collabSameProject(pol, project, origProject) {
		host = strings.TrimSpace(sender.Host)
	}

	// Path validation: default to authorizedRoot; reject any path escaping authorizedRoot.
	reqPath = strings.TrimSpace(reqPath)
	if reqPath == "" {
		path = authorizedRoot
		return project, path, host, nil
	}

	var candidate string
	if filepath.IsAbs(reqPath) {
		candidate = filepath.Clean(reqPath)
	} else {
		candidate = filepath.Clean(filepath.Join(authorizedRoot, reqPath))
	}
	rel, relErr := filepath.Rel(authorizedRoot, candidate)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", "", fmt.Errorf("unrestricted path %q is outside authorized workspace root %q", reqPath, authorizedRoot)
	}
	path = candidate
	return project, path, host, nil
}

func collabIsAgentAvailable(a *Agent) bool {
	if a == nil {
		return false
	}
	if a.Pending != nil || len(a.Inbox) > 0 {
		return false
	}
	switch a.Status {
	case "", "idle", "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func collabIsChildActive(child *Agent) bool {
	if child == nil {
		return false
	}
	switch child.Status {
	case "queued", "running", "waiting_user", "waiting_peer", "waiting_resource", "paused", "recovery":
		return true
	case "cancelled":
		return false
	default:
		return child.Pending != nil || len(child.Inbox) > 0
	}
}

func collabActiveChildren(st *State, parent *Agent) []*Agent {
	if st == nil || parent == nil {
		return nil
	}
	var active []*Agent
	for _, ag := range st.Agents {
		if ag == nil || ag.Role != "junior" || ag.Parent != parent.ID {
			continue
		}
		if parent.TaskID != "" && ag.TaskID != parent.TaskID {
			continue
		}
		if collabIsChildActive(ag) {
			active = append(active, ag)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].ID < active[j].ID
	})
	return active
}

func collabEligibleSeniors(st *State, pol Policy, targetProject string) []Agent {
	if st == nil {
		return nil
	}
	var out []Agent
	for _, ag := range st.Agents {
		if ag == nil || ag.Role != "senior" || !collabIsAgentAvailable(ag) {
			continue
		}
		if targetProject != "" && ag.Project != "" && !collabSameProject(pol, ag.Project, targetProject) {
			continue
		}
		out = append(out, *ag)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

func collabValidateJuniorEligibility(pol Policy, parentID string, cand *Agent, targetProject, targetPath, targetHost string) error {
	if cand == nil {
		return errors.New("junior candidate is nil")
	}
	if cand.Role != "junior" {
		return fmt.Errorf("agent %s (%s) has role %q, expected junior", instrDisplayName(*cand), cand.ID, cand.Role)
	}
	if cand.Parent != parentID {
		return fmt.Errorf("junior %s (%s) belongs to parent %s, not %s", instrDisplayName(*cand), cand.ID, cand.Parent, parentID)
	}
	if !collabIsAgentAvailable(cand) {
		return fmt.Errorf("junior %s (%s) is busy (status=%s); never reuse busy juniors", instrDisplayName(*cand), cand.ID, cand.Status)
	}
	if !collabSameProject(pol, cand.Project, targetProject) {
		return fmt.Errorf("junior %s (%s) is bound to project %q, not %q", instrDisplayName(*cand), cand.ID, cand.Project, targetProject)
	}
	if filepath.Clean(cand.Path) != filepath.Clean(targetPath) {
		return fmt.Errorf("junior %s (%s) is bound to path %q, not %q", instrDisplayName(*cand), cand.ID, cand.Path, targetPath)
	}
	if strings.TrimSpace(cand.Host) != strings.TrimSpace(targetHost) {
		return fmt.Errorf("junior %s (%s) is bound to host %q, not %q", instrDisplayName(*cand), cand.ID, cand.Host, targetHost)
	}
	return nil
}

func collabEligibleJuniors(st *State, pol Policy, parentID, targetProject, targetPath, targetHost string) []Agent {
	if st == nil {
		return nil
	}
	var out []Agent
	for _, ag := range st.Agents {
		if ag == nil || ag.Role != "junior" {
			continue
		}
		if collabValidateJuniorEligibility(pol, parentID, ag, targetProject, targetPath, targetHost) == nil {
			out = append(out, *ag)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

func collabConsultRouter(ctx context.Context, planner Planner, request string, candidates []Agent) string {
	if planner == nil || len(candidates) == 0 {
		return ""
	}
	choice, err := planner.Route(ctx, request, candidates)
	if err != nil {
		return ""
	}
	choice = strings.TrimSpace(choice)
	if choice == "" || strings.EqualFold(choice, "new") || strings.EqualFold(choice, "none") {
		return ""
	}
	for _, c := range candidates {
		if c.ID == choice {
			return c.ID
		}
	}
	var nameMatch string
	for _, c := range candidates {
		if strings.EqualFold(strings.TrimSpace(c.Name), choice) {
			if nameMatch != "" {
				return ""
			}
			nameMatch = c.ID
		}
	}
	return nameMatch
}

func collabFindSeniorByRef(st *State, ref string) (*Agent, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || st == nil {
		return nil, nil
	}
	if ag, ok := st.Agents[ref]; ok && ag != nil {
		if ag.Role != "senior" {
			return nil, fmt.Errorf("agent %q has role %q, expected senior", ref, ag.Role)
		}
		return ag, nil
	}
	var matches []*Agent
	for _, ag := range st.Agents {
		if ag != nil && ag.Role == "senior" && strings.EqualFold(strings.TrimSpace(ag.Name), ref) {
			matches = append(matches, ag)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous senior name %q (%d matches); specify exact agent ID", ref, len(matches))
	}
	return nil, nil
}

func collabFindJuniorByRef(st *State, parentID, ref string) (*Agent, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || st == nil {
		return nil, nil
	}
	if ag, ok := st.Agents[ref]; ok && ag != nil && ag.Role == "junior" {
		return ag, nil
	}
	var matches []*Agent
	for _, ag := range st.Agents {
		if ag != nil && ag.Role == "junior" && ag.Parent == parentID && strings.EqualFold(strings.TrimSpace(ag.Name), ref) {
			matches = append(matches, ag)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous junior name %q (%d matches); specify exact agent ID", ref, len(matches))
	}
	return nil, nil
}

func collabResolveAgentRef(st *State, ref string) (*Agent, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("agent reference is empty")
	}
	if ag, ok := st.Agents[ref]; ok && ag != nil {
		return ag, nil
	}
	var matches []*Agent
	for _, ag := range st.Agents {
		if ag != nil && strings.EqualFold(strings.TrimSpace(ag.Name), ref) {
			matches = append(matches, ag)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i] = m.ID
		}
		sort.Strings(ids)
		return nil, fmt.Errorf("ambiguous agent name %q (matches: %s); specify exact agent ID", ref, strings.Join(ids, ", "))
	}
	return nil, fmt.Errorf("agent %q not found", ref)
}

func collabCanMessagePeer(sender, target *Agent) error {
	if sender == nil || target == nil {
		return errors.New("sender and target must be non-nil")
	}
	if sender.ID == target.ID {
		return errors.New("cannot send a peer message to yourself")
	}

	sRole := collabEffectiveRole(*sender)
	tRole := collabEffectiveRole(*target)

	switch sRole {
	case Leader:
		if tRole == "senior" {
			return nil
		}
		return fmt.Errorf("leader communicates with seniors, not %s (%s); coordinate through the senior owning that task", target.ID, tRole)

	case "senior":
		// Authorized peer collaboration across Seniors A/B/C, parent Leader, or own Juniors.
		if tRole == "senior" || tRole == Leader {
			return nil
		}
		if tRole == "junior" && target.Parent == sender.ID {
			return nil
		}
		return fmt.Errorf("senior %s cannot message another senior's junior %s directly; message their parent senior instead", sender.ID, target.ID)

	case "junior":
		// Authorized to message own parent Senior or sibling Juniors in the same Group/Task.
		if target.ID == sender.Parent {
			return nil
		}
		if tRole == "junior" && target.Parent == sender.Parent && sender.TaskID != "" && target.TaskID == sender.TaskID {
			return nil
		}
		return fmt.Errorf("junior %s may only message its parent senior (%s) or sibling juniors in the same task", sender.ID, sender.Parent)

	default:
		return fmt.Errorf("role %q is not authorized for peer messaging", sRole)
	}
}

func collabDeliverEnvelope(st *State, from, to *Agent, taskID, kind, text, replyTo string) (Envelope, bool) {
	ts := now()
	env := Envelope{
		ID:      newID(),
		From:    from.ID,
		To:      to.ID,
		TaskID:  taskID,
		Kind:    kind,
		Text:    text,
		ReplyTo: replyTo,
		At:      ts,
	}
	to.Inbox = append(to.Inbox, env)
	st.Messages = append(st.Messages, env)

	collabAppendTranscript(from, "peer", fmt.Sprintf("-> %s (%s): %s", instrDisplayName(*to), kind, instrOneLine(text, 160)), ts)
	collabAppendTranscript(to, "peer", fmt.Sprintf("<- %s (%s): %s", instrDisplayName(*from), kind, instrOneLine(text, 160)), ts)

	shouldWake := false
	switch to.Status {
	case "paused", "cancelled", "waiting_user":
		// Message is durably queued in Inbox; do not overwrite status or wake prematurely.
	case "", "idle", "completed", "failed", "waiting_peer":
		to.Status = "queued"
		to.Updated = ts
		shouldWake = true
	default:
		// running / queued / waiting_resource / recovery: wake is idempotent.
		to.Updated = ts
		shouldWake = true
	}
	return env, shouldWake
}

func collabAppendTranscript(a *Agent, kind, text string, at int64) {
	if a == nil || strings.TrimSpace(text) == "" {
		return
	}
	a.Transcript = append(a.Transcript, Line{
		Kind: kind,
		Text: text,
		At:   at,
	})
}

func collabFormatDelegationEnvelope(from, to *Agent, task *Task, title, expertise, instructions, criteria, project, path, host string, readOnly bool) string {
	var b strings.Builder
	mode := "read-write"
	if readOnly {
		mode = "READONLY (mutating commands forbidden)"
	}
	fmt.Fprintf(&b, "[Delegation | From: %s (%s, id=%s) | To: %s (%s, id=%s)]\n",
		instrDisplayName(*from), collabEffectiveRole(*from), from.ID,
		instrDisplayName(*to), collabEffectiveRole(*to), to.ID)
	if task != nil {
		fmt.Fprintf(&b, "Task: %s (%s)\n", task.ID, task.Title)
	}
	if title != "" && (task == nil || task.Title != title) {
		fmt.Fprintf(&b, "Assignment: %s\n", title)
	}
	if expertise != "" {
		fmt.Fprintf(&b, "Expertise: %s\n", expertise)
	}
	fmt.Fprintf(&b, "Workspace: project=%s | path=%s | host=%s | mode=%s\n",
		project, path, instrOrDefault(host, "local"), mode)
	if strings.TrimSpace(criteria) != "" {
		fmt.Fprintf(&b, "Acceptance Criteria: %s\n", strings.TrimSpace(criteria))
	}
	b.WriteString("\nInstructions:\n")
	b.WriteString(strings.TrimSpace(instructions))
	return b.String()
}

func collabFormatPeerEnvelope(from, to *Agent, task *Task, kind, body, replyTo string, refs []string) string {
	var b strings.Builder
	taskLabel := "-"
	if task != nil {
		taskLabel = fmt.Sprintf("%s (%s)", task.ID, task.Title)
	}
	fmt.Fprintf(&b, "[Peer %s | From: %s (%s, id=%s) | To: %s (%s, id=%s) | Task: %s]\n",
		kind,
		instrDisplayName(*from), collabEffectiveRole(*from), from.ID,
		instrDisplayName(*to), collabEffectiveRole(*to), to.ID,
		taskLabel)
	if strings.TrimSpace(replyTo) != "" {
		fmt.Fprintf(&b, "Reply-To: %s\n", strings.TrimSpace(replyTo))
	}
	if len(refs) > 0 {
		cleanRefs := make([]string, 0, len(refs))
		for _, r := range refs {
			if tr := strings.TrimSpace(r); tr != "" {
				cleanRefs = append(cleanRefs, tr)
			}
		}
		if len(cleanRefs) > 0 {
			fmt.Fprintf(&b, "Artifact Refs: %s\n", strings.Join(cleanRefs, ", "))
		}
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(body))
	return b.String()
}

func collabFormatJuniorHandoff(junior *Agent, task *Task, report string, remaining []*Agent) string {
	var b strings.Builder
	taskLabel := instrOrDefault(junior.TaskID, "-")
	if task != nil {
		taskLabel = fmt.Sprintf("%s (%s)", task.ID, task.Title)
	}
	fmt.Fprintf(&b, "[Child Handoff | Junior: %s (id=%s) | Task: %s | Status: completed]\n",
		instrDisplayName(*junior), junior.ID, taskLabel)
	if len(remaining) > 0 {
		names := make([]string, 0, len(remaining))
		for _, r := range remaining {
			names = append(names, fmt.Sprintf("%s (%s, %s)", instrDisplayName(*r), r.ID, r.Status))
		}
		fmt.Fprintf(&b, "Remaining Active Siblings (%d): %s\n", len(remaining), strings.Join(names, ", "))
	} else {
		b.WriteString("Remaining Active Siblings: 0 (all delegated children have completed)\n")
	}
	if junior.Summary != "" {
		b.WriteString("\n5-Line Summary:\n")
		b.WriteString(junior.Summary)
		b.WriteString("\n")
	}
	b.WriteString("\nFull Report:\n")
	if report == "" {
		b.WriteString("(no report text provided)")
	} else {
		b.WriteString(report)
	}
	return b.String()
}

func collabFormatSeniorHandoff(st *State, senior *Agent, task *Task, report string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Group Completion Handoff | Senior: %s (id=%s) | Task: %s (%s) | Status: completed]\n",
		instrDisplayName(*senior), senior.ID, task.ID, task.Title)
	if strings.TrimSpace(task.Criteria) != "" {
		fmt.Fprintf(&b, "Acceptance Criteria: %s\n", strings.TrimSpace(task.Criteria))
	}

	var refs []string
	for _, ent := range task.Board {
		if ent.Ref != "" {
			refs = append(refs, ent.Ref)
		}
	}
	if len(refs) > 0 {
		fmt.Fprintf(&b, "Published Artifact Refs: %s\n", strings.Join(refs, ", "))
	}

	// Include Junior child summaries when present.
	var childLines []string
	for _, mid := range task.Members {
		if mid == senior.ID {
			continue
		}
		if m := st.Agents[mid]; m != nil && m.Role == "junior" && strings.TrimSpace(m.Summary) != "" {
			childLines = append(childLines, fmt.Sprintf("- %s (%s): %s", instrDisplayName(*m), m.ID, instrOneLine(m.Summary, 180)))
		}
	}
	if len(childLines) > 0 {
		b.WriteString("\nChild Summaries:\n")
		b.WriteString(strings.Join(childLines, "\n"))
		b.WriteString("\n")
	}

	b.WriteString("\nConsolidated Report:\n")
	if report == "" {
		b.WriteString("(no report text provided)")
	} else {
		b.WriteString(report)
	}
	return b.String()
}

func collabFormatQuestionEnvelope(asker *Agent, task *Task, q Question) string {
	var b strings.Builder
	taskLabel := instrOrDefault(q.TaskID, "-")
	if task != nil {
		taskLabel = fmt.Sprintf("%s (%s)", task.ID, task.Title)
	}
	fmt.Fprintf(&b, "[User Question Request | Question ID: %s | From: %s (%s, id=%s) | Task: %s]\n",
		q.ID, instrDisplayName(*asker), collabEffectiveRole(*asker), asker.ID, taskLabel)
	fmt.Fprintf(&b, "Question: %s\n", q.Text)
	if len(q.Options) > 0 {
		b.WriteString("Options:\n")
		for i, opt := range q.Options {
			fmt.Fprintf(&b, "%d. %s\n", i+1, opt)
		}
	}
	b.WriteString("Please present this question and its options clearly to the user. The requesting agent is suspended in waiting_user until answered.")
	return b.String()
}

// collabSummarizeFiveLines condenses an agent's report into at most 5 clean,
// non-empty lines suitable for Agent.Summary.
func collabSummarizeFiveLines(report string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(report), "\r\n", "\n")
	if norm == "" {
		return ""
	}
	rawLines := strings.Split(norm, "\n")
	var clean []string
	for _, ln := range rawLines {
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" {
			continue
		}
		// Skip decorative dividers or bare markdown code fences.
		if trimmed == "---" || trimmed == "***" || strings.HasPrefix(trimmed, "```") {
			continue
		}
		clean = append(clean, instrOneLine(trimmed, 200))
	}
	if len(clean) == 0 {
		return instrOneLine(norm, 200)
	}
	if len(clean) <= 5 {
		return strings.Join(clean, "\n")
	}
	out := make([]string, 0, 5)
	out = append(out, clean[:4]...)
	out = append(out, clean[len(clean)-1])
	return strings.Join(out, "\n")
}

// collabVersionArtifactRef appends a monotonic @v<N> version suffix to an
// artifact ref unless it already carries an explicit @v<N> suffix.
func collabVersionArtifactRef(board []Entry, rawRef string) string {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return ""
	}
	if _, ver, hasVer := collabSplitVersionRef(ref); hasVer && ver > 0 {
		return ref
	}
	maxVer := 0
	for _, ent := range board {
		if ent.Ref == "" {
			continue
		}
		base, ver, hasVer := collabSplitVersionRef(ent.Ref)
		if strings.EqualFold(base, ref) {
			if hasVer && ver > maxVer {
				maxVer = ver
			} else if !hasVer && maxVer < 1 {
				maxVer = 1
			}
		}
	}
	return fmt.Sprintf("%s@v%d", ref, maxVer+1)
}

func collabSplitVersionRef(ref string) (base string, version int, hasVersion bool) {
	ref = strings.TrimSpace(ref)
	idx := strings.LastIndex(ref, "@v")
	if idx <= 0 || idx+2 >= len(ref) {
		return ref, 0, false
	}
	v, err := strconv.Atoi(ref[idx+2:])
	if err != nil || v <= 0 {
		return ref, 0, false
	}
	return ref[:idx], v, true
}

func collabRefMatches(entryRef, filter string) bool {
	entryRef = strings.TrimSpace(entryRef)
	filter = strings.TrimSpace(filter)
	if entryRef == "" || filter == "" {
		return false
	}
	if strings.EqualFold(entryRef, filter) {
		return true
	}
	entryBase, _, _ := collabSplitVersionRef(entryRef)
	filterBase, _, filterHasVer := collabSplitVersionRef(filter)
	if !filterHasVer && strings.EqualFold(entryBase, filterBase) {
		return true
	}
	return false
}

func collabOptionalRefSuffix(ref string) string {
	if strings.TrimSpace(ref) == "" {
		return ""
	}
	return " ref=" + strings.TrimSpace(ref)
}

func collabDeriveAgentName(role, expertise, title string) string {
	src := strings.TrimSpace(expertise)
	if src == "" {
		src = strings.TrimSpace(title)
	}
	src = strings.ToLower(src)
	var b strings.Builder
	prevDash := false
	for _, r := range src {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 24 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return role
	}
	if strings.HasPrefix(slug, role+"-") || slug == role {
		return slug
	}
	return role + "-" + slug
}

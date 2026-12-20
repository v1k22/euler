package ultra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"euler/internal/projectctx"
	"euler/internal/settings"
	"euler/internal/skills"
)

// Test hooks (nil in production). Setting these in unit tests avoids spawning
// background engine goroutines, shelling out, or scanning host workspaces.
var (
	collabWakeHook                   func(id string)
	collabShellHook                  func(ctx context.Context, a Agent, command string) (string, error)
	collabDiscoverSkillsHook         func(path string) []skills.Skill
	collabDiscoverProjectContextHook func(path string) []projectctx.File
)

type collabBashArgs struct {
	Command        string `json:"command"`
	Background     bool   `json:"background,omitempty"`
	TimeoutSeconds *int   `json:"timeout_seconds,omitempty"`
}

type collabDelegateLeaderArgs struct {
	Title        string `json:"title"`
	Instructions string `json:"instructions"`
	Mode         string `json:"mode,omitempty"`
	Criteria     string `json:"criteria,omitempty"`
	Senior       string `json:"senior,omitempty"`
	Expertise    string `json:"expertise,omitempty"`
	Project      string `json:"project,omitempty"`
	Path         string `json:"path,omitempty"`
	Host         string `json:"host,omitempty"`
	ReadOnly     bool   `json:"read_only,omitempty"`
}

type collabControlAgentArgs struct {
	Action string `json:"action"`
	Target string `json:"target"`
	Reason string `json:"reason,omitempty"`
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
	return e.runBoundCommand(ctx, a, command)
}

func ultraImportSkillsEnabled() bool {
	stStore, err := settings.NewStore("")
	if err != nil {
		return false
	}
	cur, err := stStore.Load()
	if err != nil {
		return false
	}
	return cur.ImportSkills
}

func collabDiscoverSkills(path string) []skills.Skill {
	if collabDiscoverSkillsHook != nil {
		return collabDiscoverSkillsHook(path)
	}
	return skills.DiscoverAll(path, os.Getenv("EULER_SKILLS_DIR"), ultraImportSkillsEnabled())
}

func collabDiscoverProjectContext(path string) []projectctx.File {
	if collabDiscoverProjectContextHook != nil {
		return collabDiscoverProjectContextHook(path)
	}
	return projectctx.Discover(path, projectctx.DefaultGlobalDir())
}

// finish is called by the engine worker AFTER the assistant's final answer has
// been persisted. It clears Pending, transitions agent status cleanly without
// ever overwriting cancelled/paused/failed, persists meaningful summaries on
// report (Junior <=5 concise lines only after reporting to Senior; Senior <=3
// concise bullets), prevents Seniors from completing prematurely while children
// remain active or Junior handoffs/failures remain pending in Inbox, and
// delivers durable handoff envelopes asynchronously outside the transaction.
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

		// Reject explicitly stale task or pending-envelope references.
		if strings.TrimSpace(a.TaskID) != "" && cur.TaskID != "" && strings.TrimSpace(a.TaskID) != cur.TaskID {
			return fmt.Errorf("stale task reference %q; agent %s is bound to task %q", a.TaskID, cur.ID, cur.TaskID)
		}
		if a.Pending != nil && cur.Pending != nil && strings.TrimSpace(a.Pending.ID) != "" &&
			strings.TrimSpace(cur.Pending.ID) != "" && a.Pending.ID != cur.Pending.ID {
			return fmt.Errorf("stale pending envelope reference %q; current pending is %q", a.Pending.ID, cur.Pending.ID)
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

		// Preserve failed status and reactively notify parent without marking completed.
		if cur.Status == "failed" {
			switch role {
			case "junior":
				var task *Task
				if cur.TaskID != "" {
					task = st.Tasks[cur.TaskID]
				}
				if cur.Parent != "" {
					if parent := st.Agents[cur.Parent]; parent != nil && parent.ID != cur.ID {
						if wake := collabNotifyChildFailure(st, cur, parent, task, trimmedAnswer); wake {
							wakeIDs = append(wakeIDs, parent.ID)
						}
					}
				}
			case "senior":
				var task *Task
				if cur.TaskID != "" {
					task = st.Tasks[cur.TaskID]
				}
				if task != nil && task.Owner == cur.ID {
					task.Status = "failed"
					if trimmedAnswer != "" {
						task.Report = trimmedAnswer
					}
					parentID := strings.TrimSpace(cur.Parent)
					if parentID == "" {
						parentID = Leader
					}
					if parent := st.Agents[parentID]; parent != nil && parent.ID != cur.ID {
						if !collabHasEnvelopeSinceLastDelegate(st, cur.ID, parent.ID, task.ID, "failure") {
							errText := trimmedAnswer
							if errText == "" {
								errText = collabLastAgentError(cur)
							}
							failText := fmt.Sprintf("[Group Failure | Senior: %s (id=%s) | Task: %s (%s) | Status: failed]\nError: %s",
								instrDisplayName(*cur), cur.ID, task.ID, task.Title, errText)
							if _, wake := collabDeliverEnvelope(st, cur, parent, task.ID, "failure", failText, ""); wake {
								wakeIDs = append(wakeIDs, parent.ID)
							}
						}
					}
				}
			}
			return nil
		}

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
			var task *Task
			if cur.TaskID != "" {
				task = st.Tasks[cur.TaskID]
			}

			// Reactively surface any unreported child failures before allowing completion.
			if task != nil && task.Owner == cur.ID {
				collabSyncFailedChildren(st, cur, task)
			}

			activeKids := collabActiveChildren(st, cur)
			if len(activeKids) > 0 {
				// Senior must wait for delegated children before completing its Group.
				if len(cur.Inbox) > 0 {
					cur.Status = "queued"
					wakeIDs = append(wakeIDs, cur.ID)
				} else {
					cur.Status = "waiting_peer"
				}
				labels := make([]string, 0, len(activeKids))
				for _, k := range activeKids {
					labels = append(labels, fmt.Sprintf("%s (%s)", instrDisplayName(*k), k.Status))
				}
				collabAppendTranscript(cur, "status", fmt.Sprintf("Waiting for active child sessions before completion: %s", strings.Join(labels, ", ")), ts)
				return nil
			}

			if activeBGs := e.engineActiveBgJobsFor(cur.ID, cur.TaskID); len(activeBGs) > 0 {
				if len(cur.Inbox) > 0 {
					cur.Status = "queued"
					wakeIDs = append(wakeIDs, cur.ID)
				} else {
					cur.Status = "waiting_peer"
				}
				labels := make([]string, 0, len(activeBGs))
				for _, bg := range activeBGs {
					labels = append(labels, bg.jobID)
				}
				collabAppendTranscript(cur, "status", fmt.Sprintf("Waiting for background command(s) before completion: %s", strings.Join(labels, ", ")), ts)
				return nil
			}

			// Active Senior must not complete or hand off while any Junior handoff,
			// child failure notice, or newly arrived inbox item remains unhandled.
			if len(cur.Inbox) > 0 {
				cur.Status = "queued"
				if task != nil && task.Owner == cur.ID && task.Status == "completed" {
					task.Status = "running"
				}
				handoffCount := 0
				for _, env := range cur.Inbox {
					if env.Kind == "handoff" || env.Kind == "failure" {
						handoffCount++
					}
				}
				if handoffCount > 0 {
					collabAppendTranscript(cur, "status", fmt.Sprintf("Deferred completion: %d pending child handoff/failure notification(s) in inbox (%d total)", handoffCount, len(cur.Inbox)), ts)
				} else {
					collabAppendTranscript(cur, "status", fmt.Sprintf("Deferred completion: %d new inbox message(s) arrived before completion", len(cur.Inbox)), ts)
				}
				wakeIDs = append(wakeIDs, cur.ID)
				return nil
			}

			if trimmedAnswer != "" {
				cur.Summary = collabSummarizeSenior(cur, task, trimmedAnswer)
			}

			if task != nil && task.Owner == cur.ID {
				if pending := pendingValidations(task); len(pending) > 0 {
					cur.Status = "queued"
					if task.Status == "completed" {
						task.Status = "running"
					}
					msg := "Deferred completion — pending build validations:\n- " + strings.Join(pending, "\n- ")
					collabAppendTranscript(cur, "status", msg, ts)
					env := Envelope{
						ID:     newID(),
						From:   "system",
						To:     cur.ID,
						TaskID: task.ID,
						Kind:   "validation",
						Text:   msg,
						At:     ts,
					}
					cur.Inbox = append(cur.Inbox, env)
					wakeIDs = append(wakeIDs, cur.ID)
					return nil
				}

				alreadyCompleted := task.Status == "completed" &&
					collabHasEnvelopeSinceLastDelegate(st, cur.ID, collabSeniorParentID(cur), task.ID, "handoff")

				task.Status = "completed"
				if trimmedAnswer != "" && (!alreadyCompleted || strings.TrimSpace(task.Report) == "") {
					task.Report = trimmedAnswer
				}
				if task.Handoffs == nil {
					task.Handoffs = make(map[string]string)
				}
				if trimmedAnswer != "" && (!alreadyCompleted || strings.TrimSpace(task.Handoffs[cur.ID]) == "") {
					task.Handoffs[cur.ID] = trimmedAnswer
				}
				cur.Status = "completed"
				captureEvidence(st, cur, task, trimmedAnswer)
				collabAppendTranscript(cur, "status", fmt.Sprintf("Completed group task %s (%s)", task.ID, task.Title), ts)

				parentID := collabSeniorParentID(cur)
				if !alreadyCompleted {
					if parent := st.Agents[parentID]; parent != nil && parent.ID != cur.ID {
						if !collabHasPendingOrQueuedHandoff(parent, cur.ID, task.ID) {
							handoffText := collabFormatSeniorHandoff(st, cur, task, trimmedAnswer)
							if _, wake := collabDeliverEnvelope(st, cur, parent, task.ID, "handoff", handoffText, ""); wake {
								wakeIDs = append(wakeIDs, parent.ID)
							}
						}
					}
				}
			} else {
				cur.Status = "idle"
			}

		case "junior":
			var task *Task
			if cur.TaskID != "" {
				task = st.Tasks[cur.TaskID]
			}

			if activeBGs := e.engineActiveBgJobsFor(cur.ID, cur.TaskID); len(activeBGs) > 0 {
				if len(cur.Inbox) > 0 {
					cur.Status = "queued"
					wakeIDs = append(wakeIDs, cur.ID)
				} else {
					cur.Status = "waiting_peer"
				}
				labels := make([]string, 0, len(activeBGs))
				for _, bg := range activeBGs {
					labels = append(labels, bg.jobID)
				}
				collabAppendTranscript(cur, "status", fmt.Sprintf("Waiting for background command(s) before completion: %s", strings.Join(labels, ", ")), ts)
				return nil
			}

			wasAlreadyCompleted := cur.Status == "completed"
			cur.Status = "completed"
			collabAppendTranscript(cur, "status", fmt.Sprintf("Completed assignment (task=%s)", instrOrDefault(cur.TaskID, "-")), ts)

			reportedToSenior := false
			if cur.Parent != "" {
				if parent := st.Agents[cur.Parent]; parent != nil && parent.ID != cur.ID && collabEffectiveRole(*parent) == "senior" {
					// Record handoff on task before notifying Senior.
					if task != nil && trimmedAnswer != "" {
						if task.Handoffs == nil {
							task.Handoffs = make(map[string]string)
						}
						task.Handoffs[cur.ID] = trimmedAnswer
					}

					alreadyReported := wasAlreadyCompleted &&
						collabHasEnvelopeSinceLastDelegate(st, cur.ID, parent.ID, cur.TaskID, "handoff")

					var candidateSummary string
					if trimmedAnswer != "" {
						candidateSummary = collabSummarizeJunior(cur, task, trimmedAnswer)
					}

					if !alreadyReported && !collabHasPendingOrQueuedHandoff(parent, cur.ID, cur.TaskID) {
						remaining := collabActiveChildren(st, parent)
						handoffText := collabFormatJuniorHandoff(cur, task, trimmedAnswer, candidateSummary, remaining)
						if _, wake := collabDeliverEnvelope(st, cur, parent, cur.TaskID, "handoff", handoffText, ""); wake {
							wakeIDs = append(wakeIDs, parent.ID)
						}
						reportedToSenior = true
					} else if alreadyReported {
						reportedToSenior = true
					}

					// Persist Junior summary ONLY AFTER reporting non-empty result to parent Senior.
					if reportedToSenior && trimmedAnswer != "" {
						cur.Summary = candidateSummary
					}

					// Also sync any unreported failed sibling Juniors on this task so Senior reacts promptly.
					if task != nil && task.Owner == parent.ID {
						if collabSyncFailedChildren(st, parent, task) > 0 && parent.Status != "paused" && parent.Status != "cancelled" && parent.Status != "waiting_user" {
							wakeIDs = append(wakeIDs, parent.ID)
						}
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
	taskMode := collabNormalizeTaskMode(args.Mode)
	if title == "" {
		return "", errors.New("delegate requires a non-empty title")
	}
	if instructions == "" {
		return "", errors.New("delegate requires non-empty instructions")
	}
	if criteria == "" {
		if taskMode == TaskModeQuick {
			criteria = "Answer the user's question concisely and accurately."
		} else {
			criteria = "Complete the requested work and report the key result concisely."
		}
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
				displayName = collabPickShortSeniorName(st)
			}
			senior = &Agent{
				ID:      newID(),
				Name:    displayName,
				Role:    "senior",
				Parent:  sender.ID,
				Model:   collabModelForRole(e.policy, "senior"),
				Effort:  e.policy.Effort,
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
			Mode:     taskMode,
			Criteria: criteria,
			ReadOnly: readOnly,
			Started:  ts,
			Members:  []string{senior.ID},
			Handoffs: make(map[string]string),
		}
		st.Tasks[task.ID] = task

		prevPath := senior.Path
		prevHost := senior.Host
		senior.Parent = sender.ID
		senior.TaskID = task.ID
		senior.Project = targetProject
		senior.Path = targetPath
		senior.Host = targetHost
		if prevPath != targetPath || prevHost != targetHost {
			senior.Branch = ""
		}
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
				Effort:  e.policy.Effort,
				Updated: ts,
			}
			st.Agents[junior.ID] = junior
		}

		// Bind Junior to the exact same Group Task and authorized workspace.
		prevPath := junior.Path
		prevHost := junior.Host
		junior.Parent = sender.ID
		junior.TaskID = senderTask.ID
		junior.Project = targetProject
		junior.Path = targetPath
		junior.Host = targetHost
		if prevPath != targetPath || prevHost != targetHost {
			junior.Branch = ""
		}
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
		env             Envelope
		targetName      string
		targetID        string
		targetStatus    string
		wakeID          string
		dormantRecorded bool
		boardTaskID     string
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

		// Validate explicit task_id reference (reject stale/unknown tasks).
		reqTaskID := strings.TrimSpace(args.TaskID)
		var contextTask *Task
		if reqTaskID != "" {
			contextTask = st.Tasks[reqTaskID]
			if contextTask == nil {
				return fmt.Errorf("stale or unknown task_id %q", reqTaskID)
			}
		} else if sender.TaskID != "" {
			contextTask = st.Tasks[sender.TaskID]
		} else if target.TaskID != "" {
			contextTask = st.Tasks[target.TaskID]
		}

		// Validate explicit reply_to reference (reject stale/unknown envelopes).
		replyTo := strings.TrimSpace(args.ReplyTo)
		if replyTo != "" {
			if err := collabValidateReplyTo(st, sender.ID, target.ID, replyTo); err != nil {
				return err
			}
		}

		// Validate artifact references (reject stale superseded versions).
		cleanRefs, err := collabValidateArtifactRefs(st, args.Refs)
		if err != nil {
			return err
		}

		crossGroup := collabIsCrossGroupMessage(sender, target, reqTaskID)

		// Enforce steer restrictions:
		// - Cross-group steer is always refused.
		// - Juniors cannot steer.
		// - Steering a dormant agent is refused (use delegate for new assignments).
		if kind == "steer" {
			if crossGroup {
				return fmt.Errorf("cross-group steer to %s (%s) is refused; use peer, request, or response for informational cross-group exchange",
					instrDisplayName(*target), target.ID)
			}
			if collabEffectiveRole(*sender) == "junior" {
				return errors.New("juniors cannot send steer messages; use peer, request, or response")
			}
			if collabIsDormantStatus(target.Status) {
				return fmt.Errorf("cannot steer dormant agent %s (%s, status=%s); use delegate to start new work",
					instrDisplayName(*target), target.ID, instrOrDefault(target.Status, "idle"))
			}
			if reqTaskID != "" && target.TaskID != "" && reqTaskID != target.TaskID {
				return fmt.Errorf("stale task_id %q does not match target %s active task %q", reqTaskID, target.ID, target.TaskID)
			}
		}

		var targetTask *Task
		if target.TaskID != "" {
			targetTask = st.Tasks[target.TaskID]
		}

		// Always bind Envelope.TaskID to recipient's own TaskID (or "" for Leader)
		// so cross-task messages can NEVER override target binding or read/write scope.
		envTaskID := target.TaskID
		if collabEffectiveRole(*target) == Leader {
			envTaskID = ""
		}

		formatted := collabFormatPeerEnvelope(sender, target, contextTask, targetTask, kind, msgBody, replyTo, cleanRefs, crossGroup)

		// Dormant non-Leader recipients: NEVER enqueue to Inbox or wake an idle job.
		// Store informational notification on st.Messages, transcripts, and recipient's board.
		if collabEffectiveRole(*target) != Leader && collabIsDormantStatus(target.Status) {
			env, boardTaskID = collabRecordDormantNotification(st, sender, target, contextTask, envTaskID, kind, formatted, msgBody, replyTo, cleanRefs)
			dormantRecorded = true
			targetName = instrDisplayName(*target)
			targetID = target.ID
			targetStatus = instrOrDefault(target.Status, "idle")
			return nil
		}

		var shouldWake bool
		if collabEffectiveRole(*target) == Leader {
			env, shouldWake = collabDeliverEnvelope(st, sender, target, envTaskID, kind, formatted, replyTo)
		} else {
			env, shouldWake = collabDeliverActivePeerEnvelope(st, sender, target, envTaskID, kind, formatted, replyTo)
		}
		if shouldWake {
			wakeID = target.ID
		}
		targetName = instrDisplayName(*target)
		targetID = target.ID
		targetStatus = instrOrDefault(target.Status, "idle")
		return nil
	})
	if err != nil {
		return "", err
	}

	collabWake(e, wakeID)
	if dormantRecorded {
		boardNote := ""
		if boardTaskID != "" {
			boardNote = fmt.Sprintf(" and task %s board", boardTaskID)
		}
		return fmt.Sprintf("Recorded informational %s notification %s for dormant peer %s (id=%s, status=%s) on transcript%s without waking an idle job",
			env.Kind, env.ID, targetName, targetID, targetStatus, boardNote), nil
	}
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
	case "evidence", "artifact", "build", "pass", "fail", "decision", "finding", "test_result", "blocker", "note":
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
		if task.Status == "cancelled" {
			return fmt.Errorf("stale task %s is cancelled; cannot publish board entry", task.ID)
		}

		role := collabEffectiveRole(*cur)
		if role == "junior" && cur.TaskID != task.ID && !slices.Contains(task.Members, cur.ID) {
			return fmt.Errorf("junior %s cannot publish to unrelated task %s", cur.ID, task.ID)
		}

		var versionedRef string
		if kind == validationKindPass || kind == validationKindFail {
			versionedRef = strings.TrimSpace(args.Ref)
		} else {
			var err error
			versionedRef, err = collabVersionArtifactRefChecked(task.Board, kind, args.Ref)
			if err != nil {
				return err
			}
		}
		ts := now()
		entry = Entry{
			ID:     newID(),
			Author: cur.ID,
			Kind:   kind,
			Text:   text,
			Ref:    versionedRef,
			At:     ts,
		}
		if err := checkValidation(task, entry); err != nil {
			return err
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
		multiBoard := false
		switch {
		case strings.EqualFold(reqTaskID, "all"):
			if role == "junior" {
				if t := st.Tasks[cur.TaskID]; t != nil {
					tasks = append(tasks, t)
				}
			} else {
				multiBoard = true
				for _, t := range st.Tasks {
					if t != nil {
						tasks = append(tasks, t)
					}
				}
			}
		case reqTaskID == "" && cur.TaskID != "":
			if t := st.Tasks[cur.TaskID]; t != nil {
				tasks = append(tasks, t)
			}
			// Allow Senior searching by ref/kind without task_id to discover published evidence on other boards if none match own board.
			if role == "senior" && (refFilter != "" || kindFilter != "") {
				hasLocal := false
				if len(tasks) == 1 {
					for _, ent := range tasks[0].Board {
						if (kindFilter == "" || strings.EqualFold(ent.Kind, kindFilter)) &&
							(refFilter == "" || collabRefMatches(ent.Ref, refFilter)) {
							hasLocal = true
							break
						}
					}
				}
				if !hasLocal {
					tasks = nil
					multiBoard = true
					for _, t := range st.Tasks {
						if t != nil {
							tasks = append(tasks, t)
						}
					}
				}
			}
		case reqTaskID == "" && (role == Leader || role == "senior"):
			multiBoard = true
			for _, t := range st.Tasks {
				if t != nil {
					tasks = append(tasks, t)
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

		latestRefs := collabLatestArtifactVersions(st)

		var b strings.Builder
		rendered := 0
		for _, t := range tasks {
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
			if multiBoard && (kindFilter != "" || refFilter != "") && len(matched) == 0 {
				continue
			}
			if rendered > 0 {
				b.WriteString("\n\n")
			}
			rendered++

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
					staleTag := collabStaleRefTag(ent.Ref, latestRefs)
					fmt.Fprintf(&b, "- [%s | %s%s%s | by %s] %s\n",
						ent.ID, instrOrDefault(ent.Kind, "evidence"), collabOptionalRefSuffix(ent.Ref), staleTag, author, ent.Text)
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

		if rendered == 0 {
			out = "No matching board entries found."
			return nil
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

		// Reactively sync any unreported child failures for Senior before suspending
		// so Senior never deadlocks waiting on a failed Junior.
		if collabEffectiveRole(*cur) == "senior" && cur.TaskID != "" {
			if task := st.Tasks[cur.TaskID]; task != nil && task.Owner == cur.ID {
				collabSyncFailedChildren(st, cur, task)
			}
		}

		// Validate explicit for_agents references (reject stale/unknown/finished targets).
		if len(args.ForAgents) > 0 {
			for _, ref := range args.ForAgents {
				ref = strings.TrimSpace(ref)
				if ref == "" {
					continue
				}
				target, err := collabResolveAgentRef(st, ref)
				if err != nil {
					return fmt.Errorf("stale wait target: %w", err)
				}
				if target.ID == cur.ID {
					return errors.New("cannot wait for yourself")
				}
				if storeIsTerminalStatus(target.Status) && !storeHasEnvelopeRef(cur.Inbox, cur.Pending, target.ID) {
					return fmt.Errorf("stale wait target %s (%s) is already %s", instrDisplayName(*target), target.ID, target.Status)
				}
			}
		}

		ts := now()
		cur.Status = targetStatus
		cur.Updated = ts

		waitNote := fmt.Sprintf("Waiting (%s): %s", targetStatus, reason)
		if len(args.ForAgents) > 0 {
			waitNote += fmt.Sprintf(" [for: %s]", strings.Join(args.ForAgents, ", "))
		}
		collabAppendTranscript(cur, "status", waitNote, ts)

		// If messages already arrived in inbox before wait committed (including synced child failures),
		// wake self so the engine immediately delivers them instead of stranding this agent.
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
			if kindFilter == "" && (scope == "project" || scope == "all") {
				histProj := agentProject
				if scope == "all" {
					histProj = ""
				}
				if hist := lookupHistory(st, args.Query, histProj, limit); hist != "" {
					result = hist
					return nil
				}
			}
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
		if kindFilter == "" && (scope == "project" || scope == "all") {
			histProj := agentProject
			if scope == "all" {
				histProj = ""
			}
			if hist := lookupHistory(st, args.Query, histProj, limit); hist != "" {
				b.WriteString("\n")
				b.WriteString(hist)
				b.WriteByte('\n')
			}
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

// collabCheckMaxSessions reserves room for one new agent when at max_sessions
// capacity by evicting eligible least recently used finished Junior session(s)
// in the same transaction using storeCanEvictAgent / storeBuildLastSentIndex.
func collabCheckMaxSessions(pol Policy, st *State) error {
	if pol.MaxSessions <= 0 || len(st.Agents) < pol.MaxSessions {
		return nil
	}
	needed := len(st.Agents) - (pol.MaxSessions - 1)
	if needed <= 0 {
		return nil
	}

	lastSent := storeBuildLastSentIndex(st.Messages)
	candidates := make([]*Agent, 0)
	for k, ag := range st.Agents {
		if ag == nil {
			continue
		}
		if ag.ID == "" {
			ag.ID = k
		}
		if storeCanEvictAgent(st, ag, lastSent) {
			candidates = append(candidates, ag)
		}
	}
	if len(candidates) < needed {
		return fmt.Errorf("max_sessions policy limit (%d) reached and no eligible finished junior sessions can be evicted; reuse an idle session or wait for active work to finish", pol.MaxSessions)
	}

	// Least recently updated first; tie-break by ID for deterministic LRU eviction.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Updated != candidates[j].Updated {
			return candidates[i].Updated < candidates[j].Updated
		}
		return candidates[i].ID < candidates[j].ID
	})

	for i := 0; i < needed; i++ {
		delete(st.Agents, candidates[i].ID)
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
		// Authorized to message own parent Senior or ANY Junior (same group or other Seniors' groups) for knowledge exchange.
		if target.ID == sender.Parent {
			return nil
		}
		if tRole == "junior" {
			return nil
		}
		return fmt.Errorf("junior %s may only message its parent senior (%s) or another junior peer", sender.ID, sender.Parent)

	default:
		return fmt.Errorf("role %q is not authorized for peer messaging", sRole)
	}
}

func collabIsDormantStatus(status string) bool {
	switch status {
	case "", "idle", "completed", "failed", "cancelled":
		return true
	default:
		return false
	}
}

func collabIsActivePeerStatus(status string) bool {
	switch status {
	case "running", "queued", "waiting_peer", "waiting_resource":
		return true
	default:
		return false
	}
}

func collabIsCrossGroupMessage(sender, target *Agent, explicitTaskID string) bool {
	if sender == nil || target == nil {
		return true
	}
	sRole := collabEffectiveRole(*sender)
	tRole := collabEffectiveRole(*target)

	// Leader supervising an active Senior on Senior's own task is hierarchical, not cross-group peer.
	if sRole == Leader && tRole == "senior" {
		if target.TaskID == "" {
			return true
		}
		if explicitTaskID != "" && explicitTaskID != target.TaskID {
			return true
		}
		return false
	}
	// Senior reporting upward to Leader is hierarchical.
	if sRole == "senior" && tRole == Leader {
		return false
	}

	// Same-group requires a shared non-empty TaskID, matching explicitTaskID (if given),
	// and (for Junior<->Junior) the same parent Senior.
	if sender.TaskID == "" || target.TaskID == "" || sender.TaskID != target.TaskID {
		return true
	}
	if explicitTaskID != "" && explicitTaskID != target.TaskID {
		return true
	}
	if sRole == "junior" && tRole == "junior" && sender.Parent != target.Parent {
		return true
	}
	return false
}

// collabDeliverActivePeerEnvelope delivers a peer envelope to an active or suspended
// non-Leader peer without ever waking dormant/idle agents.
func collabDeliverActivePeerEnvelope(st *State, from, to *Agent, taskID, kind, text, replyTo string) (Envelope, bool) {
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

	shouldWake := false
	switch to.Status {
	case "waiting_peer":
		to.Status = "queued"
		to.Updated = ts
		shouldWake = true
	case "running", "queued", "waiting_resource":
		to.Updated = ts
		shouldWake = true
	default:
		// paused / waiting_user / recovery: durably queued without waking or changing status.
	}
	return env, shouldWake
}

// collabRecordDormantNotification records a cross-group / peer informational
// notification for a dormant recipient on st.Messages, transcripts, and
// recipient's task board WITHOUT enqueuing into Inbox or waking an idle job.
func collabRecordDormantNotification(st *State, from, to *Agent, contextTask *Task, envTaskID, kind, formattedText, rawBody, replyTo string, refs []string) (Envelope, string) {
	ts := now()
	env := Envelope{
		ID:      newID(),
		From:    from.ID,
		To:      to.ID,
		TaskID:  envTaskID,
		Kind:    kind,
		Text:    formattedText,
		ReplyTo: replyTo,
		At:      ts,
	}
	st.Messages = append(st.Messages, env)

	collabAppendTranscript(from, "peer", fmt.Sprintf("-> %s (%s, dormant): %s", instrDisplayName(*to), kind, instrOneLine(rawBody, 160)), ts)
	collabAppendTranscript(to, "peer", fmt.Sprintf("<- %s (%s, informational): %s", instrDisplayName(*from), kind, instrOneLine(rawBody, 160)), ts)

	// Store informational notification on recipient's task board (falling back to
	// recipient's parent Senior active task board if dormant Junior has no TaskID).
	var boardTask *Task
	if to.TaskID != "" {
		boardTask = st.Tasks[to.TaskID]
	}
	if boardTask == nil && to.Parent != "" {
		if parent := st.Agents[to.Parent]; parent != nil && parent.TaskID != "" {
			boardTask = st.Tasks[parent.TaskID]
		}
	}

	boardTaskID := ""
	if boardTask != nil {
		srcTaskLabel := instrOrDefault(from.TaskID, "-")
		if contextTask != nil {
			srcTaskLabel = fmt.Sprintf("%s (%s)", contextTask.ID, contextTask.Title)
		}
		noteText := fmt.Sprintf("[Cross-Group Notification from %s (%s, task=%s) to dormant %s (%s)] %s",
			instrDisplayName(*from), from.ID, srcTaskLabel, instrDisplayName(*to), to.ID, strings.TrimSpace(rawBody))
		if len(refs) > 0 {
			noteText += fmt.Sprintf(" [refs: %s]", strings.Join(refs, ", "))
		}
		entryRef := ""
		if len(refs) == 1 {
			entryRef = refs[0]
		}
		boardTask.Board = append(boardTask.Board, Entry{
			ID:     newID(),
			Author: from.ID,
			Kind:   "note",
			Text:   noteText,
			Ref:    entryRef,
			At:     ts,
		})
		boardTaskID = boardTask.ID
	}
	return env, boardTaskID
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

	shouldWake := false
	switch to.Status {
	case "paused", "cancelled", "waiting_user", "recovery":
		// Message is durably queued in Inbox; do not overwrite status or wake prematurely.
	case "", "idle", "completed", "failed", "waiting_peer":
		to.Status = "queued"
		to.Updated = ts
		shouldWake = true
	default:
		// running / queued / waiting_resource: wake is idempotent.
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
		if task.Mode != "" {
			fmt.Fprintf(&b, "Execution Mode: %s\n", task.Mode)
		}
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

func collabFormatPeerEnvelope(from, to *Agent, contextTask, targetTask *Task, kind, body, replyTo string, refs []string, crossGroup bool) string {
	var b strings.Builder
	srcTaskLabel := instrOrDefault(from.TaskID, "-")
	if contextTask != nil {
		srcTaskLabel = fmt.Sprintf("%s (%s)", contextTask.ID, contextTask.Title)
	}
	if crossGroup {
		dstTaskLabel := instrOrDefault(to.TaskID, "-")
		if targetTask != nil {
			dstTaskLabel = fmt.Sprintf("%s (%s)", targetTask.ID, targetTask.Title)
		}
		fmt.Fprintf(&b, "[Cross-Group Peer %s | From: %s (%s, id=%s, task=%s) | To: %s (%s, id=%s, task=%s)]\n",
			kind,
			instrDisplayName(*from), collabEffectiveRole(*from), from.ID, srcTaskLabel,
			instrDisplayName(*to), collabEffectiveRole(*to), to.ID, dstTaskLabel)
		b.WriteString("Scope: Informational cross-group knowledge exchange only; does not alter your task binding, read/write mode, or authorize new shell assignments.\n")
	} else {
		fmt.Fprintf(&b, "[Peer %s | From: %s (%s, id=%s) | To: %s (%s, id=%s) | Task: %s]\n",
			kind,
			instrDisplayName(*from), collabEffectiveRole(*from), from.ID,
			instrDisplayName(*to), collabEffectiveRole(*to), to.ID,
			srcTaskLabel)
	}
	if strings.TrimSpace(replyTo) != "" {
		fmt.Fprintf(&b, "Reply-To: %s\n", strings.TrimSpace(replyTo))
	}
	if len(refs) > 0 {
		fmt.Fprintf(&b, "Artifact Refs: %s\n", strings.Join(refs, ", "))
	}
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(body))
	return b.String()
}

func collabFormatJuniorHandoff(junior *Agent, task *Task, report, summary string, remaining []*Agent) string {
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
	if strings.TrimSpace(summary) != "" {
		b.WriteString("\nSummary:\n")
		b.WriteString(summary)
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

// --- Reactive Child Failure, Deduplication & Stale Reference Helpers ---

func collabSeniorParentID(senior *Agent) string {
	if senior == nil {
		return Leader
	}
	parentID := strings.TrimSpace(senior.Parent)
	if parentID == "" {
		return Leader
	}
	return parentID
}

func collabHasPendingOrQueuedHandoff(recipient *Agent, fromID, taskID string) bool {
	if recipient == nil {
		return false
	}
	match := func(env Envelope) bool {
		return env.From == fromID && env.Kind == "handoff" && env.TaskID == taskID
	}
	if recipient.Pending != nil && match(*recipient.Pending) {
		return true
	}
	for _, env := range recipient.Inbox {
		if match(env) {
			return true
		}
	}
	return false
}

// collabHasEnvelopeSinceLastDelegate checks whether an envelope of kind from
// fromID -> toID on taskID has already been recorded in st.Messages after the
// most recent delegation from toID -> fromID on taskID.
func collabHasEnvelopeSinceLastDelegate(st *State, fromID, toID, taskID, kind string) bool {
	if st == nil || fromID == "" || toID == "" {
		return false
	}
	lastDelegate := -1
	lastKind := -1
	for i, env := range st.Messages {
		if env.TaskID != taskID {
			continue
		}
		if env.From == toID && env.To == fromID && env.Kind == "delegate" {
			lastDelegate = i
		}
		if env.From == fromID && env.To == toID && env.Kind == kind {
			lastKind = i
		}
	}
	return lastKind >= 0 && lastKind > lastDelegate
}

func collabLastAgentError(a *Agent) string {
	if a == nil {
		return "session failed"
	}
	for i := len(a.Transcript) - 1; i >= 0; i-- {
		ln := a.Transcript[i]
		if ln.Kind == "error" && strings.TrimSpace(ln.Text) != "" {
			return instrOneLine(ln.Text, 240)
		}
	}
	for i := len(a.Transcript) - 1; i >= 0; i-- {
		ln := a.Transcript[i]
		if strings.TrimSpace(ln.Text) != "" {
			return instrOneLine(ln.Text, 240)
		}
	}
	return "session failed without error details"
}

func collabNotifyChildFailure(st *State, child, parent *Agent, task *Task, explicitErr string) bool {
	if st == nil || child == nil || parent == nil {
		return false
	}
	taskID := child.TaskID
	if taskID == "" && task != nil {
		taskID = task.ID
	}
	if collabHasEnvelopeSinceLastDelegate(st, child.ID, parent.ID, taskID, "failure") {
		return false
	}
	errMsg := strings.TrimSpace(explicitErr)
	if errMsg == "" {
		errMsg = collabLastAgentError(child)
	}
	ts := now()
	if task != nil {
		if task.Handoffs == nil {
			task.Handoffs = make(map[string]string)
		}
		task.Handoffs[child.ID] = "[FAILED] " + errMsg
		blockerText := fmt.Sprintf("Child %s (%s) failed: %s", instrDisplayName(*child), child.ID, errMsg)
		task.Board = append(task.Board, Entry{
			ID:     newID(),
			Author: child.ID,
			Kind:   "blocker",
			Text:   blockerText,
			At:     ts,
		})
	}
	taskLabel := instrOrDefault(taskID, "-")
	if task != nil {
		taskLabel = fmt.Sprintf("%s (%s)", task.ID, task.Title)
	}
	failText := fmt.Sprintf("[Child Failure | Junior: %s (id=%s) | Task: %s | Status: failed]\nWorkspace: project=%s | path=%s | host=%s\nError: %s\nAction Required: Inspect the failure, then retry/reassign a replacement Junior or resolve directly before completing the Group.",
		instrDisplayName(*child), child.ID, taskLabel,
		instrOrDefault(child.Project, "-"), instrOrDefault(child.Path, "-"), instrOrDefault(child.Host, "local"),
		errMsg)
	_, wake := collabDeliverEnvelope(st, child, parent, taskID, "failure", failText, "")
	return wake
}

// collabSyncFailedChildren scans a Senior's delegated Juniors on task and
// delivers deduped reactive failure notifications for any child in status="failed"
// that has not yet been reported since its latest delegation.
func collabSyncFailedChildren(st *State, senior *Agent, task *Task) int {
	if st == nil || senior == nil || task == nil {
		return 0
	}
	var failed []*Agent
	for _, ag := range st.Agents {
		if ag == nil || ag.Role != "junior" || ag.Parent != senior.ID {
			continue
		}
		if ag.TaskID != task.ID || ag.Status != "failed" {
			continue
		}
		failed = append(failed, ag)
	}
	sort.Slice(failed, func(i, j int) bool {
		return failed[i].ID < failed[j].ID
	})
	delivered := 0
	for _, child := range failed {
		if !collabHasEnvelopeSinceLastDelegate(st, child.ID, senior.ID, task.ID, "failure") {
			collabNotifyChildFailure(st, child, senior, task, "")
			delivered++
		}
	}
	return delivered
}

func collabFailedChildren(st *State, senior *Agent) []*Agent {
	if st == nil || senior == nil {
		return nil
	}
	var out []*Agent
	for _, ag := range st.Agents {
		if ag == nil || ag.Role != "junior" || ag.Parent != senior.ID {
			continue
		}
		if senior.TaskID != "" && ag.TaskID != senior.TaskID {
			continue
		}
		if ag.Status == "failed" {
			out = append(out, ag)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

type collabArtifactVersion struct {
	version int
	ref     string
}

func collabLatestArtifactVersions(st *State) map[string]collabArtifactVersion {
	if st == nil || len(st.Tasks) == 0 {
		return nil
	}
	latest := make(map[string]collabArtifactVersion)
	for _, t := range st.Tasks {
		if t == nil {
			continue
		}
		for _, ent := range t.Board {
			if strings.TrimSpace(ent.Ref) == "" {
				continue
			}
			base, ver, hasVer := collabSplitVersionRef(ent.Ref)
			if !hasVer || ver <= 0 {
				continue
			}
			key := strings.ToLower(base)
			if cur, ok := latest[key]; !ok || ver > cur.version {
				latest[key] = collabArtifactVersion{version: ver, ref: ent.Ref}
			}
		}
	}
	return latest
}

func collabStaleRefTag(ref string, latest map[string]collabArtifactVersion) string {
	if strings.TrimSpace(ref) == "" || len(latest) == 0 {
		return ""
	}
	base, ver, hasVer := collabSplitVersionRef(ref)
	if !hasVer || ver <= 0 {
		return ""
	}
	if cur, ok := latest[strings.ToLower(base)]; ok && cur.version > ver {
		return fmt.Sprintf(" (stale; latest=%s)", cur.ref)
	}
	return ""
}

func collabValidateReplyTo(st *State, senderID, targetID, replyTo string) error {
	for _, env := range st.Messages {
		if env.ID == replyTo {
			if env.From == senderID || env.To == senderID || env.From == targetID || env.To == targetID {
				return nil
			}
			return fmt.Errorf("stale or unrelated reply_to envelope %q", replyTo)
		}
	}
	return fmt.Errorf("stale or unknown reply_to envelope %q", replyTo)
}

func collabValidateArtifactRefs(st *State, refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	latest := collabLatestArtifactVersions(st)
	clean := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for _, raw := range refs {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if base, ver, hasVer := collabSplitVersionRef(r); hasVer {
			if cur, ok := latest[strings.ToLower(base)]; ok {
				if ver < cur.version {
					return nil, fmt.Errorf("stale artifact reference %q; latest published version is %s", r, cur.ref)
				}
				if ver > cur.version {
					return nil, fmt.Errorf("unknown artifact reference %q; latest published version is %s", r, cur.ref)
				}
			}
		}
		key := strings.ToLower(r)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		clean = append(clean, r)
	}
	return clean, nil
}

// --- Meaningful Junior (<=5 concise lines) & Senior (<=3 concise bullets) Summaries ---

// collabSummarizeJunior builds a reusable summary (<=5 concise lines) for a
// Junior after reporting to its Senior: captures objective, distinguishing
// repo/host scope, and key findings without generic filler.
func collabSummarizeJunior(junior *Agent, task *Task, report string) string {
	if strings.TrimSpace(report) == "" {
		return ""
	}

	var lines []string

	// Line 1: Objective.
	objective := collabJuniorObjective(junior, task)
	if objective != "" {
		lines = append(lines, instrOneLine("Objective: "+objective, 160))
	}

	// Line 2: Distinguishing repo / path / host scope.
	scope := collabAgentScopeLine(junior, task)
	if scope != "" {
		lines = append(lines, instrOneLine("Scope: "+scope, 160))
	}

	// Lines 3..5: Up to (5 - len(lines)) concise key findings without generic filler.
	maxFindings := 5 - len(lines)
	if maxFindings < 1 {
		maxFindings = 1
	}
	findings := collabSelectTopFindings(collabExtractSubstantiveLines(report), maxFindings)
	if len(findings) == 0 {
		if fallback := collabFirstNonEmptyLine(report); fallback != "" && !collabIsGenericFiller(fallback) {
			findings = []string{fallback}
		}
	}
	for _, f := range findings {
		lines = append(lines, instrOneLine("- "+f, 180))
	}

	if len(lines) > 5 {
		lines = lines[:5]
	}
	return strings.Join(lines, "\n")
}

// collabSummarizeSenior condenses a Senior's consolidated report into at most
// 3 concise bullets ("- ...") without generic filler.
func collabSummarizeSenior(senior *Agent, task *Task, report string) string {
	if strings.TrimSpace(report) == "" {
		return ""
	}
	findings := collabSelectTopFindings(collabExtractSubstantiveLines(report), 3)
	if len(findings) == 0 {
		label := ""
		if task != nil && strings.TrimSpace(task.Title) != "" {
			label = strings.TrimSpace(task.Title)
		}
		scope := collabAgentScopeLine(senior, task)
		fallback := instrOneLine(report, 120)
		switch {
		case label != "" && scope != "":
			findings = []string{fmt.Sprintf("%s (%s): %s", label, scope, fallback)}
		case label != "":
			findings = []string{fmt.Sprintf("%s: %s", label, fallback)}
		default:
			findings = []string{fallback}
		}
	}
	bullets := make([]string, 0, len(findings))
	for _, f := range findings {
		bullets = append(bullets, "- "+instrOneLine(f, 160))
	}
	if len(bullets) > 3 {
		bullets = bullets[:3]
	}
	return strings.Join(bullets, "\n")
}

func collabJuniorObjective(junior *Agent, task *Task) string {
	name := ""
	if junior != nil {
		name = strings.TrimSpace(junior.Name)
	}
	title := ""
	if task != nil {
		title = strings.TrimSpace(task.Title)
	}
	switch {
	case name != "" && title != "" && !strings.EqualFold(name, title):
		return fmt.Sprintf("%s (%s)", name, title)
	case title != "":
		return title
	case name != "":
		return name
	default:
		return ""
	}
}

func collabAgentScopeLine(ag *Agent, task *Task) string {
	if ag == nil {
		return ""
	}
	repo := strings.TrimSpace(ag.Project)
	if repo == "" && task != nil {
		repo = strings.TrimSpace(task.Project)
	}
	path := strings.TrimSpace(ag.Path)
	host := instrOrDefault(ag.Host, "local")

	var parts []string
	switch {
	case repo != "" && path != "" && filepath.Clean(path) != filepath.Clean(repo):
		parts = append(parts, fmt.Sprintf("repo=%s (%s)", repo, path))
	case repo != "":
		parts = append(parts, "repo="+repo)
	case path != "":
		parts = append(parts, "repo="+path)
	}
	parts = append(parts, "host="+host)
	if branch := strings.TrimSpace(ag.Branch); branch != "" {
		parts = append(parts, "branch="+branch)
	}
	if task != nil && task.ReadOnly {
		parts = append(parts, "mode=READONLY")
	}
	return strings.Join(parts, ", ")
}

func collabExtractSubstantiveLines(report string) []string {
	norm := strings.ReplaceAll(strings.TrimSpace(report), "\r\n", "\n")
	if norm == "" {
		return nil
	}
	rawLines := strings.Split(norm, "\n")
	out := make([]string, 0, len(rawLines))
	seen := make(map[string]struct{}, len(rawLines))
	for _, raw := range rawLines {
		cleaned := collabCleanReportLine(raw)
		if cleaned == "" || collabIsGenericFiller(cleaned) {
			continue
		}
		key := strings.ToLower(cleaned)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cleaned)
	}
	return out
}

func collabCleanReportLine(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Skip decorative rules and code fences.
	if s == "---" || s == "***" || s == "___" || s == "===" || strings.HasPrefix(s, "```") {
		return ""
	}
	// Strip markdown heading hashes.
	for strings.HasPrefix(s, "#") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "#"))
	}
	// Strip bullet or numbered list prefix.
	s = collabStripListPrefix(s)
	// Strip surrounding markdown bold/italic markers.
	s = strings.ReplaceAll(s, "**", "")
	s = strings.TrimSpace(s)

	// Strip conversational/boilerplate lead-ins while preserving substantive tail.
	s = collabStripBoilerplatePrefix(s)
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return instrOneLine(s, 200)
}

func collabStripListPrefix(s string) string {
	s = strings.TrimSpace(s)
	for _, pfx := range []string{"- ", "* ", "• ", "– ", "— "} {
		if strings.HasPrefix(s, pfx) {
			return strings.TrimSpace(s[len(pfx):])
		}
	}
	// Strip leading "1. " / "2) " list markers.
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') {
		rest := strings.TrimSpace(s[i+1:])
		if rest != "" {
			return rest
		}
	}
	return s
}

func collabStripBoilerplatePrefix(s string) string {
	prefixes := []string{
		"in summary,", "in summary:", "to summarize,", "to summarize:",
		"summary:", "final report:", "consolidated report:", "consolidated:",
		"report:", "outcome:", "key findings:", "findings:", "results:",
		"here is my summary:", "here is the summary:", "here's the summary:",
		"here is a summary:", "here are the findings:", "as requested,",
		"sure,", "sure!", "certainly,", "certainly!",
	}
	changed := true
	for changed {
		changed = false
		lower := strings.ToLower(strings.TrimSpace(s))
		for _, pfx := range prefixes {
			if strings.HasPrefix(lower, pfx) {
				s = strings.TrimSpace(s[len(pfx):])
				changed = true
				break
			}
		}
	}
	return s
}

func collabIsGenericFiller(line string) bool {
	low := strings.ToLower(strings.TrimSpace(line))
	trimmedPunct := strings.Trim(low, " .!?:;-")
	if trimmedPunct == "" {
		return true
	}

	exactFiller := map[string]bool{
		"summary": true, "final report": true, "report": true, "overview": true,
		"findings": true, "key findings": true, "outcome": true, "results": true,
		"verification": true, "conclusion": true, "caveats": true, "next steps": true,
		"notes": true, "details": true, "files changed": true, "artifacts": true,
		"sure": true, "certainly": true, "of course": true, "absolutely": true,
		"done": true, "all done": true, "completed": true, "complete": true,
		"task completed": true, "task complete": true, "work completed": true,
		"assignment completed": true, "ready for integration": true, "ready for review": true,
		"looks good": true, "lgtm": true, "ok": true, "okay": true,
		"thanks": true, "thank you": true, "no problem": true, "happy to help": true,
		"everything looks good": true, "all set": true, "nothing else to report": true,
	}
	if exactFiller[trimmedPunct] {
		return true
	}

	fillerStarts := []string{
		"let me know if",
		"please let me know",
		"feel free to",
		"hope this helps",
		"i'd be happy to",
		"i am happy to",
		"happy to help",
		"here is my ",
		"here's my ",
		"here is the ",
		"here is a ",
		"below is ",
		"i have completed the ",
		"i completed the ",
		"i have finished",
		"thanks for",
		"thank you for",
	}
	for _, pfx := range fillerStarts {
		if strings.HasPrefix(low, pfx) && collabFindingScore(line) == 0 {
			return true
		}
	}
	return false
}

func collabFindingScore(line string) int {
	low := strings.ToLower(line)
	score := 0
	signals := []string{
		".go", ".ts", ".js", ".py", ".rs", ".md", ".json", ".yaml", ".yml", ".sql",
		"/", "`", "@v", "pass", "passed", "fail", "failed", "error", "bug", "fix", "fixed",
		"implement", "added", "updated", "removed", "refactor", "verif", "test", "found",
		"root cause", "caveat", "warning", "blocked", "leeway", "leak", "race", "timeout",
		"endpoint", "schema", "config", "host", "repo", "exit_code",
	}
	for _, sig := range signals {
		if strings.Contains(low, sig) {
			score += 2
		}
	}
	for _, r := range line {
		if r >= '0' && r <= '9' {
			score++
			break
		}
	}
	return score
}

func collabSelectTopFindings(lines []string, limit int) []string {
	if limit <= 0 || len(lines) == 0 {
		return nil
	}
	if len(lines) <= limit {
		return append([]string(nil), lines...)
	}

	type scoredLine struct {
		idx   int
		score int
	}
	scored := make([]scoredLine, len(lines))
	for i, ln := range lines {
		sc := collabFindingScore(ln)
		// Mild positional preference for lead outcome and final verification/caveat.
		if i == 0 {
			sc += 2
		}
		if i == len(lines)-1 {
			sc += 1
		}
		scored[i] = scoredLine{idx: i, score: sc}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].idx < scored[j].idx
	})
	chosen := scored[:limit]
	sort.Slice(chosen, func(i, j int) bool {
		return chosen[i].idx < chosen[j].idx
	})
	out := make([]string, 0, limit)
	for _, c := range chosen {
		out = append(out, lines[c.idx])
	}
	return out
}

func collabFirstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if c := collabCleanReportLine(ln); c != "" {
			return c
		}
	}
	return ""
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
	maxVer := collabBoardMaxVersion(board, ref)
	return fmt.Sprintf("%s@v%d", ref, maxVer+1)
}

// collabVersionArtifactRefChecked appends a monotonic @v<N> version suffix to an
// artifact ref unless it carries an explicit @v<N> suffix, in which case stale
// versions are rejected (for blockers, citing the current latest version is allowed
// while superseded versions are rejected; for all other kinds, N <= maxVer is rejected).
func collabVersionArtifactRefChecked(board []Entry, kind, rawRef string) (string, error) {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return "", nil
	}
	base, ver, hasVer := collabSplitVersionRef(ref)
	maxVer := collabBoardMaxVersion(board, base)
	if hasVer {
		if strings.EqualFold(kind, "blocker") {
			if ver < maxVer {
				return "", fmt.Errorf("stale artifact ref %q; latest version on board is %s@v%d", ref, base, maxVer)
			}
			return ref, nil
		}
		if ver <= maxVer {
			return "", fmt.Errorf("stale artifact ref %q; latest version on board is %s@v%d (omit version suffix to auto-increment to @v%d)",
				ref, base, maxVer, maxVer+1)
		}
		return ref, nil
	}
	return fmt.Sprintf("%s@v%d", ref, maxVer+1), nil
}

func collabBoardMaxVersion(board []Entry, baseName string) int {
	maxVer := 0
	for _, ent := range board {
		if ent.Ref == "" {
			continue
		}
		base, ver, hasVer := collabSplitVersionRef(ent.Ref)
		if strings.EqualFold(base, baseName) {
			if hasVer && ver > maxVer {
				maxVer = ver
			} else if !hasVer && maxVer < 1 {
				maxVer = 1
			}
		}
	}
	return maxVer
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

var collabSeniorShortNames = []string{
	"Nova", "Iris", "Ravi", "Maya", "Kiran", "Leo", "Asha", "Zara",
	"Owen", "Mira", "Arjun", "Nadia", "Theo", "Sora", "Vikram", "Elena",
	"Liam", "Aria", "Dev", "Nora", "Sam", "Tara", "Ezra", "Ananya",
	"Max", "Lina", "Rohan", "Chloe", "Omar", "Priya", "Finn", "Diya",
}

func collabPickShortSeniorName(st *State) string {
	used := make(map[string]struct{})
	if st != nil {
		for _, ag := range st.Agents {
			if ag != nil && strings.TrimSpace(ag.Name) != "" {
				used[strings.ToLower(strings.TrimSpace(ag.Name))] = struct{}{}
			}
		}
	}
	for _, cand := range collabSeniorShortNames {
		if _, exists := used[strings.ToLower(cand)]; !exists {
			return cand
		}
	}
	for n := 2; ; n++ {
		for _, base := range collabSeniorShortNames {
			cand := fmt.Sprintf("%s-%d", base, n)
			if _, exists := used[strings.ToLower(cand)]; !exists {
				return cand
			}
		}
	}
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

func collabNormalizeTaskMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case TaskModeQuick:
		return TaskModeQuick
	case TaskModeDeep:
		return TaskModeDeep
	default:
		return TaskModeStandard
	}
}

func collabControlAgent(e *Engine, a Agent, args collabControlAgentArgs) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra engine store is nil")
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	switch action {
	case "pause", "resume", "cancel":
	default:
		return "", fmt.Errorf("invalid control_agent action %q (allowed: pause, resume, cancel)", args.Action)
	}
	target := strings.TrimSpace(args.Target)
	if target == "" {
		return "", errors.New("control_agent target is required (agent name, ID, or 'all')")
	}

	role := collabEffectiveRole(a)
	if role == "senior" {
		if strings.EqualFold(target, "all") || strings.EqualFold(target, Leader) {
			return "", errors.New("seniors may only control their own delegated juniors, not 'all' or leader")
		}
		var resolvedID string
		if err := e.store.View(func(st *State) error {
			id, err := engineResolveAgentRef(st, target)
			if err != nil {
				return err
			}
			tAg := st.Agents[id]
			if tAg == nil || tAg.Parent != a.ID {
				return fmt.Errorf("senior %s may only control its own direct juniors (target %q has parent %q)", instrDisplayName(a), target, tAg.Parent)
			}
			resolvedID = id
			return nil
		}); err != nil {
			return "", err
		}
		target = resolvedID
	}

	req := Request{
		Op:      action,
		AgentID: target,
		Text:    strings.TrimSpace(args.Reason),
	}
	var (
		snap Snapshot
		err  error
	)
	switch action {
	case "pause":
		snap, err = e.engineHandlePause(req)
	case "resume":
		snap, err = e.engineHandleResume(req)
	case "cancel":
		snap, err = e.engineHandleCancel(req)
	}
	if err != nil {
		return "", err
	}

	var statuses []string
	for _, ag := range snap.Agents {
		if ag.ID == Leader && strings.EqualFold(target, "all") {
			continue
		}
		if strings.EqualFold(target, "all") || ag.ID == target || strings.EqualFold(ag.Name, target) {
			statuses = append(statuses, fmt.Sprintf("%s (%s)", instrDisplayName(ag), ag.Status))
		}
	}
	if len(statuses) == 0 {
		return fmt.Sprintf("Control action %s completed for %q (no matching active agents).", action, target), nil
	}
	return fmt.Sprintf("Control action %s confirmed: %s.", action, strings.Join(statuses, ", ")), nil
}

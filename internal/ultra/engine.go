package ultra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"euler/internal/llm"
)

const engineDefaultCompactTokens = 128_000

// Engine coordinates persistent multi-agent sessions, durable inboxes,
// project bindings, cooperative steering, and crash recovery.
type Engine struct {
	store   *Store
	policy  Policy
	planner Planner

	engineMu          sync.Mutex
	engineWorkers     map[string]*workerSlot
	engineClosed      bool
	engineCtx         context.Context
	engineCancel      context.CancelFunc
	engineWG          sync.WaitGroup
	engineDefaultPath string

	live  livePreview
	edits editReservations

	// Optional hooks used by unit tests to isolate worker logic from tool schemas.
	workerSystemFn  func(Agent) string
	workerToolsFn   func(Agent) []llm.Tool
	workerExecuteFn func(context.Context, Agent, llm.ToolCall) (string, bool, error)
	workerFinishFn  func(Agent, string) error
}

// NewEngine initializes the Ultra runtime engine, ensures the persisted Leader
// session is bound to the canonical project directory, and recovers durable jobs.
func NewEngine(store *Store, policy Policy, planner Planner, cwd string) (*Engine, error) {
	if store == nil {
		return nil, errors.New("ultra engine: store is required")
	}

	if strings.TrimSpace(cwd) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("ultra engine: getwd: %w", err)
		}
		cwd = wd
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("ultra engine: resolve cwd: %w", err)
	}
	canonCwd, err := engineCanonicalDir(absCwd)
	if err != nil {
		return nil, fmt.Errorf("ultra engine: invalid cwd: %w", err)
	}

	normPolicy := engineNormalizePolicy(policy)
	ctx, cancel := context.WithCancel(context.Background())

	e := &Engine{
		store:             store,
		policy:            normPolicy,
		planner:           planner,
		engineWorkers:     make(map[string]*workerSlot),
		engineCtx:         ctx,
		engineCancel:      cancel,
		engineDefaultPath: canonCwd,
	}
	if aware, ok := planner.(plannerUsageAware); ok {
		aware.SetUsageHook(e.engineRecordUsage)
	}

	ts := now()
	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		if strings.TrimSpace(st.Project) == "" {
			st.Project = canonCwd
		}
		leaderPath := e.engineProjectPath(st.Project)
		if leaderPath == "" {
			leaderPath = canonCwd
		}

		leader := st.Agents[Leader]
		if leader == nil {
			st.Agents[Leader] = &Agent{
				ID:      Leader,
				Name:    Leader,
				Role:    Leader,
				Status:  "idle",
				Project: st.Project,
				Path:    leaderPath,
				Model:   e.engineModelForRole(Leader),
				Effort:  e.policy.Effort,
				Updated: ts,
			}
			return nil
		}

		if leader.ID == "" {
			leader.ID = Leader
		}
		if leader.Name == "" {
			leader.Name = Leader
		}
		if leader.Role == "" {
			leader.Role = Leader
		}
		if leader.Status == "" {
			leader.Status = "idle"
		}
		if leader.Project == "" {
			leader.Project = st.Project
		}
		if leader.Path == "" {
			leader.Path = e.engineProjectPath(leader.Project)
			if leader.Path == "" {
				leader.Path = leaderPath
			}
		}
		if leader.Model == "" {
			leader.Model = e.engineModelForRole(Leader)
		}
		if leader.Effort == "" {
			leader.Effort = e.policy.Effort
		}
		return nil
	}); err != nil {
		cancel()
		return nil, fmt.Errorf("ultra engine: init leader: %w", err)
	}

	if err := e.recoverShellJobs(); err != nil {
		_ = e.Close()
		return nil, fmt.Errorf("ultra engine: recover shell jobs: %w", err)
	}
	if err := e.recoverJobs(); err != nil {
		_ = e.Close()
		return nil, fmt.Errorf("ultra engine: recover jobs: %w", err)
	}
	return e, nil
}

// Close cancels active workers and waits for all worker goroutines to exit.
// It does not close the caller-owned Store.
func (e *Engine) Close() error {
	e.engineMu.Lock()
	if e.engineClosed {
		e.engineMu.Unlock()
		return nil
	}
	e.engineClosed = true
	cancel := e.engineCancel
	for _, slot := range e.engineWorkers {
		if slot.runCancel != nil {
			slot.runCancel()
		}
	}
	e.engineMu.Unlock()

	if cancel != nil {
		cancel()
	}
	e.engineWG.Wait()
	e.live.clearAll()
	return nil
}

// Handle processes a single control-plane request and returns a fresh Snapshot.
func (e *Engine) Handle(ctx context.Context, req Request) (Snapshot, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
	}
	if e.engineIsClosed() {
		return Snapshot{}, errors.New("ultra engine: closed")
	}

	switch strings.ToLower(strings.TrimSpace(req.Op)) {
	case "status":
		snap, err := e.store.Snapshot()
		if err != nil {
			return Snapshot{}, err
		}
		e.live.splice(&snap)
		return snap, nil
	case "prompt":
		return e.engineHandlePrompt(req)
	case "answer":
		return e.engineHandleAnswer(req)
	case "pause":
		return e.engineHandlePause(req)
	case "resume":
		return e.engineHandleResume(req)
	case "cancel":
		return e.engineHandleCancel(req)
	case "project":
		return e.engineHandleProject(req)
	case "create":
		return e.engineHandleCreate(req)
	case "gc":
		return e.engineHandleGC()
	case "reconcile":
		return e.reconcile(req)
	case "model":
		return e.engineHandleModel(req)
	case "effort":
		return e.engineHandleEffort(req)
	default:
		return Snapshot{}, fmt.Errorf("ultra engine: unsupported op %q", req.Op)
	}
}

// wake asynchronously schedules the serialized worker for agent id.
// It is safe to call concurrently and prevents lost wakes across DB commits.
func (e *Engine) wake(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}

	e.engineMu.Lock()
	if e.engineClosed {
		e.engineMu.Unlock()
		return
	}
	slot := e.engineWorkers[id]
	if slot == nil {
		slot = &workerSlot{}
		e.engineWorkers[id] = slot
	}
	slot.dirty = true
	if !slot.running {
		slot.running = true
		e.engineWG.Add(1)
		go e.workerLoop(id, slot)
	}
	e.engineMu.Unlock()
}

// recoverJobs inspects persisted state on startup:
//   - marks interrupted in-flight ("running") sessions as "recovery" without re-running uncertain side effects
//   - preserves "waiting_user" and "waiting_peer" unless durable inbox input is already queued
//   - wakes all queued or newly assigned sessions with pending inbox items
func (e *Engine) recoverJobs() error {
	var wakeIDs []string
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		for id, a := range st.Agents {
			if a == nil {
				continue
			}
			if a.ID == "" {
				a.ID = id
			}
			switch a.Status {
			case "running":
				a.Status = "recovery"
				a.Updated = ts
				a.Transcript = append(a.Transcript, Line{
					Kind: "status",
					Text: "interrupted in-flight; marked for recovery",
					At:   ts,
				})
				if a.TaskID != "" {
					if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && t.Status == "running" {
						t.Status = "recovery"
					}
				}
			case "waiting_user":
				if engineHasRecoveryLease(st, a.ID) {
					a.Status = "recovery"
					a.Updated = ts
				} else if engineInboxHasUserOrAnswer(a.Inbox) {
					a.Status = "queued"
					a.Updated = ts
					wakeIDs = append(wakeIDs, a.ID)
				}
			case "waiting_peer":
				if engineHasRecoveryLease(st, a.ID) {
					a.Status = "recovery"
					a.Updated = ts
				} else if engineHasUnansweredQuestion(st, a.ID) && !engineInboxHasUserOrAnswer(a.Inbox) {
					a.Status = "waiting_user"
					a.Updated = ts
				} else if len(a.Inbox) > 0 {
					a.Status = "queued"
					a.Updated = ts
					wakeIDs = append(wakeIDs, a.ID)
				}
			case "queued":
				if engineHasRecoveryLease(st, a.ID) {
					a.Status = "recovery"
					a.Updated = ts
				} else if a.Pending == nil && engineHasUnansweredQuestion(st, a.ID) && !engineInboxHasUserOrAnswer(a.Inbox) {
					a.Status = "waiting_user"
					a.Updated = ts
				} else if len(a.Inbox) > 0 || a.Pending != nil {
					wakeIDs = append(wakeIDs, a.ID)
				} else {
					stName, _ := engineRestoreStatus(st, a)
					a.Status = stName
					a.Updated = ts
				}
			case "recovery":
				// Preserve recovery agents and ensure owned running tasks reflect recovery.
				if a.TaskID != "" {
					if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && t.Status == "running" {
						t.Status = "recovery"
					}
				}
			case "paused", "cancelled":
				// Preserve explicitly paused or cancelled agents.
			default:
				// idle, completed, failed, waiting_resource, or blank status with queued work.
				if engineHasRecoveryLease(st, a.ID) {
					a.Status = "recovery"
					a.Updated = ts
				} else if len(a.Inbox) > 0 {
					if engineHasUnansweredQuestion(st, a.ID) && !engineInboxHasUserOrAnswer(a.Inbox) {
						a.Status = "waiting_user"
						a.Updated = ts
					} else {
						a.Status = "queued"
						a.Updated = ts
						wakeIDs = append(wakeIDs, a.ID)
					}
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}

	for _, id := range wakeIDs {
		e.wake(id)
	}
	return nil
}

func (e *Engine) engineHandlePrompt(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return Snapshot{}, errors.New("ultra engine: prompt text is required")
	}

	readOnly := req.ReadOnly || engineHasReadOnlyPrefix(text)
	shouldWake := false
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra engine: agent %q not found", targetID)
		}
		if engineHasRecoveryLease(st, a.ID) || (a.Status == "recovery" && engineHasRetainedLease(st, a.ID)) {
			return fmt.Errorf("ultra engine: agent %q is in recovery with a retained lease; reconcile or cancel before prompting", a.ID)
		}

		env := Envelope{
			ID:   newID(),
			From: "user",
			To:   a.ID,
			Kind: "user",
			Text: text,
			At:   ts,
		}

		leaderHeld := engineIsActiveStatus(a.Status) || a.Status == "paused" || a.Status == "recovery"
		if a.Role == Leader {
			if !leaderHeld && a.TaskID == "" && st.Project != "" {
				a.Project = st.Project
				if p := e.engineProjectPath(st.Project); p != "" {
					a.Path = p
				}
			}
			if readOnly {
				if a.TaskID != "" && st.Tasks[a.TaskID] != nil && st.Tasks[a.TaskID].Owner == Leader && !engineIsTerminalStatus(st.Tasks[a.TaskID].Status) {
					st.Tasks[a.TaskID].ReadOnly = true
					env.TaskID = a.TaskID
				} else {
					tid := newID()
					proj := a.Project
					if proj == "" {
						proj = st.Project
					}
					st.Tasks[tid] = &Task{
						ID:       tid,
						Title:    engineTaskTitle("READONLY", text),
						Owner:    Leader,
						Project:  proj,
						Status:   "queued",
						ReadOnly: true,
						Started:  ts,
						Members:  []string{Leader},
					}
					env.TaskID = tid
					if !leaderHeld {
						a.TaskID = tid
					}
				}
			} else if !leaderHeld && a.TaskID != "" {
				if t := st.Tasks[a.TaskID]; t == nil || engineIsTerminalStatus(t.Status) || engineIsLeaderScratchTask(t) {
					a.TaskID = ""
				}
			}
		} else {
			if a.TaskID != "" && st.Tasks[a.TaskID] != nil && !engineIsTerminalStatus(st.Tasks[a.TaskID].Status) {
				if readOnly {
					st.Tasks[a.TaskID].ReadOnly = true
				}
				env.TaskID = a.TaskID
			} else {
				tid := newID()
				proj := a.Project
				if proj == "" {
					proj = st.Project
				}
				st.Tasks[tid] = &Task{
					ID:       tid,
					Title:    engineTaskTitle("", text),
					Owner:    a.ID,
					Project:  proj,
					Status:   "queued",
					ReadOnly: readOnly,
					Started:  ts,
					Members:  []string{a.ID},
				}
				env.TaskID = tid
				if a.Status != "running" {
					a.TaskID = tid
				}
			}
		}

		a.Inbox = append(a.Inbox, env)
		st.Messages = append(st.Messages, env)
		a.Transcript = append(a.Transcript, Line{
			Kind: "user",
			Text: text,
			At:   ts,
		})
		a.Updated = ts

		switch a.Status {
		case "paused", "recovery":
			// Stay paused/recovery until explicitly resumed.
		case "running", "queued":
			shouldWake = true
		default:
			a.Status = "queued"
			shouldWake = true
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	if shouldWake {
		e.wake(targetID)
	}
	return e.store.Snapshot()
}

func (e *Engine) engineHandleAnswer(req Request) (Snapshot, error) {
	qid := strings.TrimSpace(req.ID)
	if qid == "" {
		return Snapshot{}, errors.New("ultra engine: question id is required")
	}
	ansText := strings.TrimSpace(req.Text)
	if ansText == "" {
		return Snapshot{}, errors.New("ultra engine: answer text is required")
	}

	var wakeIDs []string
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		q := st.Questions[qid]
		if q == nil {
			return fmt.Errorf("ultra engine: question %q not found", qid)
		}
		if strings.TrimSpace(q.Answer) != "" {
			return fmt.Errorf("ultra engine: question %q already answered", qid)
		}

		orig := st.Agents[q.AgentID]
		if orig == nil {
			return fmt.Errorf("ultra engine: question agent %q not found", q.AgentID)
		}

		q.Answer = ansText

		ansEnv := Envelope{
			ID:      newID(),
			From:    "user",
			To:      orig.ID,
			TaskID:  q.TaskID,
			Kind:    "answer",
			Text:    fmt.Sprintf("Answer to question %s (%s): %s", q.ID, q.Text, ansText),
			ReplyTo: q.ID,
			At:      ts,
		}
		orig.Inbox = append(orig.Inbox, ansEnv)
		st.Messages = append(st.Messages, ansEnv)
		orig.Transcript = append(orig.Transcript, Line{
			Kind: "user",
			Text: ansText,
			At:   ts,
		})
		orig.Updated = ts

		if orig.Status != "paused" && orig.Status != "cancelled" && orig.Status != "recovery" {
			if orig.Status != "running" {
				orig.Status = "queued"
			}
			wakeIDs = append(wakeIDs, orig.ID)
		}

		// Record decision on task board if attached to a task.
		decisionText := fmt.Sprintf("User answered %s's question (%s): %s", engineAgentLabel(orig), q.Text, ansText)
		if q.TaskID != "" {
			if t := st.Tasks[q.TaskID]; t != nil {
				t.Board = append(t.Board, Entry{
					ID:     newID(),
					Author: "user",
					Kind:   "decision",
					Text:   decisionText,
					Ref:    q.ID,
					At:     ts,
				})
			}
		}

		// Notify the owning senior about the decision (if distinct from the questioner).
		if senior := engineFindOwningSenior(st, orig, q.TaskID); senior != nil && senior.ID != orig.ID {
			note := Envelope{
				ID:      newID(),
				From:    "user",
				To:      senior.ID,
				TaskID:  q.TaskID,
				Kind:    "decision",
				Text:    decisionText,
				ReplyTo: q.ID,
				At:      ts,
			}
			st.Messages = append(st.Messages, note)
			senior.Transcript = append(senior.Transcript, Line{
				Kind: "peer",
				Text: decisionText,
				At:   ts,
			})
			senior.Updated = ts

			if !engineIsTerminalStatus(senior.Status) && senior.Status != "recovery" {
				senior.Inbox = append(senior.Inbox, note)
				if senior.Status != "paused" && senior.Status != "waiting_user" {
					if senior.Status != "running" {
						senior.Status = "queued"
					}
					wakeIDs = append(wakeIDs, senior.ID)
				}
			}
		}

		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	for _, id := range wakeIDs {
		e.wake(id)
	}
	return e.store.Snapshot()
}

func (e *Engine) engineHandlePause(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}

	ts := now()
	cancelChat := false

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra engine: agent %q not found", targetID)
		}
		if engineIsTerminalStatus(a.Status) {
			return fmt.Errorf("ultra engine: cannot pause agent %q in status %q", targetID, a.Status)
		}
		if a.Status == "paused" {
			return nil
		}
		if a.Status == "running" {
			cancelChat = true
		}
		a.Status = "paused"
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: "paused",
			At:   ts,
		})
		if a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && (t.Status == "running" || t.Status == "queued") {
				t.Status = "paused"
			}
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	e.live.clear(targetID)
	if cancelChat {
		// Cancel only an in-flight LLM call; let any running tool finish and checkpoint cleanly.
		e.engineCancelWorker(targetID, true)
	}
	return e.store.Snapshot()
}

func (e *Engine) engineHandleResume(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}

	shouldWake := false
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra engine: agent %q not found", targetID)
		}
		if engineIsTerminalStatus(a.Status) {
			return fmt.Errorf("ultra engine: cannot resume agent %q in status %q", targetID, a.Status)
		}
		if a.Status != "paused" && a.Status != "recovery" {
			return nil
		}
		if engineHasRecoveryLease(st, a.ID) || (a.Status == "recovery" && engineHasRetainedLease(st, a.ID)) {
			return fmt.Errorf("ultra engine: agent %q has a retained recovery lease; reconcile or cancel before resuming", a.ID)
		}

		nextStatus, wake := engineRestoreStatus(st, a)
		a.Status = nextStatus
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: "resumed",
			At:   ts,
		})
		if a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && (t.Status == "paused" || t.Status == "recovery") {
				if wake {
					t.Status = "queued"
				} else {
					t.Status = nextStatus
				}
			}
		}
		shouldWake = wake
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	if shouldWake {
		e.wake(targetID)
	}
	return e.store.Snapshot()
}

func (e *Engine) engineHandleCancel(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}

	ts := now()
	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra engine: agent %q not found", targetID)
		}

		a.Pending = nil
		a.Inbox = nil
		a.Status = "cancelled"
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: "cancelled",
			At:   ts,
		})

		if a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t != nil && t.Owner == a.ID && !engineIsTerminalStatus(t.Status) {
				t.Status = "cancelled"
			}
			if a.Role == Leader {
				a.TaskID = ""
			}
		}

		// Close any unanswered questions from the cancelled agent.
		for _, q := range st.Questions {
			if q != nil && q.AgentID == a.ID && strings.TrimSpace(q.Answer) == "" {
				q.Answer = "[cancelled]"
			}
		}

		// Release leases held by the cancelled agent.
		for k, l := range st.Leases {
			if l != nil && l.Owner == a.ID {
				delete(st.Leases, k)
			}
		}

		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	e.live.clear(targetID)
	e.engineCancelWorker(targetID, false)
	e.engineMaybeEvict()
	return e.store.Snapshot()
}

func (e *Engine) engineHandleProject(req Request) (Snapshot, error) {
	spec := strings.TrimSpace(req.Project)
	if spec == "" {
		spec = strings.TrimSpace(req.Path)
	}
	if spec == "" {
		return Snapshot{}, errors.New("ultra engine: project name or absolute path is required")
	}

	projID, absPath, err := e.engineResolveProject(spec)
	if err != nil {
		return Snapshot{}, err
	}

	ts := now()
	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		st.Project = projID

		if leader := st.Agents[Leader]; leader != nil {
			// Do not retarget an active, paused, or recovery assignment; idle leader switches immediately.
			if !engineIsActiveStatus(leader.Status) && leader.Status != "paused" && leader.Status != "recovery" && leader.TaskID == "" {
				leader.Project = projID
				leader.Path = absPath
				leader.Updated = ts
			}
			leader.Transcript = append(leader.Transcript, Line{
				Kind: "status",
				Text: fmt.Sprintf("active project set to %s (%s)", projID, absPath),
				At:   ts,
			})
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	return e.store.Snapshot()
}

func (e *Engine) engineHandleCreate(req Request) (Snapshot, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Snapshot{}, errors.New("ultra engine: agent name is required")
	}
	if strings.EqualFold(name, Leader) {
		return Snapshot{}, errors.New("ultra engine: agent name cannot be leader")
	}

	parentReq := strings.TrimSpace(req.Parent)
	host := strings.TrimSpace(req.Host)
	if host != "" && len(e.policy.Hosts) > 0 && !slices.Contains(e.policy.Hosts, host) {
		return Snapshot{}, fmt.Errorf("ultra engine: unknown host %q", host)
	}

	var explicitProjID, explicitPath string
	projSpec := strings.TrimSpace(req.Project)
	if projSpec == "" {
		projSpec = strings.TrimSpace(req.Path)
	}
	if projSpec != "" {
		var err error
		explicitProjID, explicitPath, err = e.engineResolveProject(projSpec)
		if err != nil {
			return Snapshot{}, err
		}
	}

	ts := now()
	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)

		role := "senior"
		parentID := Leader
		projID := explicitProjID
		projPath := explicitPath
		agentHost := host

		if parentReq != "" && parentReq != Leader {
			parent := st.Agents[parentReq]
			if parent == nil {
				return fmt.Errorf("ultra engine: parent agent %q not found", parentReq)
			}
			if parent.Role != "senior" {
				return fmt.Errorf("ultra engine: junior parent %q must be a senior", parentReq)
			}
			role = "junior"
			parentID = parent.ID
			if projID == "" {
				projID = parent.Project
				projPath = parent.Path
			}
			if agentHost == "" {
				agentHost = parent.Host
			}
		}

		if projID == "" {
			projID = st.Project
			if projID == "" {
				projID = e.engineDefaultPath
			}
		}
		if projPath == "" {
			projPath = e.engineProjectPath(projID)
			if projPath == "" {
				projPath = e.engineDefaultPath
			}
		}

		id := newID()
		a := &Agent{
			ID:      id,
			Name:    name,
			Role:    role,
			Parent:  parentID,
			Status:  "idle",
			Summary: strings.TrimSpace(req.Text),
			Project: projID,
			Path:    projPath,
			Host:    agentHost,
			Model:   e.engineModelForRole(role),
			Updated: ts,
			Transcript: []Line{{
				Kind: "status",
				Text: fmt.Sprintf("created %s %s", role, name),
				At:   ts,
			}},
		}
		st.Agents[id] = a
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	e.engineMaybeEvict()
	return e.store.Snapshot()
}

func (e *Engine) engineHandleGC() (Snapshot, error) {
	if e.policy.MaxSessions > 0 {
		if err := e.store.Evict(e.policy.MaxSessions); err != nil {
			return Snapshot{}, err
		}
	}
	return e.store.Snapshot()
}

func (e *Engine) engineCancelWorker(id string, chatOnly bool) {
	e.engineMu.Lock()
	slot := e.engineWorkers[id]
	var cancel context.CancelFunc
	if slot != nil {
		if chatOnly {
			cancel = slot.chatCancel
		} else {
			cancel = slot.runCancel
		}
	}
	e.engineMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) engineIsClosed() bool {
	e.engineMu.Lock()
	closed := e.engineClosed
	e.engineMu.Unlock()
	return closed
}

func (e *Engine) engineMaybeEvict() {
	if e.policy.MaxSessions > 0 {
		_ = e.store.Evict(e.policy.MaxSessions)
	}
}

func (e *Engine) engineModelForRole(role string) string {
	if m := strings.TrimSpace(e.policy.Models[role]); m != "" {
		return m
	}
	if m := strings.TrimSpace(e.policy.Models["default"]); m != "" {
		return m
	}
	return DefaultModel
}

func (e *Engine) engineCompactTokens() int {
	if e.policy.CompactTokens > 0 {
		return e.policy.CompactTokens
	}
	return engineDefaultCompactTokens
}

func (e *Engine) engineResolveProject(spec string) (string, string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", errors.New("ultra engine: project is required")
	}

	if mapped, ok := e.policy.Projects[spec]; ok {
		if !filepath.IsAbs(mapped) {
			return "", "", fmt.Errorf("ultra engine: registered project %q path %q must be absolute", spec, mapped)
		}
		canon, err := engineCanonicalDir(mapped)
		if err != nil {
			return "", "", err
		}
		return spec, canon, nil
	}

	if !filepath.IsAbs(spec) {
		return "", "", fmt.Errorf("ultra engine: unknown project %q (must be a registered project or absolute existing directory)", spec)
	}
	canon, err := engineCanonicalDir(spec)
	if err != nil {
		return "", "", err
	}
	return canon, canon, nil
}

func (e *Engine) engineProjectPath(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return e.engineDefaultPath
	}
	if mapped, ok := e.policy.Projects[projectID]; ok {
		return mapped
	}
	if filepath.IsAbs(projectID) {
		return filepath.Clean(projectID)
	}
	return e.engineDefaultPath
}

func engineCanonicalDir(abs string) (string, error) {
	if !filepath.IsAbs(abs) {
		return "", fmt.Errorf("ultra engine: path %q must be absolute", abs)
	}
	clean := filepath.Clean(abs)
	info, err := os.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("ultra engine: project directory %q: %w", clean, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("ultra engine: project path %q is not a directory", clean)
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return clean, nil
	}
	return filepath.Clean(resolved), nil
}

func engineNormalizePolicy(p Policy) Policy {
	out := p
	if len(p.Models) > 0 {
		out.Models = make(map[string]string, len(p.Models))
		for k, v := range p.Models {
			out.Models[k] = v
		}
	} else {
		out.Models = make(map[string]string)
	}

	out.Projects = make(map[string]string, len(p.Projects))
	for k, v := range p.Projects {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if filepath.IsAbs(v) {
			if resolved, err := filepath.EvalSymlinks(v); err == nil {
				v = filepath.Clean(resolved)
			} else {
				v = filepath.Clean(v)
			}
		}
		out.Projects[k] = v
	}

	if len(p.Hosts) > 0 {
		out.Hosts = slices.Clone(p.Hosts)
	}
	return out
}

func engineEnsureStateMaps(st *State) {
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

func engineHasReadOnlyPrefix(text string) bool {
	s := strings.TrimSpace(text)
	if !strings.HasPrefix(s, "READONLY") {
		return false
	}
	if len(s) == len("READONLY") {
		return true
	}
	next := s[len("READONLY")]
	return next == ' ' || next == '\t' || next == '\n' || next == '\r' || next == ':'
}

func engineTaskTitle(prefix, text string) string {
	s := strings.TrimSpace(text)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	const maxLen = 72
	if len(s) > maxLen {
		s = strings.TrimSpace(s[:maxLen]) + "..."
	}
	if prefix != "" && !strings.HasPrefix(s, prefix) {
		if s == "" {
			return prefix
		}
		return prefix + ": " + s
	}
	if s == "" {
		return "task"
	}
	return s
}

func engineAgentLabel(a *Agent) string {
	if a == nil {
		return "agent"
	}
	if strings.TrimSpace(a.Name) != "" {
		return a.Name
	}
	return a.ID
}

func engineFindOwningSenior(st *State, orig *Agent, taskID string) *Agent {
	if orig == nil {
		return nil
	}
	if orig.Role == "senior" {
		return orig
	}
	if orig.Parent != "" {
		if p := st.Agents[orig.Parent]; p != nil && p.Role == "senior" {
			return p
		}
	}
	if taskID != "" {
		if t := st.Tasks[taskID]; t != nil && t.Owner != "" {
			if owner := st.Agents[t.Owner]; owner != nil && owner.Role == "senior" {
				return owner
			}
		}
	}
	return nil
}

func engineRestoreStatus(st *State, a *Agent) (string, bool) {
	if a.Pending != nil {
		return "queued", true
	}
	if engineHasUnansweredQuestion(st, a.ID) {
		if engineInboxHasUserOrAnswer(a.Inbox) {
			return "queued", true
		}
		return "waiting_user", false
	}
	if len(a.Inbox) > 0 {
		return "queued", true
	}
	if engineHasActiveSubordinates(st, a.ID) {
		return "waiting_peer", false
	}
	return "idle", false
}

// engineIsUserEnvelope reports whether env is direct user input (an explicit
// user prompt or a question answer), excluding peer messages and decision copies.
func engineIsUserEnvelope(env Envelope) bool {
	if env.From != "user" {
		return false
	}
	return env.Kind == "" || env.Kind == "user" || env.Kind == "answer"
}

func engineInboxHasUserOrAnswer(inbox []Envelope) bool {
	for _, env := range inbox {
		if env.Kind == "answer" || engineIsUserEnvelope(env) {
			return true
		}
	}
	return false
}

func engineHasRetainedLease(st *State, agentID string) bool {
	if st == nil || len(st.Leases) == 0 || agentID == "" {
		return false
	}
	for _, l := range st.Leases {
		if l != nil && l.Owner == agentID {
			return true
		}
	}
	return false
}

func engineHasRecoveryLease(st *State, agentID string) bool {
	if st == nil || len(st.Leases) == 0 || agentID == "" {
		return false
	}
	for _, l := range st.Leases {
		if l != nil && l.Owner == agentID && l.Status == leaseStatusRecovery {
			return true
		}
	}
	return false
}

func engineHasUnansweredQuestion(st *State, agentID string) bool {
	for _, q := range st.Questions {
		if q != nil && q.AgentID == agentID && strings.TrimSpace(q.Answer) == "" {
			return true
		}
	}
	return false
}

func engineHasActiveSubordinates(st *State, agentID string) bool {
	for _, other := range st.Agents {
		if other == nil || other.ID == agentID {
			continue
		}
		if other.Parent == agentID && !engineIsTerminalStatus(other.Status) && other.Status != "idle" {
			return true
		}
	}
	return false
}

func engineIsTerminalStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

func engineIsActiveStatus(status string) bool {
	return status == "running" || status == "queued" || status == "waiting_user" || status == "waiting_peer" || status == "waiting_resource"
}

func engineIsLeaderScratchTask(t *Task) bool {
	return t != nil && t.Owner == Leader && t.ReadOnly
}

func (e *Engine) engineRecordUsage(agentID, _ string, u llm.Usage, costUSD float64, ctxWindow int, isMainChat bool) {
	if e == nil || e.store == nil || e.engineIsClosed() {
		return
	}
	id := strings.TrimSpace(agentID)
	if id == "" {
		id = Leader
	}
	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil {
			return nil
		}
		if costUSD > 0 {
			a.CostUSD += costUSD
		}
		if isMainChat {
			if u.TotalTokens > 0 {
				a.ContextTokens = u.TotalTokens
			} else if u.PromptTokens > 0 {
				a.ContextTokens = u.PromptTokens + u.CompletionTokens
			}
			if u.PromptTokens > 0 {
				a.LastPromptTokens = u.PromptTokens
				a.LastCacheHitTokens = u.EffectiveCacheHitTokens()
			}
			if ctxWindow > 0 {
				a.ContextWindow = ctxWindow
			}
		}
		return nil
	})
}

func (e *Engine) engineHandleModel(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}
	rawModel := strings.TrimSpace(req.Text)
	if rawModel == "" {
		return Snapshot{}, errors.New("ultra model: model ID is required")
	}
	rawEffort := strings.TrimSpace(req.Name)
	if rawEffort != "" {
		if _, ok := policyValidEfforts[strings.ToLower(rawEffort)]; !ok {
			return Snapshot{}, fmt.Errorf("ultra model: invalid effort %q (valid: off, low, medium, high, xhigh, max)", rawEffort)
		}
		rawEffort = llm.NormalizeEffort(rawEffort)
	}
	normModel := llm.NormalizeModelID(rawModel)
	ts := now()

	if err := e.store.Update(func(st *State) error {
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra model: agent %q not found", targetID)
		}
		a.Model = normModel
		if rawEffort != "" {
			a.Effort = rawEffort
		}
		if a.Effort == "" {
			a.Effort = e.policy.Effort
		}
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: fmt.Sprintf("Switched model to %s (thinking: %s)", normModel, a.Effort),
			At:   ts,
		})
		return nil
	}); err != nil {
		return Snapshot{}, err
	}
	snap, err := e.store.Snapshot()
	if err != nil {
		return Snapshot{}, err
	}
	e.live.splice(&snap)
	return snap, nil
}

func (e *Engine) engineHandleEffort(req Request) (Snapshot, error) {
	targetID := strings.TrimSpace(req.AgentID)
	if targetID == "" {
		targetID = Leader
	}
	rawEffort := strings.ToLower(strings.TrimSpace(req.Text))
	if rawEffort == "none" {
		rawEffort = "off"
	}
	if _, ok := policyValidEfforts[rawEffort]; !ok {
		return Snapshot{}, fmt.Errorf("ultra effort: invalid effort %q (valid: off, low, medium, high, xhigh, max)", req.Text)
	}
	normEffort := llm.NormalizeEffort(rawEffort)
	ts := now()

	if err := e.store.Update(func(st *State) error {
		a := st.Agents[targetID]
		if a == nil {
			return fmt.Errorf("ultra effort: agent %q not found", targetID)
		}
		a.Effort = normEffort
		a.Updated = ts
		a.Transcript = append(a.Transcript, Line{
			Kind: "status",
			Text: fmt.Sprintf("Switched thinking effort to %s", normEffort),
			At:   ts,
		})
		return nil
	}); err != nil {
		return Snapshot{}, err
	}
	snap, err := e.store.Snapshot()
	if err != nil {
		return Snapshot{}, err
	}
	e.live.splice(&snap)
	return snap, nil
}

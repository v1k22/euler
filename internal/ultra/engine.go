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
	"time"

	"euler/internal/bgjob"
	"euler/internal/llm"
)

type ultraBgJobMeta struct {
	jobID   string
	agentID string
	taskID  string
	command string
	pid     int
	logPath string
}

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

	bgMu       sync.Mutex
	bgMgr      *bgjob.Manager
	bgJobs     map[string]ultraBgJobMeta
	bgWatching bool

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
		bgMgr:             bgjob.NewManager(""),
		bgJobs:            make(map[string]ultraBgJobMeta),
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
	e.engineStartBgWatcher()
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

	e.bgMu.Lock()
	bgMgr := e.bgMgr
	e.bgJobs = nil
	e.bgMu.Unlock()
	if bgMgr != nil {
		bgMgr.Close()
	}

	e.live.clearAll()
	return nil
}

func (e *Engine) engineStartBgWatcher() {
	e.bgMu.Lock()
	if e.bgWatching || e.bgMgr == nil {
		e.bgMu.Unlock()
		return
	}
	e.bgWatching = true
	mgr := e.bgMgr
	e.bgMu.Unlock()

	e.engineWG.Add(1)
	go func() {
		defer e.engineWG.Done()
		for {
			select {
			case <-e.engineCtx.Done():
				return
			case job := <-mgr.CompletedCh():
				e.engineHandleBgJobDone(job)
			}
		}
	}()
}

func (e *Engine) engineStartBgJob(agentID, taskID, workDir, command string) (bgjob.Job, error) {
	if e == nil {
		return bgjob.Job{}, errors.New("ultra engine is nil")
	}
	e.bgMu.Lock()
	if e.bgMgr == nil {
		e.bgMgr = bgjob.NewManager("")
	}
	if e.bgJobs == nil {
		e.bgJobs = make(map[string]ultraBgJobMeta)
	}
	mgr := e.bgMgr
	needWatch := !e.bgWatching && e.engineCtx != nil
	e.bgMu.Unlock()

	if needWatch {
		e.engineStartBgWatcher()
	}

	job, err := mgr.StartWithOptions(command, bgjob.StartOptions{
		Dir: workDir,
		Env: shellChildEnv(),
	})
	if err != nil {
		return bgjob.Job{}, err
	}

	e.bgMu.Lock()
	if e.bgJobs == nil {
		e.bgJobs = make(map[string]ultraBgJobMeta)
	}
	e.bgJobs[job.ID] = ultraBgJobMeta{
		jobID:   job.ID,
		agentID: agentID,
		taskID:  taskID,
		command: command,
		pid:     job.PID,
		logPath: job.LogPath,
	}
	e.bgMu.Unlock()
	return job, nil
}

func (e *Engine) engineHandleBgJobDone(job bgjob.Job) {
	if e == nil || e.store == nil {
		return
	}
	e.bgMu.Lock()
	meta, ok := e.bgJobs[job.ID]
	if ok {
		delete(e.bgJobs, job.ID)
	}
	e.bgMu.Unlock()
	if !ok || strings.TrimSpace(meta.agentID) == "" {
		return
	}

	ts := now()
	shouldWake := false
	_ = e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)
		ag := st.Agents[meta.agentID]
		if ag == nil || ag.Status == "cancelled" || ag.Status == "failed" {
			return nil
		}
		if meta.taskID != "" && ag.TaskID != "" && ag.TaskID != meta.taskID {
			return nil
		}
		env := Envelope{
			ID:     newID(),
			From:   "background",
			To:     ag.ID,
			TaskID: meta.taskID,
			Kind:   "bg_done",
			Text:   fmt.Sprintf("Background bash command finished:\n\n%s", job.FormatResultForLLM()),
			At:     ts,
		}
		ag.Inbox = append(ag.Inbox, env)
		st.Messages = append(st.Messages, env)

		switch ag.Status {
		case "waiting_peer", "idle", "completed":
			ag.Status = "queued"
			ag.Updated = ts
			if meta.taskID != "" {
				if t := st.Tasks[meta.taskID]; t != nil && t.Owner == ag.ID && t.Status == "waiting_peer" {
					t.Status = "running"
				}
			}
			shouldWake = true
		case "running", "queued", "waiting_resource":
			ag.Updated = ts
			shouldWake = true
		default:
			// paused / waiting_user / recovery: durably queued without waking.
		}
		return nil
	})

	if shouldWake {
		collabWake(e, meta.agentID)
	}
}

func (e *Engine) engineActiveBgJobsFor(agentID, taskID string) []ultraBgJobMeta {
	if e == nil || strings.TrimSpace(agentID) == "" {
		return nil
	}
	e.bgMu.Lock()
	defer e.bgMu.Unlock()
	var out []ultraBgJobMeta
	for _, meta := range e.bgJobs {
		if meta.agentID != agentID {
			continue
		}
		if taskID != "" && meta.taskID != "" && meta.taskID != taskID {
			continue
		}
		out = append(out, meta)
	}
	slices.SortFunc(out, func(a, b ultraBgJobMeta) int {
		return strings.Compare(a.jobID, b.jobID)
	})
	return out
}

func (e *Engine) engineKillBgJobsFor(agentID string) {
	if e == nil || strings.TrimSpace(agentID) == "" {
		return
	}
	e.bgMu.Lock()
	mgr := e.bgMgr
	var killIDs []string
	for id, meta := range e.bgJobs {
		if meta.agentID == agentID {
			killIDs = append(killIDs, id)
			delete(e.bgJobs, id)
		}
	}
	e.bgMu.Unlock()

	if mgr == nil {
		return
	}
	for _, id := range killIDs {
		mgr.Kill(id)
	}
}

func (e *Engine) engineRestoreStatusFor(st *State, a *Agent) (string, bool) {
	next, wake := engineRestoreStatus(st, a)
	if next == "idle" && !wake && len(e.engineActiveBgJobsFor(a.ID, a.TaskID)) > 0 {
		return "waiting_peer", false
	}
	return next, wake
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
		slot.done = make(chan struct{})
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

func engineResolveAgentRef(st *State, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Leader, nil
	}
	if st == nil || st.Agents == nil {
		return "", fmt.Errorf("ultra engine: agent %q not found", ref)
	}
	if _, ok := st.Agents[ref]; ok {
		return ref, nil
	}
	var matches []string
	for id, a := range st.Agents {
		if a == nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a.Name), ref) {
			matches = append(matches, id)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ultra engine: agent name %q is ambiguous (%s); use exact agent ID", ref, strings.Join(matches, ", "))
	}
	return "", fmt.Errorf("ultra engine: agent %q not found", ref)
}

func engineCollectSubtreeIDs(st *State, rootID string, includeSelf bool) []string {
	if st == nil || st.Agents == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	var walk func(parentID string)
	walk = func(parentID string) {
		for id, a := range st.Agents {
			if a == nil || a.Parent != parentID {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
			walk(id)
		}
	}
	if includeSelf {
		seen[rootID] = struct{}{}
		out = append(out, rootID)
	}
	walk(rootID)
	return out
}

func (e *Engine) engineHandlePause(req Request) (Snapshot, error) {
	rawTarget := strings.TrimSpace(req.AgentID)
	if rawTarget == "" {
		rawTarget = Leader
	}

	ts := now()
	var cancelChatIDs []string
	var pausedIDs []string

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)

		var targetIDs []string
		isAll := strings.EqualFold(rawTarget, "all")
		if isAll {
			for id, a := range st.Agents {
				if a == nil || id == Leader || engineIsTerminalStatus(a.Status) || a.Status == "paused" {
					continue
				}
				targetIDs = append(targetIDs, id)
			}
		} else {
			rootID, err := engineResolveAgentRef(st, rawTarget)
			if err != nil {
				return err
			}
			root := st.Agents[rootID]
			if engineIsTerminalStatus(root.Status) {
				return fmt.Errorf("ultra engine: cannot pause agent %q in status %q", rootID, root.Status)
			}
			// Pausing a Senior recursively pauses its active Junior descendants.
			// Pausing Leader directly pauses Leader only (use "all" to pause workers).
			if root.Role == "senior" {
				targetIDs = engineCollectSubtreeIDs(st, rootID, true)
			} else {
				targetIDs = []string{rootID}
			}
		}

		for _, id := range targetIDs {
			a := st.Agents[id]
			if a == nil || engineIsTerminalStatus(a.Status) || a.Status == "paused" {
				continue
			}
			if a.Status == "running" || a.Status == "waiting_resource" {
				cancelChatIDs = append(cancelChatIDs, id)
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
			pausedIDs = append(pausedIDs, id)
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	for _, id := range pausedIDs {
		e.live.clear(id)
	}
	for _, id := range cancelChatIDs {
		// Cancel in-flight LLM call; let any already-started tool checkpoint cleanly.
		e.engineCancelWorker(id, true)
	}
	// Wake any agents blocked in waiting_resource so leaseAcquire observes "paused" immediately.
	if len(pausedIDs) > 0 {
		globalLeaseHub.broadcast(e.store)
	}
	return e.store.Snapshot()
}

func (e *Engine) engineHandleResume(req Request) (Snapshot, error) {
	rawTarget := strings.TrimSpace(req.AgentID)
	if rawTarget == "" {
		rawTarget = Leader
	}

	var wakeIDs []string
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)

		var targetIDs []string
		isAll := strings.EqualFold(rawTarget, "all")
		if isAll {
			for id, a := range st.Agents {
				if a == nil || a.Status != "paused" {
					continue
				}
				targetIDs = append(targetIDs, id)
			}
		} else {
			rootID, err := engineResolveAgentRef(st, rawTarget)
			if err != nil {
				return err
			}
			root := st.Agents[rootID]
			if engineIsTerminalStatus(root.Status) {
				return fmt.Errorf("ultra engine: cannot resume agent %q in status %q", rootID, root.Status)
			}
			if root.Role == "senior" {
				targetIDs = engineCollectSubtreeIDs(st, rootID, true)
			} else {
				targetIDs = []string{rootID}
			}
		}

		for _, id := range targetIDs {
			a := st.Agents[id]
			if a == nil || (a.Status != "paused" && a.Status != "recovery") {
				continue
			}
			if engineHasRecoveryLease(st, a.ID) || (a.Status == "recovery" && engineHasRetainedLease(st, a.ID)) {
				if isAll {
					continue
				}
				return fmt.Errorf("ultra engine: agent %q has a retained recovery lease; reconcile or cancel before resuming", a.ID)
			}

			nextStatus, wake := e.engineRestoreStatusFor(st, a)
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
			if wake {
				wakeIDs = append(wakeIDs, id)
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

func (e *Engine) engineHandleCancel(req Request) (Snapshot, error) {
	rawTarget := strings.TrimSpace(req.AgentID)
	if rawTarget == "" {
		rawTarget = Leader
	}

	ts := now()
	var cancelledIDs []string
	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)

		var targetIDs []string
		if strings.EqualFold(rawTarget, "all") {
			for id, a := range st.Agents {
				if a == nil || id == Leader || engineIsTerminalStatus(a.Status) {
					continue
				}
				targetIDs = append(targetIDs, id)
			}
		} else {
			rootID, err := engineResolveAgentRef(st, rawTarget)
			if err != nil {
				return err
			}
			root := st.Agents[rootID]
			if root.Role == "senior" {
				targetIDs = engineCollectSubtreeIDs(st, rootID, true)
			} else {
				targetIDs = []string{rootID}
			}
		}

		for _, id := range targetIDs {
			a := st.Agents[id]
			if a == nil {
				continue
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

			for _, q := range st.Questions {
				if q != nil && q.AgentID == a.ID && strings.TrimSpace(q.Answer) == "" {
					q.Answer = "[cancelled]"
				}
			}
			cancelledIDs = append(cancelledIDs, id)
		}
		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	// Cancel running worker goroutines & subprocesses FIRST so they terminate
	// and release leases cleanly before we sweep any remaining stale leases.
	for _, id := range cancelledIDs {
		e.live.clear(id)
		e.engineKillBgJobsFor(id)
	}
	globalLeaseHub.broadcast(e.store)
	waitBudget := shellKillGrace + 500*time.Millisecond
	for _, id := range cancelledIDs {
		e.engineCancelWorkerAndWait(id, false, waitBudget)
	}

	// Safe lease cleanup: only remove leases with no live local process;
	// quarantine any unconfirmed live PID or remote host lease into recovery.
	if len(cancelledIDs) > 0 {
		cancelSet := make(map[string]struct{}, len(cancelledIDs))
		for _, id := range cancelledIDs {
			cancelSet[id] = struct{}{}
		}
		_ = e.store.Update(func(st *State) error {
			for k, l := range st.Leases {
				if l == nil {
					continue
				}
				if _, ok := cancelSet[l.Owner]; !ok {
					continue
				}
				if l.PID > 0 && leaseProcessGroupAlive(l.PID) {
					l.Status = leaseStatusRecovery
					l.Updated = now()
					continue
				}
				delete(st.Leases, k)
			}
			return nil
		})
		globalLeaseHub.broadcast(e.store)
	}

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
	e.engineCancelWorkerAndWait(id, chatOnly, 0)
}

func (e *Engine) engineCancelWorkerAndWait(id string, chatOnly bool, waitTimeout time.Duration) {
	e.engineMu.Lock()
	slot := e.engineWorkers[id]
	var cancel context.CancelFunc
	var done chan struct{}
	if slot != nil {
		done = slot.done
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
	if !chatOnly && done != nil && waitTimeout > 0 {
		select {
		case <-done:
		case <-time.After(waitTimeout):
		}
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
		a.LLMCalls++
		if u.PromptTokens > 0 {
			a.TotalInputTokens += u.PromptTokens
			a.TotalCachedTokens += u.EffectiveCacheHitTokens()
		}
		if u.CompletionTokens > 0 {
			a.TotalOutputTokens += u.CompletionTokens
		}
		if a.TaskID != "" {
			if t := st.Tasks[a.TaskID]; t != nil {
				if costUSD > 0 {
					t.CostUSD += costUSD
				}
				t.LLMCalls++
			}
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

func (e *Engine) engineRecordTelemetry(agentID string, inferenceMS, toolMS, leaseWaitMS int64, toolDelta int) {
	if e == nil || e.store == nil || e.engineIsClosed() {
		return
	}
	if inferenceMS <= 0 && toolMS <= 0 && leaseWaitMS <= 0 && toolDelta <= 0 {
		return
	}
	id := strings.TrimSpace(agentID)
	if id == "" {
		return
	}
	_ = e.store.Update(func(st *State) error {
		a := st.Agents[id]
		if a == nil {
			return nil
		}
		if inferenceMS > 0 {
			a.InferenceMS += inferenceMS
		}
		if toolMS > 0 {
			a.ToolMS += toolMS
		}
		if leaseWaitMS > 0 {
			a.LeaseWaitMS += leaseWaitMS
		}
		if toolDelta > 0 {
			a.ToolCalls += toolDelta
			if a.TaskID != "" {
				if t := st.Tasks[a.TaskID]; t != nil {
					t.ToolCalls += toolDelta
				}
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

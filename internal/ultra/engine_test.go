package ultra

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"euler/internal/llm"
)

type engineTestPlanner struct {
	mu          sync.Mutex
	chatFn      func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error)
	compactFn   func(ctx context.Context, a Agent) ([]llm.Message, error)
	chatCalls   int
	compactRuns int
}

func (p *engineTestPlanner) Chat(ctx context.Context, a Agent, system string, tools []llm.Tool, onText func(string)) (llm.Message, error) {
	p.mu.Lock()
	p.chatCalls++
	fn := p.chatFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, a, system, tools)
	}
	return llm.Message{Role: "assistant", Content: "ok"}, nil
}

func (p *engineTestPlanner) Route(ctx context.Context, request string, candidates []Agent) (string, error) {
	if len(candidates) > 0 {
		return candidates[0].ID, nil
	}
	return "", nil
}

func (p *engineTestPlanner) Compact(ctx context.Context, a Agent) ([]llm.Message, error) {
	p.mu.Lock()
	p.compactRuns++
	fn := p.compactFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, a)
	}
	return []llm.Message{{Role: "user", Content: "compacted summary"}}, nil
}

func engineTestInstallNoopHooks(e *Engine) {
	e.workerSystemFn = func(a Agent) string { return "system:" + a.ID }
	e.workerToolsFn = func(a Agent) []llm.Tool { return nil }
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		return "ok", false, nil
	}
	e.workerFinishFn = func(a Agent, answer string) error {
		return e.store.Update(func(st *State) error {
			cur := st.Agents[a.ID]
			if cur == nil {
				return nil
			}
			cur.Pending = nil
			if cur.Role == Leader {
				cur.Status = "idle"
			} else {
				cur.Status = "completed"
				if cur.TaskID != "" {
					if t := st.Tasks[cur.TaskID]; t != nil && t.Owner == cur.ID {
						t.Status = "completed"
						t.Report = answer
					}
				}
			}
			return nil
		})
	}
}

func engineTestWaitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition after %v", timeout)
}

func engineTestAgentByID(t *testing.T, store *Store, id string) Agent {
	t.Helper()
	var out Agent
	var found bool
	if err := store.View(func(st *State) error {
		if a := st.Agents[id]; a != nil {
			out = workerCloneAgent(a)
			found = true
		}
		return nil
	}); err != nil {
		t.Fatalf("store.View: %v", err)
	}
	if !found {
		t.Fatalf("agent %q not found", id)
	}
	return out
}

func TestEngineInitLeaderAndCanonicalCwd(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	realDir := t.TempDir()
	realCanon, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	linkDir := filepath.Join(t.TempDir(), "proj-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	e, err := NewEngine(store, Policy{}, &engineTestPlanner{}, linkDir)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	snap, err := e.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if snap.Project != realCanon {
		t.Fatalf("Project = %q, want canonical %q", snap.Project, realCanon)
	}
	if len(snap.Agents) != 1 || snap.Agents[0].ID != Leader {
		t.Fatalf("unexpected agents: %+v", snap.Agents)
	}
	leader := snap.Agents[0]
	if leader.Role != Leader || leader.Status != "idle" || leader.Path != realCanon || leader.Project != realCanon {
		t.Fatalf("unexpected leader bindings: %+v", leader)
	}
	if leader.Model != DefaultModel {
		t.Fatalf("leader.Model = %q, want %q", leader.Model, DefaultModel)
	}

	// Nil store and non-existent cwd must fail.
	if _, err := NewEngine(nil, Policy{}, nil, realDir); err == nil {
		t.Fatal("expected error for nil store")
	}
	if _, err := NewEngine(store, Policy{}, nil, filepath.Join(realDir, "does-not-exist")); err == nil {
		t.Fatal("expected error for nonexistent cwd")
	}
}

func TestEngineProjectSwitchAndNoRetarget(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirC := t.TempDir()
	canonA, _ := filepath.EvalSymlinks(dirA)
	canonB, _ := filepath.EvalSymlinks(dirB)
	canonC, _ := filepath.EvalSymlinks(dirC)

	policy := Policy{
		Projects: map[string]string{
			"backend": dirB,
		},
	}

	chatStarted := make(chan struct{})
	releaseChat := make(chan struct{})
	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if a.ID == Leader && strings.Contains(a.History[len(a.History)-1].Content, "hold") {
				close(chatStarted)
				<-releaseChat
			}
			return llm.Message{Role: "assistant", Content: "done"}, nil
		},
	}

	e, err := NewEngine(store, policy, planner, dirA)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// Create a senior bound to dirA.
	snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "sec", Text: "security"})
	if err != nil {
		t.Fatalf("create senior: %v", err)
	}
	var seniorID string
	for _, a := range snap.Agents {
		if a.Role == "senior" {
			seniorID = a.ID
		}
	}

	// Relative and nonexistent project paths must fail.
	if _, err := e.Handle(context.Background(), Request{Op: "project", Project: "relative/dir"}); err == nil {
		t.Fatal("expected error for relative project path")
	}
	if _, err := e.Handle(context.Background(), Request{Op: "project", Project: filepath.Join(dirA, "missing")}); err == nil {
		t.Fatal("expected error for missing directory")
	}

	// Switch to registered project name "backend" while Leader is idle.
	snap, err = e.Handle(context.Background(), Request{Op: "project", Project: "backend"})
	if err != nil {
		t.Fatalf("project switch backend: %v", err)
	}
	if snap.Project != "backend" {
		t.Fatalf("snap.Project = %q, want backend", snap.Project)
	}
	leader := engineTestAgentByID(t, store, Leader)
	if leader.Project != "backend" || leader.Path != canonB {
		t.Fatalf("idle leader not updated: project=%q path=%q", leader.Project, leader.Path)
	}
	// Existing senior must NOT be retargeted!
	senior := engineTestAgentByID(t, store, seniorID)
	if senior.Project != canonA || senior.Path != canonA {
		t.Fatalf("senior was unexpectedly retargeted: project=%q path=%q", senior.Project, senior.Path)
	}

	// Now start an active turn on Leader and switch project mid-turn -> Leader must NOT retarget mid-turn.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "hold"}); err != nil {
		t.Fatalf("prompt hold: %v", err)
	}
	<-chatStarted

	snap, err = e.Handle(context.Background(), Request{Op: "project", Project: dirC})
	if err != nil {
		t.Fatalf("project switch dirC: %v", err)
	}
	if snap.Project != canonC {
		t.Fatalf("snap.Project = %q, want %q", snap.Project, canonC)
	}
	leader = engineTestAgentByID(t, store, Leader)
	if leader.Project != "backend" || leader.Path != canonB {
		t.Fatalf("active leader was retargeted mid-turn: project=%q path=%q", leader.Project, leader.Path)
	}

	close(releaseChat)
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return engineTestAgentByID(t, store, Leader).Status == "idle"
	})

	// Next prompt on idle Leader picks up the new project dirC.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "next"}); err != nil {
		t.Fatalf("prompt next: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "idle" && len(a.History) >= 4
	})
	leader = engineTestAgentByID(t, store, Leader)
	if leader.Project != canonC || leader.Path != canonC {
		t.Fatalf("leader did not pick up new project on next turn: project=%q path=%q", leader.Project, leader.Path)
	}
}

func TestEngineCreateManualAgents(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	dirA := t.TempDir()
	dirB := t.TempDir()
	canonB, _ := filepath.EvalSymlinks(dirB)

	policy := Policy{
		Projects: map[string]string{"web": dirB},
		Hosts:    []string{"gpu-1"},
	}
	e, err := NewEngine(store, policy, &engineTestPlanner{}, dirA)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	// Create Senior with explicit project and host.
	snap, err := e.Handle(context.Background(), Request{
		Op:      "create",
		Name:    "frontend-lead",
		Text:    "React & TypeScript",
		Project: "web",
		Host:    "gpu-1",
	})
	if err != nil {
		t.Fatalf("create senior: %v", err)
	}
	var senior Agent
	for _, a := range snap.Agents {
		if a.Name == "frontend-lead" {
			senior = a
		}
	}
	if senior.ID == "" || senior.Role != "senior" || senior.Parent != Leader || senior.Summary != "React & TypeScript" || senior.Project != "web" || senior.Path != canonB || senior.Host != "gpu-1" {
		t.Fatalf("unexpected senior: %+v", senior)
	}

	// Create Junior under Senior; should inherit Senior's project, path, and host.
	snap, err = e.Handle(context.Background(), Request{
		Op:     "create",
		Name:   "css-helper",
		Parent: senior.ID,
		Text:   "CSS styling",
	})
	if err != nil {
		t.Fatalf("create junior: %v", err)
	}
	var junior Agent
	for _, a := range snap.Agents {
		if a.Name == "css-helper" {
			junior = a
		}
	}
	if junior.ID == "" || junior.Role != "junior" || junior.Parent != senior.ID || junior.Project != "web" || junior.Path != canonB || junior.Host != "gpu-1" {
		t.Fatalf("unexpected junior: %+v", junior)
	}

	// Creating Junior under another Junior must fail.
	if _, err := e.Handle(context.Background(), Request{Op: "create", Name: "sub", Parent: junior.ID}); err == nil {
		t.Fatal("expected error creating junior under junior")
	}
	// Unknown host must fail.
	if _, err := e.Handle(context.Background(), Request{Op: "create", Name: "badhost", Host: "unknown-box"}); err == nil {
		t.Fatal("expected error for unknown host")
	}
	// Reserved name "leader" must fail.
	if _, err := e.Handle(context.Background(), Request{Op: "create", Name: "leader"}); err == nil {
		t.Fatal("expected error for reserved leader name")
	}
}

func TestEngineReadOnlyPrefixAndFlag(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var observedLeaderRO atomic.Bool
	var observedSecondRO atomic.Bool
	var callNum atomic.Int32

	planner := &engineTestPlanner{}
	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	planner.chatFn = func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
		n := callNum.Add(1)
		if a.ID == Leader {
			var ro bool
			_ = store.View(func(st *State) error {
				if a.TaskID != "" && st.Tasks[a.TaskID] != nil {
					ro = st.Tasks[a.TaskID].ReadOnly
				}
				return nil
			})
			if n == 1 {
				observedLeaderRO.Store(ro)
			} else if n == 2 {
				observedSecondRO.Store(ro)
			}
		}
		return llm.Message{Role: "assistant", Content: "inspected"}, nil
	}

	// Turn 1: READONLY prefix on Leader creates scratch task with ReadOnly=true.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "READONLY inspect git status"}); err != nil {
		t.Fatalf("prompt readonly: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return callNum.Load() >= 1 && engineTestAgentByID(t, store, Leader).Status == "idle"
	})
	if !observedLeaderRO.Load() {
		t.Fatal("expected Leader scratch task ReadOnly=true during READONLY turn")
	}
	if tid := engineTestAgentByID(t, store, Leader).TaskID; tid != "" {
		t.Fatalf("expected Leader scratch TaskID cleared after turn, got %q", tid)
	}

	// Turn 2: Normal prompt on Leader must NOT be stuck in READONLY.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "Readonly mode works, now edit foo.go"}); err != nil {
		t.Fatalf("prompt normal: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return callNum.Load() >= 2 && engineTestAgentByID(t, store, Leader).Status == "idle"
	})
	if observedSecondRO.Load() {
		t.Fatal("normal prompt should not inherit READONLY from previous Leader turn")
	}

	// Existing senior task: prompting with READONLY enforces ReadOnly=true on the existing task!
	snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "builder"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var seniorID string
	for _, a := range snap.Agents {
		if a.Role == "senior" {
			seniorID = a.ID
		}
	}
	taskID := "task-existing"
	if err := store.Update(func(st *State) error {
		st.Tasks[taskID] = &Task{
			ID:       taskID,
			Title:    "Build feature",
			Owner:    seniorID,
			Project:  st.Project,
			Status:   "running",
			ReadOnly: false,
			Started:  now(),
			Members:  []string{seniorID},
		}
		st.Agents[seniorID].TaskID = taskID
		st.Agents[seniorID].Status = "waiting_peer"
		return nil
	}); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: seniorID, Text: "READONLY: stop writing and inspect only"}); err != nil {
		t.Fatalf("prompt senior readonly: %v", err)
	}
	var taskRO bool
	_ = store.View(func(st *State) error {
		taskRO = st.Tasks[taskID].ReadOnly
		return nil
	})
	if !taskRO {
		t.Fatal("expected existing worker task ReadOnly=true after READONLY prompt")
	}
}

func TestEngineAnswerQuestionExactlyOnceAndNotifySenior(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	var juniorSawAnswer atomic.Bool
	var seniorSawDecision atomic.Bool

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			last := a.History[len(a.History)-1].Content
			if a.Role == "junior" && strings.Contains(last, "Use PostgreSQL") {
				juniorSawAnswer.Store(true)
			}
			if a.Role == "senior" && strings.Contains(last, "Use PostgreSQL") {
				seniorSawDecision.Store(true)
			}
			return llm.Message{Role: "assistant", Content: "noted"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// Seed Senior (waiting_peer), Junior (waiting_user), Task, and Question.
	seniorID := "senior-1"
	juniorID := "junior-1"
	taskID := "task-db"
	qID := "q-db"

	if err := store.Update(func(st *State) error {
		st.Agents[seniorID] = &Agent{
			ID:      seniorID,
			Name:    "arch",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  taskID,
			Status:  "waiting_peer",
			Project: st.Project,
			Path:    st.Project,
			Model:   DefaultModel,
			Updated: now(),
		}
		st.Agents[juniorID] = &Agent{
			ID:      juniorID,
			Name:    "impl",
			Role:    "junior",
			Parent:  seniorID,
			TaskID:  taskID,
			Status:  "waiting_user",
			Project: st.Project,
			Path:    st.Project,
			Model:   DefaultModel,
			Updated: now(),
		}
		st.Tasks[taskID] = &Task{
			ID:      taskID,
			Title:   "Pick database",
			Owner:   seniorID,
			Project: st.Project,
			Status:  "running",
			Started: now(),
			Members: []string{seniorID, juniorID},
		}
		st.Questions[qID] = &Question{
			ID:      qID,
			AgentID: juniorID,
			TaskID:  taskID,
			Text:    "Which database?",
			Options: []string{"PostgreSQL", "SQLite"},
			At:      now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	snap, err := e.Handle(context.Background(), Request{Op: "answer", ID: qID, Text: "Use PostgreSQL"})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if len(snap.Questions) != 0 {
		t.Fatalf("expected 0 unanswered questions after answer, got %+v", snap.Questions)
	}

	// Answering a second time MUST fail (exactly once).
	if _, err := e.Handle(context.Background(), Request{Op: "answer", ID: qID, Text: "Actually SQLite"}); err == nil {
		t.Fatal("expected error answering question twice")
	}

	engineTestWaitFor(t, 3*time.Second, func() bool {
		return juniorSawAnswer.Load() && seniorSawDecision.Load()
	})

	// Task board should also record the decision.
	var boardHasDecision bool
	_ = store.View(func(st *State) error {
		for _, entry := range st.Tasks[taskID].Board {
			if entry.Kind == "decision" && strings.Contains(entry.Text, "Use PostgreSQL") {
				boardHasDecision = true
			}
		}
		return nil
	})
	if !boardHasDecision {
		t.Fatal("expected decision recorded on task board")
	}
}

func TestEnginePauseResumeDuringWorkAndQuestion(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	firstChatStarted := make(chan struct{})
	var chatAttempts atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			attempt := chatAttempts.Add(1)
			if attempt == 1 {
				close(firstChatStarted)
				<-ctx.Done()
				return llm.Message{}, ctx.Err()
			}
			return llm.Message{Role: "assistant", Content: "resumed answer"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// 1. Pause during in-flight Chat, then resume -> should complete without duplicating user message.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "work on feature"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	<-firstChatStarted

	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: Leader}); err != nil {
		t.Fatalf("pause: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return engineTestAgentByID(t, store, Leader).Status == "paused"
	})

	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: Leader}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return engineTestAgentByID(t, store, Leader).Status == "idle" && chatAttempts.Load() >= 2
	})

	leader := engineTestAgentByID(t, store, Leader)
	userMsgs := 0
	for _, m := range leader.History {
		if m.Role == "user" {
			userMsgs++
		}
	}
	if userMsgs != 1 {
		t.Fatalf("expected exactly 1 user message in history after pause/resume, got %d: %+v", userMsgs, leader.History)
	}

	// 2. Pause during waiting_user: resume before answer restores waiting_user; answer while paused keeps paused until resume.
	qID := "q-pause"
	workerID := "senior-q"
	if err := store.Update(func(st *State) error {
		st.Agents[workerID] = &Agent{
			ID:      workerID,
			Name:    "qworker",
			Role:    "senior",
			Parent:  Leader,
			Status:  "waiting_user",
			Project: st.Project,
			Path:    st.Project,
			Model:   DefaultModel,
			Updated: now(),
		}
		st.Questions[qID] = &Question{
			ID:      qID,
			AgentID: workerID,
			Text:    "Confirm deploy?",
			At:      now(),
		}
		return nil
	}); err != nil {
		t.Fatalf("seed question worker: %v", err)
	}

	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: workerID}); err != nil {
		t.Fatalf("pause waiting_user: %v", err)
	}
	if st := engineTestAgentByID(t, store, workerID).Status; st != "paused" {
		t.Fatalf("status = %q, want paused", st)
	}
	// Resume BEFORE answer -> restores waiting_user.
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: workerID}); err != nil {
		t.Fatalf("resume waiting_user: %v", err)
	}
	if st := engineTestAgentByID(t, store, workerID).Status; st != "waiting_user" {
		t.Fatalf("status = %q, want waiting_user", st)
	}

	// Pause again, answer while paused -> stays paused until resumed!
	if _, err := e.Handle(context.Background(), Request{Op: "pause", AgentID: workerID}); err != nil {
		t.Fatalf("pause again: %v", err)
	}
	if _, err := e.Handle(context.Background(), Request{Op: "answer", ID: qID, Text: "Yes deploy"}); err != nil {
		t.Fatalf("answer while paused: %v", err)
	}
	if st := engineTestAgentByID(t, store, workerID).Status; st != "paused" {
		t.Fatalf("status after answer while paused = %q, want paused", st)
	}
	if _, err := e.Handle(context.Background(), Request{Op: "resume", AgentID: workerID}); err != nil {
		t.Fatalf("resume after answer: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		return engineTestAgentByID(t, store, workerID).Status == "completed"
	})
}

func TestEngineCancelAndLeaderAvailability(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	seniorStarted := make(chan struct{})
	seniorCancelled := make(chan struct{})

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if a.Role == "senior" {
				close(seniorStarted)
				<-ctx.Done()
				close(seniorCancelled)
				return llm.Message{}, ctx.Err()
			}
			return llm.Message{Role: "assistant", Content: "leader responsive"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	snap, err := e.Handle(context.Background(), Request{Op: "create", Name: "slow-senior"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	var seniorID string
	for _, a := range snap.Agents {
		if a.Role == "senior" {
			seniorID = a.ID
		}
	}

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", AgentID: seniorID, Text: "long task"}); err != nil {
		t.Fatalf("prompt senior: %v", err)
	}
	<-seniorStarted

	// While senior is blocked in work, Leader MUST remain fully available!
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "quick question for leader"}); err != nil {
		t.Fatalf("prompt leader: %v", err)
	}
	engineTestWaitFor(t, 3*time.Second, func() bool {
		a := engineTestAgentByID(t, store, Leader)
		return a.Status == "idle" && len(a.History) >= 2
	})

	// Cancel senior -> aborts in-flight work, marks cancelled.
	if _, err := e.Handle(context.Background(), Request{Op: "cancel", AgentID: seniorID}); err != nil {
		t.Fatalf("cancel senior: %v", err)
	}
	select {
	case <-seniorCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for senior worker context cancellation")
	}
	if st := engineTestAgentByID(t, store, seniorID).Status; st != "cancelled" {
		t.Fatalf("senior status = %q, want cancelled", st)
	}
}

func TestEngineAutoEvictionAndGC(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	e, err := NewEngine(store, Policy{MaxSessions: 2}, &engineTestPlanner{}, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	defer e.Close()

	// Seed a senior and two finished juniors (total 4 agents > MaxSessions=2).
	if err := store.Update(func(st *State) error {
		st.Agents["senior-1"] = &Agent{ID: "senior-1", Name: "s1", Role: "senior", Parent: Leader, Status: "idle", Project: st.Project, Path: st.Project, Updated: 100}
		st.Agents["j-old"] = &Agent{ID: "j-old", Name: "j1", Role: "junior", Parent: "senior-1", Status: "completed", Project: st.Project, Path: st.Project, Updated: 10}
		st.Agents["j-new"] = &Agent{ID: "j-new", Name: "j2", Role: "junior", Parent: "senior-1", Status: "completed", Project: st.Project, Path: st.Project, Updated: 20}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	snap, err := e.Handle(context.Background(), Request{Op: "gc"})
	if err != nil {
		t.Fatalf("gc: %v", err)
	}
	if len(snap.Agents) != 2 {
		t.Fatalf("expected 2 agents after gc (leader + senior-1), got %d: %+v", len(snap.Agents), snap.Agents)
	}
}

func TestEngineUnsupportedOps(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	e, err := NewEngine(store, Policy{}, &engineTestPlanner{}, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	for _, op := range []string{"stop", "bogus", ""} {
		if _, err := e.Handle(context.Background(), Request{Op: op}); err == nil {
			t.Fatalf("expected error for op %q", op)
		}
	}
}

func TestEngineRecoverJobsOnStartup(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	cwd := t.TempDir()
	canon, _ := filepath.EvalSymlinks(cwd)

	// Seed pre-crash persisted state BEFORE NewEngine starts.
	if err := store.Update(func(st *State) error {
		st.Project = canon
		st.Agents[Leader] = &Agent{ID: Leader, Name: Leader, Role: Leader, Status: "idle", Project: canon, Path: canon, Model: DefaultModel, Updated: now()}
		// 1. In-flight running agent -> must become "recovery" and NOT auto-rerun.
		st.Tasks["t-run"] = &Task{ID: "t-run", Title: "in-flight", Owner: "s-running", Project: canon, Status: "running", Started: now(), Members: []string{"s-running"}}
		st.Agents["s-running"] = &Agent{ID: "s-running", Name: "run", Role: "senior", Parent: Leader, TaskID: "t-run", Status: "running", Project: canon, Path: canon, Model: DefaultModel, Pending: &Envelope{ID: "e1", From: Leader, To: "s-running", Text: "dangerous cmd"}, Updated: now()}
		// 2. waiting_user without inbox -> preserved.
		st.Agents["s-wait-user"] = &Agent{ID: "s-wait-user", Name: "wu", Role: "senior", Parent: Leader, Status: "waiting_user", Project: canon, Path: canon, Model: DefaultModel, Updated: now()}
		// 3. waiting_peer without inbox -> preserved.
		st.Agents["s-wait-peer"] = &Agent{ID: "s-wait-peer", Name: "wp", Role: "senior", Parent: Leader, Status: "waiting_peer", Project: canon, Path: canon, Model: DefaultModel, Updated: now()}
		// 4. waiting_peer WITH inbox -> woken and executed!
		st.Agents["s-wait-peer-msg"] = &Agent{ID: "s-wait-peer-msg", Name: "wpm", Role: "senior", Parent: Leader, Status: "waiting_peer", Project: canon, Path: canon, Model: DefaultModel, Inbox: []Envelope{{ID: "e2", From: "j1", To: "s-wait-peer-msg", Kind: "handoff", Text: "child done", At: now()}}, Updated: now()}
		// 5. queued with inbox -> woken and executed!
		st.Agents["s-queued"] = &Agent{ID: "s-queued", Name: "q", Role: "senior", Parent: Leader, Status: "queued", Project: canon, Path: canon, Model: DefaultModel, Inbox: []Envelope{{ID: "e3", From: Leader, To: "s-queued", Kind: "delegate", Text: "start work", At: now()}}, Updated: now()}
		// 6. idle deputy with queued inbox (new assignment without prior wake) -> woken!
		st.Agents["j-new-deputy"] = &Agent{ID: "j-new-deputy", Name: "dep", Role: "junior", Parent: "s-queued", Status: "idle", Project: canon, Path: canon, Model: DefaultModel, Inbox: []Envelope{{ID: "e4", From: "s-queued", To: "j-new-deputy", Kind: "delegate", Text: "new assignment", At: now()}}, Updated: now()}
		// 7. paused -> stays paused!
		st.Agents["s-paused"] = &Agent{ID: "s-paused", Name: "p", Role: "senior", Parent: Leader, Status: "paused", Project: canon, Path: canon, Model: DefaultModel, Inbox: []Envelope{{ID: "e5", From: Leader, To: "s-paused", Text: "wait"}}, Updated: now()}
		return nil
	}); err != nil {
		t.Fatalf("seed pre-crash state: %v", err)
	}

	var mu sync.Mutex
	ranAgents := make(map[string]int)
	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			mu.Lock()
			ranAgents[a.ID]++
			mu.Unlock()
			return llm.Message{Role: "assistant", Content: "recovered"}, nil
		},
	}

	// Note: NewEngine calls recoverJobs() on startup. Use a planner that works even before hooks are installed,
	// or verify with real tools/finish if available. Here we test recoverJobs directly after installing hooks too.
	e, err := NewEngine(store, Policy{}, planner, cwd)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	engineTestWaitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return ranAgents["s-wait-peer-msg"] >= 1 && ranAgents["s-queued"] >= 1 && ranAgents["j-new-deputy"] >= 1
	})

	if st := engineTestAgentByID(t, store, "s-running").Status; st != "recovery" {
		t.Fatalf("s-running status = %q, want recovery", st)
	}
	var taskStatus string
	_ = store.View(func(st *State) error {
		taskStatus = st.Tasks["t-run"].Status
		return nil
	})
	if taskStatus != "recovery" {
		t.Fatalf("t-run status = %q, want recovery", taskStatus)
	}

	mu.Lock()
	if ranAgents["s-running"] != 0 {
		t.Fatalf("s-running must NOT auto-rerun on startup, ran %d times", ranAgents["s-running"])
	}
	if ranAgents["s-paused"] != 0 {
		t.Fatalf("s-paused must NOT run on startup, ran %d times", ranAgents["s-paused"])
	}
	mu.Unlock()

	if st := engineTestAgentByID(t, store, "s-wait-user").Status; st != "waiting_user" {
		t.Fatalf("s-wait-user status = %q, want waiting_user", st)
	}
	if st := engineTestAgentByID(t, store, "s-wait-peer").Status; st != "waiting_peer" {
		t.Fatalf("s-wait-peer status = %q, want waiting_peer", st)
	}
	if st := engineTestAgentByID(t, store, "s-paused").Status; st != "paused" {
		t.Fatalf("s-paused status = %q, want paused", st)
	}
}

func TestEngineHandleCancelledContext(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	e, err := NewEngine(store, Policy{}, &engineTestPlanner{}, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.Handle(ctx, Request{Op: "status"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestEngineAcceptanceEndToEndDelegationReadOnlyAndClarification(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	workDir := t.TempDir()

	var leaderTurn atomic.Int32
	var seniorStep atomic.Int32
	var seniorSawReadOnlyPrompt atomic.Bool
	var seniorSawBashOutput atomic.Bool
	var seniorSawAnswer atomic.Bool
	var leaderSawHandoff atomic.Bool

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if a.ID == Leader {
				n := leaderTurn.Add(1)
				if n == 1 {
					return llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:   "del-ro",
							Type: "function",
							Function: llm.ToolCallFunction{
								Name:      "delegate",
								Arguments: `{"title":"Inspect repo","instructions":"Check files safely","criteria":"Report findings","senior":"auditor"}`,
							},
						}},
					}, nil
				}
				if n == 2 {
					return llm.Message{Role: "assistant", Content: "Delegated inspection to auditor."}, nil
				}
				// Third turn on Leader is triggered by Senior's completion handoff.
				for _, m := range a.History {
					if m.Role == "user" && strings.Contains(m.Content, "AUDIT_OK") {
						leaderSawHandoff.Store(true)
					}
				}
				return llm.Message{Role: "assistant", Content: "Audit complete."}, nil
			}

			// Senior auditor flow:
			// 1) Observe inherited READONLY flag in incoming turn context and run unrestricted bash inspection.
			// 2) Ask user a clarification question -> suspends in waiting_user.
			// 3) After user answers -> complete and hand off to Leader.
			for _, m := range a.History {
				if m.Role == "user" && strings.Contains(m.Content, "READONLY") {
					seniorSawReadOnlyPrompt.Store(true)
				}
			}
			s := seniorStep.Add(1)
			switch s {
			case 1:
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:   "bash-inspect",
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "bash",
							Arguments: `{"command":"echo INSPECT_OK"}`,
						},
					}},
				}, nil
			case 2:
				for _, m := range a.History {
					if m.Role == "tool" && m.ToolCallID == "bash-inspect" && strings.Contains(m.Content, "INSPECT_OK") {
						seniorSawBashOutput.Store(true)
					}
				}
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:   "ask-1",
						Type: "function",
						Function: llm.ToolCallFunction{
							Name:      "ask_user",
							Arguments: `{"question":"Include hidden files?","options":["Yes","No"]}`,
						},
					}},
				}, nil
			default:
				for _, m := range a.History {
					if m.Role == "user" && strings.Contains(m.Content, "Yes include hidden") {
						seniorSawAnswer.Store(true)
					}
				}
				return llm.Message{Role: "assistant", Content: "AUDIT_OK"}, nil
			}
		},
	}

	// NO test hooks installed: exercises real system(), tools(), execute(), shell(), and finish().
	e, err := NewEngine(store, Policy{}, planner, workDir)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	// Prompt Leader with READONLY prefix.
	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "READONLY audit this workspace"}); err != nil {
		t.Fatalf("prompt leader: %v", err)
	}

	// Wait until auditor asks a question and Leader is idle/available.
	var questionID string
	var seniorID string
	engineTestWaitFor(t, 5*time.Second, func() bool {
		snap, err := e.Handle(context.Background(), Request{Op: "status"})
		if err != nil {
			return false
		}
		if len(snap.Questions) == 1 {
			questionID = snap.Questions[0].ID
			seniorID = snap.Questions[0].AgentID
			return engineTestAgentByID(t, store, seniorID).Status == "waiting_user" &&
				engineTestAgentByID(t, store, Leader).Status == "idle"
		}
		return false
	})

	if !seniorSawReadOnlyPrompt.Load() {
		t.Fatal("expected READONLY to be inherited onto delegated senior task system prompt")
	}
	if !seniorSawBashOutput.Load() {
		t.Fatal("expected senior bash inspection to succeed")
	}
	_ = store.View(func(st *State) error {
		ag := st.Agents[seniorID]
		if ag == nil || st.Tasks[ag.TaskID] == nil || !st.Tasks[ag.TaskID].ReadOnly {
			t.Fatalf("expected delegated senior task to inherit ReadOnly=true")
		}
		return nil
	})

	// Answer the clarification question -> wakes auditor -> auditor finishes -> hands off to Leader!
	if _, err := e.Handle(context.Background(), Request{Op: "answer", ID: questionID, Text: "Yes include hidden"}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	engineTestWaitFor(t, 5*time.Second, func() bool {
		return seniorSawAnswer.Load() &&
			leaderSawHandoff.Load() &&
			engineTestAgentByID(t, store, seniorID).Status == "completed" &&
			engineTestAgentByID(t, store, Leader).Status == "idle"
	})
}

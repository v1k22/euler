package ultra

import (
	"context"
	"strings"
	"testing"

	"euler/internal/llm"
	"euler/internal/projectctx"
	"euler/internal/skills"
)

type collabTestPlanner struct {
	routeChoice string
	routeErr    error
	routeCalls  int
	lastReq     string
	lastCands   []Agent
}

func (p *collabTestPlanner) Chat(_ context.Context, _ Agent, _ string, _ []llm.Tool, _ func(string)) (llm.Message, error) {
	return llm.Message{Role: "assistant", Content: "ok"}, nil
}

func (p *collabTestPlanner) Route(_ context.Context, request string, candidates []Agent) (string, error) {
	p.routeCalls++
	p.lastReq = request
	p.lastCands = append([]Agent(nil), candidates...)
	if p.routeErr != nil {
		return "", p.routeErr
	}
	return p.routeChoice, nil
}

func (p *collabTestPlanner) Compact(_ context.Context, a Agent) ([]llm.Message, error) {
	return a.History, nil
}

type collabTestHarness struct {
	t       *testing.T
	store   *Store
	engine  *Engine
	planner *collabTestPlanner
	woken   []string
	shells  []struct {
		agentID string
		command string
	}
	shellOut string
	shellErr error
	skills   []skills.Skill
}

func newCollabTestHarness(t *testing.T, pol Policy, seed func(*State)) *collabTestHarness {
	t.Helper()
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if seed != nil {
		if err := st.Update(func(s *State) error {
			collabEnsureStateMaps(s)
			seed(s)
			return nil
		}); err != nil {
			t.Fatalf("seed state: %v", err)
		}
	}

	pl := &collabTestPlanner{}
	h := &collabTestHarness{
		t:        t,
		store:    st,
		planner:  pl,
		shellOut: "exit_code: 0\nok",
	}
	h.engine = &Engine{
		store:   st,
		policy:  pol,
		planner: pl,
	}

	prevWake := collabWakeHook
	prevShell := collabShellHook
	prevSkills := collabDiscoverSkillsHook
	prevProjCtx := collabDiscoverProjectContextHook
	collabWakeHook = func(id string) {
		h.woken = append(h.woken, id)
	}
	collabShellHook = func(_ context.Context, a Agent, command string) (string, error) {
		h.shells = append(h.shells, struct {
			agentID string
			command string
		}{agentID: a.ID, command: command})
		return h.shellOut, h.shellErr
	}
	collabDiscoverSkillsHook = func(_ string) []skills.Skill {
		return append([]skills.Skill(nil), h.skills...)
	}
	collabDiscoverProjectContextHook = func(_ string) []projectctx.File {
		return nil
	}
	t.Cleanup(func() {
		collabWakeHook = prevWake
		collabShellHook = prevShell
		collabDiscoverSkillsHook = prevSkills
		collabDiscoverProjectContextHook = prevProjCtx
	})
	return h
}

func collabToolNames(tools []llm.Tool) map[string]bool {
	out := make(map[string]bool, len(tools))
	for _, tl := range tools {
		out[tl.Function.Name] = true
	}
	return out
}

func collabMakeCall(name, argsJSON string) llm.ToolCall {
	return llm.ToolCall{
		ID:   "call-1",
		Type: "function",
		Function: llm.ToolCallFunction{
			Name:      name,
			Arguments: argsJSON,
		},
	}
}

func TestToolsRoleExposure(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, nil)

	leaderTools := collabToolNames(h.engine.tools(Agent{ID: Leader, Role: Leader}))
	if leaderTools[toolNameBash] {
		t.Fatal("leader must NOT receive bash tool")
	}
	if leaderTools[toolNameWait] {
		t.Fatal("leader must NOT receive wait tool")
	}
	for _, want := range []string{toolNameDelegate, toolNameSendPeer, toolNameBoardPublish, toolNameBoardRead, toolNameAskUser, toolNameMemoryPublish, toolNameMemorySearch} {
		if !leaderTools[want] {
			t.Errorf("leader missing expected tool %q", want)
		}
	}

	seniorTools := collabToolNames(h.engine.tools(Agent{ID: "s1", Role: "senior"}))
	for _, want := range []string{toolNameBash, toolNameDelegate, toolNameSendPeer, toolNameBoardPublish, toolNameBoardRead, toolNameWait, toolNameAskUser, toolNameMemoryPublish, toolNameMemorySearch} {
		if !seniorTools[want] {
			t.Errorf("senior missing expected tool %q", want)
		}
	}

	juniorTools := collabToolNames(h.engine.tools(Agent{ID: "j1", Role: "junior"}))
	if juniorTools[toolNameDelegate] {
		t.Fatal("junior must NOT receive delegate tool")
	}
	for _, want := range []string{toolNameBash, toolNameSendPeer, toolNameBoardPublish, toolNameBoardRead, toolNameWait, toolNameAskUser, toolNameMemoryPublish, toolNameMemorySearch} {
		if !juniorTools[want] {
			t.Errorf("junior missing expected tool %q", want)
		}
	}
}

func TestExecuteRoleGuardsAndBashDispatch(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo/app"
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "running", Project: "/repo/app", Path: "/repo/app"}
		st.Agents["s1"] = &Agent{ID: "s1", Name: "Senior-A", Role: "senior", Parent: Leader, Status: "running", Project: "/repo/app", Path: "/repo/app", TaskID: "t1"}
		st.Agents["j1"] = &Agent{ID: "j1", Name: "Junior-1", Role: "junior", Parent: "s1", Status: "running", Project: "/repo/app", Path: "/repo/app", TaskID: "t1"}
	})

	ctx := context.Background()

	// Leader calling bash is rejected and never invokes shell.
	if _, suspend, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameBash, `{"command":"ls"}`)); err == nil || suspend {
		t.Fatalf("expected leader bash to fail without suspend, got suspend=%v err=%v", suspend, err)
	}
	if len(h.shells) != 0 {
		t.Fatalf("expected 0 shell invocations for leader, got %d", len(h.shells))
	}

	// Leader calling wait is rejected.
	if _, suspend, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameWait, `{"reason":"waiting"}`)); err == nil || suspend {
		t.Fatalf("expected leader wait to fail without suspend, got suspend=%v err=%v", suspend, err)
	}

	// Junior calling delegate is rejected.
	if _, suspend, err := h.engine.execute(ctx, Agent{ID: "j1", Role: "junior"}, collabMakeCall(toolNameDelegate, `{"name":"sub","instructions":"do x"}`)); err == nil || suspend {
		t.Fatalf("expected junior delegate to fail, got suspend=%v err=%v", suspend, err)
	}

	// Senior and Junior calling bash invoke shell hook cleanly.
	out, suspend, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBash, `{"command":"go test ./..."}`))
	if err != nil || suspend || !strings.Contains(out, "exit_code: 0") {
		t.Fatalf("senior bash failed: out=%q suspend=%v err=%v", out, suspend, err)
	}
	out, suspend, err = h.engine.execute(ctx, Agent{ID: "j1", Role: "junior"}, collabMakeCall(toolNameBash, `{"command":"pwd"}`))
	if err != nil || suspend || !strings.Contains(out, "exit_code: 0") {
		t.Fatalf("junior bash failed: out=%q suspend=%v err=%v", out, suspend, err)
	}
	if len(h.shells) != 2 || h.shells[0].agentID != "s1" || h.shells[1].agentID != "j1" {
		t.Fatalf("unexpected shell invocations: %+v", h.shells)
	}

	// Empty bash command & unknown tool & bad JSON.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBash, `{"command":"   "}`)); err == nil {
		t.Fatal("expected error for empty bash command")
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall("nonexistent", `{}`)); err == nil {
		t.Fatal("expected error for unknown tool")
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{bad json`)); err == nil {
		t.Fatal("expected error for malformed JSON args")
	}
}

func TestToolSchemasReflectCrossGroupAndStaleRefRules(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, nil)
	byName := make(map[string]llm.Tool)
	for _, tl := range h.engine.tools(Agent{ID: "s1", Role: "senior"}) {
		byName[tl.Function.Name] = tl
	}

	sendDesc := byName[toolNameSendPeer].Function.Description
	for _, want := range []string{"ANY Junior peer", "Cross-group steer is refused", "dormant", "never override target binding"} {
		if !strings.Contains(sendDesc, want) {
			t.Errorf("send_peer description missing %q: %s", want, sendDesc)
		}
	}

	readParams, _ := byName[toolNameBoardRead].Function.Parameters["properties"].(map[string]any)
	taskProp, _ := readParams["task_id"].(map[string]any)
	taskDesc, _ := taskProp["description"].(string)
	if !strings.Contains(taskDesc, "Seniors") || !strings.Contains(taskDesc, "all") {
		t.Errorf("board_read task_id description should document Senior cross-group access: %s", taskDesc)
	}
}

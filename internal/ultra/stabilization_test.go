package ultra

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/llm"
	"euler/internal/termui"
)

func TestControlAgentRecursivePauseResumeAndScoping(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ws := t.TempDir()
	e, err := NewEngine(store, Policy{}, nil, ws)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	if err := store.Update(func(st *State) error {
		st.Tasks["t-iris"] = &Task{ID: "t-iris", Title: "Check containers", Owner: "s-iris", Project: ws, Status: "running", Mode: TaskModeQuick, Members: []string{"s-iris", "j-iris"}}
		st.Tasks["t-nova"] = &Task{ID: "t-nova", Title: "Check pi login", Owner: "s-nova", Project: ws, Status: "running", Mode: TaskModeQuick, Members: []string{"s-nova"}}
		st.Agents["s-iris"] = &Agent{ID: "s-iris", Name: "Iris", Role: "senior", Parent: Leader, TaskID: "t-iris", Status: "running", Project: ws, Path: ws}
		st.Agents["j-iris"] = &Agent{ID: "j-iris", Name: "Iris-Jr", Role: "junior", Parent: "s-iris", TaskID: "t-iris", Status: "running", Project: ws, Path: ws}
		st.Agents["s-nova"] = &Agent{ID: "s-nova", Name: "Nova", Role: "senior", Parent: Leader, TaskID: "t-nova", Status: "running", Project: ws, Path: ws}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	// 1. Senior cannot control "all", Leader, or another Senior.
	for _, badTarget := range []string{"all", Leader, "Nova"} {
		_, _, err := e.execute(context.Background(), Agent{ID: "s-iris", Role: "senior"}, llm.ToolCall{
			ID: "c-bad",
			Function: llm.ToolCallFunction{
				Name:      toolNameControlAgent,
				Arguments: `{"action":"pause","target":"` + badTarget + `"}`,
			},
		})
		if err == nil {
			t.Fatalf("expected senior control_agent(%q) to fail", badTarget)
		}
	}

	// 2. Leader pauses Iris by display name -> recursively pauses Iris AND Iris-Jr, and marks t-iris paused (NOT completed).
	res, suspend, err := e.execute(context.Background(), Agent{ID: Leader, Role: Leader}, llm.ToolCall{
		ID: "c-pause-iris",
		Function: llm.ToolCallFunction{
			Name:      toolNameControlAgent,
			Arguments: `{"action":"pause","target":"Iris"}`,
		},
	})
	if err != nil || suspend {
		t.Fatalf("leader control_agent pause Iris: err=%v suspend=%v", err, suspend)
	}
	if !strings.Contains(res, "Iris (paused)") {
		t.Fatalf("expected confirmed pause response, got: %s", res)
	}
	_ = store.View(func(st *State) error {
		if st.Agents["s-iris"].Status != "paused" || st.Agents["j-iris"].Status != "paused" {
			t.Fatalf("expected Iris and Iris-Jr paused, got iris=%q jr=%q", st.Agents["s-iris"].Status, st.Agents["j-iris"].Status)
		}
		if st.Tasks["t-iris"].Status != "paused" {
			t.Fatalf("expected t-iris status=paused, got %q", st.Tasks["t-iris"].Status)
		}
		if st.Agents["s-nova"].Status != "running" {
			t.Fatalf("expected Nova untouched, got %q", st.Agents["s-nova"].Status)
		}
		return nil
	})

	// 3. Leader pauses "all" -> Nova also paused.
	if _, _, err := e.execute(context.Background(), Agent{ID: Leader, Role: Leader}, llm.ToolCall{
		ID: "c-pause-all",
		Function: llm.ToolCallFunction{
			Name:      toolNameControlAgent,
			Arguments: `{"action":"pause","target":"all"}`,
		},
	}); err != nil {
		t.Fatalf("pause all: %v", err)
	}
	_ = store.View(func(st *State) error {
		if st.Agents["s-nova"].Status != "paused" {
			t.Fatalf("expected Nova paused after pause all, got %q", st.Agents["s-nova"].Status)
		}
		return nil
	})

	// 4. Leader resumes "all" -> paused agents leave paused state.
	if _, _, err := e.execute(context.Background(), Agent{ID: Leader, Role: Leader}, llm.ToolCall{
		ID: "c-resume-all",
		Function: llm.ToolCallFunction{
			Name:      toolNameControlAgent,
			Arguments: `{"action":"resume","target":"all"}`,
		},
	}); err != nil {
		t.Fatalf("resume all: %v", err)
	}
	_ = store.View(func(st *State) error {
		for _, id := range []string{"s-iris", "j-iris", "s-nova"} {
			if st.Agents[id].Status == "paused" {
				t.Fatalf("expected %s resumed, still paused", id)
			}
		}
		return nil
	})
}

func TestSharedReadLeasesConcurrentAndWriteExclusive(t *testing.T) {
	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-r1", Role: "senior", Status: "running", TaskID: "t-r1", Path: ws},
		&Task{ID: "t-r1", Title: "read-1", Status: "running", ReadOnly: true, Mode: TaskModeQuick},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-r2", Role: "senior", Status: "running", TaskID: "t-r2", Path: ws},
		&Task{ID: "t-r2", Title: "read-2", Status: "running", ReadOnly: true, Mode: TaskModeQuick},
	)
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-w1", Role: "senior", Status: "running", TaskID: "t-w1", Path: ws},
		&Task{ID: "t-w1", Title: "write-1", Status: "running", ReadOnly: false, Mode: TaskModeStandard},
	)

	// 1. Two READONLY agents on the exact same workspace run concurrently without waiting!
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = e.shell(context.Background(), Agent{ID: "sen-r1"}, "sleep 0.25 && echo r1")
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = e.shell(context.Background(), Agent{ID: "sen-r2"}, "sleep 0.25 && echo r2")
	}()
	wg.Wait()
	elapsed := time.Since(start)
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent read bash failed: err0=%v err1=%v", errs[0], errs[1])
	}
	if elapsed >= 450*time.Millisecond {
		t.Fatalf("expected concurrent read leases to overlap (~250ms), took %v (serialized!)", elapsed)
	}

	// 2. Write lease conflicts with active read lease (serialized).
	readLease, err := leaseAcquire(context.Background(), store, leaseSpec{
		Owner: "sen-r1",
		Job:   "job-read-hold",
		Mode:  LeaseModeRead,
		Paths: []string{ws},
	})
	if err != nil {
		t.Fatalf("acquire read lease: %v", err)
	}
	writeCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, err := leaseAcquire(writeCtx, store, leaseSpec{
		Owner: "sen-w1",
		Job:   "job-write-wait",
		Mode:  LeaseModeWrite,
		Paths: []string{ws},
	}); err == nil {
		t.Fatalf("expected write lease to conflict with active read lease")
	}
	if err := readLease.release(); err != nil {
		t.Fatalf("release read lease: %v", err)
	}
}

func TestShellStripsSensitiveAPITokensFromLocalEnv(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "sk-canary-deepseek-value")
	t.Setenv("OPENCODE_API_KEY", "oc-canary-opencode-value")
	t.Setenv("GITHUB_TOKEN", "gh-canary-token-value")
	t.Setenv("EULER_NORMAL_TEST_VAR", "keep-me")

	ws := t.TempDir()
	e, store := testNewShellEngine(t, Policy{})
	testSeedAgentAndTask(t, store,
		&Agent{ID: "sen-sec", Role: "senior", Status: "running", TaskID: "t-sec", Path: ws},
		&Task{ID: "t-sec", Title: "env-check", Status: "running", ReadOnly: true},
	)

	out, err := e.shell(context.Background(), Agent{ID: "sen-sec"}, "env")
	if err != nil {
		t.Fatalf("shell env: %v\n%s", err, out)
	}
	if !strings.Contains(out, "EULER_NORMAL_TEST_VAR=keep-me") {
		t.Fatalf("expected normal env var preserved:\n%s", out)
	}
	for _, secret := range []string{"sk-canary-deepseek-value", "oc-canary-opencode-value", "gh-canary-token-value"} {
		if strings.Contains(out, secret) {
			t.Fatalf("sensitive token %q leaked into local bash env", secret)
		}
	}
}

func TestQuickModeOptionalCriteriaAndSoftBudgetNudge(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ws := t.TempDir()
	e, err := NewEngine(store, Policy{}, nil, ws)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	// Leader delegates a quick task WITHOUT criteria -> succeeds and persists Mode="quick".
	argsJSON, _ := json.Marshal(collabDelegateLeaderArgs{
		Title:        "Explain Copilot login in pi",
		Instructions: "Briefly explain how GitHub Copilot login works in /root/.pi.",
		Mode:         TaskModeQuick,
		Senior:       "Nova",
		ReadOnly:     true,
	})
	res, _, err := e.execute(context.Background(), Agent{ID: Leader, Role: Leader}, llm.ToolCall{
		ID:       "del-quick",
		Function: llm.ToolCallFunction{Name: toolNameDelegate, Arguments: string(argsJSON)},
	})
	if err != nil {
		t.Fatalf("delegate quick without criteria failed: %v", err)
	}
	if !strings.Contains(res, "Nova") {
		t.Fatalf("unexpected delegate response: %s", res)
	}

	var nova Agent
	var taskID string
	_ = store.View(func(st *State) error {
		for _, a := range st.Agents {
			if a.Name == "Nova" {
				nova = *a
				taskID = a.TaskID
			}
		}
		if st.Tasks[taskID] == nil || st.Tasks[taskID].Mode != TaskModeQuick {
			t.Fatalf("expected Task.Mode=quick, got %+v", st.Tasks[taskID])
		}
		return nil
	})

	// Below 10 tool calls -> no budget note.
	if note := e.workerBudgetNote(nova); note != "" {
		t.Fatalf("expected empty budget note below threshold, got %q", note)
	}
	// At 10 tool calls -> gentle wrap-up note emitted (no hard abort).
	_ = store.Update(func(st *State) error {
		st.Tasks[taskID].ToolCalls = 10
		return nil
	})
	if note := e.workerBudgetNote(nova); !strings.Contains(note, "Soft budget note") || !strings.Contains(note, "10 tool calls") {
		t.Fatalf("expected soft budget note at 10 calls, got %q", note)
	}
}

func TestSteerInterruptsMidToolBatchAndTUIEscPauseAndVersionWarning(t *testing.T) {
	// 1. High-priority Leader steer interrupts mid-tool batch cleanly.
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	tool1Entered := make(chan struct{})
	releaseTool1 := make(chan struct{})
	var tool2Runs atomic.Int32
	var sawSteer atomic.Bool
	var callNum atomic.Int32

	planner := &engineTestPlanner{
		chatFn: func(ctx context.Context, a Agent, sys string, tools []llm.Tool) (llm.Message, error) {
			if callNum.Add(1) == 1 {
				return llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{
						{ID: "tc-1", Type: "function", Function: llm.ToolCallFunction{Name: "step1", Arguments: `{}`}},
						{ID: "tc-2", Type: "function", Function: llm.ToolCallFunction{Name: "step2", Arguments: `{}`}},
					},
				}, nil
			}
			for _, m := range a.History {
				if m.Role == "user" && strings.Contains(m.Content, "PIVOT_NOW") {
					sawSteer.Store(true)
				}
			}
			return llm.Message{Role: "assistant", Content: "steered ok"}, nil
		},
	}

	e, err := NewEngine(store, Policy{}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engineTestInstallNoopHooks(e)
	e.workerExecuteFn = func(ctx context.Context, a Agent, call llm.ToolCall) (string, bool, error) {
		if call.Function.Name == "step1" {
			close(tool1Entered)
			<-releaseTool1
			return "step1-ok", false, nil
		}
		tool2Runs.Add(1)
		return "step2-ok", false, nil
	}
	defer e.Close()

	if _, err := e.Handle(context.Background(), Request{Op: "prompt", Text: "start"}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	<-tool1Entered

	// Inject a Leader steer envelope while step1 is executing.
	_ = store.Update(func(st *State) error {
		a := st.Agents[Leader]
		a.Inbox = append(a.Inbox, Envelope{ID: newID(), From: "leader", To: Leader, Kind: "steer", Text: "PIVOT_NOW", At: now()})
		return nil
	})
	close(releaseTool1)

	engineTestWaitFor(t, 3*time.Second, func() bool {
		return sawSteer.Load() && engineTestAgentByID(t, store, Leader).Status == "idle"
	})
	if tool2Runs.Load() != 0 {
		t.Fatalf("expected step2 to be skipped after mid-turn steer, got tool2Runs=%d", tool2Runs.Load())
	}

	// 2. TUI Esc pauses active agent, double-Esc pauses all, banner warns on daemon build mismatch,
	//    and /context renders telemetry.
	t.Setenv("EULER_SETTINGS_FILE", filepath.Join(t.TempDir(), "settings.json"))
	t.Setenv("EULER_THEMES_DIR", filepath.Join(t.TempDir(), "themes"))
	t.Setenv("EULER_SKILLS_DIR", filepath.Join(t.TempDir(), "skills"))

	reqCh := make(chan Request, 4)
	snap := Snapshot{
		Project:       t.TempDir(),
		DaemonVersion: "stale0000000",
		DaemonPID:     4242,
		Agents: []Agent{
			{
				ID:                Leader,
				Name:              Leader,
				Role:              Leader,
				Status:            "idle",
				Model:             DefaultModel,
				Effort:            "high",
				LLMCalls:          3,
				ToolCalls:         5,
				TotalInputTokens:  10000,
				TotalOutputTokens: 500,
				TotalCachedTokens: 8000,
				InferenceMS:       1500,
				ToolMS:            2200,
				LeaseWaitMS:       400,
			},
			{
				ID:     "s1",
				Name:   "Iris",
				Role:   "senior",
				Status: "running",
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, req Request) (Snapshot, error) {
		reqCh <- req
		return snap, nil
	})
	ctx := termui.NewTestContext(110, 24)
	ui.OnResize(110, 24, ctx)
	ui.applySnapshot(snap, false, ctx)

	banner := tuiOneLine(xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n")))
	if !strings.Contains(banner, "older build") || !strings.Contains(banner, "euler ultra restart") {
		t.Fatalf("expected daemon version mismatch warning in startup banner:\n%s", banner)
	}

	ui.dispatchSlashCommand("/context", ctx)
	ctxOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Telemetry:", "3 llm", "5 tools", "cum cache 80%", "llm 1.5s", "tool 2.2s", "wait 0.4s"} {
		if !strings.Contains(ctxOut, want) {
			t.Fatalf("expected %q in /context telemetry:\n%s", want, ctxOut)
		}
	}

	// Esc while focused on idle Leader with running Iris dispatches Op="pause", AgentID="all".
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	select {
	case req := <-reqCh:
		if req.Op != "pause" || req.AgentID != "all" {
			t.Fatalf("expected Esc to pause all active workers, got %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for Esc pause action")
	}
}

func TestSeniorShortHumanNameFallback(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	ws := t.TempDir()
	e, err := NewEngine(store, Policy{}, nil, ws)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	// Delegating twice without an explicit senior name assigns distinct short human names (not task slugs).
	var names []string
	for i, title := range []string{"Explain pi github-copilot login flow", "Explain pi anthropic subscription flow"} {
		argsJSON, _ := json.Marshal(collabDelegateLeaderArgs{
			Title:        title,
			Instructions: "Explain concisely.",
			Mode:         TaskModeQuick,
			ReadOnly:     true,
		})
		if _, _, err := e.execute(context.Background(), Agent{ID: Leader, Role: Leader}, llm.ToolCall{
			ID:       "del-auto-" + string(rune('1'+i)),
			Function: llm.ToolCallFunction{Name: toolNameDelegate, Arguments: string(argsJSON)},
		}); err != nil {
			t.Fatalf("delegate %d: %v", i, err)
		}
	}

	_ = store.View(func(st *State) error {
		for _, a := range st.Agents {
			if a.Role == "senior" {
				names = append(names, a.Name)
			}
		}
		return nil
	})
	if len(names) != 2 {
		t.Fatalf("expected 2 seniors, got %v", names)
	}
	if names[0] == names[1] {
		t.Fatalf("expected distinct senior names, got %v", names)
	}
	for _, n := range names {
		if strings.HasPrefix(n, "senior-") || len(n) > 12 {
			t.Fatalf("expected short human senior name, got %q", n)
		}
	}
}

func TestSeniorMinimalisticDefaultAndThinkingVisibility(t *testing.T) {
	t.Setenv("EULER_SETTINGS_FILE", filepath.Join(t.TempDir(), "settings.json"))
	t.Setenv("EULER_THEMES_DIR", filepath.Join(t.TempDir(), "themes"))
	t.Setenv("EULER_SKILLS_DIR", filepath.Join(t.TempDir(), "skills"))

	baseAt := int64(1_700_000_000_000)
	snap := Snapshot{
		Project: t.TempDir(),
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "idle",
				Model:  DefaultModel,
			},
			{
				ID:           "s-nova",
				Name:         "Nova",
				Role:         "senior",
				Parent:       Leader,
				Status:       "running",
				Model:        DefaultModel,
				LiveActivity: "Thinking: (checking auth flow in pi)",
				Transcript: []Line{
					{Kind: "thinking", Text: "for 1.2s\nInspecting /root/.pi", At: baseAt},
					{Kind: "tool", Text: `bash("ls /root/.pi"): exit_code: 0`, At: baseAt + 1200},
					{Kind: "thinking", Text: "for 2.0s\nReading auth.js", At: baseAt + 3200},
					{Kind: "tool", Text: `bash("cat /root/.pi/auth.js"): exit_code: 0`, At: baseAt + 4200},
				},
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, _ Request) (Snapshot, error) { return snap, nil })
	ctx := termui.NewTestContext(120, 24)
	ui.OnResize(120, 24, ctx)
	ui.applySnapshot(snap, false, ctx)
	_ = ctx.DrainCommitted()

	// 1. Switch to Senior Nova -> defaults to minimalistic (NOT spamming 10 tool/thinking lines in scrollback),
	//    showing a single live spinner line with Thought + Tool call counts + Currently Thinking!
	ui.switchAgent("s-nova", ctx)
	if got := ui.effectiveViewMode(snap.Agents[1]); got != "minimalistic" {
		t.Fatalf("expected Senior default view mode = minimalistic, got %q", got)
	}
	committedRunning := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if strings.Contains(committedRunning, `bash("ls /root/.pi")`) {
		t.Fatalf("expected Senior minimalistic view not to spam individual tool lines:\n%s", committedRunning)
	}
	liveView := xansi.Strip(ui.View())
	for _, want := range []string{"Thought 2 times", "Tool call 2 times", "Currently Thinking: (checking auth flow in pi)"} {
		if !strings.Contains(liveView, want) {
			t.Fatalf("expected %q in running Senior minimalistic View:\n%s", want, liveView)
		}
	}

	// 2. When Senior finishes with an assistant answer -> commits single ▸ summary line above the answer!
	snap.Agents[1].Status = "completed"
	snap.Agents[1].LiveActivity = ""
	snap.Agents[1].Transcript = append(snap.Agents[1].Transcript, Line{
		Kind: "assistant",
		Text: "Pi enables Copilot login via OAuth device flow.",
		At:   baseAt + 5000,
	})
	ui.applySnapshot(snap, false, ctx)
	committedDone := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committedDone, "▸ Thought 2 times, Tool call 2 times") || !strings.Contains(committedDone, "Pi enables Copilot login") {
		t.Fatalf("expected single collapsed summary line + final answer:\n%s", committedDone)
	}

	// 3. Interactive /views slider (no args) opens bottom horizontal slider like Classic Euler;
	//    sliding right from minimalistic -> default and pressing Enter re-renders Nova in place.
	ui.dispatchSlashCommand("/views", ctx)
	if ui.mode != tuiModeViewPicker {
		t.Fatalf("expected /views to open interactive view slider, got mode=%v", ui.mode)
	}
	sliderView := xansi.Strip(ui.View())
	if !strings.Contains(sliderView, "Views · Nova") || !strings.Contains(sliderView, "minimalistic") || !strings.Contains(sliderView, "expanded") {
		t.Fatalf("expected interactive /views slider rendered:\n%s", sliderView)
	}
	ui.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ui.mode != tuiModePrompt || ui.effectiveViewMode(snap.Agents[1]) != "default" {
		t.Fatalf("expected slider Enter to switch Nova to default, mode=%v view=%q", ui.mode, ui.effectiveViewMode(snap.Agents[1]))
	}
	committedDefault := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committedDefault, "○ Thought for 1.2s") || !strings.Contains(committedDefault, `bash("ls /root/.pi")`) {
		t.Fatalf("expected /views slider selection 'default' to show individual thinking and tool lines:\n%s", committedDefault)
	}

	// 4. Interactive /effort slider (no args) opens 6-stop effort slider and Esc closes cleanly.
	ui.dispatchSlashCommand("/effort", ctx)
	if ui.mode != tuiModeEffortPicker {
		t.Fatalf("expected /effort to open interactive effort slider, got mode=%v", ui.mode)
	}
	effortView := xansi.Strip(ui.View())
	if !strings.Contains(effortView, "Thinking Effort · Nova") || !strings.Contains(effortView, "xhigh") {
		t.Fatalf("expected interactive /effort slider rendered:\n%s", effortView)
	}
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if ui.mode != tuiModePrompt {
		t.Fatalf("expected Esc to close effort slider")
	}

	// 5. Interactive /theme picker (no args) navigates with Down arrow + Enter to switch theme.
	ui.dispatchSlashCommand("/theme", ctx)
	if ui.mode != tuiModeThemePicker {
		t.Fatalf("expected /theme to open interactive theme picker, got mode=%v", ui.mode)
	}
	themeView := xansi.Strip(ui.View())
	if !strings.Contains(themeView, "Themes") || !strings.Contains(themeView, "batman") {
		t.Fatalf("expected interactive /theme picker rendered:\n%s", themeView)
	}
	prevTheme := ui.styles.theme.Name
	ui.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ui.mode != tuiModePrompt || ui.styles.theme.Name == prevTheme {
		t.Fatalf("expected /theme arrow+Enter to switch theme (prev=%q cur=%q mode=%v)", prevTheme, ui.styles.theme.Name, ui.mode)
	}

	// 6. Interactive /model picker (no args) supports typing filter + Esc cancel.
	ui.dispatchSlashCommand("/model", ctx)
	if ui.mode != tuiModeModelPicker {
		t.Fatalf("expected /model to open interactive model picker, got mode=%v", ui.mode)
	}
	modelView := xansi.Strip(ui.View())
	if !strings.Contains(modelView, "Models · Nova") {
		t.Fatalf("expected interactive /model picker rendered:\n%s", modelView)
	}
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if ui.mode != tuiModePrompt {
		t.Fatalf("expected Esc to close model picker")
	}

	// 7. Live streaming preview renders Markdown via Glamour (no raw ## or ** markers).
	snap.Agents[1].Status = "running"
	snap.Agents[1].Live = "## Summary\n**Done** with `auth.js`"
	ui.applySnapshot(snap, false, ctx)
	liveMD := xansi.Strip(ui.View())
	if !strings.Contains(liveMD, "Summary") || !strings.Contains(liveMD, "Done") || strings.Contains(liveMD, "## Summary") || strings.Contains(liveMD, "**Done**") {
		t.Fatalf("expected live streaming preview to render Markdown instead of raw syntax:\n%s", liveMD)
	}
}

// TestUltraBashParityBackgroundWakeupSteerCancelAndTimeout verifies Classic Euler
// bash parity for Ultra Seniors/Juniors:
//   - AI-chosen timeout_seconds (positive custom timeout and 0 = no timeout)
//   - background: true launches in workspace, holds task completion in waiting_peer,
//     stays steerable mid-wait with <active_background_jobs> context, auto-wakes on
//     completion with exit code + output, and cleans up bg jobs on cancel.
func TestUltraBashParityBackgroundWakeupSteerCancelAndTimeout(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()
	repo := t.TempDir()
	e, err := NewEngine(store, Policy{Effort: "medium"}, nil, repo)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer e.Close()

	if err := store.Update(func(st *State) error {
		st.Project = repo
		st.Tasks["t-bg"] = &Task{
			ID:      "t-bg",
			Title:   "Background & timeout test",
			Owner:   "sen-ravi",
			Project: repo,
			Status:  "running",
			Mode:    TaskModeStandard,
			Members: []string{"sen-ravi"},
		}
		st.Agents["sen-ravi"] = &Agent{
			ID:      "sen-ravi",
			Name:    "Ravi",
			Role:    "senior",
			Parent:  Leader,
			Status:  "running",
			TaskID:  "t-bg",
			Project: repo,
			Path:    repo,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	// 1. Verify bash tool schema exposes background & timeout_seconds.
	defs := e.tools(Agent{ID: "sen-ravi", Role: "senior"})
	var bashProps map[string]any
	for _, d := range defs {
		if d.Function.Name == toolNameBash {
			if props, ok := d.Function.Parameters["properties"].(map[string]any); ok {
				bashProps = props
			}
		}
	}
	if bashProps == nil || bashProps["background"] == nil || bashProps["timeout_seconds"] == nil {
		t.Fatalf("expected bash schema to expose background & timeout_seconds, got %#v", bashProps)
	}

	// 2. AI-chosen timeout_seconds=0 disables the default timeout even when shellCommandTimeout is tiny.
	origTimeout := shellCommandTimeout
	shellCommandTimeout = 120 * time.Millisecond
	defer func() { shellCommandTimeout = origTimeout }()

	outNoTO, _, err := e.execute(context.Background(), Agent{ID: "sen-ravi"}, llm.ToolCall{
		ID: "tc-noto",
		Function: llm.ToolCallFunction{
			Name:      toolNameBash,
			Arguments: `{"command":"sleep 0.25 && echo no-timeout-ok","timeout_seconds":0}`,
		},
	})
	if err != nil || !strings.Contains(outNoTO, "no-timeout-ok") {
		t.Fatalf("expected timeout_seconds=0 to disable timeout, got out=%q err=%v", outNoTO, err)
	}

	// Explicit positive timeout_seconds=1 triggers timeout on sleep 5.
	shellCommandTimeout = origTimeout
	_, _, toErr := e.execute(context.Background(), Agent{ID: "sen-ravi"}, llm.ToolCall{
		ID: "tc-to",
		Function: llm.ToolCallFunction{
			Name:      toolNameBash,
			Arguments: `{"command":"sleep 5","timeout_seconds":1}`,
		},
	})
	if toErr == nil || !strings.Contains(toErr.Error(), "timed out") {
		t.Fatalf("expected timeout_seconds=1 to time out, got err=%v", toErr)
	}

	// 3. background: true starts asynchronously, returns job_id/pid/log_file immediately,
	//    holds finish() in waiting_peer, injects <active_background_jobs>, and auto-wakes on completion.
	bgOut, suspend, err := e.execute(context.Background(), Agent{ID: "sen-ravi"}, llm.ToolCall{
		ID: "tc-bg",
		Function: llm.ToolCallFunction{
			Name:      toolNameBash,
			Arguments: `{"command":"sleep 0.35 && echo bg-parity-ok","background":true}`,
		},
	})
	if err != nil || suspend {
		t.Fatalf("background bash failed: suspend=%v err=%v out=%q", suspend, err, bgOut)
	}
	if !strings.Contains(bgOut, "started_in_background") || !strings.Contains(bgOut, "job_id: bg-") {
		t.Fatalf("unexpected background start output: %q", bgOut)
	}

	// Active background job appears in ephemeral context so a mid-wait steer knows about it.
	if note := e.workerActiveBgNote(Agent{ID: "sen-ravi", TaskID: "t-bg"}); !strings.Contains(note, "bg-1") {
		t.Fatalf("expected active background job in workerActiveBgNote, got: %q", note)
	}

	// Calling finish() while bg-1 is running holds Ravi in waiting_peer instead of completing prematurely.
	if err := e.finish(Agent{ID: "sen-ravi", TaskID: "t-bg"}, "Started bg-1, waiting for completion."); err != nil {
		t.Fatalf("finish while bg running: %v", err)
	}
	var stAfterFinish string
	_ = store.View(func(st *State) error {
		stAfterFinish = st.Agents["sen-ravi"].Status
		return nil
	})
	if stAfterFinish != "waiting_peer" {
		t.Fatalf("expected Ravi held in waiting_peer while bg job runs, got %q", stAfterFinish)
	}

	// Wait for bg-1 to finish and verify automatic wake-up delivers bg_done envelope to Ravi's inbox.
	woke := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = store.View(func(st *State) error {
			ag := st.Agents["sen-ravi"]
			for _, env := range ag.Inbox {
				if env.Kind == "bg_done" && strings.Contains(env.Text, "bg-parity-ok") {
					woke = true
				}
			}
			for _, m := range st.Messages {
				if m.To == "sen-ravi" && m.Kind == "bg_done" && strings.Contains(m.Text, "bg-parity-ok") {
					woke = true
				}
			}
			return nil
		})
		if woke {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !woke {
		t.Fatal("expected automatic bg_done wakeup envelope with output 'bg-parity-ok'")
	}

	// 4. Cancel cleans up running background jobs owned by the cancelled agent.
	_ = store.Update(func(st *State) error {
		st.Agents["sen-ravi"].Status = "running"
		st.Agents["sen-ravi"].Pending = nil
		st.Agents["sen-ravi"].Inbox = nil
		st.Tasks["t-bg"].Status = "running"
		return nil
	})
	if _, _, err := e.execute(context.Background(), Agent{ID: "sen-ravi"}, llm.ToolCall{
		ID: "tc-bg-long",
		Function: llm.ToolCallFunction{
			Name:      toolNameBash,
			Arguments: `{"command":"sleep 30","background":true}`,
		},
	}); err != nil {
		t.Fatalf("start long bg job: %v", err)
	}
	if len(e.engineActiveBgJobsFor("sen-ravi", "t-bg")) == 0 {
		t.Fatal("expected running bg job before cancel")
	}
	if _, err := e.Handle(context.Background(), Request{Op: "cancel", AgentID: "sen-ravi"}); err != nil {
		t.Fatalf("cancel sen-ravi: %v", err)
	}
	if active := e.engineActiveBgJobsFor("sen-ravi", "t-bg"); len(active) != 0 {
		t.Fatalf("expected 0 active bg jobs after cancel, got %+v", active)
	}
}

// TestUltraIncomingPeerMessagesVisibleAndDeduplicated verifies:
//   - Incoming delegation/steer peer messages are NOT swallowed in minimalistic view
//     and show their full readable instructions (not truncated to 1 header line).
//   - Outgoing "-> ..." peer lines remain collapsed in minimalistic view.
//   - collabDeliverEnvelope does not double-record incoming peer lines, and legacy
//     sessions containing "<- leader (delegate): ..." + "leader (delegate): ..." render once.
func TestUltraIncomingPeerMessagesVisibleAndDeduplicated(t *testing.T) {
	// 1. Verify collabDeliverEnvelope does not write a duplicate incoming "<- " line on recipient.
	st := &State{
		Agents: map[string]*Agent{
			Leader: {ID: Leader, Name: Leader, Role: Leader, Status: "running"},
			"s-ravi": {
				ID:     "s-ravi",
				Name:   "Ravi",
				Role:   "senior",
				Parent: Leader,
				Status: "idle",
			},
		},
	}
	collabDeliverEnvelope(st, st.Agents[Leader], st.Agents["s-ravi"], "t-1", "delegate", "Use qwen3.5 0.8B model for pace.core benchmark.", "")
	if len(st.Agents["s-ravi"].Transcript) != 0 {
		t.Fatalf("expected recipient transcript to wait for workerClaimWork (no duplicate <- line), got %+v", st.Agents["s-ravi"].Transcript)
	}
	if len(st.Agents[Leader].Transcript) != 1 || !strings.HasPrefix(st.Agents[Leader].Transcript[0].Text, "-> Ravi (delegate):") {
		t.Fatalf("expected sender transcript to record outgoing -> line, got %+v", st.Agents[Leader].Transcript)
	}

	// 2. Verify Senior minimalistic TUI view displays incoming peer messages prominently
	//    with full body, deduplicates legacy "<- " + full pairs, and collapses outgoing "-> ".
	baseAt := now() - 4000
	snap := Snapshot{
		Project: "/tmp/proj",
		Agents: []Agent{
			{ID: Leader, Name: Leader, Role: Leader, Status: "idle"},
			{
				ID:     "s-ravi",
				Name:   "Ravi",
				Role:   "senior",
				Parent: Leader,
				Status: "completed",
				TaskID: "t-1",
				Transcript: []Line{
					// Legacy double-entry pair: should render ONLY once with full body.
					{Kind: "peer", Text: "<- leader (delegate): [Delegation from leader] Use qwen3.5 0.8B...", At: baseAt},
					{Kind: "peer", Text: "leader (delegate): [Delegation from leader to Ravi]\nInstructions:\nUse qwen3.5 0.8B model for pace.core work and verify outputs.", At: baseAt + 10},
					{Kind: "thinking", Text: "for 1.1s\nChecking pace.core", At: baseAt + 200},
					{Kind: "tool", Text: `bash("ls"): exit_code: 0`, At: baseAt + 400},
					{Kind: "peer", Text: "-> leader (handoff): Done with benchmark", At: baseAt + 500},
					{Kind: "assistant", Text: "Benchmark finished cleanly.", At: baseAt + 600},
				},
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, _ Request) (Snapshot, error) { return snap, nil })
	ctx := termui.NewTestContext(120, 24)
	ui.OnResize(120, 24, ctx)
	ui.applySnapshot(snap, false, ctx)
	_ = ctx.DrainCommitted()

	ui.switchAgent("s-ravi", ctx)
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))

	if count := strings.Count(committed, "⇄ peer"); count != 1 {
		t.Fatalf("expected exactly 1 visible incoming peer block (deduplicated legacy pair, outgoing collapsed), got %d:\n%s", count, committed)
	}
	for _, want := range []string{
		"leader (delegate)",
		"Use qwen3.5 0.8B model for pace.core work",
		"▸ Thought 1 time, Tool call 1 time, 1 peer msg",
		"Benchmark finished cleanly.",
	} {
		if !strings.Contains(committed, want) {
			t.Fatalf("expected %q in Senior minimalistic transcript:\n%s", want, committed)
		}
	}
	if strings.Contains(committed, "<- leader (delegate)") {
		t.Fatalf("expected legacy duplicate '<- ' line to be suppressed:\n%s", committed)
	}
}

// TestUltraHandoffVisibleSetting verifies `/settings handoff-visible true|false`
// (and `/setting` alias + interactive `/settings` picker):
//   - Defaults to false: incoming handoff renders ONLY the single `⇄ peer · Nova (handoff)` line.
//   - Setting true via `/setting handoff-visible true` persists and immediately re-renders the full handoff body.
//   - Setting false via `/settings handoff-visible false` collapses back to the single `⇄ peer` line.
func TestUltraHandoffVisibleSetting(t *testing.T) {
	t.Setenv("EULER_SETTINGS_FILE", filepath.Join(t.TempDir(), "settings.json"))

	baseAt := now() - 2000
	snap := Snapshot{
		Project: "/tmp/proj",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "idle",
				Transcript: []Line{
					{Kind: "user", Text: "List tested models ready for review", At: baseAt},
					{
						Kind: "peer",
						Text: "e0c062a3757e1856 (handoff): [Group Completion Handoff | Senior: Nova (id=e0c062a3757e1856) | Status: completed]\nConsolidated Report:\n2 models are ready for review (req-00001, req-00002).",
						At:   baseAt + 500,
					},
					{Kind: "assistant", Text: "Two models are ready for review.", At: baseAt + 800},
				},
			},
			{
				ID:     "e0c062a3757e1856",
				Name:   "Nova",
				Role:   "senior",
				Parent: Leader,
				Status: "completed",
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, _ Request) (Snapshot, error) { return snap, nil })
	ctx := termui.NewTestContext(120, 24)
	ui.OnResize(120, 24, ctx)
	ui.applySnapshot(snap, false, ctx)

	// 1. Default handoff-visible=false: ONLY single `⇄ peer · Nova (handoff)` line, no body dump!
	if ui.userSettings.HandoffVisible {
		t.Fatal("expected default HandoffVisible=false")
	}
	initial := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(initial, "⇄ peer · Nova (handoff)") {
		t.Fatalf("expected 1-line incoming handoff header '⇄ peer · Nova (handoff)':\n%s", initial)
	}
	if strings.Contains(initial, "Group Completion Handoff") || strings.Contains(initial, "Consolidated Report") {
		t.Fatalf("expected handoff body hidden when handoff-visible=false:\n%s", initial)
	}

	// 2. `/setting handoff-visible true` enables full body, persists, and re-renders immediately.
	ui.dispatchSlashCommand("/setting handoff-visible true", ctx)
	if !ui.userSettings.HandoffVisible {
		t.Fatal("expected HandoffVisible=true after /setting handoff-visible true")
	}
	expanded := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(expanded, "Group Completion Handoff") || !strings.Contains(expanded, "req-00001") {
		t.Fatalf("expected full handoff body when handoff-visible=true:\n%s", expanded)
	}

	// 3. Interactive `/settings` picker opens, toggles row 0 (handoff-visible) back to false, and Enter saves.
	ui.dispatchSlashCommand("/settings", ctx)
	if ui.mode != tuiModeSettingsPicker {
		t.Fatalf("expected /settings to open interactive settings picker, got mode=%v", ui.mode)
	}
	pickerView := xansi.Strip(ui.View())
	if !strings.Contains(pickerView, "handoff-visible") || !strings.Contains(pickerView, "[true]") {
		t.Fatalf("expected settings picker to display handoff-visible [true]:\n%s", pickerView)
	}
	ui.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	ui.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ui.mode != tuiModePrompt || ui.userSettings.HandoffVisible {
		t.Fatalf("expected toggle+Enter to set HandoffVisible=false, mode=%v val=%v", ui.mode, ui.userSettings.HandoffVisible)
	}
	collapsedAgain := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(collapsedAgain, "⇄ peer · Nova (handoff)") || strings.Contains(collapsedAgain, "Consolidated Report") {
		t.Fatalf("expected handoff collapsed back to 1-line after toggling false:\n%s", collapsedAgain)
	}
}

// TestUltraMinimalisticUpdatesNeverResetScreen verifies that incremental updates
// on a Senior/Junior in minimalistic view (new thinking/tool/status lines,
// final assistant answer, and running -> waiting_peer/completed transitions)
// NEVER trigger ctx.ResetScreen(), eliminating terminal flickering.
func TestUltraMinimalisticUpdatesNeverResetScreen(t *testing.T) {
	baseAt := now() - 3000
	snap := Snapshot{
		Project: "/tmp/proj",
		Agents: []Agent{
			{ID: Leader, Name: Leader, Role: Leader, Status: "idle"},
			{
				ID:           "s-ravi",
				Name:         "Ravi",
				Role:         "senior",
				Parent:       Leader,
				Status:       "running",
				LiveActivity: "Thinking: (checking logs)",
				Transcript: []Line{
					{Kind: "peer", Text: "leader (delegate): Check test-ui status", At: baseAt},
					{Kind: "thinking", Text: "for 1.0s\nStep 1", At: baseAt + 200},
				},
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, _ Request) (Snapshot, error) { return snap, nil })
	ctx := termui.NewTestContext(120, 24)
	ui.OnResize(120, 24, ctx)
	ui.applySnapshot(snap, false, ctx)
	ui.switchAgent("s-ravi", ctx)
	_ = ctx.DrainCommitted()
	_ = ctx.TakeResetScreen() // clear initial switchAgent reset

	// 1. New tool + thinking lines arrive while Ravi is still running -> ZERO ResetScreen, ZERO commits.
	snap.Agents[1].Transcript = append(snap.Agents[1].Transcript,
		Line{Kind: "tool", Text: `bash("docker ps"): exit_code: 0`, At: baseAt + 600},
		Line{Kind: "thinking", Text: "for 1.5s\nStep 2", At: baseAt + 1200},
	)
	snap.Agents[1].LiveActivity = `Bash: (curl localhost)`
	ui.applySnapshot(snap, false, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("incremental inner-chain update in minimalistic view must NOT call ResetScreen (causes flicker)")
	}
	if commits := ctx.DrainCommitted(); len(commits) != 0 {
		t.Fatalf("expected 0 scrollback commits while inner-chain run stays live, got %v", commits)
	}
	liveView := xansi.Strip(ui.View())
	if !strings.Contains(liveView, "Thought 2 times, Tool call 1 time") {
		t.Fatalf("expected live spinner line to reflect updated counts:\n%s", liveView)
	}

	// 2. Final answer arrives and status becomes completed -> flushes single ▸ summary + answer, ZERO ResetScreen.
	snap.Agents[1].Status = "completed"
	snap.Agents[1].LiveActivity = ""
	snap.Agents[1].Transcript = append(snap.Agents[1].Transcript,
		Line{Kind: "assistant", Text: "All containers healthy.", At: baseAt + 2000},
	)
	ui.applySnapshot(snap, false, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("completing turn in minimalistic view must NOT call ResetScreen (causes flicker)")
	}
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, "▸ Thought 2 times, Tool call 1 time") || !strings.Contains(committed, "All containers healthy.") {
		t.Fatalf("expected incremental flush of ▸ summary + assistant answer:\n%s", committed)
	}

	// 3. New turn starts running, accumulates a tool call, then transitions to waiting_peer with no new lines ->
	//    flushes ▸ summary cleanly with ZERO ResetScreen.
	snap.Agents[1].Status = "running"
	snap.Agents[1].Transcript = append(snap.Agents[1].Transcript,
		Line{Kind: "tool", Text: `bash("bg start"): exit_code: 0`, At: baseAt + 2500},
	)
	ui.applySnapshot(snap, false, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("new turn inner-chain append must NOT call ResetScreen")
	}
	_ = ctx.DrainCommitted()

	snap.Agents[1].Status = "waiting_peer"
	ui.applySnapshot(snap, false, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("running -> waiting_peer transition must NOT call ResetScreen")
	}
	waitCommitted := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(waitCommitted, "▸ Tool call 1 time") {
		t.Fatalf("expected trailing inner run flushed on running -> waiting_peer:\n%s", waitCommitted)
	}
}

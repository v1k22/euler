package ultra

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/llm"
	"euler/internal/termui"
)

func tuiTypeString(p *ultraTUI, ctx *termui.Context, s string) {
	for _, r := range s {
		p.OnKey(termui.KeyEvent{Type: termui.KeyRune, Rune: r}, ctx)
	}
}

func tuiPressEnter(p *ultraTUI, ctx *termui.Context) {
	p.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
}

func tuiDrainEvent(t *testing.T, p *ultraTUI, ctx *termui.Context) {
	t.Helper()
	ev, ok := ctx.WaitEvent(2 * time.Second)
	if !ok {
		t.Fatalf("timed out waiting for async event")
	}
	p.OnEvent(ev, ctx)
}

func tuiStripANSI(s string) string {
	return xansi.Strip(s)
}

func tuiJoinCommitted(ctx *termui.Context) string {
	return tuiStripANSI(strings.Join(ctx.DrainCommitted(), "\n"))
}

func TestTUIRunNilCall(t *testing.T) {
	if err := RunTUI(nil); err == nil {
		t.Fatalf("expected error for nil call")
	}
}

func TestTUIPollUpdatesWhileTypingAndCommitsIncrementally(t *testing.T) {
	var mu sync.Mutex
	pollGate := make(chan struct{})
	pollCount := 0
	snap := Snapshot{
		Project: "/workspace/demo",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "running",
				Transcript: []Line{
					{Kind: "user", Text: "build the feature", At: 1000},
					{Kind: "assistant", Text: "Working on **auth** and `tokens`.", At: 1001},
				},
			},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		if req.Op != "status" {
			t.Errorf("unexpected op %q", req.Op)
		}
		mu.Lock()
		pollCount++
		n := pollCount
		mu.Unlock()
		if n == 1 {
			<-pollGate
		}
		mu.Lock()
		defer mu.Unlock()
		return snap, nil
	}

	ctx := termui.NewTestContext(80, 24)
	p := newUltraTUI(call, tuiWithPollTicks(2))
	defer p.shutdown()

	p.Init(ctx)
	_ = ctx.DrainCommitted() // discard startup banner

	// User types while the first status poll is still in flight.
	tuiTypeString(p, ctx, "my unfinished prompt")
	if got := p.input.Value(); got != "my unfinished prompt" {
		t.Fatalf("input = %q, want %q", got, "my unfinished prompt")
	}

	// Release the in-flight poll and deliver its event.
	close(pollGate)
	tuiDrainEvent(t, p, ctx)

	if got := p.input.Value(); got != "my unfinished prompt" {
		t.Fatalf("poll disturbed user input: got %q", got)
	}
	if ctx.TakeResetScreen() {
		t.Fatalf("incremental poll should not reset screen")
	}
	committed := tuiJoinCommitted(ctx)
	if !strings.Contains(committed, "build the feature") || !strings.Contains(committed, "Working on") || !strings.Contains(committed, "tokens") {
		t.Fatalf("expected initial transcript lines committed, got:\n%s", committed)
	}

	// Append a third line and trigger the next poll via OnTick.
	mu.Lock()
	snap.Agents[0].Transcript = append(snap.Agents[0].Transcript, Line{Kind: "status", Text: "all tests passed", At: 1002})
	mu.Unlock()

	p.OnTick(ctx)
	p.OnTick(ctx)
	tuiDrainEvent(t, p, ctx)

	if ctx.TakeResetScreen() {
		t.Fatalf("incremental append should not reset screen")
	}
	committed2 := tuiJoinCommitted(ctx)
	if !strings.Contains(committed2, "all tests passed") {
		t.Fatalf("expected new status line committed, got:\n%s", committed2)
	}
	if strings.Contains(committed2, "build the feature") {
		t.Fatalf("previous line should not be re-committed:\n%s", committed2)
	}
}

func TestTUITaskGroupTreeAndCompletedMembersOfActiveGroups(t *testing.T) {
	snap := Snapshot{
		Project: "/workspace/euler-ultra",
		Agents: []Agent{
			{ID: Leader, Name: Leader, Role: Leader, Status: "running"},
			{ID: "sen-1", Name: "backend", Role: "senior", Parent: Leader, TaskID: "t-auth", Status: "running"},
			{ID: "jun-done", Name: "tests", Role: "junior", Parent: "sen-1", TaskID: "t-auth", Status: "completed"},
			{ID: "jun-wait", Name: "schema", Role: "junior", Parent: "sen-1", TaskID: "t-auth", Status: "waiting_user"},
			{ID: "sen-old", Name: "docs", Role: "senior", Parent: Leader, TaskID: "t-old", Status: "completed"},
		},
		Tasks: []Task{
			{
				ID:      "t-auth",
				Title:   "Implement OAuth",
				Owner:   "sen-1",
				Status:  "running",
				Started: 100,
				Members: []string{"sen-1", "jun-done", "jun-wait"},
			},
			{
				ID:      "t-old",
				Title:   "Old Cleanup",
				Owner:   "sen-old",
				Status:  "completed",
				Started: 50,
				Members: []string{"sen-old"},
			},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		return snap, nil
	}

	ctx := termui.NewTestContext(100, 28)
	p := newUltraTUI(call)
	defer p.shutdown()

	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)

	view := tuiStripANSI(p.View())
	for _, want := range []string{
		"leader",
		"backend",
		"Implement OAuth",
		"tests",
		"completed",
		"schema",
		"waiting_user",
	} {
		if !strings.Contains(view, want) {
			t.Fatalf("passive view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Old Cleanup") || strings.Contains(view, "docs") {
		t.Fatalf("passive view should exclude completed task groups:\n%s", view)
	}

	// Open /agent-view picker: should include Leader, active group, and completed existing agents.
	tuiTypeString(p, ctx, "/agent-view")
	tuiPressEnter(p, ctx)
	if p.mode != tuiModeAgentPicker {
		t.Fatalf("expected agent picker mode")
	}
	pickerView := tuiStripANSI(p.View())
	for _, want := range []string{"leader", "backend", "Implement OAuth", "tests", "schema", "docs"} {
		if !strings.Contains(pickerView, want) {
			t.Fatalf("picker view missing %q:\n%s", want, pickerView)
		}
	}
}

func TestTUIAgentViewSwitchDraftsNoTranscriptMixingAndLeaderReturn(t *testing.T) {
	var mu sync.Mutex
	var recorded []Request
	snap := Snapshot{
		Project: "/workspace/app",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "idle",
				Transcript: []Line{
					{Kind: "user", Text: "LEADER_USER_MSG", At: 1},
					{Kind: "assistant", Text: "LEADER_ASSISTANT_MSG", At: 2},
				},
				// Private fields must never leak into rendered output.
				History: []llm.Message{{Role: "assistant", Content: "SECRET_HISTORY_DO_NOT_SHOW"}},
				Inbox:   []Envelope{{ID: "e1", Text: "SECRET_INBOX_DO_NOT_SHOW"}},
				Pending: &Envelope{ID: "e2", Text: "SECRET_PENDING_DO_NOT_SHOW"},
			},
			{
				ID:     "sen-1",
				Name:   "backend",
				Role:   "senior",
				Parent: Leader,
				TaskID: "t-1",
				Status: "running",
				Transcript: []Line{
					{Kind: "peer", Text: "from leader: build api", At: 3},
					{Kind: "tool", Text: "go test ./...\nok pkg/api", At: 4},
					{Kind: "assistant", Text: "SENIOR_ONLY_MSG", At: 5},
				},
			},
			{
				ID:     "jun-1",
				Name:   "tests",
				Role:   "junior",
				Parent: "sen-1",
				TaskID: "t-1",
				Status: "completed",
				Transcript: []Line{
					{Kind: "assistant", Text: "JUNIOR_ONLY_MSG", At: 6},
				},
			},
		},
		Tasks: []Task{
			{ID: "t-1", Title: "API Service", Owner: "sen-1", Status: "running", Members: []string{"sen-1", "jun-1"}},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		recorded = append(recorded, req)
		return snap, nil
	}

	ctx := termui.NewTestContext(90, 26)
	p := newUltraTUI(call, tuiWithPollTicks(1))
	defer p.shutdown()

	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)

	initialCommitted := tuiJoinCommitted(ctx)
	initialView := tuiStripANSI(p.View())
	for _, secret := range []string{"SECRET_HISTORY_DO_NOT_SHOW", "SECRET_INBOX_DO_NOT_SHOW", "SECRET_PENDING_DO_NOT_SHOW"} {
		if strings.Contains(initialCommitted, secret) || strings.Contains(initialView, secret) {
			t.Fatalf("private field leaked: %q", secret)
		}
	}
	if !strings.Contains(initialCommitted, "LEADER_ASSISTANT_MSG") {
		t.Fatalf("expected leader transcript committed, got:\n%s", initialCommitted)
	}
	if strings.Contains(initialCommitted, "SENIOR_ONLY_MSG") {
		t.Fatalf("senior transcript leaked into leader view:\n%s", initialCommitted)
	}

	// Type a draft for leader.
	tuiTypeString(p, ctx, "leader draft message")

	// Open picker via Shift+Tab (preserves draft), move down, then Esc dismisses without switching.
	p.OnKey(termui.KeyEvent{Type: termui.KeyShiftTab}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if p.mode != tuiModePrompt || p.activeAgent != Leader {
		t.Fatalf("Esc should dismiss picker without switching: mode=%v active=%q", p.mode, p.activeAgent)
	}
	if p.input.Value() != "leader draft message" {
		t.Fatalf("leader draft lost after Esc: %q", p.input.Value())
	}

	// Open picker again, navigate to backend (sen-1), and press Enter to attach.
	p.OnKey(termui.KeyEvent{Type: termui.KeyShiftTab}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	tuiPressEnter(p, ctx)

	if p.activeAgent != "sen-1" {
		t.Fatalf("activeAgent = %q, want sen-1", p.activeAgent)
	}
	if !ctx.TakeResetScreen() {
		t.Fatalf("switching agents must reset screen to prevent transcript mixing")
	}
	seniorCommitted := tuiJoinCommitted(ctx)
	if !strings.Contains(seniorCommitted, "SENIOR_ONLY_MSG") {
		t.Fatalf("expected senior transcript, got:\n%s", seniorCommitted)
	}
	if strings.Contains(seniorCommitted, "LEADER_USER_MSG") || strings.Contains(seniorCommitted, "LEADER_ASSISTANT_MSG") || strings.Contains(seniorCommitted, "JUNIOR_ONLY_MSG") {
		t.Fatalf("other agents' transcript leaked into senior view:\n%s", seniorCommitted)
	}
	seniorView := tuiStripANSI(p.View())
	if !strings.Contains(seniorView, "to: backend") || !strings.Contains(seniorView, "steer") {
		t.Fatalf("expected recipient label & steer hint for running senior:\n%s", seniorView)
	}
	if p.input.Value() != "" {
		t.Fatalf("new agent input should start empty, got %q", p.input.Value())
	}

	// Type draft + native bracketed paste on senior.
	tuiTypeString(p, ctx, "steer: ")
	p.OnKey(termui.KeyEvent{Type: termui.KeyPaste, Text: "line1\nline2\nline3"}, ctx)
	if got := p.input.Value(); got != "steer: [pasted 3 lines]" {
		t.Fatalf("senior display draft = %q", got)
	}

	// Background poll adds lines to BOTH leader and senior; only senior's line may commit.
	mu.Lock()
	snap.Agents[0].Transcript = append(snap.Agents[0].Transcript, Line{Kind: "assistant", Text: "LEADER_LATE_UPDATE", At: 10})
	snap.Agents[1].Transcript = append(snap.Agents[1].Transcript, Line{Kind: "assistant", Text: "SENIOR_LATE_UPDATE", At: 11})
	mu.Unlock()

	p.OnTick(ctx)
	tuiDrainEvent(t, p, ctx)

	deltaCommitted := tuiJoinCommitted(ctx)
	if !strings.Contains(deltaCommitted, "SENIOR_LATE_UPDATE") {
		t.Fatalf("expected senior update committed, got:\n%s", deltaCommitted)
	}
	if strings.Contains(deltaCommitted, "LEADER_LATE_UPDATE") {
		t.Fatalf("leader update leaked while viewing senior:\n%s", deltaCommitted)
	}

	// Return to Leader via picker (Shift+Tab -> Up -> Enter); verify drafts swapped cleanly.
	p.OnKey(termui.KeyEvent{Type: termui.KeyShiftTab}, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyUp}, ctx)
	tuiPressEnter(p, ctx)

	if p.activeAgent != Leader {
		t.Fatalf("expected return to leader, got %q", p.activeAgent)
	}
	if !ctx.TakeResetScreen() {
		t.Fatalf("returning to leader must reset screen")
	}
	leaderReturnCommitted := tuiJoinCommitted(ctx)
	if !strings.Contains(leaderReturnCommitted, "LEADER_LATE_UPDATE") || strings.Contains(leaderReturnCommitted, "SENIOR_ONLY_MSG") {
		t.Fatalf("leader transcript mismatch on return:\n%s", leaderReturnCommitted)
	}
	if got := p.input.Value(); got != "leader draft message" {
		t.Fatalf("leader draft not restored: got %q", got)
	}

	// Switch back to senior via /agent-view after clearing leader input, verify senior's draft & paste chip are preserved!
	p.input.SetValue("")
	tuiTypeString(p, ctx, "/agent-view")
	tuiPressEnter(p, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	tuiPressEnter(p, ctx)
	_ = ctx.TakeResetScreen()
	_ = ctx.DrainCommitted()

	if p.activeAgent != "sen-1" {
		t.Fatalf("expected sen-1, got %q", p.activeAgent)
	}
	if got := p.input.Value(); got != "steer: [pasted 3 lines]" {
		t.Fatalf("senior draft not preserved: got %q", got)
	}
	if got := p.input.ExpandedValue(); got != "steer: line1\nline2\nline3" {
		t.Fatalf("senior paste expansion lost: got %q", got)
	}

	// Submit steering prompt to senior and verify Request targets sen-1 with full expanded paste.
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	mu.Lock()
	var promptReq *Request
	for i := range recorded {
		if recorded[i].Op == "prompt" {
			r := recorded[i]
			promptReq = &r
		}
	}
	mu.Unlock()
	if promptReq == nil {
		t.Fatalf("expected prompt request")
	}
	if promptReq.AgentID != "sen-1" || promptReq.Text != "steer: line1\nline2\nline3" || promptReq.ReadOnly {
		t.Fatalf("unexpected prompt request: %+v", *promptReq)
	}
}

func TestTUIReadOnlyPromptPrefix(t *testing.T) {
	var gotReq Request
	call := func(ctx context.Context, req Request) (Snapshot, error) {
		if req.Op == "prompt" {
			gotReq = req
		}
		return Snapshot{Agents: []Agent{{ID: Leader, Name: Leader, Role: Leader, Status: "idle"}}}, nil
	}

	ctx := termui.NewTestContext(80, 24)
	p := newUltraTUI(call)
	defer p.shutdown()
	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)

	tuiTypeString(p, ctx, "READONLY audit the repository")
	if v := tuiStripANSI(p.View()); !strings.Contains(v, "READONLY") {
		t.Fatalf("expected READONLY indicator in top bar:\n%s", v)
	}
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	if gotReq.Op != "prompt" || gotReq.AgentID != Leader || !gotReq.ReadOnly || gotReq.Text != "READONLY audit the repository" {
		t.Fatalf("unexpected readonly prompt request: %+v", gotReq)
	}
}

func TestTUIPendingQuestionsNoFocusStealAndAnswerChoices(t *testing.T) {
	var mu sync.Mutex
	var answers []Request
	snap := Snapshot{
		Agents: []Agent{
			{ID: Leader, Name: Leader, Role: Leader, Status: "idle"},
			{ID: "sen-1", Name: "backend", Role: "senior", Parent: Leader, Status: "waiting_user"},
		},
		Questions: []Question{
			{
				ID:      "q-db123",
				AgentID: "sen-1",
				Text:    "Which SQL driver should we use?",
				Options: []string{"pgx (Recommended)", "database/sql", "gorm"},
			},
			{
				ID:      "q-port9",
				AgentID: Leader,
				Text:    "Which port should the server listen on?",
			},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		if req.Op == "answer" {
			answers = append(answers, req)
			var next []Question
			for _, q := range snap.Questions {
				if q.ID != req.ID {
					next = append(next, q)
				}
			}
			snap.Questions = next
		}
		return snap, nil
	}

	ctx := termui.NewTestContext(100, 26)
	p := newUltraTUI(call)
	defer p.shutdown()

	p.Init(ctx)
	_ = ctx.DrainCommitted()

	// User starts typing BEFORE the poll brings pending questions.
	tuiTypeString(p, ctx, "keep typing ")
	tuiDrainEvent(t, p, ctx)

	// Focus must remain on the input box and typing must continue seamlessly.
	if p.mode != tuiModePrompt || !p.input.Focused() {
		t.Fatalf("pending question stole focus: mode=%v focused=%v", p.mode, p.input.Focused())
	}
	tuiTypeString(p, ctx, "uninterrupted")
	if got := p.input.Value(); got != "keep typing uninterrupted" {
		t.Fatalf("input interrupted by question arrival: %q", got)
	}

	// View notifies pending questions without stealing focus.
	view := tuiStripANSI(p.View())
	if !strings.Contains(view, "q-db123") || !strings.Contains(view, "?2") {
		t.Fatalf("expected pending question alert in view:\n%s", view)
	}

	// /questions lists numbered choices including recommended.
	p.input.SetValue("")
	tuiTypeString(p, ctx, "/questions")
	tuiPressEnter(p, ctx)
	qOut := tuiJoinCommitted(ctx)
	for _, want := range []string{"q-db123", "1. pgx (Recommended)", "2. database/sql", "3. gorm", "q-port9"} {
		if !strings.Contains(qOut, want) {
			t.Fatalf("/questions output missing %q:\n%s", want, qOut)
		}
	}

	// /answer with numbered choice resolves to choice text (including recommended).
	tuiTypeString(p, ctx, "/answer q-db123 1")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	// /answer with unique prefix and free text.
	tuiTypeString(p, ctx, "/answer q-po 9090 custom port")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(answers) != 2 {
		t.Fatalf("expected 2 answers, got %d: %+v", len(answers), answers)
	}
	if answers[0].ID != "q-db123" || answers[0].Text != "pgx (Recommended)" {
		t.Fatalf("unexpected answer[0]: %+v", answers[0])
	}
	if answers[1].ID != "q-port9" || answers[1].Text != "9090 custom port" {
		t.Fatalf("unexpected answer[1]: %+v", answers[1])
	}

	// Free text on a question with options is preserved verbatim.
	gotFree := tuiResolveQuestionAnswer(Question{Options: []string{"pgx (Recommended)", "gorm"}}, "use sqlite instead")
	if gotFree != "use sqlite instead" {
		t.Fatalf("free text answer = %q, want verbatim", gotFree)
	}
	gotRec := tuiResolveQuestionAnswer(Question{Options: []string{"gorm", "pgx (Recommended)"}}, "recommended")
	if gotRec != "pgx (Recommended)" {
		t.Fatalf("recommended keyword = %q", gotRec)
	}
}

func TestTUICommandsProjectPauseResumeCancelAgentsLeasesHelpQuit(t *testing.T) {
	var mu sync.Mutex
	var ops []Request
	snap := Snapshot{
		Project: "/workspace/initial",
		Agents: []Agent{
			{ID: Leader, Name: Leader, Role: Leader, Status: "idle"},
			{ID: "sen-1", Name: "api", Role: "senior", Parent: Leader, Status: "running", Host: "box-a", Summary: "refactoring handlers"},
			{ID: "sen-2", Name: "old", Role: "senior", Parent: Leader, Status: "completed"},
		},
		Leases: []Lease{
			{Owner: "sen-1", Path: "/workspace/initial", Host: "box-a", Job: "go test ./...", Status: "running", PID: 4242},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		ops = append(ops, req)
		if req.Op == "project" {
			snap.Project = req.Project
		}
		return snap, nil
	}

	ctx := termui.NewTestContext(96, 26)
	p := newUltraTUI(call)
	defer p.shutdown()
	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)
	_ = ctx.DrainCommitted()

	// /project
	tuiTypeString(p, ctx, "/project /workspace/next")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	// /pause (defaults to active leader), /resume sen-1, /cancel api (by name)
	tuiTypeString(p, ctx, "/pause")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	tuiTypeString(p, ctx, "/resume sen-1")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	tuiTypeString(p, ctx, "/cancel api")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx)

	// /agents shows all agents including completed ones.
	_ = ctx.DrainCommitted()
	tuiTypeString(p, ctx, "/agents")
	tuiPressEnter(p, ctx)
	agentsOut := tuiJoinCommitted(ctx)
	for _, want := range []string{"leader", "api", "old", "completed", "box-a"} {
		if !strings.Contains(agentsOut, want) {
			t.Fatalf("/agents missing %q:\n%s", want, agentsOut)
		}
	}

	// /leases shows active leases.
	tuiTypeString(p, ctx, "/leases")
	tuiPressEnter(p, ctx)
	leasesOut := tuiJoinCommitted(ctx)
	for _, want := range []string{"api", "go test ./...", "4242", "box-a"} {
		if !strings.Contains(leasesOut, want) {
			t.Fatalf("/leases missing %q:\n%s", want, leasesOut)
		}
	}

	// /help shows key commands.
	tuiTypeString(p, ctx, "/help")
	tuiPressEnter(p, ctx)
	helpOut := tuiJoinCommitted(ctx)
	for _, want := range []string{"/agent-view", "/questions", "/answer", "/project", "/pause", "/resume", "/cancel", "/agents", "/leases", "/quit"} {
		if !strings.Contains(helpOut, want) {
			t.Fatalf("/help missing %q:\n%s", want, helpOut)
		}
	}

	// /quit detaches without stopping daemon.
	tuiTypeString(p, ctx, "/quit")
	tuiPressEnter(p, ctx)
	if !ctx.Quitting() {
		t.Fatalf("/quit should detach TUI")
	}

	mu.Lock()
	defer mu.Unlock()
	wantOps := map[string]Request{
		"project": {Op: "project", Project: "/workspace/next"},
		"pause":   {Op: "pause", AgentID: Leader},
		"resume":  {Op: "resume", AgentID: "sen-1"},
		"cancel":  {Op: "cancel", AgentID: "sen-1"},
	}
	seen := make(map[string]Request)
	for _, r := range ops {
		if r.Op == "stop" {
			t.Fatalf("/quit must detach and NEVER send Op:stop")
		}
		seen[r.Op] = r
	}
	for op, want := range wantOps {
		got, ok := seen[op]
		if !ok {
			t.Fatalf("missing request for op %q", op)
		}
		if got != want {
			t.Fatalf("op %q = %+v, want %+v", op, got, want)
		}
	}
}

func TestTUIErrorsAndStalePollOrdering(t *testing.T) {
	pollBlock := make(chan struct{})
	var mu sync.Mutex
	failPoll := true

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		switch req.Op {
		case "status":
			mu.Lock()
			fail := failPoll
			mu.Unlock()
			if fail {
				return Snapshot{}, errors.New("daemon unavailable")
			}
			<-pollBlock
			return Snapshot{Project: "/stale/project", Agents: []Agent{{ID: Leader, Name: Leader, Role: Leader, Status: "idle"}}}, nil
		case "project":
			return Snapshot{Project: "/fresh/project", Error: "project warning", Agents: []Agent{{ID: Leader, Name: Leader, Role: Leader, Status: "idle"}}}, nil
		default:
			return Snapshot{}, nil
		}
	}

	ctx := termui.NewTestContext(80, 24)
	p := newUltraTUI(call, tuiWithPollTicks(1))
	defer p.shutdown()

	p.Init(ctx)
	_ = ctx.DrainCommitted()
	tuiDrainEvent(t, p, ctx)

	errOut := tuiJoinCommitted(ctx)
	if !strings.Contains(errOut, "daemon unavailable") {
		t.Fatalf("expected poll error shown, got:\n%s", errOut)
	}

	// Second identical poll failure should not spam duplicate error blocks.
	p.OnTick(ctx)
	tuiDrainEvent(t, p, ctx)
	if dup := tuiJoinCommitted(ctx); dup != "" {
		t.Fatalf("identical poll error should not spam scrollback, got:\n%s", dup)
	}

	// Start a slow poll (seq N), then complete a newer /project action (seq N+1).
	mu.Lock()
	failPoll = false
	mu.Unlock()
	p.OnTick(ctx) // launches slow status poll

	tuiTypeString(p, ctx, "/project /fresh/project")
	tuiPressEnter(p, ctx)
	tuiDrainEvent(t, p, ctx) // action finishes first

	if p.snap.Project != "/fresh/project" {
		t.Fatalf("project = %q, want /fresh/project", p.snap.Project)
	}
	if snapErr := tuiJoinCommitted(ctx); !strings.Contains(snapErr, "project warning") {
		t.Fatalf("expected Snapshot.Error displayed, got:\n%s", snapErr)
	}

	// Now unblock the older status poll; stale snapshot must NOT overwrite /fresh/project.
	close(pollBlock)
	tuiDrainEvent(t, p, ctx)
	if p.snap.Project != "/fresh/project" {
		t.Fatalf("stale poll overwrote newer snapshot: got %q", p.snap.Project)
	}
}

func TestTUINarrowTerminalAndResize(t *testing.T) {
	snap := Snapshot{
		Project: "/very/long/workspace/path/euler-ultra-service",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "running",
				Transcript: []Line{
					{Kind: "user", Text: "Explain the architecture in detail please", At: 1},
					{Kind: "assistant", Text: "# Overview\n\nUses **multi-agent** orchestration with `bash` leases.", At: 2},
				},
			},
			{ID: "sen-1", Name: "very-long-senior-agent-name", Role: "senior", Parent: Leader, TaskID: "t-1", Status: "running"},
			{ID: "jun-1", Name: "very-long-junior-agent-name", Role: "junior", Parent: "sen-1", TaskID: "t-1", Status: "completed"},
		},
		Tasks: []Task{
			{ID: "t-1", Title: "Extremely long task title that must truncate cleanly", Owner: "sen-1", Status: "running", Members: []string{"sen-1", "jun-1"}},
		},
		Questions: []Question{
			{ID: "q-long-1", AgentID: "sen-1", Text: "Should we proceed with the full migration now?"},
		},
		Leases: []Lease{
			{Owner: "sen-1", Path: "/very/long/path", Host: "remote-host", Job: "go test -race ./...", Status: "running"},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) { return snap, nil }

	for _, dim := range [][2]int{{28, 12}, {20, 10}} {
		w, h := dim[0], dim[1]
		ctx := termui.NewTestContext(w, h)
		p := newUltraTUI(call)
		p.Init(ctx)
		tuiDrainEvent(t, p, ctx)

		for _, mode := range []string{"prompt", "picker"} {
			if mode == "picker" {
				p.openAgentPicker()
			}
			view := p.View()
			lines := strings.Split(view, "\n")
			if len(lines) > h {
				t.Fatalf("dim %dx%d (%s): view has %d lines > height %d:\n%s", w, h, mode, len(lines), h, tuiStripANSI(view))
			}
			for i, ln := range lines {
				if sw := xansi.StringWidth(ln); sw > w {
					t.Fatalf("dim %dx%d (%s): line %d width %d > %d: %q", w, h, mode, i, sw, w, tuiStripANSI(ln))
				}
			}
		}

		// Resize should reflow cleanly without panicking.
		p.OnResize(w+12, h+4, ctx)
		if !ctx.TakeResetScreen() {
			t.Fatalf("width change should reflow scrollback via ResetScreen")
		}
		if got := tuiJoinCommitted(ctx); !strings.Contains(got, "Overview") {
			t.Fatalf("reflowed transcript missing content:\n%s", got)
		}
		p.shutdown()
	}
}

func TestTUISlashSuggestNonSelectableTreeHeaderAndTranscriptRewrite(t *testing.T) {
	var mu sync.Mutex
	snap := Snapshot{
		Project: "/workspace/core",
		Agents: []Agent{
			{
				ID:     Leader,
				Name:   Leader,
				Role:   Leader,
				Status: "idle",
				Transcript: []Line{
					{Kind: "user", Text: "run checks", At: 1},
					{Kind: "status", Text: "dispatching", At: 2},
					{Kind: "tool", Text: "go vet ./...\nok", At: 3},
					{Kind: "peer", Text: "from junior: done", At: 4},
					{Kind: "error", Text: "minor warning", At: 5},
					{Kind: "assistant", Text: "All **checks** complete.", At: 6},
				},
			},
			{
				ID:     "jun-only",
				Name:   "linter",
				Role:   "junior",
				Parent: Leader,
				TaskID: "t-leader-owned",
				Status: "running",
			},
		},
		Tasks: []Task{
			{
				ID:      "t-leader-owned",
				Title:   "Lint Pass",
				Owner:   Leader,
				Status:  "running",
				Members: []string{"jun-only"},
			},
		},
	}

	call := func(ctx context.Context, req Request) (Snapshot, error) {
		mu.Lock()
		defer mu.Unlock()
		return snap, nil
	}

	ctx := termui.NewTestContext(80, 24)
	p := newUltraTUI(call, tuiWithPollTicks(1))
	defer p.shutdown()

	p.Init(ctx)
	tuiDrainEvent(t, p, ctx)

	out := tuiJoinCommitted(ctx)
	for _, want := range []string{"run checks", "dispatching", "go vet", "from junior: done", "minor warning", "checks"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing rendered transcript kind content %q:\n%s", want, out)
		}
	}

	// Non-prefix transcript rewrite (e.g., compaction) resets screen and re-commits cleanly.
	mu.Lock()
	snap.Agents[0].Transcript = []Line{{Kind: "assistant", Text: "Compacted summary.", At: 20}}
	mu.Unlock()
	p.OnTick(ctx)
	tuiDrainEvent(t, p, ctx)
	if !ctx.TakeResetScreen() {
		t.Fatalf("diverged transcript must reset screen")
	}
	rewritten := tuiJoinCommitted(ctx)
	if !strings.Contains(rewritten, "Compacted summary.") || strings.Contains(rewritten, "run checks") {
		t.Fatalf("unexpected rewritten transcript:\n%s", rewritten)
	}

	// Slash auto-suggest: /ag -> Tab completes to /agent-view (or /agents), Esc dismisses.
	tuiTypeString(p, ctx, "/ag")
	if sugs := p.slashSuggestions(); len(sugs) < 2 {
		t.Fatalf("expected >=2 slash suggestions for /ag, got %d", len(sugs))
	}
	p.OnKey(termui.KeyEvent{Type: termui.KeyTab}, ctx)
	if got := p.input.Value(); got != "/agent-view" {
		t.Fatalf("Tab completion = %q, want /agent-view", got)
	}
	p.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if len(p.slashSuggestions()) != 0 {
		t.Fatalf("Esc should dismiss slash suggestions")
	}

	// Enter executes /agent-view; picker has [leader, non-selectable Lint Pass header, jun-only].
	tuiPressEnter(p, ctx)
	if p.mode != tuiModeAgentPicker {
		t.Fatalf("expected agent picker open")
	}
	p.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	tuiPressEnter(p, ctx)
	if p.activeAgent != "jun-only" {
		t.Fatalf("Down should skip non-selectable task header and select jun-only, got %q", p.activeAgent)
	}
	_ = ctx.TakeResetScreen()
	_ = ctx.DrainCommitted()

	// /agent-view + Up + Enter skips non-selectable header back to leader.
	tuiTypeString(p, ctx, "/agent-view")
	tuiPressEnter(p, ctx)
	p.OnKey(termui.KeyEvent{Type: termui.KeyUp}, ctx)
	tuiPressEnter(p, ctx)
	if p.activeAgent != Leader {
		t.Fatalf("Up should skip non-selectable header and return to leader, got %q", p.activeAgent)
	}
}

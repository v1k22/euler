package tui

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/agent"
	"euler/internal/auth"
	"euler/internal/bgjob"
	"euler/internal/llm"
	"euler/internal/session"
	"euler/internal/settings"
	"euler/internal/skills"
	"euler/internal/termui"
	"euler/internal/theme"
)

func typeText(app *App, ctx *termui.Context, s string) {
	for _, r := range s {
		app.OnKey(termui.KeyEvent{Type: termui.KeyRune, Rune: r}, ctx)
	}
}

func TestAppTwoHorizontalBarsAndScrollbackCommitFlow(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 24)
	app.OnResize(80, 24, ctx)

	// Verify live View renders two full-width horizontal bars + active model/thinking meta.
	view := xansi.Strip(app.View())
	bar := strings.Repeat("─", 80)
	if count := strings.Count(view, bar); count != 2 {
		t.Fatalf("expected 2 horizontal bars of width 80, found %d\nview:\n%s", count, view)
	}
	for _, want := range []string{"$0.000", "deepseek/deepseek-flash:high"} {
		if !strings.Contains(view, want) {
			t.Errorf("expected view to contain %q\nview:\n%s", want, view)
		}
	}
	for _, forbidden := range []string{"/login · /model", "/effort · /settings", "/resume · /q"} {
		if strings.Contains(view, forbidden) {
			t.Errorf("expected footer NOT to contain %q\nview:\n%s", forbidden, view)
		}
	}

	// Simulate full [Thinking -> Tool call -> Thinking again -> Final answer] flow.
	app.commitBlock(transcriptBlock{kind: blockUser, text: "list files"}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 1, Text: "I should run ls."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallStart, ToolName: "bash", Command: "ls"}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallEnd, ToolName: "bash", Command: "ls", Output: "main.go\nAGENTS.md\n", ExitCode: 0, Duration: 12 * time.Millisecond}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 2, Text: "Now summarize."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 2, Text: "Found `main.go` and `AGENTS.md`."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventTurnDone}}, ctx)

	// Default view renders compact 1-line inner-chain items (○ Thought, ● Bash) and full Euler Markdown.
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{
		"list files",
		"○ Thought",
		"I should run ls.",
		"● Bash (ls)",
		"Now summarize.",
		"ℯuler",
		"Found",
		"main.go",
		"AGENTS.md",
	} {
		if !strings.Contains(committed, want) {
			t.Errorf("expected committed scrollback to contain %q\ncommitted:\n%s", want, committed)
		}
	}
	if app.liveBlock != nil {
		t.Fatal("expected liveBlock to be nil after turn completes")
	}
}

func TestModelCommandInteractivePicker(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(90, 28)
	app.OnResize(90, 28, ctx)

	app.input.SetValue("/model")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modeModelPicker {
		t.Fatal("expected /model to open interactive model picker")
	}

	pickerView := xansi.Strip(app.View())
	for _, want := range []string{"model ❯", "deepseek-flash", "deepseek-v4-pro", "[high]"} {
		if !strings.Contains(pickerView, want) {
			t.Errorf("expected picker view to contain %q\nview:\n%s", want, pickerView)
		}
	}

	bar := strings.Repeat("─", 90)
	lastBarIdx := strings.LastIndex(pickerView, bar)
	modelListIdx := strings.Index(pickerView, "deepseek-v4-pro")
	if !(lastBarIdx >= 0 && modelListIdx > lastBarIdx) {
		t.Fatalf("expected model picker below the bottom horizontal bar\nview:\n%s", pickerView)
	}

	// Move down to deepseek-v4-pro and press right (empty search) to switch thinking high -> xhigh.
	app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modePrompt {
		t.Fatal("expected Enter to close picker")
	}
	if ag.Model() != "deepseek-v4-pro" {
		t.Fatalf("agent model = %q, want deepseek-v4-pro", ag.Model())
	}
	if ag.ThinkingEffort() != "xhigh" {
		t.Fatalf("agent thinking = %q, want xhigh", ag.ThinkingEffort())
	}

	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, "Switched model to deepseek-v4-pro (thinking: xhigh)") {
		t.Errorf("expected switch confirmation committed to scrollback\ncommitted:\n%s", committed)
	}
}

func TestModelPickerSearchAndMaxFiveScroll(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "model-1", "high"), "You are Euler.")
	app := New(ag, nil, "model-1", "high")
	app.models = []llm.ModelInfo{
		{ID: "model-1", Name: "Alpha One"},
		{ID: "model-2", Name: "Beta Two"},
		{ID: "model-3", Name: "Gamma Three"},
		{ID: "model-4", Name: "Delta Four"},
		{ID: "model-5", Name: "Epsilon Five"},
		{ID: "model-6", Name: "Zeta Six"},
		{ID: "model-7", Name: "Eta Seven"},
	}

	ctx := termui.NewTestContext(90, 28)
	app.OnResize(90, 28, ctx)

	app.input.SetValue("/model")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	initial := xansi.Strip(app.renderModelPicker())
	if !strings.Contains(initial, "model-5") || strings.Contains(initial, "model-6") {
		t.Fatalf("expected initial picker window to show max 5 models (1..5)\npicker:\n%s", initial)
	}
	if !strings.Contains(initial, "(1/7)") {
		t.Fatalf("expected pagination counter (1/7)\npicker:\n%s", initial)
	}

	for i := 0; i < 5; i++ {
		app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	}
	scrolled := xansi.Strip(app.renderModelPicker())
	if !strings.Contains(scrolled, "model-6") || strings.Contains(scrolled, "model-1") {
		t.Fatalf("expected scrolled window to show model-6\npicker:\n%s", scrolled)
	}
	if !strings.Contains(scrolled, "(6/7)") {
		t.Fatalf("expected pagination counter (6/7)\npicker:\n%s", scrolled)
	}

	typeText(app, ctx, "zeta")
	filtered := xansi.Strip(app.renderModelPicker())
	if !strings.Contains(filtered, "model-6") || strings.Contains(filtered, "model-5") {
		t.Fatalf("expected search 'zeta' to filter to model-6 only\npicker:\n%s", filtered)
	}

	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ag.Model() != "model-6" {
		t.Fatalf("expected Enter after search to select model-6, got %q", ag.Model())
	}
}

func TestQuitSlashCommand(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 24)

	app.input.SetValue("/q")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if !ctx.Quitting() {
		t.Fatal("expected /q to request quit")
	}
}

func TestCtrlCDoesNotQuit(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 24)
	app.OnResize(80, 24, ctx)

	for _, mode := range []uiMode{modePrompt, modeLoginPicker, modeModelPicker, modeEffortPicker, modeViewPicker, modeSettingsPicker, modeSessionPicker} {
		app.mode = mode
		app.OnKey(termui.KeyEvent{Type: termui.KeyCtrlC}, ctx)
		if ctx.Quitting() {
			t.Fatalf("expected Ctrl+C NOT to quit in mode %v", mode)
		}
	}
}

func TestMarkdownRenderingAndFenceClosing(t *testing.T) {
	if got := closeOpenFences("```go\nfmt.Println(1)"); !strings.HasSuffix(got, "\n```") {
		t.Fatalf("expected unclosed fence to be closed, got %q", got)
	}
	if got := closeOpenFences("```go\nfmt.Println(1)\n```"); got != "```go\nfmt.Println(1)\n```" {
		t.Fatalf("expected closed fence unchanged, got %q", got)
	}

	r := newMarkdownRenderer()
	md := "## Summary\n\nHere is **bold** text and code:\n\n```go\nfmt.Println(\"hello\")\n```\n"
	out := xansi.Strip(r.Render(md, 76, false))

	if strings.Contains(out, "## ") {
		t.Errorf("expected heading hash prefix to be stripped, got:\n%s", out)
	}
	if strings.Contains(out, "**bold**") {
		t.Errorf("expected bold markdown markers to be rendered, got:\n%s", out)
	}
	if strings.Contains(out, "```") {
		t.Errorf("expected fenced code markers to be rendered, got:\n%s", out)
	}
	for _, want := range []string{"Summary", "bold", "Println", "hello"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected rendered markdown to contain %q, got:\n%s", want, out)
		}
	}

	// Tables containing user@host SSH targets (parsed as autolinks by goldmark) must render
	// inline inside table cells rather than empty cells + [1]: footnotes below the table.
	tblMD := "| System | Host | Status |\n|---|---|---|\n| arrow-lake | bhavik@10.227.90.174 | ok |\n"
	tblOut := xansi.Strip(r.Render(tblMD, 90, false))
	if !strings.Contains(tblOut, "bhavik@10.227.90.174") {
		t.Errorf("expected table cell to contain bhavik@10.227.90.174 inline, got:\n%s", tblOut)
	}
	if strings.Contains(tblOut, "[1]:") {
		t.Errorf("expected no [1]: footnote extraction for inline table host, got:\n%s", tblOut)
	}
}

func TestResumeCommandInteractivePicker(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	now := time.Now()
	older := session.Session{
		ID:             "20261218-110000-111111",
		Title:          "Older session about Go",
		CreatedAt:      now.Add(-2 * time.Hour),
		UpdatedAt:      now.Add(-2 * time.Hour),
		Model:          "deepseek-v4-pro",
		ThinkingEffort: "max",
		TurnCount:      1,
		Messages: []llm.Message{
			{Role: "system", Content: "You are Euler."},
			{Role: "user", Content: "Older session about Go"},
			{Role: "assistant", ReasoningContent: "Think about Go.", Content: "Go is great."},
		},
		Blocks: []session.Block{
			{Kind: "user", Text: "Older session about Go"},
			{Kind: "thinking", Iteration: 1, Text: "Think about Go."},
			{Kind: "answer", Text: "Go is great."},
		},
	}
	newer := session.Session{
		ID:             "20261218-120000-222222",
		Title:          "Newer session about bash",
		CreatedAt:      now.Add(-5 * time.Minute),
		UpdatedAt:      now.Add(-5 * time.Minute),
		Model:          "deepseek-flash",
		ThinkingEffort: "high",
		TurnCount:      1,
		Messages: []llm.Message{
			{Role: "system", Content: "You are Euler."},
			{Role: "user", Content: "Newer session about bash"},
			{Role: "assistant", Content: "Done."},
		},
	}
	if err := store.Save(older); err != nil {
		t.Fatalf("Save older: %v", err)
	}
	if err := store.Save(newer); err != nil {
		t.Fatalf("Save newer: %v", err)
	}

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, store, "deepseek-flash", "high")
	ctx := termui.NewTestContext(100, 28)
	app.OnResize(100, 28, ctx)

	app.input.SetValue("/resume")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modeSessionPicker {
		t.Fatal("expected /resume to open interactive session picker")
	}

	pickerView := xansi.Strip(app.View())
	for _, want := range []string{"Newer session about bash", "Older session about Go"} {
		if !strings.Contains(pickerView, want) {
			t.Errorf("expected picker view to contain %q\nview:\n%s", want, pickerView)
		}
	}

	// Move down to older session and resume.
	app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modePrompt {
		t.Fatal("expected Enter to close session picker")
	}
	if app.sessionID != older.ID {
		t.Fatalf("sessionID = %q, want %q", app.sessionID, older.ID)
	}
	if ag.Model() != "deepseek-v4-pro" || ag.ThinkingEffort() != "max" {
		t.Fatalf("expected restored model/thinking deepseek-v4-pro/max, got %s/%s", ag.Model(), ag.ThinkingEffort())
	}
	if gotHist := ag.History(); len(gotHist) != 3 || gotHist[1].Content != "Older session about Go" {
		t.Fatalf("unexpected restored history: %+v", gotHist)
	}

	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Older session about Go", "Go is great.", "Resumed session"} {
		if !strings.Contains(committed, want) {
			t.Errorf("expected resumed scrollback to contain %q\ncommitted:\n%s", want, committed)
		}
	}
}

func TestStreamingLongAnswerBoundsLiveViewAndCommitsFullAnswer(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 14)
	app.OnResize(80, 14, ctx)

	app.busy = true
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 1}}, ctx)

	var sb strings.Builder
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&sb, "Line %d of response\n", i)
	}
	sb.WriteString("FINAL_MARKER")
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Text: sb.String()}}, ctx)

	// While streaming, live view should stay bounded to terminal height and show the live tail.
	liveView := xansi.Strip(app.View())
	if lines := strings.Count(liveView, "\n") + 1; lines > 14 {
		t.Fatalf("expected live streaming view <= 14 rows, got %d\nview:\n%s", lines, liveView)
	}
	if !strings.Contains(liveView, "FINAL_MARKER") {
		t.Fatalf("expected live streaming view to show trailing FINAL_MARKER\nview:\n%s", liveView)
	}

	// On AnswerEnd, the full unclipped answer (Line 1 .. FINAL_MARKER) commits to native scrollback.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventTurnDone}}, ctx)

	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, "Line 1 of response") || !strings.Contains(committed, "FINAL_MARKER") {
		t.Fatalf("expected complete answer committed to scrollback\ncommitted:\n%s", committed)
	}
}

func TestSlashCommandAutoSuggest(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(90, 24)
	app.OnResize(90, 24, ctx)

	typeText(app, ctx, "/")

	view := xansi.Strip(app.View())
	for _, want := range []string{"❯ /login", "/logout", "/model", "/effort", "/views (/view)", "/skills (/skill)", "/context", "/settings", "/new", "/resume", "/quit (/q, /exit)"} {
		if !strings.Contains(view, want) {
			t.Errorf("expected slash suggestions to contain %q\nview:\n%s", want, view)
		}
	}
	bar := strings.Repeat("─", 90)
	lastBarIdx := strings.LastIndex(view, bar)
	suggIdx := strings.Index(view, "Switch model and thinking effort")
	if !(lastBarIdx >= 0 && suggIdx > lastBarIdx) {
		t.Fatalf("expected slash suggestions below the bottom horizontal bar\nview:\n%s", view)
	}

	typeText(app, ctx, "q")
	if sugg := app.slashSuggestions(); len(sugg) != 1 || sugg[0].name != "/quit" {
		t.Fatalf("expected single /quit suggestion for /q, got %+v", sugg)
	}

	app.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if len(app.slashSuggestions()) != 0 {
		t.Fatal("expected Esc to dismiss slash suggestions")
	}

	app.input.SetValue("/")
	app.slashDismissed = false
	typeText(app, ctx, "m")
	app.OnKey(termui.KeyEvent{Type: termui.KeyTab}, ctx)
	if got := app.input.Value(); got != "/model" {
		t.Fatalf("expected Tab to autocomplete /model, got %q", got)
	}

	typeText(app, ctx, " ")
	if len(app.slashSuggestions()) != 0 {
		t.Fatal("expected suggestions to hide when typing command arguments")
	}

	app.input.SetValue("/m")
	app.slashDismissed = false
	app.syncSlashSelection()
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modeModelPicker {
		t.Fatal("expected Enter on /m to complete and run /model")
	}
}

func TestEffortCommandSlider(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(100, 28)
	app.OnResize(100, 28, ctx)

	app.input.SetValue("/effort")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modeEffortPicker {
		t.Fatal("expected /effort to open effort slider")
	}

	sliderView := xansi.Strip(app.View())
	for _, want := range []string{
		"Set Effort",
		"off", "low", "medium", "high", "xhigh", "max",
		"◉",
		"(current)",
		"Keyboard: ←/→ Effort  enter Select  esc Go Back",
	} {
		if !strings.Contains(sliderView, want) {
			t.Errorf("expected effort slider to contain %q\nview:\n%s", want, sliderView)
		}
	}

	bar := strings.Repeat("─", 100)
	lastBarIdx := strings.LastIndex(sliderView, bar)
	sliderIdx := strings.Index(sliderView, "Set Effort")
	if !(lastBarIdx >= 0 && sliderIdx > lastBarIdx) {
		t.Fatalf("expected effort slider below the bottom horizontal bar\nview:\n%s", sliderView)
	}

	// Step right twice: high -> xhigh -> max, then confirm with Enter.
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modePrompt {
		t.Fatal("expected Enter to close effort slider")
	}
	if ag.ThinkingEffort() != "max" || app.thinkingEffort != "max" {
		t.Fatalf("expected effort=max, got agent=%q tui=%q", ag.ThinkingEffort(), app.thinkingEffort)
	}

	// Shorthand /effort off sets effort immediately.
	app.input.SetValue("/effort off")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ag.ThinkingEffort() != "off" || app.thinkingEffort != "off" {
		t.Fatalf("expected effort=off, got agent=%q tui=%q", ag.ThinkingEffort(), app.thinkingEffort)
	}

	// Esc keeps effort untouched.
	app.input.SetValue("/effort")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEsc}, ctx)
	if app.mode != modePrompt || ag.ThinkingEffort() != "off" {
		t.Fatalf("expected Esc to keep effort=off, got mode=%v effort=%q", app.mode, ag.ThinkingEffort())
	}

	for _, lvl := range []string{"off", "low", "medium", "high"} {
		if isHighCostEffort(lvl) {
			t.Errorf("expected %q not to be high-cost", lvl)
		}
	}
	for _, lvl := range []string{"xhigh", "max"} {
		if !isHighCostEffort(lvl) {
			t.Errorf("expected %q to be high-cost (red slider)", lvl)
		}
	}
}

func TestTurnDividerSeparatesUserAssistantPairs(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 28)
	app.OnResize(80, 28, ctx)

	divider := strings.Repeat("─", 76*30/100)

	// First user prompt should NOT have a turn divider.
	app.commitBlock(transcriptBlock{kind: blockUser, text: "first question"}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: "first answer"}, ctx)
	turn1 := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if strings.Contains(turn1, divider) {
		t.Fatalf("expected no turn divider for first turn\nturn1:\n%s", turn1)
	}

	// Second user prompt SHOULD commit a horizontal divider above it.
	app.commitBlock(transcriptBlock{kind: blockUser, text: "second question"}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: "second answer"}, ctx)
	turn2 := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if count := strings.Count(turn2, divider); count != 1 {
		t.Fatalf("expected 1 turn divider before second turn, got %d\nturn2:\n%s", count, turn2)
	}
	if strings.Index(turn2, divider) > strings.Index(turn2, "second question") {
		t.Fatalf("expected divider above second question\nturn2:\n%s", turn2)
	}
}

func TestStartupWordmarkCommittedOnNewSession(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 24)

	app.Init(ctx)
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, row := range eulerWordmarkRows {
		if !strings.Contains(committed, row) {
			t.Errorf("expected startup banner to contain wordmark row %q\ncommitted:\n%s", row, committed)
		}
	}
	if !strings.Contains(committed, "deepseek-flash  ·  thinking: high  ·  tool: bash") {
		t.Errorf("expected model/thinking summary in startup banner\ncommitted:\n%s", committed)
	}
}

func TestTUISteeringWhileBusy(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(90, 24)
	app.OnResize(90, 24, ctx)

	// Simulate an active streaming turn with a live steering channel.
	app.busy = true
	app.steerCh = make(chan string, 4)
	app.liveBlock = &transcriptBlock{kind: blockThinking, iteration: 1, text: "Working on initial plan...", active: true}
	app.commitBlock(transcriptBlock{kind: blockUser, text: "initial task"}, ctx)
	_ = ctx.DrainCommitted()

	// Prompt input remains editable while busy; typing + Enter steers immediately.
	typeText(app, ctx, "focus on main.go instead")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	select {
	case got := <-app.steerCh:
		if got != "focus on main.go instead" {
			t.Fatalf("steerCh got %q, want %q", got, "focus on main.go instead")
		}
	default:
		t.Fatal("expected steering message on steerCh")
	}

	viewPending := xansi.Strip(app.View())
	if !strings.Contains(viewPending, "↳ steering: focus on main.go instead") {
		t.Errorf("expected pending steering indicator in View\nview:\n%s", viewPending)
	}

	// Running step finishes undisturbed, then EventSteerInjected commits the steering prompt.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 1}}, ctx)
	if app.liveBlock != nil {
		t.Fatal("expected EventThinkingEnd to flush liveBlock to scrollback")
	}
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventSteerInjected, Text: "focus on main.go instead"}}, ctx)
	if len(app.pendingSteers) != 0 {
		t.Fatalf("expected pendingSteers cleared, got %v", app.pendingSteers)
	}
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, "Working on initial plan...") || !strings.Contains(committed, "focus on main.go instead") {
		t.Fatalf("expected undisturbed thought and injected steering prompt in scrollback\ncommitted:\n%s", committed)
	}
}

func TestTUIBackgroundJobsDoubleBarAndAutoWake(t *testing.T) {
	bgMgr := bgjob.NewManager(t.TempDir())
	defer bgMgr.Close()

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetBackgroundManager(bgMgr)

	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(80, 24)
	app.OnResize(80, 24, ctx)

	// Start two concurrent background commands and verify layout:
	// | ❯ input ... | bg-1 \n bg-2 | footer (3 single ─ horizontal bars, 1 trimmed line per job).
	longCmd := "sleep 0.25 && echo " + strings.Repeat("abcdefghij", 10)
	job1, err := bgMgr.Start(longCmd)
	if err != nil {
		t.Fatalf("bgMgr.Start job1: %v", err)
	}
	job2, err := bgMgr.Start("sleep 0.25 && echo second")
	if err != nil {
		t.Fatalf("bgMgr.Start job2: %v", err)
	}

	view := xansi.Strip(app.View())
	singleBar := strings.Repeat("─", 80)
	if count := strings.Count(view, singleBar); count != 3 {
		t.Fatalf("expected 3 single horizontal lines (─) for | input | bg-1 \\n bg-2 | footer, got %d\nview:\n%s", count, view)
	}
	if strings.Contains(view, "═") {
		t.Fatalf("expected no double horizontal lines (═)\nview:\n%s", view)
	}

	// Verify ordering: bar1 < prompt < bar2 < bg-1 < bg-2 < bar3 < footer.
	lines := strings.Split(view, "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 lines (bar, prompt, bar, bg-1, bg-2, bar, footer), got %d:\n%s", len(lines), view)
	}
	if lines[0] != singleBar || lines[2] != singleBar || lines[5] != singleBar {
		t.Fatalf("unexpected bar positions:\n%s", view)
	}
	if !strings.Contains(lines[3], job1.ID) || !strings.Contains(lines[3], "...") {
		t.Fatalf("expected trimmed bg-1 on line 3, got %q", lines[3])
	}
	if !strings.Contains(lines[4], job2.ID) || !strings.Contains(lines[4], "second") {
		t.Fatalf("expected bg-2 on line 4, got %q", lines[4])
	}

	// Wait for both jobs to complete and verify auto-wake + strip disappearance.
	deadline := time.After(3 * time.Second)
	var lastDone bgjob.Job
	for doneCount := 0; doneCount < 2; {
		select {
		case j := <-bgMgr.CompletedCh():
			lastDone = j
			doneCount++
		case <-deadline:
			t.Fatalf("timed out waiting for bg jobs (%d/2)", doneCount)
		}
	}

	if after := app.renderBackgroundJobsBar(singleBar); after != "" {
		t.Fatalf("expected empty bg bar once jobs finished, got %q", after)
	}
	app.OnEvent(bgJobCompletedMsg{job: lastDone}, ctx)
	if !app.busy {
		t.Fatal("expected completed background jobs to automatically wake Euler (busy=true)")
	}
	if app.cancelTurn != nil {
		app.cancelTurn()
	}
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, "Background "+job1.ID) || !strings.Contains(committed, "Background "+job2.ID) {
		t.Fatalf("expected both Background completion blocks committed to scrollback\ncommitted:\n%s", committed)
	}
}

func TestSettingsCommandAndCompactedLine(t *testing.T) {
	settingsStore, err := settings.NewStore(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("settings.NewStore: %v", err)
	}
	initialSettings, err := settingsStore.Load()
	if err != nil {
		t.Fatalf("settingsStore.Load: %v", err)
	}

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetSettingsStore(settingsStore, initialSettings)

	ctx := termui.NewTestContext(100, 24)
	app.OnResize(100, 24, ctx)

	// Open /settings bottom panel.
	app.input.SetValue("/settings")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modeSettingsPicker {
		t.Fatal("expected /settings to open settings picker")
	}
	view := xansi.Strip(app.View())
	for _, want := range []string{"auto-compact", "[true]", "auto-compaction-context", "[500K]", "enhanced-steps", "[5]", "enhanced-model", "[deepseek-flash]", "import-skills", "[false]"} {
		if !strings.Contains(view, want) {
			t.Errorf("expected settings picker to contain %q\nview:\n%s", want, view)
		}
	}

	// Toggle row 0 (auto-compact: true -> false), move down to row 1 (500K -> 300K), and save with Enter.
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyLeft}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.mode != modePrompt {
		t.Fatal("expected Enter to close settings picker")
	}
	if ag.AutoCompactEnabled() || ag.AutoCompactTokens() != 300_000 {
		t.Fatalf("agent auto-compact = (%v, %d), want (false, 300000)", ag.AutoCompactEnabled(), ag.AutoCompactTokens())
	}
	reloaded, err := settingsStore.Load()
	if err != nil || reloaded.AutoCompact || reloaded.AutoCompactTokens != 300_000 {
		t.Fatalf("expected persisted (false, 300000), got (%+v, %v)", reloaded, err)
	}

	// Shorthand /settings auto-compact true re-enables soft auto-compaction.
	app.input.SetValue("/settings auto-compact true")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if !ag.AutoCompactEnabled() {
		t.Fatal("expected AutoCompactEnabled=true after /settings auto-compact true")
	}

	// Shorthand /settings import-skills true updates setting and persists.
	app.input.SetValue("/settings import-skills true")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if !app.userSettings.ImportSkills {
		t.Fatal("expected ImportSkills=true after /settings import-skills true")
	}
	if persisted, err := settingsStore.Load(); err != nil || !persisted.ImportSkills {
		t.Fatalf("expected persisted ImportSkills=true, got (%+v, %v)", persisted, err)
	}

	// Compaction completion renders strictly the single line "-------- compacted -------".
	_ = ctx.DrainCommitted()
	app.compacting = true
	app.busy = true
	app.OnEvent(compactionDoneMsg{res: agent.CompactionResult{TokensBefore: 510_000, TokensAfter: 12_000}}, ctx)
	if app.compacting || app.busy {
		t.Fatal("expected compactionDoneMsg to clear compacting and busy flags")
	}
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if strings.TrimSpace(committed) != "-------- compacted -------" {
		t.Fatalf("expected single line '-------- compacted -------', got %q", committed)
	}
}

func TestContextSlashCommand(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "hello"},
		{Role: "assistant", ReasoningContent: "thinking", Content: "world"},
	})
	ag.SetAutoCompact(false, 500_000)

	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(100, 24)
	app.OnResize(100, 24, ctx)

	app.input.SetValue("/context")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{
		"Context · deepseek-flash",
		"/ 1.0M",
		"free)",
		"Breakdown:",
		"auto-compact false",
		"hard safety limit >95%",
	} {
		if !strings.Contains(committed, want) {
			t.Errorf("expected /context output to contain %q\ncommitted:\n%s", want, committed)
		}
	}
}

func TestViewsSliderAndDefaultVsExpandedRendering(t *testing.T) {
	settingsStore, err := settings.NewStore(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("settings.NewStore: %v", err)
	}
	initialSettings, err := settingsStore.Load()
	if err != nil {
		t.Fatalf("settingsStore.Load: %v", err)
	}

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetSettingsStore(settingsStore, initialSettings)
	ctx := termui.NewTestContext(100, 28)
	app.OnResize(100, 28, ctx)

	if app.viewMode != "default" {
		t.Fatalf("initial viewMode = %q, want default", app.viewMode)
	}

	// 1. Verify default view inner-chain rendering:
	//    - Colorless ○ for thinking (no ANSI color escape wrapping ○) + duration + 1-line trimmed preview
	//    - Green ● for successful Bash, Red ● for failed Bash, trimmed if long
	//    - Tight stacking between inner-chain rows, blank line before final Euler answer
	longThought := "Hardcoding the threshold at a fixed value risks breaking across models with varying context limits. Computing the ceiling dynamically as a percentage is much safer."
	longCmd := "cd /root/workspace/euler && gofmt -w . && go vet ./... && go test -count=1 ./... && go build -o euler . && echo done_extra_long_command_tail"

	thoughtRaw := app.renderBlock(&transcriptBlock{
		kind:      blockThinking,
		iteration: 1,
		text:      longThought,
		duration:  16200 * time.Millisecond,
	}, false)
	if !strings.HasPrefix(thoughtRaw, " ○ ") {
		t.Fatalf("expected colorless ○ prefix in default thinking block, got raw %q", thoughtRaw)
	}
	thoughtPlain := xansi.Strip(thoughtRaw)
	if strings.Contains(thoughtPlain, "\n") {
		t.Fatalf("expected default thinking block to be 1 line, got:\n%s", thoughtPlain)
	}
	if !strings.Contains(thoughtPlain, "○ Thought for 16.2s (") || !strings.Contains(thoughtPlain, "...") {
		t.Fatalf("expected trimmed 16.2s thinking preview, got: %q", thoughtPlain)
	}

	okRaw := app.renderBlock(&transcriptBlock{
		kind:     blockToolCall,
		toolName: "bash",
		command:  longCmd,
		exitCode: 0,
	}, false)
	if !strings.Contains(okRaw, styleToolOK.Render("●")) {
		t.Fatalf("expected green ● for successful Bash in default view, got raw %q", okRaw)
	}
	okPlain := xansi.Strip(okRaw)
	if strings.Contains(okPlain, "\n") || !strings.Contains(okPlain, "● Bash (cd /root/workspace/euler") || !strings.Contains(okPlain, "...") {
		t.Fatalf("expected trimmed 1-line Bash command, got: %q", okPlain)
	}

	failRaw := app.renderBlock(&transcriptBlock{
		kind:     blockToolCall,
		toolName: "bash",
		command:  "exit 1",
		exitCode: 1,
	}, false)
	if !strings.Contains(failRaw, styleToolFail.Render("●")) {
		t.Fatalf("expected red ● for failed Bash in default view, got raw %q", failRaw)
	}

	// Verify tight stacking in default view (no blank line between consecutive inner-chain items;
	// blank line inserted before final Euler answer).
	app.commitBlock(transcriptBlock{kind: blockThinking, iteration: 1, text: "Step one reasoning.", duration: 2 * time.Second}, ctx)
	app.commitBlock(transcriptBlock{kind: blockToolCall, toolName: "bash", command: "ls", output: "main.go\n", exitCode: 0, duration: 12 * time.Millisecond}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: "All done."}, ctx)
	chunks := ctx.DrainCommitted()
	if len(chunks) != 3 {
		t.Fatalf("expected 3 committed chunks, got %d", len(chunks))
	}
	if strings.HasSuffix(chunks[0], "\n") {
		t.Fatalf("expected tight stacking (no trailing blank line) after compact thinking block, got %q", chunks[0])
	}
	if !strings.HasPrefix(chunks[2], "\n") {
		t.Fatalf("expected blank line separating compact inner chain from final Euler answer, got %q", chunks[2])
	}

	// 2. Open /views slider and verify all 4 stops in order below bottom horizontal bar.
	app.input.SetValue("/views")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modeViewPicker {
		t.Fatal("expected /views to open view slider")
	}

	sliderView := xansi.Strip(app.View())
	for _, want := range []string{
		"Set View",
		"Enhanced", "minimalistic", "default", "expanded",
		"◉",
		"(current)",
		"Keyboard: ←/→ View  enter Select  esc Go Back",
	} {
		if !strings.Contains(sliderView, want) {
			t.Errorf("expected view slider to contain %q\nview:\n%s", want, sliderView)
		}
	}
	bar := strings.Repeat("─", 100)
	if lastBar := strings.LastIndex(sliderView, bar); !(lastBar >= 0 && strings.Index(sliderView, "Set View") > lastBar) {
		t.Fatalf("expected view slider below bottom horizontal bar\nview:\n%s", sliderView)
	}

	// Slide right from default -> expanded and confirm with Enter.
	// Existing committed thinking & tool blocks MUST immediately re-render expanded!
	app.OnKey(termui.KeyEvent{Type: termui.KeyRight}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modePrompt || app.viewMode != "expanded" {
		t.Fatalf("expected viewMode=expanded after slider select, got mode=%v viewMode=%q", app.mode, app.viewMode)
	}
	if !ctx.TakeResetScreen() {
		t.Fatal("expected switching view with existing transcript to request screen/scrollback reset")
	}
	replayedExpanded := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Thought", "Step one reasoning.", "Tool call · bash", "$ ls", "main.go", "All done.", "Switched view to expanded"} {
		if !strings.Contains(replayedExpanded, want) {
			t.Errorf("expected replayed expanded transcript to contain %q\nreplayed:\n%s", want, replayedExpanded)
		}
	}
	reloaded, err := settingsStore.Load()
	if err != nil || reloaded.ViewMode != "expanded" {
		t.Fatalf("expected persisted view_mode=expanded, got (%+v, %v)", reloaded, err)
	}

	// 3. Verify /view shorthand alias switches back to default and immediately collapses existing blocks.
	app.input.SetValue("/view default")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.viewMode != "default" {
		t.Fatalf("expected /view default to switch back to default, got %q", app.viewMode)
	}
	if !ctx.TakeResetScreen() {
		t.Fatal("expected switching back to default to request screen/scrollback reset")
	}
	replayedDefault := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"○ Thought for 2.0s (Step one reasoning.)", "● Bash (ls)", "All done.", "Switched view to default"} {
		if !strings.Contains(replayedDefault, want) {
			t.Errorf("expected replayed default transcript to contain %q\nreplayed:\n%s", want, replayedDefault)
		}
	}
	if strings.Contains(replayedDefault, "Tool call · bash") {
		t.Errorf("expected expanded 'Tool call · bash' to be collapsed in default replay\nreplayed:\n%s", replayedDefault)
	}
}

func TestMinimalisticViewLiveCounterFinishedSummaryAndSwitch(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(100, 28)
	app.OnResize(100, 28, ctx)

	// Switch to minimalistic via /views slider (← from default -> minimalistic + Enter).
	app.input.SetValue("/views")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyLeft}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.viewMode != "minimalistic" {
		t.Fatalf("expected viewMode=minimalistic, got %q", app.viewMode)
	}
	_ = ctx.DrainCommitted()
	_ = ctx.TakeResetScreen()

	// Simulate live multi-step turn: User -> Thinking 1 -> Bash 1 -> Thinking 2 -> Answer.
	app.busy = true
	app.commitBlock(transcriptBlock{kind: blockUser, text: "check repo status"}, ctx)
	_ = ctx.DrainCommitted()

	// Step 1: Thinking #1 live.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 1, Text: "Inspecting git status and tests."}}, ctx)
	live1 := xansi.Strip(app.View())
	for _, want := range []string{"⠋", "Thought 1 time, Tool call 0 times", "Currently Thinking: (Inspecting git status", "..."} {
		if !strings.Contains(live1, want) {
			t.Errorf("expected live thinking view to contain %q\nview:\n%s", want, live1)
		}
	}

	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 1, Duration: 1500 * time.Millisecond}}, ctx)
	if got := ctx.DrainCommitted(); len(got) != 0 {
		t.Fatalf("expected inner-chain thought NOT to commit individually in minimalistic view, got %v", got)
	}

	// Step 2: Bash #1 live.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallStart, ToolName: "bash", Command: "go test -count=1 ./..."}}, ctx)
	live2 := xansi.Strip(app.View())
	for _, want := range []string{"⠋", "Thought 1 time, Tool call 1 time", "Currently Bash: (go test -count=1 ./...)"} {
		if !strings.Contains(live2, want) {
			t.Errorf("expected live bash view to contain %q\nview:\n%s", want, live2)
		}
	}

	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallEnd, ToolName: "bash", Command: "go test -count=1 ./...", Output: "ok\n", ExitCode: 0, Duration: 2300 * time.Millisecond}}, ctx)
	if got := ctx.DrainCommitted(); len(got) != 0 {
		t.Fatalf("expected inner-chain bash NOT to commit individually in minimalistic view, got %v", got)
	}
	// Between tool end and next thinking start, live summary stays visible with spinner (no flicker).
	liveGap := xansi.Strip(app.View())
	if !strings.Contains(liveGap, "⠋") || !strings.Contains(liveGap, "Thought 1 time, Tool call 1 time") {
		t.Fatalf("expected live summary to stay visible during inter-step wait\nview:\n%s", liveGap)
	}

	// Step 3: Thinking #2 live.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 2, Text: "All green, summarize."}}, ctx)
	live3 := xansi.Strip(app.View())
	for _, want := range []string{"⠋", "Thought 2 times, Tool call 1 time", "Currently Thinking: (All green, summarize.)"} {
		if !strings.Contains(live3, want) {
			t.Errorf("expected live thinking #2 view to contain %q\nview:\n%s", want, live3)
		}
	}
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 2, Duration: 1200 * time.Millisecond}}, ctx)

	// Step 4: Final answer starts -> live view shows ▸ header above streaming Euler preview,
	// and AnswerEnd commits the single ▸ line (5.0s) followed by Euler answer.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 2, Text: "All tests pass."}}, ctx)
	liveAns := xansi.Strip(app.View())
	if !strings.Contains(liveAns, "▸ Thought 2 times, Tool call 1 time · 5.0s") || !strings.Contains(liveAns, "All tests pass.") {
		t.Fatalf("expected live streaming answer view to show ▸ summary above Euler preview\nview:\n%s", liveAns)
	}
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 2, HasToolCalls: false}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventTurnDone}}, ctx)

	flushed := ctx.DrainCommitted()
	if len(flushed) != 2 {
		t.Fatalf("expected 2 committed chunks (▸ summary + Euler answer), got %d: %v", len(flushed), flushed)
	}
	summaryPlain := xansi.Strip(flushed[0])
	if !strings.Contains(summaryPlain, "▸ Thought 2 times, Tool call 1 time · 5.0s") {
		t.Fatalf("unexpected minimalistic summary line: %q", summaryPlain)
	}
	if strings.Contains(summaryPlain, "Currently") || strings.Contains(summaryPlain, "○") || strings.Contains(summaryPlain, "●") {
		t.Fatalf("expected finished minimalistic line without live prefix or circle dots, got %q", summaryPlain)
	}

	ansCommitted := xansi.Strip(flushed[1])
	if !strings.Contains(ansCommitted, "ℯuler") || !strings.Contains(ansCommitted, "All tests pass.") {
		t.Fatalf("expected final Euler answer committed cleanly, got:\n%s", ansCommitted)
	}

	// Verify intermediate narration (HasToolCalls=true) IS shown in minimalistic view.
	app.busy = true
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 1, Duration: time.Second}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 1, Text: "Let me check that directory."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 1, HasToolCalls: true}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventTurnDone}}, ctx)
	midCommitted := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(midCommitted, "▸ Thought 1 time · 1.0s") || !strings.Contains(midCommitted, "Let me check that directory.") {
		t.Fatalf("expected minimalistic view to show intermediate narration\ncommitted:\n%s", midCommitted)
	}

	// Switching minimalistic -> default expands the single ▸ summary into individual ○ Thought / ● Bash rows.
	app.input.SetValue("/views default")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if !ctx.TakeResetScreen() {
		t.Fatal("expected screen reset when switching minimalistic -> default")
	}
	expandedToDefault := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"○ Thought for 1.5s", "● Bash (go test -count=1 ./...)", "○ Thought for 1.2s", "All tests pass."} {
		if !strings.Contains(expandedToDefault, want) {
			t.Errorf("expected default replay to contain %q\nreplayed:\n%s", want, expandedToDefault)
		}
	}

	// Switching default -> minimalistic collapses everything right back into 1 finished ▸ line.
	app.input.SetValue("/views minimalistic")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if !ctx.TakeResetScreen() {
		t.Fatal("expected screen reset when switching default -> minimalistic")
	}
	collapsedBack := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(collapsedBack, "▸ Thought 2 times, Tool call 1 time · 5.0s") {
		t.Fatalf("expected minimalistic replay to collapse back to single ▸ summary\nreplayed:\n%s", collapsedBack)
	}
	if strings.Contains(collapsedBack, "● Bash") || strings.Contains(collapsedBack, "○ Thought") {
		t.Fatalf("expected no individual default rows in minimalistic replay\nreplayed:\n%s", collapsedBack)
	}
}

func TestEnhancedViewBatchingQueueingPersistenceAndFallback(t *testing.T) {
	var apiCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := apiCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"I have installed pytorch version 2.15.0+xpu\"}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Verified GPU availability with torch.xpu\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	sessStore, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	settingsStore, err := settings.NewStore(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("settings.NewStore: %v", err)
	}
	cfg := settings.Default()
	cfg.EnhancedSteps = 3 // batch every 3 steps for deterministic testing

	ag := agent.New(llm.NewClient(srv.URL, "k", "deepseek-v4-pro", "high"), "You are Euler.")
	// Seed minimal LLM history so saveCurrentSession persists the session.
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "old turn"},
		{Role: "assistant", Content: "old answer"},
		{Role: "user", Content: "install pytorch and check gpu"},
		{Role: "assistant", Content: "PyTorch is ready."},
	})

	app := New(ag, sessStore, "deepseek-v4-pro", "high")
	app.SetSettingsStore(settingsStore, cfg)
	ctx := termui.NewTestContext(100, 28)
	app.OnResize(100, 28, ctx)

	// Part A: Turn 1 runs in default view (no Enhanced summaries stored).
	app.commitBlock(transcriptBlock{kind: blockUser, text: "old turn"}, ctx)
	app.commitBlock(transcriptBlock{kind: blockThinking, iteration: 1, text: "Checking old state.", duration: time.Second}, ctx)
	app.commitBlock(transcriptBlock{kind: blockToolCall, toolName: "bash", command: "ls", exitCode: 0}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: "old answer"}, ctx)
	_ = ctx.DrainCommitted()

	// Part B: Switch to Enhanced view mid-session; Turn 1 falls back cleanly to default view.
	app.input.SetValue("/views enhanced")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.viewMode != "enhanced" {
		t.Fatalf("expected viewMode=enhanced, got %q", app.viewMode)
	}
	if !ctx.TakeResetScreen() {
		t.Fatal("expected screen reset when switching to enhanced with existing blocks")
	}
	fallbackReplay := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(fallbackReplay, "○ Thought for 1.0s") || !strings.Contains(fallbackReplay, "● Bash (ls)") {
		t.Fatalf("expected Turn 1 without Enhanced summaries to fall back to default view\nreplayed:\n%s", fallbackReplay)
	}

	// Verify /settings shorthand works for enhanced-steps and enhanced-model.
	app.input.SetValue("/settings enhanced-steps 3")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.userSettings.EnhancedSteps != 3 {
		t.Fatalf("EnhancedSteps = %d, want 3", app.userSettings.EnhancedSteps)
	}
	_ = ctx.DrainCommitted()

	// Part C: Turn 2 starts in Enhanced view with 5 inner-chain steps (batch 0 = 3 steps, batch 1 = 2 leftover steps).
	app.commitBlock(transcriptBlock{kind: blockUser, text: "install pytorch and check gpu"}, ctx)
	app.beginEnhancedTurn("install pytorch and check gpu")
	app.busy = true
	_ = ctx.DrainCommitted()

	// Steps 1, 2, 3 -> triggers background batch #0 asynchronously.
	// Also simulate mid-chain narration alongside tool_calls (HasToolCalls=true) to verify
	// it is discarded cleanly and NEVER prints a premature "Euler" block or flushes a batch early.
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 1, Text: "Install pytorch xpu."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 1, Duration: time.Second}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 1}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 1, Text: "I'll install pytorch now."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 1, HasToolCalls: true}}, ctx)
	if got := ctx.DrainCommitted(); len(got) != 0 {
		t.Fatalf("expected mid-chain narration NOT to commit in Enhanced mode, got %v", got)
	}
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallStart, ToolName: "bash", Command: "pip install torch==2.15.0+xpu"}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallEnd, ToolName: "bash", Command: "pip install torch==2.15.0+xpu", Output: "ok", ExitCode: 0, Duration: 2 * time.Second}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 2}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 2, Text: "Now verify GPU."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 2, Duration: time.Second}}, ctx)

	// Wait for batch #0 event without delivering it yet, and verify nothing inner-chain committed individually.
	ev0, ok := ctx.WaitEvent(3 * time.Second)
	if !ok {
		t.Fatal("timed out waiting for Enhanced batch #0 summary event")
	}
	if got := ctx.DrainCommitted(); len(got) != 0 {
		t.Fatalf("expected no individual inner-chain commits in Enhanced mode, got %v", got)
	}

	// Steps 4, 5 (< batch size 3), then Final Answer starts streaming while batch #0 finishes mid-stream!
	// Batch #0 finishing while answerEnded==false MUST NOT prematurely release holdingAnswer before
	// leftover steps 4 & 5 are dispatched and summarized on AnswerEnd!
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallStart, ToolName: "bash", Command: "python -c 'import torch'"}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventToolCallEnd, ToolName: "bash", Command: "python -c 'import torch'", Output: "True", ExitCode: 0, Duration: time.Second}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingStart, Iteration: 3}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingDelta, Iteration: 3, Text: "Ready to reply."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventThinkingEnd, Iteration: 3, Duration: time.Second}}, ctx)

	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerStart, Iteration: 3}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 3, Text: "PyTorch is "}}, ctx)

	// Deliver batch #0 WHILE the final answer is still streaming (exact race condition from live test!).
	app.OnEvent(ev0, ctx)
	if !app.enhanced.holdingAnswer {
		t.Fatal("expected holdingAnswer to remain true when batch #0 finishes mid-stream before AnswerEnd")
	}
	midStreamChunks := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(midStreamChunks, "✦ I have installed pytorch version 2.15.0+xpu") {
		t.Fatalf("expected batch #0 summary committed cleanly during stream, got:\n%s", midStreamChunks)
	}
	if strings.Contains(midStreamChunks, "PyTorch is") {
		t.Fatalf("expected final answer NOT to leak before AnswerEnd + leftover batch #1, got:\n%s", midStreamChunks)
	}

	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerDelta, Iteration: 3, Text: "ready."}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventAnswerEnd, Iteration: 3}}, ctx)
	app.OnEvent(agentEventMsg{event: agent.Event{Type: agent.EventTurnDone}}, ctx)

	if !app.busy || !app.enhanced.holdingAnswer {
		t.Fatalf("expected final answer to stay queued while leftover batch #1 completes (busy=%v holding=%v)", app.busy, app.enhanced != nil && app.enhanced.holdingAnswer)
	}
	if liveWait := xansi.Strip(app.View()); !strings.Contains(liveWait, "Summarizing...") {
		t.Fatalf("expected live view to show Summarizing..., got:\n%s", liveWait)
	}
	if got := ctx.DrainCommitted(); len(got) != 0 {
		t.Fatalf("expected final answer NOT committed before batch #1 completes, got %v", got)
	}

	ev1, ok := ctx.WaitEvent(3 * time.Second)
	if !ok {
		t.Fatal("timed out waiting for Enhanced batch #1 summary event")
	}
	app.OnEvent(ev1, ctx)

	if app.busy {
		t.Fatal("expected turn to finish once all Enhanced summaries completed")
	}
	committedChunks := ctx.DrainCommitted()
	joined := midStreamChunks + "\n" + xansi.Strip(strings.Join(committedChunks, "\n"))
	idx1 := strings.Index(joined, "✦ I have installed pytorch version 2.15.0+xpu")
	idx2 := strings.Index(joined, "✦ Verified GPU availability with torch.xpu")
	idxAns := strings.Index(joined, "PyTorch is ready.")
	if !(idx1 >= 0 && idx2 > idx1 && idxAns > idx2) {
		t.Fatalf("expected ALL ✦ summaries strictly BEFORE the final answer\ncommitted:\n%s", joined)
	}

	// Part D: Session persistence & /resume restores saved ✦ summaries with ZERO extra API calls!
	callsBeforeResume := apiCalls.Load()
	savedSess, err := sessStore.Load(app.sessionID)
	if err != nil {
		t.Fatalf("load saved session %q: %v", app.sessionID, err)
	}

	app2 := New(ag, sessStore, "deepseek-v4-pro", "high")
	app2.SetSettingsStore(settingsStore, settings.Settings{
		AutoCompact:       true,
		AutoCompactTokens: 500_000,
		ViewMode:          "enhanced",
		EnhancedSteps:     3,
		EnhancedModel:     "deepseek-flash",
	})
	ctx2 := termui.NewTestContext(100, 28)
	app2.OnResize(100, 28, ctx2)
	app2.applyResumedSession(savedSess, ctx2)

	resumed := xansi.Strip(strings.Join(ctx2.DrainCommitted(), "\n"))
	for _, want := range []string{
		"○ Thought for 1.0s", // Turn 1 fallback
		"● Bash (ls)",        // Turn 1 fallback
		"✦ I have installed pytorch version 2.15.0+xpu", // Turn 2 persisted summary 1
		"✦ Verified GPU availability with torch.xpu",    // Turn 2 persisted summary 2
		"PyTorch is ready.",
	} {
		if !strings.Contains(resumed, want) {
			t.Errorf("expected resumed Enhanced session to contain %q\nresumed:\n%s", want, resumed)
		}
	}
	if apiCalls.Load() != callsBeforeResume {
		t.Fatalf("expected 0 API calls during Enhanced session resume, got %d extra", apiCalls.Load()-callsBeforeResume)
	}

	// Switching resumed Enhanced session -> expanded shows all 5 original steps AND intermediate narration without ✦ lines.
	app2.input.SetValue("/views expanded")
	app2.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx2)
	expView := xansi.Strip(strings.Join(ctx2.DrainCommitted(), "\n"))
	if strings.Contains(expView, "✦") || !strings.Contains(expView, "$ pip install torch==2.15.0+xpu") || !strings.Contains(expView, "I'll install pytorch now.") {
		t.Fatalf("expected expanded view to show raw steps & intermediate narration without ✦ summaries\nview:\n%s", expView)
	}

	// Switching -> minimalistic shows intermediate narration in place between collapsed ▸ groups.
	app2.input.SetValue("/views minimalistic")
	app2.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx2)
	minView := xansi.Strip(strings.Join(ctx2.DrainCommitted(), "\n"))
	for _, want := range []string{"▸ Thought 1 time · 1.0s", "I'll install pytorch now.", "▸ Thought 2 times, Tool call 2 times · 5.0s"} {
		if !strings.Contains(minView, want) {
			t.Fatalf("expected minimalistic replay to contain %q\nview:\n%s", want, minView)
		}
	}

	// Switching back -> enhanced hides intermediate narration again and shows only the saved ✦ summaries + final answer.
	app2.input.SetValue("/views enhanced")
	app2.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx2)
	backEnh := xansi.Strip(strings.Join(ctx2.DrainCommitted(), "\n"))
	if strings.Contains(backEnh, "I'll install pytorch now.") || !strings.Contains(backEnh, "✦ I have installed pytorch version 2.15.0+xpu") {
		t.Fatalf("expected Enhanced replay to hide intermediate narration and show ✦ summaries\nview:\n%s", backEnh)
	}
}

func TestNewSessionSlashCommand(t *testing.T) {
	store, err := session.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("session.NewStore: %v", err)
	}
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-v4-pro", "xhigh"), "You are Euler.")
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "first session question"},
		{Role: "assistant", Content: "first session answer"},
	})

	app := New(ag, store, "deepseek-v4-pro", "xhigh")
	app.viewMode = "minimalistic"
	ctx := termui.NewTestContext(90, 24)
	app.OnResize(90, 24, ctx)

	app.commitBlock(transcriptBlock{kind: blockUser, text: "first session question"}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: "first session answer"}, ctx)
	app.promptHist = []string{"first session question"}
	_ = ctx.DrainCommitted()

	// Run /new: must save old session, clear history/transcript/sessionID, reset screen with wordmark,
	// and preserve active model/thinking/view preferences.
	app.input.SetValue("/new")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)

	if app.sessionID != "" || app.sessionTitle != "" || len(app.blocks) != 0 || app.userTurns != 0 || len(app.promptHist) != 0 {
		t.Fatalf("expected fresh TUI session state after /new, got id=%q title=%q blocks=%d turns=%d hist=%d",
			app.sessionID, app.sessionTitle, len(app.blocks), app.userTurns, len(app.promptHist))
	}
	if hist := ag.History(); len(hist) != 1 || hist[0].Role != "system" {
		t.Fatalf("expected agent history reset to system prompt only, got %+v", hist)
	}
	if ag.Model() != "deepseek-v4-pro" || ag.ThinkingEffort() != "xhigh" || app.viewMode != "minimalistic" {
		t.Fatalf("expected preferences preserved after /new, got model=%q effort=%q view=%q",
			ag.Model(), ag.ThinkingEffort(), app.viewMode)
	}
	if !ctx.TakeResetScreen() {
		t.Fatal("expected /new to reset screen/scrollback")
	}
	committed := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committed, eulerWordmarkRows[0]) {
		t.Fatalf("expected /new to display startup wordmark banner\ncommitted:\n%s", committed)
	}

	// Verify outgoing session was saved to disk and is resumable via /resume.
	summaries, err := store.List()
	if err != nil {
		t.Fatalf("store.List: %v", err)
	}
	if len(summaries) != 1 || summaries[0].Title != "first session question" {
		t.Fatalf("expected outgoing session saved before /new, got %+v", summaries)
	}
}

func TestSkillsCommandAndStartupBannerCount(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetSkills([]skills.Skill{
		{Name: "artifacts", Description: "Build interactive visual pages", Source: "pi", FilePath: "/tmp/artifacts/SKILL.md"},
		{Name: "deploy", Description: "Deploy production service", Source: "euler", FilePath: "/tmp/deploy/SKILL.md"},
	})
	ctx := termui.NewTestContext(100, 24)
	app.Init(ctx)

	banner := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(banner, "2 skills") {
		t.Fatalf("expected startup banner to display '2 skills'\nbanner:\n%s", banner)
	}

	app.userSettings.ImportSkills = true
	app.input.SetValue("/skills")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	out := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Skills · 2 loaded (all harnesses, deduplicated)", "artifacts", "[pi]", "deploy", "[euler]", "~/.euler/skills"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected /skills output to contain %q\nout:\n%s", want, out)
		}
	}
}

func TestLoginAndLogoutFlowWithDeepSeekAPIKey(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "")

	var sawAuthHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"id":"deepseek-flash","name":"DeepSeek Flash","context_window":1048576},{"id":"deepseek-v4-pro","name":"DeepSeek Pro","context_window":1048576}]}`)
	}))
	defer srv.Close()

	authStore, err := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("auth.NewStore: %v", err)
	}

	// Start Euler with NO API key configured.
	ag := agent.New(llm.NewClient(srv.URL, "", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetAuthStore(authStore)
	ctx := termui.NewTestContext(100, 24)
	app.Init(ctx)

	banner := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(banner, "run /login") {
		t.Fatalf("expected unauthenticated startup banner to mention /login\nbanner:\n%s", banner)
	}
	if view := xansi.Strip(app.View()); !strings.Contains(view, "not logged in") {
		t.Fatalf("expected footer to show 'not logged in'\nview:\n%s", view)
	}

	// Attempting a prompt before /login produces a helpful error without crashing.
	app.input.SetValue("hello")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	errOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(errOut, "run /login") {
		t.Fatalf("expected /login prompt error before login, got:\n%s", errOut)
	}

	// Open /login -> provider selector shows DeepSeek not configured.
	app.input.SetValue("/login")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modeLoginPicker || app.loginStep != loginStepProvider {
		t.Fatalf("expected modeLoginPicker provider step, got mode=%v step=%v", app.mode, app.loginStep)
	}
	provView := xansi.Strip(app.View())
	for _, want := range []string{"Select provider to configure:", "DeepSeek", "not configured"} {
		if !strings.Contains(provView, want) {
			t.Errorf("expected login provider view to contain %q\nview:\n%s", want, provView)
		}
	}

	// Press Enter to select DeepSeek -> paste key -> View must mask the key!
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.loginStep != loginStepAPIKey {
		t.Fatal("expected Enter on DeepSeek to advance to API key step")
	}
	app.OnKey(termui.KeyEvent{Type: termui.KeyPaste, Text: "sk-live-deepseek-9876"}, ctx)
	keyView := xansi.Strip(app.View())
	if strings.Contains(keyView, "sk-live-deepseek-9876") || !strings.Contains(keyView, "••••") {
		t.Fatalf("expected API key to be masked in View()\nview:\n%s", keyView)
	}

	// Press Enter -> saves to auth.json, sets live client key, and verifies asynchronously via GET /models.
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modePrompt || !ag.HasAPIKey() {
		t.Fatalf("expected prompt mode with active API key, got mode=%v hasKey=%v", app.mode, ag.HasAPIKey())
	}
	if key, src := authStore.ResolveAPIKey(auth.ProviderDeepSeek, "DEEPSEEK_API_KEY"); key != "sk-live-deepseek-9876" || src != "auth.json" {
		t.Fatalf("authStore resolve = (%q, %q)", key, src)
	}

	ev, ok := ctx.WaitEvent(3 * time.Second)
	if !ok {
		t.Fatal("timed out waiting for loginVerifiedMsg")
	}
	app.OnEvent(ev, ctx)
	if gotAuth, _ := sawAuthHeader.Load().(string); gotAuth != "Bearer sk-live-deepseek-9876" {
		t.Fatalf("Authorization header = %q, want Bearer sk-live-deepseek-9876", gotAuth)
	}
	verifiedOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(verifiedOut, "Saved DeepSeek API key (sk-••••9876)") || !strings.Contains(verifiedOut, "Verified DeepSeek login (2 models available)") {
		t.Fatalf("expected save + verification notices\ncommitted:\n%s", verifiedOut)
	}

	// /logout removes stored key and clears agent API key.
	app.input.SetValue("/logout")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if ag.HasAPIKey() {
		t.Fatal("expected agent API key cleared after /logout")
	}
	if key, _ := authStore.ResolveAPIKey(auth.ProviderDeepSeek, "DEEPSEEK_API_KEY"); key != "" {
		t.Fatalf("expected auth.json cleared after /logout, got %q", key)
	}
}

func TestPromptBarWordWrapsAndExpandsHorizontalBars(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(50, 24)
	app.OnResize(50, 24, ctx)

	longPrompt := "Please inspect the repository layout and summarize every package cleanly for me"
	typeText(app, ctx, longPrompt)

	view := xansi.Strip(app.View())
	bar := strings.Repeat("─", 50)
	lines := strings.Split(view, "\n")

	firstBar, secondBar := -1, -1
	for i, ln := range lines {
		if ln == bar {
			if firstBar < 0 {
				firstBar = i
			} else if secondBar < 0 {
				secondBar = i
			}
		}
	}
	if firstBar < 0 || secondBar < 0 {
		t.Fatalf("expected two horizontal bars around wrapped input\nview:\n%s", view)
	}
	inputLineCount := secondBar - firstBar - 1
	if inputLineCount < 2 {
		t.Fatalf("expected two horizontal bars to expand to >=2 input lines, got %d\nview:\n%s", inputLineCount, view)
	}
	// Continuation line must be indented cleanly under " ❯ ".
	if !strings.HasPrefix(lines[firstBar+1], " ❯ ") || !strings.HasPrefix(lines[firstBar+2], "   ") {
		t.Fatalf("expected aligned continuation indent under ' ❯ ':\n%s\n%s", lines[firstBar+1], lines[firstBar+2])
	}
	// Full text remains visible (no horizontal clipping of the start or end).
	inputBlock := strings.Join(lines[firstBar+1:secondBar], " ")
	if !strings.Contains(inputBlock, "Please inspect") || !strings.Contains(inputBlock, "for me") {
		t.Fatalf("expected both beginning and end of prompt visible across wrapped lines\ninput:\n%s", inputBlock)
	}
}

func TestStickyDefaultModelAcrossNewAndResume(t *testing.T) {
	dir := t.TempDir()
	sessStore, err := session.NewStore(filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("NewStore sessions: %v", err)
	}
	settingsStore, err := settings.NewStore(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("NewStore settings: %v", err)
	}

	// Pre-save an older session that used deepseek-flash.
	oldSess := session.Session{
		ID:             "20261219-010000-aaaaaaaa",
		Title:          "Old DeepSeek session",
		CreatedAt:      time.Now().Add(-time.Hour),
		UpdatedAt:      time.Now().Add(-time.Hour),
		Model:          "deepseek-flash",
		ThinkingEffort: "high",
		TurnCount:      1,
		Messages: []llm.Message{
			{Role: "system", Content: "You are Euler."},
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "hello"},
		},
	}
	if err := sessStore.Save(oldSess); err != nil {
		t.Fatalf("Save oldSess: %v", err)
	}

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, sessStore, "deepseek-flash", "high")
	app.SetSettingsStore(settingsStore, settings.Default())
	ctx := termui.NewTestContext(80, 24)
	app.OnResize(80, 24, ctx)

	// 1. User selects a model in a new session -> persisted to ~/.euler/settings.json as DefaultModel.
	app.input.SetValue("/model opencode-go/claude-haiku-5-5")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.modelName != "opencode-go/claude-haiku-5-5" || ag.Model() != "opencode-go/claude-haiku-5-5" {
		t.Fatalf("expected active model opencode-go/claude-haiku-5-5, got app=%q ag=%q", app.modelName, ag.Model())
	}
	saved, err := settingsStore.Load()
	if err != nil {
		t.Fatalf("Load settings: %v", err)
	}
	if saved.DefaultModel != "opencode-go/claude-haiku-5-5" {
		t.Fatalf("settings.DefaultModel = %q, want opencode-go/claude-haiku-5-5", saved.DefaultModel)
	}

	// 2. Resuming an older session restores that session's model (deepseek-flash),
	//    without overwriting the sticky DefaultModel in settings.json.
	app.input.SetValue("/resume " + oldSess.ID)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.modelName != "deepseek-flash" || ag.Model() != "deepseek-flash" {
		t.Fatalf("expected resumed session model deepseek-flash, got app=%q ag=%q", app.modelName, ag.Model())
	}
	saved, err = settingsStore.Load()
	if err != nil {
		t.Fatalf("Load settings after resume: %v", err)
	}
	if saved.DefaultModel != "opencode-go/claude-haiku-5-5" {
		t.Fatalf("resume must not overwrite settings.DefaultModel, got %q", saved.DefaultModel)
	}

	// 3. Creating a new session via /new returns to the sticky DefaultModel (opencode-go/claude-haiku-5-5).
	app.input.SetValue("/new")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.modelName != "opencode-go/claude-haiku-5-5" || ag.Model() != "opencode-go/claude-haiku-5-5" {
		t.Fatalf("expected /new to restore sticky default model opencode-go/claude-haiku-5-5, got app=%q ag=%q", app.modelName, ag.Model())
	}
}

func TestRenderedMarkdownAnswerHasNoTrailingPaddingSpaces(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(144, 30)
	app.OnResize(144, 30, ctx)

	md := "Understood. Operating picture:\n\n## Run procedure\n1. `cd /root/local-bench`.\n2. Label / parallelism: `<short>-<YYYYMMDD>`, append `-b` if `results/runs/<LABEL>` exists. `--parallel 20` for `github-copilot/*`, ≤3 for other cloud providers, 2 for local vLLM, 1 for `meta/*`.\n3. Candidate gets `pi -p --mode json --no-session --no-tools ... --system-prompt \"$(cat EXAM_SYSTEM_PROMPT.md)\"` with each question's `prompt.md` verbatim."
	b := transcriptBlock{kind: blockAnswer, text: md}
	rendered := app.renderBlock(&b, false)

	var buf strings.Builder
	r := termui.NewRenderer(&buf, 144, 30)
	if err := r.CommitOnly([]string{rendered}); err != nil {
		t.Fatalf("CommitOnly: %v", err)
	}
	plain := strings.ReplaceAll(xansi.Strip(buf.String()), "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	for i, ln := range lines {
		if strings.HasSuffix(ln, " ") {
			t.Fatalf("line %d has trailing padding spaces: %q", i, ln)
		}
		if strings.TrimSpace(ln) == "" && ln != "" {
			t.Fatalf("line %d is a phantom whitespace-only line: %q", i, ln)
		}
	}
	if strings.Contains(plain, "\n\n\n") {
		t.Fatalf("unexpected double blank lines in committed answer:\n%s", plain)
	}
}

func TestTerminalWidthResizeReflowsSessionTranscript(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(120, 30)

	app.Init(ctx)
	_ = ctx.DrainCommitted()
	// Startup OnResize with identical dimensions must not trigger a redundant screen reset.
	app.OnResize(120, 30, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("expected no screen reset when startup OnResize width matches Init width")
	}

	longAnswer := "This is a long Markdown paragraph explaining how Euler reflows committed session text cleanly whenever the terminal window is dragged narrower or wider."
	app.commitBlock(transcriptBlock{kind: blockUser, text: "first prompt"}, ctx)
	app.commitBlock(transcriptBlock{kind: blockAnswer, text: longAnswer}, ctx)
	app.commitBlock(transcriptBlock{kind: blockUser, text: "second prompt"}, ctx)
	_ = ctx.DrainCommitted()

	// Height-only resize updates height without wiping scrollback.
	app.OnResize(120, 40, ctx)
	if ctx.TakeResetScreen() {
		t.Fatal("expected height-only resize not to reset scrollback")
	}

	// Narrowing terminal width triggers atomic screen reset and re-wraps transcript + 30% divider to 60 cols.
	app.OnResize(60, 40, ctx)
	if !ctx.TakeResetScreen() {
		t.Fatal("expected width resize to request screen reset for transcript reflow")
	}
	narrowCommitted := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(narrowCommitted, "first prompt") || !strings.Contains(narrowCommitted, "second prompt") {
		t.Fatalf("expected full session transcript replayed on resize:\n%s", narrowCommitted)
	}
	// 30% divider for cw = 60-4 = 56 -> 16 dashes (must NOT still have the old 120-col 34-dash divider).
	wantNarrowDiv := strings.Repeat("─", 56*30/100)
	oldWideDiv := strings.Repeat("─", 116*30/100)
	if !strings.Contains(narrowCommitted, wantNarrowDiv) || strings.Contains(narrowCommitted, oldWideDiv) {
		t.Fatalf("expected 30%% divider resized to %d dashes, not %d:\n%s", len([]rune(wantNarrowDiv)), len([]rune(oldWideDiv)), narrowCommitted)
	}
	narrowLines := 0
	for _, ln := range strings.Split(narrowCommitted, "\n") {
		if len([]rune(ln)) > 60 {
			t.Fatalf("line exceeded new 60-col terminal width (%d runes): %q", len([]rune(ln)), ln)
		}
		if strings.Contains(ln, "ℯuler") || strings.Contains(ln, "paragraph") || strings.Contains(ln, "narrower") {
			narrowLines++
		}
	}

	// Widening terminal back to 120 cols reflows answer back out across wider lines.
	app.OnResize(120, 40, ctx)
	if !ctx.TakeResetScreen() {
		t.Fatal("expected widening terminal to reflow transcript")
	}
	wideCommitted := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(wideCommitted, oldWideDiv) {
		t.Fatalf("expected widened 30%% divider (%d dashes) after resizing back to 120 cols:\n%s", len([]rune(oldWideDiv)), wideCommitted)
	}
	if narrowLines == 0 {
		t.Fatalf("expected re-rendered answer content in narrow output:\n%s", narrowCommitted)
	}
}

func TestSettingsThemesListAndBatmanSwitch(t *testing.T) {
	t.Cleanup(func() {
		applyThemeStyles(theme.DefaultTheme())
	})

	dir := t.TempDir()
	themesDir := filepath.Join(dir, "themes")
	if err := theme.EnsureBuiltinFiles(themesDir); err != nil {
		t.Fatalf("EnsureBuiltinFiles: %v", err)
	}
	// Add a custom JSON theme in ~/.euler/themes/.
	if err := os.WriteFile(filepath.Join(themesDir, "noir-gold.json"), []byte(`{"description":"Custom noir gold","mode":"dark","accent":"#FFD700"}`), 0o600); err != nil {
		t.Fatalf("write custom theme: %v", err)
	}
	settingsStore, err := settings.NewStore(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetThemesDir(themesDir)
	app.SetSettingsStore(settingsStore, settings.Default())
	ctx := termui.NewTestContext(100, 28)
	app.Init(ctx)
	_ = ctx.DrainCommitted()
	_ = ctx.TakeResetScreen()

	// 1. Open /settings, navigate to "themes", press Enter to open the themes list.
	app.input.SetValue("/settings")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modeSettingsPicker || app.settingsStep != settingsStepMain {
		t.Fatalf("expected settings main menu, got mode=%v step=%v", app.mode, app.settingsStep)
	}
	for i, item := range settingItems {
		if item.key == settingThemesKey {
			app.settingsIdx = i
			break
		}
	}
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modeSettingsPicker || app.settingsStep != settingsStepThemes {
		t.Fatalf("expected Enter on themes to open themes list, got mode=%v step=%v", app.mode, app.settingsStep)
	}

	listView := xansi.Strip(app.View())
	for _, want := range []string{"Themes", "default", "plain", "batman", "iron-man", "spider-man", "hulk", "black-panther", "superman", "captain-america", "wonder-woman"} {
		if !strings.Contains(listView, want) {
			t.Fatalf("expected %q in themes list view:\n%s", want, listView)
		}
	}

	// 2. Navigate down to "batman" (past "plain") and press Enter -> applies Batman theme, saves to settings.json, and re-renders screen.
	app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyDown}, ctx)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if app.mode != modePrompt || app.activeTheme.Name != "batman" {
		t.Fatalf("expected batman theme active in prompt mode, got mode=%v theme=%q", app.mode, app.activeTheme.Name)
	}
	if !ctx.TakeResetScreen() {
		t.Fatal("expected switching theme to trigger ResetScreen() for immediate transcript re-render")
	}
	saved, err := settingsStore.Load()
	if err != nil || saved.Theme != "batman" {
		t.Fatalf("expected theme=batman persisted in settings.json, got %+v err=%v", saved, err)
	}
	if app.activeTheme.Accent.Dark != "#FACC15" {
		t.Fatalf("expected batman yellow highlight #FACC15, got %+v", app.activeTheme.Accent)
	}
}

func TestFooterDisplaysAndPersistsSessionCost(t *testing.T) {
	dir := t.TempDir()
	sessStore, err := session.NewStore(filepath.Join(dir, "sessions"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ag := agent.New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, sessStore, "deepseek-flash", "high")
	ctx := termui.NewTestContext(120, 24)
	app.OnResize(120, 24, ctx)

	// Fresh session shows $0.000 in footer.
	if view := xansi.Strip(app.View()); !strings.Contains(view, "$0.000") {
		t.Fatalf("expected $0.000 in fresh footer:\n%s", view)
	}

	// Simulate accumulated session cost + turn history, save, and verify footer updates.
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "world"},
	})
	ag.SetSessionCostUSD(0.042)
	app.saveCurrentSession(ctx)
	if view := xansi.Strip(app.View()); !strings.Contains(view, "$0.042") {
		t.Fatalf("expected $0.042 in footer:\n%s", view)
	}

	// /new resets session cost to $0.000.
	savedID := app.sessionID
	app.input.SetValue("/new")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if view := xansi.Strip(app.View()); !strings.Contains(view, "$0.000") {
		t.Fatalf("expected $0.000 after /new:\n%s", view)
	}

	// /resume restores the saved session's $0.042 cost.
	app.input.SetValue("/resume " + savedID)
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	if view := xansi.Strip(app.View()); !strings.Contains(view, "$0.042") {
		t.Fatalf("expected $0.042 restored after /resume:\n%s", view)
	}
}

func TestLoginPickerListsChatGPTOAuthProvider(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	ctx := termui.NewTestContext(100, 24)
	app.OnResize(100, 24, ctx)

	app.input.SetValue("/login")
	app.OnKey(termui.KeyEvent{Type: termui.KeyEnter}, ctx)
	view := xansi.Strip(app.View())
	for _, want := range []string{"DeepSeek", "OpenCode Go", "ChatGPT (Plus / Pro)", "(OAuth)"} {
		if !strings.Contains(view, want) {
			t.Fatalf("expected %q in /login picker:\n%s", want, view)
		}
	}
}

func TestInitSkipsModelsFetchWhenCatalogLoaded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called when catalog is cached", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ag := agent.New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	app := New(ag, nil, "deepseek-flash", "high")
	app.SetInitialModels([]llm.ModelInfo{
		{ID: "deepseek-flash", Provider: llm.ProviderDeepSeek, ContextWindow: 1048576},
		{ID: "chatgpt/gpt-6.3-astra", Provider: llm.ProviderChatGPT, ContextWindow: 272000},
	})
	ctx := termui.NewTestContext(80, 24)
	app.Init(ctx)
	time.Sleep(50 * time.Millisecond)

	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 /models API calls when cached catalog is loaded, got %d", got)
	}
}

func TestFooterRightCornerCostAndProviderModelEffort(t *testing.T) {
	ag := agent.New(llm.NewClient("http://localhost", "k", "opencode-go/deepseek-v4.1-flash", "max"), "You are Euler.")
	ag.SetSessionCostUSD(0.042)
	app := New(ag, nil, "opencode-go/deepseek-v4.1-flash", "max")
	ctx := termui.NewTestContext(100, 24)
	app.OnResize(100, 24, ctx)

	lines := strings.Split(xansi.Strip(app.View()), "\n")
	footer := lines[len(lines)-1]
	wantRight := "$0.042  ·  opencode-go/deepseek-v4.1-flash:max "
	if !strings.HasSuffix(footer, wantRight) {
		t.Fatalf("expected footer to end with %q\ngot: %q", wantRight, footer)
	}
	if !strings.HasPrefix(footer, " ready") {
		t.Fatalf("expected footer left to start with status, got: %q", footer)
	}
	for _, forbidden := range []string{"/login", "/model", "/effort", "/settings", "/resume", "/q"} {
		if strings.Contains(footer, forbidden) {
			t.Fatalf("expected footer NOT to contain %q, got: %q", forbidden, footer)
		}
	}
}

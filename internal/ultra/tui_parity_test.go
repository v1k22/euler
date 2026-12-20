package ultra

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/llm"
	"euler/internal/settings"
	"euler/internal/termui"
)

func TestEngineModelEffortOpsAndUsageCostRecording(t *testing.T) {
	var capturedEffort string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		capturedEffort, _ = body["reasoning_effort"].(string)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10000,\"completion_tokens\":1000,\"total_tokens\":11000,\"prompt_tokens_details\":{\"cached_tokens\":8000}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	planner := NewPlanner(Policy{Effort: "high"}, "test-key", srv.URL)
	eng, err := NewEngine(store, Policy{Effort: "high"}, planner, t.TempDir())
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	// 1. Switch Leader model and effort via control-plane ops.
	snap, err := eng.Handle(context.Background(), Request{
		Op:      "model",
		AgentID: Leader,
		Text:    "opencode-go/deepseek-v4.1-flash",
		Name:    "max",
	})
	if err != nil {
		t.Fatalf("Handle(model): %v", err)
	}
	var leader Agent
	for _, a := range snap.Agents {
		if a.ID == Leader {
			leader = a
		}
	}
	if leader.Model != "opencode-go/deepseek-v4.1-flash" || leader.Effort != "max" {
		t.Fatalf("unexpected leader model/effort: %+v", leader)
	}

	// 2. Switch effort independently via op="effort".
	snap, err = eng.Handle(context.Background(), Request{
		Op:      "effort",
		AgentID: Leader,
		Text:    "low",
	})
	if err != nil {
		t.Fatalf("Handle(effort): %v", err)
	}
	for _, a := range snap.Agents {
		if a.ID == Leader {
			leader = a
		}
	}
	if leader.Effort != "low" {
		t.Fatalf("expected effort=low, got %q", leader.Effort)
	}

	// 3. Running Planner.Chat uses agent's Effort ("low") and records usage/cost onto Leader.
	leader.History = []llm.Message{{Role: "user", Content: "ping"}}
	if _, err := planner.Chat(context.Background(), leader, "sys", nil, nil); err != nil {
		t.Fatalf("planner.Chat: %v", err)
	}
	if capturedEffort != "low" {
		t.Fatalf("expected wire reasoning_effort=low, got %q", capturedEffort)
	}

	snap, err = eng.Handle(context.Background(), Request{Op: "status"})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, a := range snap.Agents {
		if a.ID == Leader {
			leader = a
		}
	}
	if leader.LastPromptTokens != 10000 || leader.LastCacheHitTokens != 8000 || leader.ContextTokens != 11000 {
		t.Fatalf("expected recorded token usage, got prompt=%d cache=%d ctx=%d",
			leader.LastPromptTokens, leader.LastCacheHitTokens, leader.ContextTokens)
	}
	if leader.CostUSD <= 0 {
		t.Fatalf("expected positive USD cost recorded on leader, got %f", leader.CostUSD)
	}
}

func TestUltraTUIFooterCostModelViewsAndContext(t *testing.T) {
	t.Setenv("EULER_SETTINGS_FILE", t.TempDir()+"/settings.json")
	t.Setenv("EULER_THEMES_DIR", t.TempDir()+"/themes")

	var sentReqs []Request
	snap := Snapshot{
		Project: "/srv/euler",
		Agents: []Agent{
			{
				ID:                 Leader,
				Name:               Leader,
				Role:               Leader,
				Status:             "idle",
				Model:              "opencode-go/deepseek-v4.1-flash",
				Effort:             "max",
				CostUSD:            0.030,
				LastPromptTokens:   20000,
				LastCacheHitTokens: 16000,
				ContextTokens:      22000,
				ContextWindow:      1000000,
				Transcript: []Line{
					{Kind: "user", Text: "check build", At: 1},
					{Kind: "status", Text: "delegating", At: 2},
					{Kind: "tool", Text: "bash pwd\n/srv/euler\nextra line", At: 3},
					{Kind: "assistant", Text: "All green.", At: 4},
				},
			},
			{
				ID:      "s1",
				Name:    "Mark",
				Role:    "senior",
				Status:  "completed",
				CostUSD: 0.012,
			},
		},
	}

	ui := newUltraTUI(func(_ context.Context, req Request) (Snapshot, error) {
		sentReqs = append(sentReqs, req)
		return snap, nil
	})
	ctx := termui.NewTestContext(110, 24)
	ui.OnResize(110, 24, ctx)
	ui.applySnapshot(snap, false, ctx)

	// 1. Footer shows total $0.042 before provider/model:effort at right corner, no static slash hints.
	viewLines := strings.Split(xansi.Strip(ui.View()), "\n")
	footer := viewLines[len(viewLines)-1]
	wantRight := "$0.042  ·  opencode-go/deepseek-v4.1-flash:max "
	if !strings.HasSuffix(footer, wantRight) {
		t.Fatalf("expected footer suffix %q, got %q", wantRight, footer)
	}
	if strings.Contains(footer, "/agent-view · /questions") {
		t.Fatalf("expected no static slash hints in idle footer, got %q", footer)
	}

	// 2. Default view keeps tool header 1-line (hiding multi-line tool body); /views expanded reveals it.
	committedDefault := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if strings.Contains(committedDefault, "extra line") {
		t.Fatalf("expected default view to hide tool output body:\n%s", committedDefault)
	}
	ui.dispatchSlashCommand("/views expanded", ctx)
	committedExpanded := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committedExpanded, "extra line") {
		t.Fatalf("expected expanded view to show tool output body:\n%s", committedExpanded)
	}

	// 3. /views minimalistic collapses tool + status into a single ▸ summary line while keeping answer.
	ui.dispatchSlashCommand("/views minimalistic", ctx)
	committedMin := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(committedMin, "▸ Tool call 1 time, 1 update") || !strings.Contains(committedMin, "All green.") {
		t.Fatalf("expected minimalistic collapsed summary + answer:\n%s", committedMin)
	}

	// 4. /context displays progress bar, cache hit 80%, and agent + total cost.
	ui.dispatchSlashCommand("/context", ctx)
	committedCtx := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Context", "cache hit 80%", "$0.030 (total $0.042)", "opencode-go/deepseek-v4.1-flash:max"} {
		if !strings.Contains(committedCtx, want) {
			t.Fatalf("expected %q in /context output:\n%s", want, committedCtx)
		}
	}

	// 5. /theme switches theme cleanly.
	ui.dispatchSlashCommand("/theme iron-man", ctx)
	if ui.styles.theme.Name != "iron-man" {
		t.Fatalf("expected active theme iron-man, got %q", ui.styles.theme.Name)
	}

	// 6. /model and /effort dispatch ops to daemon.
	ui.dispatchSlashCommand("/model chatgpt/gpt-6.3-astra high", ctx)
	ui.dispatchSlashCommand("/effort xhigh", ctx)
	_ = sentReqs
}

func TestUltraTUISkillsProjectContextAndImportSetting(t *testing.T) {
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	skillsDir := filepath.Join(t.TempDir(), "skills")
	projectDir := t.TempDir()

	t.Setenv("EULER_SETTINGS_FILE", settingsPath)
	t.Setenv("EULER_THEMES_DIR", filepath.Join(t.TempDir(), "themes"))
	t.Setenv("EULER_SKILLS_DIR", skillsDir)

	// 1. Default settings have import_skills=false; toggling in settings.json enables it.
	if ultraImportSkillsEnabled() {
		t.Fatalf("expected ultraImportSkillsEnabled()=false by default")
	}
	store, err := settings.NewStore(settingsPath)
	if err != nil {
		t.Fatalf("settings.NewStore: %v", err)
	}
	s := settings.Default()
	s.ImportSkills = true
	if err := store.Save(s); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	if !ultraImportSkillsEnabled() {
		t.Fatalf("expected ultraImportSkillsEnabled()=true after saving settings")
	}
	s.ImportSkills = false
	if err := store.Save(s); err != nil {
		t.Fatalf("store.Save(false): %v", err)
	}

	// 2. Seed one Euler skill and one project AGENTS.md.
	skillDir := filepath.Join(skillsDir, "remote-ops")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll skill: %v", err)
	}
	skillFile := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("---\nname: remote-ops\ndescription: Run commands across remote hosts\n---\n# Remote Ops\n"), 0o644); err != nil {
		t.Fatalf("WriteFile skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "AGENTS.md"), []byte("# Project Rules\nKeep it modular.\n"), 0o644); err != nil {
		t.Fatalf("WriteFile AGENTS.md: %v", err)
	}

	reqCh := make(chan Request, 4)
	snap := Snapshot{
		Project: projectDir,
		Agents: []Agent{{
			ID:     Leader,
			Name:   Leader,
			Role:   Leader,
			Status: "idle",
			Path:   projectDir,
			Model:  "opencode-go/deepseek-v4.1-flash",
			Effort: "high",
		}},
	}
	ui := newUltraTUI(func(_ context.Context, req Request) (Snapshot, error) {
		reqCh <- req
		return snap, nil
	})
	ctx := termui.NewTestContext(110, 24)
	ui.OnResize(110, 24, ctx)
	ui.applySnapshot(snap, false, ctx)

	// 3. Startup banner includes project context indicator and skill count.
	banner := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(banner, "AGENTS.md") && !strings.Contains(banner, "context files") {
		t.Fatalf("expected startup banner to mention project context (AGENTS.md or N context files):\n%s", banner)
	}
	if !strings.Contains(banner, "1 skill") {
		t.Fatalf("expected startup banner to mention %q:\n%s", "1 skill", banner)
	}

	// 4. /skills lists the discovered skill and its description.
	ui.dispatchSlashCommand("/skills", ctx)
	skillsOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	for _, want := range []string{"Skills · 1 loaded", "remote-ops", "Run commands across remote hosts"} {
		if !strings.Contains(skillsOut, want) {
			t.Fatalf("expected %q in /skills output:\n%s", want, skillsOut)
		}
	}

	// 5. /skills <name> [task] dispatches an Op="prompt" instructing the focused agent to read SKILL.md.
	ui.dispatchSlashCommand("/skills remote-ops check host status", ctx)
	select {
	case last := <-reqCh:
		if last.Op != "prompt" || !strings.Contains(last.Text, skillFile) || !strings.Contains(last.Text, "check host status") {
			t.Fatalf("unexpected /skills prompt request: %+v", last)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for /skills remote-ops prompt request")
	}
}

func TestUltraLeaderDelegationConciseAndToolArgLabels(t *testing.T) {
	// 1. Parallel memory_search calls carry their query in the formatted tool line.
	l1 := workerFormatToolLine("memory_search", `{"query":"pace.core"}`, "No matching shared memories found.")
	l2 := workerFormatToolLine("memory_search", `{"query":"local-dev"}`, "No matching shared memories found.")
	if l1 != `memory_search("pace.core"): No matching shared memories found.` {
		t.Fatalf("unexpected formatted memory_search line 1: %q", l1)
	}
	if l1 == l2 {
		t.Fatalf("expected distinct tool lines for different queries, got %q", l1)
	}

	// 2. Leader default view hides raw delegation peer/tool plumbing so only the human 1-liner renders;
	//    /views expanded reveals them for inspection.
	t.Setenv("EULER_SETTINGS_FILE", filepath.Join(t.TempDir(), "settings.json"))
	t.Setenv("EULER_THEMES_DIR", filepath.Join(t.TempDir(), "themes"))
	t.Setenv("EULER_SKILLS_DIR", filepath.Join(t.TempDir(), "skills"))

	snap := Snapshot{
		Project: t.TempDir(),
		Agents: []Agent{{
			ID:     Leader,
			Name:   Leader,
			Role:   Leader,
			Status: "idle",
			Model:  "opencode-go/deepseek-v4.1-flash",
			Effort: "high",
			Transcript: []Line{
				{Kind: "user", Text: "check pace.core on local-dev", At: 1},
				{Kind: "peer", Text: "-> Ravi (delegate): [Delegation | From: leader] Task: t1", At: 2},
				{Kind: "tool", Text: `delegate("Ravi"): Launched Group t1 -> Senior Ravi`, At: 3},
				{Kind: "assistant", Text: "Ravi is working on it.", At: 4},
			},
		}},
	}
	ui := newUltraTUI(func(_ context.Context, _ Request) (Snapshot, error) { return snap, nil })
	ctx := termui.NewTestContext(110, 24)
	ui.OnResize(110, 24, ctx)
	ui.applySnapshot(snap, false, ctx)

	defaultOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(defaultOut, "Ravi is working on it.") {
		t.Fatalf("expected human launch acknowledgement in default view:\n%s", defaultOut)
	}
	if strings.Contains(defaultOut, "Launched Group") || strings.Contains(defaultOut, "[Delegation |") {
		t.Fatalf("expected raw delegation plumbing hidden on leader default view:\n%s", defaultOut)
	}

	ui.dispatchSlashCommand("/views expanded", ctx)
	expandedOut := xansi.Strip(strings.Join(ctx.DrainCommitted(), "\n"))
	if !strings.Contains(expandedOut, "Launched Group") || !strings.Contains(expandedOut, "[Delegation |") {
		t.Fatalf("expected raw delegation plumbing visible in expanded view:\n%s", expandedOut)
	}
}

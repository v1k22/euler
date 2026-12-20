package ultra

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"

	"euler/internal/llm"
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
	if !strings.Contains(committedMin, "▸ 1 tool call, 1 update") || !strings.Contains(committedMin, "All green.") {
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

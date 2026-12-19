package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"euler/internal/llm"
)

func TestAgentUsageTriggersShouldAutoCompactAndCompactsChain(t *testing.T) {
	var callNum atomic.Int32
	var sawCompactPrompt, sawNoTools atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")

		if n == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done with turn.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":510000,\"completion_tokens\":500,\"total_tokens\":510500}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}

		// Compaction request: no tools, uses custom compact.md prompt.
		if len(req.Tools) == 0 {
			sawNoTools.Store(true)
		}
		if len(req.Messages) == 2 && strings.Contains(req.Messages[1].Content, "CUSTOM_COMPACT_MARKER") &&
			strings.Contains(req.Messages[1].Content, "<conversation>") {
			sawCompactPrompt.Store(true)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"## Goal\\nCompacted checkpoint.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetAutoCompactTokens(500_000)
	ag.SetCompactPrompt("CUSTOM_COMPACT_MARKER")

	events := make(chan Event, 32)
	go func() {
		defer close(events)
		ag.RunTurn(context.Background(), "work on feature", events)
	}()
	for ev := range events {
		if ev.Type == EventError {
			t.Fatalf("unexpected error: %v", ev.Err)
		}
	}

	if !ag.ShouldAutoCompact() {
		t.Fatalf("expected ShouldAutoCompact()=true after 510500 tokens (got context=%d)", ag.ContextTokens())
	}

	res, err := ag.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact error: %v", err)
	}
	if !sawCompactPrompt.Load() || !sawNoTools.Load() {
		t.Fatalf("expected compaction call with custom prompt and no tools (prompt=%v, noTools=%v)", sawCompactPrompt.Load(), sawNoTools.Load())
	}
	if res.TokensBefore < 500_000 || res.TokensAfter >= 500_000 {
		t.Fatalf("unexpected token reduction: before=%d after=%d", res.TokensBefore, res.TokensAfter)
	}
	if ag.ShouldAutoCompact() {
		t.Fatalf("expected ShouldAutoCompact()=false right after compaction (context=%d)", ag.ContextTokens())
	}

	hist := ag.History()
	if len(hist) < 3 || hist[0].Role != "system" || !strings.Contains(hist[1].Content, "<compaction-summary>") || hist[2].Role != "assistant" {
		t.Fatalf("unexpected compacted chain structure: %+v", hist)
	}
}

func TestCompactionPreservesRecentUserBoundaryAndMergesPreviousSummary(t *testing.T) {
	var sawPrevSummary atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.ChatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) == 2 && strings.Contains(req.Messages[1].Content, "<previous-summary>") {
			sawPrevSummary.Store(true)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"## Goal\\nMerged summary.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	ag := New(llm.NewClient(srv.URL, "k", "deepseek-flash", "high"), "You are Euler.")
	// Seed a chain with a prior summary, a large old turn (>25K tokens), and a recent small turn.
	bigOld := strings.Repeat("old-context ", 10_000) // ~30K tokens
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "<compaction-summary>\nOld goal\n</compaction-summary>"},
		{Role: "assistant", Content: compactionAckText},
		{Role: "user", Content: "old prompt"},
		{Role: "assistant", Content: bigOld},
		{Role: "user", Content: "recent prompt"},
		{Role: "assistant", Content: "recent reply"},
	})

	res, err := ag.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !sawPrevSummary.Load() {
		t.Fatal("expected compaction to forward <previous-summary> when merging")
	}
	if res.KeptMessages != 2 {
		t.Fatalf("expected 2 recent messages kept verbatim (recent prompt + reply), got %d", res.KeptMessages)
	}
	hist := ag.History()
	if len(hist) != 5 || hist[3].Role != "user" || hist[3].Content != "recent prompt" {
		t.Fatalf("expected kept tail to start on clean user boundary, got %+v", hist)
	}
}

func TestAutoCompactDisabledAllowsFullWindowUpTo95PercentHardLimit(t *testing.T) {
	ag := New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "big task"},
		{Role: "assistant", Content: "working on it"},
	})
	ag.SetAutoCompact(false, 500_000)

	// Default 1M (1,048,576) window -> 95% = 996,147.
	limit1M := DefaultContextWindow * HardAutoCompactPercent / 100
	if got := ag.HardAutoCompactLimit(); got != limit1M {
		t.Fatalf("HardAutoCompactLimit() = %d, want %d", got, limit1M)
	}

	// At 600K (> 500K soft threshold) with auto-compact=false, must NOT auto-compact.
	ag.lastContextTokens = 600_000
	if ag.ShouldAutoCompact() {
		t.Fatal("expected ShouldAutoCompact()=false at 600K when auto-compact is false")
	}

	// Exactly 95% is still within limit; >95% triggers unconditionally.
	ag.lastContextTokens = limit1M
	if ag.ShouldAutoCompact() {
		t.Fatalf("expected ShouldAutoCompact()=false at exactly 95%% (%d)", limit1M)
	}
	ag.lastContextTokens = limit1M + 1
	if !ag.ShouldAutoCompact() {
		t.Fatalf("expected ShouldAutoCompact()=true above 95%% (%d) even when auto-compact=false", limit1M+1)
	}

	// Verify dynamic scaling for a smaller model context window (200K -> >190K).
	ag.SetContextWindow(200_000)
	if got := ag.HardAutoCompactLimit(); got != 190_000 {
		t.Fatalf("HardAutoCompactLimit(200K) = %d, want 190000", got)
	}
	ag.lastContextTokens = 190_000
	if ag.ShouldAutoCompact() {
		t.Fatal("expected ShouldAutoCompact()=false at exactly 95% of 200K")
	}
	ag.lastContextTokens = 190_001
	if !ag.ShouldAutoCompact() {
		t.Fatal("expected ShouldAutoCompact()=true above 95% of 200K")
	}
}

func TestContextStatsBreakdown(t *testing.T) {
	ag := New(llm.NewClient("http://localhost", "k", "deepseek-flash", "high"), "You are Euler.")
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "You are Euler."},
		{Role: "user", Content: "inspect files"},
		{Role: "assistant", ReasoningContent: "Let me inspect the workspace.", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.ToolCallFunction{Name: "bash", Arguments: `{"command":"ls"}`}}}},
		{Role: "tool", ToolCallID: "c1", Name: "bash", Content: "main.go\nAGENTS.md"},
		{Role: "assistant", Content: "Found main.go and AGENTS.md."},
	})
	ag.lastContextTokens = 250_000
	ag.lastPromptTokens = 240_000
	ag.lastCacheHitTokens = 216_000
	ag.hasExactUsage = true

	stats := ag.ContextStats()
	if stats.UsedTokens != 250_000 || stats.ContextWindow != DefaultContextWindow {
		t.Fatalf("unexpected usage/window: %+v", stats)
	}
	if stats.FreeTokens != DefaultContextWindow-250_000 {
		t.Fatalf("FreeTokens = %d, want %d", stats.FreeTokens, DefaultContextWindow-250_000)
	}
	if stats.TurnCount != 1 || stats.MessageCount != 5 {
		t.Fatalf("unexpected counts: turns=%d msgs=%d", stats.TurnCount, stats.MessageCount)
	}
	if stats.SystemTokens == 0 || stats.UserTokens == 0 || stats.ThinkingTokens == 0 || stats.AssistantTokens == 0 || stats.ToolResultTokens == 0 {
		t.Fatalf("expected non-zero category breakdown, got %+v", stats)
	}
	wantHardLimit := DefaultContextWindow * HardAutoCompactPercent / 100
	if stats.HardLimitTokens != wantHardLimit {
		t.Fatalf("HardLimitTokens = %d, want %d", stats.HardLimitTokens, wantHardLimit)
	}
}

func TestSystemPromptBuilderRefreshesOnCompactAndReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"## Goal\\nKeep AGENTS.md fresh.\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	version := "v1"
	buildCalls := 0
	client := llm.NewClient(srv.URL, "k", "deepseek-flash", "high")
	ag := New(client, "Base\n\n<project_context>\nv1\n</project_context>")
	ag.SetSystemPromptBuilder(func() string {
		buildCalls++
		return "Base\n\n<project_context>\n" + version + "\n</project_context>"
	})

	// Normal turns must NOT touch history[0] or call the builder (preserves KV cache).
	version = "v2"
	ag.SetHistory([]llm.Message{
		{Role: "system", Content: "Base\n\n<project_context>\nv1\n</project_context>"},
		{Role: "user", Content: "edit AGENTS.md"},
		{Role: "assistant", Content: "Updated to v2."},
	})
	if buildCalls != 0 || !strings.Contains(ag.History()[0].Content, "v1") {
		t.Fatalf("expected frozen system prompt during normal turns, calls=%d sys=%q", buildCalls, ag.History()[0].Content)
	}

	// Compaction refreshes history[0] from the builder so post-compaction sees v2.
	if _, err := ag.Compact(context.Background()); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if buildCalls != 1 || !strings.Contains(ag.History()[0].Content, "v2") {
		t.Fatalf("expected Compact to refresh system prompt to v2, calls=%d sys=%q", buildCalls, ag.History()[0].Content)
	}

	// Reset (/new) refreshes history[0] again so the new session sees v3.
	version = "v3"
	ag.Reset()
	if buildCalls != 2 || !strings.Contains(ag.History()[0].Content, "v3") {
		t.Fatalf("expected Reset to refresh system prompt to v3, calls=%d sys=%q", buildCalls, ag.History()[0].Content)
	}
}

package session

import (
	"path/filepath"
	"testing"
	"time"

	"euler/internal/llm"
)

func TestStoreSaveLoadListAndPrefixMatch(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Empty directory should list cleanly without error.
	empty, err := store.List()
	if err != nil {
		t.Fatalf("List empty: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(empty))
	}

	t1 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(15 * time.Minute)

	s1 := Session{
		ID:             "20261218-120000-aaaaaa",
		Title:          "Inspect Go project",
		CreatedAt:      t1,
		UpdatedAt:      t1,
		Model:          "deepseek-flash",
		ThinkingEffort: "high",
		TurnCount:      1,
		Messages: []llm.Message{
			{Role: "system", Content: "You are Euler."},
			{Role: "user", Content: "Inspect Go project"},
			{Role: "assistant", ReasoningContent: "Let's check.", Content: "Looks clean."},
		},
		Blocks: []Block{
			{Kind: "user", Text: "Inspect Go project"},
			{Kind: "answer", Text: "Looks clean."},
		},
	}

	s2 := Session{
		ID:             "20261218-121500-bbbbbb",
		Title:          "Debug bash tool",
		CreatedAt:      t2,
		UpdatedAt:      t2,
		Model:          "deepseek-v4-pro",
		ThinkingEffort: "max",
		TurnCount:      2,
		Messages: []llm.Message{
			{Role: "system", Content: "You are Euler."},
			{Role: "user", Content: "Debug bash tool"},
		},
	}

	if err := store.Save(s1); err != nil {
		t.Fatalf("Save s1: %v", err)
	}
	if err := store.Save(s2); err != nil {
		t.Fatalf("Save s2: %v", err)
	}

	// List should return newest first (s2 then s1).
	list, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].ID != s2.ID || list[1].ID != s1.ID {
		t.Fatalf("unexpected list order: %+v", list)
	}

	// Load by exact ID.
	loaded, err := store.Load(s1.ID)
	if err != nil {
		t.Fatalf("Load exact: %v", err)
	}
	if loaded.Title != s1.Title || len(loaded.Messages) != 3 || loaded.Messages[2].ReasoningContent != "Let's check." {
		t.Fatalf("unexpected loaded session: %+v", loaded)
	}

	// Load by unambiguous prefix.
	prefixed, err := store.Load("20261218-121500")
	if err != nil {
		t.Fatalf("Load prefix: %v", err)
	}
	if prefixed.ID != s2.ID {
		t.Fatalf("got ID %q, want %q", prefixed.ID, s2.ID)
	}

	// Reject path traversal IDs.
	if _, err := store.Load("../evil"); err == nil {
		t.Fatal("expected error for invalid session id")
	}
}

func TestDefaultDirUsesDotEuler(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EULER_SESSIONS_DIR", "")

	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	want := filepath.Join(home, ".euler", "sessions")
	if got != want {
		t.Fatalf("DefaultDir() = %q, want %q", got, want)
	}
}

package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadSystemPromptFromWorkingDir(t *testing.T) {
	tmp := t.TempDir()
	promptPath := filepath.Join(tmp, "prompt", "system.md")
	if err := os.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	want := "You are Euler custom prompt."
	if err := os.WriteFile(promptPath, []byte(want+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir: %v", err)
	}

	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("EULER_SYSTEM_PROMPT_FILE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SystemPrompt != want {
		t.Fatalf("SystemPrompt = %q, want %q", cfg.SystemPrompt, want)
	}
	if cfg.SystemPromptPath != promptPath {
		t.Fatalf("SystemPromptPath = %q, want %q", cfg.SystemPromptPath, promptPath)
	}
}

func TestLoadSystemPromptExplicitOverride(t *testing.T) {
	tmp := t.TempDir()
	customPath := filepath.Join(tmp, "custom.md")
	if err := os.WriteFile(customPath, []byte("Custom override prompt"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("EULER_SYSTEM_PROMPT_FILE", customPath)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SystemPrompt != "Custom override prompt" {
		t.Fatalf("SystemPrompt = %q, want %q", cfg.SystemPrompt, "Custom override prompt")
	}

	// Missing explicit override should fail fast.
	t.Setenv("EULER_SYSTEM_PROMPT_FILE", filepath.Join(tmp, "does-not-exist.md"))
	if _, err := Load(); err == nil {
		t.Fatal("expected error when EULER_SYSTEM_PROMPT_FILE does not exist")
	}
}

func TestLoadCompactPromptFromWorkingDir(t *testing.T) {
	tmp := t.TempDir()
	compactPath := filepath.Join(tmp, "prompt", "compact.md")
	if err := os.MkdirAll(filepath.Dir(compactPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	want := "Custom compact summary instructions."
	if err := os.WriteFile(compactPath, []byte(want+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir: %v", err)
	}

	t.Setenv("DEEPSEEK_API_KEY", "test-key")
	t.Setenv("EULER_COMPACT_PROMPT_FILE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.CompactPrompt != want {
		t.Fatalf("CompactPrompt = %q, want %q", cfg.CompactPrompt, want)
	}
	if cfg.CompactPromptPath != compactPath {
		t.Fatalf("CompactPromptPath = %q, want %q", cfg.CompactPromptPath, compactPath)
	}
}

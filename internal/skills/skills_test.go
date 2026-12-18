package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func TestDiscoverAcrossAllHarnessesDeduplicatesByPriorityAndSymlink(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	repo := filepath.Join(tmp, "repo")
	sub := filepath.Join(repo, "pkg", "sub")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	// Global skills across multiple harnesses.
	writeFile(t, filepath.Join(home, ".euler", "skills", "shared-skill", "SKILL.md"),
		"---\nname: shared-skill\ndescription: Euler global version wins over Pi.\n---\n# Euler")
	writeFile(t, filepath.Join(home, ".pi", "agent", "skills", "shared-skill", "SKILL.md"),
		"---\nname: shared-skill\ndescription: Pi duplicate should be skipped.\n---\n# Pi")
	writeFile(t, filepath.Join(home, ".pi", "agent", "skills", "pi-folded", "SKILL.md"),
		"---\nname: pi-folded\ndescription: >\n  Multi-line folded description\n  from Pi skill.\n---\n# Pi Folded\nBody text.")
	writeFile(t, filepath.Join(home, ".claude", "skills", "claude-only", "SKILL.md"),
		"---\nname: claude-only\ndescription: \"Quoted Claude skill description\"\n---\n# Claude")
	writeFile(t, filepath.Join(home, ".codex", "skills", "codex-only", "SKILL.md"),
		"---\nname: codex-only\ndescription: Codex skill\n---\n# Codex")
	writeFile(t, filepath.Join(home, ".config", "opencode", "skills", "opencode-only", "SKILL.md"),
		"---\nname: opencode-only\ndescription: OpenCode skill\n---\n# OpenCode")
	writeFile(t, filepath.Join(home, ".gemini", "config", "skills", "agy-only", "SKILL.md"),
		"---\nname: agy-only\ndescription: >-\n  Antigravity skill\n  with chomp.\n---\n# AGY")
	writeFile(t, filepath.Join(home, ".agents", "skills", "manual-only", "SKILL.md"),
		"---\nname: manual-only\ndescription: Hidden from automatic model prompt\ndisable-model-invocation: true\n---\n# Manual")

	// Symlinked duplicate into ~/.claude/skills pointing to pi-folded.
	symlinkTarget := filepath.Join(home, ".pi", "agent", "skills", "pi-folded")
	symlinkPath := filepath.Join(home, ".claude", "skills", "pi-folded-link")
	if err := os.Symlink(symlinkTarget, symlinkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Project-level override in repo/.euler/skills beats global ~/.euler/skills.
	writeFile(t, filepath.Join(repo, ".euler", "skills", "project-skill", "SKILL.md"),
		"---\ndescription: Name inferred from folder.\n---\n# Project")
	writeFile(t, filepath.Join(repo, ".agents", "skills", "claude-only", "SKILL.md"),
		"---\nname: claude-only\ndescription: Project .agents override wins over global Claude.\n---\n# Override")

	// Default (importAll=false): ONLY Euler's own paths (.euler/skills and ~/.euler/skills).
	eulerOnly := Discover(DefaultRoots(sub, home, "", false))
	if len(eulerOnly) != 2 {
		t.Fatalf("importAll=false discovered %d skills, want 2 (project-skill + shared-skill): %+v", len(eulerOnly), eulerOnly)
	}
	if eulerOnly[0].Name != "project-skill" || eulerOnly[1].Name != "shared-skill" {
		t.Fatalf("importAll=false returned unexpected skills: %+v", eulerOnly)
	}

	// importAll=true: imports and deduplicates across Euler + all other harnesses.
	roots := DefaultRoots(sub, home, "", true)
	list := Discover(roots)

	byName := make(map[string]Skill, len(list))
	for _, s := range list {
		if _, dup := byName[s.Name]; dup {
			t.Fatalf("duplicate skill name returned: %q", s.Name)
		}
		byName[s.Name] = s
	}

	if len(list) != 8 {
		t.Fatalf("discovered %d skills, want 8: %+v", len(list), list)
	}

	// Verify priority winners.
	if got := byName["shared-skill"]; got.Source != "euler" || !strings.Contains(got.Description, "Euler global") {
		t.Errorf("shared-skill = %+v, want euler global winner", got)
	}
	if got := byName["claude-only"]; got.Source != "agents (project)" || !strings.Contains(got.Description, "Project .agents override") {
		t.Errorf("claude-only = %+v, want agents (project) override", got)
	}
	if got := byName["pi-folded"]; got.Source != "pi" || got.Description != "Multi-line folded description from Pi skill." {
		t.Errorf("pi-folded = %+v, unexpected folded description", got)
	}
	if got := byName["project-skill"]; got.Source != "euler (project)" || got.Name != "project-skill" {
		t.Errorf("project-skill = %+v, want inferred folder name", got)
	}
	if got := byName["agy-only"]; got.Source != "antigravity" || got.Description != "Antigravity skill with chomp." {
		t.Errorf("agy-only = %+v, unexpected antigravity skill", got)
	}
	if got := byName["codex-only"]; got.Source != "codex" {
		t.Errorf("codex-only = %+v", got)
	}
	if got := byName["opencode-only"]; got.Source != "opencode" {
		t.Errorf("opencode-only = %+v", got)
	}

	// Verify system prompt formatting excludes disable-model-invocation skills.
	prompt := FormatForSystemPrompt(list)
	if !strings.Contains(prompt, "<available_skills>") || !strings.Contains(prompt, "<name>pi-folded</name>") {
		t.Fatalf("unexpected formatted prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "manual-only") {
		t.Fatalf("expected disable-model-invocation skill excluded from system prompt:\n%s", prompt)
	}

	// Verify LoadBody strips frontmatter.
	body, err := LoadBody(byName["pi-folded"].FilePath)
	if err != nil || !strings.Contains(body, "# Pi Folded") || strings.Contains(body, "description:") {
		t.Fatalf("LoadBody = (%q, %v)", body, err)
	}

	// Verify FindByName exact & prefix lookup.
	found, err := FindByName(list, "pi-fold")
	if err != nil || found.Name != "pi-folded" {
		t.Fatalf("FindByName(pi-fold) = (%+v, %v)", found, err)
	}
}

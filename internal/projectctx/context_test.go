package projectctx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverPrecedenceAndAncestorOrder(t *testing.T) {
	root := t.TempDir()
	globalDir := filepath.Join(root, "global-euler")
	workspace := filepath.Join(root, "workspace")
	project := filepath.Join(workspace, "project")
	sub := filepath.Join(project, "sub")
	for _, d := range []string{globalDir, sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Global uses CLAUDE.md
	if err := os.WriteFile(filepath.Join(globalDir, "CLAUDE.md"), []byte("global instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Workspace has both AGENTS.md and CLAUDE.md -> AGENTS.md wins
	if err := os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("workspace agents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "CLAUDE.md"), []byte("workspace claude"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Project has EULER.md and AGENTS.md -> EULER.md wins
	if err := os.WriteFile(filepath.Join(project, "EULER.md"), []byte("\uFEFFproject euler rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "AGENTS.md"), []byte("project agents"), 0o644); err != nil {
		t.Fatal(err)
	}

	files := discoverWithStop(sub, globalDir, root)
	if len(files) != 3 {
		t.Fatalf("expected 3 files, got %d: %+v", len(files), files)
	}
	if filepath.Base(files[0].Path) != "CLAUDE.md" || files[0].Content != "global instructions\n" {
		t.Fatalf("unexpected file[0]: %+v", files[0])
	}
	if filepath.Base(files[1].Path) != "AGENTS.md" || files[1].Content != "workspace agents" {
		t.Fatalf("unexpected file[1]: %+v", files[1])
	}
	if filepath.Base(files[2].Path) != "EULER.md" || files[2].Content != "project euler rules" {
		t.Fatalf("unexpected file[2] (BOM should be stripped): %+v", files[2])
	}

	formatted := FormatForSystemPrompt(files)
	if !strings.HasPrefix(formatted, "\n\n<project_context>\n") || !strings.HasSuffix(formatted, "\n</project_context>") {
		t.Fatalf("unexpected formatted wrapper:\n%s", formatted)
	}
	if !strings.Contains(formatted, `<project_instructions path="`+files[2].Path+`">`) {
		t.Fatalf("missing project_instructions path tag:\n%s", formatted)
	}
}

func TestDiscoverDeduplicatesSymlinksAndIgnoresEmptyFiles(t *testing.T) {
	root := t.TempDir()
	globalDir := filepath.Join(root, "global")
	project := filepath.Join(root, "project")
	for _, d := range []string{globalDir, project} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Real file in globalDir, symlinked into project -> should only load once!
	target := filepath.Join(globalDir, "AGENTS.md")
	if err := os.WriteFile(target, []byte("shared instructions"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(project, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	// Empty EULER.md should be skipped in favor of non-empty AGENTS.md (which is deduped)
	if err := os.WriteFile(filepath.Join(project, "EULER.md"), []byte("   \n\t "), 0o644); err != nil {
		t.Fatal(err)
	}

	files := discoverWithStop(project, globalDir, root)
	if len(files) != 1 {
		t.Fatalf("expected 1 deduplicated file, got %d: %+v", len(files), files)
	}
}

func TestFormatForSystemPromptEmpty(t *testing.T) {
	if got := FormatForSystemPrompt(nil); got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

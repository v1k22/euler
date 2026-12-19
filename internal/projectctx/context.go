package projectctx

import (
	"os"
	"path/filepath"
	"strings"
)

// Candidate filenames checked in each directory (first match wins per directory).
var candidateFilenames = []string{
	"EULER.md",
	"EULER.MD",
	"AGENTS.override.md",
	"AGENTS.md",
	"AGENTS.MD",
	"CLAUDE.md",
	"CLAUDE.MD",
}

// File represents one discovered project/global instruction file.
type File struct {
	Path    string
	Content string
}

// DefaultGlobalDir returns ~/.euler (or "" if home directory cannot be resolved).
func DefaultGlobalDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".euler")
}

// Discover loads global (~/.euler) and ancestor/project instruction files
// (EULER.md, AGENTS.override.md, AGENTS.md, CLAUDE.md — first match per directory)
// walking from the outermost ancestor down to cwd.
//
// Files are deduplicated by canonical real path (resolving symlinks) and linked
// git worktrees shadow the main repo's root instruction file so the same logical
// repo instructions are never injected twice.
func Discover(cwd, globalDir string) []File {
	return discoverWithStop(cwd, globalDir, "")
}

func discoverWithStop(cwd, globalDir, stopDir string) []File {
	var (
		out  []File
		seen = make(map[string]bool)
	)

	if strings.TrimSpace(globalDir) != "" {
		if absGlobal, err := filepath.Abs(globalDir); err == nil {
			if f, ok := loadFromDir(absGlobal); ok {
				key := canonicalPath(f.Path)
				if !seen[key] {
					seen[key] = true
					out = append(out, f)
				}
			}
		}
	}

	if strings.TrimSpace(cwd) == "" {
		return out
	}
	absCWD, err := filepath.Abs(cwd)
	if err != nil {
		return out
	}

	absStop := ""
	if strings.TrimSpace(stopDir) != "" {
		if resolved, err := filepath.Abs(stopDir); err == nil {
			absStop = filepath.Clean(resolved)
		}
	}

	shadowedMainRepoFile := findShadowedWorktreeFile(absCWD)

	var ancestors []File
	dir := filepath.Clean(absCWD)
	for {
		if f, ok := loadFromDir(dir); ok {
			isShadowed := shadowedMainRepoFile != "" &&
				filepath.Join(canonicalPath(dir), filepath.Base(f.Path)) == shadowedMainRepoFile
			if !isShadowed {
				key := canonicalPath(f.Path)
				if !seen[key] {
					seen[key] = true
					ancestors = append(ancestors, f)
				}
			}
		}
		if absStop != "" && dir == absStop {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	// Reverse ancestors so outermost ancestor comes first and cwd comes last (most specific).
	for i := len(ancestors) - 1; i >= 0; i-- {
		out = append(out, ancestors[i])
	}
	return out
}

// FormatForSystemPrompt renders discovered instruction files inside a
// <project_context> block placed immediately after the base system prompt.
// Returns "" when files is empty.
func FormatForSystemPrompt(files []File) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<project_context>\n")
	for i, f := range files {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(`<project_instructions path="`)
		b.WriteString(f.Path)
		b.WriteString("\">\n")
		b.WriteString(f.Content)
		if !strings.HasSuffix(f.Content, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("</project_instructions>")
	}
	b.WriteString("\n</project_context>")
	return b.String()
}

func loadFromDir(dir string) (File, bool) {
	for _, name := range candidateFilenames {
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		content := strings.TrimPrefix(string(data), "\uFEFF")
		if strings.TrimSpace(content) == "" {
			continue
		}
		return File{
			Path:    full,
			Content: content,
		}, true
	}
	return File{}, false
}

func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

// findShadowedWorktreeFile detects when cwd is inside a nested linked git worktree
// (e.g. main-repo/.worktrees/feat) that has its own instruction file, returning the
// canonical path of the main repo's corresponding root instruction file so both are
// not injected twice.
func findShadowedWorktreeFile(cwd string) string {
	dir := cwd
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				// Standard repository root, not a linked worktree.
				return ""
			}
			// Linked worktree: `.git` is a regular file containing `gitdir: <path>`.
			raw, err := os.ReadFile(dotGit)
			if err != nil {
				return ""
			}
			line := strings.TrimSpace(string(raw))
			if !strings.HasPrefix(line, "gitdir:") {
				return ""
			}
			gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(dir, gitDir)
			}
			commondirBytes, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
			if err != nil {
				return ""
			}
			commonRel := strings.TrimSpace(string(commondirBytes))
			commonGitDir := commonRel
			if !filepath.IsAbs(commonGitDir) {
				commonGitDir = filepath.Join(gitDir, commonRel)
			}
			commonGitDir = canonicalPath(commonGitDir)
			worktreeRoot := canonicalPath(dir)
			mainRepoRoot := filepath.Dir(commonGitDir)

			if worktreeRoot == mainRepoRoot || !isSubpath(mainRepoRoot, worktreeRoot) {
				return ""
			}
			if canonicalPath(filepath.Join(mainRepoRoot, ".git")) != commonGitDir {
				return ""
			}
			if wtFile, ok := loadFromDir(worktreeRoot); ok {
				return filepath.Join(mainRepoRoot, filepath.Base(wtFile.Path))
			}
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil || rel == "." || rel == "" {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

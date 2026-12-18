package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const skillFileName = "SKILL.md"

// Root describes a candidate skills directory and its human-readable harness origin.
type Root struct {
	Path   string
	Source string
}

// Skill represents a single discovered agent skill (following the agentskills.io SKILL.md format).
type Skill struct {
	Name                   string
	Description            string
	FilePath               string
	BaseDir                string
	Source                 string
	DisableModelInvocation bool
}

// DefaultRoots returns skill discovery directories in priority order (highest first).
// When importAll is false (Euler's default), only Euler's own paths are scanned:
//   - Project: .euler/skills (walking up from cwd to the git repo root)
//   - Global:  ~/.euler/skills (or eulerSkillsOverride)
//
// When importAll is true, all other harness paths are also scanned and deduplicated:
//   - Project: .agents/skills, .pi/skills, .claude/skills, .opencode/skills, .codex/skills
//   - Global:  ~/.agents/skills, ~/.pi/agent/skills, ~/.claude/skills, ~/.codex/skills,
//     ~/.config/opencode/skills, ~/.gemini/config/skills
func DefaultRoots(cwd, homeDir, eulerSkillsOverride string, importAll bool) []Root {
	var roots []Root

	// 1. Project-local skill roots (walk from cwd up to git repo root).
	projectSubdirs := []struct {
		rel    string
		source string
	}{
		{filepath.Join(".euler", "skills"), "euler (project)"},
	}
	if importAll {
		projectSubdirs = append(projectSubdirs,
			struct{ rel, source string }{filepath.Join(".agents", "skills"), "agents (project)"},
			struct{ rel, source string }{filepath.Join(".pi", "skills"), "pi (project)"},
			struct{ rel, source string }{filepath.Join(".claude", "skills"), "claude (project)"},
			struct{ rel, source string }{filepath.Join(".opencode", "skills"), "opencode (project)"},
			struct{ rel, source string }{filepath.Join(".codex", "skills"), "codex (project)"},
		)
	}
	for _, dir := range ancestorDirsToRepoRoot(cwd) {
		for _, sub := range projectSubdirs {
			roots = append(roots, Root{
				Path:   filepath.Join(dir, sub.rel),
				Source: sub.source,
			})
		}
	}

	// 2. Global user skill roots.
	eulerGlobal := strings.TrimSpace(eulerSkillsOverride)
	if eulerGlobal == "" && homeDir != "" {
		eulerGlobal = filepath.Join(homeDir, ".euler", "skills")
	}
	if eulerGlobal != "" {
		roots = append(roots, Root{Path: eulerGlobal, Source: "euler"})
	}
	if importAll && homeDir != "" {
		roots = append(roots,
			Root{Path: filepath.Join(homeDir, ".agents", "skills"), Source: "agents"},
			Root{Path: filepath.Join(homeDir, ".pi", "agent", "skills"), Source: "pi"},
			Root{Path: filepath.Join(homeDir, ".claude", "skills"), Source: "claude"},
			Root{Path: filepath.Join(homeDir, ".codex", "skills"), Source: "codex"},
			Root{Path: filepath.Join(homeDir, ".config", "opencode", "skills"), Source: "opencode"},
			Root{Path: filepath.Join(homeDir, ".gemini", "config", "skills"), Source: "antigravity"},
		)
	}

	return roots
}

// DiscoverAll discovers and deduplicates skills for cwd.
// When importAll is false, only Euler's own paths (.euler/skills and ~/.euler/skills) are scanned.
func DiscoverAll(cwd, eulerSkillsOverride string, importAll bool) []Skill {
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}
	homeDir, _ := os.UserHomeDir()
	return Discover(DefaultRoots(cwd, homeDir, eulerSkillsOverride, importAll))
}

// Discover scans roots in priority order, parses SKILL.md (and flat root .md) files,
// deduplicates by both resolved real file path and canonical skill name (first wins),
// and returns the merged list sorted alphabetically by Name for stable prompt caching.
func Discover(roots []Root) []Skill {
	seenRealPaths := make(map[string]bool)
	seenNames := make(map[string]bool)
	var skills []Skill

	for _, root := range roots {
		if strings.TrimSpace(root.Path) == "" {
			continue
		}
		info, err := os.Stat(root.Path)
		if err != nil || !info.IsDir() {
			continue
		}

		candidates := scanSkillFiles(root.Path, 0)
		for _, filePath := range candidates {
			realPath := resolveRealPath(filePath)
			if seenRealPaths[realPath] {
				continue
			}

			sk, ok := parseSkillFile(filePath, root.Source)
			if !ok {
				continue
			}

			canonName := strings.ToLower(strings.TrimSpace(sk.Name))
			if canonName == "" || seenNames[canonName] {
				continue
			}

			seenRealPaths[realPath] = true
			seenNames[canonName] = true
			skills = append(skills, sk)
		}
	}

	sort.Slice(skills, func(i, j int) bool {
		return strings.ToLower(skills[i].Name) < strings.ToLower(skills[j].Name)
	})
	return skills
}

// FormatForSystemPrompt builds the progressive-disclosure <available_skills> block
// appended to Euler's system prompt. Returns "" when there are no model-visible skills.
func FormatForSystemPrompt(list []Skill) string {
	var visible []Skill
	for _, s := range list {
		if !s.DisableModelInvocation {
			visible = append(visible, s)
		}
	}
	if len(visible) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("\n\nThe following skills provide specialized instructions for specific tasks.\n")
	b.WriteString("Use progressive disclosure: when a task matches a skill's description, read its SKILL.md file using the bash tool (for example `cat <location>`) before proceeding. Relative paths inside a skill refer to its directory.\n\n")
	b.WriteString("<available_skills>\n")
	for _, s := range visible {
		b.WriteString("  <skill>\n")
		fmt.Fprintf(&b, "    <name>%s</name>\n", escapeXML(s.Name))
		fmt.Fprintf(&b, "    <description>%s</description>\n", escapeXML(s.Description))
		fmt.Fprintf(&b, "    <location>%s</location>\n", escapeXML(s.FilePath))
		b.WriteString("  </skill>\n")
	}
	b.WriteString("</available_skills>")
	return b.String()
}

// LoadBody reads a skill's markdown body with YAML frontmatter stripped.
func LoadBody(filePath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	_, body := splitFrontmatter(string(data))
	return strings.TrimSpace(body), nil
}

// FindByName locates a skill by exact case-insensitive name or unambiguous prefix.
func FindByName(list []Skill, query string) (Skill, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return Skill{}, fmt.Errorf("skill name cannot be empty")
	}
	var prefixMatches []Skill
	for _, s := range list {
		lower := strings.ToLower(s.Name)
		if lower == q {
			return s, nil
		}
		if strings.HasPrefix(lower, q) {
			prefixMatches = append(prefixMatches, s)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], nil
	}
	if len(prefixMatches) > 1 {
		names := make([]string, len(prefixMatches))
		for i, m := range prefixMatches {
			names[i] = m.Name
		}
		return Skill{}, fmt.Errorf("ambiguous skill prefix %q (matches: %s)", query, strings.Join(names, ", "))
	}
	return Skill{}, fmt.Errorf("skill %q not found", query)
}

func ancestorDirsToRepoRoot(cwd string) []string {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil
	}

	var dirs []string
	cur := abs
	for {
		dirs = append(dirs, cur)
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			// Reached repository root — stop walking above repo boundary.
			return dirs
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Not inside a git repo: scope project discovery to cwd only so we don't
			// accidentally double-scan $HOME as a project root.
			return []string{abs}
		}
		cur = parent
	}
}

const maxSkillScanDepth = 2

func scanSkillFiles(dir string, depth int) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	// If this nested directory itself contains SKILL.md, treat it as a leaf skill directory.
	if depth > 0 {
		for _, e := range entries {
			if !e.IsDir() && e.Name() == skillFileName {
				return []string{filepath.Join(dir, skillFileName)}
			}
		}
	}

	var files []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" {
			continue
		}
		full := filepath.Join(dir, name)

		// Follow symlinks to directories/files via os.Stat.
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if info.IsDir() {
			if depth < maxSkillScanDepth {
				files = append(files, scanSkillFiles(full, depth+1)...)
			}
			continue
		}
		if depth == 0 && strings.HasSuffix(strings.ToLower(name), ".md") && !strings.EqualFold(name, "README.md") {
			files = append(files, full)
		}
	}
	return files
}

func resolveRealPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func parseSkillFile(filePath, source string) (Skill, bool) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return Skill{}, false
	}

	fm, _ := splitFrontmatter(string(data))
	fields := parseFrontmatterFields(fm)

	desc := strings.TrimSpace(fields["description"])
	if desc == "" {
		return Skill{}, false
	}

	name := strings.TrimSpace(fields["name"])
	if name == "" {
		if filepath.Base(filePath) == skillFileName {
			name = filepath.Base(filepath.Dir(filePath))
		} else {
			base := filepath.Base(filePath)
			name = strings.TrimSuffix(base, filepath.Ext(base))
		}
	}
	if name == "" {
		return Skill{}, false
	}

	absPath, err := filepath.Abs(filePath)
	if err != nil {
		absPath = filePath
	}

	disableModel := strings.EqualFold(strings.TrimSpace(fields["disable-model-invocation"]), "true")

	return Skill{
		Name:                   name,
		Description:            strings.Join(strings.Fields(desc), " "),
		FilePath:               absPath,
		BaseDir:                filepath.Dir(absPath),
		Source:                 source,
		DisableModelInvocation: disableModel,
	}, true
}

func splitFrontmatter(content string) (string, string) {
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", norm
	}
	rest := norm[4:]
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return "", norm
	}
	fm := rest[:idx]
	after := rest[idx+4:]
	after = strings.TrimPrefix(after, "\n")
	return fm, after
}

// parseFrontmatterFields parses simple top-level YAML frontmatter key/value pairs,
// including quoted strings and multi-line folded (>, >-, >+) / literal (|, |-, |+) scalars.
func parseFrontmatterFields(fm string) map[string]string {
	out := make(map[string]string)
	if strings.TrimSpace(fm) == "" {
		return out
	}

	lines := strings.Split(fm, "\n")
	for i := 0; i < len(lines); {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			i++
			continue
		}
		// Only parse top-level keys (column 0).
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			i++
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			i++
			continue
		}

		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := strings.TrimSpace(line[colon+1:])

		if val == ">" || val == ">-" || val == ">+" || val == "|" || val == "|-" || val == "|+" {
			folded := strings.HasPrefix(val, ">")
			var blockLines []string
			i++
			for i < len(lines) {
				next := lines[i]
				if strings.TrimSpace(next) == "" {
					blockLines = append(blockLines, "")
					i++
					continue
				}
				if strings.HasPrefix(next, " ") || strings.HasPrefix(next, "\t") {
					blockLines = append(blockLines, strings.TrimSpace(next))
					i++
					continue
				}
				break
			}
			if folded {
				out[key] = strings.TrimSpace(strings.Join(blockLines, " "))
			} else {
				out[key] = strings.TrimSpace(strings.Join(blockLines, "\n"))
			}
			continue
		}

		out[key] = unquoteYAML(val)
		i++
	}
	return out
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func escapeXML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

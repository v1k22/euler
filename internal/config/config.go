package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultBaseURL           = "https://api.deepseek.com"
	DefaultOpenCodeGoBaseURL = "https://opencode.ai/inference/go/openai/v1"
	DefaultModel             = "deepseek-flash"
	DefaultThinkingEffort    = "high"
	DefaultSystemPromptRel   = "prompt/system.md"
	DefaultCompactPromptRel  = "prompt/compact.md"
	DefaultEnhancedPromptRel = "prompt/enhanced.md"
	DefaultSystemPromptText  = "You are Euler. You are a helpful AI assistant. " +
		"You have access to one tool call: bash, which executes bash commands on the user's machine. " +
		"Use the bash tool when helpful to inspect the environment, run commands, or verify results, and assist the user with their task. " +
		"Pass background: true to bash for long-running commands; you will be automatically woken up with the output once they finish."
	DefaultCompactPromptText = "The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.\n\n" +
		"Use this EXACT format:\n\n" +
		"## Goal\n[What is the user trying to accomplish?]\n\n" +
		"## Constraints & Preferences\n- [Constraints or preferences, or \"(none)\"]\n\n" +
		"## Progress\n### Done\n- [x] [Completed tasks]\n\n### In Progress\n- [ ] [Current work]\n\n### Blocked\n- [Issues preventing progress, if any]\n\n" +
		"## Key Decisions\n- **[Decision]**: [Brief rationale]\n\n" +
		"## Next Steps\n1. [Ordered list of what should happen next]\n\n" +
		"## Critical Context\n- [Exact file paths, function names, error messages, or \"(none)\"]\n\n" +
		"Keep each section concise. Preserve exact file paths, function names, and error messages."
	DefaultEnhancedPromptText = "You are Euler's live status summarizer. Read the user's goal, any previous status lines, and the latest batch of internal steps (thoughts and bash tool calls), then write a single ultra-short one-line status update of what was just done.\n\n" +
		"Rules:\n" +
		"- Output STRICTLY ONE plain-text line (under 95 characters, no newlines, no markdown, no bullets, no surrounding quotes, no \"Summary:\" prefix).\n" +
		"- Write in natural first-person past tense focusing on concrete actions and findings.\n" +
		"- Do NOT repeat anything already stated in <previous-updates>.\n" +
		"- Do NOT answer the user's prompt directly; only summarize what these steps just accomplished."
)

// Config holds runtime configuration for the Euler harness.
type Config struct {
	APIKey             string
	BaseURL            string
	OpenCodeAPIKey     string
	OpenCodeGoBaseURL  string
	Model              string
	ModelFromEnv       bool
	ThinkingEffort     string
	SessionsDir        string
	SettingsPath       string
	AuthPath           string
	SkillsDir          string
	SystemPrompt       string
	SystemPromptPath   string
	CompactPrompt      string
	CompactPromptPath  string
	EnhancedPrompt     string
	EnhancedPromptPath string
}

// Load reads configuration from environment variables and loads the runtime
// prompt files. DEEPSEEK_API_KEY is optional here because interactive users can
// authenticate via /login (persisted in ~/.euler/auth.json).
func Load() (Config, error) {
	apiKey := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))

	baseURL := strings.TrimSpace(os.Getenv("DEEPSEEK_BASE_URL"))
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	opencodeAPIKey := strings.TrimSpace(os.Getenv("OPENCODE_API_KEY"))
	opencodeBaseURL := strings.TrimSpace(os.Getenv("OPENCODE_GO_BASE_URL"))
	if opencodeBaseURL == "" {
		opencodeBaseURL = DefaultOpenCodeGoBaseURL
	}
	opencodeBaseURL = strings.TrimRight(opencodeBaseURL, "/")

	rawModel := strings.TrimSpace(os.Getenv("EULER_MODEL"))
	modelFromEnv := rawModel != ""
	model := rawModel
	if model == "" {
		model = DefaultModel
	}

	thinking := strings.ToLower(strings.TrimSpace(os.Getenv("EULER_THINKING")))
	if thinking == "" {
		thinking = DefaultThinkingEffort
	}

	sessionsDir := strings.TrimSpace(os.Getenv("EULER_SESSIONS_DIR"))
	settingsPath := strings.TrimSpace(os.Getenv("EULER_SETTINGS_FILE"))
	authPath := strings.TrimSpace(os.Getenv("EULER_AUTH_FILE"))
	skillsDir := strings.TrimSpace(os.Getenv("EULER_SKILLS_DIR"))

	systemPrompt, promptPath, err := loadPromptFile("EULER_SYSTEM_PROMPT_FILE", DefaultSystemPromptRel, DefaultSystemPromptText)
	if err != nil {
		return Config{}, err
	}

	compactPrompt, compactPath, err := loadPromptFile("EULER_COMPACT_PROMPT_FILE", DefaultCompactPromptRel, DefaultCompactPromptText)
	if err != nil {
		return Config{}, err
	}

	enhancedPrompt, enhancedPath, err := loadPromptFile("EULER_ENHANCED_PROMPT_FILE", DefaultEnhancedPromptRel, DefaultEnhancedPromptText)
	if err != nil {
		return Config{}, err
	}

	return Config{
		APIKey:             apiKey,
		BaseURL:            baseURL,
		OpenCodeAPIKey:     opencodeAPIKey,
		OpenCodeGoBaseURL:  opencodeBaseURL,
		Model:              model,
		ModelFromEnv:       modelFromEnv,
		ThinkingEffort:     thinking,
		SessionsDir:        sessionsDir,
		SettingsPath:       settingsPath,
		AuthPath:           authPath,
		SkillsDir:          skillsDir,
		SystemPrompt:       systemPrompt,
		SystemPromptPath:   promptPath,
		CompactPrompt:      compactPrompt,
		CompactPromptPath:  compactPath,
		EnhancedPrompt:     enhancedPrompt,
		EnhancedPromptPath: enhancedPath,
	}, nil
}

func loadPromptFile(envVar, relPath, fallback string) (string, string, error) {
	if explicit := strings.TrimSpace(os.Getenv(envVar)); explicit != "" {
		content, err := readPromptFile(explicit)
		if err != nil {
			return "", "", fmt.Errorf("load %s (%s): %w", envVar, explicit, err)
		}
		return content, explicit, nil
	}

	for _, candidate := range promptCandidates(relPath) {
		content, err := readPromptFile(candidate)
		if err == nil {
			return content, candidate, nil
		}
	}

	return fallback, "", nil
}

func promptCandidates(relPath string) []string {
	var paths []string
	if wd, err := os.Getwd(); err == nil && wd != "" {
		paths = append(paths, filepath.Join(wd, relPath))
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		exeCandidate := filepath.Join(filepath.Dir(exe), relPath)
		if len(paths) == 0 || paths[0] != exeCandidate {
			paths = append(paths, exeCandidate)
		}
	}
	return paths
}

func readPromptFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return "", errors.New("prompt file is empty")
	}
	return content, nil
}

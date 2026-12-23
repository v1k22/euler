package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// DefaultAutoCompactTokens is the default soft context size (500K tokens) that
	// triggers post-turn auto-compaction when AutoCompact is true.
	DefaultAutoCompactTokens = 500_000
	MinAutoCompactTokens     = 1_000

	DefaultViewMode      = "default"
	DefaultEnhancedSteps = 5
	MinEnhancedSteps     = 1
	MaxEnhancedSteps     = 50
	DefaultEnhancedModel = "deepseek-flash"
	DefaultThemeName     = "default"
)

// Settings holds persisted user preferences configurable via /settings and /views.
type Settings struct {
	// AutoCompact enables soft post-turn auto-compaction at AutoCompactTokens.
	// Note: Euler still enforces the >95% hard safety ceiling of the active model's
	// supported context window even when AutoCompact is false.
	AutoCompact bool `json:"auto_compact"`

	// AutoCompactTokens is the soft threshold (default 500K) used when AutoCompact is true.
	AutoCompactTokens int `json:"auto_compact_tokens"`

	// ViewMode controls how the inner chain (thinking & bash calls) is rendered in the TUI:
	// enhanced, minimalistic, default, or expanded.
	ViewMode string `json:"view_mode,omitempty"`

	// EnhancedSteps is the number of inner-chain steps (thinking/bash) batched per
	// background Enhanced summary call (default 5).
	EnhancedSteps int `json:"enhanced_steps,omitempty"`

	// EnhancedModel is the model ID used for background non-thinking Enhanced summary
	// calls (default "deepseek-flash").
	EnhancedModel string `json:"enhanced_model,omitempty"`

	// ImportSkills controls whether Euler imports skills from other harnesses
	// (.agents, Pi, Claude Code, Codex, OpenCode, Antigravity) in addition to
	// ~/.euler/skills and .euler/skills (default false: Euler paths only).
	ImportSkills bool `json:"import_skills"`

	// DefaultModel remembers the last model explicitly selected by the user via /model
	// so subsequent new sessions reuse it until changed (resumed sessions keep their
	// own saved model and do not overwrite DefaultModel).
	DefaultModel string `json:"default_model,omitempty"`

	// Theme selects the active TUI color theme name (built-in "default" / "batman",
	// or any ~/.euler/themes/<name>.json file).
	Theme string `json:"theme,omitempty"`

	// HandoffVisible controls whether Euler Ultra prints full incoming handoff
	// message bodies in peer blocks (default false: compact 1-line `⇄ peer` only).
	HandoffVisible bool `json:"handoff_visible"`
}

// Default returns Euler's default settings (auto-compact: true, 500K, view: default, enhanced: 5 steps / deepseek-flash, import-skills: false, theme: default, handoff-visible: false).
func Default() Settings {
	return Settings{
		AutoCompact:       true,
		AutoCompactTokens: DefaultAutoCompactTokens,
		ViewMode:          DefaultViewMode,
		EnhancedSteps:     DefaultEnhancedSteps,
		EnhancedModel:     DefaultEnhancedModel,
		ImportSkills:      false,
		Theme:             DefaultThemeName,
		HandoffVisible:    false,
	}
}

// NormalizeEnhancedSteps clamps a batch step count into [MinEnhancedSteps, MaxEnhancedSteps].
func NormalizeEnhancedSteps(n int) int {
	if n < MinEnhancedSteps {
		return DefaultEnhancedSteps
	}
	if n > MaxEnhancedSteps {
		return MaxEnhancedSteps
	}
	return n
}

// ParseEnhancedSteps parses a positive integer step count for Enhanced summaries.
func ParseEnhancedSteps(raw string) (int, error) {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < MinEnhancedSteps || v > MaxEnhancedSteps {
		return 0, fmt.Errorf("invalid enhanced-steps %q (use an integer between %d and %d)", raw, MinEnhancedSteps, MaxEnhancedSteps)
	}
	return v, nil
}

// NormalizeViewMode canonicalizes a TUI view mode string.
func NormalizeViewMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "enhanced":
		return "enhanced"
	case "minimalistic":
		return "minimalistic"
	case "default":
		return "default"
	case "expanded":
		return "expanded"
	default:
		return DefaultViewMode
	}
}

// Store persists Settings atomically to a JSON file.
type Store struct {
	path string
}

// DefaultPath returns $EULER_SETTINGS_FILE if set, else ~/.euler/settings.json.
func DefaultPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_SETTINGS_FILE")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "settings.json"), nil
}

// NewStore creates a settings store backed by path (or DefaultPath if empty).
func NewStore(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return nil, err
		}
	}
	return &Store{path: path}, nil
}

// Path returns the backing file path.
func (s *Store) Path() string {
	return s.path
}

// Load reads saved settings from disk, falling back to Default() if the file does not exist.
func (s *Store) Load() (Settings, error) {
	cfg := Default()
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("read settings: %w", err)
	}

	var raw struct {
		AutoCompact       *bool   `json:"auto_compact"`
		AutoCompactTokens *int    `json:"auto_compact_tokens"`
		ViewMode          *string `json:"view_mode"`
		EnhancedSteps     *int    `json:"enhanced_steps"`
		EnhancedModel     *string `json:"enhanced_model"`
		ImportSkills      *bool   `json:"import_skills"`
		DefaultModel      *string `json:"default_model"`
		Theme             *string `json:"theme"`
		HandoffVisible    *bool   `json:"handoff_visible"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return cfg, fmt.Errorf("decode settings: %w", err)
	}

	if raw.AutoCompact != nil {
		cfg.AutoCompact = *raw.AutoCompact
	}
	if raw.AutoCompactTokens != nil {
		v := *raw.AutoCompactTokens
		if v <= 0 {
			// Backward compatibility with earlier settings where 0 meant disabled.
			if raw.AutoCompact == nil {
				cfg.AutoCompact = false
			}
			cfg.AutoCompactTokens = DefaultAutoCompactTokens
		} else if v >= MinAutoCompactTokens {
			cfg.AutoCompactTokens = v
		}
	}
	if raw.ViewMode != nil && strings.TrimSpace(*raw.ViewMode) != "" {
		cfg.ViewMode = NormalizeViewMode(*raw.ViewMode)
	}
	if raw.EnhancedSteps != nil && *raw.EnhancedSteps >= MinEnhancedSteps {
		cfg.EnhancedSteps = NormalizeEnhancedSteps(*raw.EnhancedSteps)
	}
	if raw.EnhancedModel != nil && strings.TrimSpace(*raw.EnhancedModel) != "" {
		cfg.EnhancedModel = strings.TrimSpace(*raw.EnhancedModel)
	}
	if raw.ImportSkills != nil {
		cfg.ImportSkills = *raw.ImportSkills
	}
	if raw.DefaultModel != nil {
		cfg.DefaultModel = strings.TrimSpace(*raw.DefaultModel)
	}
	if raw.Theme != nil && strings.TrimSpace(*raw.Theme) != "" {
		cfg.Theme = strings.ToLower(strings.TrimSpace(*raw.Theme))
	}
	if raw.HandoffVisible != nil {
		cfg.HandoffVisible = *raw.HandoffVisible
	}
	return cfg, nil
}

// Save writes settings atomically to disk.
func (s *Store) Save(cfg Settings) error {
	if cfg.AutoCompactTokens < MinAutoCompactTokens {
		cfg.AutoCompactTokens = DefaultAutoCompactTokens
	}
	cfg.ViewMode = NormalizeViewMode(cfg.ViewMode)
	cfg.EnhancedSteps = NormalizeEnhancedSteps(cfg.EnhancedSteps)
	if strings.TrimSpace(cfg.EnhancedModel) == "" {
		cfg.EnhancedModel = DefaultEnhancedModel
	}
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)
	cfg.Theme = strings.ToLower(strings.TrimSpace(cfg.Theme))
	if cfg.Theme == "" {
		cfg.Theme = DefaultThemeName
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create settings dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".settings-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp settings file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename settings file: %w", err)
	}
	cleanup = false
	return nil
}

// FormatTokens formats a token threshold compactly (e.g., 500000 -> "500K", 1000000 -> "1M").
func FormatTokens(n int) string {
	if n <= 0 {
		return "0"
	}
	if n%1_000_000 == 0 {
		return fmt.Sprintf("%dM", n/1_000_000)
	}
	if n%1_000 == 0 {
		return fmt.Sprintf("%dK", n/1_000)
	}
	return strconv.Itoa(n)
}

// FormatTokensCompact formats arbitrary token counts for display (e.g., 12400 -> "12.4K", 1048576 -> "1.0M").
func FormatTokensCompact(n int) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n >= 1_000_000:
		v := float64(n) / 1_000_000.0
		if v >= 10 {
			return fmt.Sprintf("%.0fM", v)
		}
		return fmt.Sprintf("%.1fM", v)
	case n >= 1_000:
		v := float64(n) / 1_000.0
		if v >= 100 {
			return fmt.Sprintf("%.0fK", v)
		}
		return fmt.Sprintf("%.1fK", v)
	default:
		return strconv.Itoa(n)
	}
}

// ParseBool parses true/false (and on/off, yes/no, 1/0).
func ParseBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "on", "yes", "1":
		return true, nil
	case "false", "off", "no", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q (use true or false)", raw)
	}
}

// ParseTokens parses human-friendly token thresholds like "500K", "300k", "1M", or "250000".
func ParseTokens(raw string) (int, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, errors.New("empty token threshold")
	}

	mult := 1
	if strings.HasSuffix(s, "k") {
		mult = 1_000
		s = strings.TrimSuffix(s, "k")
	} else if strings.HasSuffix(s, "m") {
		mult = 1_000_000
		s = strings.TrimSuffix(s, "m")
	}

	val, err := strconv.Atoi(s)
	if err != nil || val <= 0 {
		return 0, fmt.Errorf("invalid token threshold %q (use 200K, 500K, 750K, etc.)", raw)
	}
	total := val * mult
	if total < MinAutoCompactTokens {
		return 0, fmt.Errorf("token threshold %q is too small (minimum %s)", raw, FormatTokens(MinAutoCompactTokens))
	}
	return total, nil
}

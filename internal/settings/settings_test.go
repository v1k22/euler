package settings

import (
	"path/filepath"
	"testing"
)

func TestStoreDefaultsSaveLoadAndParse(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Missing file yields auto-compact=true, 500K default, view_mode=default, enhanced_steps=5, enhanced_model=deepseek-flash, import_skills=false.
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if !cfg.AutoCompact || cfg.AutoCompactTokens != 500_000 || cfg.ViewMode != DefaultViewMode ||
		cfg.EnhancedSteps != DefaultEnhancedSteps || cfg.EnhancedModel != DefaultEnhancedModel || cfg.ImportSkills || cfg.HandoffVisible {
		t.Fatalf("default settings = %+v", cfg)
	}

	// Save custom values and verify all persist cleanly.
	cfg.AutoCompact = false
	cfg.AutoCompactTokens = 300_000
	cfg.ViewMode = "expanded"
	cfg.EnhancedSteps = 3
	cfg.EnhancedModel = "deepseek-v4-pro"
	cfg.ImportSkills = true
	cfg.HandoffVisible = true
	cfg.DefaultModel = "opencode-go/claude-haiku-5-5"
	cfg.Theme = "batman"
	if err := store.Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	reloaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reloaded.AutoCompact || reloaded.AutoCompactTokens != 300_000 || reloaded.ViewMode != "expanded" ||
		reloaded.EnhancedSteps != 3 || reloaded.EnhancedModel != "deepseek-v4-pro" || !reloaded.ImportSkills || !reloaded.HandoffVisible ||
		reloaded.DefaultModel != "opencode-go/claude-haiku-5-5" || reloaded.Theme != "batman" {
		t.Fatalf("reloaded = %+v", reloaded)
	}

	if v, err := ParseEnhancedSteps("7"); err != nil || v != 7 {
		t.Errorf("ParseEnhancedSteps(7) = (%d, %v), want (7, nil)", v, err)
	}
	if _, err := ParseEnhancedSteps("0"); err == nil {
		t.Error("expected error for ParseEnhancedSteps(0)")
	}

	// NormalizeViewMode handles case, whitespace, and unknown fallbacks.
	if got := NormalizeViewMode("Enhanced"); got != "enhanced" {
		t.Errorf("NormalizeViewMode(Enhanced) = %q, want enhanced", got)
	}
	if got := NormalizeViewMode("  MINIMALISTIC "); got != "minimalistic" {
		t.Errorf("NormalizeViewMode(MINIMALISTIC) = %q, want minimalistic", got)
	}
	if got := NormalizeViewMode("unknown"); got != DefaultViewMode {
		t.Errorf("NormalizeViewMode(unknown) = %q, want %q", got, DefaultViewMode)
	}

	// Parse helpers.
	if b, err := ParseBool("false"); err != nil || b {
		t.Errorf("ParseBool(false) = (%v, %v)", b, err)
	}
	if b, err := ParseBool("true"); err != nil || !b {
		t.Errorf("ParseBool(true) = (%v, %v)", b, err)
	}

	cases := map[string]int{
		"500K":   500_000,
		"300k":   300_000,
		"1M":     1_000_000,
		"250000": 250_000,
	}
	for in, want := range cases {
		got, err := ParseTokens(in)
		if err != nil || got != want {
			t.Errorf("ParseTokens(%q) = (%d, %v), want (%d, nil)", in, got, err, want)
		}
	}
	if FormatTokens(500_000) != "500K" || FormatTokens(1_000_000) != "1M" {
		t.Errorf("unexpected FormatTokens outputs")
	}
	if FormatTokensCompact(1_048_576) != "1.0M" || FormatTokensCompact(12_400) != "12.4K" {
		t.Errorf("unexpected FormatTokensCompact outputs: %q %q", FormatTokensCompact(1_048_576), FormatTokensCompact(12_400))
	}
}

func TestDefaultPathUsesDotEuler(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EULER_SETTINGS_FILE", "")

	got, err := DefaultPath()
	if err != nil {
		t.Fatalf("DefaultPath: %v", err)
	}
	want := filepath.Join(home, ".euler", "settings.json")
	if got != want {
		t.Fatalf("DefaultPath() = %q, want %q", got, want)
	}
}

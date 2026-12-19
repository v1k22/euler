package theme

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestColorSpecJSONFixedAndAdaptive(t *testing.T) {
	var fixed ColorSpec
	if err := json.Unmarshal([]byte(`"#FACC15"`), &fixed); err != nil {
		t.Fatalf("unmarshal fixed: %v", err)
	}
	if fixed.Light != "#FACC15" || fixed.Dark != "#FACC15" {
		t.Fatalf("fixed = %+v", fixed)
	}
	raw, err := json.Marshal(fixed)
	if err != nil || string(raw) != `"#FACC15"` {
		t.Fatalf("marshal fixed = %q, err=%v", string(raw), err)
	}

	var adapt ColorSpec
	if err := json.Unmarshal([]byte(`{"light":"#1D4ED8","dark":"#60A5FA"}`), &adapt); err != nil {
		t.Fatalf("unmarshal adaptive: %v", err)
	}
	if adapt.Light != "#1D4ED8" || adapt.Dark != "#60A5FA" {
		t.Fatalf("adapt = %+v", adapt)
	}
	if adapt.ResolveHex("auto", true) != "#60A5FA" || adapt.ResolveHex("auto", false) != "#1D4ED8" {
		t.Fatalf("unexpected ResolveHex auto results")
	}
	if adapt.ResolveHex("dark", false) != "#60A5FA" || adapt.ResolveHex("light", true) != "#1D4ED8" {
		t.Fatalf("unexpected ResolveHex forced mode results")
	}
}

func TestEnsureBuiltinFilesListAndCustomOverride(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "themes")
	if err := EnsureBuiltinFiles(dir); err != nil {
		t.Fatalf("EnsureBuiltinFiles: %v", err)
	}

	// Built-in theme JSON files should be materialized for easy user editing.
	for _, bt := range Builtins() {
		name := bt.Name + ".json"
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected %s to exist: %v", name, err)
		}
	}

	// Partial custom theme inherits missing fields from DefaultTheme.
	customJSON := `{"description":"My custom noir","mode":"dark","accent":"#FFD700"}`
	if err := os.WriteFile(filepath.Join(dir, "gotham-custom.json"), []byte(customJSON), 0o600); err != nil {
		t.Fatalf("write custom theme: %v", err)
	}

	// Editing batman.json must NOT be clobbered by EnsureBuiltinFiles and must override built-in batman.
	editedBatman := `{"description":"Tweaked Batman","mode":"dark","accent":"#FFF000"}`
	if err := os.WriteFile(filepath.Join(dir, "batman.json"), []byte(editedBatman), 0o600); err != nil {
		t.Fatalf("write edited batman: %v", err)
	}
	if err := EnsureBuiltinFiles(dir); err != nil {
		t.Fatalf("second EnsureBuiltinFiles: %v", err)
	}

	loadedBatman, err := Load(dir, "batman")
	if err != nil {
		t.Fatalf("Load batman: %v", err)
	}
	if loadedBatman.Accent.Dark != "#FFF000" {
		t.Fatalf("expected user-edited batman.json accent #FFF000, got %+v", loadedBatman.Accent)
	}

	loadedCustom, err := Load(dir, "gotham-custom")
	if err != nil {
		t.Fatalf("Load gotham-custom: %v", err)
	}
	if loadedCustom.Accent.Dark != "#FFD700" || loadedCustom.Answer.IsEmpty() || len(loadedCustom.Wordmark) != 5 {
		t.Fatalf("expected custom theme merged with default fallback, got %+v", loadedCustom)
	}

	loadedIronMan, err := Load(dir, "iron-man")
	if err != nil {
		t.Fatalf("Load iron-man: %v", err)
	}
	if loadedIronMan.Accent.Dark != "#F4A9A9" || loadedIronMan.AnswerHeader.Dark != "#FACC15" || loadedIronMan.EnhancedStar != loadedIronMan.AnswerHeader {
		t.Fatalf("unexpected iron-man highlights: accent=%+v header=%+v star=%+v", loadedIronMan.Accent, loadedIronMan.AnswerHeader, loadedIronMan.EnhancedStar)
	}
	for _, bt := range Builtins() {
		if bt.EnhancedStar != bt.AnswerHeader {
			t.Fatalf("builtin theme %q: EnhancedStar (%+v) != AnswerHeader (%+v)", bt.Name, bt.EnhancedStar, bt.AnswerHeader)
		}
	}

	list := List(dir)
	wantOrder := []string{
		"default", "plain", "batman", "iron-man", "spider-man", "hulk", "black-panther",
		"superman", "captain-america", "wonder-woman", "gotham-custom",
	}
	if len(list) != len(wantOrder) {
		t.Fatalf("got %d themes, want %d: %+v", len(list), len(wantOrder), list)
	}
	for i, want := range wantOrder {
		if list[i].Name != want {
			t.Fatalf("theme[%d] = %q, want %q", i, list[i].Name, want)
		}
	}
	// Verify plain theme is single-color monochrome (black on light, white on dark).
	plain, err := Load(dir, "plain")
	if err != nil {
		t.Fatalf("Load plain: %v", err)
	}
	if !plain.IsMonochrome() || plain.Mode != "auto" || plain.Answer.Light != "#000000" || plain.Answer.Dark != "#FFFFFF" {
		t.Fatalf("unexpected plain theme: %+v", plain)
	}
	if DefaultTheme().IsMonochrome() || BatmanTheme().IsMonochrome() {
		t.Fatal("expected default and batman themes not to report IsMonochrome")
	}
	// Verify light-mode superhero themes declare mode="light".
	for _, name := range []string{"superman", "captain-america", "wonder-woman"} {
		lt, err := Load(dir, name)
		if err != nil || lt.Mode != "light" {
			t.Fatalf("expected %s to load with mode=light, got mode=%q err=%v", name, lt.Mode, err)
		}
	}
}

func TestDefaultDirUsesDotEuler(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("EULER_THEMES_DIR", "")
	got, err := DefaultDir()
	if err != nil {
		t.Fatalf("DefaultDir: %v", err)
	}
	want := filepath.Join(home, ".euler", "themes")
	if got != want {
		t.Fatalf("DefaultDir() = %q, want %q", got, want)
	}
}

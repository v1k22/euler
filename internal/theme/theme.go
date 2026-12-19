package theme

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

const (
	DefaultName = "default"
	BatmanName  = "batman"
	IronManName = "iron-man"
)

// ColorSpec represents either a single fixed hex/ANSI color string ("#FACC15")
// or a light/dark adaptive pair ({"light": "#1D4ED8", "dark": "#60A5FA"}).
type ColorSpec struct {
	Light string `json:"light,omitempty"`
	Dark  string `json:"dark,omitempty"`
}

// Fixed creates a ColorSpec using the same color on both light and dark terminals.
func Fixed(hex string) ColorSpec {
	return ColorSpec{Light: hex, Dark: hex}
}

// Adaptive creates a ColorSpec with distinct colors for light and dark terminals.
func Adaptive(light, dark string) ColorSpec {
	return ColorSpec{Light: light, Dark: dark}
}

// IsEmpty reports whether neither Light nor Dark color is set.
func (c ColorSpec) IsEmpty() bool {
	return strings.TrimSpace(c.Light) == "" && strings.TrimSpace(c.Dark) == ""
}

// TerminalColor returns a lipgloss.TerminalColor honoring mode ("auto", "dark", "light").
func (c ColorSpec) TerminalColor(mode string) lipgloss.TerminalColor {
	light := strings.TrimSpace(c.Light)
	dark := strings.TrimSpace(c.Dark)
	if light == "" {
		light = dark
	}
	if dark == "" {
		dark = light
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "dark":
		return lipgloss.Color(dark)
	case "light":
		return lipgloss.Color(light)
	default:
		if light == dark {
			return lipgloss.Color(dark)
		}
		return lipgloss.AdaptiveColor{Light: light, Dark: dark}
	}
}

// ResolveHex returns the concrete color string for the given terminal dark-background state.
func (c ColorSpec) ResolveHex(mode string, terminalDark bool) string {
	light := strings.TrimSpace(c.Light)
	dark := strings.TrimSpace(c.Dark)
	if light == "" {
		light = dark
	}
	if dark == "" {
		dark = light
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "dark":
		return dark
	case "light":
		return light
	default:
		if terminalDark {
			return dark
		}
		return light
	}
}

// UnmarshalJSON accepts either a plain string ("#FACC15") or {"light": "...", "dark": "..."}.
func (c *ColorSpec) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*c = ColorSpec{}
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var single string
		if err := json.Unmarshal(data, &single); err != nil {
			return err
		}
		single = strings.TrimSpace(single)
		*c = Fixed(single)
		return nil
	}
	var pair struct {
		Light string `json:"light"`
		Dark  string `json:"dark"`
	}
	if err := json.Unmarshal(data, &pair); err != nil {
		return err
	}
	c.Light = strings.TrimSpace(pair.Light)
	c.Dark = strings.TrimSpace(pair.Dark)
	if c.Light == "" {
		c.Light = c.Dark
	}
	if c.Dark == "" {
		c.Dark = c.Light
	}
	return nil
}

// MarshalJSON writes a single string when Light == Dark, or {"light": ..., "dark": ...} when adaptive.
func (c ColorSpec) MarshalJSON() ([]byte, error) {
	light := strings.TrimSpace(c.Light)
	dark := strings.TrimSpace(c.Dark)
	if light == "" && dark == "" {
		return json.Marshal("")
	}
	if light == dark || light == "" || dark == "" {
		v := dark
		if v == "" {
			v = light
		}
		return json.Marshal(v)
	}
	return json.Marshal(struct {
		Light string `json:"light"`
		Dark  string `json:"dark"`
	}{Light: light, Dark: dark})
}

// Theme defines all semantic colors used across Euler's TUI and Markdown renderer.
// Custom JSON files in ~/.euler/themes/<name>.json may omit any field to inherit
// from the built-in default theme.
type Theme struct {
	Name         string      `json:"name"`
	Description  string      `json:"description,omitempty"`
	Mode         string      `json:"mode,omitempty"` // "auto" (default), "dark", or "light"
	User         ColorSpec   `json:"user"`
	Accent       ColorSpec   `json:"accent"`
	BarActive    ColorSpec   `json:"bar_active"`
	BarInactive  ColorSpec   `json:"bar_inactive"`
	Muted        ColorSpec   `json:"muted"`
	Subtle       ColorSpec   `json:"subtle"`
	Tool         ColorSpec   `json:"tool"`
	Success      ColorSpec   `json:"success"`
	AnswerHeader ColorSpec   `json:"answer_header"`
	Error        ColorSpec   `json:"error"`
	Answer       ColorSpec   `json:"answer"`
	EnhancedStar ColorSpec   `json:"enhanced_star"`
	InlineCode   ColorSpec   `json:"inline_code"`
	Heading      ColorSpec   `json:"heading,omitempty"`
	Wordmark     []ColorSpec `json:"wordmark,omitempty"`
}

// Info describes a discoverable theme for the /settings -> themes list.
type Info struct {
	Name        string
	Description string
	Source      string // "built-in" or file path under ~/.euler/themes
	Theme       Theme
}

// NormalizeMode canonicalizes theme mode to "auto", "dark", or "light".
func NormalizeMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "dark":
		return "dark"
	case "light":
		return "light"
	default:
		return "auto"
	}
}

// NormalizeName canonicalizes a theme name (defaults to "default").
func NormalizeName(raw string) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	name = strings.TrimSuffix(name, ".json")
	if name == "" {
		return DefaultName
	}
	return name
}

// DefaultDir returns $EULER_THEMES_DIR if set, else ~/.euler/themes.
func DefaultDir() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_THEMES_DIR")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "themes"), nil
}

// DefaultTheme returns Euler's built-in light/dark auto-adaptive palette.
func DefaultTheme() Theme {
	return Theme{
		Name:         DefaultName,
		Description:  "Auto light/dark adaptive blue & emerald palette",
		Mode:         "auto",
		User:         Adaptive("#1D4ED8", "#60A5FA"),
		Accent:       Adaptive("#1D4ED8", "#60A5FA"),
		BarActive:    Adaptive("#2563EB", "#3B82F6"),
		BarInactive:  Adaptive("#9CA3AF", "#4B5563"),
		Muted:        Adaptive("#6B7280", "#9CA3AF"),
		Subtle:       Adaptive("#9CA3AF", "#6B7280"),
		Tool:         Adaptive("#B45309", "#FBBF24"),
		Success:      Adaptive("#047857", "#34D399"),
		AnswerHeader: Adaptive("#047857", "#34D399"),
		Error:        Adaptive("#B91C1C", "#F87171"),
		Answer:       Adaptive("#111827", "#F3F4F6"),
		EnhancedStar: Adaptive("#6D28D9", "#A78BFA"),
		InlineCode:   Adaptive("#1D4ED8", "#60A5FA"),
		Wordmark: []ColorSpec{
			Adaptive("#2563EB", "#93C5FD"),
			Adaptive("#2563EB", "#60A5FA"),
			Adaptive("#1D4ED8", "#60A5FA"),
			Adaptive("#1D4ED8", "#3B82F6"),
			Adaptive("#1E40AF", "#3B82F6"),
		},
	}
}

// BatmanTheme returns a Gotham-noir palette tailored for dark/black terminals:
// crisp shades of white, silver, and charcoal gray with Bat-signal yellow highlights.
func BatmanTheme() Theme {
	return Theme{
		Name:         BatmanName,
		Description:  "Gotham noir shades of white & gray with Bat-signal yellow highlights",
		Mode:         "dark",
		User:         Fixed("#F9FAFB"),
		Accent:       Fixed("#FACC15"),
		BarActive:    Fixed("#52525B"),
		BarInactive:  Fixed("#27272A"),
		Muted:        Fixed("#A1A1AA"),
		Subtle:       Fixed("#71717A"),
		Tool:         Fixed("#EAB308"),
		Success:      Fixed("#FACC15"),
		AnswerHeader: Fixed("#FACC15"),
		Error:        Fixed("#EF4444"),
		Answer:       Fixed("#D4D4D8"),
		EnhancedStar: Fixed("#FACC15"),
		InlineCode:   Fixed("#FDE047"),
		Heading:      Fixed("#FFFFFF"),
		Wordmark: []ColorSpec{
			Fixed("#F9FAFB"),
			Fixed("#E4E4E7"),
			Fixed("#D4D4D8"),
			Fixed("#A1A1AA"),
			Fixed("#71717A"),
		},
	}
}

// IronManTheme returns a Stark armor-inspired dark palette: crisp white & gray
// common text paired with gold yellow and soft crimson (#F4A9A9) highlights.
func IronManTheme() Theme {
	return Theme{
		Name:         IronManName,
		Description:  "White & gray dark palette with gold yellow and #F4A9A9 highlights",
		Mode:         "dark",
		User:         Fixed("#F9FAFB"),
		Accent:       Fixed("#F4A9A9"),
		BarActive:    Fixed("#52525B"),
		BarInactive:  Fixed("#27272A"),
		Muted:        Fixed("#A1A1AA"),
		Subtle:       Fixed("#71717A"),
		Tool:         Fixed("#FACC15"),
		Success:      Fixed("#FACC15"),
		AnswerHeader: Fixed("#F4A9A9"),
		Error:        Fixed("#EF4444"),
		Answer:       Fixed("#D4D4D8"),
		EnhancedStar: Fixed("#FACC15"),
		InlineCode:   Fixed("#F4A9A9"),
		Heading:      Fixed("#FFFFFF"),
		Wordmark: []ColorSpec{
			Fixed("#F4A9A9"),
			Fixed("#FACC15"),
			Fixed("#F9FAFB"),
			Fixed("#D4D4D8"),
			Fixed("#9CA3AF"),
		},
	}
}

// Builtins returns all built-in themes in preferred display order.
func Builtins() []Theme {
	return []Theme{
		DefaultTheme(),
		BatmanTheme(),
		IronManTheme(),
	}
}

// MergeWithDefault fills any empty color fields in t from base (DefaultTheme).
func MergeWithDefault(t Theme) Theme {
	base := DefaultTheme()
	t.Name = NormalizeName(t.Name)
	t.Mode = NormalizeMode(t.Mode)
	if t.User.IsEmpty() {
		t.User = base.User
	}
	if t.Accent.IsEmpty() {
		t.Accent = base.Accent
	}
	if t.BarActive.IsEmpty() {
		t.BarActive = base.BarActive
	}
	if t.BarInactive.IsEmpty() {
		t.BarInactive = base.BarInactive
	}
	if t.Muted.IsEmpty() {
		t.Muted = base.Muted
	}
	if t.Subtle.IsEmpty() {
		t.Subtle = base.Subtle
	}
	if t.Tool.IsEmpty() {
		t.Tool = base.Tool
	}
	if t.Success.IsEmpty() {
		t.Success = base.Success
	}
	if t.AnswerHeader.IsEmpty() {
		t.AnswerHeader = t.Success
	}
	if t.Error.IsEmpty() {
		t.Error = base.Error
	}
	if t.Answer.IsEmpty() {
		t.Answer = base.Answer
	}
	if t.EnhancedStar.IsEmpty() {
		t.EnhancedStar = base.EnhancedStar
	}
	if t.InlineCode.IsEmpty() {
		t.InlineCode = base.InlineCode
	}
	if len(t.Wordmark) == 0 {
		t.Wordmark = append([]ColorSpec(nil), base.Wordmark...)
	}
	return t
}

// EnsureBuiltinFiles writes editable JSON copies of built-in themes into dir
// (e.g. ~/.euler/themes/default.json and ~/.euler/themes/batman.json) when those
// files do not already exist. Existing user-edited files are never overwritten.
func EnsureBuiltinFiles(dir string) error {
	if strings.TrimSpace(dir) == "" {
		var err error
		dir, err = DefaultDir()
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create themes dir: %w", err)
	}
	for _, bt := range Builtins() {
		target := filepath.Join(dir, bt.Name+".json")
		if _, err := os.Stat(target); err == nil {
			continue // Never clobber user edits.
		}
		data, err := json.MarshalIndent(bt, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal builtin theme %s: %w", bt.Name, err)
		}
		data = append(data, '\n')
		if err := os.WriteFile(target, data, 0o600); err != nil {
			return fmt.Errorf("write builtin theme %s: %w", bt.Name, err)
		}
	}
	return nil
}

// LoadFile reads and parses a single theme JSON file, merging missing tokens with DefaultTheme.
func LoadFile(path string) (Theme, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Theme{}, err
	}
	var t Theme
	if err := json.Unmarshal(data, &t); err != nil {
		return Theme{}, fmt.Errorf("decode theme %s: %w", filepath.Base(path), err)
	}
	if strings.TrimSpace(t.Name) == "" {
		t.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return MergeWithDefault(t), nil
}

// List discovers all available themes: built-ins merged with any *.json files in dir.
// If a JSON file in dir has the same name as a built-in (e.g. batman.json), the file
// version overrides the built-in so user edits take effect immediately.
func List(dir string) []Info {
	byName := make(map[string]Info)
	var builtinOrder []string
	for _, bt := range Builtins() {
		byName[bt.Name] = Info{
			Name:        bt.Name,
			Description: bt.Description,
			Source:      "built-in",
			Theme:       bt,
		}
		builtinOrder = append(builtinOrder, bt.Name)
	}

	if strings.TrimSpace(dir) != "" {
		entries, err := os.ReadDir(dir)
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
					continue
				}
				fullPath := filepath.Join(dir, entry.Name())
				loaded, err := LoadFile(fullPath)
				if err != nil {
					continue
				}
				key := NormalizeName(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
				loaded.Name = key
				desc := strings.TrimSpace(loaded.Description)
				if desc == "" {
					if prev, ok := byName[key]; ok && prev.Description != "" {
						desc = prev.Description
					} else {
						desc = "Custom theme"
					}
				}
				byName[key] = Info{
					Name:        key,
					Description: desc,
					Source:      fullPath,
					Theme:       loaded,
				}
			}
		}
	}

	out := make([]Info, 0, len(byName))
	seen := make(map[string]bool, len(byName))
	for _, name := range builtinOrder {
		if info, ok := byName[name]; ok {
			out = append(out, info)
			seen[name] = true
		}
	}
	var customNames []string
	for name := range byName {
		if !seen[name] {
			customNames = append(customNames, name)
		}
	}
	sort.Strings(customNames)
	for _, name := range customNames {
		out = append(out, byName[name])
	}
	return out
}

// Load resolves a theme by name from dir (falling back to built-in themes).
func Load(dir, name string) (Theme, error) {
	norm := NormalizeName(name)
	if strings.TrimSpace(dir) != "" {
		path := filepath.Join(dir, norm+".json")
		if loaded, err := LoadFile(path); err == nil {
			loaded.Name = norm
			return loaded, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return DefaultTheme(), err
		}
	}
	for _, bt := range Builtins() {
		if bt.Name == norm {
			return bt, nil
		}
	}
	return DefaultTheme(), fmt.Errorf("unknown theme %q (check ~/.euler/themes/)", name)
}

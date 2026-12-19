package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ModelCatalog holds the locally cached model catalog persisted at ~/.euler/models.json.
type ModelCatalog struct {
	UpdatedAt time.Time   `json:"updated_at"`
	Models    []ModelInfo `json:"models"`
}

// DefaultCatalogPath returns $EULER_MODELS_FILE if set, else ~/.euler/models.json.
func DefaultCatalogPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_MODELS_FILE")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "models.json"), nil
}

// LoadCatalog reads the cached model catalog from path.
func LoadCatalog(path string) (ModelCatalog, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultCatalogPath()
		if err != nil {
			return ModelCatalog{}, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ModelCatalog{}, err
	}
	var cat ModelCatalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return ModelCatalog{}, fmt.Errorf("decode model catalog: %w", err)
	}
	return cat, nil
}

// SaveCatalog atomically writes models to path (0600 permissions inside 0700 dir).
func SaveCatalog(path string, models []ModelInfo) error {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultCatalogPath()
		if err != nil {
			return err
		}
	}
	sorted := SortModelsForDisplay(models)
	cat := ModelCatalog{
		UpdatedAt: time.Now().UTC(),
		Models:    sorted,
	}
	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal model catalog: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create catalog dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".models-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp catalog file: %w", err)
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
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename catalog file: %w", err)
	}
	cleanup = false
	return nil
}

// SortModelsForDisplay returns a copy of models sorted alphabetically by (provider, model).
func SortModelsForDisplay(models []ModelInfo) []ModelInfo {
	out := append([]ModelInfo(nil), models...)
	sort.Slice(out, func(i, j int) bool {
		pi, mi := modelProviderAndSlug(out[i])
		pj, mj := modelProviderAndSlug(out[j])
		if pi != pj {
			return pi < pj
		}
		return mi < mj
	})
	return out
}

func modelProviderAndSlug(m ModelInfo) (string, string) {
	prov, slug := SplitModelRef(m.ID)
	if strings.TrimSpace(m.Provider) != "" {
		prov = strings.ToLower(strings.TrimSpace(m.Provider))
	}
	return prov, slug
}

// formatTokenLimit matches Pi's --list-models compact context/max-out column formatting
// (e.g., 1048576 -> "1M", 1050000 -> "1.1M", 393216 -> "384K", 272000 -> "272K", 0 -> "-").
func formatTokenLimit(n int) string {
	if n <= 0 {
		return "-"
	}
	// Exact binary multiples commonly advertised by DeepSeek / Gemini (e.g., 1048576=1M, 393216=384K).
	if n%(1024*1024) == 0 {
		return fmt.Sprintf("%dM", n/(1024*1024))
	}
	if n >= 1_000_000 {
		m := float64(n) / 1_000_000.0
		if math.Abs(m-math.Round(m)) < 0.05 {
			return fmt.Sprintf("%.0fM", math.Round(m))
		}
		return fmt.Sprintf("%.1fM", m)
	}
	if n%1024 == 0 && n%1000 != 0 {
		return fmt.Sprintf("%dK", n/1024)
	}
	if n >= 1000 {
		k := float64(n) / 1000.0
		if math.Abs(k-math.Round(k)) < 0.05 {
			return fmt.Sprintf("%.0fK", math.Round(k))
		}
		return fmt.Sprintf("%.1fK", k)
	}
	return fmt.Sprintf("%d", n)
}

func boolYesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// FormatCatalogTable renders models in Pi's exact --list-models 6-column table format:
//
//	provider   model   context  max-out  thinking  images
//
// An optional case-insensitive substring filter matches against provider, model slug, or full ID.
func FormatCatalogTable(models []ModelInfo, filter string) string {
	sorted := SortModelsForDisplay(models)
	q := strings.ToLower(strings.TrimSpace(filter))

	type row struct {
		provider string
		model    string
		context  string
		maxOut   string
		thinking string
		images   string
	}

	var rows []row
	for _, m := range sorted {
		prov, slug := modelProviderAndSlug(m)
		if q != "" {
			if !strings.Contains(strings.ToLower(prov), q) &&
				!strings.Contains(strings.ToLower(slug), q) &&
				!strings.Contains(strings.ToLower(m.ID), q) &&
				!strings.Contains(strings.ToLower(m.Name), q) {
				continue
			}
		}
		thinking := m.SupportsThinking || (m.Effort != nil && len(m.Effort.SupportedLevels) > 0)
		rows = append(rows, row{
			provider: prov,
			model:    slug,
			context:  formatTokenLimit(m.ContextWindow),
			maxOut:   formatTokenLimit(m.MaxOutputTokens),
			thinking: boolYesNo(thinking),
			images:   boolYesNo(m.SupportsImages),
		})
	}

	if len(rows) == 0 {
		if q != "" {
			return fmt.Sprintf("No models matching %q.\n", filter)
		}
		return "No models available. Run `/login` or `euler update --models`.\n"
	}

	headers := [6]string{"provider", "model", "context", "max-out", "thinking", "images"}
	widths := [6]int{len(headers[0]), len(headers[1]), len(headers[2]), len(headers[3]), len(headers[4]), len(headers[5])}
	for _, r := range rows {
		vals := [6]string{r.provider, r.model, r.context, r.maxOut, r.thinking, r.images}
		for i, v := range vals {
			if len(v) > widths[i] {
				widths[i] = len(v)
			}
		}
	}

	var sb strings.Builder
	writeRow := func(vals [6]string) {
		for i, v := range vals {
			sb.WriteString(v)
			if i < len(vals)-1 {
				sb.WriteString(strings.Repeat(" ", widths[i]-len(v)+2))
			}
		}
		sb.WriteByte('\n')
	}
	writeRow(headers)
	for _, r := range rows {
		writeRow([6]string{r.provider, r.model, r.context, r.maxOut, r.thinking, r.images})
	}
	return sb.String()
}

// IsCatalogNotFound reports whether err indicates ~/.euler/models.json does not exist yet.
func IsCatalogNotFound(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}

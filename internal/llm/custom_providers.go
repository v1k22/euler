package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// CustomProvidersFile is the user-owned ~/.euler/providers.json schema.
// It is intentionally compatible with Pi's ~/.pi/agent/models.json `providers` block
// so local vLLM / Ollama / llama.cpp / LM Studio definitions can be dropped in as-is.
type CustomProvidersFile struct {
	Providers map[string]CustomProviderSpec `json:"providers"`
}

// CustomProviderSpec describes one custom or local model provider.
type CustomProviderSpec struct {
	Name    string            `json:"name,omitempty"`
	BaseURL string            `json:"baseUrl"`
	API     string            `json:"api,omitempty"`
	APIKey  string            `json:"apiKey,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Compat  *CustomCompatSpec `json:"compat,omitempty"`
	Models  []CustomModelSpec `json:"models,omitempty"`
}

// CustomCompatSpec holds OpenAI-compatible wire compatibility flags (matching Pi's compat object).
type CustomCompatSpec struct {
	SupportsDeveloperRole   *bool  `json:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool  `json:"supportsReasoningEffort,omitempty"`
	MaxTokensField          string `json:"maxTokensField,omitempty"`
}

// CustomModelSpec describes a single model declared inline under a custom provider.
type CustomModelSpec struct {
	ID                            string                    `json:"id"`
	Name                          string                    `json:"name,omitempty"`
	API                           string                    `json:"api,omitempty"`
	BaseURL                       string                    `json:"baseUrl,omitempty"`
	Reasoning                     *bool                     `json:"reasoning,omitempty"`
	ThinkingLevelMap              map[string]string         `json:"thinkingLevelMap,omitempty"`
	SamplingParamsByThinkingLevel map[string]map[string]any `json:"samplingParamsByThinkingLevel,omitempty"`
	Input                         []string                  `json:"input,omitempty"`
	ContextWindow                 int                       `json:"contextWindow,omitempty"`
	MaxTokens                     int                       `json:"maxTokens,omitempty"`
	Cost                          *CustomModelCostSpec      `json:"cost,omitempty"`
	Compat                        *CustomCompatSpec         `json:"compat,omitempty"`
}

// CustomModelCostSpec accepts both camelCase (Pi) and snake_case cost keys.
type CustomModelCostSpec struct {
	Input           float64 `json:"input"`
	Output          float64 `json:"output"`
	CacheRead       float64 `json:"cacheRead"`
	CacheWrite      float64 `json:"cacheWrite"`
	CacheReadSnake  float64 `json:"cache_read"`
	CacheWriteSnake float64 `json:"cache_write"`
}

func (c *CustomModelCostSpec) toModelCost() *ModelCost {
	if c == nil {
		return nil
	}
	cr := c.CacheRead
	if cr == 0 && c.CacheReadSnake != 0 {
		cr = c.CacheReadSnake
	}
	cw := c.CacheWrite
	if cw == 0 && c.CacheWriteSnake != 0 {
		cw = c.CacheWriteSnake
	}
	return &ModelCost{
		Input:      c.Input,
		Output:     c.Output,
		CacheRead:  cr,
		CacheWrite: cw,
	}
}

// ModelWireOptions stores per-model wire request customizations (from ~/.euler/providers.json).
type ModelWireOptions struct {
	SupportsReasoningEffort *bool
	ThinkingLevelMap        map[string]string
	ExtraBodyByEffort       map[string]map[string]any
}

// CustomProvidersRegistration summarizes custom providers registered onto a Client.
type CustomProvidersRegistration struct {
	ProviderIDs       []string
	ExplicitProviders map[string]bool
	ExplicitModels    []ModelInfo
}

// DefaultProvidersPath returns $EULER_PROVIDERS_FILE if set, else ~/.euler/providers.json.
func DefaultProvidersPath() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("EULER_PROVIDERS_FILE")); custom != "" {
		return custom, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".euler", "providers.json"), nil
}

// LoadCustomProviders reads ~/.euler/providers.json. If the file does not exist,
// it returns an empty CustomProvidersFile and nil error.
func LoadCustomProviders(path string) (CustomProvidersFile, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultProvidersPath()
		if err != nil {
			return CustomProvidersFile{}, err
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CustomProvidersFile{}, nil
		}
		return CustomProvidersFile{}, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return CustomProvidersFile{}, nil
	}
	var cfg CustomProvidersFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return CustomProvidersFile{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

// NormalizeWireAPI maps Pi / user-friendly API protocol aliases to Euler's canonical wire API names.
func NormalizeWireAPI(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "openai-completions", "chat-completions", "openai", "openai-chat":
		return APIChatCompletions
	case "openai-responses", "responses":
		return APIOpenAIResponses
	case "anthropic-messages", "anthropic", "messages":
		return APIAnthropicMessages
	case "google-generative-ai", "google", "gemini", "generate-content":
		return APIGoogleGemini
	default:
		return APIChatCompletions
	}
}

// resolveCustomAPIKey expands $ENV_VAR or ${ENV_VAR} references while preserving
// literal values (such as "not-required" or direct API tokens).
func resolveCustomAPIKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && len(s) > 3 {
		return strings.TrimSpace(os.Getenv(strings.TrimSpace(s[2 : len(s)-1])))
	}
	if strings.HasPrefix(s, "$") && len(s) > 1 && !strings.ContainsAny(s[1:], " \t/") {
		return strings.TrimSpace(os.Getenv(s[1:]))
	}
	return s
}

// RegisterCustomProviders registers all custom providers from cfg onto Client,
// seeding their routes, pricing, and wire request options.
func (c *Client) RegisterCustomProviders(cfg CustomProvidersFile) CustomProvidersRegistration {
	reg := CustomProvidersRegistration{
		ExplicitProviders: make(map[string]bool),
	}
	if len(cfg.Providers) == 0 {
		return reg
	}

	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, rawID := range ids {
		spec := cfg.Providers[rawID]
		pid := strings.ToLower(strings.TrimSpace(rawID))
		baseURL := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
		if pid == "" || baseURL == "" {
			continue
		}

		defaultAPI := NormalizeWireAPI(spec.API)
		displayName := strings.TrimSpace(spec.Name)
		if displayName == "" {
			displayName = rawID
		}
		apiKey := resolveCustomAPIKey(spec.APIKey)

		var explicit []ModelInfo
		if len(spec.Models) > 0 {
			reg.ExplicitProviders[pid] = true
			for _, ms := range spec.Models {
				wireID := strings.TrimSpace(ms.ID)
				if wireID == "" {
					continue
				}
				modelRef := FormatModelRef(pid, wireID)
				modelAPI := defaultAPI
				if strings.TrimSpace(ms.API) != "" {
					modelAPI = NormalizeWireAPI(ms.API)
				}
				modelBase := baseURL
				if strings.TrimSpace(ms.BaseURL) != "" {
					modelBase = strings.TrimRight(strings.TrimSpace(ms.BaseURL), "/")
				}
				name := strings.TrimSpace(ms.Name)
				if name == "" {
					name = wireID
				}

				supportsThinking := false
				if ms.Reasoning != nil {
					supportsThinking = *ms.Reasoning
				} else if len(ms.ThinkingLevelMap) > 0 || len(ms.SamplingParamsByThinkingLevel) > 0 {
					supportsThinking = true
				}

				var effortCfg *ModelEffortCfg
				if supportsThinking {
					levels := extractEffortLevels(ms.ThinkingLevelMap)
					if len(levels) == 0 {
						levels = []string{"low", "medium", "high", "xhigh", "max"}
					}
					effortCfg = &ModelEffortCfg{
						SupportedLevels: levels,
						DefaultLevel:    "high",
					}
				}

				supportsImages := false
				for _, inp := range ms.Input {
					if strings.Contains(strings.ToLower(inp), "image") {
						supportsImages = true
						break
					}
				}

				cost := ms.Cost.toModelCost()
				if cost == nil {
					cost = &ModelCost{}
				}

				explicit = append(explicit, ModelInfo{
					ID:               modelRef,
					Provider:         pid,
					API:              modelAPI,
					BaseURL:          modelBase,
					Name:             name,
					ContextWindow:    ms.ContextWindow,
					MaxOutputTokens:  ms.MaxTokens,
					SupportsThinking: supportsThinking,
					SupportsImages:   supportsImages,
					Effort:           effortCfg,
					Cost:             cost,
				})

				// Record per-model wire customizations (compat, thinkingLevelMap, samplingParamsByThinkingLevel).
				opts := buildModelWireOptions(spec.Compat, ms)
				c.SetModelWireOptions(modelRef, opts)
			}
		}

		pcfg := ProviderConfig{
			ID:           pid,
			Name:         displayName,
			BaseURL:      baseURL,
			APIKey:       apiKey,
			DefaultAPI:   defaultAPI,
			AllowNoAuth:  true,
			ExtraHeaders: spec.Headers,
		}
		if len(explicit) > 0 {
			modelsCopy := append([]ModelInfo(nil), explicit...)
			pcfg.ListModelsFunc = func(context.Context) ([]ModelInfo, error) {
				return append([]ModelInfo(nil), modelsCopy...), nil
			}
		}

		c.RegisterProvider(pcfg)
		reg.ProviderIDs = append(reg.ProviderIDs, pid)
		if len(explicit) > 0 {
			c.LoadCatalogModels(explicit)
			reg.ExplicitModels = append(reg.ExplicitModels, explicit...)
		}
	}

	return reg
}

func buildModelWireOptions(providerCompat *CustomCompatSpec, ms CustomModelSpec) ModelWireOptions {
	var opts ModelWireOptions

	// Effective supportsReasoningEffort: model compat -> model reasoning=false -> provider compat.
	if ms.Compat != nil && ms.Compat.SupportsReasoningEffort != nil {
		v := *ms.Compat.SupportsReasoningEffort
		opts.SupportsReasoningEffort = &v
	} else if ms.Reasoning != nil && !*ms.Reasoning {
		v := false
		opts.SupportsReasoningEffort = &v
	} else if providerCompat != nil && providerCompat.SupportsReasoningEffort != nil {
		v := *providerCompat.SupportsReasoningEffort
		opts.SupportsReasoningEffort = &v
	}

	if len(ms.ThinkingLevelMap) > 0 {
		opts.ThinkingLevelMap = make(map[string]string, len(ms.ThinkingLevelMap))
		for k, v := range ms.ThinkingLevelMap {
			nk := strings.ToLower(strings.TrimSpace(k))
			nv := strings.TrimSpace(v)
			if nk != "" && nv != "" {
				opts.ThinkingLevelMap[nk] = nv
			}
		}
	}

	if len(ms.SamplingParamsByThinkingLevel) > 0 {
		opts.ExtraBodyByEffort = make(map[string]map[string]any, len(ms.SamplingParamsByThinkingLevel))
		for k, params := range ms.SamplingParamsByThinkingLevel {
			nk := strings.ToLower(strings.TrimSpace(k))
			if nk == "" || len(params) == 0 {
				continue
			}
			copied := make(map[string]any, len(params))
			for pk, pv := range params {
				copied[pk] = pv
			}
			opts.ExtraBodyByEffort[nk] = copied
		}
	}

	return opts
}

func extractEffortLevels(levelMap map[string]string) []string {
	if len(levelMap) == 0 {
		return nil
	}
	order := []string{"low", "medium", "high", "xhigh", "max"}
	var out []string
	for _, lvl := range order {
		if _, ok := levelMap[lvl]; ok {
			out = append(out, lvl)
		}
	}
	return out
}

// MergeCustomModels reconciles cached ~/.euler/models.json models with live
// ~/.euler/providers.json definitions:
//   - Drops cached entries whose provider is no longer registered on Client.
//   - Replaces cached entries for custom providers with explicit models so edits
//     to ~/.euler/providers.json take effect immediately on startup.
//   - Preserves cached models for built-in and auto-discovered custom providers.
func MergeCustomModels(cached []ModelInfo, reg CustomProvidersRegistration, hasProvider func(string) bool) []ModelInfo {
	out := make([]ModelInfo, 0, len(cached)+len(reg.ExplicitModels))
	seen := make(map[string]bool, len(cached)+len(reg.ExplicitModels))

	for _, m := range cached {
		prov, _ := modelProviderAndSlug(m)
		if hasProvider != nil && !hasProvider(prov) {
			continue
		}
		if reg.ExplicitProviders[prov] {
			continue
		}
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}

	for _, m := range reg.ExplicitModels {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, m)
	}

	return SortModelsForDisplay(out)
}

package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// ModelCostTier holds per-1M-token USD pricing applied when prompt input tokens
// exceed InputTokensAbove (e.g., long-context pricing tiers).
type ModelCostTier struct {
	InputTokensAbove int     `json:"input_tokens_above,omitempty"`
	Input            float64 `json:"input"`
	Output           float64 `json:"output"`
	CacheRead        float64 `json:"cache_read,omitempty"`
	CacheWrite       float64 `json:"cache_write,omitempty"`
}

// ModelCost holds per-1M-token USD pricing rates for a chat model.
type ModelCost struct {
	Input      float64         `json:"input"`
	Output     float64         `json:"output"`
	CacheRead  float64         `json:"cache_read,omitempty"`
	CacheWrite float64         `json:"cache_write,omitempty"`
	Tiers      []ModelCostTier `json:"tiers,omitempty"`
}

// FormatCost formats a USD cost for compact footer display matching Pi ($0.000).
func FormatCost(usd float64) string {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		usd = 0
	}
	return fmt.Sprintf("$%.3f", usd)
}

// CalculateCost computes the USD cost of a single LLM call from its token usage
// and per-1M-token ModelCost rates (mirroring Pi's calculateCost formula).
func CalculateCost(cost *ModelCost, usage Usage) float64 {
	if cost == nil {
		return 0
	}
	if usage.PromptTokens <= 0 && usage.CompletionTokens <= 0 {
		return 0
	}

	inRate := cost.Input
	outRate := cost.Output
	readRate := cost.CacheRead
	writeRate := cost.CacheWrite

	matchedThreshold := -1
	for _, tier := range cost.Tiers {
		if tier.InputTokensAbove > 0 && usage.PromptTokens > tier.InputTokensAbove && tier.InputTokensAbove > matchedThreshold {
			matchedThreshold = tier.InputTokensAbove
			inRate = tier.Input
			outRate = tier.Output
			readRate = tier.CacheRead
			writeRate = tier.CacheWrite
		}
	}

	cacheRead := usage.EffectiveCacheHitTokens()
	cacheWrite := usage.PromptCacheWriteTokens
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheWrite < 0 {
		cacheWrite = 0
	}
	uncachedInput := usage.PromptTokens - cacheRead - cacheWrite
	if uncachedInput < 0 {
		uncachedInput = 0
	}
	output := usage.CompletionTokens
	if output < 0 {
		output = 0
	}

	total := (float64(uncachedInput)*inRate +
		float64(cacheRead)*readRate +
		float64(cacheWrite)*writeRate +
		float64(output)*outRate) / 1_000_000.0
	if total < 0 {
		return 0
	}
	return total
}

// DefaultModelCost returns built-in per-1M-token USD pricing for DeepSeek direct
// and OpenCode Go models when live GET /models pricing hasn't been fetched yet.
func DefaultModelCost(modelRef string) *ModelCost {
	prov, wire := SplitModelRef(modelRef)
	key := strings.ToLower(strings.TrimSpace(wire))

	if prov == ProviderDeepSeek {
		switch key {
		case "deepseek-flash", "deepseek-chat":
			return &ModelCost{Input: 0.30, Output: 1.20, CacheRead: 0.006}
		case "deepseek-v4-pro", "deepseek-reasoner":
			return &ModelCost{Input: 1.32, Output: 3.96, CacheRead: 0.044}
		}
		return nil
	}

	if prov == ProviderOpenCodeGo {
		if c, ok := defaultOpenCodeGoCosts[key]; ok {
			copied := c
			if len(c.Tiers) > 0 {
				copied.Tiers = append([]ModelCostTier(nil), c.Tiers...)
			}
			return &copied
		}
	}
	return nil
}

// Built-in fallback pricing ($/1M tokens) matching OpenCode Go's live /models catalog.
var defaultOpenCodeGoCosts = map[string]ModelCost{
	"deepseek-v4.1-flash":      {Input: 0.15, Output: 0.60, CacheRead: 0.003},
	"deepseek-v4.1-flash-fast": {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"deepseek-v4-pro":          {Input: 0.66, Output: 1.98, CacheRead: 0.022},
	"glm-5.4":                  {Input: 1.40, Output: 4.40, CacheRead: 0.26},
	"glm-5.3":                  {Input: 1.40, Output: 4.40, CacheRead: 0.26},
	"glm-5.3-flash":            {Input: 0.15, Output: 0.50, CacheRead: 0.03},
	"kimi-k3.1-pro":            {Input: 2.00, Output: 10.00, CacheRead: 0.20, CacheWrite: 2.00},
	"kimi-k3":                  {Input: 3.00, Output: 15.00, CacheRead: 0.30, CacheWrite: 3.00},
	"minimax-m4":               {Input: 0.80, Output: 3.10, CacheRead: 0.05},
	"minimax-m3": {
		Input: 0.30, Output: 1.20, CacheRead: 0.06,
		Tiers: []ModelCostTier{{InputTokensAbove: 512000, Input: 0.60, Output: 2.40, CacheRead: 0.12}},
	},
	"minimax-m3.1-flash": {Input: 0.15, Output: 0.60, CacheRead: 0.015},
	"mimo-v2.6-pro":      {Input: 0.435, Output: 0.87, CacheRead: 0.003625},
	"mimo-v2.6-flash":    {Input: 0.14, Output: 0.28, CacheRead: 0.0028},
	"claude-haiku-5-5": {
		Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125,
		Tiers: []ModelCostTier{{InputTokensAbove: 100000, Input: 0.50, Output: 2.50, CacheRead: 0.05, CacheWrite: 0.625}},
	},
	"gpt-6-luna": {
		Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125,
		Tiers: []ModelCostTier{{InputTokensAbove: 272000, Input: 0.20, Output: 0.75, CacheRead: 0.02, CacheWrite: 0.25}},
	},
	"gpt-5.6-luna": {
		Input: 0.20, Output: 1.20, CacheRead: 0.02, CacheWrite: 0.25,
		Tiers: []ModelCostTier{{InputTokensAbove: 272000, Input: 0.40, Output: 1.80, CacheRead: 0.04, CacheWrite: 0.50}},
	},
	"grok-4.7": {
		Input: 2.00, Output: 6.00, CacheRead: 0.50,
		Tiers: []ModelCostTier{{InputTokensAbove: 200000, Input: 4.00, Output: 12.00, CacheRead: 1.00}},
	},
	"gemini-4-argon": {Input: 4.00, Output: 20.00, CacheRead: 0.20},
	"qwen4-max":      {Input: 1.50, Output: 4.50, CacheRead: 0.075, CacheWrite: 1.875},
	"qwen3.8-max":    {Input: 2.00, Output: 6.00, CacheRead: 0.25, CacheWrite: 2.50},
	"qwen3.8-flash":  {Input: 0.15, Output: 0.47, CacheRead: 0.016, CacheWrite: 0.20},
	"qwen3.7-plus": {
		Input: 0.40, Output: 1.60, CacheRead: 0.04, CacheWrite: 0.50,
		Tiers: []ModelCostTier{{InputTokensAbove: 256000, Input: 1.20, Output: 4.80, CacheRead: 0.12, CacheWrite: 1.50}},
	},
	"hy4":                     {Input: 0.834, Output: 2.501, CacheRead: 0.042},
	"hy4-flash":               {Input: 0.07, Output: 0.281, CacheRead: 0.003},
	"longcat-2.5":             {Input: 0.30, Output: 1.20, CacheRead: 0.006},
	"step-5":                  {Input: 1.00, Output: 2.70, CacheRead: 0.10},
	"muse-ember-1.1":          {Input: 0.07, Output: 0.35, CacheRead: 0.002},
	"iceman-contributor-free": {Input: 0, Output: 0},
	"beam-contributor":        {Input: 0, Output: 0},
	"subq-savant-1.4-free":    {Input: 0, Output: 0},
}

// parseRawModelCost parses OpenCode Go's `cost` object from GET /models:
//
//	{"text": {"input": {"price": 0.15, "cache": {"read": 0.003, "write": 0.125|{"5m":...}}, "overrides": [...]}, "output": {"price": 0.6, "overrides": [...]}}}
func parseRawModelCost(raw json.RawMessage) *ModelCost {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	type rawCache struct {
		Read  float64         `json:"read"`
		Write json.RawMessage `json:"write"`
	}
	type rawOverride struct {
		When struct {
			Context struct {
				GT int `json:"gt"`
			} `json:"context"`
		} `json:"when"`
		Price float64   `json:"price"`
		Cache *rawCache `json:"cache"`
	}
	var payload struct {
		Text *struct {
			Input *struct {
				Price     float64       `json:"price"`
				Cache     *rawCache     `json:"cache"`
				Overrides []rawOverride `json:"overrides"`
			} `json:"input"`
			Output *struct {
				Price     float64       `json:"price"`
				Overrides []rawOverride `json:"overrides"`
			} `json:"output"`
		} `json:"text"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Text == nil {
		return nil
	}

	parseWritePrice := func(rc *rawCache) float64 {
		if rc == nil || len(rc.Write) == 0 || string(rc.Write) == "null" {
			return 0
		}
		var scalar float64
		if err := json.Unmarshal(rc.Write, &scalar); err == nil {
			return scalar
		}
		var ttlMap map[string]float64
		if err := json.Unmarshal(rc.Write, &ttlMap); err == nil {
			// Prefer shortest standard cache-write TTL ("5m", "30m", else minimum positive).
			for _, k := range []string{"5m", "30m", "1h", "12h"} {
				if v, ok := ttlMap[k]; ok {
					return v
				}
			}
			best := 0.0
			for _, v := range ttlMap {
				if v > 0 && (best == 0 || v < best) {
					best = v
				}
			}
			return best
		}
		return 0
	}

	mc := &ModelCost{}
	if payload.Text.Input != nil {
		mc.Input = payload.Text.Input.Price
		if payload.Text.Input.Cache != nil {
			mc.CacheRead = payload.Text.Input.Cache.Read
			mc.CacheWrite = parseWritePrice(payload.Text.Input.Cache)
		}
	}
	if payload.Text.Output != nil {
		mc.Output = payload.Text.Output.Price
	}

	// Merge input/output context-size overrides into ModelCostTier slices.
	tiersByGT := make(map[int]*ModelCostTier)
	if payload.Text.Input != nil {
		for _, ov := range payload.Text.Input.Overrides {
			gt := ov.When.Context.GT
			if gt <= 0 {
				continue
			}
			tier := &ModelCostTier{
				InputTokensAbove: gt,
				Input:            ov.Price,
				Output:           mc.Output,
				CacheRead:        mc.CacheRead,
				CacheWrite:       mc.CacheWrite,
			}
			if ov.Cache != nil {
				tier.CacheRead = ov.Cache.Read
				if w := parseWritePrice(ov.Cache); w > 0 {
					tier.CacheWrite = w
				}
			}
			tiersByGT[gt] = tier
		}
	}
	if payload.Text.Output != nil {
		for _, ov := range payload.Text.Output.Overrides {
			gt := ov.When.Context.GT
			if gt <= 0 {
				continue
			}
			tier, ok := tiersByGT[gt]
			if !ok {
				tier = &ModelCostTier{
					InputTokensAbove: gt,
					Input:            mc.Input,
					CacheRead:        mc.CacheRead,
					CacheWrite:       mc.CacheWrite,
				}
				tiersByGT[gt] = tier
			}
			tier.Output = ov.Price
		}
	}
	for _, tier := range tiersByGT {
		mc.Tiers = append(mc.Tiers, *tier)
	}
	return mc
}

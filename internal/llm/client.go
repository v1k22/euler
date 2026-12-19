package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Client communicates with one or more LLM providers (DeepSeek direct by default,
// plus OpenCode Go) across OpenAI Chat Completions, Anthropic Messages, OpenAI
// Responses, and Google Gemini SSE protocols.
type Client struct {
	httpClient      *http.Client
	mu              sync.RWMutex
	defaultProvider string
	providers       map[string]*ProviderConfig
	providerOrder   []string
	modelRoutes     map[string]ModelRoute
	modelCosts      map[string]*ModelCost
	modelWireOpts   map[string]ModelWireOptions
	model           string
	thinkingEffort  string
	sessionID       string
}

// NormalizeEffort canonicalizes a thinking effort level string.
func NormalizeEffort(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "off", "none":
		return "off"
	case "low":
		return "low"
	case "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh":
		return "xhigh"
	case "max":
		return "max"
	default:
		return "high"
	}
}

// NewClient constructs a multi-provider Client pre-registered with the DeepSeek provider.
func NewClient(baseURL, apiKey, model, thinkingEffort string) *Client {
	c := &Client{
		httpClient:      &http.Client{},
		defaultProvider: ProviderDeepSeek,
		providers:       make(map[string]*ProviderConfig),
		modelRoutes:     make(map[string]ModelRoute),
		modelCosts:      make(map[string]*ModelCost),
		modelWireOpts:   make(map[string]ModelWireOptions),
		model:           NormalizeModelID(model),
		thinkingEffort:  NormalizeEffort(thinkingEffort),
		sessionID:       newEphemeralSessionID(),
	}
	c.RegisterProvider(ProviderConfig{
		ID:      ProviderDeepSeek,
		Name:    "DeepSeek",
		BaseURL: baseURL,
		APIKey:  apiKey,
	})
	return c
}

func newEphemeralSessionID() string {
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "euler-" + hex.EncodeToString(buf[:])
}

// RegisterProvider adds or replaces a provider configuration (e.g. ProviderOpenCodeGo).
func (c *Client) RegisterProvider(cfg ProviderConfig) {
	id := strings.ToLower(strings.TrimSpace(cfg.ID))
	if id == "" {
		return
	}
	copied := ProviderConfig{
		ID:             id,
		Name:           cfg.Name,
		BaseURL:        strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		APIKey:         strings.TrimSpace(cfg.APIKey),
		DefaultAPI:     strings.TrimSpace(cfg.DefaultAPI),
		DisableStore:   cfg.DisableStore,
		AllowNoAuth:    cfg.AllowNoAuth,
		RequireSession: cfg.RequireSession,
		HasAuth:        cfg.HasAuth,
		TokenSource:    cfg.TokenSource,
		ListModelsFunc: cfg.ListModelsFunc,
	}
	if len(cfg.ExtraHeaders) > 0 {
		copied.ExtraHeaders = make(map[string]string, len(cfg.ExtraHeaders))
		for k, v := range cfg.ExtraHeaders {
			copied.ExtraHeaders[k] = v
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.providers[id]; !exists {
		c.providerOrder = append(c.providerOrder, id)
	}
	c.providers[id] = &copied
}

// SetSessionID sets the active conversation session ID (sent via x-opencode-session
// when routing requests to providers with RequireSession enabled).
func (c *Client) SetSessionID(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		c.sessionID = newEphemeralSessionID()
		return
	}
	c.sessionID = trimmed
}

// SessionID returns the active routing session ID.
func (c *Client) SessionID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sessionID
}

// APIKey returns the API key for the active model's provider.
func (c *Client) APIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	provID, _ := SplitModelRef(c.model)
	if p, ok := c.providers[provID]; ok {
		return p.APIKey
	}
	if p, ok := c.providers[c.defaultProvider]; ok {
		return p.APIKey
	}
	return ""
}

// HasAPIKey reports whether the active model's provider currently has valid credentials configured.
func (c *Client) HasAPIKey() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	provID, _ := SplitModelRef(c.model)
	if p, ok := c.providers[provID]; ok {
		return p.isAuthenticated()
	}
	if p, ok := c.providers[c.defaultProvider]; ok {
		return p.isAuthenticated()
	}
	return false
}

// HasAnyAPIKey reports whether at least one registered provider has valid credentials configured.
func (c *Client) HasAnyAPIKey() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, p := range c.providers {
		if p.isAuthenticated() {
			return true
		}
	}
	return false
}

// SetAPIKey updates the default (DeepSeek) provider's API key.
func (c *Client) SetAPIKey(key string) {
	c.SetProviderAPIKey(ProviderDeepSeek, key)
}

// SetProviderAPIKey updates the API bearer token for a specific registered provider.
func (c *Client) SetProviderAPIKey(providerID, key string) {
	id := strings.ToLower(strings.TrimSpace(providerID))
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.providers[id]; ok {
		p.APIKey = strings.TrimSpace(key)
	}
}

// ProviderAPIKey returns the stored API key for providerID.
func (c *Client) ProviderAPIKey(providerID string) string {
	id := strings.ToLower(strings.TrimSpace(providerID))
	c.mu.RLock()
	defer c.mu.RUnlock()
	if p, ok := c.providers[id]; ok {
		return p.APIKey
	}
	return ""
}

// HasProvider reports whether a provider with providerID is currently registered.
func (c *Client) HasProvider(providerID string) bool {
	id := strings.ToLower(strings.TrimSpace(providerID))
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.providers[id]
	return ok
}

// SetModelWireOptions stores per-model wire request customizations (e.g. from ~/.euler/providers.json).
func (c *Client) SetModelWireOptions(modelRef string, opts ModelWireOptions) {
	norm := NormalizeModelID(modelRef)
	if norm == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.modelWireOpts[norm] = opts
}

func (c *Client) lookupModelWireOptions(modelRef string) ModelWireOptions {
	norm := NormalizeModelID(modelRef)
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.modelWireOpts[norm]
}

// HasProviderAPIKey reports whether providerID has valid credentials configured.
func (c *Client) HasProviderAPIKey(providerID string) bool {
	id := strings.ToLower(strings.TrimSpace(providerID))
	c.mu.RLock()
	defer c.mu.RUnlock()
	if p, ok := c.providers[id]; ok {
		return p.isAuthenticated()
	}
	return false
}

// Model returns the currently selected canonical model ID.
func (c *Client) Model() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.model
}

// SetModel updates the active model ID used for subsequent requests.
func (c *Client) SetModel(model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.model = NormalizeModelID(model)
}

// ThinkingEffort returns the currently selected reasoning effort level.
func (c *Client) ThinkingEffort() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.thinkingEffort
}

// SetThinkingEffort updates the reasoning effort level (off, low, medium, high, xhigh, max).
func (c *Client) SetThinkingEffort(level string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.thinkingEffort = NormalizeEffort(level)
}

// DefaultModels returns built-in fallback options if GET /models is unavailable.
func DefaultModels() []ModelInfo {
	return []ModelInfo{
		{
			ID:               "deepseek-flash",
			Provider:         ProviderDeepSeek,
			API:              APIChatCompletions,
			Name:             "DeepSeek-V4.1-Flash",
			ContextWindow:    1048576,
			MaxOutputTokens:  393216,
			SupportsThinking: true,
			SupportsImages:   true,
			Effort: &ModelEffortCfg{
				SupportedLevels: []string{"low", "high", "max"},
				DefaultLevel:    "high",
			},
		},
		{
			ID:               "deepseek-v4-pro",
			Provider:         ProviderDeepSeek,
			API:              APIChatCompletions,
			Name:             "DeepSeek-V4-Pro",
			ContextWindow:    1048576,
			MaxOutputTokens:  393216,
			SupportsThinking: true,
			SupportsImages:   false,
			Effort: &ModelEffortCfg{
				SupportedLevels: []string{"low", "high", "max"},
				DefaultLevel:    "high",
			},
		},
	}
}

func (c *Client) lookupProvider(providerID string) (ProviderConfig, string, error) {
	id := strings.ToLower(strings.TrimSpace(providerID))
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, ok := c.providers[id]
	if !ok {
		return ProviderConfig{}, "", fmt.Errorf("unknown provider %q", providerID)
	}
	copied := *p
	if len(p.ExtraHeaders) > 0 {
		copied.ExtraHeaders = make(map[string]string, len(p.ExtraHeaders))
		for k, v := range p.ExtraHeaders {
			copied.ExtraHeaders[k] = v
		}
	}
	return copied, c.sessionID, nil
}

func (c *Client) resolveModelRoute(modelRef string, prov ProviderConfig, wireModel string) ModelRoute {
	c.mu.RLock()
	route, ok := c.modelRoutes[modelRef]
	c.mu.RUnlock()
	if ok && route.API != "" {
		if route.BaseURL == "" {
			route.BaseURL = prov.BaseURL
		}
		return route
	}
	if prov.ID == ProviderOpenCodeGo {
		return inferOpenCodeGoRoute(wireModel, prov.BaseURL)
	}
	defaultAPI := APIChatCompletions
	if prov.DefaultAPI != "" {
		defaultAPI = prov.DefaultAPI
	}
	return ModelRoute{
		API:     defaultAPI,
		BaseURL: prov.BaseURL,
	}
}

// LoadCatalogModels seeds the client's cached per-model API routes and USD pricing
// from a previously persisted ~/.euler/models.json catalog.
func (c *Client) LoadCatalogModels(models []ModelInfo) {
	c.recordModelRoutes(models)
}

func (c *Client) recordModelRoutes(models []ModelInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range models {
		if m.ID != "" && m.API != "" {
			c.modelRoutes[m.ID] = ModelRoute{
				API:     m.API,
				BaseURL: m.BaseURL,
			}
		}
		if m.ID != "" && m.Cost != nil {
			c.modelCosts[m.ID] = m.Cost
		}
	}
}

// ModelCost returns per-1M-token USD pricing for modelRef (using live /models pricing
// if discovered, otherwise falling back to built-in provider pricing tables).
func (c *Client) ModelCost(modelRef string) *ModelCost {
	norm := NormalizeModelID(modelRef)
	c.mu.RLock()
	cost := c.modelCosts[norm]
	c.mu.RUnlock()
	if cost != nil {
		return cost
	}
	return DefaultModelCost(norm)
}

// CalculateUsageCost computes the USD cost of usage billed under modelRef.
func (c *Client) CalculateUsageCost(modelRef string, usage Usage) float64 {
	return CalculateCost(c.ModelCost(modelRef), usage)
}

// ProviderModelsResult reports the fetched models (or error) for a single provider.
type ProviderModelsResult struct {
	ProviderID string
	Models     []ModelInfo
	Err        error
}

// ListModelsDetailed fetches available chat models across every authenticated provider,
// returning both the merged slice and per-provider results for CLI reporting.
func (c *Client) ListModelsDetailed(ctx context.Context) ([]ModelInfo, []ProviderModelsResult, error) {
	c.mu.RLock()
	order := append([]string(nil), c.providerOrder...)
	c.mu.RUnlock()

	var (
		all      []ModelInfo
		results  []ProviderModelsResult
		firstErr error
		anyOK    bool
	)
	for _, pid := range order {
		if !c.HasProviderAPIKey(pid) {
			continue
		}
		models, err := c.ListProviderModels(ctx, pid)
		results = append(results, ProviderModelsResult{
			ProviderID: pid,
			Models:     models,
			Err:        err,
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		anyOK = true
		all = append(all, models...)
	}
	if !anyOK {
		if firstErr != nil {
			return nil, results, firstErr
		}
		return nil, results, fmt.Errorf("no provider credentials configured — run /login or set DEEPSEEK_API_KEY / OPENCODE_API_KEY")
	}
	return all, results, nil
}

// ListModels fetches available chat models across all registered providers that have valid credentials.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	all, _, err := c.ListModelsDetailed(ctx)
	return all, err
}

// ListProviderModels fetches available chat models from GET /models for one provider
// and caches each model's wire protocol and endpoint base URL for request dispatch.
func (c *Client) ListProviderModels(ctx context.Context, providerID string) ([]ModelInfo, error) {
	prov, _, err := c.lookupProvider(providerID)
	if err != nil {
		return nil, err
	}
	if !prov.isAuthenticated() {
		return nil, fmt.Errorf("not signed in to %s — run /login %s", providerDisplayName(prov), prov.ID)
	}
	if prov.ListModelsFunc != nil {
		models, err := prov.ListModelsFunc(ctx)
		if err != nil {
			return nil, err
		}
		c.recordModelRoutes(models)
		return models, nil
	}
	bearer := prov.APIKey
	if bearer == "" && prov.TokenSource != nil {
		bearer, err = prov.TokenSource(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s auth failed: %w", providerDisplayName(prov), err)
		}
	}

	url := prov.BaseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create models request: %w", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range prov.ExtraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list models request failed (%s): %w", prov.ID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("list models error (%s, %d): %s", prov.ID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read models response (%s): %w", prov.ID, err)
	}

	models, err := parseModelsPayload(prov.ID, prov.BaseURL, prov.DefaultAPI, data)
	if err != nil {
		return nil, err
	}
	c.recordModelRoutes(models)
	return models, nil
}

func parseModelsPayload(providerID, defaultBaseURL, defaultAPI string, data []byte) ([]ModelInfo, error) {
	var raw struct {
		Data []struct {
			ID              string          `json:"id"`
			Name            string          `json:"name"`
			Type            string          `json:"type"`
			ContextWindow   int             `json:"context_window"`
			MaxOutputTokens int             `json:"max_output_tokens"`
			InputModalities []string        `json:"input_modalities"`
			Effort          *ModelEffortCfg `json:"effort"`
			Limit           *struct {
				Context int `json:"context"`
				Output  int `json:"output"`
			} `json:"limit"`
			Modalities *struct {
				Input []string `json:"input"`
			} `json:"modalities"`
			Capabilities *struct {
				Reasoning *struct {
					Supported bool     `json:"supported"`
					Effort    []string `json:"effort"`
				} `json:"reasoning"`
			} `json:"capabilities"`
			API map[string]struct {
				BaseURL string `json:"base_url"`
			} `json:"api"`
			Cost json.RawMessage `json:"cost"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode models response (%s): %w", providerID, err)
	}

	// Supported wire protocols in preference order.
	supportedAPIs := []string{
		APIChatCompletions,
		APIAnthropicMessages,
		APIOpenAIResponses,
		APIGoogleGemini,
	}

	models := make([]ModelInfo, 0, len(raw.Data))
	for _, entry := range raw.Data {
		if strings.TrimSpace(entry.ID) == "" {
			continue
		}
		// Skip non-chat models (decision classifiers, embeddings).
		if entry.Type != "" && entry.Type != "chat" {
			continue
		}

		chosenAPI := APIChatCompletions
		if strings.TrimSpace(defaultAPI) != "" {
			chosenAPI = strings.TrimSpace(defaultAPI)
		}
		chosenBase := defaultBaseURL
		if len(entry.API) > 0 {
			matched := false
			for _, candidate := range supportedAPIs {
				if ep, ok := entry.API[candidate]; ok {
					chosenAPI = candidate
					if strings.TrimSpace(ep.BaseURL) != "" {
						chosenBase = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
					}
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		ctxWin := entry.ContextWindow
		if ctxWin == 0 && entry.Limit != nil && entry.Limit.Context > 0 {
			ctxWin = entry.Limit.Context
		}
		maxOut := entry.MaxOutputTokens
		if maxOut == 0 && entry.Limit != nil && entry.Limit.Output > 0 {
			maxOut = entry.Limit.Output
		}
		effort := entry.Effort
		if effort == nil && entry.Capabilities != nil && entry.Capabilities.Reasoning != nil && len(entry.Capabilities.Reasoning.Effort) > 0 {
			effort = &ModelEffortCfg{
				SupportedLevels: entry.Capabilities.Reasoning.Effort,
				DefaultLevel:    "high",
			}
		}
		supportsThinking := (effort != nil && len(effort.SupportedLevels) > 0) ||
			(entry.Capabilities != nil && entry.Capabilities.Reasoning != nil && entry.Capabilities.Reasoning.Supported)

		supportsImages := false
		for _, mod := range entry.InputModalities {
			if strings.Contains(strings.ToLower(mod), "image") {
				supportsImages = true
				break
			}
		}
		if !supportsImages && entry.Modalities != nil {
			for _, mod := range entry.Modalities.Input {
				if strings.Contains(strings.ToLower(mod), "image") {
					supportsImages = true
					break
				}
			}
		}

		modelID := FormatModelRef(providerID, entry.ID)
		cost := parseRawModelCost(entry.Cost)
		if cost == nil {
			cost = DefaultModelCost(modelID)
		}

		models = append(models, ModelInfo{
			ID:               modelID,
			Provider:         providerID,
			API:              chosenAPI,
			BaseURL:          chosenBase,
			Name:             entry.Name,
			ContextWindow:    ctxWin,
			MaxOutputTokens:  maxOut,
			SupportsThinking: supportsThinking,
			SupportsImages:   supportsImages,
			Effort:           effort,
			Cost:             cost,
		})
	}
	return models, nil
}

func providerDisplayName(p ProviderConfig) string {
	if strings.TrimSpace(p.Name) != "" {
		return p.Name
	}
	return p.ID
}

func applyProviderHeaders(req *http.Request, prov ProviderConfig, sessionID string) {
	for k, v := range prov.ExtraHeaders {
		req.Header.Set(k, v)
	}
	if prov.RequireSession && sessionID != "" {
		req.Header.Set("x-opencode-session", sessionID)
	}
}

// ChatOptions overrides per-request parameters without mutating Client defaults,
// making concurrent auxiliary calls (e.g., Enhanced background summaries) safe.
type ChatOptions struct {
	Model          string
	ThinkingEffort string
}

// StreamChat sends a streaming completion request and returns the assembled
// assistant message (including reasoning_content and tool_calls) plus finish_reason.
func (c *Client) StreamChat(
	ctx context.Context,
	messages []Message,
	tools []Tool,
	cb StreamCallbacks,
) (Message, string, error) {
	return c.StreamChatWithOptions(ctx, messages, tools, ChatOptions{}, cb)
}

// StreamChatWithOptions dispatches a streaming completion request to the appropriate
// provider and wire protocol adapter (Chat Completions, Anthropic Messages, OpenAI
// Responses, or Google Gemini) without mutating Client defaults.
func (c *Client) StreamChatWithOptions(
	ctx context.Context,
	messages []Message,
	tools []Tool,
	opts ChatOptions,
	cb StreamCallbacks,
) (Message, string, error) {
	modelRef := c.Model()
	if norm := NormalizeModelID(opts.Model); norm != "" {
		modelRef = norm
	}
	effort := c.ThinkingEffort()
	if strings.TrimSpace(opts.ThinkingEffort) != "" {
		effort = NormalizeEffort(opts.ThinkingEffort)
	}

	providerID, wireModel := SplitModelRef(modelRef)
	prov, sessionID, err := c.lookupProvider(providerID)
	if err != nil {
		return Message{}, "", err
	}
	if prov.APIKey == "" && prov.TokenSource != nil {
		tok, tokErr := prov.TokenSource(ctx)
		if tokErr != nil {
			return Message{}, "", fmt.Errorf("%s auth failed: %w", providerDisplayName(prov), tokErr)
		}
		prov.APIKey = tok
	}
	if prov.APIKey == "" && !prov.AllowNoAuth {
		return Message{}, "", fmt.Errorf("no %s credentials configured — run /login %s", providerDisplayName(prov), prov.ID)
	}

	route := c.resolveModelRoute(modelRef, prov, wireModel)
	wireOpts := c.lookupModelWireOptions(modelRef)
	switch route.API {
	case APIAnthropicMessages:
		return c.streamAnthropicMessages(ctx, prov, route.BaseURL, sessionID, wireModel, effort, messages, tools, cb)
	case APIOpenAIResponses:
		return c.streamOpenAIResponses(ctx, prov, route.BaseURL, sessionID, wireModel, effort, messages, tools, cb)
	case APIGoogleGemini:
		return c.streamGoogleGemini(ctx, prov, route.BaseURL, sessionID, wireModel, effort, messages, tools, cb)
	default:
		return c.streamChatCompletions(ctx, prov, route.BaseURL, sessionID, wireModel, effort, wireOpts, messages, tools, cb)
	}
}

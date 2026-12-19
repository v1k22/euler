package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"euler/internal/bgjob"
	"euler/internal/llm"
	"euler/internal/tool"
)

const maxIterations = 25

// EventType identifies a lifecycle event emitted during an agent turn.
type EventType int

const (
	EventThinkingStart EventType = iota
	EventThinkingDelta
	EventThinkingEnd
	EventToolCallStart
	EventToolCallEnd
	EventAnswerStart
	EventAnswerDelta
	EventAnswerEnd
	EventSteerInjected
	EventTurnDone
	EventError
)

// Event represents a single real-time update from the agent loop to the UI.
type Event struct {
	Type         EventType
	Iteration    int
	Text         string
	ToolName     string
	Command      string
	Output       string
	ExitCode     int
	Duration     time.Duration
	TimedOut     bool
	Background   bool
	JobID        string
	HasToolCalls bool
	Err          error
}

// TurnOptions configures optional per-turn runtime controls such as live steering.
type TurnOptions struct {
	// SteerCh receives mid-turn user steering messages.
	//
	// Steering preserves the monotonic append-only session chain and KV prompt cache:
	//   - In-flight LLM streams (thinking or outputting final answer tokens) are NOT interrupted.
	//   - An already-running tool call is NOT killed; it finishes and records its output.
	//   - Steering is injected at the clean boundary right after tool output arrives (skipping
	//     any remaining unstarted tool calls in the same batch with synthetic skipped results),
	//     or immediately after a final answer finishes if the user steered during token output.
	SteerCh <-chan string
}

// Agent runs the Euler reasoning + bash tool loop and maintains the session chain.
type Agent struct {
	client              *llm.Client
	tools               []llm.Tool
	bgMgr               *bgjob.Manager
	systemPrompt        string
	systemPromptBuilder func() string
	compactPrompt       string
	enhancedPrompt      string
	autoCompactEnabled  bool
	autoCompactTokens   int
	contextWindow       int
	lastContextTokens   int
	lastPromptTokens    int
	lastCacheHitTokens  int
	hasExactUsage       bool
	costMu              sync.Mutex
	sessionCostUSD      float64
	history             []llm.Message
}

// New creates a new Agent initialized with the given system prompt and the single bash tool.
func New(client *llm.Client, systemPrompt string) *Agent {
	return &Agent{
		client:             client,
		tools:              []llm.Tool{tool.BashDefinition()},
		systemPrompt:       systemPrompt,
		autoCompactEnabled: true,
		autoCompactTokens:  defaultAutoCompactThreshold,
		contextWindow:      DefaultContextWindow,
		history: []llm.Message{
			{
				Role:    "system",
				Content: systemPrompt,
			},
		},
	}
}

// History returns a copy of the current session chain messages.
func (a *Agent) History() []llm.Message {
	out := make([]llm.Message, len(a.history))
	for i, m := range a.history {
		copied := m
		if len(m.ToolCalls) > 0 {
			copied.ToolCalls = append([]llm.ToolCall(nil), m.ToolCalls...)
		}
		out[i] = copied
	}
	return out
}

// Reset clears the session chain back to the system prompt (re-reading fresh
// project context when a systemPromptBuilder is configured) and resets tracked
// token usage and cost, preserving model, thinking effort, prompts, compaction
// policy, and background manager.
func (a *Agent) Reset() {
	a.refreshSystemPrompt()
	a.SetHistory(nil)
	a.SetSessionCostUSD(0)
}

// SessionCostUSD returns the cumulative USD cost recorded across all LLM calls in this session.
func (a *Agent) SessionCostUSD() float64 {
	a.costMu.Lock()
	defer a.costMu.Unlock()
	return a.sessionCostUSD
}

// SetSessionCostUSD sets the cumulative session USD cost (used when resuming or resetting a session).
func (a *Agent) SetSessionCostUSD(usd float64) {
	if usd < 0 {
		usd = 0
	}
	a.costMu.Lock()
	a.sessionCostUSD = usd
	a.costMu.Unlock()
}

func (a *Agent) recordUsageCost(modelRef string, u llm.Usage) {
	if a.client == nil {
		return
	}
	callCost := a.client.CalculateUsageCost(modelRef, u)
	if callCost <= 0 {
		return
	}
	a.costMu.Lock()
	a.sessionCostUSD += callCost
	a.costMu.Unlock()
}

// SetSystemPromptBuilder registers a callback used to rebuild the system prompt
// (e.g., re-reading EULER.md/AGENTS.md/CLAUDE.md and skills from disk) ONLY at
// cache-reset boundaries: Reset() (/new) and post-compaction (Compact()).
// Normal turns keep history[0] frozen so the LLM KV prefix cache stays warm.
func (a *Agent) SetSystemPromptBuilder(fn func() string) {
	a.systemPromptBuilder = fn
}

func (a *Agent) refreshSystemPrompt() string {
	if a.systemPromptBuilder != nil {
		if fresh := a.systemPromptBuilder(); fresh != "" {
			a.systemPrompt = fresh
		}
	}
	return a.systemPrompt
}

// SetSystemPrompt updates the agent's system prompt for new sessions (and immediately
// updates history[0] if no user messages have been sent yet, preserving active KV cache).
func (a *Agent) SetSystemPrompt(prompt string) {
	a.systemPrompt = prompt
	if len(a.history) == 1 && a.history[0].Role == "system" {
		a.history[0].Content = prompt
	}
}

// SetHistory replaces the session chain (used when resuming or resetting a session).
func (a *Agent) SetHistory(msgs []llm.Message) {
	if len(msgs) == 0 {
		a.history = []llm.Message{{Role: "system", Content: a.systemPrompt}}
		a.lastContextTokens = 0
		a.lastPromptTokens = 0
		a.lastCacheHitTokens = 0
		a.hasExactUsage = false
		return
	}
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		copied := m
		if len(m.ToolCalls) > 0 {
			copied.ToolCalls = append([]llm.ToolCall(nil), m.ToolCalls...)
		}
		out[i] = copied
	}
	a.history = out
	a.lastContextTokens = EstimateHistoryTokens(a.history)
	a.lastPromptTokens = 0
	a.lastCacheHitTokens = 0
	a.hasExactUsage = false
}

// Model returns the active LLM model ID.
func (a *Agent) Model() string {
	return a.client.Model()
}

// SetModel switches the active LLM model ID.
func (a *Agent) SetModel(model string) {
	a.client.SetModel(model)
}

// ThinkingEffort returns the active reasoning effort level.
func (a *Agent) ThinkingEffort() string {
	return a.client.ThinkingEffort()
}

// SetThinkingEffort updates the reasoning effort level.
func (a *Agent) SetThinkingEffort(level string) {
	a.client.SetThinkingEffort(level)
}

// HasAPIKey reports whether the active model's provider has a non-empty API key configured.
func (a *Agent) HasAPIKey() bool {
	return a.client != nil && a.client.HasAPIKey()
}

// HasAnyAPIKey reports whether at least one configured provider has an API key.
func (a *Agent) HasAnyAPIKey() bool {
	return a.client != nil && a.client.HasAnyAPIKey()
}

// HasProviderAPIKey reports whether a specific provider has an API key configured.
func (a *Agent) HasProviderAPIKey(providerID string) bool {
	return a.client != nil && a.client.HasProviderAPIKey(providerID)
}

// SetAPIKey updates the default (DeepSeek) provider's API key at runtime.
func (a *Agent) SetAPIKey(key string) {
	if a.client != nil {
		a.client.SetAPIKey(key)
	}
}

// SetProviderAPIKey updates a specific provider's API key at runtime (e.g. after /login).
func (a *Agent) SetProviderAPIKey(providerID, key string) {
	if a.client != nil {
		a.client.SetProviderAPIKey(providerID, key)
	}
}

// SetSessionID updates the conversation routing session ID (sent via x-opencode-session).
func (a *Agent) SetSessionID(id string) {
	if a.client != nil {
		a.client.SetSessionID(id)
	}
}

// SetBackgroundManager attaches the background job manager used when bash is called with background: true.
func (a *Agent) SetBackgroundManager(mgr *bgjob.Manager) {
	a.bgMgr = mgr
}

// BackgroundManager returns the attached background job manager (may be nil).
func (a *Agent) BackgroundManager() *bgjob.Manager {
	return a.bgMgr
}

// FormatBackgroundWakePrompt builds the automatic wake-up prompt injected into the
// session chain when one or more background bash commands complete.
func FormatBackgroundWakePrompt(jobs []bgjob.Job) string {
	var b strings.Builder
	if len(jobs) == 1 {
		b.WriteString("[Background command completed]\n")
		b.WriteString(jobs[0].FormatResultForLLM())
		b.WriteString("\n\nThe background command above has finished. Inspect its exit code and output, take any necessary follow-up action, and report the outcome clearly to the user.")
		return b.String()
	}
	fmt.Fprintf(&b, "[%d background commands completed]\n\n", len(jobs))
	for i, j := range jobs {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		b.WriteString(j.FormatResultForLLM())
		b.WriteByte('\n')
	}
	b.WriteString("\nThese background commands have finished. Inspect their outcomes, take any necessary follow-up action, and report back clearly to the user.")
	return b.String()
}

// ListModels fetches available models across all authenticated providers.
func (a *Agent) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	return a.client.ListModels(ctx)
}

// ListProviderModels fetches available chat-completions models for one provider.
func (a *Agent) ListProviderModels(ctx context.Context, providerID string) ([]llm.ModelInfo, error) {
	return a.client.ListProviderModels(ctx, providerID)
}

// RunTurn executes a full user turn without live steering (used by headless mode and tests).
func (a *Agent) RunTurn(ctx context.Context, userPrompt string, events chan<- Event) {
	a.RunTurnWithOptions(ctx, userPrompt, events, TurnOptions{})
}

// RunTurnWithOptions executes a turn along the session chain:
// [user message -> thinking -> tool call -> thinking -> ... -> final answer],
// injecting steering messages from opts.SteerCh at clean post-tool (or post-answer)
// boundaries without interrupting in-flight thinking, token output, or running tools.
func (a *Agent) RunTurnWithOptions(ctx context.Context, userPrompt string, events chan<- Event, opts TurnOptions) {
	// safeLen tracks the last chain length guaranteed to have no orphaned tool_calls.
	safeLen := len(a.history)
	rollback := func() {
		a.history = a.history[:safeLen]
	}

	a.history = append(a.history, llm.Message{
		Role:    "user",
		Content: userPrompt,
	})

	injectSteers := func(msgs []string) {
		for _, m := range msgs {
			trimmed := strings.TrimSpace(m)
			if trimmed == "" {
				continue
			}
			a.history = append(a.history, llm.Message{
				Role:    "user",
				Content: trimmed,
			})
			events <- Event{Type: EventSteerInjected, Text: trimmed}
		}
	}

	iter := 0
	for iter < maxIterations {
		iter++
		if ctx.Err() != nil {
			rollback()
			events <- Event{Type: EventError, Err: ctx.Err()}
			return
		}

		thinkingStarted := false
		var thinkingStart time.Time
		answerStarted := false

		// Let the LLM stream (thinking + tool call / answer) finish undisturbed to
		// preserve the append-only chain and KV prompt cache.
		assistantMsg, _, err := a.client.StreamChat(ctx, a.history, a.tools, llm.StreamCallbacks{
			OnReasoningDelta: func(delta string) {
				if !thinkingStarted {
					thinkingStarted = true
					thinkingStart = time.Now()
					events <- Event{Type: EventThinkingStart, Iteration: iter}
				}
				events <- Event{Type: EventThinkingDelta, Iteration: iter, Text: delta}
			},
			OnContentDelta: func(delta string) {
				if thinkingStarted {
					events <- Event{Type: EventThinkingEnd, Iteration: iter, Duration: time.Since(thinkingStart)}
					thinkingStarted = false
				}
				if !answerStarted {
					answerStarted = true
					events <- Event{Type: EventAnswerStart, Iteration: iter}
				}
				events <- Event{Type: EventAnswerDelta, Iteration: iter, Text: delta}
			},
			OnUsage: func(u llm.Usage) {
				if u.TotalTokens > 0 {
					a.lastContextTokens = u.TotalTokens
					a.hasExactUsage = true
				} else if u.PromptTokens > 0 {
					a.lastContextTokens = u.PromptTokens + u.CompletionTokens
					a.hasExactUsage = true
				}
				if u.PromptTokens > 0 {
					a.lastPromptTokens = u.PromptTokens
					a.lastCacheHitTokens = u.EffectiveCacheHitTokens()
				}
				a.recordUsageCost(a.Model(), u)
			},
		})
		if err != nil {
			if thinkingStarted {
				events <- Event{Type: EventThinkingEnd, Iteration: iter, Duration: time.Since(thinkingStart)}
			}
			if answerStarted {
				events <- Event{Type: EventAnswerEnd, Iteration: iter}
			}
			rollback()
			events <- Event{Type: EventError, Err: err}
			return
		}

		if thinkingStarted {
			events <- Event{Type: EventThinkingEnd, Iteration: iter, Duration: time.Since(thinkingStart)}
		}
		if answerStarted {
			events <- Event{Type: EventAnswerEnd, Iteration: iter, HasToolCalls: len(assistantMsg.ToolCalls) > 0}
		}

		// Preserve reasoning_content and tool_calls in the chain (required by DeepSeek thinking mode).
		a.history = append(a.history, assistantMsg)

		// No tool calls means the model finished its final answer.
		if len(assistantMsg.ToolCalls) == 0 {
			safeLen = len(a.history)
			// If the user sent a steering message while the model was thinking/writing,
			// deliver it now as the next user message in the chain.
			if steers := drainSteers(opts.SteerCh); len(steers) > 0 {
				injectSteers(steers)
				iter = 0
				continue
			}
			events <- Event{Type: EventTurnDone}
			return
		}

		// Execute requested tool calls (only `bash` is supported).
		// Check for pending steering messages before starting each tool call and immediately
		// after each tool call completes; skip any remaining unstarted calls in the same batch
		// while preserving DeepSeek's tool_calls <-> tool pairing contract.
		steers := drainSteers(opts.SteerCh)
		steeredDuringTools := len(steers) > 0

		for _, tc := range assistantMsg.ToolCalls {
			if steeredDuringTools {
				skipMsg := "skipped: user steered the conversation"
				a.history = append(a.history, llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    skipMsg,
				})
				continue
			}

			if tc.Function.Name != tool.BashToolName {
				errMsg := fmt.Sprintf("unsupported tool %q: only %q is available", tc.Function.Name, tool.BashToolName)
				events <- Event{
					Type:     EventToolCallStart,
					ToolName: tc.Function.Name,
					Command:  tc.Function.Arguments,
				}
				events <- Event{
					Type:     EventToolCallEnd,
					ToolName: tc.Function.Name,
					Command:  tc.Function.Arguments,
					Output:   errMsg,
					ExitCode: 1,
				}
				a.history = append(a.history, llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					Name:       tc.Function.Name,
					Content:    errMsg,
				})
			} else {
				args, parseErr := tool.ParseBashInput(tc.Function.Arguments)
				if parseErr != nil {
					errMsg := parseErr.Error()
					events <- Event{
						Type:     EventToolCallStart,
						ToolName: tool.BashToolName,
						Command:  tc.Function.Arguments,
					}
					events <- Event{
						Type:     EventToolCallEnd,
						ToolName: tool.BashToolName,
						Command:  tc.Function.Arguments,
						Output:   errMsg,
						ExitCode: 1,
					}
					a.history = append(a.history, llm.Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       tool.BashToolName,
						Content:    errMsg,
					})
				} else if args.Background {
					events <- Event{
						Type:       EventToolCallStart,
						ToolName:   tool.BashToolName,
						Command:    args.Command,
						Background: true,
					}

					if a.bgMgr == nil {
						a.bgMgr = bgjob.NewManager("")
					}
					job, startErr := a.bgMgr.Start(args.Command)
					if startErr != nil {
						errMsg := startErr.Error()
						events <- Event{
							Type:       EventToolCallEnd,
							ToolName:   tool.BashToolName,
							Command:    args.Command,
							Output:     errMsg,
							ExitCode:   1,
							Background: true,
						}
						a.history = append(a.history, llm.Message{
							Role:       "tool",
							ToolCallID: tc.ID,
							Name:       tool.BashToolName,
							Content:    "error starting background command: " + errMsg,
						})
					} else {
						formatted := job.FormatStartForLLM()
						events <- Event{
							Type:       EventToolCallEnd,
							ToolName:   tool.BashToolName,
							Command:    args.Command,
							Output:     formatted,
							ExitCode:   0,
							Background: true,
							JobID:      job.ID,
						}
						a.history = append(a.history, llm.Message{
							Role:       "tool",
							ToolCallID: tc.ID,
							Name:       tool.BashToolName,
							Content:    formatted,
						})
					}
				} else {
					events <- Event{
						Type:     EventToolCallStart,
						ToolName: tool.BashToolName,
						Command:  args.Command,
					}

					res := tool.ExecuteBash(ctx, args.Command)

					events <- Event{
						Type:     EventToolCallEnd,
						ToolName: tool.BashToolName,
						Command:  args.Command,
						Output:   res.Output,
						ExitCode: res.ExitCode,
						Duration: res.Duration,
						TimedOut: res.TimedOut,
					}

					a.history = append(a.history, llm.Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       tool.BashToolName,
						Content:    res.FormatForLLM(),
					})
				}
			}

			// Steering checkpoint: right after tool output is recorded in the chain.
			if more := drainSteers(opts.SteerCh); len(more) > 0 {
				steers = append(steers, more...)
				steeredDuringTools = true
			}
		}

		// All tool_calls in assistantMsg now have matching tool messages; chain is safe here.
		safeLen = len(a.history)

		if len(steers) > 0 {
			injectSteers(steers)
			iter = 0
		}
	}

	events <- Event{
		Type: EventError,
		Err:  fmt.Errorf("reached maximum tool iterations (%d)", maxIterations),
	}
}

func drainSteers(ch <-chan string) []string {
	if ch == nil {
		return nil
	}
	var out []string
	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return out
			}
			if trimmed := strings.TrimSpace(msg); trimmed != "" {
				out = append(out, trimmed)
			}
		default:
			return out
		}
	}
}

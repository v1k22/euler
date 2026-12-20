# Euler Design Decisions

This document records numbered architectural and technical design decisions for **Euler**. Whenever a meaningful architecture, library, UI, model, or protocol choice is made or revised, add a new numbered decision here and keep [AGENTS.md](../AGENTS.md) in sync.

---

## Decision 001: Go + Bubble Tea / Bubbles / Lipgloss for the TUI

- **Date:** 2026-12-18
- **Status:** Superseded by Decision 008 (Lipgloss retained; Bubble Tea & Bubbles replaced by custom `internal/termui` engine)
- **Context:** Euler is a personal AI terminal harness written in Go that needs a custom layout (two full-width horizontal bars framing the prompt input, blue user prompts, scrollable transcript, live streaming blocks, and slash-command pickers).
- **Decision:** Build the TUI on Charm's `bubbletea` (v1), `bubbles` (`viewport`, `textinput`, `spinner`), and `lipgloss` rather than raw ANSI terminal control from scratch.
- **Rationale:** Elm-style state management makes streaming agent events, resize reflow, mouse/keyboard scrolling, and modal pickers (`/model`) clean and testable while keeping full control over custom styling and layout.
- **Revisit If:** We need lower-level cell-diff rendering, inline image protocols (Kitty/iTerm2), or migrate the Charm stack to v2 (`charm.land/*/v2`).

---

## Decision 002: Minimal Single-Tool Harness (`bash`) & DeepSeek Thinking Mode

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Euler starts as a minimal, hackable personal harness focused on the core agentic loop: `[Thinking ... -> Tool call -> Thinking again ... -> Final answer]`.
- **Decision:**
  - Expose only one tool to the model: `bash` (`bash -c <command>`, 60s timeout, 64KB bounded output).
  - Keep the system prompt minimal (`"You are Euler..."`).
  - Use DeepSeek's OpenAI-compatible SSE `/chat/completions` endpoint with `"thinking": {"type": "enabled"}` and preserve both `reasoning_content` and `tool_calls` in conversation history across tool-call turns, rolling back partial turns on cancellation or error.
- **Rationale:** A single `bash` tool keeps the harness simple while still enabling full local inspection and execution. Preserving `reasoning_content` satisfies DeepSeek's multi-turn thinking + tool-calling API contract.
- **Revisit If:** We introduce dedicated read/edit/search tools, sandboxing/approval prompts, or additional LLM providers.

---

## Decision 003: Default `deepseek-flash` with `thinking: high` and Interactive `/model` Picker

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** DeepSeek exposes multiple reasoning models (`deepseek-flash`, `deepseek-v4-pro`) and validates the `reasoning_effort` field (`low`, `high`, `max`).
- **Decision:**
  - Set `deepseek-flash` as the default model (`EULER_MODEL`) and `high` as the default `reasoning_effort` (`EULER_THINKING`).
  - Provide an interactive `/model` picker inside the TUI (backed by `GET /models` with built-in fallbacks) to switch both model and thinking effort at runtime, plus `/q` (alongside `/quit` and `/exit`) to quit cleanly.
- **Rationale:** `deepseek-flash` at `high` effort gives fast interactive turnaround with strong reasoning, while `/model` makes switching to `deepseek-v4-pro` or adjusting effort frictionless mid-session.
- **Revisit If:** Multi-provider support requires provider/model namespacing or persistent user config files.

---

## Decision 004: Terminal Markdown Rendering via `charmbracelet/glamour` (Option A)

- **Date:** 2026-12-18
- **Status:** Accepted (with Option B fallback planned)
- **Context:** Final model answers are formatted in Markdown (headings, lists, tables, bold/italic, inline code, fenced code blocks). Raw Markdown degrades terminal readability.
- **Options Considered:**
  - **Option A (`charmbracelet/glamour`):** Charm's terminal Markdown renderer (`goldmark` + `chroma`) configured with a custom compact stylesheet (`Document.Margin = 0`, `CodeBlock.Margin = 0`, explicit dark/light `StyleConfig` via `lipgloss.HasDarkBackground()` instead of `WithAutoStyle()` to avoid OSC terminal query races with Bubble Tea), per-block caching, 60ms streaming throttle, and auto-closing unclosed code fences during streaming.
  - **Option B (Custom `goldmark` + `chroma` + `lipgloss` AST renderer):** Walk the `goldmark` AST directly and render every element with custom Lipgloss components (similar to `pi-tui`'s `Markdown` component).
- **Decision:** Ship **Option A (`glamour`)** first for speed and full GFM + syntax highlighting coverage out of the box.
- **Rationale:** Fastest path to clean headings, tables, lists, links, and syntax-highlighted code blocks in the existing Charm stack, with caching and fence auto-closing keeping streaming smooth.
- **Revisit / Migration Path:** If `glamour` exhibits layout quirks (e.g., table wrapping issues, code block styling limits, or streaming edge cases), replace `internal/tui/markdown.go` with **Option B** (custom `goldmark` + `chroma` + `lipgloss` AST renderer) behind the same `markdownRenderer` interface.

---

## Decision 005: JSON-per-Session Persistence and Interactive `/resume` Picker

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Previously, conversation history (`agent.history`) and TUI transcript blocks lived only in memory and were lost when exiting Euler. Users need durable sessions and a `/model`-style interactive `/resume` picker to continue prior conversations.
- **Options Considered:**
  - **Option A (JSON file per session on disk):** Store each session as `<id>.json` under `~/.local/share/euler/sessions` (respecting `$XDG_DATA_HOME` and overridable via `EULER_SESSIONS_DIR`), written atomically via temp file + rename (`0600` permissions). Persist both the exact LLM message history (`[]llm.Message`, preserving `reasoning_content` and `tool_calls`) and TUI transcript blocks + lightweight summary metadata (title, timestamps, model, thinking effort, turn count).
  - **Option B (Append-only JSONL event log or SQLite database):** Better suited for multi-writer concurrency, branching trees, or full-text search across thousands of sessions, at the cost of extra schema/dependency complexity.
- **Decision:** Adopt **Option A (atomic JSON file per session)** via `internal/session/store.go`, auto-saving after each completed turn (avoiding empty files for unused sessions) and exposing `/resume` (plus `/resume <id-prefix>`) as an inline scrollable picker in the TUI.
- **Rationale:** Zero external dependencies, human-readable/inspectable files, safe atomic updates, and full fidelity restoration of both DeepSeek's multi-turn thinking history and TUI display state (including tool durations, exit codes, and prompt recall history).
- **Revisit If:** Session counts grow into the thousands (slowing directory scans), we need session branching/tree navigation (like Pi's JSONL tree), or we add full-text search across historical sessions.

---

## Decision 006: Bottom Interactive Chrome, `/effort` Slider, and Unified `uiMode` State

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** As Euler added multiple interactive slash-command UIs (`/` auto-suggest, searchable `/model`, `/effort`, `/resume`), managing independent booleans (`pickingModel`, `pickingSession`, etc.) risked conflicting modal states, and users needed mid-session control over all 6 DeepSeek thinking levels (`off`, `low`, `medium`, `high`, `xhigh`, `max`).
- **Decision:**
  - Replace scattered picker booleans with a single mutually-exclusive `uiMode` enum (`modePrompt`, `modeModelPicker`, `modeEffortPicker`, `modeSessionPicker`) in `internal/tui/model.go`.
  - Render `/` auto-suggest, searchable `/model` (max 5 visible with scroll), and `/effort` (6-stop horizontal slider with live descriptions and `(current)` marker) as borderless bottom panels directly below the bottom horizontal prompt bar.
  - Map the UI `off` effort level to DeepSeek's `"thinking": {"type": "disabled"}` + `"reasoning_effort": "none"`, and `low` / `medium` / `high` / `xhigh` / `max` to `"thinking": {"type": "enabled"}` + matching `reasoning_effort` (all 6 verified against DeepSeek's live API).
- **Rationale:** Mutually exclusive modes prevent overlapping overlays by construction, separate picker files (`commands.go`, `model_picker.go`, `effort_picker.go`, `session_ui.go`) keep `model.go` concise, and the bottom-anchored layout preserves full transcript visibility while adjusting settings.
- **Revisit If:** Additional providers expose non-standard effort scales that require per-provider effort mapping or capability discovery.

---

## Decision 007: Native Terminal Text Selection Enabled by Default (No Mouse Capture)

- **Date:** 2026-12-18
- **Status:** Superseded by Decision 008 (inline native scrollback now enables both native selection and native scrolling simultaneously)
- **Context:** Enabling `tea.WithMouseCellMotion()` intercepted click-and-drag events so users could not select/copy Euler's output without holding `Shift`.
- **Decision:** Disable Bubble Tea mouse capture (`tea.WithMouseCellMotion()` removed from `main.go`) so native terminal click-and-drag selection works by default; keep keyboard scrolling (`PgUp`/`PgDn`, `Ctrl+U`/`Ctrl+D`, `↑`/`↓` while busy).
- **Rationale:** Selecting and copying commands, snippets, and answers is a primary daily workflow in an AI terminal harness and should work natively without modifier keys.
- **Revisit If:** We later want both native mouse-wheel scrolling and native click-drag selection simultaneously (which would favor migrating from alt-screen `viewport` to native terminal scrollback).

---

## Decision 008: Custom Inline Differential TUI Engine (`internal/termui`) Replacing Bubble Tea

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Alt-screen `viewport` mode forced a mutually exclusive trade-off between native click-and-drag text selection and mouse-wheel scrolling. Full control over inline rendering, scrollback commits, and terminal input was needed.
- **Decision:**
  - Replace `charmbracelet/bubbletea` and `charmbracelet/bubbles` with a dedicated from-scratch terminal UI engine in `internal/termui` (`key.go`, `input.go`, `renderer.go`, `app.go`) built directly on `golang.org/x/term`, keeping `lipgloss` for adaptive styling, `x/ansi` for ANSI-aware wrapping/truncation, and `glamour` for Markdown rendering (Decision 004).
  - Run in inline native scrollback mode (no alt-screen, no mouse capture): finalized transcript blocks flush permanently into the terminal's native scrollback buffer (`Commit`), while only the active streaming block and bottom chrome (two horizontal bars, prompt/search input, bottom pickers/slider, status bar) are diff-rendered using synchronized output (`CSI ?2026h` / `CSI ?2026l`).
  - Move `/resume` into the same borderless bottom layout as `/`, `/model`, and `/effort`, and commit restored session blocks into native scrollback when resuming.
- **Rationale:** Enables both native click-and-drag text selection and native mouse-wheel/trackpad scrolling by default, eliminates viewport scroll/clipping edge cases, coalesces bursty streaming deltas before painting, and keeps full architectural control over the TUI engine.
- **Revisit If:** We ever need multi-pane split views or floating full-screen overlays that require an alternate screen buffer.

---

## Decision 009: Externalized Editable System Prompt (`prompt/system.md`)

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Keeping the system prompt hardcoded in `internal/config/config.go` required editing Go source and rebuilding the binary for every prompt tweak.
- **Decision:** Move the canonical system prompt to `prompt/system.md` and load it at runtime in `internal/config/config.go` using resolution order: `EULER_SYSTEM_PROMPT_FILE` (explicit override) -> `<cwd>/prompt/system.md` -> `<executable-dir>/prompt/system.md` -> built-in fallback constant.
- **Rationale:** Lets the user iterate on Euler's behavior by editing a plain Markdown file with zero recompilation, while still working seamlessly when launching `./euler` from other working directories.
- **Revisit If:** We add dynamic template variables (e.g., OS, working directory, git branch, or skills injection) or hot-reloading mid-session via a slash command.

---

## Decision 010: Headless CLI Mode (`-p`), Provider-Prefixed `--model`, and `-s` Session Resume

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Euler needed non-interactive execution for scripting/automation (`euler --model deepseek/deepseek-flash -p "..."`) as well as direct session resumption via `-s <id>` with automatically generated unique session IDs.
- **Decision:**
  - Isolate headless execution in a dedicated `internal/headless` package sharing the same `agent.Agent` and `session.Store` as the TUI.
  - Stream final answer text exclusively to `stdout` (script/pipe friendly) and emit session ID (`session: <id>`) and thinking/tool progress traces to `stderr`.
  - Persist both LLM `messages` and TUI-compatible `blocks` during headless turns so any headless session can be resumed later via either `euler -s <id> -p "..."`, `euler -s <id>` (interactive TUI), or `/resume` inside the TUI.
  - Normalize CLI `--model` values via `llm.NormalizeModelID` to accept both bare IDs (`deepseek-flash`) and provider-prefixed IDs (`deepseek/deepseek-flash`).
  - Strengthen `session.NewID` to `<YYYYMMDD-HHMMSS>-<8-hex-random>` for collision-resistant, time-sortable unique IDs.
- **Rationale:** Keeps stdout clean for Unix pipelines, preserves 100% session interoperability between headless and TUI modes, and prepares the `--model provider/model` syntax for future multi-provider routing.
- **Revisit If:** We add structured JSON output (`--json`), non-zero exit codes on tool failures, or multiple LLM providers requiring provider-based client dispatch.

---

## Decision 011: Always-On Cache-Preserving Steering Along the Session Chain (No Follow-Up Queue)

- **Date:** 2026-12-18
- **Status:** Accepted (Revised to non-interrupting chain-boundary steering)
- **Context:** Users should be able to steer Euler mid-turn by typing and pressing `Enter` without a separate follow-up queue. However, aborting an in-flight LLM stream (during `[thinking part]` or `[final answer]` token generation) wastes generated tokens and breaks DeepSeek's append-only KV prefix cache, and killing a running tool call abruptly leaves partial side effects.
- **Decision:**
  - Define a single session as an append-only **chain**: `[user message 1, thinking part 1, tool call 1, thinking part 2, tool call 2, ..., final answer 1, user message 2, ..., final answer N]`.
  - Extend `internal/agent` with `RunTurnWithOptions(..., TurnOptions{SteerCh})` and `EventSteerInjected` (keeping `RunTurn` unchanged for headless mode).
  - **No mid-stream or mid-tool interruption:** In-flight LLM streams (`thinking` and `final answer` output) and already-running `bash` calls always finish undisturbed.
  - **Steering checkpoint:** Check `SteerCh` right after tool output is recorded in the chain (and before starting unstarted tool calls in the same batch, synthesizing `"skipped: user steered the conversation"` tool responses so DeepSeek's `tool_calls` ↔ `tool` contract stays intact), or immediately after a final answer completes if steered during output.
  - Keep the TUI prompt input live and editable during turns; pressing `Enter` while busy queues the steering message (displayed as `↳ steering: ...`) until injected cleanly into the chain and committed in blue.
- **Rationale:** Matches Pi/Newton's cache-friendly steering model: maximizes KV prompt-cache hits, keeps the session chain strictly monotonic and coherent, avoids extra cancellation goroutines, and preserves headless mode compatibility.
- **Revisit If:** We later add a Newton-style `bg-jobs` yield mechanism that moves long-running `bash` commands to the background on steer so the post-tool boundary arrives sooner.

---

## Decision 012: Background `bash` Commands (`internal/bgjob`), Auto-Wake, and Double-Bar UI Strip

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Long-running shell commands (builds, servers, benchmarks, sleeps) shouldn't block the entire turn when Euler wants to run them asynchronously. Inspired by Newton's `bg-jobs` extension, Euler needed background command support without adding extra tools beyond `bash`.
- **Decision:**
  - Extend the single `bash` tool schema in `internal/tool/bash.go` with an optional boolean `background` field (default `false`).
  - Isolate background process management in a dedicated `internal/bgjob` package (`Manager`, `Job`): each job runs in its own process group (`Setpgid: true`), streams bounded output (64KB) plus a full log file, and emits completion events on `CompletedCh()`.
  - Batch completed unnotified jobs via `DrainUnnotifiedFinished()` (adopted from Newton's `bg-jobs` lesson) so multiple jobs finishing while Euler is busy wake Euler in **one** clean turn once idle — never colliding with an active `[thinking part]`, `[final answer]`, or open picker.
  - Display currently running background commands in the TUI as **1 trimmed line per job** (`⠋ bg-1 · 3s · <cmd>...`) directly beneath the prompt's bottom horizontal bar (`─`), closed by a single matching horizontal bar (`─`) right above the footer (`─ / input / ─ / bg-1 \n bg-2 / ─ / footer`), disappearing automatically once all jobs finish.
  - Keep headless mode (`-p`) 100% compatible: if a headless turn spawns background jobs, `internal/headless` waits for them, logs completions to `stderr`, automatically wakes Euler to act on their results, emits the final answer to `stdout`, and persists the full session.
- **Rationale:** Keeps the tool surface minimal (`bash` only), gives clear real-time visibility into running background tasks without cluttering the prompt or scrollback, preserves the monotonic session chain, and works identically in interactive and headless modes.
- **Revisit If:** We later want steering to automatically detach/yield an already-running foreground `bash` command into `bgjob.Manager`, or want an interactive `/jobs` picker to inspect/kill running jobs manually.

---

## Decision 013: Extensible `/settings` Menu, `/context` Usage Breakdown, and Post-Turn Auto-Compaction (`prompt/compact.md`)

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Long working sessions accumulate large token contexts. Inspired by Newton/Pi's auto-compaction and context usage meters, Euler needs a persistent `/settings` menu (`auto-compact: true/false`, `auto-compaction-context: 500K` default), an unconditional `>95%` safety ceiling relative to the active model's context window even when soft auto-compaction is disabled, a `/context` command showing occupied vs total context, an editable compaction prompt (`prompt/compact.md`), and minimal compaction output (`-------- compacted -------`).
- **Decision:**
  - Create a dedicated `internal/settings` package persisting settings atomically to `~/.local/share/euler/settings.json` (respecting `$XDG_DATA_HOME` and `EULER_SETTINGS_FILE`), defaulting `auto_compact` to `true` and `auto_compact_tokens` to `500000` (`500K`).
  - Expose `/settings` as an extensible table-driven borderless bottom panel (`internal/tui/settings_picker.go`, `modeSettingsPicker`) with `auto-compact` (`true`/`false`) and `auto-compaction-context` (`100K`, `200K`, `300K`, `500K`, `750K`, `900K`), plus direct shorthands (`/settings auto-compact false`, `/settings auto-compaction-context 750K`).
  - Request `stream_options: {"include_usage": true}` in `internal/llm` to track real DeepSeek `usage.total_tokens`, `prompt_tokens`, and `prompt_cache_hit_tokens` (falling back to a `chars/4` estimate).
  - Expose `/context` (`internal/tui/context_ui.go` + `agent.ContextStats()`) to print a Pi/Newton-style progress meter (color-coded blue `<60%`, amber `60–80%`, red `>=80%`), occupied/total/free tokens, KV cache hit rate, per-category breakdown (`system`, `summary`, `user`, `thinking`, `assistant`, `tools`), and active compaction limits.
  - Enforce an unconditional **`>95%` hard safety ceiling** (`HardAutoCompactLimit() = ContextWindow() * 95 / 100`) derived dynamically from the active model's supported context window so Euler always compacts after a run finishes once usage exceeds `95%`, even when `auto-compact` is set to `false`.
  - Store Newton/Pi's structured summarization prompt in `prompt/compact.md` alongside `prompt/system.md` (loaded at runtime via `internal/config`, overridable via `EULER_COMPACT_PROMPT_FILE`).
  - Run `agent.Compact` strictly **after** a turn completes (never mid-turn, guarding background job wake-ups while compacting): keep ~20K recent tokens starting on a clean `user` message boundary, merge any `<previous-summary>` iteratively, validate against `finish_reason == "length"` or empty output, rebuild the chain with `[system, <compaction-summary>, ack, ...kept]`, persist the session, and display strictly one line: `-------- compacted -------` (on `stderr` in headless mode so `stdout` stays pure final answer).
- **Rationale:** Matches Newton/Pi's proven compaction and context-visibility ergonomics, lets power users exploit the full 1M window safely without overflowing it, preserves KV cache during active turns, and keeps `/settings` cleanly extensible.
- **Revisit If:** We add manual `/compact [instructions]`, file-operation tracking inside summaries, or mid-run context-overflow retry recovery.

---

## Decision 014: `/views` Inner-Chain Display Slider (`default` vs `expanded`) and Shared Slider Component

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Rendering full multi-line thinking text and full bash tool outputs inline for every step makes the terminal noisy during multi-step agentic runs. The user wants 4 inner-chain display views (`Enhanced`, `minimalistic`, `default`, `expanded`) controlled via a `/views` bottom slider (matching `/effort`), controlling how the **inner chain** (thinking steps and `bash` tool calls — never the final `Euler` Markdown answer) is rendered, with a compact 1-line `default` view enabled by default alongside the existing `expanded` view.
- **Options Considered:**
  1. **Duplicate slider drawing logic inside `view_picker.go`:** Fast, but forks geometry, centering, and keyboard legend styling from `effort_picker.go`.
  2. **Extract a shared `internal/tui/slider.go` (`renderSlider`) + persist `view_mode` in `internal/settings`:** Clean reuse for both `/effort` and `/views`, automatic dynamic segment sizing for wider labels (`minimalistic`), and persistent view preference across sessions.
- **Decision:** Option 2.
  - Extract `renderSlider(sliderSpec)` in `internal/tui/slider.go` and power both `/effort` (`effort_picker.go`) and `/views` (`view_picker.go`, alias `/view`) from it.
  - Define the 4 ordered slider stops: `Enhanced`, `minimalistic`, `default`, `expanded`, defaulting to `default` and persisted as `view_mode` in `settings.json` (`internal/settings`).
  - Track thinking elapsed duration on `agent.EventThinkingEnd` so compact thoughts show real duration (`○ Thought for 16.2s (<trimmed preview...>)`).
  - In `default` view:
    - Thinking steps render as 1 trimmed line with a **colorless** `○` (`○ Thought for 16.2s (...)`; live spinner while thinking).
    - `bash` tool calls render as 1 trimmed line (`● Bash (<trimmed command...>)`) with a **green** `●` on exit 0 and **red** `●` on error/timeout (and `[bg-N]` when launched in background).
    - Background job completions render as 1 trimmed line (`● Background bg-N (<trimmed command...>)`) with green/red `●`.
    - Consecutive inner-chain rows stack tightly without blank lines between them, with a single blank line before the final `Euler` Markdown answer.
  - In `expanded` view: preserve the previous verbose rendering (full thinking body with left accent rule, full `Tool call · bash` `$ command` and output box).
  - In `minimalistic` view: collapse an entire contiguous inner-chain run (all thinking steps, `bash` calls, and background completions before the final answer) into **one single line**:
    - While running: uses the live spinner (`⠋`) with live counters, running total elapsed time, and the current trimmed command/thought (`⠋ Thought 2 times, Tool call 1 time · 7.2s, Currently Bash: (go test ./...)` or `Currently Thinking: (...)`), persisting seamlessly across inter-step waits without committing individual lines.
    - When finished (on `EventAnswerStart`, steering boundary, error, or turn done): commits one permanent line prefixed with `▸` (`▸ Thought 2 times, Tool call 1 time · 5.0s`) while retaining every underlying block losslessly in `m.blocks` and session JSON.
  - **Instant Transcript Re-render on View Switch:** Because Euler commits finalized blocks directly into native scrollback, switching views calls `termui.Context.ResetScreen()` (`\x1b[3J\x1b[2J\x1b[H` inside a single `CSI 2026` synchronized frame) and replays `m.blocks` immediately under the new `viewMode`, so every already-visible thinking and `bash` block expands or collapses in place without leaving duplicates in scrollback.
  - `Enhanced` appears on the slider and currently falls back to `default` rendering until its dedicated presentation is designed.
  - Headless mode (`-p`) remains unaffected (`stdout` stays pure final answer, `stderr` trace unchanged, session blocks store full text + duration so resumed sessions render accurately under any active view).
- **Rationale:** Dramatically reduces terminal clutter during tool-heavy runs while keeping full detail one `/views` toggle away, keeps slider rendering modular via `slider.go`, and preserves full session fidelity in persisted JSON regardless of view mode.
- **Revisit If:** When implementing additional inner-chain display modes (see Decision 015 for `Enhanced`).

---

## Decision 015: `Enhanced` View — Background Step-Batch AI Summaries (`prompt/enhanced.md`), Answer Queueing, & Lossless Session Persistence

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Even with compact `default` and collapsed `minimalistic` views, long multi-step turns still leave the user wondering *what Euler actually accomplished so far* without reading raw bash commands or thinking text. The user designed an `Enhanced` view that summarizes every `N` inner-chain steps (default `5`, configurable) via a fast background non-thinking AI call into concise 1-line first-person status updates, queues the final answer if leftover steps remain before `N`, and persists those summaries in sessions so resuming never re-runs the summarizer.
- **Decision:**
  - **Editable Prompt (`prompt/enhanced.md`):** Stored alongside `prompt/system.md` and `prompt/compact.md` (loaded by `internal/config`, overridable via `EULER_ENHANCED_PROMPT_FILE`), instructing the model to emit strictly one short plain-text first-person line without markdown or repetition.
  - **Configurable `/settings`:** Added `enhanced-steps` (`enhanced_steps` in `settings.json`, default `5`, range `1..50`) and `enhanced-model` (`enhanced_model`, default `deepseek-flash`) to `internal/settings` and `internal/tui/settings_picker.go`.
  - **Concurrency-Safe Auxiliary LLM Call (`internal/llm/client.go`, `internal/agent/enhanced.go`):** Added `Client.StreamChatWithOptions` with per-request `ChatOptions{Model, ThinkingEffort}` so `Agent.SummarizeEnhancedBatch` runs concurrently on `enhanced-model` with `thinking: disabled` / `reasoning_effort: none` without mutating the active session model, thinking effort, history, or context token counters.
  - **Turn-Start Activation & Live State Machine (`internal/tui/enhanced_ui.go`):**
    - Activates only on turns that start while `Enhanced` view is active. Earlier turns without saved summaries fall back cleanly to `default` view.
    - While steps run, displays the live minimalistic spinner line underneath any committed `✦ <summary>` lines.
    - Every `N` completed inner-chain steps (`thinking`, `tool_call`, `bg_done`), dispatches a non-blocking background summary call (including the user's prompt and prior turn summaries for continuity). Results are committed strictly in batch sequence order (`flushedSeq`) even if goroutines finish out of order.
    - If `EventAnswerStart` arrives with leftover `< N` unsummarized steps or in-flight batches, queues/buffers the final answer (`Summarizing...`), dispatches the final batch, flushes all `✦` summaries in order, and then prints/commits the queued `Euler` Markdown answer before completing & saving the turn.
  - **Lossless Inline Session Storage (`blockEnhancedSummary` / `"enhanced_summary"`):** Stored inline alongside the original `thinking` and `tool_call` blocks in `session.Block` JSON. `Enhanced` view renders only `✦` summaries for turns that have them (falling back to `default` for earlier turns), `default` and `expanded` skip `enhanced_summary` blocks, and `minimalistic` ignores them in counts — keeping `/resume` instant with zero redundant API calls and all 4 views 100% lossless on `/views` switches.
  - **Headless Mode Compatibility:** Enhanced summaries are presentation-only and never modify `agent.History()`, so headless `-p` and `-s <id>` sessions remain 100% interchangeable with TUI Enhanced sessions.
- **Rationale:** Keeps the main agent loop unblocked and KV-cached while giving human-readable progress narration in real time, preserves exact ordering, guarantees zero redundant summarization calls on `/resume`, and keeps full fidelity across all 4 views.
- **Revisit If:** We later want an explicit `/summarize` backfill command to retroactively generate `Enhanced` summaries for older non-enhanced turns, or want headless `-p` stderr to optionally emit Enhanced progress lines.

---

## Decision 016: Multi-Harness Skill Discovery (`~/.euler/skills` + All Harness Paths) & Progressive Disclosure (`internal/skills`)

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** The user wants Euler to support reusable agent skills using the `agentskills.io` `SKILL.md` standard with `~/.euler/skills` (and `.euler/skills`) as Euler's primary directories (mirroring Claude Code's `~/.claude/skills`), while automatically aggregating and deduplicating skills installed across all other harnesses (Pi, Claude Code, Codex, OpenCode, Antigravity, and universal `.agents/skills`) at startup.
- **Decision:**
  - Create a zero-dependency `internal/skills` package (`skills.go`, `skills_test.go`) that parses `SKILL.md` (and root-level `.md`) YAML frontmatter (`name`, single/quoted/multi-line `>`/`|` `description`, `disable-model-invocation`).
  - Discover skills in strict priority order (project overrides global; Euler native takes precedence), controlled by `/settings import-skills` (`false` default):
    - When `import-skills` is `false` (default): scans only Euler's own paths — project `.euler/skills` (walking up to `.git` root) and global `~/.euler/skills` (overridable via `EULER_SKILLS_DIR`).
    - When `import-skills` is `true`: additionally imports and deduplicates skills across all other harnesses:
      1. **Project roots:** `.agents/skills`, `.pi/skills`, `.claude/skills`, `.opencode/skills`, `.codex/skills`.
      2. **Global roots:** `~/.agents/skills`, `~/.pi/agent/skills`, `~/.claude/skills`, `~/.codex/skills`, `~/.config/opencode/skills`, `~/.gemini/config/skills`.
    - Toggling `import-skills` in `/settings` reloads discovered skills immediately in the TUI and updates the agent's system prompt.
  - Deduplicate strictly by **both** resolved symlink real path (`filepath.EvalSymlinks`) and canonical case-insensitive skill `name` (highest priority wins), then sort alphabetically by name for deterministic KV prefix caching.
  - Inject only compact metadata (`<available_skills>` with `<name>`, `<description>`, `<location>`) into the system prompt at startup (`main.go`), instructing Euler to read `SKILL.md` via `bash` on demand (progressive disclosure) — automatically working in **both** interactive TUI and headless (`-p`) mode.
  - Display the loaded skill count in the startup banner and add `/skills` (alias `/skill`) in `internal/tui/skills_ui.go` to list all discovered skills with their origin badge (`[euler]`, `[pi]`, etc.) or explicitly invoke a skill via `/skills <name> [task]`.
- **Rationale:** Zero duplication across harnesses, immediately unlocks the user's existing skills (`~/.pi/agent/skills`, etc.) inside Euler without copying files, keeps system prompt token cost low via progressive disclosure, preserves KV cache stability via deterministic sorting, and stays 100% compatible with headless mode.
- **Revisit If:** We add a `/skills reload` hot-reload command or a skill enable/disable filter in `/settings`.

---

## Decision 017: `/login` & `/logout` Credential Management (`~/.euler/auth.json`, DeepSeek API Key)

- **Date:** 2026-12-18
- **Status:** Accepted
- **Context:** Previously Euler required `DEEPSEEK_API_KEY` to be exported in the shell before launching, blocking new users who clone and run `./euler` directly. Inspired by Pi's `auth.json` + `/login` flow, users should be able to launch Euler immediately, run `/login`, paste their DeepSeek API key in a masked input, verify it live, and reuse it seamlessly across both TUI and headless (`-p`) sessions.
- **Decision:**
  - Create a dedicated `internal/auth` package storing credentials atomically in `~/.euler/auth.json` (`0700` dir, `0600` file, overridable via `EULER_AUTH_FILE`) using Pi's extensible provider-keyed schema (`{"deepseek": {"type": "api_key", "key": "..."}}`).
  - Resolution precedence: `~/.euler/auth.json` takes priority over `DEEPSEEK_API_KEY` so running `/login` overrides any stale shell env var; `/logout` removes the stored entry and falls back to `DEEPSEEK_API_KEY` if set.
  - Allow `config.Load()` and the interactive TUI to start without a pre-exported `DEEPSEEK_API_KEY` (showing a friendly `run /login` hint in the banner/footer and guarding prompt submission cleanly), while headless mode (`-p`) resolves credentials from `~/.euler/auth.json` or `DEEPSEEK_API_KEY` and fails fast with a clear error if neither is set.
  - Add `EchoMask rune` on `termui.TextInput` so pasted/typed keys render as `•••••••` in the prompt bar.
  - Implement `/login` (extensible provider selector -> masked key prompt -> `0600` atomic save -> async `GET /models` verification) and `/logout` in `internal/tui/login_ui.go`.
- **Rationale:** Zero-friction onboarding for new users, matches Pi's battle-tested `auth.json` pattern, keeps secrets masked in the terminal and `0600` on disk, stays extensible for future providers, and works identically in interactive TUI and headless `-p` modes.
- **Revisit If:** We add multi-provider support (OpenAI, Anthropic, Google, local OpenAI-compatible endpoints) or OAuth login flows.

---

## Decision 018: Multi-Provider, Multi-Protocol `internal/llm` Architecture & Full OpenCode Go Integration

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** The user subscribes to **OpenCode Go** (`OPENCODE_API_KEY`) and wants Euler to support **all 30 OpenCode Go chat models** cleanly without bolting hacks onto the single-provider DeepSeek client. Inspection of Pi's `opencode-go` implementation and live probing of `https://opencode.ai/inference/go/openai/v1/models` revealed 30 `type == "chat"` models across 4 distinct wire protocols (plus 5 `decision` and 3 `embedding` non-chat entries):
  1. **OpenAI Chat Completions** (`/inference/go/openai/v1/chat/completions`, 18 models): `deepseek-v4.1-flash`, `deepseek-v4-pro`, `glm-5.4`, `kimi-k3.1-pro`, `minimax-m4`, etc.
  2. **Anthropic Messages** (`/inference/go/anthropic/v1/messages`, 6 models): `claude-haiku-5-5`, `qwen4-max`, `qwen3.8-max`, `qwen3.8-flash`, `qwen3.7-plus`, `minimax-m3`.
  3. **OpenAI Responses** (`/inference/go/openai/v1/responses`, 5 models): `gpt-6-luna`, `gpt-5.6-luna`, `grok-4.7`, `muse-ember-1.1`, `subq-savant-1.4-free`.
  4. **Google Gemini `generate-content`** (`/inference/go/google/v1beta/models/<id>:streamGenerateContent?alt=sse`, 1 model): `gemini-4-argon`.
  - Every OpenCode Go inference request **requires** `x-opencode-session: <session-id>` (and uses `x-opencode-client: euler`).
  - Anthropic Claude models require signed `thinking` blocks on history replay (`signature_delta`), while Gemini models require `thoughtSignature` preservation on `functionCall` parts across multi-turn tool loops.
- **Decision:**
  - Refactor `internal/llm` into a clean provider registry (`provider.go`) plus 4 isolated per-protocol SSE wire adapters:
    - `api_chat_completions.go` (DeepSeek direct + OpenCode Go `chat-completions`)
    - `api_anthropic.go` (Anthropic Messages: `x-api-key`, `anthropic-version: 2023-06-01`, Claude adaptive thinking + `output_config.effort`, non-Claude `budget_tokens`, `thinking_delta`/`signature_delta`/`input_json_delta`, `tool_use`/`tool_result`)
    - `api_responses.go` (OpenAI Responses: `instructions`, `function_call`/`function_call_output`, `reasoning.{effort,summary}`, `response.reasoning_summary_text.delta`, `response.output_text.delta`, `response.completed` usage + `cached_tokens`)
    - `api_google.go` (Google Gemini `streamGenerateContent?alt=sse`: `x-goog-api-key`, `systemInstruction`, `functionDeclarations`, `thinkingConfig`, `thought`/`thoughtSignature` capture & replay, `functionResponse`, `usageMetadata`)
  - Add `ReasoningSignature` on `llm.Message` and `ThoughtSignature` on `llm.ToolCall` (persisted automatically in session JSON, stripped cleanly on OpenAI Chat Completions wire payloads).
  - Cache per-model `ModelRoute{API, BaseURL}` from `GET /models` (accepting all 4 chat protocols in preference order `chat-completions`, `messages`, `responses`, `generate-content`) with a deterministic fallback `inferOpenCodeGoRoute` so headless `-p` works immediately without a prior `GET /models` round-trip.
  - Keep bare model IDs (e.g., `deepseek-flash`) and `deepseek/...` routed to `ProviderDeepSeek` for 100% backward compatibility; route `opencode-go/<model>` to `ProviderOpenCodeGo` with `x-opencode-client: euler` and `x-opencode-session: <euler-session-id>`.
  - Add `OpenCode Go` (`opencode-go`, `OPENCODE_API_KEY`) to `internal/auth`, `internal/config`, `main.go`, and TUI `/login` & `/logout`.
- **Rationale:** Clean separation of protocol adapters in `internal/llm`, unlocks all 30 OpenCode Go chat models (32 total with DeepSeek direct) with full streaming reasoning, `bash` tool calling, cache token accounting, and session persistence, zero breaking changes to DeepSeek or existing sessions, and identical behavior in interactive TUI and headless (`-p`) modes.
- **Revisit If:** We later add direct first-party Anthropic, OpenAI, or Google provider entries in `/login` (all 4 wire adapters are already reusable as-is!).

---

## Decision 019: Unified `~/.euler/` State Directory & Sticky `default_model` for New Sessions

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Euler previously split persisted user state across `~/.euler/` (`auth.json`, `skills/`) and `~/.local/share/euler/` (`settings.json`, `sessions/`). Additionally, switching models via `/model` persisted to the active session file, but starting a fresh `./euler` process reset back to `deepseek-flash` instead of remembering the user's last-selected model.
- **Decision:**
  - Unify all Euler state under `~/.euler/`:
    - `~/.euler/auth.json` (`EULER_AUTH_FILE`)
    - `~/.euler/settings.json` (`EULER_SETTINGS_FILE`)
    - `~/.euler/sessions/` (`EULER_SESSIONS_DIR`)
    - `~/.euler/skills/` (`EULER_SKILLS_DIR`)
  - Add `default_model` (`Settings.DefaultModel`) to `~/.euler/settings.json`:
    - Updated whenever the user explicitly selects a model via `/model` (picker or `/model <id>`).
    - Applied automatically to every **new session** (fresh `./euler` launch, headless `-p` without `--model`/`-s`, and `/new`), with precedence: `--model` flag → `EULER_MODEL` env var → `settings.json` `default_model` → built-in fallback.
    - **Isolated from `/resume` / `-s`:** Resuming an existing session always restores that session's own saved model (and syncs its context window) without overwriting `default_model`, so subsequent new sessions continue using the user's sticky model.
- **Rationale:** Single predictable `~/.euler/` home directory for all Euler data, seamless sticky model choice across new sessions, and zero leakage between resumed historical sessions and new sessions.
- **Revisit If:** We later add per-project `.euler/settings.json` overrides or sticky thinking effort.

---

## Decision 020: Editable JSON Themes (`~/.euler/themes/*.json`), Batman Theme, & `/settings → themes`

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Euler's TUI colors were previously light/dark adaptive (`lipgloss.AdaptiveColor` + Glamour `DarkStyleConfig`/`LightStyleConfig`) but compiled into `internal/tui/styles.go`. The user wants full freedom to customize theme colors via editable JSON files under `~/.euler/themes/`, a built-in Gotham-noir **`batman`** theme (shades of white/gray on a dark/black terminal with yellow highlights), and theme switching via `/settings` → `themes` → list.
- **Decision:**
  - Create a dedicated `internal/theme` package (`theme.go`, `theme_test.go`) with:
    - `ColorSpec` supporting both fixed hex strings (`"#FACC15"`) and light/dark adaptive pairs (`{"light": "...", "dark": "..."}`), plus `mode` (`"auto"`, `"dark"`, `"light"`).
    - Semantic tokens (`user`, `accent`, `bar_active`, `bar_inactive`, `muted`, `subtle`, `tool`, `success`, `answer_header`, `error`, `answer`, `enhanced_star`, `inline_code`, `heading`, `wordmark`), with partial JSON files cleanly inheriting unspecified tokens from `default`.
    - Built-in `default` (`auto`), single-color monochrome `plain` (`auto`: `#000000` on light / `#FFFFFF` on dark, preserving bold/italic/underline while disabling Chroma syntax colors), dark-mode superhero themes (`batman`, `iron-man`, `spider-man`, `hulk`, `black-panther`), and light-mode superhero themes (`superman`, `captain-america`, `wonder-woman`), all keeping `ℯuler` (`answer_header`) and `✦` (`enhanced_star`) matched.
    - `EnsureBuiltinFiles(~/.euler/themes)` materializes editable JSON files for every built-in theme on startup without ever clobbering user edits; `List()` merges built-ins with every `*.json` file in `~/.euler/themes/`.
  - Persist active theme name (`theme`, default `"default"`) in `~/.euler/settings.json`.
  - Add a `themes` entry to `/settings` (`internal/tui/settings_picker.go`) that opens a borderless bottom themes list sub-panel (`settingsStepThemes`) with live color swatches (`■ ■ ■ ■`), reloads the chosen JSON fresh from disk, updates all Lipgloss + input + Glamour styles, invalidates cached rendered Markdown blocks, and immediately re-renders the current session transcript in place via `rerenderTranscript(ctx)`.
- **Rationale:** Clean separation of theme schema/discovery (`internal/theme`) from TUI style application (`internal/tui/styles.go`, `markdown.go`), zero changes to the default light/dark experience unless switched, instant edit-and-reload workflow via `~/.euler/themes/*.json`, and seamless integration inside `/settings`.
- **Revisit If:** We later add automatic filesystem watching (`fsnotify`) for live hot-reload while editing a theme JSON file.

---

## Decision 021: Cumulative Session `$` Cost Tracking & Footer Display (Pi-Compatible Formula)

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Users want real-time visibility into session spend in USD right in Euler's bottom footer (similar to Pi's `$0.012` footer readout), accurately accounting for prompt caching (cache reads + Anthropic cache writes), long-context pricing tiers, and multi-provider models (DeepSeek direct + all 30 OpenCode Go models).
- **Decision:**
  - Add `internal/llm/cost.go` implementing Pi's exact `CalculateCost` formula (`uncachedInput*input + cacheRead*cacheRead + cacheWrite*cacheWrite + output*output` per 1M tokens, honoring context-size tier overrides) and `FormatCost` (`$%.3f`).
  - Parse live per-model `cost.text.{input,output,cache,overrides}` directly from OpenCode Go's `GET /models` response and cache in `Client.modelCosts`, with a complete built-in fallback pricing table (`DefaultModelCost`) for DeepSeek direct and all 30 OpenCode Go models so headless `-p` and pre-`/models` runs are immediately accurate.
  - Capture Anthropic `cache_creation_input_tokens` into `Usage.PromptCacheWriteTokens` in `api_anthropic.go`.
  - Track cumulative `sessionCostUSD` (mutex-protected) in `agent.Agent` across every LLM call in the session (main turn loop, auto-compaction, and background Enhanced summaries), never resetting on compaction, resetting on `/new`, and persisting `cost_usd` in session JSON across TUI `/resume` and headless `-s`.
  - Display `· $0.000` in Euler's bottom footer (`internal/tui/app.go`) and in `/context` (`internal/tui/context_ui.go`).
- **Rationale:** Exact token-accurate cost accounting matching Pi across all 4 protocols and both providers, thread-safe across background Enhanced summary calls, persisted losslessly per session, and cleanly visible in the footer without visual clutter.
- **Revisit If:** We later add token counters (`↑in ↓out`) or context percentage inline in the footer alongside `$ cost`.

---

## Decision 022: Sign in with ChatGPT (Plus / Pro OAuth 2.0 + OIDC) Integration (`internal/chatgpt`)

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** The user provided a verified standalone Go package (`Euler-ChatGPT-OAuth.zip`) implementing OpenAI's official "Sign in with ChatGPT" (SIWC) OAuth 2.0 + OIDC Dynamic Client Registration flow (`auth.openai.com` + `api.openai.com/v1/responses`) so ChatGPT Plus/Pro subscribers can use their subscription models inside Euler without an OpenAI API key.
- **Decision:**
  - Integrate the package cleanly as `internal/chatgpt` (`login.go`, `store.go`, `api.go`, `storage_unix.go`, `storage_windows.go`, `login_test.go`), unifying credential storage under `~/.euler/chatgpt/` (`0700` private dir, `0600` atomic profile files, `EULER_CHATGPT_DIR` override, Windows DPAPI, `flock` locking for rotated refresh tokens, full RS256 OIDC ID token & `chatgpt.tokens.use.direct` plan scope verification).
  - Support **both** automatic `127.0.0.1:<port>/auth/callback` browser redirects (local desktop) **and** manual callback URL paste (`LoginWithManualCallback`) running through the exact same `state`/`code`/`client_id`/`iss` validator so `/login chatgpt` works seamlessly on remote SSH Linux servers as well.
  - Extend `llm.ProviderConfig` cleanly with optional `DefaultAPI`, `DisableStore`, `HasAuth`, `TokenSource`, and `ListModelsFunc` hooks — registering `ProviderChatGPT` (`chatgpt/<slug>`) on Euler's existing `api_responses.go` SSE adapter (`store: false`, streaming reasoning summaries, `bash` tool calling, auto-refreshing OAuth tokens, and native `max` effort pass-through using `/v1/models` `supported_reasoning_levels`).
  - Add **ChatGPT (Plus / Pro)** to `/login` & `/logout` (`internal/tui/login_ui.go`) and wire it into `main.go` so authenticated `chatgpt/*` models work identically in interactive TUI and headless (`-p`) modes.
- **Rationale:** Clean separation of OAuth lifecycle (`internal/chatgpt`) from multi-provider SSE streaming (`internal/llm/api_responses.go`), zero duplicated SSE/tool-loop code, strict OIDC/PKCE security, full SSH + local browser ergonomics, and 100% compatibility with headless `-p` and `/resume`.
- **Revisit If:** We later expose multi-profile switching (`/login chatgpt <profile>`) inside the TUI.

---

## Decision 023: Local Model Catalog (`~/.euler/models.json`), `euler update --models`, & `euler --list-models`

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** As providers release new models, users want an explicit CLI command (`euler update --models`) to refresh Euler's local model catalog on demand, and a `pi --list-models`-compatible CLI table (`euler --list-models [filter]`) to inspect all available models, providers, context windows, max output limits, thinking support, and image support.
- **Decision:**
  - Add `internal/llm/catalog.go` persisting the refreshed catalog atomically (`0600`) to `~/.euler/models.json` (`EULER_MODELS_FILE` override), sorted by `(provider, model)`.
  - Extend `ModelInfo` with `MaxOutputTokens`, `SupportsThinking`, and `SupportsImages` populated live from DeepSeek `/models`, OpenCode Go `/models`, and ChatGPT `/v1/models`.
  - Add `euler update --models` to fetch live models across every authenticated provider, persist `~/.euler/models.json`, and print a concise per-provider count summary.
  - Add `euler --list-models [filter]` to print Pi's exact 6-column table (`provider`, `model`, `context`, `max-out`, `thinking`, `images`) from `~/.euler/models.json` (auto-fetching once if the cache doesn't exist yet).
  - Seed `Client` routes/pricing and TUI initial `/model` entries from `~/.euler/models.json` on startup, and skip live `/models` network calls on startup whenever `~/.euler/models.json` is already populated (only fetching live on first-ever launch, after `/login`, or when the user explicitly runs `euler update --models`).
- **Rationale:** Zero stale hardcoded model lists when providers add new models, instant offline `--list-models` & frame-0 TUI `/model` population, exact parity with `pi --list-models`, and unified storage under `~/.euler/`.
- **Revisit If:** We later add automatic catalog TTL staleness notices.

---

## Decision 024: User-Defined Custom & Local Model Providers (`~/.euler/providers.json`, Pi-Compatible Schema)

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Users run local/LAN inference servers (vLLM, Ollama, llama.cpp, LM Studio) alongside cloud providers and already maintain Pi-style provider JSON definitions (e.g., `~/.pi/agent/models.json` with `baseUrl`, `api`, `apiKey`, `compat`, `models`, `thinkingLevelMap`, `samplingParamsByThinkingLevel`, `contextWindow`, `maxTokens`, `cost`). Because `~/.euler/models.json` is an auto-refreshed cache overwritten by `euler update --models`, user-defined custom providers need a clean, separate, never-overwritten config file.
- **Decision:**
  - Add `internal/llm/custom_providers.go` loading `~/.euler/providers.json` (`EULER_PROVIDERS_FILE` override) using Pi's `providers` JSON schema so configs can be copied verbatim.
  - Support all 4 existing Euler wire protocols via friendly aliases (`openai-completions`/`chat-completions`, `openai-responses`/`responses`, `anthropic-messages`/`messages`, `google-generative-ai`/`generate-content`), optional `$ENV_VAR`/`${ENV_VAR}` expansion in `apiKey`, and auth-less local endpoints (`ProviderConfig.AllowNoAuth`, omitting empty auth headers).
  - Support both **inline `models`** (immediately available in `/model`, `--list-models`, `--model`, and `-p` with per-model `contextWindow`, `maxTokens`, `reasoning`, `cost`, `compat.supportsReasoningEffort`, `thinkingLevelMap`, and `samplingParamsByThinkingLevel` top-level JSON merges like vLLM's `chat_template_kwargs`) and **omitted `models`** (auto-discovered via `GET <baseUrl>/models` on `euler update --models`).
  - Reconcile `~/.euler/providers.json` over `~/.euler/models.json` at startup via `MergeCustomModels` so edits/additions/removals in `providers.json` take effect immediately on next launch without overwriting `providers.json`, and also skip redundant `/models` fetches when opening `/model` once the catalog is cached.
- **Rationale:** Clean separation between user config (`providers.json`) and provider cache (`models.json`), zero-friction Pi schema compatibility, full support for local vLLM/Ollama quirks (auth-less endpoints, `chat_template_kwargs`, non-reasoning models), and seamless operation across TUI, `--list-models`, `update --models`, and headless `-p`.
- **Revisit If:** We later add an interactive `/providers` editor inside the TUI.

---

## Decision 025: Project Context Discovery (`EULER.md` / `AGENTS.md` / `CLAUDE.md`) & Cache-Safe Refresh Lifecycle (`internal/projectctx`)

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Projects store persistent repository instructions in `EULER.md`, `AGENTS.md`, or `CLAUDE.md`. Injecting them into message `[0]` (`system`) right after `prompt/system.md` keeps them prefix-cached across turns, while re-reading them on every turn would bust the KV cache whenever the file is edited mid-session. Conversely, never re-reading them after compaction risks carrying stale pre-edit instructions forward once the turns that edited the file have been compacted away.
- **Decision:**
  - Create `internal/projectctx` (`context.go`, `context_test.go`) to discover instruction files from `~/.euler/` and every ancestor directory walking up from `cwd` to `/` (ordered outermost → `cwd`), taking at most one file per directory in priority order (`EULER.md`, `EULER.MD`, `AGENTS.override.md`, `AGENTS.md`, `AGENTS.MD`, `CLAUDE.md`, `CLAUDE.MD`), deduplicated by symlink realpath with linked git-worktree shadowing.
  - Format discovered files into `<project_context><project_instructions path="...">...</project_instructions></project_context>` placed immediately after `prompt/system.md` (before `<available_skills>`) in both interactive TUI and headless (`-p`) modes.
  - Add a pure, thread-safe `Agent.SetSystemPromptBuilder(fn func() string)` hook invoked **only** at cache-reset boundaries: `Agent.Reset()` (`/new`) and `Agent.Compact()` (post-compaction). Normal turns leave `history[0]` untouched so KV prefix caching stays 100% intact.
  - Display loaded context file indicator (`· AGENTS.md` or `· N context files`) in the TUI startup banner (`internal/tui/render_blocks.go`).
- **Rationale:** Matches Pi's proven ancestor discovery and `<project_context>` structure while adding Euler's `EULER.md` precedence and solving the post-compaction staleness gap cleanly without ever invalidating mid-session KV caches.
- **Revisit If:** We later add a `--no-context-files` CLI flag or an explicit `/reload` slash command.

---

## Decision 026: Unlimited Agent Tool Loop & OpenAI Responses / ChatGPT Prompt Cache Reuse

- **Date:** 2026-12-19
- **Status:** Accepted
- **Context:** Two issues surfaced during real multi-step coding sessions on `chatgpt/gpt-6.3-astra`:
  1. Euler's hardcoded `const maxIterations = 25` in `internal/agent/agent.go` prematurely aborted valid long-horizon `bash` turns.
  2. OpenAI Responses / ChatGPT Plus OAuth calls reported `0` cached prompt tokens (`cached_tokens: 0`) and `/context` suppressed `cache hit 0%` entirely. Inspecting Pi's `openai-codex-responses` adapter revealed that GPT-6.2+ / GPT-6.3 appends top-level `instructions` *after* `input` (breaking prefix cache reuse across turns) and requires `prompt_cache_key` + `session_id` for replica affinity.
- **Decision:**
  - Remove the hardcoded 25-iteration loop cap from `Agent.RunTurnWithOptions` (loop runs until final answer or explicit `Esc` / `context.Context` cancellation, matching Pi).
  - Update `internal/llm/api_responses.go` to place system messages in a leading `{"role": "developer", "content": ...}` input item instead of top-level `instructions`, attach `prompt_cache_key` (clamped to 64 chars) + `session_id` header, handle `"response.done"` alongside `"response.completed"` / `"response.incomplete"`, and capture `cache_write_tokens`.
  - Update `/context` (`internal/tui/context_ui.go`) to display `· cache hit X%` whenever `LastPromptTokens > 0` (including `0%` on cold first turns).
- **Rationale:** Verified live on `chatgpt/gpt-6.3-astra`: Turn 2 jumped from `0%` to `99.0%` prompt cache hit (`2005 / 2026` cached tokens), and complex multi-step tasks are no longer aborted at 25 `bash` calls.
- **Revisit If:** We later add an optional `/settings` circuit-breaker limit for unattended headless runs.

## Decision 027: Opt-in Euler Ultra orchestration and persistent state

- **Context:** One developer conversation needs to coordinate concurrent tasks and resumable workers without changing classic Euler.
- **Options:** Modify every classic session; use an external harness; isolate an opt-in runtime while sharing Euler provider, skills and terminal primitives.
- **Decision:** Use `euler ultra`, separate agent contexts and one local runtime. Use bbolt for transactional, single-writer state in a private directory, not concurrently mutated shared JSONL. Default to the OpenCode Go catalog ID `opencode-go/deepseek-v4.1-flash` at high effort for this test cycle. Keep the Leader out of the shell and the database authoritative for ownership and waits.
- **Rationale:** Existing users keep their flags and state. Disjoint tasks can run simultaneously without two writers updating one session. An offline planner can verify the runtime without model credentials.
- **Revisit if:** multiple daemon hosts need to share state, per-turn database costs grow large, or Classic and Ultra need interoperable histories.

## Decision 028: Switch transcripts, not runtimes

- **Context:** Developers need to observe and steer one agent without interrupting other assignments.
- **Options:** A separate dashboard per agent, or an inline selector under Euler's existing prompt.
- **Decision:** An Ultra-only `termui.Program` with a passive tree, `/agent-view` picker, addressed input and independent drafts. Switching attachment is client-side.
- **Rationale:** Preserve the familiar terminal and native input behavior while keeping the Leader available. Agent messages should never go to whichever session happens to be focused when a response arrives.
- **Revisit if:** large trees, scrollback replay or terminal bandwidth justify an incremental event stream or alternative client.

## Decision 029: Durable groups with one active worker per session

- **Context:** The Leader must answer while independent agents collaborate, ask questions or wait for equipment.
- **Options:** Shared transcript, direct nested agent calls, or a durable inbox and independent per-session workers.
- **Decision:** Serialize each agent's work via its own inbox, run distinct agents in parallel, and store questions, task evidence, handoffs and knowledge separately from model history. Expose role-specific tools; coordinate shell use through central path/host leases. Use local Linux process groups, Landlock and syscall restrictions; do not consider these a general untrusted-code VM.
- **Rationale:** A single owner can consolidate a group without being on every communication path. Processes are disposable; ambiguous interrupted work must not be replayed automatically.
- **Revisit if:** interrupted operations need a separate resumable job supervisor, or coordination must extend to non-Euler processes or other operating systems.

Always build code cleanly, modularly, and with proper architecture and separation of concerns. Never simply bolt on a feature because I asked for it. If you can’t find an easy way to build it naturally, and you'd recommend a refactor to make the whole thing cleanly, stop your work ahead of time and say so.

---

# Euler — Personal AI Harness

`AGENTS.md` is the single point of entrypoint and architectural reference for **Euler**, a personal AI terminal harness written in Go. Always keep this file updated whenever architecture, UI, tools, models, or conventions change.

## Overview

Euler is a Go TUI harness that connects to the DeepSeek Chat Completions API (with thinking mode enabled) and executes a streamlined agentic loop:

```text
User prompt (blue)
  -> [Thinking ...]
  -> [Tool call · bash]
  -> [Thinking again ...]
  -> [Final answer]
```

## Quick Start

Ensure `DEEPSEEK_API_KEY` is exported in your environment (already configured in `~/.bashrc`):

```bash
source ~/.bashrc
cd /root/workspace/euler
go build -o euler .
./euler
```

Or run directly without building:

```bash
go run .
```

### CLI Flags & Headless Mode

Euler supports both the interactive TUI and non-interactive headless execution:

```bash
# Interactive TUI (default)
./euler
./euler --model deepseek/deepseek-v4-pro
./euler -s <session-id>

# Headless mode (streams final answer to stdout, session ID & tool trace to stderr)
./euler --model deepseek/deepseek-flash -p "summarize this repo"
./euler -s <session-id> -p "follow-up question"
echo "list go files" | ./euler -p -
```

| Flag | Alias | Description |
| --- | --- | --- |
| `--model <id>` | `-m` | Override model ID (accepts bare `deepseek-flash` or provider-prefixed `deepseek/deepseek-flash`). |
| `--effort <lvl>` | `-e` | Override thinking effort (`off`, `low`, `medium`, `high`, `xhigh`, `max`). |
| `--prompt <text>` | `-p` | Run in headless mode without a TTY (pass `-` to read prompt from stdin). |
| `--session <id>` | `-s` | Resume an existing saved session by exact ID or unambiguous prefix (works in both headless and TUI modes). |
| `--list-models [filter]` | — | Print the model catalog table (`provider`, `model`, `context`, `max-out`, `thinking`, `images`) matching `pi --list-models`. |
| `update --models` | — | Refresh `~/.euler/models.json` from every authenticated provider (DeepSeek, OpenCode Go, ChatGPT, and `~/.euler/providers.json`). |
| `ultra [subcommand]` | — | Launch or control **Euler Ultra** (`euler ultra`, `euler ultra -p "..."`, `euler ultra status --json`, `euler ultra --reset`, `euler ultra stop`, `euler ultra reconcile <job> --confirmed-stopped`, `euler ultra --help`). |

### Environment Variables

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `DEEPSEEK_API_KEY` | No* | — | DeepSeek API bearer token (optional if configured via `/login deepseek` in `~/.euler/auth.json`). |
| `DEEPSEEK_BASE_URL` | No | `https://api.deepseek.com` | Base URL for the OpenAI-compatible DeepSeek API. |
| `OPENCODE_API_KEY` | No* | — | OpenCode Go API key (optional if configured via `/login opencode-go` in `~/.euler/auth.json`); unlocks all 30 `opencode-go/*` chat models across all 4 wire protocols. |
| `OPENCODE_GO_BASE_URL` | No | `https://opencode.ai/inference/go/openai/v1` | Base URL for OpenCode Go's OpenAI-compatible endpoint (Anthropic/Google sub-endpoints are auto-discovered via `GET /models` or derived automatically). |
| `EULER_MODEL` | No | `deepseek-flash` | Model ID to request (e.g., `deepseek-flash`, `deepseek-v4-pro`). Switchable at runtime via `/model`. |
| `EULER_THINKING` | No | `high` | Default reasoning effort (`off`, `low`, `medium`, `high`, `xhigh`, `max`). Switchable at runtime via `/effort` or `/model`. |
| `EULER_AUTH_FILE` | No | `~/.euler/auth.json` | Optional path to override the `0600` JSON credential store written by `/login`. |
| `EULER_MODELS_FILE` | No | `~/.euler/models.json` | Cached model catalog written by `euler update --models` and read by `euler --list-models` & startup. |
| `EULER_PROVIDERS_FILE` | No | `~/.euler/providers.json` | User-owned custom/local provider definitions (Pi-compatible `providers` JSON schema for vLLM, Ollama, llama.cpp, etc.; never overwritten by `update --models`). |
| `EULER_CHATGPT_DIR` | No | `~/.euler/chatgpt` | Directory storing private `0700`/`0600` Sign-in-with-ChatGPT OAuth profile & rotated refresh tokens. |
| `EULER_SESSIONS_DIR` | No | `~/.euler/sessions` | Directory where JSON session files are persisted. |
| `EULER_SETTINGS_FILE` | No | `~/.euler/settings.json` | JSON file storing persistent `/settings` preferences, sticky `default_model`, and active `theme`. |
| `EULER_THEMES_DIR` | No | `~/.euler/themes` | Directory storing editable JSON color themes (`default`, `plain`, `batman`, `iron-man`, `spider-man`, `hulk`, `black-panther`, `superman`, `captain-america`, `wonder-woman`, plus any custom `*.json`). |
| `EULER_SKILLS_DIR` | No | `~/.euler/skills` | Optional path to override Euler's primary global skills directory. |
| `EULER_SYSTEM_PROMPT_FILE` | No | `prompt/system.md` | Optional path to override the system prompt file (checked in CWD, then next to the `euler` binary). |
| `EULER_COMPACT_PROMPT_FILE` | No | `prompt/compact.md` | Optional path to override the auto-compaction prompt file (checked in CWD, then next to the `euler` binary). |
| `EULER_ENHANCED_PROMPT_FILE` | No | `prompt/enhanced.md` | Optional path to override the Enhanced-view 1-line summary prompt file (checked in CWD, then next to the `euler` binary). |
| `EULER_ULTRA_DIR` | No | `~/.euler/ultra` | Private per-user state directory for the Euler Ultra daemon (`ultra.db`, Unix socket, `policies.json`). |

## Project Structure

```text
/root/workspace/euler/
├── README.md                  # Public project overview, quick start, CLI, & slash commands
├── AGENTS.md                  # Single point of entrypoint & living architecture doc
├── ARCHITECTURE.md            # Euler Ultra multi-agent architecture & invariants specification
├── doc/
│   ├── design.md              # Numbered architectural & design decisions log (incl. Decisions 027–029 for Ultra)
│   └── ultra-testing.md       # Testing guide & isolation conventions for Euler Ultra
├── prompt/
│   ├── system.md              # Editable Markdown system prompt loaded at runtime
│   ├── compact.md             # Editable Markdown auto-compaction prompt (Newton/Pi structured summary format)
│   └── enhanced.md            # Editable Markdown prompt for Enhanced-view background 1-line status summaries
├── go.mod / go.sum            # Go module definition (Go 1.27+, x/term, Lipgloss, Glamour, bbolt)
├── main.go                    # Entrypoint: parses CLI flags, loads config/store, runs headless or termui TUI
├── main_test.go               # Unit tests for CLI flag parsing
├── ultra.go                   # `euler ultra` CLI subcommand & private Unix-socket daemon launcher
├── ultra_test.go              # Unit tests for `euler ultra` CLI flags & daemon wiring
└── internal/
    ├── auth/
    │   ├── store.go           # Atomic 0600 JSON credential store (~/.euler/auth.json) & env fallback resolver
    │   └── store_test.go      # Unit tests for credential save, 0600 perms, masking, env fallback, & delete
    ├── chatgpt/
    │   ├── login.go           # OpenAI SIWC OAuth 2.0 PKCE + OIDC dynamic registration, refresh, & logout (loopback + SSH paste)
    │   ├── store.go           # Private ~/.euler/chatgpt/ profile store (`0700`/`0600`, flock locking, UUID host-id)
    │   ├── api.go             # ChatGPT Plus/Pro `/v1/models` catalog & Responses helper
    │   ├── storage_*.go       # Platform credential protection (Unix 0700 non-symlink check / Windows DPAPI)
    │   └── login_test.go      # Simulated OIDC/OAuth/PKCE/refresh/revocation & remote SSH callback tests
    ├── config/
    │   ├── config.go          # Env config loader & runtime prompt/system.md loader
    │   └── config_test.go     # Unit tests for prompt/system.md and env override loading
    ├── llm/
    │   ├── types.go                 # Request/response, tool schema, reasoning/thought signatures, usage/cache, & SSE types
    │   ├── catalog.go               # Local `~/.euler/models.json` catalog store & Pi-compatible `--list-models` table formatter
    │   ├── custom_providers.go      # User-owned `~/.euler/providers.json` loader (Pi-compatible schema for vLLM/Ollama/local models)
    │   ├── custom_providers_test.go # Unit tests for custom providers, wire options, auth-less streaming, & catalog merge
    │   ├── cost.go                  # Per-model USD pricing parser (live /models + fallbacks), tiered cost calculator, & `$0.000` formatter
    │   ├── provider.go              # Multi-provider registry (`deepseek`, `opencode-go`, `chatgpt`), dynamic OAuth hooks, & routing
    │   ├── client.go                # Multi-provider client, dynamic `GET /models` route cache, & protocol dispatcher
    │   ├── sse.go                   # Unbounded `bufio.Reader` SSE `data:` line reader shared across all 4 wire adapters
    │   ├── api_chat_completions.go  # OpenAI / DeepSeek Chat Completions SSE wire adapter
    │   ├── api_anthropic.go         # Anthropic Messages SSE wire adapter (Claude adaptive thinking, Qwen/MiniMax budgets, tool_use)
    │   ├── api_responses.go         # OpenAI Responses SSE wire adapter (GPT-6/5.6 Luna, Grok 4.7, function_call)
    │   ├── api_google.go            # Google Gemini `streamGenerateContent?alt=sse` wire adapter (Gemini 4 Argon + thoughtSignature)
    │   └── client_test.go           # Unit tests across all 4 wire protocols, signatures, routing, usage/cache, & /models discovery
    ├── tool/
    │   ├── bash.go            # Single tool definition (`bash` with optional `background: bool`) & foreground executor
    │   └── bash_test.go       # Unit tests for argument parsing (command + background) & execution
    ├── bgjob/
    │   ├── manager.go         # Process-group background bash manager, log capture, completion channel & batched drain
    │   └── manager_test.go    # Unit tests for background job lifecycle & batched completion drain
    ├── agent/
    │   ├── agent.go           # Turn loop, chain history, steering, background dispatch, wake-up prompt, error rollback
    │   ├── compact.go         # Post-turn context compaction (cut-point preservation, iterative summary, prompt/compact.md)
    │   ├── enhanced.go        # Background non-thinking step-batch summarizer for Enhanced view (prompt/enhanced.md)
    │   ├── compact_test.go    # Unit tests for token-threshold triggering, chain compaction, & summary merging
    │   ├── enhanced_test.go   # Unit tests for non-thinking model-override batch summarization & sanitization
    │   └── agent_test.go      # Unit + steering + background + opt-in live DeepSeek multi-turn E2E test
    ├── session/
    │   ├── store.go           # Atomic JSON-per-session persistence (save, load, prefix match, list)
    │   └── store_test.go      # Unit tests for session store persistence and sorting
    ├── settings/
    │   ├── settings.go        # Atomic JSON user settings in ~/.euler/settings.json (`default_model`, `theme`, `auto-compact`, `auto-compaction-context`, `view_mode`, `enhanced-steps`, `enhanced-model`, `import-skills`, `handoff-visible`)
    │   └── settings_test.go   # Unit tests for settings defaults, save/load, view mode, enhanced settings, and parsing
    ├── theme/
    │   ├── theme.go           # Editable ~/.euler/themes/*.json loader, adaptive/fixed ColorSpec, & built-ins (`default`, `plain`, dark/light superhero themes)
    │   └── theme_test.go      # Unit tests for ColorSpec JSON, built-in seeding, partial custom overrides, & theme listing
    ├── skills/
    │   ├── skills.go          # Multi-harness SKILL.md discovery (~/.euler/skills + .agents/pi/claude/codex/opencode/antigravity), deduplication, & progressive-disclosure prompt formatter
    │   └── skills_test.go     # Unit tests for priority, symlink/name deduplication, YAML frontmatter, & prompt formatting
    ├── projectctx/
    │   ├── context.go         # Project/global instruction file discovery (EULER.md, AGENTS.override.md, AGENTS.md, CLAUDE.md) & <project_context> formatter
    │   └── context_test.go    # Unit tests for filename precedence, ancestor ordering, symlink dedup, & formatting
    ├── headless/
    │   ├── runner.go          # Non-interactive (-p) runner: stdout answer, stderr trace/session ID, session save/resume
    │   └── runner_test.go     # Unit tests for headless runs, model prefix normalization, and -s resume
    ├── termui/
    │   ├── ansi.go            # ANSI-aware trailing-space trimmer (clean copy-paste & wrap safety)
    │   ├── key.go             # Raw-mode CSI/SS3/UTF-8/Kitty & bracketed-paste key decoder
    │   ├── input.go           # UTF-8 word-wrapping text input widget with readline editing, vertical nav, & paste chips
    │   ├── renderer.go        # Synchronized (CSI 2026) differential inline renderer + scrollback commits
    │   ├── app.go             # Raw-mode TTY event loop (SIGWINCH, tick timer, coalesced async events)
    │   └── *_test.go          # Unit tests for key decoding, text input, and differential renderer
    └── tui/
        ├── styles.go          # Theme-driven Lipgloss adaptive/custom color palette & block styles
        ├── markdown.go        # Theme-aware cached Glamour Markdown renderer (compact theme + inline code + live fence closing)
        ├── render_blocks.go   # Transcript block formatting for live preview and scrollback commit
        ├── commands.go        # Unified slash-command registry, alias matching, and live auto-suggest list
        ├── login_ui.go        # Bottom borderless /login & /logout flow (provider selector + masked API key + live verify)
        ├── model_picker.go    # Bottom borderless searchable /model picker (max 5 visible, scrolling, effort toggle)
        ├── slider.go          # Shared horizontal multi-stop interactive slider widget (used by /effort and /views)
        ├── effort_picker.go   # Bottom interactive /effort 6-stop slider (off..max, red for xhigh/max)
        ├── view_picker.go     # Bottom interactive /views 4-stop slider (Enhanced, minimalistic, default, expanded)
        ├── enhanced_ui.go     # Enhanced view background batch dispatcher, ordered ✦ flush, and final-answer queueing
        ├── skills_ui.go       # /skills list & explicit /skills <name> [task] invocation
        ├── context_ui.go      # /context occupied vs total progress bar, KV cache hit rate, & token breakdown
        ├── settings_picker.go # Bottom extensible /settings panel (`auto-compact`, `auto-compaction-context`, `enhanced-steps`, `enhanced-model`, `import-skills`, `themes` sub-list)
        ├── session_ui.go      # Session auto-save, bottom borderless /resume picker, and scrollback restoration
        ├── app.go             # Euler TUI controller (uiMode state machine, live streaming + scrollback commits)
        └── app_test.go        # View, scrollback commit, /model, /effort, /views, /resume, /q, auto-suggest, and Markdown tests
    └── ultra/                 # Opt-in Euler Ultra multi-agent runtime (`euler ultra`, developed on branch `feature/ultra`)
        ├── contract.go        # Core domain types: Agent, Thread, Question, Group, BoardEntry, Lease, Job, Snapshot
        ├── store.go           # Atomic transactional bbolt persistence (`~/.euler/ultra/ultra.db`)
        ├── daemon.go          # Private Unix-socket daemon (`0700`/`0600`) & client RPC transport
        ├── policy.go          # Role/model/effort policy loader (`~/.euler/ultra/policies.json` + CLI overrides)
        ├── model.go           # Multi-provider planner reusing `internal/llm`, `internal/auth`, `internal/chatgpt`, `~/.euler/models.json`, `~/.euler/providers.json` + live USD cost & KV cache tracking
        ├── engine.go          # Control-plane RPC dispatcher (`status`, `prompt`, `model`, `effort`, `answer`, `reconcile`, etc.) & background job lifecycle
        ├── worker.go          # Per-agent execution loop, edit-reservation lifecycle, & delegation wakeup
        ├── instructions.go    # Role system-prompt builder reusing `internal/projectctx` (`<project_context>`) & `internal/skills` (`<available_skills>`)
        ├── tools.go           # Role-scoped tool definitions (Leader has no shell; Seniors/Juniors get confined shell & board/delegation tools)
        ├── collaboration.go   # Delegation, peer messaging, board publish, memory search, skill & project-context discovery
        ├── shell.go           # Direct `bash -c` executor (unrestricted, matching Classic Euler) & remote CLI runner with process-group leases & bounded output
        ├── binding.go         # Authoritative checkout/branch/inode pinning & stale-branch reset on delegation reassignment
        ├── phase.go           # Hybrid per-repo edit reservations preventing concurrent overlapping edits
        ├── validation.go      # Versioned `build`/`pass`/`fail` claim verification on board publish & Senior finish
        ├── knowledge.go       # Evidence capture on Senior finish & historical memory lookup
        ├── lease.go           # Distributed lease management for active agents and jobs
        ├── reconcile.go       # Operator reconciliation (`euler ultra reconcile <job> --confirmed-stopped`)
        ├── live.go            # Live streaming event fan-out from daemon to attached TUI clients
        ├── tui.go             # Ultra `termui.Program` controller, slash command dispatch, & agent focus switching
        ├── tui_render.go      # Startup banner (project context + skills badges), transcript rendering, & live chrome
        ├── tui_tree.go        # Interactive `/agent-view` hierarchy tree & status sidebar under the prompt bar
        ├── tui_parity.go      # Classic Euler parity: active `~/.euler/themes/*.json` + `/theme`, right-aligned `$cost · provider/model:effort` footer, `/views`, `/model`, `/effort`, `/context`, `/skills`
        └── *_test.go          # Unit & integration tests for every Ultra subsystem (isolated `EULER_ULTRA_DIR` & mock remote execution)
```

## Harness Specification

### System, Compaction & Enhanced Prompts
Stored in `prompt/system.md`, `prompt/compact.md`, and `prompt/enhanced.md` and loaded at runtime by `internal/config/config.go`:
- Resolution order: `EULER_SYSTEM_PROMPT_FILE` / `EULER_COMPACT_PROMPT_FILE` / `EULER_ENHANCED_PROMPT_FILE` (explicit override, fails fast if missing) -> `./prompt/<file>` (current working directory) -> `<binary-dir>/prompt/<file>` (works even when running `euler` from other workspaces) -> built-in fallback constants.
- `prompt/system.md` identifies the assistant as **Euler** and describes `bash` (including `background: true`).
- `prompt/compact.md` holds Newton/Pi's structured checkpoint summarization prompt used during auto-compaction.
- `prompt/enhanced.md` instructs the fast non-thinking background summarizer used by the `Enhanced` view to emit concise 1-line first-person status updates. Edit any prompt file directly without rebuilding.

### Project Context (`internal/projectctx`)
Euler automatically discovers global (`~/.euler/`) and project/ancestor instruction files (walking from outermost ancestor down to `cwd`) and injects them as `<project_context>` immediately after `prompt/system.md` (and before `<available_skills>`) in both interactive TUI and headless (`-p`) modes:
- **Per-directory priority (first match wins):** `EULER.md` → `EULER.MD` → `AGENTS.override.md` → `AGENTS.md` → `AGENTS.MD` → `CLAUDE.md` → `CLAUDE.MD`.
- Deduplicates by canonical real path (symlinks) and shadows the main repo's root instruction file when running inside a nested linked git worktree that has its own copy.
- **KV-Cache-Safe Refresh Lifecycle:** Message `[0]` stays frozen during normal turns so the LLM KV prefix cache stays warm; `projectctx.Discover` re-reads fresh files from disk only on `/new` (`Agent.Reset()`) and right after compaction (`Agent.Compact()`), when the cache after index 0 resets anyway.

### Skills (`internal/skills`)
Euler supports reusable `SKILL.md` skills (`agentskills.io` progressive-disclosure format) in both interactive TUI and headless (`-p`) modes:
- **Primary Euler directories (always scanned):** `.euler/skills` (project, walking up to `.git` root) and `~/.euler/skills` (global, overridable via `EULER_SKILLS_DIR`).
- **Cross-harness import (`/settings import-skills`, default `false`):**
  - By default (`import-skills=false`), Euler loads skills **only** from `.euler/skills` and `~/.euler/skills`.
  - When enabled (`/settings import-skills true`), Euler also discovers and merges skills from all other harnesses in priority order (project first, then global) and reloads them immediately in the TUI:
    - Project: `.euler/skills`, `.agents/skills`, `.pi/skills`, `.claude/skills`, `.opencode/skills`, `.codex/skills`
    - Global: `~/.euler/skills`, `~/.agents/skills`, `~/.pi/agent/skills`, `~/.claude/skills`, `~/.codex/skills`, `~/.config/opencode/skills`, `~/.gemini/config/skills`
- Deduplicates by resolved symlink real path and canonical skill name (highest-priority source wins), sorts alphabetically for stable KV caching, and injects only `<available_skills>` metadata (name, description, location) into the system prompt so Euler reads full `SKILL.md` instructions via `bash` on demand.
- Inspect or explicitly invoke skills via `/skills` (alias `/skill`) and `/skills <name> [task]`.

### Tooling
- **Only one tool is registered:** `bash`.
- Schema parameters:
  - `command` (required string): bash command to execute.
  - `background` (optional boolean, default `false`): when `true`, launches the command asynchronously in its own process group (`internal/bgjob`) and returns immediately with `job_id` (`bg-1`, ...), `pid`, and `log_file`.
  - `timeout_seconds` (optional integer, default `300`): AI-chosen foreground command timeout in seconds (`0` disables the timeout so commands run until completion or cancellation).
- Foreground execution runs via `bash -c <command>` with the resolved timeout (default `300s`, `0` = no timeout) and output capped at `64KB` to protect memory and context limits.
- **Automatic Background Wake-Up (Classic Euler & Euler Ultra):** When background commands finish, the owning agent (Classic Euler or Ultra Senior/Junior) is automatically woken up with exit code, duration, and output. In Ultra, running background jobs hold task completion in `waiting_peer` (keeping the agent instantaneously steerable by Leader or user while the command runs), inject `<active_background_jobs>` into ephemeral state on mid-wait steers, and terminate cleanly on agent cancel or daemon shutdown. In headless mode (`-p`), Euler waits for any background jobs it started, wakes automatically to act on them, and streams the final answer to `stdout`.
- Tool output rendered in the TUI is capped at 24 lines per call for readability (full bounded output up to 64KB is still passed to the model).

### Session Chain & Steering Model
A single Euler session is an append-only **chain**:

```text
[user message 1, thinking part 1, tool call 1, thinking part 2, tool call 2, thinking part 3, ..., final answer 1,
 user message 2, thinking part 2.1, tool call 2.1, ..., final answer N]
```

- **Steering (`RunTurnWithOptions`):** Always enabled by default in the interactive TUI (no separate follow-up queue). Steering strictly preserves the append-only **chain** and DeepSeek's KV prefix cache:
  - **Never disturbed during `[thinking part]`** (in-flight reasoning finishes cleanly to preserve KV cache).
  - **Never disturbed while writing `[final answer]`** (in-flight output tokens finish cleanly to preserve KV cache).
  - **Never kills an already-running `[tool call]`** (the active `bash` command completes and records its output).
  - **Steers at the clean post-tool-output boundary** (or immediately after `[final answer]` completes if steered during output): once tool output enters the chain, any remaining unstarted tool calls in the same batch receive a synthetic `"skipped: user steered the conversation"` tool result (preserving DeepSeek's `tool_calls` ↔ `tool` contract), the steering message is appended to the chain as a `user` message, and the next thinking step begins with the user's redirect.
- **Auto-Compaction (`internal/agent/compact.go`):**
  - Controlled by `/settings` options `auto-compact` (`true`/`false`, default `true`) and `auto-compaction-context` (default `500K`), persisted in `~/.euler/settings.json`.
  - **Hard Safety Ceiling (`>95%` of model context window):** Even when `auto-compact` is set to `false` (to utilize the model's full context window), Euler unconditionally auto-compacts after the current run finishes once context exceeds `95%` of the active model's supported context window (`HardAutoCompactLimit()`).
  - Tracks real DeepSeek SSE token usage and KV cache hits (`stream_options.include_usage: true`, with a `chars/4` fallback estimate).
  - Once context reaches the active threshold, Euler **lets the current run finish completely** before compacting (and pauses background job wake-ups until compaction completes).
  - Summarizes older messages using `prompt/compact.md` (merging `<previous-summary>` iteratively when present), preserves ~20K recent tokens starting on a clean `user` boundary, persists the compacted chain, and renders a single line in the TUI: `-------- compacted -------` (and on `stderr` in headless mode).

### Multi-Provider & Multi-Protocol Integration
- Supports **DeepSeek** direct (`deepseek-flash`, `deepseek-v4-pro`), **OpenCode Go** (all 30 `opencode-go/<model>` chat models), **ChatGPT Plus / Pro OAuth** (`chatgpt/<slug>` via OpenAI's official Sign in with ChatGPT OAuth 2.0 + OIDC Dynamic Client Registration), and **user-defined custom/local providers** (`~/.euler/providers.json`, Pi-compatible `providers` JSON schema for vLLM, Ollama, llama.cpp, LM Studio, etc.) across 4 isolated wire-protocol SSE adapters in `internal/llm`:
  - **OpenAI Chat Completions (`api_chat_completions.go`):** DeepSeek direct + 18 OpenCode Go models (`deepseek-v4.1-flash`, `deepseek-v4-pro`, `glm-5.4`, `kimi-k3.1-pro`, `minimax-m4`, etc.).
  - **Anthropic Messages (`api_anthropic.go`):** 6 OpenCode Go models (`claude-haiku-5-5`, `qwen4-max`, `qwen3.8-max`, `qwen3.8-flash`, `qwen3.7-plus`, `minimax-m3`).
  - **OpenAI Responses (`api_responses.go`):** ChatGPT Plus/Pro OAuth (`chatgpt/*` with `store: false` and auto-refreshing Bearer tokens) + 5 OpenCode Go models (`gpt-6-luna`, `gpt-5.6-luna`, `grok-4.7`, `muse-ember-1.1`, `subq-savant-1.4-free`). Sends the system prompt as a leading `developer` input item (avoiding GPT-6.2+/6.3 top-level `instructions` cache invalidation) together with `prompt_cache_key` & `session_id` for KV cache reuse across turns.
  - **Google Gemini `generate-content` (`api_google.go`):** `gemini-4-argon` (`streamGenerateContent?alt=sse` with `thoughtSignature` preservation).
- Default model is `deepseek-flash` (or `opencode-go/deepseek-v4.1-flash` if only `OPENCODE_API_KEY` is configured) with default thinking effort `high`.
- Supported thinking effort levels: `off`, `low`, `medium`, `high`, `xhigh`, `max`, mapped natively per protocol (DeepSeek `thinking` + `reasoning_effort`, Claude adaptive thinking + `output_config.effort`, non-Claude Anthropic `budget_tokens`, OpenAI Responses `reasoning.{effort,summary}`, Gemini `thinkingConfig.thinkingLevel`). OpenCode Go requests automatically attach `x-opencode-client: euler` and the active session ID in `x-opencode-session` for routing & KV affinity.
- Available models and per-model API routes (`API`, `BaseURL`), pricing, context windows, and capabilities are cached locally in `~/.euler/models.json` (`EULER_MODELS_FILE`). Startup loads this cache directly with **zero `/models` API calls**; live `GET /models` discovery runs only on first-ever launch (when `models.json` does not exist yet), after `/login`, or explicitly via `euler update --models` (with built-in fallbacks & deterministic headless route inference so `-p` works even without a prior catalog).
- Assistant messages stored in conversation history preserve `reasoning_content`, `reasoning_signature` (Anthropic), `tool_calls`, and per-call `thought_signature` (Gemini) across multi-turn tool calls and session resume.
- If a turn errors or is cancelled mid-flight (`Esc`), the session chain rolls back to the last safe checkpoint (`safeLen` with no orphaned `tool_calls`) so subsequent prompts never hit orphaned `tool_calls` errors.

### Session Persistence
- All Euler state lives under `~/.euler/` (`auth.json`, `chatgpt/`, `models.json`, `providers.json`, `settings.json`, `sessions/`, `skills/`, `themes/`).
- Sessions are persisted automatically after each completed turn (in both interactive TUI and headless `-p` mode) as atomic JSON files (`<YYYYMMDD-HHMMSS>-<8-hex>.json`, `0600`) under `~/.euler/sessions` (overridable via `EULER_SESSIONS_DIR`).
- Empty sessions (no prompts sent) are not written to disk.
- Each session file stores both the complete LLM `messages` history (preserving `reasoning_content`, `reasoning_signature`, `tool_calls`, and `thought_signature`) and the TUI `blocks` transcript plus metadata (`id`, `title`, timestamps, `model`, `thinking_effort`, `turn_count`, `work_dir`).
- **Sticky Default Model vs Per-Session Model:** Explicitly selecting a model via `/model` saves `default_model` in `~/.euler/settings.json` so subsequent new sessions (fresh `./euler`, `/new`, or headless `-p` without `--model`) reuse that model until changed (`--model` and `EULER_MODEL` still take precedence). Resuming a session (`/resume` or `-s <id>`) always restores that session's own saved model without overwriting `default_model`.
- Sessions are fully interchangeable across modes: a session created in headless mode can be resumed with `euler -s <id> -p "..."`, `euler -s <id>` (interactive TUI), or `/resume` inside the TUI.
- Resuming a session restores full LLM context, active model/thinking settings (unless overridden by `--model`/`--effort`), rendered transcript, and prompt recall history, and subsequent turns continue saving to that same session ID.

### TUI Design & Keybindings
Built on Euler's custom inline differential engine (`internal/termui`) with `lipgloss` for adaptive styling and `glamour` for terminal Markdown:
- **Native Scrollback, Selection & Auto-Resize Reflow:** Runs inline (no alt-screen, no mouse capture), so both native click-and-drag text selection and native mouse-wheel/trackpad scrolling work out of the box. Completed turn blocks flush permanently into native scrollback (with ANSI-aware trailing-space stripping for clean copy-paste); only the active streaming block and bottom chrome live in the synchronized (`CSI 2026`) differential view. Resizing the terminal width debounces `SIGWINCH` bursts (`35ms`) and atomically reflows the startup banner, turn dividers, user prompts, Markdown answers/tables, inner-chain blocks, and prompt chrome to the new width in a single synchronized frame.
- **Startup Banner & Footer:** Prints Euler's 8-bit pixel-art `EULER` wordmark and active session metadata once on every new session (naturally scrolling off screen as context grows) and keeps a clean bottom footer with active status on the left (`ready` / spinner) and cumulative USD cost + `provider/model:thinking` pinned to the right corner (`$0.012 · deepseek/deepseek-flash:high`, with `xhigh`/`max` highlighted in red and no static slash-command list clutter). Cost accumulates across main turns, compaction, and Enhanced summaries using live `/models` pricing (or built-in fallback rates) with cache-read/write and long-context tiers, persists in session JSON across `/resume`, and resets on `/new`.
- **Prompt Bar & Live Steering:** Two full-width horizontal bars (`─`) framing a **word-wrapping** user input area that automatically expands downward onto continuation lines aligned under `❯ ` (with `↑`/`↓` navigating wrapped lines before prompt history, readline shortcuts `Ctrl+A`/`E`/`W`/`U`/`K`, `Alt+←`/`→`, bracketed paste up to 1MB, and automatic atomic `[pasted N lines]` / `[pasted N chars]` collapsing for multi-line or long pastes — keeping the prompt bar and blue `❯` scrollback line compact while sending the exact verbatim multi-line text to the model). The prompt bar stays live and editable during active turns so pressing `Enter` submits a steering message (shown as `↳ steering: ...` until delivered at the next post-tool / post-answer boundary in the chain).
- **Background Commands Strip:** While any `bash` job with `background: true` is running, active background commands appear directly below the prompt's bottom horizontal bar (`─`) with **1 trimmed line per job** (`⠋ bg-1 · 3s · <command>...`), closed by a single matching horizontal bar (`─`) right above the footer (`─ / input / ─ / bg-1 \n bg-2 / ─ / footer`), disappearing automatically once all jobs finish and wake Euler.
- **User Prompts:** Styled in blue (`#60A5FA` dark / `#1D4ED8` light) both while typing and in scrollback, with a 30%-width horizontal divider (`─`) separating each new user prompt from the preceding `[user, assistant]` pair.
- **Live Turn Blocks & Inner-Chain Views (`/views`):**
  - Final `ℯuler` answers always render as full terminal Markdown via `charmbracelet/glamour` (underlined `ℯuler` header using mathematical `ℯ` `U+212F`, theme-colored inline code without background box, per-block caching, live fence auto-closing; committed in full on completion).
  - Inner-chain items (thinking blocks, `bash` tool calls, background completions) adapt to the active view mode persisted as `view_mode` in `settings.json`; switching views via `/views` immediately re-renders the entire current session transcript in place via `termui.Context.ResetScreen()`:
    - `default` (default): Tightly stacked 1-line rows (`○ Thought for 16.2s (<trimmed...>)` with a **colorless** `○`; `● Bash (<trimmed command...>)` with **green** `●` on success and **red** `●` on error/timeout; `● Background bg-1 (<trimmed...>)` with green/red `●`), separated from the final `Euler` answer by one blank line.
    - `minimalistic`: Collapses an entire contiguous inner chain into **one single line**: live spinner + real-time counters + elapsed total time + current trimmed activity while running (`⠋ Thought 2 times, Tool call 1 time · 7.2s, Currently Bash: (...)` / `Currently Thinking: (...)`), committing as `▸ Thought 2 times, Tool call 1 time · 11.4s` when finished above the final `Euler` answer.
    - `expanded`: Full verbose inline display (`Thinking ...` / `Thought` / `Thought again` with left accent rule, `Tool call · bash` with `$ command`, exit status/duration, and up to 24-line output box).
    - `Enhanced`: AI-narrated 1-line first-person status updates (`✦ <summary>`). Applies to turns started while `Enhanced` is active (earlier turns without saved summaries fall back cleanly to `default`). Every `N` inner-chain steps (default `5`, configurable via `/settings enhanced-steps`), Euler fires a non-blocking background LLM call on `enhanced-model` (default `deepseek-flash`, configurable via `/settings enhanced-model`) with **thinking off** (`prompt/enhanced.md`) using the user's prompt + batch steps + prior updates. While steps run, shows the live minimalistic spinner line beneath committed `✦` lines; if the final answer arrives before a full batch finishes, Euler queues the final answer (`Summarizing...`), flushes all `✦` summaries in strict order, and then prints the final `Euler` answer. Summaries persist inline in session JSON (`enhanced_summary` blocks) alongside all raw steps, so `/resume` restores them with zero redundant API calls and switching to `default`/`minimalistic`/`expanded` stays 100% lossless.
- **Slash Commands & Bottom Panels (all borderless below the bottom horizontal bar):**
  - Typing `/` opens a borderless auto-suggest list directly below the bottom horizontal prompt bar filtered by prefix and aliases (`↑`/`↓` to navigate, `Tab` to autocomplete, `Enter` to complete & run, `Esc` to dismiss).
  - `/login` (and `/login deepseek|opencode-go|chatgpt`): Opens a borderless bottom provider login picker for DeepSeek (`API key`), OpenCode Go (`API key`), and ChatGPT Plus/Pro (`OAuth`). API keys are entered masked (`••••`), saved atomically (`0600`) to `~/.euler/auth.json`, and verified live via `GET /models`. ChatGPT Plus/Pro runs OpenAI's SIWC OAuth 2.0 PKCE + OIDC flow (accepting both automatic local `127.0.0.1` callback and pasted callback URLs for remote SSH boxes), stores rotated refresh tokens privately in `~/.euler/chatgpt/`, and discovers eligible `chatgpt/*` models for both TUI and headless `-p` mode.
  - `/logout [provider]`: Removes the stored provider API key from `~/.euler/auth.json` (reverting to env fallback if set), or for `chatgpt` revokes the remote OAuth refresh token at OpenAI and clears local tokens.
  - `/model`: Opens a searchable borderless model & thinking-effort picker directly below the bottom horizontal bar showing up to 5 models at a time (type to filter by ID/name, `↑`/`↓` to browse/scroll through all models, `Tab` or `←`/`→` when search is empty to switch thinking level, `Enter` to confirm, `Esc` to cancel).
  - `/model <id> [effort]`: Shorthand to switch model (and optionally thinking effort) directly.
  - `/effort`: Opens a bottom interactive 6-stop slider (`off`, `low`, `medium`, `high`, `xhigh`, `max`) directly below the bottom horizontal bar with per-level descriptions, `(current)` marker, and red highlight on `xhigh`/`max` (`←`/`→` to slide, `Enter` to select, `Esc` to go back).
  - `/effort <level>`: Shorthand to change thinking effort directly in the current session.
  - `/views` (alias `/view`): Opens a bottom interactive 4-stop slider (`Enhanced`, `minimalistic`, `default`, `expanded`) directly below the bottom horizontal bar (`←`/`→` to slide, `Enter` to select & persist to `settings.json`, `Esc` to go back).
  - `/views <mode>` (or `/view <mode>`): Shorthand to switch inner-chain display view directly.
  - `/skills` (alias `/skill`): Lists all deduplicated skills loaded from `~/.euler/skills` and other harnesses with their origin badge; `/skills <name> [task]` explicitly loads and runs a skill.
  - `/context`: Prints current context occupancy vs total model context window (color-coded progress bar, `%`, used/total/free tokens, DeepSeek KV cache hit rate, per-category breakdown across system/summary/user/thinking/assistant/tools, and active compaction thresholds including the dynamic `>95%` hard limit).
  - `/settings`: Opens an extensible bottom borderless settings menu directly below the bottom horizontal bar (`↑`/`↓` option, `←`/`→` or `Tab` value, `Enter` save or open sub-list, `Esc` cancel). Currently includes `auto-compact` (`true`/`false`, default `true`), `auto-compaction-context` (`500K` default; presets `100K`, `200K`, `300K`, `500K`, `750K`, `900K`), `enhanced-steps` (`5` default; presets `3`, `5`, `8`, `10`, `15`), `enhanced-model` (`deepseek-flash` default; cycles available models), `import-skills` (`true`/`false`, default `false` = `~/.euler/skills` only), and `themes` (opens a bottom list of built-in `default`, single-color monochrome `plain`, dark superhero themes `batman`/`iron-man`/`spider-man`/`hulk`/`black-panther`, light superhero themes `superman`/`captain-america`/`wonder-woman`, and custom `~/.euler/themes/*.json` themes with color swatches and `[dark]`/`[light]`/`[auto]` tags, immediately re-rendering the session in place).
  - `/settings <option> <value>`: Shorthands for `auto-compact <true|false>`, `auto-compaction-context <value>`, `enhanced-steps <1..50>`, `enhanced-model <model-id>`, `import-skills <true|false>`, and `themes [name]`.
  - `/new`: Saves the current session (if non-empty), resets the agent chain and transcript, clears screen/scrollback, and prints Euler's startup wordmark for a fresh session while preserving active model, thinking effort, view mode, and settings.
  - `/resume`: Opens a bottom borderless session picker (`↑`/`↓` or `j`/`k` to browse saved sessions sorted newest-first, `Enter` to resume and flush restored transcript to native scrollback, `Esc` to cancel).
  - `/resume <id-prefix>`: Shorthand to resume a saved session directly by ID or unambiguous prefix.
  - `/quit` (aliases: `/q`, `/exit`): Save active session, clear live prompt chrome, and exit cleanly leaving conversation history in terminal scrollback.
- **Keybindings:**
  - `Enter`: Submit prompt / slash command, or **steer** at the next chain boundary when a turn is running
  - `Up` / `Down`: Navigate prompt history (or picker/suggestion selection when open)
  - Native mouse wheel / trackpad / terminal scrollbar: Scroll conversation history freely
  - Native click-and-drag: Select & copy any text directly
  - `Esc`: Cancel an in-progress turn/compaction or close `/login` / `/model` / `/effort` / `/views` / `/settings` / `/resume` / `/` panel
  - `/q` (or `/quit`, `/exit`): Save active session and exit (`Ctrl+C` does not quit the TUI)

## Testing

Run unit tests and static analysis:

```bash
go vet ./...
go test -v ./...
```

Run the opt-in live multi-turn DeepSeek API integration test:

```bash
EULER_LIVE_TEST=1 go test -v ./internal/agent -run TestLiveDeepSeekEndToEnd
```

### Pending Manual / Live Tests
- [ ] **Auto-compaction at 500K soft threshold & >95% hard safety ceiling (real-world session test):** Automated unit tests cover token usage tracking, `auto-compact` toggle (`true`/`false`), unconditional `>95%` forced compaction across model context sizes, cut-point preservation, iterative summary merging, `/context` output, `/settings` persistence, and `-------- compacted -------` rendering; end-to-end live testing in a real long-running session is pending user verification during actual harness work.

## Maintainer Conventions
- Always update `AGENTS.md` after adding tools, changing UI layout/keybindings, modifying model/provider behavior, or restructuring packages.
- **Design Decisions Rule:** Always record meaningful architectural, library, UI, model, or protocol decisions as numbered entries in `doc/design.md` (with context, options considered, decision, rationale, and revisit criteria). When a previous decision is superseded or revised, update `doc/design.md` accordingly.
- **Headless Mode Compatibility Rule:** Going forward, always keep headless mode (`euler -p "..."`, `--model`, `--effort`, `-s <id>`) fully working alongside every new feature or refactor. Headless `stdout` must emit Euler's final answer cleanly (keeping session ID, thinking/tool progress, and diagnostics on `stderr`), and headless sessions must remain fully interchangeable with TUI `/resume` and `-s <id>`.
- **Secret Scan Before Push Rule:** Before every `git commit` / `git push`, always scan tracked and staged files (and `.git/config`) for secrets (API keys like `sk-...`, GitHub tokens `ghp_...` / `github_pat_...`, private keys, credentials). Never embed tokens in remote URLs or commit secret files.
- **Auto-Commit & Push Rule:** After every completed, verified change (`go vet ./...`, `go test -count=1 ./...`, `go build -o euler .`, and secret scan), automatically commit and push to `origin/main` without waiting for the user to ask.
- Keep `go vet ./...` and `go test ./...` passing before finishing any change.

## Euler Ultra (opt-in)

Euler Ultra (`euler ultra`) is Euler's opt-in multi-agent runtime developed directly in this repository on branch **`feature/ultra`** (single repo, no separate worktree — `main` stays clean for Classic Euler, and default Euler TUI, headless `-p`, provider, and session behavior are preserved verbatim). See [ARCHITECTURE.md](ARCHITECTURE.md), [doc/design.md](doc/design.md) (Decisions 027–029), and [doc/ultra-testing.md](doc/ultra-testing.md).

### Architecture & Invariants
- **Daemon & Storage:** `euler ultra` starts or reconnects to a private Unix-socket daemon storing transactional `bbolt` state in `~/.euler/ultra` (override: `EULER_ULTRA_DIR`). Never commit local policy, runtime databases, user transcripts, test credentials, or model output.
- **3-Level Hierarchy + Task Execution Modes:** Leader (orchestration only — **never** granted a shell) delegates intent concisely without expanding scope, selecting `mode="quick"` (simple questions/lookups: target 3–10 bash calls, 16KB output cap, no Juniors or board ceremony, soft wrap-up budget nudge at 10 calls), `mode="standard"` (focused coding/debugging, soft nudge at 35 calls), or `mode="deep"` (complex multi-agent engineering/research with Juniors, task board, and validation).
- **Real Control Channel & Lease Safety:** Leader and Seniors use `control_agent` (`pause`/`resume`/`cancel`, supporting names and `"all"` for Leader) rather than inbox messages; pausing a Senior recursively pauses its Juniors and wakes blocked lease waits immediately; cancelling terminates worker process groups *before* releasing leases (quarantining any still-live PID into `"recovery"`). Mid-turn `steer` envelopes from Leader/Senior interrupt tool batches at the next clean boundary. In the TUI, `Esc` pauses active work, `Esc Esc` pauses all active agents, and `/pause`, `/resume`, `/cancel` accept agent names, IDs, or `all`.
- **Shared Read Leases & Credential Hygiene:** `READONLY` tasks acquire shared `"read"` leases (allowing concurrent readers on overlapping paths/hosts with zero contention), while read-write tasks acquire exclusive `"write"` leases. Local and remote `bash` commands run unrestricted (preserving `HOME`, `~/.ssh`, network, `/tmp`, and `remote exec`) while stripping sensitive API/Git token env vars (`DEEPSEEK_API_KEY`, `OPENCODE_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `GITHUB_TOKEN`, `GH_TOKEN`).
- **KV-Cache-Safe Prompts, Telemetry & Build Verification:** `Engine.staticSystem` keeps `messages[0]` immutable across turns while delivering live `<ultra_state>` ephemerally on the last message; `OnUsage` emits once per stream across all 4 wire adapters; per-agent and per-task telemetry tracks cumulative tokens, cache hit %, LLM/tool calls, and inference/tool/lease-wait durations (shown in `/context`); `BuildFingerprint()` warns in CLI output and the Ultra TUI banner whenever a running daemon's binary differs from the client build.
- **Multi-Provider Model Policy:** Reuses Classic Euler's full provider stack (`internal/llm`, `~/.euler/auth.json`, `~/.euler/chatgpt/`, `~/.euler/models.json`, `~/.euler/providers.json`) with per-role overrides (`--leader`, `--senior`, `--junior`, `--effort`, and `~/.euler/ultra/policies.json`) plus per-agent and total USD cost & KV cache tracking.
- **Headless Controls:** Use `euler ultra --help` for non-interactive controls (`euler ultra -p "..."` enqueues work to the daemon and `euler ultra status --json` prints a state snapshot, distinct from classic `euler -p`).

### Shared Euler Features & TUI Parity
Because Ultra lives in the same repository and shares Euler's `internal/*` packages and `~/.euler/` state, it reuses Classic Euler's core features directly:
- **Skills (`internal/skills`):** Automatically loads skills from `.euler/skills` and `~/.euler/skills` (respecting `EULER_SKILLS_DIR` and `/settings import-skills` in `~/.euler/settings.json`), shows the loaded skill count in the Ultra startup banner, and supports `/skills` (alias `/skill`) and `/skills <name> [task]` in the Ultra TUI.
- **Project Context (`internal/projectctx`):** Discovers `EULER.md` / `AGENTS.override.md` / `AGENTS.md` / `CLAUDE.md` from `~/.euler/` and project ancestors and injects `<project_context>` right after the agent's role prompt (for local agents), displaying the active context file in the Ultra startup banner.
- **TUI Chrome & Commands (`internal/ultra/tui*.go`):** Implements `termui.Program` with active `~/.euler/themes/*.json` theme loading + `/theme`, right-aligned `$cost · provider/model:effort` footer (no static slash clutter), `/views [minimalistic|default|expanded]` (Leader defaults to `default`; Seniors & Juniors default to Classic-Euler-style `minimalistic` single-line counter summaries `▸ Thought N times, Tool call M times · Xs` + live spinner `⠋ Thought N times, Tool call M times · Xs, Currently Thinking/Bash: (...)` until overridden via `/views`), `/model`, `/effort`, `/context`, `/skills`, `/pause`, `/resume`, `/cancel`, `/agent-view` (interactive tree navigation under the prompt bar: arrows navigate, `Enter` attaches, `Esc` dismisses, select Leader to return), and `/questions` / `/answer` (answer pending decisions without changing focus).
- **Testing:** Test with isolated `EULER_ULTRA_DIR`, `EULER_SETTINGS_FILE`, `EULER_SKILLS_DIR`, and mock remote execution.

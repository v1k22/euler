# Euler

A fast, modular personal AI terminal harness written in Go for the DeepSeek Chat Completions API (with thinking mode enabled).

Euler runs on a custom inline differential terminal UI (`internal/termui`) with native scrollback, native mouse selection and scrolling, a single `bash` tool (sync + background with automatic wake-up), cache-preserving mid-run steering, 4 switchable inner-chain views, post-turn auto-compaction, reusable `SKILL.md` skills, and full headless (`-p`) mode.

```text
 ████████  ██    ██  ██        ████████  ███████▄
 ██        ██    ██  ██        ██        ██    ██
 ██████    ██    ██  ██        ██████    ███████▀
 ██        ██    ██  ██        ██        ██   ██▄
 ████████  ▀██████▀  ████████  ████████  ██    ██
```

## Euler Ultra — experimental, Linux

`euler ultra` starts or reattaches to a local multi-agent runtime. The normal `euler` and `euler -p` commands still run classic Euler. See [the architecture](ARCHITECTURE.md) and [the test checklist](doc/ultra-testing.md).

```bash
go build -o euler .
# Authenticate using classic Euler's /login opencode-go or OPENCODE_API_KEY.
# For a first test, use a disposable checkout, not your home directory.
bin="$PWD/euler"
mkdir -p /tmp/euler-demo-repo
cd /tmp/euler-demo-repo
"$bin" ultra
```

Try: **“READONLY: Have Senior Mark delegate to Sam to inspect this directory. Report back with what you find.”** Ask another question while it's running. Use `/agent-view` or Shift+Tab, arrows and Enter to attach to Sam. Input is addressed to the visible agent, including mid-run steering. Use `/agent-view leader` to return. `/quit` detaches; it does **not** stop the daemon.

| In the TUI | Purpose |
|---|---|
| `/agents`, `/leases` | Inspect the team and resource ownership. |
| `/questions`, `/answer <id> <choice-number or text>` | Resolve a pending question without changing focus. |
| `/project [name or absolute path]` | Inspect or change the default target for future tasks. |
| `/pause`, `/resume`, `/cancel` | Control the attached agent, or pass another agent's ID. |
| `/help` | List Ultra commands. Classic settings and view pickers are separate. |

From another terminal, use `euler ultra status`, `euler ultra status --json`, `euler ultra -p '...'`, `euler ultra agent <id> '...'`, or `euler ultra answer <id> '...'`. Unlike classic `-p`, Ultra **enqueues** input and returns immediately. `status --json` includes conversations and task evidence: treat it as private. `euler ultra stop` shuts down the daemon; `euler ultra restart` restarts it. `euler ultra --help` lists flags and additional commands.

### Policy and boundaries

Default data directory: `~/.euler/ultra` (override with `EULER_ULTRA_DIR`). This is a single local runtime per data directory. First start uses the current working directory; **reattaching from another directory does not switch the project**. Check `/project` before giving write instructions. Keep the data directory outside agent workspaces. Do not share a data directory between users.

The optional `policies.json` lives inside that directory. No configuration is needed to try the default OpenCode Go profile:

```json
{
  "models": {
    "leader": "opencode-go/deepseek-v4.1-flash",
    "senior": "opencode-go/deepseek-v4.1-flash",
    "junior": "opencode-go/deepseek-v4.1-flash",
    "router": "opencode-go/deepseek-v4.1-flash",
    "compaction": "opencode-go/deepseek-v4.1-flash"
  },
  "effort": "high",
  "max_sessions": 32,
  "compact_tokens": 128000,
  "projects": {},
  "hosts": []
}
```

Use `--leader`, `--senior`, `--junior` and `--effort` on startup; restart to apply new values. `compact_tokens` triggers compaction, not an output target. `projects` maps names to absolute paths. Leave `hosts` empty until you've reviewed remote execution. Never put credentials in policy, prompts, commands or source files. Data is local, **not encrypted**. Prompts, retrieved context and tool results can be sent to the model provider.

Ultra is autonomous by default. Use `READONLY:` at the start of a request or `--readonly` in the CLI when investigating. The local shell uses Linux Landlock, syscall filtering, limited environment and bounded command output. It is not a general sandbox for hostile code. Local networking, build caches and installed tools may differ from your normal shell. Leases coordinate agents in this runtime only, not classic Euler, Newton, external programs or other daemons. Do not run another writer against the same checkout. Inspect interrupted jobs before resuming them.

## Features

- **Custom Inline TUI (`internal/termui`)** — No alt-screen, no mouse capture: native click-and-drag text selection and mouse-wheel scrolling work out of the box, with `CSI 2026` synchronized differential rendering and atomic `[pasted N lines]` chips for large pastes.
- **4 Switchable Inner-Chain Views (`/views`)** — Instantly expand or collapse the current session transcript in place while always rendering final `Euler` answers as full terminal Markdown:
  - `Enhanced` — Non-blocking background AI 1-line first-person status updates (`✦ ...`) every `N` steps (thinking `off`), persisted losslessly in session JSON.
  - `minimalistic` — Collapses an entire inner chain into one live counter line (`⠋ Thought 2 times, Tool call 1 time · 7.2s, Currently Bash: (...)` → `▸ Thought 2 times, Tool call 1 time · 11.4s`).
  - `default` — Tightly stacked 1-line thoughts (`○ Thought for 16.2s (...)`) and `bash` calls (`● Bash (...)` with green/red status dots).
  - `expanded` — Full inline thinking blocks and `bash` tool outputs.
- **Single Tool: `bash` (Foreground + Background)** — Supports optional `"background": true` to launch long-running commands in their own process group, display running jobs cleanly below the prompt bar, and automatically wake Euler once they complete.
- **Cache-Preserving Steering** — Type and press `Enter` while Euler is running to redirect it cleanly at the next post-tool / post-answer boundary without interrupting in-flight thinking, output tokens, or running commands.
- **Multi-Provider, Multi-Protocol Support (DeepSeek + All 30 OpenCode Go Models)** — Connects to DeepSeek direct (`deepseek-flash`, `deepseek-v4-pro`) and all 30 **OpenCode Go** chat models (`OPENCODE_API_KEY`) via 4 isolated wire adapters (`chat-completions` for DeepSeek/GLM/Kimi/MiniMax, Anthropic `messages` for Claude Haiku 5.5/Qwen4/MiniMax M3, OpenAI `responses` for GPT-6 Luna/Grok 4.7, and Google `generate-content` for Gemini 4 Argon) with `x-opencode-session` routing.
- **Easy Onboarding (`/login` & `/logout`)** — Launch without any environment variables, run `/login`, select DeepSeek or OpenCode Go, paste your API key into a masked prompt (`0600` saved to `~/.euler/auth.json`), and verify live via `GET /models`.
- **Auto-Compaction & `/context`** — Real DeepSeek SSE token & KV cache hit tracking, configurable soft threshold (`auto-compaction-context`, `500K` default) + `auto-compact` toggle, and an unconditional `>95%` model-window safety ceiling.
- **Project Context (`EULER.md` / `AGENTS.md` / `CLAUDE.md`)** — Automatically loads global (`~/.euler/`) and ancestor/project instruction files into `<project_context>` right after the system prompt, kept frozen during turns for KV prefix caching and freshly re-read on `/new` and post-compaction.
- **Skills (`SKILL.md`)** — Progressive-disclosure skills loaded from `~/.euler/skills` and `.euler/skills` by default, with optional cross-harness import (`/settings import-skills true`) across `.agents`, Pi, Claude Code, Codex, OpenCode, and Antigravity.
- **Interchangeable Sessions & Headless Mode (`-p`, `-s`)** — All state lives under `~/.euler/` (`auth.json`, `settings.json`, `sessions/`, `skills/`). Selecting a model via `/model` sticks across new sessions, while resumed sessions (`/resume`, `-s`) preserve their own saved model seamlessly across TUI and headless (`-p`) runs.

## Quick Start

### Prerequisites
- Go `1.24+` (built & tested with Go `1.27`)
- A DeepSeek API key from [platform.deepseek.com/api_keys](https://platform.deepseek.com/api_keys)

### Build & Run

```bash
git clone https://github.com/v1k22/euler.git
cd euler
go build -o euler .
./euler
```

Inside Euler, run `/login` to paste and verify your DeepSeek API key (saved with `0600` permissions in `~/.euler/auth.json`). Alternatively, export `DEEPSEEK_API_KEY`:

```bash
export DEEPSEEK_API_KEY="sk-..."
./euler
```

## CLI & Headless Mode

```bash
# Interactive TUI
./euler
./euler --model deepseek/deepseek-v4-pro --effort high
./euler -s <session-id-or-prefix>

# Model catalog
./euler update --models
./euler --list-models
./euler --list-models astra

# Headless mode (final answer on stdout; session ID & tool trace on stderr)
./euler -p "summarize this repository"
./euler --model deepseek/deepseek-flash -p "run go test and report failures"
./euler -s <session-id> -p "follow-up question"
echo "list go files" | ./euler -p -
```

| Flag | Alias | Description |
| --- | --- | --- |
| `--model <id>` | `-m` | Override model ID (`deepseek-flash` or `deepseek/deepseek-flash`). |
| `--effort <lvl>` | `-e` | Override thinking effort (`off`, `low`, `medium`, `high`, `xhigh`, `max`). |
| `--prompt <text>` | `-p` | Run non-interactively (pass `-` to read prompt from `stdin`). |
| `--session <id>` | `-s` | Resume a saved session by exact ID or unique prefix (TUI or headless). |
| `--list-models [filter]` | — | Print the model catalog table (`provider`, `model`, `context`, `max-out`, `thinking`, `images`). |
| `update --models` | — | Refresh `~/.euler/models.json` from all authenticated providers. |

## Slash Commands

| Command | Alias | Description |
| --- | --- | --- |
| `/login [provider]` | — | Configure provider credentials (`deepseek` / `opencode-go` API keys in `~/.euler/auth.json`, or `chatgpt` Plus/Pro OAuth in `~/.euler/chatgpt/`). |
| `/logout [provider]` | — | Remove stored API key or revoke ChatGPT OAuth refresh token. |
| `/model [id [effort]]` | — | Searchable bottom model & thinking picker. |
| `/effort [level]` | — | 6-stop thinking effort slider (`off`, `low`, `medium`, `high`, `xhigh`, `max`). |
| `/views [mode]` | `/view` | 4-stop inner-chain view slider (`Enhanced`, `minimalistic`, `default`, `expanded`). |
| `/skills [name [task]]` | `/skill` | List discovered skills or explicitly invoke a skill. |
| `/context` | — | Show occupied vs total context window, KV cache hit rate, and token breakdown. |
| `/settings [key val]` | — | Configure `auto-compact`, `auto-compaction-context`, `enhanced-steps`, `enhanced-model`, `import-skills`, and `themes` (`default`, dark/light superhero themes, or `~/.euler/themes/*.json`). |
| `/new` | — | Save the current session and start a clean new session. |
| `/resume [id-prefix]` | — | Browse and resume a previous session. |
| `/quit` | `/q`, `/exit` | Save active session and exit (`Ctrl+C` does not quit the TUI). |

## Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `DEEPSEEK_API_KEY` | — | DeepSeek API bearer token (fallback if not logged in via `/login deepseek`). |
| `DEEPSEEK_BASE_URL` | `https://api.deepseek.com` | OpenAI-compatible DeepSeek API base URL. |
| `OPENCODE_API_KEY` | — | OpenCode Go API key (fallback if not logged in via `/login opencode-go`); unlocks all 30 `opencode-go/*` chat models. |
| `OPENCODE_GO_BASE_URL` | `https://opencode.ai/inference/go/openai/v1` | OpenCode Go base URL (Anthropic & Google sub-endpoints are auto-discovered). |
| `EULER_MODEL` | `deepseek-flash` | Default model ID. |
| `EULER_THINKING` | `high` | Default thinking effort (`off`..`max`). |
| `EULER_AUTH_FILE` | `~/.euler/auth.json` | Override credential store path. |
| `EULER_CHATGPT_DIR` | `~/.euler/chatgpt` | Override ChatGPT Plus/Pro OAuth profile directory (`0700`/`0600`). |
| `EULER_MODELS_FILE` | `~/.euler/models.json` | Cached model catalog written by `euler update --models`. |
| `EULER_PROVIDERS_FILE` | `~/.euler/providers.json` | User-owned custom/local model providers (Pi-compatible schema for vLLM, Ollama, llama.cpp, etc.). |
| `EULER_SKILLS_DIR` | `~/.euler/skills` | Override primary global skills directory. |
| `EULER_SESSIONS_DIR` | `~/.euler/sessions` | Session JSON directory. |
| `EULER_SETTINGS_FILE` | `~/.euler/settings.json` | Persistent settings file (including sticky `default_model` and active `theme`). |
| `EULER_THEMES_DIR` | `~/.euler/themes` | Editable JSON theme directory (built-in `default` + dark/light superhero themes and custom `*.json`). |
| `EULER_SYSTEM_PROMPT_FILE` | `prompt/system.md` | Override editable system prompt Markdown file. |
| `EULER_COMPACT_PROMPT_FILE` | `prompt/compact.md` | Override editable auto-compaction prompt file. |
| `EULER_ENHANCED_PROMPT_FILE` | `prompt/enhanced.md` | Override editable Enhanced-view summary prompt file. |

## Project Layout

```text
euler/
├── main.go                 # CLI flag parsing & TUI/headless entrypoint
├── prompt/                 # Runtime-loaded editable Markdown prompts (system, compact, enhanced)
├── doc/design.md           # Numbered architectural & design decisions log
├── AGENTS.md               # Living architecture reference
└── internal/
    ├── agent/              # Agentic turn loop, steering, auto-compaction, Enhanced batch summarizer
    ├── auth/               # Atomic 0600 credential store (~/.euler/auth.json) & env resolver
    ├── bgjob/              # Process-group background bash manager & batched completion drain
    ├── config/             # Environment config & runtime prompt file loader
    ├── headless/           # Non-interactive (-p) runner
    ├── llm/                # DeepSeek SSE streaming client (reasoning + tool_calls + usage)
    ├── session/            # Atomic JSON-per-session persistence
    ├── settings/           # Persistent user preferences
    ├── skills/             # SKILL.md discovery, deduplication, & progressive-disclosure formatter
    ├── termui/             # Custom inline differential TUI engine, key decoder, & text input
    ├── tool/               # Single `bash` tool schema & foreground executor
    └── tui/                # Euler TUI views, sliders, pickers, Markdown renderer, & commands
```

## Development & Testing

```bash
go vet ./...
go test -count=1 ./...
go build -o euler .
```

Opt-in live DeepSeek multi-turn end-to-end test:

```bash
EULER_LIVE_TEST=1 go test -v ./internal/agent -run TestLiveDeepSeekEndToEnd
```

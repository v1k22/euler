package ultra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"euler/internal/llm"
)

const (
	toolNameBash          = "bash"
	toolNameDelegate      = "delegate"
	toolNameSendPeer      = "send_peer"
	toolNameBoardPublish  = "board_publish"
	toolNameBoardRead     = "board_read"
	toolNameWait          = "wait"
	toolNameAskUser       = "ask_user"
	toolNameMemoryPublish = "memory_publish"
	toolNameMemorySearch  = "memory_search"
	toolNameControlAgent  = "control_agent"
)

// tools returns the role-scoped tool schemas exposed to an agent.
// Leader never receives bash or wait; Junior never receives delegate.
func (e *Engine) tools(a Agent) []llm.Tool {
	role := collabEffectiveRole(a)
	switch role {
	case Leader:
		return []llm.Tool{
			toolDefDelegateLeader(),
			toolDefControlAgent(),
			toolDefSendPeer(),
			toolDefBoardPublish(),
			toolDefBoardRead(),
			toolDefAskUser(),
			toolDefMemoryPublish(),
			toolDefMemorySearch(),
		}
	case "senior":
		return []llm.Tool{
			toolDefBash(),
			toolDefDelegateSenior(),
			toolDefControlAgent(),
			toolDefSendPeer(),
			toolDefBoardPublish(),
			toolDefBoardRead(),
			toolDefWait(),
			toolDefAskUser(),
			toolDefMemoryPublish(),
			toolDefMemorySearch(),
		}
	case "junior":
		return []llm.Tool{
			toolDefBash(),
			toolDefSendPeer(),
			toolDefBoardPublish(),
			toolDefBoardRead(),
			toolDefWait(),
			toolDefAskUser(),
			toolDefMemoryPublish(),
			toolDefMemorySearch(),
		}
	default:
		return []llm.Tool{
			toolDefBoardRead(),
			toolDefMemorySearch(),
		}
	}
}

// execute validates role authorization, parses tool arguments, runs the tool,
// and returns (result, suspend, err). When suspend is true (wait / ask_user),
// the engine suspends the current agent turn until awakened.
func (e *Engine) execute(ctx context.Context, a Agent, call llm.ToolCall) (result string, suspend bool, err error) {
	if e == nil {
		return "", false, errors.New("ultra engine is nil")
	}

	// Reload fresh agent snapshot for authoritative role/bindings when store is available.
	fresh := a
	if e.store != nil && strings.TrimSpace(a.ID) != "" {
		_ = e.store.View(func(st *State) error {
			if cur := st.Agents[a.ID]; cur != nil {
				fresh = *cur
			}
			return nil
		})
	}
	role := collabEffectiveRole(fresh)
	name := strings.TrimSpace(call.Function.Name)

	switch name {
	case toolNameBash:
		if role != "senior" && role != "junior" {
			return "", false, fmt.Errorf("role %q is not allowed to execute bash; delegate engineering work to a senior", role)
		}
		var args collabBashArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid bash arguments: %w", err)
		}
		if strings.TrimSpace(args.Command) == "" {
			return "", false, errors.New("bash command is required")
		}
		if args.Background {
			out, err := e.shellBackground(ctx, fresh, args.Command)
			return out, false, err
		}
		runCtx := withShellTimeoutOverride(ctx, args.TimeoutSeconds)
		out, err := collabShell(e, runCtx, fresh, args.Command)
		return out, false, err

	case toolNameDelegate:
		switch role {
		case Leader:
			var args collabDelegateLeaderArgs
			if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
				return "", false, fmt.Errorf("invalid delegate arguments: %w", err)
			}
			res, err := collabDelegateLeader(ctx, e, fresh, args)
			return res, false, err
		case "senior":
			var args collabDelegateSeniorArgs
			if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
				return "", false, fmt.Errorf("invalid delegate arguments: %w", err)
			}
			res, err := collabDelegateSenior(ctx, e, fresh, args)
			return res, false, err
		default:
			return "", false, fmt.Errorf("role %q cannot delegate work", role)
		}

	case toolNameSendPeer:
		var args collabSendPeerArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid send_peer arguments: %w", err)
		}
		res, err := collabSendPeer(e, fresh, args)
		return res, false, err

	case toolNameBoardPublish:
		var args collabBoardPublishArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid board_publish arguments: %w", err)
		}
		res, err := collabBoardPublish(e, fresh, args)
		return res, false, err

	case toolNameBoardRead:
		var args collabBoardReadArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid board_read arguments: %w", err)
		}
		res, err := collabBoardRead(e, fresh, args)
		return res, false, err

	case toolNameWait:
		if role == Leader {
			return "", false, errors.New("leader cannot call wait; acknowledge launches immediately and finish your turn")
		}
		if role != "senior" && role != "junior" {
			return "", false, fmt.Errorf("role %q cannot call wait", role)
		}
		var args collabWaitArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid wait arguments: %w", err)
		}
		return collabWait(e, fresh, args)

	case toolNameAskUser:
		var args collabAskUserArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid ask_user arguments: %w", err)
		}
		return collabAskUser(e, fresh, args)

	case toolNameMemoryPublish:
		var args collabMemoryPublishArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid memory_publish arguments: %w", err)
		}
		res, err := collabMemoryPublish(e, fresh, args)
		return res, false, err

	case toolNameMemorySearch:
		var args collabMemorySearchArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid memory_search arguments: %w", err)
		}
		res, err := collabMemorySearch(e, fresh, args)
		return res, false, err

	case toolNameControlAgent:
		if role != Leader && role != "senior" {
			return "", false, fmt.Errorf("role %q cannot control other agents", role)
		}
		var args collabControlAgentArgs
		if err := collabDecodeArgs(call.Function.Arguments, &args); err != nil {
			return "", false, fmt.Errorf("invalid control_agent arguments: %w", err)
		}
		res, err := collabControlAgent(e, fresh, args)
		return res, false, err

	default:
		return "", false, fmt.Errorf("unknown tool %q", name)
	}
}

func collabDecodeArgs(raw string, dst any) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	if err := json.Unmarshal([]byte(trimmed), dst); err != nil {
		return err
	}
	return nil
}

func toolDefBash() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameBash,
			Description: "Execute a bash command inside your bound workspace checkout (and host if configured). Set background: true for long-running commands (builds, benchmarks, monitors) — returns immediately with a job_id and log_file, keeps you steerable while running, and automatically wakes you with the exit code and output when finished. Optionally set timeout_seconds for foreground commands (default 300; set 0 for no timeout).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The bash command to execute.",
					},
					"background": map[string]any{
						"type":        "boolean",
						"description": "Optional (default false). Set true to run asynchronously in the background and return immediately with job_id, pid, and log_file; you will be automatically woken up when it finishes so you stay steerable while it runs.",
					},
					"timeout_seconds": map[string]any{
						"type":        "integer",
						"description": "Optional timeout in seconds for foreground commands (default 300). Set to 0 for no timeout (runs until completion or cancellation). For long-running tasks, prefer background: true.",
					},
				},
				"required": []string{"command"},
			},
		},
	}
}

func toolDefDelegateLeader() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameDelegate,
			Description: "Launch a new Group (Task) delegated to an available Senior (by existing ID/name, routed by expertise, or newly created). Returns immediately so you can acknowledge the launch to the user without blocking.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title": map[string]any{
						"type":        "string",
						"description": "Short descriptive Group/Task title.",
					},
					"instructions": map[string]any{
						"type":        "string",
						"description": "Preserve the user's original request concisely; add only essential context (workspace/host/constraints). Do NOT expand scope or prescribe exhaustive investigation checklists.",
					},
					"mode": map[string]any{
						"type":        "string",
						"enum":        []string{TaskModeQuick, TaskModeStandard, TaskModeDeep},
						"description": "Execution mode: 'quick' for simple questions/lookups/explanations (concise direct answer, no Juniors or board ceremony), 'standard' for focused coding/debugging/extraction (default), 'deep' for complex multi-agent research/engineering.",
					},
					"criteria": map[string]any{
						"type":        "string",
						"description": "Optional brief completion criteria (keep concise; omit or 1 line for quick questions).",
					},
					"senior": map[string]any{
						"type":        "string",
						"description": "Short distinct human first name for a new Senior (e.g., 'Nova', 'Iris', 'Ravi', 'Maya'), or an existing idle Senior's name/ID to reuse. Omit only to let the router pick an idle Senior.",
					},
					"expertise": map[string]any{
						"type":        "string",
						"description": "Optional role/expertise label (e.g., 'backend-go', 'security-review') used for routing or naming a new Senior.",
					},
					"project": map[string]any{
						"type":        "string",
						"description": "Optional target project (must be the active project or a registered policy project name/path).",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Optional subdirectory strictly inside the authorized project checkout. Unrestricted paths outside the project root are rejected.",
					},
					"host": map[string]any{
						"type":        "string",
						"description": "Optional remote host inventory ID (must appear in policy.Hosts allowlist).",
					},
					"read_only": map[string]any{
						"type":        "boolean",
						"description": "Optional. Set true for read-only inspection/analysis (enables concurrent read leases and instructs the Senior not to mutate files or remote state).",
					},
				},
				"required": []string{"title", "instructions"},
			},
		},
	}
}

func toolDefControlAgent() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameControlAgent,
			Description: "Directly pause, resume, or cancel an active agent (and its descendants) at the runtime control plane. ALWAYS use this instead of send_peer when the user asks to pause, stop, resume, or cancel work.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"pause", "resume", "cancel"},
						"description": "Control operation to execute immediately at the runtime layer.",
					},
					"target": map[string]any{
						"type":        "string",
						"description": "Target agent name (e.g., 'Iris'), agent ID, or 'all' (for Leader to control all active Seniors & Juniors).",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Optional short reason recorded with the control action.",
					},
				},
				"required": []string{"action", "target"},
			},
		},
	}
}

func toolDefDelegateSenior() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameDelegate,
			Description: "Delegate a named sub-assignment on your current Group/Task to an eligible idle Junior under you (or create a new Junior). Busy Juniors are never reused; the runtime checks parent/project/path/host/status eligibility and consults the router when eligible Juniors exist.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Short named assignment / Junior label (e.g., 'parser-impl', 'unit-tests').",
					},
					"instructions": map[string]any{
						"type":        "string",
						"description": "Full explicit assignment details, file/module boundaries, verification steps, and user constraints.",
					},
					"criteria": map[string]any{
						"type":        "string",
						"description": "Optional acceptance criteria specific to this Junior's slice (defaults to your Group's acceptance criteria).",
					},
					"junior": map[string]any{
						"type":        "string",
						"description": "Optional specific idle Junior ID or name under you to reuse.",
					},
					"expertise": map[string]any{
						"type":        "string",
						"description": "Optional specialization hint used when routing among idle Juniors.",
					},
					"project": map[string]any{
						"type":        "string",
						"description": "Optional target project (must match your current project or a registered policy project).",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Optional subdirectory strictly inside the authorized checkout path. Unrestricted paths are rejected.",
					},
					"host": map[string]any{
						"type":        "string",
						"description": "Optional remote host from policy allowlist (defaults to your bound host).",
					},
				},
				"required": []string{"name", "instructions"},
			},
		},
	}
}

func toolDefSendPeer() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameSendPeer,
			Description: "Send a durable direct message to an authorized peer, child, or parent (Juniors may message their parent Senior and ANY Junior peer across groups for knowledge exchange). Wakes active peers only; dormant recipients receive informational notifications on transcript and task board without waking idle jobs. Cross-group steer is refused, and cross-task messages never override target binding or read/write scope.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"to": map[string]any{
						"type":        "string",
						"description": "Recipient agent ID or display name.",
					},
					"message": map[string]any{
						"type":        "string",
						"description": "Explicit message body including instructions, findings, questions, or steering context.",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{"peer", "steer", "request", "response"},
						"description": "Optional message kind (default 'peer'; 'steer' is only allowed for Leader->active Senior or Senior->own active Junior in the same group; cross-group steer is refused).",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional explicit Task ID providing source context (must reference an existing task; never overrides recipient's task binding).",
					},
					"reply_to": map[string]any{
						"type":        "string",
						"description": "Optional existing Envelope ID that this message replies to (stale/unknown IDs are rejected).",
					},
					"refs": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional versioned artifact or evidence references (e.g., 'api-spec@v2'); stale superseded versions are rejected.",
					},
				},
				"required": []string{"to", "message"},
			},
		},
	}
}

func toolDefBoardPublish() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameBoardPublish,
			Description: "Publish verified evidence, decisions, findings, or versioned artifact references to a Task board so peers, Seniors, and Leader can inspect them.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{
						"type":        "string",
						"description": "Concise evidence, decision, test result, or artifact summary.",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{"evidence", "artifact", "build", "pass", "fail", "decision", "finding", "test_result", "blocker", "note"},
						"description": "Optional board entry kind (default 'evidence'). Use 'build' for versioned builds requiring verification, 'pass'/'fail' referencing that exact build@vN with config and evidence, or 'blocker' if blocked.",
					},
					"ref": map[string]any{
						"type":        "string",
						"description": "Optional artifact identifier/path (automatically versioned as '<ref>@v1', '<ref>@v2', ...; explicit stale/duplicate '@v<N>' versions are rejected).",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional target Task ID (defaults to your active Task).",
					},
				},
				"required": []string{"text"},
			},
		},
	}
}

func toolDefBoardRead() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameBoardRead,
			Description: "Read published evidence, versioned artifact references, member statuses, and recorded handoffs from your Task board or across Groups.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{
						"type":        "string",
						"description": "Optional Task ID to inspect (defaults to your active Task; Seniors and Leader may pass any Task ID, 'all', or omit when no active task to inspect all published boards).",
					},
					"kind": map[string]any{
						"type":        "string",
						"description": "Optional entry kind filter (e.g., 'evidence', 'artifact', 'decision').",
					},
					"ref": map[string]any{
						"type":        "string",
						"description": "Optional artifact ref filter (matches exact versioned ref or base artifact name across versions).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Optional maximum number of board entries per task (default 50).",
					},
				},
			},
		},
	}
}

func toolDefWait() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameWait,
			Description: "Suspend your current session in waiting_peer or waiting_resource until awakened by a child handoff, peer message, or resource release.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"reason": map[string]any{
						"type":        "string",
						"description": "Clear explanation of what peer response, child handoff, or resource you are waiting for.",
					},
					"kind": map[string]any{
						"type":        "string",
						"enum":        []string{"peer", "resource"},
						"description": "Optional wait type (default 'peer' -> waiting_peer; 'resource' -> waiting_resource).",
					},
					"for_agents": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional list of active agent IDs or names you are waiting on (stale/unknown or already-finished agents are rejected).",
					},
				},
				"required": []string{"reason"},
			},
		},
	}
}

func toolDefAskUser() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameAskUser,
			Description: "Ask the user a blocking decision question with concrete options, routed via Leader. Suspends your session in waiting_user until the user answers.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"question": map[string]any{
						"type":        "string",
						"description": "Clear, concise question requiring a user decision.",
					},
					"options": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "Optional concrete choices for the user (put recommended option first).",
					},
					"context": map[string]any{
						"type":        "string",
						"description": "Optional brief context explaining why this cannot be decided autonomously.",
					},
				},
				"required": []string{"question"},
			},
		},
	}
}

func toolDefMemoryPublish() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameMemoryPublish,
			Description: "Publish durable, reusable knowledge to shared long-term memory scoped either to the current project or globally across all projects.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind": map[string]any{
						"type":        "string",
						"description": "Knowledge category (e.g., 'architecture', 'convention', 'decision', 'fact', 'pitfall', 'constraint').",
					},
					"text": map[string]any{
						"type":        "string",
						"description": "Concise durable fact, convention, or decision to share across sessions.",
					},
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{"project", "global"},
						"description": "Optional visibility scope (default 'project'; use 'global' for cross-project conventions/knowledge).",
					},
				},
				"required": []string{"kind", "text"},
			},
		},
	}
}

func toolDefMemorySearch() llm.Tool {
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        toolNameMemorySearch,
			Description: "Search shared long-term memory across project-scoped, global, or all-project knowledge.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Optional search keywords (omit to list most recent memories in scope).",
					},
					"scope": map[string]any{
						"type":        "string",
						"enum":        []string{"project", "global", "all"},
						"description": "Optional scope filter (default 'project' which includes current project + global; 'global' for global only; 'all' for all projects).",
					},
					"kind": map[string]any{
						"type":        "string",
						"description": "Optional category filter (e.g., 'architecture', 'decision', 'pitfall').",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Optional maximum number of results (default 15, max 50).",
					},
				},
			},
		},
	}
}

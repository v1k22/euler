# Euler Ultra

**One conversation, many independently resumable agents.** `euler ultra` is an opt-in Go runtime. `euler`, `euler -p` and existing session/provider settings remain the classic interface. Neither Pi nor a second harness is required. The following is the V1 design contract; see the README for tested capabilities and limitations.

## Ownership is not communication

```text
 Developer ⇄ inline TUI ⇄ local runtime ⇄ durable state
              │              │
           attached       Leader ── pure orchestration, no shell
           agent             ├── Senior: owns an outcome, may execute
                             │   ├── Junior A: one resumable session
                             │   └── Junior B: one resumable session
                             └── Senior: independent task group
```

The Leader remains available while work proceeds. A Senior may work alone or assemble a temporary group. A Junior is a session, not a process or an extra hierarchy level. The runtime can stop a worker without retiring its identity. Only one turn may mutate a given session at once. Independent sessions can run concurrently. Developers can name specialists or let the system create them on demand.

Direct peer communication, including across groups, is independent of the reporting tree. The owning Senior approves new assignments and resources; messaging does not grant write access. Addressed messages are distinct from published task evidence. Peers can read published context without starting another inference. Each Junior hands off its own results. The Senior checks acceptance criteria and consolidates outcomes for the Leader.

For example, two Juniors can implement model support in different frameworks while a third prepares references. The evaluator tests each available build independently. Results should identify both build and configuration; a pass on A1 is not a pass on A2. The group stays accountable for any blocked validation.

## Routing, memory and continuity

Conversation focus, active project and TUI input recipient are separate. A project can be a repository, an objective spanning multiple repositories, or research with no edits. Reading about a second project does not silently change the first. Resolve the workspace before mutation. A project switch never retargets an existing task.

For each assignment, prefer an eligible existing session. A router sees identifiers and short summaries rather than raw transcripts. A valid match resumes that session; otherwise create a new one. Ask about ambiguity rather than guessing which checkout or experiment to modify. A Senior owns the task, not all knowledge about its domain.

| Record | Purpose |
|---|---|
| Leader registry | Senior name and a few bullets on expertise and previous outcomes. |
| Junior summary | Up to five lines for routing, published after reporting to the Senior. |
| Handoff | Detailed outcome, evidence, failures and remaining work; preserved separately from the index. |
| Task board | Members, dependencies, blockers, decisions and versioned results. |
| Long-term knowledge | Shared facts, procedures, episodes and skills; scoped retrieval, no private long-term silos. |

Keep full session state independent from the model's working context. Compact with role-appropriate summaries, retain user intent and recent complete tool exchanges, and target a 50–100k token working budget subject to the model window. Authority, leases, outstanding questions and work ownership must not rely on compaction. Evict least recently used eligible inactive Juniors and their summaries together, never user files or live dependencies.

## Control and failure boundaries

- Autonomy within the authorized assignment. Explicit restrictions such as READONLY follow delegated work. The Leader is the user clarification channel. Queue labeled questions with an optional recommendation and a free-text choice. Notify without interrupting drafts and bind the answer to the originating request, never the currently visible agent.
- A lease schedules a resource; it is not permission. Coordinate canonical overlapping paths and exclusive remote machines centrally. Existing checkouts are allowed; preserve user changes. Reserve scarce machines only during relevant phases, atomically acquire conflicting resources and prevent deadlocks. A lease manager cannot coordinate unrelated processes that bypass it.
- A client disconnect should not kill agents. On restart, restore pending questions, jobs and queues. Reconcile surviving processes before granting leases. Never retry an uncertain mutation automatically.
- Each role gets a policy-selected model. The initial test profile uses `opencode-go/deepseek-v4.1-flash`, high effort, for every model call. CLI role flags override policy at startup. Runtime data, jobs, policies and session histories are private and separate from classic sessions.

## Terminal experience

The inline conversation is primary. Show the active tree in the strip below input, including completed members of active groups. `/agent-view` makes that tree interactive; arrows navigate, Enter attaches, Escape cancels selection. The selected agent receives direct steering. Select Leader to return. Keep input recipients visible, drafts independent, and background work running. No separate dashboard or web UI is required for V1.

## Acceptance scenarios

1. Reconnect while a task runs; no duplicate turn or side effect. An interrupted uncertain job requires reconciliation.
2. Ask at one agent, switch to another, answer the first question, and verify delivery only to the origin. Reject a duplicate answer.
3. Two requests for the same path or host serialize; independent resources can progress. Read-only work cannot mutate the target.
4. Two experiments use the same repo and machine but different models. Resume by objective, not just host. A read-only historical query can use evidence from multiple groups.
5. Trigger compaction and eviction with outstanding work. Keep original instructions, active sessions, handoffs and user files intact.

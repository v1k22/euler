# Ultra test log and next checks

Use a private `EULER_ULTRA_DIR` and a separate scratch project. Start from the project, not from the directory containing the binary. Record the commit, provider/model/effort, task and agent IDs, expected behavior, observed behavior, and whether a process was still running. Keep prompts and logs with private inputs out of Git. Check `euler ultra status` before and after reconnecting.

## Initial checks on the first integrated checkpoint

- [x] Build, vet and normal suite; race-enabled suite on Linux amd64.
- [x] Live OpenCode Go DeepSeek V4.1 Flash high: Leader → Mark → Sam read a known file in a read-only group, and reported its exact line back through both handoffs.
- [x] Detached and restarted the daemon. A terminal integration check opened `/agent-view`, navigated to Sam with arrows, inspected Sam's own transcript and returned to Leader.
- [x] A new writable assignment explicitly requesting the same Mark and Sam reused both IDs. The scratch file gained exactly one new line. The earlier read-only task retained its original report.

## Next tests for the developer

- [ ] Launch two unrelated groups and type while a third agent asks a question. Check draft preservation and recipient labels on a narrow terminal.
- [ ] Compare router choices for two related models on the same hardware without specifying agent IDs. Check the original checkout before changes.
- [ ] Complete a two-framework, one-evaluator group, replacing one build after validation. Check that results are tied to the right revisions.
- [ ] Exercise large conversations, compaction, LRU eviction and long-lived shared memory. Check startup time, snapshot size, latency and token cost.
- [ ] Exercise a remote host in an isolated test account after checking policy and equipment availability. Do not assume local shell restrictions apply remotely.
- [ ] Interrupt a real long-running operation and verify reconciliation before any retry. Check for survivors before releasing resources.

Recovery note: stop the test daemon before replacing binaries or backing up its data. Use a fresh test directory when switching to an incompatible older build. Classic Euler remains available without the `ultra` subcommand.

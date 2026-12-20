package ultra

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const phasePollInterval = 50 * time.Millisecond

type phaseReservation struct {
	path string
	gen  uint64
}

type phaseFlight struct {
	agentID string
	path    string
}

// editReservations manages per-Engine in-memory local path edit reservations
// across multi-command turns alongside transient in-flight local readonly calls.
// Its zero value is ready for use.
type editReservations struct {
	mu             sync.Mutex
	owners         map[string]phaseReservation
	readers        map[uint64]phaseFlight
	pendingWriters map[uint64]phaseFlight
	nextGen        uint64
	waitCh         chan struct{}
}

// endEdit releases any local in-memory edit reservation held by agentID and
// wakes agents blocked on overlapping paths.
func (e *Engine) endEdit(agentID string) {
	if e == nil {
		return
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return
	}
	e.edits.phaseRelease(agentID)
}

// runBoundCommand wraps e.shell with hybrid per-Engine local edit reservations.
// Eligible local WRITE commands retain their canonical path reservation across
// multiple tool calls in a turn until endEdit, cancel, or fatal execution error.
// Local READONLY commands block during overlapping edits and release immediately
// after e.shell returns. Remote commands stay per-command via e.shell leases.
func (e *Engine) runBoundCommand(ctx context.Context, a Agent, command string) (string, error) {
	if e == nil || e.store == nil {
		return "", errors.New("ultra phase: engine store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		e.endEdit(a.ID)
		return "", err
	}

	target, err := phaseValidate(e.store, e.policy, a, command)
	if err != nil {
		if id := strings.TrimSpace(a.ID); id != "" && phaseVerifyRunnable(e.store, id) != nil {
			e.endEdit(id)
		}
		return "", err
	}

	// Nonlocal commands never take local edit reservations; remote leases stay per command.
	if target.host != "" {
		e.endEdit(target.agentID)
		return e.shell(ctx, a, command)
	}

	if target.readOnly {
		return e.phaseRunReadOnly(ctx, a, target, command)
	}
	return e.phaseRunWrite(ctx, a, target, command)
}

func (e *Engine) phaseRunWrite(ctx context.Context, a Agent, target shellValidatedTarget, command string) (string, error) {
	enteredWaiting := false
	prevStatus := "running"
	var pendingToken uint64
	defer func() {
		if pendingToken != 0 {
			e.edits.phaseClearPendingWriter(pendingToken)
		}
	}()

	var gen uint64
	for {
		if err := ctx.Err(); err != nil {
			if enteredWaiting {
				phaseRestoreWaiting(e.store, target.agentID, prevStatus)
			}
			e.endEdit(target.agentID)
			return "", err
		}

		var (
			acquired      bool
			waitCh        <-chan struct{}
			conflictOwner string
			conflictPath  string
		)
		acquired, gen, waitCh, conflictOwner, conflictPath = e.edits.phaseTryAcquireWrite(target.agentID, target.workDir, &pendingToken)
		if acquired {
			break
		}

		if err := phaseMarkWaiting(e.store, target.agentID, conflictOwner, conflictPath, enteredWaiting, &prevStatus); err != nil {
			return "", err
		}
		enteredWaiting = true

		if err := phaseWaitSignal(ctx, waitCh); err != nil {
			phaseRestoreWaiting(e.store, target.agentID, prevStatus)
			return "", err
		}
	}

	if enteredWaiting {
		if err := phaseFinishWait(e.store, target.agentID, prevStatus); err != nil {
			e.edits.phaseReleaseIfGen(target.agentID, gen)
			return "", err
		}
	}

	out, err := e.shell(ctx, a, command)
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		e.endEdit(target.agentID)
		return out, err
	}
	if phaseShouldReleaseOnShellErr(e.store, target.agentID, out, err) {
		e.edits.phaseReleaseIfGen(target.agentID, gen)
	} else if err == nil && phaseVerifyRunnable(e.store, target.agentID) != nil {
		e.edits.phaseReleaseIfGen(target.agentID, gen)
	}
	return out, err
}

func (e *Engine) phaseRunReadOnly(ctx context.Context, a Agent, target shellValidatedTarget, command string) (string, error) {
	enteredWaiting := false
	prevStatus := "running"

	for {
		if err := ctx.Err(); err != nil {
			if enteredWaiting {
				phaseRestoreWaiting(e.store, target.agentID, prevStatus)
			}
			return "", err
		}

		entered, token, waitCh, conflictOwner, conflictPath := e.edits.phaseTryEnterReadOnly(target.agentID, target.workDir)
		if entered {
			defer e.edits.phaseExitReadOnly(token)
			if enteredWaiting {
				if err := phaseFinishWait(e.store, target.agentID, prevStatus); err != nil {
					return "", err
				}
			}
			return e.shell(ctx, a, command)
		}

		if err := phaseMarkWaiting(e.store, target.agentID, conflictOwner, conflictPath, enteredWaiting, &prevStatus); err != nil {
			return "", err
		}
		enteredWaiting = true

		if err := phaseWaitSignal(ctx, waitCh); err != nil {
			phaseRestoreWaiting(e.store, target.agentID, prevStatus)
			return "", err
		}
	}
}

func (r *editReservations) phaseWaitChLocked() <-chan struct{} {
	if r.waitCh == nil {
		r.waitCh = make(chan struct{})
	}
	return r.waitCh
}

func (r *editReservations) phaseBroadcastLocked() {
	if r.waitCh != nil {
		close(r.waitCh)
		r.waitCh = make(chan struct{})
	}
}

func (r *editReservations) phaseFindOwnerConflictLocked(agentID, canonPath string) (string, string) {
	if len(r.owners) == 0 {
		return "", ""
	}
	ids := make([]string, 0, len(r.owners))
	for id := range r.owners {
		if id != agentID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		res := r.owners[id]
		if leasePathsOverlap(res.path, canonPath) {
			return id, res.path
		}
	}
	return "", ""
}

func (r *editReservations) phaseFindFlightConflictLocked(flights map[uint64]phaseFlight, agentID, canonPath string) (string, string) {
	if len(flights) == 0 {
		return "", ""
	}
	tokens := make([]uint64, 0, len(flights))
	for tok := range flights {
		tokens = append(tokens, tok)
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i] < tokens[j] })
	for _, tok := range tokens {
		f := flights[tok]
		if f.agentID == agentID {
			continue
		}
		if leasePathsOverlap(f.path, canonPath) {
			return f.agentID, f.path
		}
	}
	return "", ""
}

func (r *editReservations) phaseTryAcquireWrite(agentID, canonPath string, pendingToken *uint64) (bool, uint64, <-chan struct{}, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cur, has := r.owners[agentID]
	if has && cur.path == canonPath {
		if *pendingToken != 0 {
			delete(r.pendingWriters, *pendingToken)
			*pendingToken = 0
		}
		return true, cur.gen, nil, "", ""
	}

	conflictOwner, conflictPath := r.phaseFindOwnerConflictLocked(agentID, canonPath)
	if conflictOwner == "" {
		conflictOwner, conflictPath = r.phaseFindFlightConflictLocked(r.readers, agentID, canonPath)
	}
	if conflictOwner != "" {
		// Release any prior path held by this agent before waiting so hold-and-wait
		// deadlocks across agents cannot occur.
		if has {
			delete(r.owners, agentID)
			r.phaseBroadcastLocked()
		}
		if *pendingToken == 0 {
			if r.pendingWriters == nil {
				r.pendingWriters = make(map[uint64]phaseFlight)
			}
			r.nextGen++
			*pendingToken = r.nextGen
			r.pendingWriters[*pendingToken] = phaseFlight{agentID: agentID, path: canonPath}
		}
		return false, 0, r.phaseWaitChLocked(), conflictOwner, conflictPath
	}

	if r.owners == nil {
		r.owners = make(map[string]phaseReservation)
	}
	r.nextGen++
	gen := r.nextGen
	r.owners[agentID] = phaseReservation{path: canonPath, gen: gen}
	if *pendingToken != 0 {
		delete(r.pendingWriters, *pendingToken)
		*pendingToken = 0
	}
	if has {
		// Prior path was replaced; wake any waiters on the previous path.
		r.phaseBroadcastLocked()
	}
	return true, gen, nil, "", ""
}

func (r *editReservations) phaseClearPendingWriter(token uint64) {
	if token == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.pendingWriters[token]; ok {
		delete(r.pendingWriters, token)
		r.phaseBroadcastLocked()
	}
}

func (r *editReservations) phaseTryEnterReadOnly(agentID, canonPath string) (bool, uint64, <-chan struct{}, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// If this agent previously held a write reservation (e.g., steered to READONLY
	// mid-turn), release it immediately so readonly agents never retain edits.
	if _, has := r.owners[agentID]; has {
		delete(r.owners, agentID)
		r.phaseBroadcastLocked()
	}

	conflictOwner, conflictPath := r.phaseFindOwnerConflictLocked(agentID, canonPath)
	if conflictOwner == "" {
		conflictOwner, conflictPath = r.phaseFindFlightConflictLocked(r.pendingWriters, agentID, canonPath)
	}
	if conflictOwner != "" {
		return false, 0, r.phaseWaitChLocked(), conflictOwner, conflictPath
	}

	if r.readers == nil {
		r.readers = make(map[uint64]phaseFlight)
	}
	r.nextGen++
	token := r.nextGen
	r.readers[token] = phaseFlight{agentID: agentID, path: canonPath}
	return true, token, nil, "", ""
}

func (r *editReservations) phaseExitReadOnly(token uint64) {
	if token == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.readers[token]; ok {
		delete(r.readers, token)
		r.phaseBroadcastLocked()
	}
}

func (r *editReservations) phaseRelease(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.owners[agentID]; ok {
		delete(r.owners, agentID)
		r.phaseBroadcastLocked()
	}
}

func (r *editReservations) phaseReleaseIfGen(agentID string, gen uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.owners[agentID]; ok && cur.gen == gen {
		delete(r.owners, agentID)
		r.phaseBroadcastLocked()
	}
}

func (r *editReservations) phaseOwnerPath(agentID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.owners[agentID]
	return cur.path, ok
}

func phaseAgentBlockedStatus(status string) bool {
	switch status {
	case "idle", "waiting_user", "waiting_peer", "paused", "cancelled", "failed", "completed", "recovery":
		return true
	default:
		return false
	}
}

func phaseValidate(store *Store, policy Policy, a Agent, command string) (shellValidatedTarget, error) {
	target, err := shellValidateContext(store, policy, a, command)
	if err != nil {
		return shellValidatedTarget{}, err
	}
	if err := phaseVerifyRunnable(store, target.agentID); err != nil {
		return shellValidatedTarget{}, err
	}
	return target, nil
}

func phaseVerifyRunnable(store *Store, agentID string) error {
	return store.View(func(st *State) error {
		if st.Agents == nil || st.Agents[agentID] == nil {
			return fmt.Errorf("ultra phase: agent %q not found", agentID)
		}
		ag := st.Agents[agentID]
		if phaseAgentBlockedStatus(ag.Status) {
			return fmt.Errorf("ultra phase: agent %q cannot run commands in status %q", agentID, ag.Status)
		}
		return nil
	})
}

func phaseMarkWaiting(store *Store, agentID, conflictOwner, conflictPath string, enteredWaiting bool, prevStatus *string) error {
	if enteredWaiting {
		var needUpdate bool
		err := store.View(func(st *State) error {
			if st.Agents == nil || st.Agents[agentID] == nil {
				return fmt.Errorf("ultra phase: agent %q not found", agentID)
			}
			ag := st.Agents[agentID]
			if ag.Status == "waiting_resource" {
				return nil
			}
			if phaseAgentBlockedStatus(ag.Status) {
				return fmt.Errorf("ultra phase: agent %q is %s", agentID, ag.Status)
			}
			needUpdate = true
			return nil
		})
		if err != nil || !needUpdate {
			return err
		}
	}

	return store.Update(func(st *State) error {
		if st.Agents == nil || st.Agents[agentID] == nil {
			return fmt.Errorf("ultra phase: agent %q not found", agentID)
		}
		ag := st.Agents[agentID]
		if phaseAgentBlockedStatus(ag.Status) {
			return fmt.Errorf("ultra phase: agent %q is %s", agentID, ag.Status)
		}
		if !enteredWaiting && ag.Status != "" && ag.Status != "waiting_resource" {
			*prevStatus = ag.Status
		}
		ts := now()
		if ag.Status != "waiting_resource" {
			ag.Status = "waiting_resource"
			ag.Updated = ts
		}
		if !enteredWaiting {
			ag.Transcript = append(ag.Transcript, Line{
				Kind: "status",
				Text: fmt.Sprintf("waiting for edit reservation (path %s held by %s)", conflictPath, conflictOwner),
				At:   ts,
			})
		}
		return nil
	})
}

func phaseFinishWait(store *Store, agentID, prevStatus string) error {
	return store.Update(func(st *State) error {
		if st.Agents == nil || st.Agents[agentID] == nil {
			return fmt.Errorf("ultra phase: agent %q not found", agentID)
		}
		ag := st.Agents[agentID]
		if ag.Status == "waiting_resource" {
			ag.Status = prevStatus
			ag.Updated = now()
			return nil
		}
		if phaseAgentBlockedStatus(ag.Status) {
			return fmt.Errorf("ultra phase: agent %q is %s", agentID, ag.Status)
		}
		return nil
	})
}

func phaseRestoreWaiting(store *Store, agentID, prevStatus string) {
	_ = store.Update(func(st *State) error {
		if st.Agents == nil {
			return nil
		}
		ag := st.Agents[agentID]
		if ag != nil && ag.Status == "waiting_resource" {
			ag.Status = prevStatus
			ag.Updated = now()
		}
		return nil
	})
}

func phaseWaitSignal(ctx context.Context, waitCh <-chan struct{}) error {
	timer := time.NewTimer(phasePollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-waitCh:
		return nil
	case <-timer.C:
		return nil
	}
}

func phaseShouldReleaseOnShellErr(store *Store, agentID, out string, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errLeaseRecovery) {
		return true
	}
	if out == "" {
		return true
	}
	return phaseVerifyRunnable(store, agentID) != nil
}

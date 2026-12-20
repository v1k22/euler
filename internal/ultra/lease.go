package ultra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	leaseStatusAcquired  = "acquired"
	leaseStatusLaunching = "launching"
	leaseStatusRunning   = "running"
	leaseStatusRecovery  = "recovery"

	leasePollInterval = 50 * time.Millisecond
)

var (
	errLeaseInvalidSpec = errors.New("ultra lease: invalid lease specification")
	errLeaseRecovery    = errors.New("ultra lease: resource locked in recovery")
)

type leaseRecoveryError struct {
	Resource string
	Owner    string
	Job      string
}

func (e *leaseRecoveryError) Error() string {
	return fmt.Sprintf("ultra lease: resource %s is locked in recovery (owner=%s job=%s); manual reconciliation required", e.Resource, e.Owner, e.Job)
}

func (e *leaseRecoveryError) Unwrap() error {
	return errLeaseRecovery
}

// leaseSpec describes an atomic set of canonical paths and/or remote hosts to lease.
type leaseSpec struct {
	Owner string
	Job   string
	Mode  string // LeaseModeRead ("read") or LeaseModeWrite ("write", default)
	Paths []string
	Hosts []string
}

// leaseHandle tracks an acquired atomic lease set through execution until safe release.
type leaseHandle struct {
	store    *Store
	owner    string
	job      string
	keys     []string
	paths    []string
	hosts    []string
	mu       sync.Mutex
	released bool
}

// leaseNotifyHub provides lock-free broadcast wakeups per Store so waiting agents
// retry immediately on release without adding fields to Engine.
type leaseNotifyHub struct {
	mu       sync.Mutex
	channels map[*Store]chan struct{}
}

var globalLeaseHub = &leaseNotifyHub{
	channels: make(map[*Store]chan struct{}),
}

func (h *leaseNotifyHub) waitCh(s *Store) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch, ok := h.channels[s]
	if !ok {
		ch = make(chan struct{})
		h.channels[s] = ch
	}
	return ch
}

func (h *leaseNotifyHub) broadcast(s *Store) {
	h.mu.Lock()
	ch, ok := h.channels[s]
	if ok {
		close(ch)
		h.channels[s] = make(chan struct{})
	}
	h.mu.Unlock()
}

func leasePathKey(canonPath string) string {
	return "path:" + canonPath
}

func leaseHostKey(host string) string {
	return "host:" + host
}

func leaseReadPathKey(canonPath, job string) string {
	return "read:path:" + canonPath + ":" + job
}

func leaseReadHostKey(host, job string) string {
	return "read:host:" + host + ":" + job
}

func leaseEffectiveMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), LeaseModeRead) {
		return LeaseModeRead
	}
	return LeaseModeWrite
}

// leaseCanonicalPath normalizes an absolute path and resolves symlinks across
// existing path components so symlinked workspaces cannot bypass overlap checks.
func leaseCanonicalPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("ultra lease: empty path")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("ultra lease: path contains NUL byte")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("ultra lease: path %q must be absolute", raw)
	}
	cleaned := filepath.Clean(raw)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("ultra lease: canonicalize %q: %w", raw, err)
	}

	// Walk up to the deepest existing ancestor so symlinks in parent prefixes are
	// still resolved when a leaf path does not yet exist.
	var suffix []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, filepath.Clean(resolved))
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("ultra lease: canonicalize ancestor of %q: %w", raw, err)
		}
	}
}

// leasePathsOverlap reports whether two cleaned absolute paths are identical or
// have a parent/child relationship on a path separator boundary.
func leasePathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	if a == "/" || b == "/" {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// leasePathWithin reports whether target equals root or is a strict descendant
// of root on a path separator boundary. Both arguments must be cleaned absolute paths.
func leasePathWithin(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if !filepath.IsAbs(root) || !filepath.IsAbs(target) {
		return false
	}
	if target == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	return strings.HasPrefix(target, root+"/")
}

// leaseValidateHostSyntax validates that host is a single safe remote inventory
// machine identifier. It explicitly rejects wildcard targets ("all") and
// multi-host strings (spaces, commas, etc.).
func leaseValidateHostSyntax(host string) error {
	if host == "" {
		return errors.New("ultra lease: empty host")
	}
	if strings.EqualFold(host, "all") {
		return fmt.Errorf("ultra lease: wildcard host %q is not permitted as a single leased machine", host)
	}
	if len(host) > 253 {
		return fmt.Errorf("ultra lease: host %q exceeds maximum length", host)
	}
	if host[0] == '-' {
		return fmt.Errorf("ultra lease: unsafe host name %q", host)
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		valid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !valid {
			return fmt.Errorf("ultra lease: invalid character in host %q (must be a single inventory host name)", host)
		}
	}
	return nil
}

// leaseValidateHost validates a single remote CLI inventory host name against policy.Hosts.
func leaseValidateHost(host string, allowlist []string) error {
	if err := leaseValidateHostSyntax(host); err != nil {
		return err
	}
	for _, allowed := range allowlist {
		if strings.EqualFold(strings.TrimSpace(allowed), "all") {
			continue
		}
		if allowed == host {
			return nil
		}
	}
	return fmt.Errorf("ultra lease: host %q is not in policy.Hosts allowlist", host)
}

func leaseNormalizeSpec(spec leaseSpec) (leaseSpec, error) {
	owner := strings.TrimSpace(spec.Owner)
	job := strings.TrimSpace(spec.Job)
	if owner == "" || job == "" {
		return leaseSpec{}, fmt.Errorf("%w: owner and job are required", errLeaseInvalidSpec)
	}
	if len(spec.Paths) == 0 && len(spec.Hosts) == 0 {
		return leaseSpec{}, fmt.Errorf("%w: at least one path or host is required", errLeaseInvalidSpec)
	}

	pathSet := make(map[string]struct{}, len(spec.Paths))
	paths := make([]string, 0, len(spec.Paths))
	for _, raw := range spec.Paths {
		cp, err := leaseCanonicalPath(raw)
		if err != nil {
			return leaseSpec{}, err
		}
		if _, dup := pathSet[cp]; !dup {
			pathSet[cp] = struct{}{}
			paths = append(paths, cp)
		}
	}
	sort.Strings(paths)

	hostSet := make(map[string]struct{}, len(spec.Hosts))
	hosts := make([]string, 0, len(spec.Hosts))
	for _, raw := range spec.Hosts {
		h := strings.TrimSpace(raw)
		if h == "" {
			return leaseSpec{}, fmt.Errorf("%w: empty host in set", errLeaseInvalidSpec)
		}
		if err := leaseValidateHostSyntax(h); err != nil {
			return leaseSpec{}, err
		}
		if _, dup := hostSet[h]; !dup {
			hostSet[h] = struct{}{}
			hosts = append(hosts, h)
		}
	}
	sort.Strings(hosts)

	return leaseSpec{
		Owner: owner,
		Job:   job,
		Mode:  leaseEffectiveMode(spec.Mode),
		Paths: paths,
		Hosts: hosts,
	}, nil
}

func leaseFindConflict(existing map[string]*Lease, req leaseSpec) (*Lease, string) {
	if len(existing) == 0 {
		return nil, ""
	}
	reqMode := leaseEffectiveMode(req.Mode)
	keys := make([]string, 0, len(existing))
	for k := range existing {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		l := existing[k]
		if l == nil {
			continue
		}
		// Shared read leases coexist concurrently; write and recovery leases remain exclusive.
		if l.Status != leaseStatusRecovery && reqMode == LeaseModeRead && leaseEffectiveMode(l.Mode) == LeaseModeRead {
			continue
		}
		if l.Path != "" {
			lp := filepath.Clean(l.Path)
			if cp, err := leaseCanonicalPath(lp); err == nil {
				lp = cp
			}
			for _, p := range req.Paths {
				if leasePathsOverlap(p, lp) {
					return l, "path " + lp
				}
			}
		}
		if l.Host != "" {
			for _, h := range req.Hosts {
				if l.Host == h {
					return l, "host " + l.Host
				}
			}
		}
	}
	return nil, ""
}

func leaseAgentBlockedStatus(status string) bool {
	switch status {
	case "paused", "cancelled", "failed", "completed", "recovery":
		return true
	default:
		return false
	}
}

// leaseAcquire transactionally acquires the entire requested path/host set
// atomically (all-or-nothing, preventing AB/BA deadlocks). While any resource
// in the set is actively held, the owner agent is marked waiting_resource and
// blocks until the full set becomes available or ctx is cancelled.
func leaseAcquire(ctx context.Context, store *Store, rawSpec leaseSpec) (*leaseHandle, error) {
	if store == nil {
		return nil, errors.New("ultra lease: nil store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	spec, err := leaseNormalizeSpec(rawSpec)
	if err != nil {
		return nil, err
	}

	enteredWaiting := false
	prevStatus := "running"

	restoreWaiting := func() {
		if !enteredWaiting {
			return
		}
		_ = store.Update(func(st *State) error {
			if st.Agents == nil {
				return nil
			}
			ag := st.Agents[spec.Owner]
			if ag != nil && ag.Status == "waiting_resource" {
				ag.Status = prevStatus
				ag.Updated = now()
			}
			return nil
		})
	}

	for {
		if err := ctx.Err(); err != nil {
			restoreWaiting()
			return nil, err
		}

		// Grab notification channel before checking store to avoid lost wakeups.
		waitCh := globalLeaseHub.waitCh(store)

		acquired := false
		var keys []string
		err := store.Update(func(st *State) error {
			if st.Leases == nil {
				st.Leases = make(map[string]*Lease)
			}
			var ag *Agent
			if st.Agents != nil {
				ag = st.Agents[spec.Owner]
			}
			if ag != nil {
				if leaseAgentBlockedStatus(ag.Status) {
					return fmt.Errorf("ultra lease: agent %q is %s", spec.Owner, ag.Status)
				}
				if !enteredWaiting && ag.Status != "" && ag.Status != "waiting_resource" {
					prevStatus = ag.Status
				}
			}

			conflict, resource := leaseFindConflict(st.Leases, spec)
			if conflict != nil {
				if conflict.Status == leaseStatusRecovery {
					if enteredWaiting && ag != nil && ag.Status == "waiting_resource" {
						ag.Status = prevStatus
						ag.Updated = now()
					}
					return &leaseRecoveryError{
						Resource: resource,
						Owner:    conflict.Owner,
						Job:      conflict.Job,
					}
				}
				if ag != nil {
					ts := now()
					if ag.Status != "waiting_resource" {
						ag.Status = "waiting_resource"
						ag.Updated = ts
					}
					if !enteredWaiting {
						ag.Transcript = append(ag.Transcript, Line{
							Kind: "status",
							Text: fmt.Sprintf("waiting for resource lease (%s held by %s)", resource, conflict.Owner),
							At:   ts,
						})
					}
				}
				return nil
			}

			ts := now()
			keys = make([]string, 0, len(spec.Paths)+len(spec.Hosts))
			mode := leaseEffectiveMode(spec.Mode)
			for _, p := range spec.Paths {
				k := leasePathKey(p)
				if mode == LeaseModeRead {
					k = leaseReadPathKey(p, spec.Job)
				}
				st.Leases[k] = &Lease{
					Owner:   spec.Owner,
					Path:    p,
					Job:     spec.Job,
					Status:  leaseStatusAcquired,
					Mode:    mode,
					PID:     0,
					Updated: ts,
				}
				keys = append(keys, k)
			}
			for _, h := range spec.Hosts {
				k := leaseHostKey(h)
				if mode == LeaseModeRead {
					k = leaseReadHostKey(h, spec.Job)
				}
				st.Leases[k] = &Lease{
					Owner:   spec.Owner,
					Host:    h,
					Job:     spec.Job,
					Status:  leaseStatusAcquired,
					Mode:    mode,
					PID:     0,
					Updated: ts,
				}
				keys = append(keys, k)
			}
			if ag != nil && ag.Status == "waiting_resource" {
				ag.Status = prevStatus
				ag.Updated = ts
			}
			acquired = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		if acquired {
			return &leaseHandle{
				store: store,
				owner: spec.Owner,
				job:   spec.Job,
				keys:  keys,
				paths: spec.Paths,
				hosts: spec.Hosts,
			}, nil
		}

		enteredWaiting = true

		timer := time.NewTimer(leasePollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			restoreWaiting()
			return nil, ctx.Err()
		case <-waitCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (h *leaseHandle) markLaunching() error {
	return h.updateStatus(leaseStatusLaunching, 0)
}

func (h *leaseHandle) markRunning(pid int) error {
	return h.updateStatus(leaseStatusRunning, pid)
}

func (h *leaseHandle) updateStatus(status string, pid int) error {
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return errors.New("ultra lease: handle already released")
	}
	h.mu.Unlock()

	return h.store.Update(func(st *State) error {
		if st.Leases == nil {
			return errors.New("ultra lease: missing leases map")
		}
		ts := now()
		for _, k := range h.keys {
			l := st.Leases[k]
			if l == nil || l.Job != h.job {
				return fmt.Errorf("ultra lease: lost lease %q for job %s", k, h.job)
			}
			l.Status = status
			if pid > 0 {
				l.PID = pid
			}
			l.Updated = ts
		}
		return nil
	})
}

func (h *leaseHandle) markRecovery(reason string) error {
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return nil
	}
	h.released = true
	h.mu.Unlock()

	err := h.store.Update(func(st *State) error {
		ts := now()
		if st.Leases != nil {
			for _, k := range h.keys {
				l := st.Leases[k]
				if l != nil && l.Job == h.job {
					l.Status = leaseStatusRecovery
					l.Updated = ts
				}
			}
		}
		if st.Agents != nil {
			if ag := st.Agents[h.owner]; ag != nil {
				if ag.Status != "completed" && ag.Status != "cancelled" && ag.Status != "failed" {
					ag.Status = "recovery"
				}
				ag.Summary = reason
				ag.Updated = ts
				ag.Transcript = append(ag.Transcript, Line{
					Kind: "error",
					Text: reason,
					At:   ts,
				})
			}
		}
		return nil
	})
	globalLeaseHub.broadcast(h.store)
	return err
}

func (h *leaseHandle) release() error {
	h.mu.Lock()
	if h.released {
		h.mu.Unlock()
		return nil
	}
	h.released = true
	h.mu.Unlock()

	err := h.store.Update(func(st *State) error {
		if st.Leases == nil {
			return nil
		}
		for _, k := range h.keys {
			if l := st.Leases[k]; l != nil && l.Job == h.job {
				delete(st.Leases, k)
			}
		}
		return nil
	})
	globalLeaseHub.broadcast(h.store)
	return err
}

// leaseProcessGroupAlive reports whether pid or its process group (-pid) still exists.
func leaseProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := unix.Kill(-pid, 0); err == nil || errors.Is(err, unix.EPERM) {
		return true
	}
	if err := unix.Kill(pid, 0); err == nil || errors.Is(err, unix.EPERM) {
		return true
	}
	return false
}

// leaseTerminateProcessGroup escalates SIGTERM -> SIGKILL against the child
// process group (-pid) and waits until the group is gone (ESRCH) or reapGrace elapses.
func leaseTerminateProcessGroup(pid int, killGrace, reapGrace time.Duration) bool {
	if pid <= 0 {
		return true
	}
	if !leaseProcessGroupAlive(pid) {
		return true
	}

	_ = unix.Kill(-pid, unix.SIGTERM)
	if leaseWaitProcessGroupDead(pid, killGrace) {
		return true
	}

	_ = unix.Kill(-pid, unix.SIGKILL)
	_ = unix.Kill(pid, unix.SIGKILL)
	return leaseWaitProcessGroupDead(pid, reapGrace)
}

func leaseWaitProcessGroupDead(pid int, timeout time.Duration) bool {
	if !leaseProcessGroupAlive(pid) {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		if !leaseProcessGroupAlive(pid) {
			return true
		}
	}
	return !leaseProcessGroupAlive(pid)
}

// leaseOrphanMightExist reports whether a persisted lease from a prior run might
// still have an active local or remote orphan process.
func leaseOrphanMightExist(l *Lease) (bool, string) {
	if l == nil {
		return false, ""
	}
	// Remote host commands cannot be proved dead locally once launched.
	if l.Host != "" {
		if l.Status == leaseStatusAcquired && l.PID <= 0 {
			return false, "remote lease acquired before launch"
		}
		return true, fmt.Sprintf("remote host %q job %s may still be running", l.Host, l.Job)
	}

	switch l.Status {
	case leaseStatusAcquired:
		if l.PID <= 0 {
			return false, "local lease acquired before launch"
		}
	case leaseStatusLaunching:
		return true, fmt.Sprintf("local job %s interrupted during launch; orphan may exist", l.Job)
	case leaseStatusRecovery:
		return true, fmt.Sprintf("job %s already held in recovery", l.Job)
	}

	if l.PID > 0 {
		if leaseProcessGroupAlive(l.PID) {
			return true, fmt.Sprintf("local process group %d for job %s is still alive", l.PID, l.Job)
		}
		return false, fmt.Sprintf("local process group %d for job %s exited", l.PID, l.Job)
	}

	// Conservative fail-closed default when persisted status is unknown.
	return true, fmt.Sprintf("job %s has uncertain state %q; orphan may exist", l.Job, l.Status)
}

func leaseAppendNoticeOnce(ag *Agent, kind, text string, ts int64) {
	if ag == nil {
		return
	}
	if n := len(ag.Transcript); n > 0 && ag.Transcript[n-1].Text == text {
		return
	}
	ag.Transcript = append(ag.Transcript, Line{
		Kind: kind,
		Text: text,
		At:   ts,
	})
}

// recoverPersistedJobs reconciles persisted shell leases after a daemon restart.
// Jobs where an orphan might still exist (live local process group, crash during
// launch, or remote host job) retain their lease in "recovery" status to protect
// the workspace/host. Provably dead local leases are released. Interrupted jobs
// are NEVER automatically retried.
func recoverPersistedJobs(store *Store) error {
	if store == nil {
		return errors.New("ultra lease: nil store")
	}

	err := store.Update(func(st *State) error {
		ts := now()
		if st.Leases == nil {
			st.Leases = make(map[string]*Lease)
		}

		keys := make([]string, 0, len(st.Leases))
		for k := range st.Leases {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		type jobNotice struct {
			owner  string
			job    string
			orphan bool
			reason string
		}
		notices := make(map[string]jobNotice)
		noticeOrder := make([]string, 0)

		for _, k := range keys {
			l := st.Leases[k]
			if l == nil {
				delete(st.Leases, k)
				continue
			}

			alreadyRecovery := l.Status == leaseStatusRecovery
			orphan, reason := leaseOrphanMightExist(l)
			if orphan {
				if !alreadyRecovery {
					l.Status = leaseStatusRecovery
					l.Updated = ts
				}
			} else {
				delete(st.Leases, k)
			}

			if alreadyRecovery && orphan {
				if st.Agents != nil {
					if ag := st.Agents[l.Owner]; ag != nil && ag.Status == "recovery" {
						continue
					}
				}
			}

			nKey := l.Owner + "\x00" + l.Job
			if prev, exists := notices[nKey]; !exists {
				notices[nKey] = jobNotice{
					owner:  l.Owner,
					job:    l.Job,
					orphan: orphan,
					reason: reason,
				}
				noticeOrder = append(noticeOrder, nKey)
			} else if orphan && !prev.orphan {
				prev.orphan = true
				prev.reason = reason
				notices[nKey] = prev
			}
		}

		if st.Agents != nil {
			for _, nKey := range noticeOrder {
				n := notices[nKey]
				ag := st.Agents[n.owner]
				if ag == nil {
					continue
				}
				if ag.Status != "completed" && ag.Status != "cancelled" && ag.Status != "failed" {
					ag.Status = "recovery"
				}
				var msg string
				if n.orphan {
					msg = fmt.Sprintf("reconciled job %s after restart: %s; lease retained in recovery and not retried", n.job, n.reason)
				} else {
					msg = fmt.Sprintf("reconciled job %s after restart: %s; lease released and job not retried", n.job, n.reason)
				}
				ag.Summary = msg
				ag.Updated = ts
				leaseAppendNoticeOnce(ag, "status", msg, ts)
			}

			// Agents interrupted while queued for a resource lease cannot automatically
			// resume their lost waiter goroutine; mark them for recovery without retry.
			agentIDs := make([]string, 0, len(st.Agents))
			for id := range st.Agents {
				agentIDs = append(agentIDs, id)
			}
			sort.Strings(agentIDs)
			for _, id := range agentIDs {
				ag := st.Agents[id]
				if ag == nil || ag.Status != "waiting_resource" {
					continue
				}
				msg := "reconciled after restart: interrupted while waiting for resource lease; not retried"
				ag.Status = "recovery"
				ag.Summary = msg
				ag.Updated = ts
				leaseAppendNoticeOnce(ag, "status", msg, ts)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	globalLeaseHub.broadcast(store)
	return nil
}

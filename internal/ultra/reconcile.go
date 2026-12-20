package ultra

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

const reconcileConfirmLiteral = "confirmed-stopped"

// reconcile releases stale quarantined recovery leases for an exact job ID
// after operator confirmation ("confirmed-stopped"). It refuses release while
// any local PID or process group recorded on the job's leases is still live,
// rejects jobs with any non-recovery lease, avoids editing already-running
// agents, never retries or wakes agents, and keeps affected recovery agents in
// "recovery" status until an explicit resume while noting the action in their
// transcript.
func (e *Engine) reconcile(req Request) (Snapshot, error) {
	if e == nil || e.store == nil {
		return Snapshot{}, errors.New("ultra reconcile: engine store is nil")
	}
	if e.engineIsClosed() {
		return Snapshot{}, errors.New("ultra engine: closed")
	}
	if err := reconcileValidateRequest(req); err != nil {
		return Snapshot{}, err
	}

	jobID := req.ID
	ts := now()

	if err := e.store.Update(func(st *State) error {
		engineEnsureStateMaps(st)

		matchedKeys := make([]string, 0, 2)
		for k, l := range st.Leases {
			if l != nil && l.Job == jobID {
				matchedKeys = append(matchedKeys, k)
			}
		}
		if len(matchedKeys) == 0 {
			return fmt.Errorf("ultra reconcile: job %q not found in leases", jobID)
		}
		sort.Strings(matchedKeys)

		// Validate every lease for jobID before mutating any state.
		ownerSet := make(map[string]struct{})
		owners := make([]string, 0, len(matchedKeys))
		resources := make([]string, 0, len(matchedKeys))

		for _, k := range matchedKeys {
			l := st.Leases[k]
			if l.Status != leaseStatusRecovery {
				return fmt.Errorf("ultra reconcile: job %q lease %q has status %q (only %q leases may be reconciled)", jobID, k, l.Status, leaseStatusRecovery)
			}
			if l.PID < 0 {
				return fmt.Errorf("ultra reconcile: job %q lease %q has invalid pid %d", jobID, k, l.PID)
			}
			if l.PID > 0 && leaseProcessGroupAlive(l.PID) {
				return fmt.Errorf("ultra reconcile: refusing to release job %q because local process/group %d is still live", jobID, l.PID)
			}
			if l.Owner != "" {
				if _, seen := ownerSet[l.Owner]; !seen {
					ownerSet[l.Owner] = struct{}{}
					owners = append(owners, l.Owner)
				}
			}
			resources = append(resources, reconcileLeaseResourceLabel(k, l))
		}
		sort.Strings(owners)
		sort.Strings(resources)

		for _, k := range matchedKeys {
			delete(st.Leases, k)
		}

		resourceList := strings.Join(resources, ", ")
		for _, ownerID := range owners {
			ag := st.Agents[ownerID]
			if ag == nil || ag.Status == "running" {
				continue
			}
			var msg string
			if ag.Status == "recovery" {
				msg = fmt.Sprintf("reconciled job %s (%s): released quarantined lease(s) [%s]; agent remains in recovery until explicit resume", jobID, reconcileConfirmLiteral, resourceList)
				ag.Summary = msg
			} else {
				msg = fmt.Sprintf("reconciled job %s (%s): released quarantined lease(s) [%s]", jobID, reconcileConfirmLiteral, resourceList)
			}
			ag.Updated = ts
			leaseAppendNoticeOnce(ag, "status", msg, ts)
		}

		return nil
	}); err != nil {
		return Snapshot{}, err
	}

	globalLeaseHub.broadcast(e.store)
	return e.store.Snapshot()
}

func reconcileValidateRequest(req Request) error {
	if req.Op != "reconcile" {
		return fmt.Errorf("ultra reconcile: invalid op %q (expected %q)", req.Op, "reconcile")
	}
	if req.ID == "" {
		return errors.New("ultra reconcile: exact job ID is required")
	}
	if strings.TrimSpace(req.ID) != req.ID {
		return fmt.Errorf("ultra reconcile: malformed job ID %q", req.ID)
	}
	for _, r := range req.ID {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("ultra reconcile: malformed job ID %q", req.ID)
		}
	}
	if req.Text != reconcileConfirmLiteral {
		return fmt.Errorf("ultra reconcile: confirmation %q is required", reconcileConfirmLiteral)
	}
	if req.AgentID != "" || req.Project != "" || req.Path != "" || req.Host != "" || req.Parent != "" || req.Name != "" || req.ReadOnly {
		return errors.New("ultra reconcile: malformed request contains unexpected fields")
	}
	return nil
}

func reconcileLeaseResourceLabel(key string, l *Lease) string {
	if l != nil {
		if l.Host != "" && l.Path != "" {
			return fmt.Sprintf("host %s path %s", l.Host, l.Path)
		}
		if l.Host != "" {
			return "host " + l.Host
		}
		if l.Path != "" {
			return "path " + l.Path
		}
	}
	return key
}

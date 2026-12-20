package ultra

import (
	"context"
	"strings"
	"testing"
)

func TestLeaderDelegateMultipleGroupsAndReadOnlyInheritance(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"api": "/srv/api",
			"web": "/srv/web",
		},
		Hosts: []string{"gpu-1", "build-2"},
		Models: map[string]string{
			"senior": "custom/senior-model",
			"junior": "custom/junior-model",
		},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/api"
		st.Tasks["leader-ro"] = &Task{
			ID:       "leader-ro",
			Title:    "User ReadOnly Prompt",
			Owner:    Leader,
			Project:  "/srv/api",
			Status:   "running",
			ReadOnly: true,
			Members:  []string{Leader},
		}
		st.Agents[Leader] = &Agent{
			ID:      Leader,
			Name:    "Leader",
			Role:    Leader,
			TaskID:  "leader-ro",
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
	})

	ctx := context.Background()
	leader := Agent{ID: Leader, Role: Leader}

	// Group 1: Leader delegates with read_only=false, must STILL inherit ReadOnly=true from Leader's task!
	res1, suspend1, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Audit Auth Service",
		"instructions": "Inspect JWT verification and key rotation.",
		"criteria": "Report all findings with file references.",
		"senior": "Senior-A",
		"read_only": false
	}`))
	if err != nil || suspend1 {
		t.Fatalf("group 1 delegate failed: res=%q suspend=%v err=%v", res1, suspend1, err)
	}
	if !strings.Contains(res1, "mode=READONLY") {
		t.Fatalf("expected READONLY inheritance in result, got: %s", res1)
	}

	// Group 2: Simultaneous second group on registered policy project "web" + allowlisted host "gpu-1".
	res2, suspend2, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Audit Frontend CSP",
		"instructions": "Inspect CSP headers in web project.",
		"criteria": "Document missing directives.",
		"senior": "Senior-B",
		"project": "web",
		"path": "src/security",
		"host": "gpu-1"
	}`))
	if err != nil || suspend2 {
		t.Fatalf("group 2 delegate failed: res=%q suspend=%v err=%v", res2, suspend2, err)
	}

	// Attempting to delegate again to busy Senior-A must fail cleanly.
	if _, _, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Another task",
		"instructions": "Do something else",
		"criteria": "Done",
		"senior": "Senior-A"
	}`)); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("expected busy senior rejection, got err=%v", err)
	}

	if len(h.woken) != 2 {
		t.Fatalf("expected 2 async wake calls for two simultaneous groups, got %v", h.woken)
	}

	// Verify durable state invariants for both groups.
	var sA, sB *Agent
	var tA, tB *Task
	if err := h.store.View(func(st *State) error {
		for _, ag := range st.Agents {
			switch ag.Name {
			case "Senior-A":
				sA = ag
				tA = st.Tasks[ag.TaskID]
			case "Senior-B":
				sB = ag
				tB = st.Tasks[ag.TaskID]
			}
		}
		if len(st.Messages) < 2 {
			t.Fatalf("expected >= 2 durable messages, got %d", len(st.Messages))
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	if sA == nil || sB == nil || tA == nil || tB == nil {
		t.Fatalf("expected both Senior-A and Senior-B with distinct tasks")
	}
	if tA.ID == tB.ID {
		t.Fatalf("expected distinct task IDs for simultaneous groups, both got %s", tA.ID)
	}
	if !tA.ReadOnly || !tB.ReadOnly {
		t.Fatalf("expected both groups to inherit ReadOnly=true: tA=%v tB=%v", tA.ReadOnly, tB.ReadOnly)
	}
	if sA.Model != "custom/senior-model" {
		t.Fatalf("expected senior model from policy, got %q", sA.Model)
	}
	if sA.Path != "/srv/api" || sA.Host != "" {
		t.Fatalf("unexpected Senior-A workspace: path=%q host=%q", sA.Path, sA.Host)
	}
	if sB.Project != "web" || sB.Path != "/srv/web/src/security" || sB.Host != "gpu-1" {
		t.Fatalf("unexpected Senior-B workspace: project=%q path=%q host=%q", sB.Project, sB.Path, sB.Host)
	}
	if len(sA.Inbox) != 1 || !strings.Contains(sA.Inbox[0].Text, "READONLY") {
		t.Fatalf("expected durable READONLY delegation envelope for Senior-A, got %+v", sA.Inbox)
	}
}

func TestWorkspaceCrossProjectPathAndHostRestrictions(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"allowed-lib": "/srv/allowed-lib",
		},
		Hosts: []string{"worker-1"},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/main"
		st.Agents[Leader] = &Agent{
			ID:      Leader,
			Name:    "Leader",
			Role:    Leader,
			Status:  "running",
			Project: "/srv/main",
			Path:    "/srv/main",
		}
	})
	ctx := context.Background()
	leader := Agent{ID: Leader, Role: Leader}

	// Unregistered cross-project rejected.
	if _, _, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Evil",
		"instructions": "Read secret",
		"criteria": "Done",
		"project": "/srv/unregistered"
	}`)); err == nil || !strings.Contains(err.Error(), "cross-project") {
		t.Fatalf("expected cross-project error, got %v", err)
	}

	// Unrestricted absolute path rejected.
	if _, _, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Escape Abs",
		"instructions": "Inspect /etc",
		"criteria": "Done",
		"path": "/etc"
	}`)); err == nil || !strings.Contains(err.Error(), "unrestricted path") {
		t.Fatalf("expected unrestricted absolute path error, got %v", err)
	}

	// Path traversal escape rejected.
	if _, _, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Escape Rel",
		"instructions": "Inspect parent",
		"criteria": "Done",
		"project": "allowed-lib",
		"path": "../../etc/passwd"
	}`)); err == nil || !strings.Contains(err.Error(), "unrestricted path") {
		t.Fatalf("expected path traversal error, got %v", err)
	}

	// Non-allowlisted host rejected.
	if _, _, err := h.engine.execute(ctx, leader, collabMakeCall(toolNameDelegate, `{
		"title": "Bad Host",
		"instructions": "Run remotely",
		"criteria": "Done",
		"host": "unapproved-box"
	}`)); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected host allowlist error, got %v", err)
	}
}

func TestSeniorDelegateJuniorEligibilityRoutingAndNeverReuseBusy(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"app":   "/srv/app",
			"other": "/srv/other",
		},
		Hosts: []string{"host-a", "host-b"},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/app"
		st.Tasks["t1"] = &Task{
			ID:       "t1",
			Title:    "Refactor Engine",
			Owner:    "s1",
			Project:  "/srv/app",
			Status:   "running",
			Criteria: "All tests pass",
			Members:  []string{"s1"},
			Handoffs: map[string]string{},
		}
		st.Agents["s1"] = &Agent{ID: "s1", Name: "Senior-1", Role: "senior", Parent: Leader, TaskID: "t1", Status: "running", Project: "/srv/app", Path: "/srv/app"}
		st.Agents["s2"] = &Agent{ID: "s2", Name: "Senior-2", Role: "senior", Parent: Leader, Status: "running", Project: "/srv/app", Path: "/srv/app"}

		// Eligible idle Junior under s1 on matching project/path/host.
		st.Agents["j-eligible"] = &Agent{ID: "j-eligible", Name: "idle-helper", Role: "junior", Parent: "s1", Status: "completed", Project: "/srv/app", Path: "/srv/app", Summary: "old summary"}
		// Busy Junior under s1 (MUST NEVER be reused).
		st.Agents["j-busy"] = &Agent{ID: "j-busy", Name: "busy-worker", Role: "junior", Parent: "s1", TaskID: "t1", Status: "running", Project: "/srv/app", Path: "/srv/app"}
		// Idle Junior with wrong parent (s2).
		st.Agents["j-other-parent"] = &Agent{ID: "j-other-parent", Name: "other-parent", Role: "junior", Parent: "s2", Status: "idle", Project: "/srv/app", Path: "/srv/app"}
		// Idle Junior with mismatched path.
		st.Agents["j-other-path"] = &Agent{ID: "j-other-path", Name: "other-path", Role: "junior", Parent: "s1", Status: "idle", Project: "/srv/app", Path: "/srv/app/sub"}
		// Idle Junior with mismatched project.
		st.Agents["j-other-proj"] = &Agent{ID: "j-other-proj", Name: "other-proj", Role: "junior", Parent: "s1", Status: "idle", Project: "other", Path: "/srv/other"}
		// Idle Junior with mismatched host.
		st.Agents["j-other-host"] = &Agent{ID: "j-other-host", Name: "other-host", Role: "junior", Parent: "s1", Status: "idle", Project: "/srv/app", Path: "/srv/app", Host: "host-a"}
	})

	ctx := context.Background()
	senior := Agent{ID: "s1", Role: "senior"}

	// Explicit busy Junior MUST be rejected.
	if _, _, err := h.engine.execute(ctx, senior, collabMakeCall(toolNameDelegate, `{
		"name": "retry",
		"instructions": "Take over",
		"junior": "j-busy"
	}`)); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("expected busy junior rejection, got %v", err)
	}

	// Explicit wrong-parent Junior MUST be rejected.
	if _, _, err := h.engine.execute(ctx, senior, collabMakeCall(toolNameDelegate, `{
		"name": "steal",
		"instructions": "Take over",
		"junior": "j-other-parent"
	}`)); err == nil || !strings.Contains(err.Error(), "parent") {
		t.Fatalf("expected wrong-parent rejection, got %v", err)
	}

	// Router should see ONLY j-eligible (all others filtered out by parent/path/project/host/status!).
	h.planner.routeChoice = "j-eligible"
	res, _, err := h.engine.execute(ctx, senior, collabMakeCall(toolNameDelegate, `{
		"name": "parser-slice",
		"instructions": "Implement parser changes."
	}`))
	if err != nil {
		t.Fatalf("senior delegate failed: %v", err)
	}
	if !strings.Contains(res, "reused") || !strings.Contains(res, "j-eligible") {
		t.Fatalf("expected j-eligible to be reused via router, got: %s", res)
	}
	if h.planner.routeCalls != 1 {
		t.Fatalf("expected 1 Route call, got %d", h.planner.routeCalls)
	}
	if len(h.planner.lastCands) != 1 || h.planner.lastCands[0].ID != "j-eligible" {
		t.Fatalf("expected only [j-eligible] as eligible candidates, got %+v", h.planner.lastCands)
	}

	// Reused Junior now has status=queued and cleared Summary (summary only persisted AFTER report!).
	if err := h.store.View(func(st *State) error {
		j := st.Agents["j-eligible"]
		if j.Status != "queued" || j.TaskID != "t1" {
			t.Fatalf("expected j-eligible queued on t1, got status=%s task=%s", j.Status, j.TaskID)
		}
		if j.Summary != "" {
			t.Fatalf("expected summary cleared until Junior reports, got %q", j.Summary)
		}
		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	// Delegating a second assignment now MUST NOT reuse j-eligible (now queued/busy); must create a fresh Junior!
	res2, _, err := h.engine.execute(ctx, senior, collabMakeCall(toolNameDelegate, `{
		"name": "tests-slice",
		"instructions": "Write unit tests."
	}`))
	if err != nil {
		t.Fatalf("second senior delegate failed: %v", err)
	}
	if !strings.Contains(res2, "created") {
		t.Fatalf("expected new Junior creation when all existing are busy, got: %s", res2)
	}
}

func TestFinishLifecycleSeniorWaitsChildrenJuniorFiveLineSummaryAndNoOverwrite(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo"
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/repo", Path: "/repo"}
		st.Tasks["g1"] = &Task{
			ID:       "g1",
			Title:    "Build Feature X",
			Owner:    "s1",
			Project:  "/repo",
			Status:   "running",
			Criteria: "Implementation and tests pass",
			Members:  []string{"s1", "j1", "j2"},
			Handoffs: map[string]string{},
		}
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-X",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "g1",
			Status:  "running",
			Project: "/repo",
			Path:    "/repo",
			Pending: &Envelope{ID: "env-s1"},
		}
		st.Agents["j1"] = &Agent{
			ID:      "j1",
			Name:    "Junior-Impl",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "g1",
			Status:  "running",
			Project: "/repo",
			Path:    "/repo",
			Pending: &Envelope{ID: "env-j1"},
		}
		st.Agents["j2"] = &Agent{
			ID:      "j2",
			Name:    "Junior-Tests",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "g1",
			Status:  "queued",
			Project: "/repo",
			Path:    "/repo",
		}
	})

	// 1. Senior calls finish() prematurely while j1 & j2 are active:
	//    Senior MUST enter waiting_peer, Pending cleared, Task NOT completed, Leader NOT notified!
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "Delegated to j1 and j2."); err != nil {
		t.Fatalf("senior premature finish err: %v", err)
	}
	if len(h.woken) != 0 {
		t.Fatalf("leader must NOT be woken while children are active, woken=%v", h.woken)
	}
	_ = h.store.View(func(st *State) error {
		s1 := st.Agents["s1"]
		if s1.Status != "waiting_peer" || s1.Pending != nil {
			t.Fatalf("expected s1 waiting_peer with Pending=nil, got status=%s pending=%v", s1.Status, s1.Pending)
		}
		if st.Tasks["g1"].Status == "completed" {
			t.Fatal("task g1 must NOT be completed while children are active")
		}
		if len(st.Agents[Leader].Inbox) != 0 {
			t.Fatal("leader inbox must stay empty before senior completes")
		}
		return nil
	})

	// 2. Junior 1 finishes with a 7-line report -> 5-line summary persisted, handoff stored, Senior woken!
	j1Report := strings.Join([]string{
		"Line 1: Implemented parser core.",
		"Line 2: Added error recovery.",
		"---",
		"Line 3: Verified edge cases.",
		"Line 4: Updated package exports.",
		"Line 5: Checked memory allocation.",
		"Line 6: All local tests pass.",
		"Line 7: Ready for integration.",
	}, "\n")
	if err := h.engine.finish(Agent{ID: "j1", Role: "junior"}, j1Report); err != nil {
		t.Fatalf("j1 finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		j1 := st.Agents["j1"]
		if j1.Status != "completed" || j1.Pending != nil {
			t.Fatalf("expected j1 completed with Pending=nil, got status=%s pending=%v", j1.Status, j1.Pending)
		}
		sumLines := strings.Split(j1.Summary, "\n")
		if len(sumLines) == 0 || len(sumLines) > 5 {
			t.Fatalf("expected 1..5 line summary for j1, got %d lines: %q", len(sumLines), j1.Summary)
		}
		if st.Tasks["g1"].Handoffs["j1"] != j1Report {
			t.Fatalf("expected j1 handoff persisted on task")
		}
		s1 := st.Agents["s1"]
		if s1.Status != "queued" || len(s1.Inbox) != 1 {
			t.Fatalf("expected waiting_peer senior to be queued with j1 handoff, got status=%s inbox=%d", s1.Status, len(s1.Inbox))
		}
		if !strings.Contains(s1.Inbox[0].Text, "Remaining Active Siblings (1)") {
			t.Fatalf("expected remaining sibling count in j1 handoff, got: %s", s1.Inbox[0].Text)
		}
		return nil
	})
	if len(h.woken) != 1 || h.woken[0] != "s1" {
		t.Fatalf("expected senior s1 woken after j1 handoff, got %v", h.woken)
	}

	// 3. Junior 2 finishes -> now 0 active siblings, Senior receives second handoff.
	if err := h.engine.finish(Agent{ID: "j2", Role: "junior"}, "All 12 unit tests added and passing."); err != nil {
		t.Fatalf("j2 finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		s1 := st.Agents["s1"]
		if len(s1.Inbox) != 2 || !strings.Contains(s1.Inbox[1].Text, "Remaining Active Siblings: 0") {
			t.Fatalf("expected 0 remaining siblings in j2 handoff, got %+v", s1.Inbox)
		}
		return nil
	})

	// Drain Senior's inbox before final consolidation (simulating worker claiming them).
	_ = h.store.Update(func(st *State) error {
		st.Agents["s1"].Inbox = nil
		st.Agents["s1"].Status = "running"
		return nil
	})
	h.woken = nil

	// 4. Senior now completes -> Task completed, Report set, Senior completed, Leader notified & woken!
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "Consolidated: Feature X implemented and all 12 tests pass."); err != nil {
		t.Fatalf("senior final finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		s1 := st.Agents["s1"]
		g1 := st.Tasks["g1"]
		ldr := st.Agents[Leader]
		if s1.Status != "completed" || g1.Status != "completed" {
			t.Fatalf("expected s1 and g1 completed, got s1=%s g1=%s", s1.Status, g1.Status)
		}
		if !strings.Contains(g1.Report, "Feature X implemented") {
			t.Fatalf("expected task report persisted, got %q", g1.Report)
		}
		if len(ldr.Inbox) != 1 || ldr.Inbox[0].Kind != "handoff" || ldr.Status != "queued" {
			t.Fatalf("expected leader notified with handoff, got status=%s inbox=%+v", ldr.Status, ldr.Inbox)
		}
		return nil
	})
	if len(h.woken) != 1 || h.woken[0] != Leader {
		t.Fatalf("expected leader woken, got %v", h.woken)
	}

	// 5. Never overwrite cancelled or paused statuses in finish().
	_ = h.store.Update(func(st *State) error {
		st.Agents["p1"] = &Agent{ID: "p1", Name: "Paused", Role: "junior", Parent: "s1", TaskID: "g1", Status: "paused", Pending: &Envelope{ID: "e1"}}
		st.Agents["c1"] = &Agent{ID: "c1", Name: "Cancelled", Role: "senior", Parent: Leader, Status: "cancelled", Pending: &Envelope{ID: "e2"}}
		return nil
	})
	if err := h.engine.finish(Agent{ID: "p1", Role: "junior"}, "ignored"); err != nil {
		t.Fatalf("paused finish err: %v", err)
	}
	if err := h.engine.finish(Agent{ID: "c1", Role: "senior"}, "ignored"); err != nil {
		t.Fatalf("cancelled finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["p1"].Status != "paused" || st.Agents["p1"].Pending != nil {
			t.Fatalf("paused status overwritten or pending not cleared: %+v", st.Agents["p1"])
		}
		if st.Agents["c1"].Status != "cancelled" || st.Agents["c1"].Pending != nil {
			t.Fatalf("cancelled status overwritten or pending not cleared: %+v", st.Agents["c1"])
		}
		return nil
	})
}

func TestPeerCollaborationBoardVersioningWaitAskUserAndMemory(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"projA": "/srv/projA",
			"projB": "/srv/projB",
		},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/projA"
		st.Tasks["tA"] = &Task{ID: "tA", Title: "Group A", Owner: "sA", Project: "/srv/projA", Status: "running", Members: []string{"sA", "jA1", "jA2"}, Handoffs: map[string]string{}}
		st.Tasks["tB"] = &Task{ID: "tB", Title: "Group B", Owner: "sB", Project: "/srv/projB", Status: "running", Members: []string{"sB", "jB1"}, Handoffs: map[string]string{}}
		st.Tasks["tC"] = &Task{ID: "tC", Title: "Group C", Owner: "sC", Project: "/srv/projA", Status: "running", Members: []string{"sC"}, Handoffs: map[string]string{}}

		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["sA"] = &Agent{ID: "sA", Name: "Senior-A", Role: "senior", Parent: Leader, TaskID: "tA", Status: "running", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["sB"] = &Agent{ID: "sB", Name: "Senior-B", Role: "senior", Parent: Leader, TaskID: "tB", Status: "waiting_peer", Project: "/srv/projB", Path: "/srv/projB"}
		st.Agents["sC"] = &Agent{ID: "sC", Name: "Senior-C", Role: "senior", Parent: Leader, TaskID: "tC", Status: "paused", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["jA1"] = &Agent{ID: "jA1", Name: "Junior-A1", Role: "junior", Parent: "sA", TaskID: "tA", Status: "running", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["jA2"] = &Agent{ID: "jA2", Name: "Junior-A2", Role: "junior", Parent: "sA", TaskID: "tA", Status: "waiting_peer", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["jB1"] = &Agent{ID: "jB1", Name: "Junior-B1", Role: "junior", Parent: "sB", TaskID: "tB", Status: "running", Project: "/srv/projB", Path: "/srv/projB"}
	})
	ctx := context.Background()

	// 1. Senior A -> Senior B (waiting_peer) peer collaboration wakes Senior B!
	res, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "Senior-B",
		"kind": "request",
		"message": "Please share the updated schema ref.",
		"refs": ["api-spec@v1"]
	}`))
	if err != nil || !strings.Contains(res, "Senior-B") {
		t.Fatalf("Senior-A -> Senior-B send_peer failed: res=%q err=%v", res, err)
	}
	_ = h.store.View(func(st *State) error {
		sB := st.Agents["sB"]
		if sB.Status != "queued" || len(sB.Inbox) != 1 || !strings.Contains(sB.Inbox[0].Text, "api-spec@v1") {
			t.Fatalf("expected Senior-B awakened with envelope, got status=%s inbox=%+v", sB.Status, sB.Inbox)
		}
		return nil
	})
	if len(h.woken) != 1 || h.woken[0] != "sB" {
		t.Fatalf("expected sB woken, got %v", h.woken)
	}

	// Senior A -> Senior C (paused) enqueues durably WITHOUT overwriting paused or waking!
	h.woken = nil
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "sC",
		"message": "Heads up for when you resume."
	}`)); err != nil {
		t.Fatalf("Senior-A -> Senior-C send_peer failed: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["sC"].Status != "paused" || len(st.Agents["sC"].Inbox) != 1 {
			t.Fatalf("expected paused sC to keep status=paused with 1 inbox msg, got %+v", st.Agents["sC"])
		}
		return nil
	})
	if len(h.woken) != 0 {
		t.Fatalf("paused agent must not be woken, got %v", h.woken)
	}

	// Authorization boundaries:
	// Senior A CANNOT message Senior B's private Junior jB1.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{"to":"jB1","message":"hi"}`)); err == nil {
		t.Fatal("expected Senior A -> Senior B's Junior to be rejected")
	}
	// Junior A1 CAN message sibling Junior A2 (same task) and parent Senior A, CANNOT message Leader or Senior B.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{"to":"jA2","message":"ready for your test"}`)); err != nil {
		t.Fatalf("sibling junior send_peer failed: %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{"to":"leader","message":"bypass"}`)); err == nil {
		t.Fatal("expected Junior -> Leader direct send_peer to be rejected")
	}

	// 2. Board publish & versioned artifact refs + cross-group board_read.
	pub1, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "artifact",
		"ref": "api-contract",
		"text": "Initial OpenAPI contract draft"
	}`))
	if err != nil || !strings.Contains(pub1, "ref=api-contract@v1") {
		t.Fatalf("expected auto-versioned @v1 ref, got pub=%q err=%v", pub1, err)
	}
	pub2, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "artifact",
		"ref": "api-contract",
		"text": "Added pagination fields"
	}`))
	if err != nil || !strings.Contains(pub2, "ref=api-contract@v2") {
		t.Fatalf("expected auto-versioned @v2 ref, got pub=%q err=%v", pub2, err)
	}
	// Senior B reads Senior A's board filtered by base artifact name "api-contract".
	readOut, _, err := h.engine.execute(ctx, Agent{ID: "sB", Role: "senior"}, collabMakeCall(toolNameBoardRead, `{
		"task_id": "tA",
		"ref": "api-contract"
	}`))
	if err != nil || !strings.Contains(readOut, "api-contract@v1") || !strings.Contains(readOut, "api-contract@v2") {
		t.Fatalf("expected both versions in board_read, got out=%q err=%v", readOut, err)
	}

	// 3. Explicit wait suspends Senior A in waiting_peer.
	waitOut, suspend, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameWait, `{
		"reason": "Waiting for Senior B contract review",
		"kind": "peer",
		"for_agents": ["sB"]
	}`))
	if err != nil || !suspend || !strings.Contains(waitOut, "waiting_peer") {
		t.Fatalf("expected wait suspend in waiting_peer, got out=%q suspend=%v err=%v", waitOut, suspend, err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["sA"].Status != "waiting_peer" {
			t.Fatalf("expected sA status waiting_peer, got %s", st.Agents["sA"].Status)
		}
		return nil
	})

	// 4. ask_user with options routes through Leader and suspends Junior in waiting_user.
	h.woken = nil
	askOut, suspend, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameAskUser, `{
		"question": "Which auth token format should we use?",
		"options": ["JWT (Recommended)", "Opaque UUID", "JWT (Recommended)"],
		"context": "Both formats are currently referenced in legacy code."
	}`))
	if err != nil || !suspend || !strings.Contains(askOut, "waiting_user") {
		t.Fatalf("ask_user failed: out=%q suspend=%v err=%v", askOut, suspend, err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["jA1"].Status != "waiting_user" {
			t.Fatalf("expected jA1 waiting_user, got %s", st.Agents["jA1"].Status)
		}
		if len(st.Questions) != 1 {
			t.Fatalf("expected 1 stored question, got %d", len(st.Questions))
		}
		for _, q := range st.Questions {
			if len(q.Options) != 2 {
				t.Fatalf("expected deduplicated 2 options, got %v", q.Options)
			}
		}
		ldr := st.Agents[Leader]
		if len(ldr.Inbox) != 1 || ldr.Inbox[0].Kind != "question" || !strings.Contains(ldr.Inbox[0].Text, "1. JWT (Recommended)") {
			t.Fatalf("expected question routed to Leader inbox, got %+v", ldr.Inbox)
		}
		return nil
	})
	if len(h.woken) != 1 || h.woken[0] != Leader {
		t.Fatalf("expected Leader woken on ask_user, got %v", h.woken)
	}

	// 5. Scoped shared long-term memory publish & search.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameMemoryPublish, `{
		"kind": "architecture",
		"scope": "project",
		"text": "Project A uses bbolt with isolated Update transactions."
	}`)); err != nil {
		t.Fatalf("memory publish projA failed: %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sB", Role: "senior"}, collabMakeCall(toolNameMemoryPublish, `{
		"kind": "architecture",
		"scope": "project",
		"text": "Project B uses Postgres JSONB storage."
	}`)); err != nil {
		t.Fatalf("memory publish projB failed: %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameMemoryPublish, `{
		"kind": "convention",
		"scope": "global",
		"text": "Always run gofmt on modified Go files."
	}`)); err != nil {
		t.Fatalf("memory publish global failed: %v", err)
	}

	// Project-scoped search from Senior A sees Project A + global, NOT Project B.
	memProjA, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameMemorySearch, `{"scope":"project"}`))
	if err != nil {
		t.Fatalf("memory search project failed: %v", err)
	}
	if !strings.Contains(memProjA, "bbolt") || !strings.Contains(memProjA, "gofmt") || strings.Contains(memProjA, "Postgres") {
		t.Fatalf("unexpected project-scoped search result:\n%s", memProjA)
	}

	// Global-only search sees ONLY global.
	memGlobal, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameMemorySearch, `{"scope":"global"}`))
	if err != nil || !strings.Contains(memGlobal, "gofmt") || strings.Contains(memGlobal, "bbolt") {
		t.Fatalf("unexpected global search result:\n%s (err=%v)", memGlobal, err)
	}

	// All-scope search with query matches Project B too.
	memAll, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameMemorySearch, `{"scope":"all","query":"Postgres"}`))
	if err != nil || !strings.Contains(memAll, "Postgres") {
		t.Fatalf("unexpected all-scope search result:\n%s (err=%v)", memAll, err)
	}
}

func TestCollabEdgeCasesWaitInboxMaxSessionsEmptyReport(t *testing.T) {
	pol := Policy{
		MaxSessions: 2,
	}
	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/repo"
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "running", Project: "/repo", Path: "/repo"}
		st.Agents["j-empty"] = &Agent{
			ID:      "j-empty",
			Name:    "EmptyJunior",
			Role:    "junior",
			Parent:  Leader,
			Status:  "running",
			Project: "/repo",
			Path:    "/repo",
			Inbox:   []Envelope{{ID: "unread-1", From: Leader, To: "j-empty", Kind: "peer", Text: "already here"}},
		}
	})
	ctx := context.Background()

	// 1. MaxSessions reached -> creating a new Senior fails cleanly.
	if _, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameDelegate, `{
		"title": "Over Limit",
		"instructions": "Do work",
		"criteria": "Done"
	}`)); err == nil || !strings.Contains(err.Error(), "max_sessions") {
		t.Fatalf("expected max_sessions error, got %v", err)
	}

	// 2. Leader targeting a Junior ID as senior fails cleanly.
	if _, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameDelegate, `{
		"title": "Wrong Role",
		"instructions": "Do work",
		"criteria": "Done",
		"senior": "j-empty"
	}`)); err == nil || !strings.Contains(err.Error(), "expected senior") {
		t.Fatalf("expected role mismatch error, got %v", err)
	}

	// 3. Calling wait when Inbox already has an unread message wakes self so message isn't stranded.
	h.woken = nil
	_, suspend, err := h.engine.execute(ctx, Agent{ID: "j-empty", Role: "junior"}, collabMakeCall(toolNameWait, `{"reason":"wait for peer"}`))
	if err != nil || !suspend {
		t.Fatalf("wait failed: suspend=%v err=%v", suspend, err)
	}
	if len(h.woken) != 1 || h.woken[0] != "j-empty" {
		t.Fatalf("expected j-empty self-woken due to unread inbox, got %v", h.woken)
	}

	// 4. Junior finishing with empty report does NOT persist a bogus summary.
	if err := h.engine.finish(Agent{ID: "j-empty", Role: "junior"}, "   "); err != nil {
		t.Fatalf("finish empty report err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["j-empty"].Summary != "" {
			t.Fatalf("expected empty summary when Junior sent empty report, got %q", st.Agents["j-empty"].Summary)
		}
		return nil
	})
}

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

func TestCrossGroupJuniorKnowledgeExchangeAndIsolation(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"projA": "/srv/projA",
			"projB": "/srv/projB",
		},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/projA"
		st.Tasks["tA"] = &Task{
			ID:       "tA",
			Title:    "Audit Auth (RO)",
			Owner:    "sA",
			Project:  "/srv/projA",
			Status:   "running",
			ReadOnly: true,
			Members:  []string{"sA", "jA1", "jA2"},
			Handoffs: map[string]string{},
		}
		st.Tasks["tB"] = &Task{
			ID:       "tB",
			Title:    "Build Web Feature (RW)",
			Owner:    "sB",
			Project:  "/srv/projB",
			Status:   "running",
			ReadOnly: false,
			Members:  []string{"sB", "jB1", "jB2"},
			Handoffs: map[string]string{},
		}

		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["sA"] = &Agent{ID: "sA", Name: "Senior-A", Role: "senior", Parent: Leader, TaskID: "tA", Status: "running", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["sB"] = &Agent{ID: "sB", Name: "Senior-B", Role: "senior", Parent: Leader, TaskID: "tB", Status: "running", Project: "/srv/projB", Path: "/srv/projB"}
		st.Agents["sIdle"] = &Agent{ID: "sIdle", Name: "Senior-Idle", Role: "senior", Parent: Leader, Status: "idle", Project: "/srv/projA", Path: "/srv/projA"}

		st.Agents["jA1"] = &Agent{ID: "jA1", Name: "Junior-A1", Role: "junior", Parent: "sA", TaskID: "tA", Status: "running", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["jA2"] = &Agent{ID: "jA2", Name: "Junior-A2", Role: "junior", Parent: "sA", TaskID: "tA", Status: "running", Project: "/srv/projA", Path: "/srv/projA"}
		st.Agents["jB1"] = &Agent{ID: "jB1", Name: "Junior-B1", Role: "junior", Parent: "sB", TaskID: "tB", Status: "waiting_peer", Project: "/srv/projB", Path: "/srv/projB"}
		st.Agents["jB2"] = &Agent{ID: "jB2", Name: "Junior-B2", Role: "junior", Parent: "sB", TaskID: "tB", Status: "completed", Project: "/srv/projB", Path: "/srv/projB"}
	})
	ctx := context.Background()

	// 1. Junior A1 sends knowledge to active Junior B1 in Senior B's group!
	res, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "jB1",
		"kind": "peer",
		"message": "READONLY hint: JWT leeway must be 30s on auth endpoints."
	}`))
	if err != nil {
		t.Fatalf("cross-group junior->junior send_peer failed: %v", err)
	}
	if !strings.Contains(res, "Junior-B1") {
		t.Fatalf("unexpected result: %s", res)
	}
	if len(h.woken) != 1 || h.woken[0] != "jB1" {
		t.Fatalf("expected active peer jB1 woken, got %v", h.woken)
	}
	_ = h.store.View(func(st *State) error {
		jB1 := st.Agents["jB1"]
		if jB1.Status != "queued" || len(jB1.Inbox) != 1 {
			t.Fatalf("expected jB1 queued with 1 inbox msg, got status=%s inbox=%d", jB1.Status, len(jB1.Inbox))
		}
		// Must preserve target task binding and read/write scope!
		if jB1.TaskID != "tB" || jB1.Inbox[0].TaskID != "tB" {
			t.Fatalf("cross-group message must keep target task binding tB, got agent.TaskID=%q env.TaskID=%q", jB1.TaskID, jB1.Inbox[0].TaskID)
		}
		if jB1.Project != "/srv/projB" || jB1.Path != "/srv/projB" {
			t.Fatalf("cross-group message mutated target workspace: %+v", jB1)
		}
		if st.Tasks["tB"].ReadOnly {
			t.Fatal("cross-group message from READONLY task tA must NOT flip tB to READONLY")
		}
		if engineHasReadOnlyPrefix(jB1.Inbox[0].Text) {
			t.Fatalf("formatted cross-group envelope must not trigger READONLY prefix: %q", jB1.Inbox[0].Text)
		}
		if !strings.Contains(jB1.Inbox[0].Text, "Informational cross-group") {
			t.Fatalf("expected cross-group informational header, got: %s", jB1.Inbox[0].Text)
		}
		return nil
	})

	// 2. Cross-group knowledge to dormant Junior B2 (completed) must NOT wake or enqueue Inbox;
	//    instead it records informational notification on transcript + recipient's task board!
	h.woken = nil
	resDormant, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "jB2",
		"kind": "peer",
		"message": "FYI: token header changed to X-Auth-Token."
	}`))
	if err != nil {
		t.Fatalf("cross-group to dormant junior failed: %v", err)
	}
	if !strings.Contains(resDormant, "dormant") {
		t.Fatalf("expected dormant notification confirmation, got: %s", resDormant)
	}
	if len(h.woken) != 0 {
		t.Fatalf("dormant peer jB2 must NOT be woken, got woken=%v", h.woken)
	}
	_ = h.store.View(func(st *State) error {
		jB2 := st.Agents["jB2"]
		if jB2.Status != "completed" || len(jB2.Inbox) != 0 {
			t.Fatalf("dormant jB2 must stay completed with empty inbox, got status=%s inbox=%d", jB2.Status, len(jB2.Inbox))
		}
		foundTranscript := false
		for _, ln := range jB2.Transcript {
			if ln.Kind == "peer" && strings.Contains(ln.Text, "X-Auth-Token") {
				foundTranscript = true
			}
		}
		if !foundTranscript {
			t.Fatalf("expected notification on jB2 transcript, got %+v", jB2.Transcript)
		}
		foundBoard := false
		for _, ent := range st.Tasks["tB"].Board {
			if ent.Author == "jA1" && strings.Contains(ent.Text, "X-Auth-Token") {
				foundBoard = true
			}
		}
		if !foundBoard {
			t.Fatalf("expected notification on tB board, got %+v", st.Tasks["tB"].Board)
		}
		return nil
	})

	// Senior B can read that dormant cross-group notification from tB board!
	boardOut, _, err := h.engine.execute(ctx, Agent{ID: "sB", Role: "senior"}, collabMakeCall(toolNameBoardRead, `{}`))
	if err != nil || !strings.Contains(boardOut, "X-Auth-Token") {
		t.Fatalf("expected Senior B to read dormant notification on board, out=%q err=%v", boardOut, err)
	}

	// 3. Dormant idle Senior must NOT be woken by cross-group send_peer (no idle jobs).
	h.woken = nil
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "sIdle",
		"message": "FYI: auth audit underway."
	}`)); err != nil {
		t.Fatalf("send_peer to idle senior failed: %v", err)
	}
	if len(h.woken) != 0 {
		t.Fatalf("idle senior must NOT be woken, got %v", h.woken)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["sIdle"].Status != "idle" || len(st.Agents["sIdle"].Inbox) != 0 {
			t.Fatalf("idle senior should stay idle with empty inbox, got %+v", st.Agents["sIdle"])
		}
		return nil
	})

	// 4. Cross-group steer MUST be refused for both Senior->Senior and Junior->Junior!
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "sB",
		"kind": "steer",
		"message": "Stop web work and audit auth instead."
	}`)); err == nil || !strings.Contains(err.Error(), "cross-group steer") {
		t.Fatalf("expected cross-group Senior->Senior steer refusal, got err=%v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "jB1",
		"kind": "steer",
		"message": "Change your files now."
	}`)); err == nil || !strings.Contains(err.Error(), "cross-group steer") {
		t.Fatalf("expected cross-group Junior->Junior steer refusal, got err=%v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "jA1", Role: "junior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "jA2",
		"kind": "steer",
		"message": "I am steering my sibling."
	}`)); err == nil {
		t.Fatal("expected Junior steer refusal even within same group")
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameSendPeer, `{
		"to": "sIdle",
		"kind": "steer",
		"message": "Start a new job."
	}`)); err == nil {
		t.Fatal("expected Leader steer to dormant idle Senior to be refused")
	}

	// Same-group Senior -> active own Junior steer IS allowed.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "sA", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "jA1",
		"kind": "steer",
		"message": "Focus on refresh tokens next."
	}`)); err != nil {
		t.Fatalf("same-group Senior->own Junior steer failed: %v", err)
	}
}

func TestSeniorReadsPublishedBoardEvidenceAcrossGroups(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"api": "/srv/api",
			"web": "/srv/web",
		},
	}
	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/api"
		st.Tasks["tAPI"] = &Task{
			ID:      "tAPI",
			Title:   "API Work",
			Owner:   "sAPI",
			Project: "/srv/api",
			Status:  "running",
			Members: []string{"sAPI"},
		}
		st.Tasks["tWeb"] = &Task{
			ID:      "tWeb",
			Title:   "Web Work",
			Owner:   "sWeb",
			Project: "/srv/web",
			Status:  "completed",
			Members: []string{"sWeb", "jWeb"},
			Board: []Entry{
				{ID: "e1", Author: "jWeb", Kind: "evidence", Ref: "web-spec@v1", Text: "Old CSP header draft", At: 100},
				{ID: "e2", Author: "jWeb", Kind: "evidence", Ref: "web-spec@v2", Text: "Final CSP header verified", At: 200},
			},
		}
		st.Agents["sAPI"] = &Agent{ID: "sAPI", Name: "Senior-API", Role: "senior", Parent: Leader, TaskID: "tAPI", Status: "running", Project: "/srv/api", Path: "/srv/api"}
		st.Agents["sIdle"] = &Agent{ID: "sIdle", Name: "Senior-Idle", Role: "senior", Parent: Leader, Status: "idle", Project: "/srv/api", Path: "/srv/api"}
		st.Agents["sWeb"] = &Agent{ID: "sWeb", Name: "Senior-Web", Role: "senior", Parent: Leader, TaskID: "tWeb", Status: "completed", Project: "/srv/web", Path: "/srv/web"}
		st.Agents["jWeb"] = &Agent{ID: "jWeb", Name: "Junior-Web", Role: "junior", Parent: "sWeb", TaskID: "tWeb", Status: "completed", Project: "/srv/web", Path: "/srv/web"}
	})
	ctx := context.Background()

	// 1. Senior without an active TaskID can read all published task boards with empty args.
	outIdle, _, err := h.engine.execute(ctx, Agent{ID: "sIdle", Role: "senior"}, collabMakeCall(toolNameBoardRead, `{}`))
	if err != nil {
		t.Fatalf("idle senior board_read failed: %v", err)
	}
	if !strings.Contains(outIdle, "Final CSP header verified") || !strings.Contains(outIdle, "stale; latest=web-spec@v2") {
		t.Fatalf("expected published evidence and stale tag in idle senior board_read:\n%s", outIdle)
	}

	// 2. Senior on tAPI searching by ref without explicit task_id discovers published evidence on tWeb.
	outSearch, _, err := h.engine.execute(ctx, Agent{ID: "sAPI", Role: "senior"}, collabMakeCall(toolNameBoardRead, `{"ref":"web-spec"}`))
	if err != nil {
		t.Fatalf("senior cross-group ref board_read failed: %v", err)
	}
	if !strings.Contains(outSearch, "web-spec@v2") || !strings.Contains(outSearch, "Final CSP header verified") {
		t.Fatalf("expected cross-group web-spec evidence, got:\n%s", outSearch)
	}
}

func TestMaxSessionsLRUEvictionInSameTransaction(t *testing.T) {
	pol := Policy{
		MaxSessions: 4,
		Projects: map[string]string{
			"app": "/srv/app",
		},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/app"
		st.Tasks["tOld"] = &Task{
			ID:       "tOld",
			Title:    "Completed Old Task",
			Owner:    "s1",
			Project:  "/srv/app",
			Status:   "completed",
			Members:  []string{"s1", "j-lru", "j-mid"},
			Handoffs: map[string]string{"j-lru": "important historical report"},
			Board:    []Entry{{ID: "b1", Author: "j-lru", Kind: "evidence", Ref: "old@v1", Text: "preserved evidence", At: 50}},
		}
		st.Tasks["tActive"] = &Task{
			ID:      "tActive",
			Title:   "Active Task",
			Owner:   "s1",
			Project: "/srv/app",
			Status:  "running",
			Members: []string{"s1"},
		}
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/srv/app", Path: "/srv/app"}
		st.Agents["s1"] = &Agent{ID: "s1", Name: "Senior-1", Role: "senior", Parent: Leader, TaskID: "tActive", Status: "running", Project: "/srv/app", Path: "/srv/app"}
		// Two eligible finished Juniors on completed task tOld (j-lru is oldest, Updated=100; j-mid is newer, Updated=200).
		// Bound to a different subpath so s1 won't reuse them for root path, triggering creation at capacity.
		st.Agents["j-lru"] = &Agent{ID: "j-lru", Name: "OldestJunior", Role: "junior", Parent: "s1", TaskID: "tOld", Status: "completed", Project: "/srv/app", Path: "/srv/app/legacy", Updated: 100}
		st.Agents["j-mid"] = &Agent{ID: "j-mid", Name: "NewerJunior", Role: "junior", Parent: "s1", TaskID: "tOld", Status: "completed", Project: "/srv/app", Path: "/srv/app/legacy", Updated: 200}
	})
	ctx := context.Background()

	// At capacity (4 == MaxSessions): Senior delegating a new Junior must evict j-lru (Updated=100)
	// in the SAME transaction and succeed!
	res1, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameDelegate, `{
		"name": "fresh-slice",
		"instructions": "Implement fresh slice."
	}`))
	if err != nil || !strings.Contains(res1, "created") {
		t.Fatalf("expected LRU eviction + creation at capacity, got res=%q err=%v", res1, err)
	}
	_ = h.store.View(func(st *State) error {
		if len(st.Agents) != 4 {
			t.Fatalf("expected agent count preserved at 4, got %d", len(st.Agents))
		}
		if st.Agents["j-lru"] != nil {
			t.Fatal("expected oldest eligible finished junior j-lru to be evicted")
		}
		if st.Agents["j-mid"] == nil {
			t.Fatal("expected newer junior j-mid to be retained")
		}
		// Historical task handoffs and board evidence of evicted j-lru must remain intact.
		if st.Tasks["tOld"].Handoffs["j-lru"] != "important historical report" || len(st.Tasks["tOld"].Board) != 1 {
			t.Fatalf("expected historical task data preserved after eviction: %+v", st.Tasks["tOld"])
		}
		return nil
	})

	// Still at capacity (4 == MaxSessions): Leader delegating a new Senior must evict j-mid (next LRU)
	// in the SAME transaction and succeed!
	res2, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameDelegate, `{
		"title": "Second Group",
		"instructions": "Work on second group.",
		"criteria": "All checks pass",
		"senior": "Senior-2"
	}`))
	if err != nil || !strings.Contains(res2, "created") {
		t.Fatalf("expected Leader delegate LRU eviction + creation, got res=%q err=%v", res2, err)
	}
	_ = h.store.View(func(st *State) error {
		if len(st.Agents) != 4 {
			t.Fatalf("expected agent count 4, got %d", len(st.Agents))
		}
		if st.Agents["j-mid"] != nil {
			t.Fatal("expected j-mid to be evicted for Senior-2")
		}
		return nil
	})

	// Now all 4 sessions are active/protected (leader, s1, fresh-slice queued, Senior-2 queued):
	// no eligible finished Junior remains -> creating another MUST fail with max_sessions error.
	if _, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader}, collabMakeCall(toolNameDelegate, `{
		"title": "Third Group",
		"instructions": "Over capacity",
		"criteria": "Done",
		"senior": "Senior-3"
	}`)); err == nil || !strings.Contains(err.Error(), "max_sessions") {
		t.Fatalf("expected max_sessions failure when no evictable junior exists, got err=%v", err)
	}
}

func TestJuniorAndSeniorMeaningfulSummariesAndReportOrdering(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/srv/api"
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/srv/api", Path: "/srv/api"}
		st.Tasks["t1"] = &Task{
			ID:       "t1",
			Title:    "Harden Auth Middleware",
			Owner:    "s1",
			Project:  "api",
			Status:   "running",
			ReadOnly: true,
			Criteria: "All JWT checks verified",
			Members:  []string{"s1", "j1"},
			Handoffs: map[string]string{},
		}
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-Auth",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t1",
			Status:  "waiting_peer",
			Project: "api",
			Path:    "/srv/api",
		}
		st.Agents["j1"] = &Agent{
			ID:      "j1",
			Name:    "jwt-audit",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t1",
			Status:  "running",
			Project: "api",
			Path:    "/srv/api/auth",
			Host:    "gpu-1",
		}
		st.Agents["j-orphan"] = &Agent{
			ID:      "j-orphan",
			Name:    "orphan-worker",
			Role:    "junior",
			Parent:  Leader, // Not a Senior!
			Status:  "running",
			Project: "api",
			Path:    "/srv/api",
		}
	})

	// 1. Orphan junior (no parent Senior to report to) MUST NOT persist a summary.
	if err := h.engine.finish(Agent{ID: "j-orphan", Role: "junior"}, "Found issue in auth.go."); err != nil {
		t.Fatalf("orphan finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Agents["j-orphan"].Summary != "" {
			t.Fatalf("junior without senior report must NOT persist summary, got %q", st.Agents["j-orphan"].Summary)
		}
		return nil
	})

	// 2. Junior reporting to Senior persists meaningful <=5 line summary (objective, repo/host, key findings, no filler).
	noisyJuniorReport := strings.Join([]string{
		"Sure! I'd be happy to help.",
		"## Summary",
		"Found clock-skew bug in internal/auth/jwt.go:88 missing 30s leeway.",
		"Verified with `go test ./internal/auth/...` (14 passed, 0 failed).",
		"Published evidence as auth-audit@v1 on the task board.",
		"---",
		"Ready for integration.",
		"Let me know if you need anything else!",
	}, "\n")
	if err := h.engine.finish(Agent{ID: "j1", Role: "junior"}, noisyJuniorReport); err != nil {
		t.Fatalf("j1 finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		j1 := st.Agents["j1"]
		lines := strings.Split(j1.Summary, "\n")
		if len(lines) < 3 || len(lines) > 5 {
			t.Fatalf("expected 3..5 concise lines for junior summary, got %d:\n%s", len(lines), j1.Summary)
		}
		for _, want := range []string{"jwt-audit", "Harden Auth Middleware", "api", "/srv/api/auth", "gpu-1", "READONLY", "jwt.go:88", "auth-audit@v1"} {
			if !strings.Contains(j1.Summary, want) {
				t.Errorf("junior summary missing %q:\n%s", want, j1.Summary)
			}
		}
		for _, filler := range []string{"happy to help", "Let me know", "Ready for integration", "## Summary"} {
			if strings.Contains(j1.Summary, filler) {
				t.Errorf("junior summary should strip generic filler %q:\n%s", filler, j1.Summary)
			}
		}
		// Handoff must have been delivered to Senior s1.
		if len(st.Agents["s1"].Inbox) != 1 || st.Agents["s1"].Inbox[0].Kind != "handoff" {
			t.Fatalf("expected handoff delivered to senior s1, got %+v", st.Agents["s1"].Inbox)
		}
		return nil
	})

	// Drain s1 inbox and finish Senior with verbose report -> <=3 concise bullets!
	_ = h.store.Update(func(st *State) error {
		st.Agents["s1"].Inbox = nil
		st.Agents["s1"].Status = "running"
		return nil
	})
	noisySeniorReport := strings.Join([]string{
		"Here is the summary:",
		"Audited JWT middleware in internal/auth/jwt.go and confirmed 30s leeway gap.",
		"Verified 14 unit tests pass under READONLY inspection with zero regressions.",
		"Published consolidated evidence ref auth-audit@v1 for downstream consumers.",
		"Minor style note about comments in helper file.",
		"Thanks, let me know if you need anything else!",
	}, "\n")
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, noisySeniorReport); err != nil {
		t.Fatalf("s1 finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		s1 := st.Agents["s1"]
		bullets := strings.Split(s1.Summary, "\n")
		if len(bullets) == 0 || len(bullets) > 3 {
			t.Fatalf("expected 1..3 concise bullets for senior summary, got %d:\n%s", len(bullets), s1.Summary)
		}
		for _, bl := range bullets {
			if !strings.HasPrefix(bl, "- ") {
				t.Errorf("expected senior summary line to be a bullet ('- ...'), got %q", bl)
			}
		}
		for _, filler := range []string{"Here is the summary", "let me know"} {
			if strings.Contains(strings.ToLower(s1.Summary), strings.ToLower(filler)) {
				t.Errorf("senior summary should strip filler %q:\n%s", filler, s1.Summary)
			}
		}
		return nil
	})
}

func TestRejectStaleReferences(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo"
		st.Tasks["t1"] = &Task{
			ID:      "t1",
			Title:   "Active Group",
			Owner:   "s1",
			Project: "/repo",
			Status:  "running",
			Members: []string{"s1", "j1"},
			Board: []Entry{
				{ID: "e1", Author: "s1", Kind: "artifact", Ref: "spec@v1", Text: "v1 draft", At: 10},
				{ID: "e2", Author: "s1", Kind: "artifact", Ref: "spec@v2", Text: "v2 final", At: 20},
			},
		}
		st.Tasks["tCancelled"] = &Task{
			ID:      "tCancelled",
			Title:   "Cancelled Group",
			Owner:   "s1",
			Project: "/repo",
			Status:  "cancelled",
		}
		st.Agents["s1"] = &Agent{ID: "s1", Name: "Senior-1", Role: "senior", Parent: Leader, TaskID: "t1", Status: "running", Project: "/repo", Path: "/repo"}
		st.Agents["s2"] = &Agent{ID: "s2", Name: "Senior-2", Role: "senior", Parent: Leader, TaskID: "t1", Status: "running", Project: "/repo", Path: "/repo"}
		st.Agents["j1"] = &Agent{ID: "j1", Name: "Junior-Done", Role: "junior", Parent: "s1", TaskID: "t1", Status: "completed", Project: "/repo", Path: "/repo"}
	})
	ctx := context.Background()

	// 1. Stale task_id in send_peer rejected.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "s2",
		"task_id": "nonexistent-task",
		"message": "check this"
	}`)); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale task_id error, got %v", err)
	}

	// 2. Stale reply_to in send_peer rejected.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "s2",
		"reply_to": "missing-env-id",
		"message": "replying"
	}`)); err == nil || !strings.Contains(err.Error(), "reply_to") {
		t.Fatalf("expected stale reply_to error, got %v", err)
	}

	// 3. Stale superseded artifact ref (spec@v1 when spec@v2 exists) rejected; spec@v2 accepted; future spec@v9 rejected.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "s2",
		"refs": ["spec@v1"],
		"message": "using old spec"
	}`)); err == nil || !strings.Contains(err.Error(), "stale artifact reference") {
		t.Fatalf("expected stale artifact reference error for spec@v1, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "s2",
		"refs": ["spec@v9"],
		"message": "using nonexistent version"
	}`)); err == nil || !strings.Contains(err.Error(), "unknown artifact reference") {
		t.Fatalf("expected unknown artifact reference error for spec@v9, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameSendPeer, `{
		"to": "s2",
		"refs": ["spec@v2"],
		"message": "using latest spec"
	}`)); err != nil {
		t.Fatalf("expected latest spec@v2 to succeed, got %v", err)
	}

	// 4. board_publish rejects explicit stale/duplicate version ref and cancelled task.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "artifact",
		"ref": "spec@v1",
		"text": "rewriting old version"
	}`)); err == nil || !strings.Contains(err.Error(), "stale artifact ref") {
		t.Fatalf("expected stale ref error on board_publish spec@v1, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "artifact",
		"ref": "spec@v2",
		"text": "duplicate v2"
	}`)); err == nil || !strings.Contains(err.Error(), "stale artifact ref") {
		t.Fatalf("expected duplicate ref error on board_publish spec@v2, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "blocker",
		"ref": "spec@v2",
		"text": "blocked on latest spec@v2"
	}`)); err != nil {
		t.Fatalf("expected blocker citing latest spec@v2 to succeed, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"task_id": "tCancelled",
		"text": "late note"
	}`)); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancelled task error on board_publish, got %v", err)
	}

	// 5. wait rejects unknown/evicted or already-completed for_agents.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameWait, `{
		"reason": "waiting on ghost",
		"for_agents": ["evicted-j9"]
	}`)); err == nil || !strings.Contains(err.Error(), "stale wait target") {
		t.Fatalf("expected stale wait target error for unknown agent, got %v", err)
	}
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameWait, `{
		"reason": "waiting on finished junior",
		"for_agents": ["j1"]
	}`)); err == nil || !strings.Contains(err.Error(), "already completed") {
		t.Fatalf("expected stale wait target error for completed agent, got %v", err)
	}

	// 6. finish rejects stale explicit TaskID mismatch.
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior", TaskID: "old-task"}, "done"); err == nil || !strings.Contains(err.Error(), "stale task reference") {
		t.Fatalf("expected stale task reference error in finish, got %v", err)
	}
}

func TestSeniorFinishHandlesPendingInboxNoDuplicatesAndReactiveChildFailure(t *testing.T) {
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo"
		st.Agents[Leader] = &Agent{ID: Leader, Name: "Leader", Role: Leader, Status: "idle", Project: "/repo", Path: "/repo"}
		st.Tasks["g1"] = &Task{
			ID:       "g1",
			Title:    "Integrate Pipeline",
			Owner:    "s1",
			Project:  "/repo",
			Status:   "running",
			Criteria: "All slices verified",
			Members:  []string{"s1", "j1", "j2"},
			Handoffs: map[string]string{},
		}
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-Pipe",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "g1",
			Status:  "running",
			Project: "/repo",
			Path:    "/repo",
		}
		st.Agents["j1"] = &Agent{
			ID:      "j1",
			Name:    "Junior-Ok",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "g1",
			Status:  "completed",
			Project: "/repo",
			Path:    "/repo",
		}
		// j2 failed (as workerFailTurn sets it without notifying Senior).
		st.Agents["j2"] = &Agent{
			ID:      "j2",
			Name:    "Junior-Fail",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "g1",
			Status:  "failed",
			Project: "/repo",
			Path:    "/repo",
			Transcript: []Line{
				{Kind: "error", Text: "exit_code 1: syntax error in pipeline.go:42", At: 100},
			},
		}
		// j1's handoff is still sitting unread in s1.Inbox!
		st.Agents["s1"].Inbox = []Envelope{
			{ID: "h-j1", From: "j1", To: "s1", TaskID: "g1", Kind: "handoff", Text: "j1 finished parser"},
		}
	})

	// 1. Senior calls finish() while j1 handoff is in Inbox AND j2 failed without notice:
	//    Must NOT complete task or notify Leader; must sync j2 failure, requeue s1, and wake s1!
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "All looks complete!"); err != nil {
		t.Fatalf("s1 finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		s1 := st.Agents["s1"]
		g1 := st.Tasks["g1"]
		if g1.Status == "completed" {
			t.Fatal("senior must NOT complete task while pending junior handoff & failure exist")
		}
		if s1.Status != "queued" {
			t.Fatalf("expected s1 requeued to handle inbox, got %s", s1.Status)
		}
		if len(st.Agents[Leader].Inbox) != 0 {
			t.Fatalf("leader must NOT receive premature handoff, got %+v", st.Agents[Leader].Inbox)
		}
		// Inbox should now hold both j1's handoff AND j2's reactive failure notification!
		if len(s1.Inbox) != 2 || s1.Inbox[1].Kind != "failure" || !strings.Contains(s1.Inbox[1].Text, "pipeline.go:42") {
			t.Fatalf("expected j1 handoff + j2 reactive failure in s1.Inbox, got %+v", s1.Inbox)
		}
		if !strings.Contains(g1.Handoffs["j2"], "[FAILED]") {
			t.Fatalf("expected [FAILED] handoff recorded for j2, got %q", g1.Handoffs["j2"])
		}
		return nil
	})
	if len(h.woken) != 1 || h.woken[0] != "s1" {
		t.Fatalf("expected s1 woken to handle inbox, got %v", h.woken)
	}

	// 2. Simulate Senior draining j1 handoff + j2 failure, then a NEW inbox message arrives
	//    after the last Junior report right before Senior calls finish()!
	h.woken = nil
	_ = h.store.Update(func(st *State) error {
		st.Agents["s1"].Inbox = []Envelope{
			{ID: "late-steer", From: Leader, To: "s1", TaskID: "g1", Kind: "steer", Text: "Also verify benchmarks."},
		}
		st.Agents["s1"].Status = "running"
		return nil
	})
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "Fixed pipeline.go:42 and integrated j1."); err != nil {
		t.Fatalf("s1 finish with late inbox err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Tasks["g1"].Status == "completed" || len(st.Agents[Leader].Inbox) != 0 {
			t.Fatal("senior must NOT complete when new inbox message arrived before finish")
		}
		// Must NOT duplicate j2 failure notification!
		if len(st.Agents["s1"].Inbox) != 1 {
			t.Fatalf("expected only late-steer in inbox (no duplicate j2 failure), got %+v", st.Agents["s1"].Inbox)
		}
		return nil
	})

	// 3. Drain late-steer; now Senior finishes -> completes g1 and notifies Leader ONCE.
	h.woken = nil
	_ = h.store.Update(func(st *State) error {
		st.Agents["s1"].Inbox = nil
		st.Agents["s1"].Status = "running"
		return nil
	})
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "Fixed pipeline.go:42, integrated j1, and verified benchmarks pass."); err != nil {
		t.Fatalf("s1 final finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Tasks["g1"].Status != "completed" || st.Agents["s1"].Status != "completed" {
			t.Fatalf("expected g1 and s1 completed, got g1=%s s1=%s", st.Tasks["g1"].Status, st.Agents["s1"].Status)
		}
		if len(st.Agents[Leader].Inbox) != 1 {
			t.Fatalf("expected exactly 1 leader handoff, got %d", len(st.Agents[Leader].Inbox))
		}
		return nil
	})

	// 4. Calling finish() a second time on already-completed g1 MUST NOT send a duplicate Leader handoff!
	h.woken = nil
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "Duplicate finish call."); err != nil {
		t.Fatalf("s1 duplicate finish err: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if len(st.Agents[Leader].Inbox) != 1 {
			t.Fatalf("expected NO duplicate leader handoff, got %d", len(st.Agents[Leader].Inbox))
		}
		return nil
	})

	// 5. Senior calling wait() when a child Junior already failed wakes self with reactive failure (no deadlock).
	h2 := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo"
		st.Tasks["g2"] = &Task{ID: "g2", Title: "Wait Test", Owner: "s2", Project: "/repo", Status: "running", Members: []string{"s2", "j-dead"}}
		st.Agents["s2"] = &Agent{ID: "s2", Name: "Senior-2", Role: "senior", Parent: Leader, TaskID: "g2", Status: "running", Project: "/repo", Path: "/repo"}
		st.Agents["j-dead"] = &Agent{
			ID: "j-dead", Name: "Junior-Dead", Role: "junior", Parent: "s2", TaskID: "g2", Status: "failed", Project: "/repo", Path: "/repo",
			Transcript: []Line{{Kind: "error", Text: "OOM killed", At: 1}},
		}
	})
	_, suspend, err := h2.engine.execute(context.Background(), Agent{ID: "s2", Role: "senior"}, collabMakeCall(toolNameWait, `{"reason":"wait for j-dead","for_agents":["j-dead"]}`))
	if err != nil || !suspend {
		t.Fatalf("senior wait with failed child failed: suspend=%v err=%v", suspend, err)
	}
	if len(h2.woken) != 1 || h2.woken[0] != "s2" {
		t.Fatalf("expected senior s2 immediately woken on already-failed child, got %v", h2.woken)
	}
	_ = h2.store.View(func(st *State) error {
		if len(st.Agents["s2"].Inbox) != 1 || st.Agents["s2"].Inbox[0].Kind != "failure" {
			t.Fatalf("expected reactive failure envelope in s2 inbox, got %+v", st.Agents["s2"].Inbox)
		}
		return nil
	})
}

func TestUltraIntegrationValidationKnowledgeReconcile(t *testing.T) {
	ctx := context.Background()
	h := newCollabTestHarness(t, Policy{}, func(st *State) {
		st.Project = "/repo"
		st.Tasks["g1"] = &Task{
			ID:      "g1",
			Title:   "Gemma4 Enablement",
			Owner:   "s1",
			Project: "/repo",
			Status:  "running",
			Members: []string{"s1"},
		}
		st.Agents["s1"] = &Agent{
			ID: "s1", Name: "Mark", Role: "senior", Parent: Leader, TaskID: "g1",
			Status: "running", Project: "/repo", Path: "/repo",
		}
		st.Leases["host:b60"] = &Lease{
			Host:   "b60",
			Owner:  "s1",
			Job:    "job-stale-42",
			Status: leaseStatusRecovery,
		}
	})

	// 1. Engine.Handle dispatches "reconcile" op cleanly.
	if _, err := h.engine.Handle(ctx, Request{Op: "reconcile", ID: "job-stale-42", Text: "confirmed-stopped"}); err != nil {
		t.Fatalf("Handle(reconcile) failed: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if _, exists := st.Leases["host:b60"]; exists {
			t.Fatal("expected reconciled recovery lease to be removed")
		}
		return nil
	})

	// 2. Publish a versioned build via board_publish -> Senior finish() must defer completion until validated!
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "build",
		"ref": "openvino",
		"text": "Compiled OpenVINO Gemma4 kernel"
	}`)); err != nil {
		t.Fatalf("board_publish build failed: %v", err)
	}

	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, "All done early!"); err != nil {
		t.Fatalf("finish with pending build returned unexpected error: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Tasks["g1"].Status == "completed" {
			t.Fatal("expected Senior completion to be deferred while openvino@v1 is untested")
		}
		if st.Agents["s1"].Status != "queued" || len(st.Agents["s1"].Inbox) == 0 {
			t.Fatalf("expected Senior requeued with validation reminder, status=%s inbox=%d", st.Agents["s1"].Status, len(st.Agents["s1"].Inbox))
		}
		return nil
	})

	// 3. Publish invalid pass (missing config/evidence) -> rejected by checkValidation.
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "pass",
		"ref": "openvino@v1",
		"text": "looks good"
	}`)); err == nil {
		t.Fatal("expected pass without config and evidence to be rejected")
	}

	// 4. Publish valid pass for openvino@v1 -> Senior finish() now completes and captures knowledge!
	if _, _, err := h.engine.execute(ctx, Agent{ID: "s1", Role: "senior"}, collabMakeCall(toolNameBoardPublish, `{
		"kind": "pass",
		"ref": "openvino@v1",
		"text": "config: arrow-lake fp16; evidence: cosine=0.9998 across 20 prompts"
	}`)); err != nil {
		t.Fatalf("board_publish valid pass failed: %v", err)
	}
	// Drain queued validation reminder before finishing.
	_ = h.store.Update(func(st *State) error {
		st.Agents["s1"].Inbox = nil
		st.Agents["s1"].Status = "running"
		return nil
	})
	report := "## Summary\nEnabled Gemma4 in OpenVINO and validated accuracy.\n\n## Reusable Facts\n- Gemma4 attention requires explicit RMS scaling factor on Intel GPU."
	if err := h.engine.finish(Agent{ID: "s1", Role: "senior"}, report); err != nil {
		t.Fatalf("finish after pass failed: %v", err)
	}
	_ = h.store.View(func(st *State) error {
		if st.Tasks["g1"].Status != "completed" || st.Agents["s1"].Status != "completed" {
			t.Fatalf("expected g1 and s1 completed, got task=%s agent=%s", st.Tasks["g1"].Status, st.Agents["s1"].Status)
		}
		if len(st.Knowledge) == 0 {
			t.Fatal("expected captureEvidence to record consolidated knowledge on Senior completion")
		}
		return nil
	})

	// 5. memory_search finds both captured knowledge and board evidence via lookupHistory.
	res, _, err := h.engine.execute(ctx, Agent{ID: Leader, Role: Leader, Project: "/repo"}, collabMakeCall(toolNameMemorySearch, `{
		"query": "RMS scaling",
		"scope": "project"
	}`))
	if err != nil || !strings.Contains(res, "RMS scaling") {
		t.Fatalf("expected memory_search to find captured fact, res=%q err=%v", res, err)
	}
}

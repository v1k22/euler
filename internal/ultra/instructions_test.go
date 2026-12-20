package ultra

import (
	"strings"
	"testing"

	"euler/internal/projectctx"
	"euler/internal/skills"
)

func TestSystemPromptLeaderSeniorJunior(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"api": "/srv/api",
			"web": "/srv/web",
		},
		Hosts:       []string{"gpu-1"},
		MaxSessions: 12,
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/api"
		st.Tasks["t1"] = &Task{
			ID:       "t1",
			Title:    "Harden Auth Middleware",
			Owner:    "s1",
			Project:  "/srv/api",
			Status:   "running",
			Criteria: "All JWT edge cases covered and verified.",
			ReadOnly: true,
			Started:  1000,
			Members:  []string{"s1", "j1", "j2"},
			Handoffs: map[string]string{
				"j2": "Audited token expiry and found clock-skew issue.",
			},
			Board: []Entry{
				{ID: "e1", Author: "j2", Kind: "artifact", Ref: "auth-audit@v1", Text: "Detailed JWT findings", At: 1100},
			},
		}
		st.Tasks["t2"] = &Task{
			ID:       "t2",
			Title:    "Update Web Bundle",
			Owner:    "s2",
			Project:  "web",
			Status:   "queued",
			Criteria: "Zero lint warnings",
			Started:  1200,
			Members:  []string{"s2"},
		}
		st.Agents[Leader] = &Agent{
			ID:      Leader,
			Name:    "Leader",
			Role:    Leader,
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-Auth",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t1",
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
			Branch:  "feat/auth",
		}
		st.Agents["s2"] = &Agent{
			ID:      "s2",
			Name:    "Senior-Web",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t2",
			Status:  "queued",
			Project: "web",
			Path:    "/srv/web",
			Host:    "gpu-1",
		}
		st.Agents["j1"] = &Agent{
			ID:      "j1",
			Name:    "Junior-KeyCheck",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t1",
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
		st.Agents["j2"] = &Agent{
			ID:      "j2",
			Name:    "Junior-Expiry",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t1",
			Status:  "completed",
			Project: "/srv/api",
			Path:    "/srv/api",
			Summary: "Audited expiry checks.",
		}
		st.Questions["q1"] = &Question{
			ID:      "q1",
			AgentID: "j1",
			TaskID:  "t1",
			Text:    "Allow RS256 alongside EdDSA?",
			Options: []string{"EdDSA only", "Both"},
			At:      1300,
		}
		st.Knowledge = []Memory{
			{ID: "m1", Kind: "architecture", Project: "/srv/api", AgentID: "s1", Text: "API uses EdDSA tokens by default.", At: 100},
			{ID: "m2", Kind: "convention", Project: "", AgentID: Leader, Text: "All public Go helpers must be concise.", At: 200},
			{ID: "m3", Kind: "fact", Project: "web", AgentID: "s2", Text: "Web app uses Vite 6.", At: 300},
		}
		st.Leases["path:/srv/api"] = &Lease{
			Owner:  "j1",
			Path:   "/srv/api",
			Status: "running",
		}
	})

	h.skills = []skills.Skill{
		{
			Name:        "go-security-audit",
			Description: "Checklist for auditing Go authentication code.",
			FilePath:    "/srv/api/.euler/skills/go-security-audit/SKILL.md",
		},
	}

	// 1. Leader prompt checks.
	leaderSys := h.engine.system(Agent{ID: Leader, Role: Leader})
	for _, want := range []string{
		"Euler Ultra Leader",
		"DO NOT code, edit files, or execute shell commands",
		"Acknowledge launches immediately",
		"api=/srv/api",
		"web=/srv/web",
		"Allowed Remote Hosts: gpu-1",
		"## Group Statuses",
		"Harden Auth Middleware",
		"Update Web Bundle",
		"## Senior Registry",
		"Senior-Auth",
		"Senior-Web",
		"## Pending Unanswered User Questions",
		"Allow RS256 alongside EdDSA?",
		"API uses EdDSA tokens by default.",
		"All public Go helpers must be concise.",
		"<available_skills>",
		"go-security-audit",
		"reference relevant skill names",
	} {
		if !strings.Contains(leaderSys, want) {
			t.Errorf("leader system prompt missing %q", want)
		}
	}
	if strings.Contains(leaderSys, "Web app uses Vite 6.") {
		t.Error("leader system prompt on /srv/api should not include unrelated project 'web' memory")
	}

	// 2. Senior prompt checks (including READONLY, active children wait warning, board, handoffs, leases, skills).
	seniorSys := h.engine.system(Agent{ID: "s1", Role: "senior"})
	for _, want := range []string{
		"Euler Ultra Senior",
		"Access Mode: READONLY",
		"Branch: feat/auth",
		"## Current Task",
		"All JWT edge cases covered and verified.",
		"Active Delegated Children (WAIT before completing): Junior-KeyCheck",
		"auth-audit@v1",
		"Audited token expiry",
		"## Your Junior Sessions",
		"Junior-KeyCheck",
		"Junior-Expiry",
		"## Active Workspace Leases",
		"<available_skills>",
	} {
		if !strings.Contains(seniorSys, want) {
			t.Errorf("senior system prompt missing %q", want)
		}
	}

	// 3. Remote-host Senior skips local filesystem skill discovery.
	remoteSeniorSys := h.engine.system(Agent{ID: "s2", Role: "senior"})
	if strings.Contains(remoteSeniorSys, "<available_skills>") {
		t.Error("remote-host agent should not include local filesystem skills")
	}
	if !strings.Contains(remoteSeniorSys, "Web app uses Vite 6.") {
		t.Error("Senior-Web on project 'web' should see project 'web' memory")
	}

	// 4. Junior prompt checks (<=5-line summary discipline, sibling list, READONLY).
	juniorSys := h.engine.system(Agent{ID: "j1", Role: "junior"})
	for _, want := range []string{
		"Euler Ultra Junior",
		"<=5-line summary",
		"Access Mode: READONLY",
		"## Sibling Juniors (Same Group)",
		"Junior-Expiry",
	} {
		if !strings.Contains(juniorSys, want) {
			t.Errorf("junior system prompt missing %q", want)
		}
	}
}

func TestSystemPromptAdvertisesExternalPeerJuniorsAndSeniorFailures(t *testing.T) {
	pol := Policy{
		Projects: map[string]string{
			"api": "/srv/api",
			"web": "/srv/web",
		},
		Hosts: []string{"gpu-1"},
	}

	h := newCollabTestHarness(t, pol, func(st *State) {
		st.Project = "/srv/api"
		st.Tasks["t1"] = &Task{
			ID:      "t1",
			Title:   "API Auth",
			Owner:   "s1",
			Project: "api",
			Status:  "running",
			Members: []string{"s1", "j1", "j-fail"},
			Board: []Entry{
				{ID: "b1", Author: "s1", Kind: "artifact", Ref: "auth-spec@v1", Text: "v1 draft", At: 100},
				{ID: "b2", Author: "s1", Kind: "artifact", Ref: "auth-spec@v2", Text: "v2 final", At: 200},
			},
		}
		st.Tasks["t2"] = &Task{
			ID:      "t2",
			Title:   "Web UI",
			Owner:   "s2",
			Project: "web",
			Status:  "running",
			Members: []string{"s2", "j-ext-active", "j-ext-done", "j-ext-idle"},
			Board: []Entry{
				{ID: "b3", Author: "s2", Kind: "evidence", Ref: "web-csp@v1", Text: "CSP verified", At: 150},
			},
		}

		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-API",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t1",
			Status:  "running",
			Project: "api",
			Path:    "/srv/api",
			Inbox:   []Envelope{{ID: "env-1", From: "j1", To: "s1", Kind: "handoff", Text: "pending handoff"}},
		}
		st.Agents["s2"] = &Agent{
			ID:      "s2",
			Name:    "Senior-Web",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t2",
			Status:  "running",
			Project: "web",
			Path:    "/srv/web",
		}
		st.Agents["j1"] = &Agent{
			ID:      "j1",
			Name:    "Junior-API-1",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t1",
			Status:  "running",
			Project: "api",
			Path:    "/srv/api",
		}
		st.Agents["j-fail"] = &Agent{
			ID:      "j-fail",
			Name:    "Junior-Broken",
			Role:    "junior",
			Parent:  "s1",
			TaskID:  "t1",
			Status:  "failed",
			Project: "api",
			Path:    "/srv/api",
			Transcript: []Line{
				{Kind: "error", Text: "build failed: undefined symbol Foo", At: 300},
			},
		}
		st.Agents["j-ext-active"] = &Agent{
			ID:      "j-ext-active",
			Name:    "Junior-Web-Active",
			Role:    "junior",
			Parent:  "s2",
			TaskID:  "t2",
			Status:  "waiting_peer",
			Project: "web",
			Path:    "/srv/web",
			Host:    "gpu-1",
		}
		st.Agents["j-ext-done"] = &Agent{
			ID:      "j-ext-done",
			Name:    "Junior-Web-Completed",
			Role:    "junior",
			Parent:  "s2",
			TaskID:  "t2",
			Status:  "completed",
			Project: "web",
			Path:    "/srv/web",
		}
		st.Agents["j-ext-idle"] = &Agent{
			ID:      "j-ext-idle",
			Name:    "Junior-Web-Idle",
			Role:    "junior",
			Parent:  "s2",
			Status:  "idle",
			Project: "web",
			Path:    "/srv/web",
		}
	})

	// 1. Junior system prompt advertises active external peer Junior (from Senior-Web's group)
	//    and omits dormant (completed/idle) external Juniors!
	jSys := h.engine.system(Agent{ID: "j1", Role: "junior"})
	for _, want := range []string{
		"## External Peer Juniors (Cross-Group Knowledge Exchange)",
		"Junior-Web-Active",
		"id=j-ext-active",
		"Senior-Web (s2)",
		"host=gpu-1",
		"cross-group steer is refused",
	} {
		if !strings.Contains(jSys, want) {
			t.Errorf("junior system prompt missing %q:\n%s", want, jSys)
		}
	}
	for _, omit := range []string{"Junior-Web-Completed", "Junior-Web-Idle"} {
		if strings.Contains(jSys, omit) {
			t.Errorf("junior system prompt should NOT advertise dormant external junior %q:\n%s", omit, jSys)
		}
	}

	// 2. Senior system prompt surfaces failed child error, pending unread inbox warning,
	//    stale board ref tag, and cross-group published refs in Group Statuses!
	sSys := h.engine.system(Agent{ID: "s1", Role: "senior"})
	for _, want := range []string{
		"Failed Delegated Children (REACTIVE ACTION REQUIRED before completing)",
		"Junior-Broken (id=j-fail): build failed: undefined symbol Foo",
		"Pending Unread Inbox Messages (handle all before completing): 1",
		"(stale; latest=auth-spec@v2)",
		"refs=web-csp@v1",
		"<=3-bullet summary",
	} {
		if !strings.Contains(sSys, want) {
			t.Errorf("senior system prompt missing %q:\n%s", want, sSys)
		}
	}
}

func TestSystemPromptProjectContextLocalAndRemote(t *testing.T) {
	h := newCollabTestHarness(t, Policy{Projects: map[string]string{"api": "/srv/api"}, Hosts: []string{"gpu-1"}}, func(st *State) {
		st.Project = "/srv/api"
		st.Agents[Leader] = &Agent{
			ID:      Leader,
			Name:    "Leader",
			Role:    Leader,
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Senior-Local",
			Role:    "senior",
			Parent:  Leader,
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
		st.Agents["s2"] = &Agent{
			ID:      "s2",
			Name:    "Senior-Remote",
			Role:    "senior",
			Parent:  Leader,
			Status:  "running",
			Project: "/srv/api",
			Path:    "/srv/api",
			Host:    "gpu-1",
		}
	})

	prevHook := collabDiscoverProjectContextHook
	t.Cleanup(func() { collabDiscoverProjectContextHook = prevHook })
	collabDiscoverProjectContextHook = func(cwd string) []projectctx.File {
		return []projectctx.File{{
			Path:    cwd + "/AGENTS.md",
			Content: "Always keep modules clean and well-tested.",
		}}
	}

	// Local Leader & Senior get <project_context> immediately after the role prompt.
	localSys := h.engine.system(Agent{ID: "s1", Role: "senior", Path: "/srv/api"})
	if !strings.Contains(localSys, "<project_context>") || !strings.Contains(localSys, "Always keep modules clean and well-tested.") {
		t.Fatalf("expected <project_context> in local Senior system prompt:\n%s", localSys)
	}
	roleIdx := strings.Index(localSys, "You are Euler Ultra Senior")
	ctxIdx := strings.Index(localSys, "<project_context>")
	if roleIdx < 0 || ctxIdx < roleIdx {
		t.Fatalf("expected <project_context> after role prompt (roleIdx=%d, ctxIdx=%d)", roleIdx, ctxIdx)
	}

	// Remote Senior (Host != "") skips local machine's <project_context>.
	remoteSys := h.engine.system(Agent{ID: "s2", Role: "senior", Path: "/srv/api", Host: "gpu-1"})
	if strings.Contains(remoteSys, "<project_context>") {
		t.Fatalf("expected remote Senior system prompt to omit local <project_context>:\n%s", remoteSys)
	}
}

func TestStaticSystemImmutableAcrossFleetMutationsAndDynamicContextUpdates(t *testing.T) {
	h := newCollabTestHarness(t, Policy{Projects: map[string]string{"api": "/srv/api"}}, func(st *State) {
		st.Project = "/srv/api"
		st.Agents[Leader] = &Agent{
			ID:      Leader,
			Name:    "Leader",
			Role:    Leader,
			Status:  "idle",
			Project: "/srv/api",
			Path:    "/srv/api",
		}
	})

	beforeStatic := h.engine.staticSystem(Agent{ID: Leader, Role: Leader})
	beforeDynamic := h.engine.dynamicContext(Agent{ID: Leader, Role: Leader})

	// Mutate live fleet state heavily: spawn Senior, create task, open question, add memory, acquire lease.
	if err := h.store.Update(func(st *State) error {
		st.Agents[Leader].Status = "running"
		st.Agents["s1"] = &Agent{
			ID:      "s1",
			Name:    "Nova",
			Role:    "senior",
			Parent:  Leader,
			TaskID:  "t1",
			Status:  "completed",
			Project: "/srv/api",
			Path:    "/srv/api",
			Summary: "Finished copilot audit.",
		}
		st.Tasks["t1"] = &Task{
			ID:      "t1",
			Title:   "Audit copilot auth",
			Owner:   "s1",
			Project: "/srv/api",
			Status:  "completed",
			Members: []string{"s1"},
		}
		st.Questions["q1"] = &Question{
			ID:      "q1",
			AgentID: "s1",
			TaskID:  "t1",
			Text:    "Ship patch?",
		}
		st.Knowledge = append(st.Knowledge, Memory{
			ID:      "m1",
			Kind:    "fact",
			Project: "/srv/api",
			AgentID: "s1",
			Text:    "Copilot uses device code flow.",
		})
		st.Leases["path:/srv/api"] = &Lease{Owner: "s1", Path: "/srv/api", Status: "running"}
		return nil
	}); err != nil {
		t.Fatalf("mutate fleet state: %v", err)
	}

	afterStatic := h.engine.staticSystem(Agent{ID: Leader, Role: Leader})
	afterDynamic := h.engine.dynamicContext(Agent{ID: Leader, Role: Leader})

	if beforeStatic != afterStatic {
		t.Fatalf("staticSystem mutated across fleet changes (breaks KV prefix cache)!\nBEFORE:\n%s\nAFTER:\n%s", beforeStatic, afterStatic)
	}
	if beforeDynamic == afterDynamic {
		t.Fatalf("expected dynamicContext to reflect fleet updates")
	}
	for _, want := range []string{"Nova", "Audit copilot auth", "Ship patch?", "Copilot uses device code flow."} {
		if !strings.Contains(afterDynamic, want) {
			t.Fatalf("expected dynamicContext to contain %q:\n%s", want, afterDynamic)
		}
	}
}

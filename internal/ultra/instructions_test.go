package ultra

import (
	"strings"
	"testing"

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

	// 4. Junior prompt checks (5-line summary discipline, sibling list, READONLY).
	juniorSys := h.engine.system(Agent{ID: "j1", Role: "junior"})
	for _, want := range []string{
		"Euler Ultra Junior",
		"5-line summary",
		"Access Mode: READONLY",
		"## Sibling Juniors (Same Group)",
		"Junior-Expiry",
	} {
		if !strings.Contains(juniorSys, want) {
			t.Errorf("junior system prompt missing %q", want)
		}
	}
}

package ultra

import (
	"strings"
	"testing"

	"euler/internal/llm"
)

func TestCaptureEvidenceSeniorEpisodeAndExplicitItems(t *testing.T) {
	st := &State{
		Project: "/srv/alpha",
		Agents:  map[string]*Agent{},
		Tasks:   map[string]*Task{},
	}
	senior := &Agent{
		ID:      "s1",
		Name:    "backend-go",
		Role:    "senior",
		Status:  "completed",
		Project: "/srv/alpha",
		Branch:  "feat/storage",
		Host:    "build-01",
		TaskID:  "t1",
		History: []llm.Message{
			{Role: "user", Content: "RAW_HISTORY_SHOULD_NEVER_BE_CAPTURED"},
			{Role: "assistant", Content: "RAW_ASSISTANT_HISTORY_BLOB"},
		},
		Transcript: []Line{
			{Kind: "tool", Text: "RAW_TRANSCRIPT_LINE_SHOULD_NEVER_BE_CAPTURED", At: 100},
		},
	}
	task := &Task{
		ID:       "t1",
		Title:    "Migrate session store to bbolt",
		Owner:    "s1",
		Project:  "/srv/alpha",
		Status:   "completed",
		Criteria: "Atomic persistence with single-writer transactions",
		Handoffs: map[string]string{
			"j1": "Implemented bucket layout",
			"j2": "Added recovery tests",
		},
		Board: []Entry{
			{ID: "b1", Author: "j1", Kind: "artifact", Ref: "store-schema@v1", Text: "Schema frozen", At: 101},
			{ID: "b2", Author: "s1", Kind: "test_result", Ref: "store-tests@v2", Text: "go test -race passed", At: 102},
			{ID: "b3", Author: "s1", Kind: "evidence", Text: "Verified crash recovery", At: 103},
		},
	}

	report := strings.Join([]string{
		"## Summary",
		"Migrated session persistence to bbolt with atomic Update transactions and verified recovery.",
		"",
		"## Reusable Facts",
		"- Store opens bbolt with 0600 file permissions and a 5s timeout.",
		"- Snapshot intentionally omits raw LLM History.",
		"",
		"## Recipes",
		"- Run `go test -race ./internal/ultra` after modifying store transactions.",
		"",
		"## Failed Approaches",
		"- Nesting store.View inside store.Update deadlocks on the bbolt write lock.",
		"",
		"- **Fact:** Evict retains shared Knowledge when pruning old sessions.",
		"[RECIPE] Reset temp store directories with t.TempDir() for isolated tests.",
		"[FAILED APPROACH] Keeping an open ReadTx across async worker wakes blocked writers.",
	}, "\n")

	captureEvidence(st, senior, task, report)

	var episodes, facts, recipes, failed []Memory
	for _, m := range st.Knowledge {
		if m.ID == "" {
			t.Fatalf("expected non-empty memory ID: %+v", m)
		}
		if m.Project != "/srv/alpha" {
			t.Fatalf("expected project /srv/alpha, got %q", m.Project)
		}
		if m.AgentID != "s1" || m.TaskID != "t1" {
			t.Fatalf("expected provenance AgentID=s1 TaskID=t1, got %+v", m)
		}
		if strings.Contains(m.Text, "RAW_HISTORY_SHOULD_NEVER_BE_CAPTURED") ||
			strings.Contains(m.Text, "RAW_TRANSCRIPT_LINE_SHOULD_NEVER_BE_CAPTURED") {
			t.Fatalf("raw history or transcript leaked into knowledge: %q", m.Text)
		}
		switch m.Kind {
		case knowledgeKindEpisode:
			episodes = append(episodes, m)
		case knowledgeKindFact:
			facts = append(facts, m)
		case knowledgeKindRecipe:
			recipes = append(recipes, m)
		case knowledgeKindFailedApproach:
			failed = append(failed, m)
		default:
			t.Fatalf("unexpected memory kind %q", m.Kind)
		}
	}

	if len(episodes) != 1 {
		t.Fatalf("expected 1 episode, got %d (%+v)", len(episodes), episodes)
	}
	ep := episodes[0].Text
	for _, want := range []string{
		"Goal: Migrate session store to bbolt",
		"Summary: Migrated session persistence to bbolt with atomic Update transactions and verified recovery.",
		"Evidence: store-schema@v1, store-tests@v2, evidence:b3",
		"Provenance: task=t1 senior=backend-go(s1) contributors=j1,j2 host=build-01 branch=feat/storage",
	} {
		if !strings.Contains(ep, want) {
			t.Errorf("episode missing %q:\ngot: %s", want, ep)
		}
	}

	if len(facts) != 3 {
		t.Fatalf("expected 3 explicit facts, got %d: %+v", len(facts), facts)
	}
	if len(recipes) != 2 {
		t.Fatalf("expected 2 explicit recipes, got %d: %+v", len(recipes), recipes)
	}
	if len(failed) != 2 {
		t.Fatalf("expected 2 explicit failed approaches, got %d: %+v", len(failed), failed)
	}
}

func TestCaptureEvidenceBoundsLargeReport(t *testing.T) {
	st := &State{Project: "/srv/alpha"}
	senior := &Agent{ID: "s1", Role: "senior", Status: "completed", Project: "/srv/alpha", TaskID: "t9"}
	task := &Task{ID: "t9", Title: "Large refactor", Owner: "s1", Project: "/srv/alpha", Status: "completed"}

	hugeReport := strings.Repeat("Detailed log line from verification run. ", 300)
	captureEvidence(st, senior, task, hugeReport)

	if len(st.Knowledge) != 1 {
		t.Fatalf("expected 1 bounded episode, got %d", len(st.Knowledge))
	}
	if len(st.Knowledge[0].Text) >= 600 {
		t.Fatalf("episode was not bounded (len=%d): %s", len(st.Knowledge[0].Text), st.Knowledge[0].Text)
	}
}

func TestCaptureEvidenceIgnoresUnmarkedProseAndCodeFences(t *testing.T) {
	st := &State{Project: "/srv/alpha"}
	senior := &Agent{ID: "s1", Role: "senior", Status: "completed", Project: "/srv/alpha", TaskID: "t2"}
	task := &Task{ID: "t2", Title: "Fix import cycle", Owner: "s1", Project: "/srv/alpha", Status: "completed"}

	report := strings.Join([]string{
		"In fact, the build failed initially because of a circular import between helper files.",
		"I followed the standard recipe of extracting a shared type and re-ran tests.",
		"That first approach failed quickly, so I cleaned it up and verified all packages compile.",
		"```markdown",
		"FACT: Code fence content must never be extracted as a fact.",
		"## Failed Approaches",
		"- Inside code block should be ignored.",
		"```",
	}, "\n")

	captureEvidence(st, senior, task, report)

	if len(st.Knowledge) != 1 {
		t.Fatalf("expected only 1 episode and 0 unmarked extractions, got %d: %+v", len(st.Knowledge), st.Knowledge)
	}
	if st.Knowledge[0].Kind != knowledgeKindEpisode {
		t.Fatalf("expected episode kind, got %q", st.Knowledge[0].Kind)
	}
}

func TestCaptureEvidenceOnlySuccessfulCompletedSenior(t *testing.T) {
	captureEvidence(nil, nil, nil, "report")

	cases := []struct {
		name       string
		role       string
		agentStat  string
		taskStatus string
		taskOwner  string
	}{
		{"leader_completed", "leader", "completed", "completed", "leader"},
		{"junior_completed", "junior", "completed", "completed", "j1"},
		{"senior_failed", "senior", "failed", "failed", "s1"},
		{"senior_cancelled", "senior", "cancelled", "cancelled", "s1"},
		{"senior_running", "senior", "running", "running", "s1"},
		{"senior_waiting_peer", "senior", "waiting_peer", "running", "s1"},
		{"senior_task_failed", "senior", "completed", "failed", "s1"},
		{"senior_wrong_owner", "senior", "completed", "completed", "s-other"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &State{Project: "/srv/alpha"}
			a := &Agent{ID: "s1", Role: tc.role, Status: tc.agentStat, Project: "/srv/alpha", TaskID: "t1"}
			if tc.role == "leader" {
				a.ID = "leader"
			} else if tc.role == "junior" {
				a.ID = "j1"
			}
			task := &Task{ID: "t1", Title: "Some task", Owner: tc.taskOwner, Project: "/srv/alpha", Status: tc.taskStatus}
			captureEvidence(st, a, task, "Completed work.\nFACT: Should not be saved.")
			if len(st.Knowledge) != 0 {
				t.Fatalf("expected 0 memories for %s, got %+v", tc.name, st.Knowledge)
			}
		})
	}
}

func TestCaptureEvidenceSkipsSecrets(t *testing.T) {
	st := &State{Project: "/srv/alpha"}
	senior := &Agent{ID: "s1", Role: "senior", Status: "completed", Project: "/srv/alpha", TaskID: "t3"}
	task := &Task{
		ID:      "t3",
		Title:   "Harden API authentication",
		Owner:   "s1",
		Project: "/srv/alpha",
		Status:  "completed",
		Board: []Entry{
			{ID: "b1", Kind: "evidence", Ref: "auth-tests@v1", Text: "Tests green"},
			{ID: "b2", Kind: "evidence", Ref: "token=secret_leak_999999", Text: "Bad ref"},
		},
	}

	report := strings.Join([]string{
		"## Summary",
		"Added key masking to auth store and verified 0600 permissions.",
		"Debug line: Authorization: Bearer " + "eyJ" + "hbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0NTY3ODkwIn0." + "abc123def456",
		"",
		"## Reusable Facts",
		"- DEEPSEEK_API_KEY is read from ~/.euler/auth.json or environment.",
		"- Never use " + "sk-live-" + "1234567890abcdef12345678 in fixtures.",
		"- Export OPENCODE_API_KEY=$OPENCODE_API_KEY before running integration tests.",
		"- Bad token " + "ghp_" + "1234567890abcdef1234567890 must be revoked.",
		"- Bad DB url postgres://admin:s3cr3tpass@db.internal:5432/app fails locally.",
		"- Bad key " + "AKIA" + "IOSFODNN7EXAMPLE in config.",
		"- Bad env DEEPSEEK_API_KEY=ds_secret_value_987654",
		"- Bad password=12345678",
		"- Bad PEM -----BEGIN RSA PRIVATE KEY-----",
		"- Auth token: expired triggers automatic OAuth refresh.",
		"- Password: <redacted> is safe to log in error messages.",
	}, "\n")

	captureEvidence(st, senior, task, report)

	if len(st.Knowledge) != 5 {
		t.Fatalf("expected 1 episode + 4 safe facts (all secrets skipped), got %d: %+v", len(st.Knowledge), st.Knowledge)
	}
	for _, m := range st.Knowledge {
		for _, forbidden := range []string{
			"sk-live-",
			"ghp_",
			"s3cr3tpass",
			"AKIAIOSFODNN7EXAMPLE",
			"ds_secret_value_987654",
			"12345678",
			"PRIVATE KEY",
			"eyJhbGciOi",
			"secret_leak_999999",
		} {
			if strings.Contains(m.Text, forbidden) {
				t.Fatalf("secret %q leaked into memory: %+v", forbidden, m)
			}
		}
	}
	if !strings.Contains(st.Knowledge[0].Text, "Evidence: auth-tests@v1") {
		t.Fatalf("expected safe ref auth-tests@v1 in episode, got: %s", st.Knowledge[0].Text)
	}
}

func TestCaptureEvidenceDeduplicationAndProjectScoping(t *testing.T) {
	st := &State{
		Project: "/srv/alpha",
		Knowledge: []Memory{
			{
				ID:      "pub-1",
				Kind:    "convention",
				Project: "/srv/alpha",
				AgentID: "s0",
				TaskID:  "t0",
				Text:    "Always run gofmt on modified Go files.",
				At:      10,
			},
		},
	}

	seniorA := &Agent{ID: "s1", Role: "senior", Status: "completed", Project: "/srv/alpha/", TaskID: "t1"}
	taskA1 := &Task{ID: "t1", Title: "Add parser", Owner: "s1", Project: "/srv/alpha/", Status: "completed"}
	report := strings.Join([]string{
		"Implemented parser and unit tests.",
		"FACT: Always run gofmt on modified Go files.",
		"FACT: Use deterministic sorting for snapshot responses.",
	}, "\n")

	// First capture for task t1 in /srv/alpha/.
	captureEvidence(st, seniorA, taskA1, report)
	// Repeat capture (idempotent retry).
	captureEvidence(st, seniorA, taskA1, report)

	// Second task t2 in same project /srv/alpha repeats the exact same fact with extra whitespace/case.
	taskA2 := &Task{ID: "t2", Title: "Add validator", Owner: "s1", Project: "/srv/alpha", Status: "completed"}
	captureEvidence(st, seniorA, taskA2, "Added validator.\nFACT:   use deterministic sorting for snapshot responses.  ")

	// Different project /srv/beta repeats the same fact -> must be stored separately for /srv/beta.
	seniorB := &Agent{ID: "s2", Role: "senior", Status: "completed", Project: "/srv/beta", TaskID: "t3"}
	taskB1 := &Task{ID: "t3", Title: "Add beta validator", Owner: "s2", Project: "/srv/beta", Status: "completed"}
	captureEvidence(st, seniorB, taskB1, "Added beta validator.\nFACT: Use deterministic sorting for snapshot responses.")

	// Expected entries:
	// 1. pub-1 ("Always run gofmt..." in /srv/alpha, deduplicated against memory_publish!)
	// 2. episode for t1 (/srv/alpha)
	// 3. fact "Use deterministic sorting..." (/srv/alpha, deduplicated across t1 & t2)
	// 4. episode for t2 (/srv/alpha)
	// 5. episode for t3 (/srv/beta)
	// 6. fact "Use deterministic sorting..." (/srv/beta)
	if len(st.Knowledge) != 6 {
		t.Fatalf("expected 6 deduplicated project-scoped memories, got %d: %+v", len(st.Knowledge), st.Knowledge)
	}

	var alphaFacts, betaFacts int
	for _, m := range st.Knowledge {
		if m.Kind == knowledgeKindFact && strings.Contains(strings.ToLower(m.Text), "deterministic sorting") {
			switch m.Project {
			case "/srv/alpha":
				alphaFacts++
			case "/srv/beta":
				betaFacts++
			}
		}
	}
	if alphaFacts != 1 || betaFacts != 1 {
		t.Fatalf("expected 1 fact per project, got alpha=%d beta=%d", alphaFacts, betaFacts)
	}
}

func TestCaptureEvidenceInsideStoreUpdateAndMemoryCoordination(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	// Seed a memory_publish-style record, then call captureEvidence directly
	// inside store.Update (verifying zero store reentry/deadlock).
	err = store.Update(func(st *State) error {
		st.Project = "/srv/alpha"
		st.Knowledge = append(st.Knowledge, Memory{
			ID:      newID(),
			Kind:    "convention",
			Project: "/srv/alpha",
			AgentID: "s1",
			TaskID:  "t1",
			Text:    "Published via memory_publish: checkpoint WAL before backup.",
			At:      400,
		})
		s1 := &Agent{ID: "s1", Name: "senior-db", Role: "senior", Status: "completed", Project: "/srv/alpha", TaskID: "t1"}
		t1 := &Task{
			ID:      "t1",
			Title:   "Optimize WAL checkpointing",
			Owner:   "s1",
			Project: "/srv/alpha",
			Status:  "completed",
			Board:   []Entry{{ID: "e1", Author: "s1", Kind: "test_result", Ref: "bench-wal@v1", Text: "p99 dropped 40%", At: 500}},
		}
		st.Agents[s1.ID] = s1
		st.Tasks[t1.ID] = t1

		report := strings.Join([]string{
			"Reduced checkpoint contention.",
			"FACT: Published via memory_publish: checkpoint WAL before backup.",
			"RECIPE: Run sqlite pragma wal_checkpoint(TRUNCATE) during maintenance windows.",
		}, "\n")
		captureEvidence(st, s1, t1, report)
		return nil
	})
	if err != nil {
		t.Fatalf("store.Update: %v", err)
	}

	// Verify persistence across View and lookupHistory coordination with both
	// memory_publish entries and captured episode/recipe records.
	var hist string
	err = store.View(func(st *State) error {
		// 1 pre-existing memory_publish convention (deduplicated) + 1 episode + 1 recipe = 3.
		if len(st.Knowledge) != 3 {
			t.Fatalf("expected 3 persisted memories, got %d: %+v", len(st.Knowledge), st.Knowledge)
		}
		hist = lookupHistory(st, "wal", "/srv/alpha", 10)
		return nil
	})
	if err != nil {
		t.Fatalf("store.View: %v", err)
	}
	for _, want := range []string{
		"memory:convention",
		"Published via memory_publish: checkpoint WAL before backup.",
		"memory:episode",
		"memory:recipe",
		"wal_checkpoint(TRUNCATE)",
		"evidence:test_result",
		"ref=bench-wal@v1",
	} {
		if !strings.Contains(hist, want) {
			t.Errorf("lookupHistory missing %q:\n%s", want, hist)
		}
	}
}

func TestLookupHistorySourcesScopingAndExcludesTranscripts(t *testing.T) {
	if got := lookupHistory(nil, "anything", "", 5); got != "" {
		t.Fatalf("expected empty result for nil state, got %q", got)
	}

	longHandoff := strings.Repeat("Routine verification step completed cleanly. ", 12) +
		"Root cause was stale migration lock in postgres_advisory_lock_42."

	st := &State{
		Project: "/srv/alpha",
		Agents: map[string]*Agent{
			"s1": {
				ID:      "s1",
				Role:    "senior",
				Project: "/srv/alpha",
				Updated: 300,
				History: []llm.Message{
					{Role: "assistant", Content: "TRANSCRIPT_ONLY_NEEDLE_XYZ"},
				},
				Transcript: []Line{
					{Kind: "tool", Text: "TRANSCRIPT_ONLY_NEEDLE_XYZ", At: 301},
				},
			},
			"s2": {
				ID:      "s2",
				Role:    "senior",
				Project: "/srv/beta",
				Updated: 400,
			},
		},
		Knowledge: []Memory{
			{ID: "k1", Kind: "fact", Project: "/srv/alpha", AgentID: "s1", TaskID: "t1", Text: "Alpha uses advisory locks for migrations", At: 200},
			{ID: "k2", Kind: "fact", Project: "/srv/beta", AgentID: "s2", TaskID: "t2", Text: "Beta uses advisory locks for billing", At: 250},
			{ID: "k3", Kind: "convention", Project: "", AgentID: "leader", Text: "Global convention: advisory locks must set timeouts", At: 150},
		},
		Tasks: map[string]*Task{
			"t1": {
				ID:      "t1",
				Title:   "Fix migration lock",
				Owner:   "s1",
				Project: "/srv/alpha",
				Status:  "completed",
				Report:  longHandoff, // Identical to Handoffs["s1"] -> must be deduplicated.
				Handoffs: map[string]string{
					"s1": longHandoff,
				},
				Board: []Entry{
					{ID: "b1", Author: "s1", Kind: "evidence", Ref: "migration-log@v1", Text: "Advisory lock released cleanly in tests", At: 280},
				},
			},
			"t2": {
				ID:      "t2",
				Title:   "Fix billing lock",
				Owner:   "s2",
				Project: "/srv/beta",
				Status:  "completed",
				Handoffs: map[string]string{
					"s2": "Fixed billing advisory lock timeout",
				},
				Board: []Entry{
					{ID: "b2", Author: "s2", Kind: "evidence", Ref: "billing-test@v1", Text: "Billing advisory lock test passed", At: 350},
				},
			},
		},
		Messages: []Envelope{
			// Duplicate of t1/s1 handoff -> should NOT appear twice.
			{ID: "m1", From: "s1", To: "leader", TaskID: "t1", Kind: "handoff", Text: "[Group Completion Handoff] " + longHandoff, At: 300},
			// Standalone handoff for evicted task t0 -> SHOULD appear.
			{ID: "m2", From: "s1", To: "leader", TaskID: "t0", Kind: "handoff", Text: "Legacy advisory lock cleanup completed", At: 120},
			// Non-handoff peer message -> must NOT be indexed as handoff.
			{ID: "m3", From: "s1", To: "s2", TaskID: "t1", Kind: "peer", Text: "PEER_CHATTER_ONLY_NEEDLE", At: 310},
		},
	}

	// 1. Transcript/history and peer chatter must NEVER be returned.
	if got := lookupHistory(st, "TRANSCRIPT_ONLY_NEEDLE_XYZ", "", 10); got != "" {
		t.Fatalf("lookupHistory leaked Agent.History/Transcript:\n%s", got)
	}
	if got := lookupHistory(st, "PEER_CHATTER_ONLY_NEEDLE", "", 10); got != "" {
		t.Fatalf("lookupHistory leaked non-handoff peer chatter:\n%s", got)
	}

	// 2. Project-scoped search includes /srv/alpha + global memories, excludes /srv/beta.
	alphaOut := lookupHistory(st, "advisory lock", "/srv/alpha", 10)
	if alphaOut == "" {
		t.Fatal("expected matches for /srv/alpha")
	}
	for _, want := range []string{
		"memory:fact",
		"Alpha uses advisory locks",
		"Global convention: advisory locks must set timeouts",
		"evidence:evidence",
		"ref=migration-log@v1",
		"Legacy advisory lock cleanup completed",
	} {
		if !strings.Contains(alphaOut, want) {
			t.Errorf("alphaOut missing %q:\n%s", want, alphaOut)
		}
	}
	for _, forbidden := range []string{"/srv/beta", "Beta uses advisory locks", "billing-test@v1", "Fixed billing advisory"} {
		if strings.Contains(alphaOut, forbidden) {
			t.Errorf("alphaOut leaked other project data %q:\n%s", forbidden, alphaOut)
		}
	}

	// 3. Long handoff excerpt centers around matching query token and deduplicates Report/Message.
	lockOut := lookupHistory(st, "postgres_advisory_lock_42", "/srv/alpha", 10)
	if !strings.Contains(lockOut, "postgres_advisory_lock_42") {
		t.Fatalf("expected excerpt to include matching token from end of long handoff:\n%s", lockOut)
	}
	if count := strings.Count(lockOut, "[handoff |"); count != 1 {
		t.Fatalf("expected exactly 1 deduplicated handoff entry, got %d:\n%s", count, lockOut)
	}

	// 4. Empty project searches ALL projects and respects limit.
	allOut := lookupHistory(st, "advisory", "", 10)
	if !strings.Contains(allOut, "/srv/alpha") || !strings.Contains(allOut, "/srv/beta") {
		t.Fatalf("expected cross-project results when project is empty:\n%s", allOut)
	}
	limited := lookupHistory(st, "advisory", "", 2)
	if !strings.HasPrefix(limited, "History Results (2):\n") {
		t.Fatalf("expected limit=2 results, got:\n%s", limited)
	}

	// 5. Empty query returns most recent items in scope.
	recent := lookupHistory(st, "", "/srv/beta", 5)
	if !strings.Contains(recent, "/srv/beta") || strings.Contains(recent, "/srv/alpha") {
		t.Fatalf("expected only /srv/beta (+global) for empty query, got:\n%s", recent)
	}
}

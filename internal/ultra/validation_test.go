package ultra

import (
	"strings"
	"testing"
)

func TestValidationIgnoresStandaloneArtifactAndNonValidationKinds(t *testing.T) {
	task := &Task{
		ID:     "t-compat",
		Status: "running",
		Board: []Entry{
			{ID: "e1", Kind: "artifact", Ref: "spec@v1", Text: "Design specification"},
			{ID: "e2", Kind: "artifact", Ref: "spec@v2", Text: "Updated specification"},
			{ID: "e3", Kind: "evidence", Ref: "logs@v1", Text: "Captured output"},
			{ID: "e4", Kind: "decision", Text: "Use bbolt"},
			{ID: "e5", Kind: "finding", Text: "Found race condition"},
			{ID: "e6", Kind: "test_result", Text: "go test passed"},
			{ID: "e7", Kind: "note", Text: "FYI"},
		},
	}

	if got := pendingValidations(task); len(got) != 0 {
		t.Fatalf("expected no pending validations for non-build entries, got %v", got)
	}
	if got := pendingValidations(nil); len(got) != 0 {
		t.Fatalf("expected nil pending validations for nil task, got %v", got)
	}

	for _, kind := range []string{"artifact", "evidence", "decision", "finding", "test_result", "note"} {
		ent := Entry{Kind: kind, Ref: "generic@v1", Text: "standalone entry"}
		if err := checkValidation(task, ent); err != nil {
			t.Fatalf("expected kind=%q to remain compatible, got err=%v", kind, err)
		}
	}

	// Validation pass/fail against a non-build kind=artifact ref must be rejected.
	err := checkValidation(task, Entry{
		Kind: "pass",
		Ref:  "spec@v2",
		Text: "config: linux/amd64; evidence: 10/10 passed",
	})
	if err == nil || !strings.Contains(err.Error(), "kind=build") {
		t.Fatalf("expected pass against kind=artifact ref to be rejected, got err=%v", err)
	}
}

func TestValidationBuildVersioningPassFailAndSuperseding(t *testing.T) {
	task := &Task{ID: "t-build", Status: "running"}

	// 1. Publish build A@v1 using existing collabVersionArtifactRef.
	refV1 := collabVersionArtifactRef(task.Board, "A")
	if refV1 != "A@v1" {
		t.Fatalf("expected A@v1 from collabVersionArtifactRef, got %q", refV1)
	}
	b1 := Entry{ID: "1", Kind: "build", Ref: refV1, Text: "Built service binary v1"}
	if err := checkValidation(task, b1); err != nil {
		t.Fatalf("checkValidation(b1) failed: %v", err)
	}
	task.Board = append(task.Board, b1)

	pending := pendingValidations(task)
	if len(pending) != 1 || !strings.Contains(pending[0], "A@v1") || !strings.Contains(pending[0], "untested") {
		t.Fatalf("expected pending untested A@v1, got %v", pending)
	}

	// Duplicate/non-increasing build ref A@v1 must be rejected.
	if err := checkValidation(task, Entry{Kind: "build", Ref: "A@v1", Text: "duplicate"}); err == nil {
		t.Fatal("expected duplicate build ref A@v1 to be rejected")
	}

	// 2. Publish fail on A@v1 -> still pending (failed validation).
	f1 := Entry{
		ID:   "2",
		Kind: "fail",
		Ref:  "A@v1",
		Text: "config: GOOS=linux go1.27; evidence: FAIL TestHandler expected 200 got 500",
	}
	if err := checkValidation(task, f1); err != nil {
		t.Fatalf("checkValidation(fail A@v1) failed: %v", err)
	}
	task.Board = append(task.Board, f1)

	pending = pendingValidations(task)
	if len(pending) != 1 || !strings.Contains(pending[0], "A@v1") || !strings.Contains(pending[0], "failed") {
		t.Fatalf("expected pending failed A@v1, got %v", pending)
	}

	// 3. Re-validate and pass A@v1 -> clears pending validations.
	p1 := Entry{
		ID:   "3",
		Kind: "pass",
		Ref:  "A@v1",
		Text: "Config: GOOS=linux go1.27\nEvidence: PASS ok euler/internal/ultra 0.12s",
	}
	if err := checkValidation(task, p1); err != nil {
		t.Fatalf("checkValidation(pass A@v1) failed: %v", err)
	}
	task.Board = append(task.Board, p1)

	if pending := pendingValidations(task); len(pending) != 0 {
		t.Fatalf("expected no pending validations after pass A@v1, got %v", pending)
	}

	// 4. Publish A@v2 -> previous A@v1 pass no longer counts!
	refV2 := collabVersionArtifactRef(task.Board, "A")
	if refV2 != "A@v2" {
		t.Fatalf("expected A@v2 from collabVersionArtifactRef, got %q", refV2)
	}
	b2 := Entry{ID: "4", Kind: "build", Ref: refV2, Text: "Rebuilt service binary v2"}
	if err := checkValidation(task, b2); err != nil {
		t.Fatalf("checkValidation(b2) failed: %v", err)
	}
	task.Board = append(task.Board, b2)

	pending = pendingValidations(task)
	if len(pending) != 1 || !strings.Contains(pending[0], "A@v2") {
		t.Fatalf("expected A@v2 pending after rebuild, got %v", pending)
	}

	// Stale pass targeting A@v1 after A@v2 must be rejected by checkValidation.
	err := checkValidation(task, Entry{
		Kind: "pass",
		Ref:  "A@v1",
		Text: "config: linux; evidence: old pass",
	})
	if err == nil || !strings.Contains(err.Error(), "superseded") || !strings.Contains(err.Error(), "A@v2") {
		t.Fatalf("expected superseded error referencing A@v2, got err=%v", err)
	}

	// Even if a stale A@v1 pass were present on the board after A@v2, it does not satisfy A@v2.
	taskWithStale := *task
	taskWithStale.Board = append(append([]Entry(nil), task.Board...), Entry{
		ID:   "stale",
		Kind: "pass",
		Ref:  "A@v1",
		Text: "config: linux; evidence: stale",
	})
	if got := pendingValidations(&taskWithStale); len(got) != 1 || !strings.Contains(got[0], "A@v2") {
		t.Fatalf("expected stale A@v1 pass not to satisfy A@v2, got %v", got)
	}

	// Passing A@v2 clears pending validations.
	p2 := Entry{
		ID:   "5",
		Kind: "pass",
		Ref:  "A@v2",
		Text: "config=linux/amd64 -race, evidence=go test ./... PASS (24/24)",
	}
	if err := checkValidation(task, p2); err != nil {
		t.Fatalf("checkValidation(pass A@v2) failed: %v", err)
	}
	task.Board = append(task.Board, p2)

	if pending := pendingValidations(task); len(pending) != 0 {
		t.Fatalf("expected no pending validations after pass A@v2, got %v", pending)
	}

	// A subsequent fail on A@v2 invalidates the earlier pass on A@v2.
	f2 := Entry{
		ID:   "6",
		Kind: "fail",
		Ref:  "A@v2",
		Text: "config: linux/arm64; evidence: SIGSEGV in integration test",
	}
	if err := checkValidation(task, f2); err != nil {
		t.Fatalf("checkValidation(fail A@v2) failed: %v", err)
	}
	task.Board = append(task.Board, f2)
	if pending := pendingValidations(task); len(pending) != 1 || !strings.Contains(pending[0], "failed") {
		t.Fatalf("expected A@v2 pending again after subsequent fail, got %v", pending)
	}
}

func TestValidationCheckEntryConstraints(t *testing.T) {
	task := &Task{
		ID:     "t-check",
		Status: "running",
		Board: []Entry{
			{ID: "b1", Kind: "build", Ref: "build@v1", Text: "Compiled binary"},
		},
	}

	// Build entry validation errors.
	buildCases := []struct {
		name  string
		entry Entry
	}{
		{"empty text", Entry{Kind: "build", Ref: "cli@v1", Text: "   "}},
		{"empty ref", Entry{Kind: "build", Ref: "", Text: "built"}},
		{"unversioned ref", Entry{Kind: "build", Ref: "cli", Text: "built"}},
		{"duplicate version", Entry{Kind: "build", Ref: "build@v1", Text: "rebuilt"}},
	}
	for _, tc := range buildCases {
		if err := checkValidation(task, tc.entry); err == nil {
			t.Errorf("build case %q: expected error, got nil", tc.name)
		}
	}

	// Pass/fail ref and text validation errors.
	badEvents := []struct {
		name    string
		task    *Task
		entry   Entry
		wantSub string
	}{
		{
			name:    "nil task",
			task:    nil,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "config: linux; evidence: ok"},
			wantSub: "active task",
		},
		{
			name:    "empty ref",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "", Text: "config: linux; evidence: ok"},
			wantSub: "exact versioned build ref",
		},
		{
			name:    "unversioned ref",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build", Text: "config: linux; evidence: ok"},
			wantSub: "exact versioned build ref",
		},
		{
			name:    "auto-bumped non-existent version",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: collabVersionArtifactRef(task.Board, "build"), Text: "config: linux; evidence: ok"},
			wantSub: "build@v1",
		},
		{
			name:    "case mismatch on ref",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "Build@v1", Text: "config: linux; evidence: ok"},
			wantSub: "build@v1",
		},
		{
			name:    "unknown build base",
			task:    task,
			entry:   Entry{Kind: "fail", Ref: "other@v1", Text: "config: linux; evidence: boom"},
			wantSub: "kind=build",
		},
		{
			name:    "empty text",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: " "},
			wantSub: "config and evidence",
		},
		{
			name:    "missing both labels",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "all tests passed"},
			wantSub: "config and evidence",
		},
		{
			name:    "missing evidence",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "config: linux/amd64"},
			wantSub: "evidence",
		},
		{
			name:    "missing config",
			task:    task,
			entry:   Entry{Kind: "fail", Ref: "build@v1", Text: "evidence: exit status 1"},
			wantSub: "config",
		},
		{
			name:    "empty config before semicolon evidence",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "config: ;evidence: ok"},
			wantSub: "config",
		},
		{
			name:    "empty config before space semicolon evidence",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "config: ; evidence: ok"},
			wantSub: "config",
		},
		{
			name:    "empty evidence",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "config: linux; evidence:   "},
			wantSub: "evidence",
		},
		{
			name:    "word boundary prevents reconfig match",
			task:    task,
			entry:   Entry{Kind: "pass", Ref: "build@v1", Text: "reconfig: done; evidence: ok"},
			wantSub: "config",
		},
		{
			name:    "empty blocker text rejected",
			task:    task,
			entry:   Entry{Kind: "blocker", Ref: "build@v1", Text: "   "},
			wantSub: "blocker",
		},
	}
	for _, tc := range badEvents {
		err := checkValidation(tc.task, tc.entry)
		if err == nil {
			t.Errorf("case %q: expected error containing %q, got nil", tc.name, tc.wantSub)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("case %q: expected error containing %q, got %q", tc.name, tc.wantSub, err.Error())
		}
	}

	// Valid text formatting variations for config and evidence.
	goodTexts := []string{
		"config: linux/amd64; evidence: 12/12 passed",
		"Config: Go 1.27\nEvidence: PASS ok pkg 0.1s",
		"evidence: exit 0; config: debug flags=-race",
		"- **Config:** ubuntu-24.04\n- **Evidence:** TestSuite green",
		"Configuration=prod, Evidence=curl /healthz -> 200 OK",
		"Config - release build | Evidence - smoke test passed",
	}
	for _, txt := range goodTexts {
		if err := checkValidation(task, Entry{Kind: "pass", Ref: "build@v1", Text: txt}); err != nil {
			t.Errorf("expected valid text %q to pass, got err=%v", txt, err)
		}
	}
}

func TestValidationBlockedReportsPreventEndlessLoopWithoutFakeSuccess(t *testing.T) {
	// 1. After A@v1 pass and A@v2 rebuild, recording a blocker lets Senior report
	//    blocked without an endless loop, and does NOT mark A@v2 as passed.
	task := &Task{
		ID:     "t-blocked",
		Status: "running",
		Board: []Entry{
			{ID: "1", Kind: "build", Ref: "A@v1", Text: "built v1"},
			{ID: "2", Kind: "pass", Ref: "A@v1", Text: "config: cpu; evidence: passed"},
			{ID: "3", Kind: "build", Ref: "A@v2", Text: "built v2"},
		},
	}
	if got := pendingValidations(task); len(got) != 1 || !strings.Contains(got[0], "A@v2") {
		t.Fatalf("expected A@v2 pending before blocker, got %v", got)
	}

	blocker := Entry{ID: "4", Kind: "blocker", Ref: "A@v2", Text: "GPU test runner offline"}
	if err := checkValidation(task, blocker); err != nil {
		t.Fatalf("expected blocker to be accepted, got %v", err)
	}
	task.Board = append(task.Board, blocker)

	if got := pendingValidations(task); len(got) != 0 {
		t.Fatalf("expected no pending validations when A@v2 is blocked, got %v", got)
	}
	states := collectBuildValidationStates(task.Board)
	if states["a"].outcome != "blocked" {
		t.Fatalf("expected A@v2 outcome to be blocked (not pass), got %q", states["a"].outcome)
	}

	// 2. A newer build A@v3 published AFTER the blocker requires fresh validation.
	refV3 := collabVersionArtifactRef(task.Board, "A")
	task.Board = append(task.Board, Entry{ID: "5", Kind: "build", Ref: refV3, Text: "built v3"})
	if got := pendingValidations(task); len(got) != 1 || !strings.Contains(got[0], "A@v3") {
		t.Fatalf("expected A@v3 pending after new build post-blocker, got %v", got)
	}

	// 3. A stale blocker pinned to A@v2 does NOT silence A@v3.
	task.Board = append(task.Board, Entry{ID: "6", Kind: "blocker", Ref: "A@v2", Text: "stale blocker"})
	if got := pendingValidations(task); len(got) != 1 || !strings.Contains(got[0], "A@v3") {
		t.Fatalf("expected stale A@v2 blocker not to clear A@v3, got %v", got)
	}

	// 4. A task-wide blocker (empty Ref) after A@v3 lets Senior report blocked.
	task.Board = append(task.Board, Entry{ID: "7", Kind: "blocker", Ref: "", Text: "CI credentials expired"})
	if got := pendingValidations(task); len(got) != 0 {
		t.Fatalf("expected task-wide blocker after A@v3 to allow blocked report, got %v", got)
	}

	// 5. Blocked after fail also breaks endless loop.
	failBlocked := &Task{
		ID:     "t-fail-blocked",
		Status: "running",
		Board: []Entry{
			{ID: "1", Kind: "build", Ref: "svc@v1", Text: "built svc"},
			{ID: "2", Kind: "fail", Ref: "svc@v1", Text: "config: staging; evidence: 503 upstream"},
			{ID: "3", Kind: "blocker", Ref: "svc@v1", Text: "upstream staging dependency down"},
		},
	}
	if got := pendingValidations(failBlocked); len(got) != 0 {
		t.Fatalf("expected blocker after fail to allow blocked report, got %v", got)
	}

	// 6. Blocker on A@v1 does NOT clear independent untested build B@v1.
	multi := &Task{
		ID:     "t-multi",
		Status: "running",
		Board: []Entry{
			{ID: "1", Kind: "build", Ref: "A@v1", Text: "built A"},
			{ID: "2", Kind: "build", Ref: "B@v1", Text: "built B"},
			{ID: "3", Kind: "blocker", Ref: "A@v1", Text: "A test env unavailable"},
		},
	}
	got := pendingValidations(multi)
	if len(got) != 1 || !strings.Contains(got[0], "B@v1") {
		t.Fatalf("expected only B@v1 pending when only A@v1 is blocked, got %v", got)
	}

	// 7. Blocker created via collabVersionArtifactRef on bare "B" (auto-bumped to B@v2)
	//    still covers latest build B@v1.
	bumpedBlockerRef := collabVersionArtifactRef(multi.Board, "B")
	multi.Board = append(multi.Board, Entry{ID: "4", Kind: "blocker", Ref: bumpedBlockerRef, Text: "B blocked too"})
	if got := pendingValidations(multi); len(got) != 0 {
		t.Fatalf("expected auto-bumped blocker ref %q to cover B@v1, got %v", bumpedBlockerRef, got)
	}

	// 8. Explicit task.Status=blocked or cancelled returns empty pendingValidations.
	for _, st := range []string{"blocked", "cancelled"} {
		tStatus := &Task{
			ID:     "t-" + st,
			Status: st,
			Board:  []Entry{{ID: "1", Kind: "build", Ref: "X@v1", Text: "built X"}},
		}
		if got := pendingValidations(tStatus); len(got) != 0 {
			t.Fatalf("expected empty pending validations for task status=%q, got %v", st, got)
		}
	}
}

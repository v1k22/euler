package bgjob

import (
	"strings"
	"testing"
	"time"
)

func TestManagerStartCompleteAndDrainBatch(t *testing.T) {
	mgr := NewManager(t.TempDir())
	defer mgr.Close()

	job1, err := mgr.Start("sleep 0.05 && echo bg-one")
	if err != nil {
		t.Fatalf("Start job1: %v", err)
	}
	if job1.ID != "bg-1" || job1.Status != StatusRunning || job1.PID <= 0 {
		t.Fatalf("unexpected job1: %+v", job1)
	}

	job2, err := mgr.Start("echo bg-two && exit 3")
	if err != nil {
		t.Fatalf("Start job2: %v", err)
	}
	if job2.ID != "bg-2" {
		t.Fatalf("job2.ID = %q, want bg-2", job2.ID)
	}

	// Wait for both completion signals.
	deadline := time.After(5 * time.Second)
	for received := 0; received < 2; {
		select {
		case <-mgr.CompletedCh():
			received++
		case <-deadline:
			t.Fatalf("timed out waiting for background jobs (got %d/2)", received)
		}
	}

	if mgr.HasRunning() {
		t.Fatal("expected no running jobs after both completed")
	}

	done := mgr.DrainUnnotifiedFinished()
	if len(done) != 2 {
		t.Fatalf("expected 2 unnotified finished jobs, got %d", len(done))
	}

	byID := make(map[string]Job, len(done))
	for _, j := range done {
		byID[j.ID] = j
	}
	if j := byID["bg-1"]; j.ExitCode != 0 || strings.TrimSpace(j.Output) != "bg-one" || j.Status != StatusCompleted {
		t.Fatalf("unexpected bg-1 result: %+v", j)
	}
	if j := byID["bg-2"]; j.ExitCode != 3 || strings.TrimSpace(j.Output) != "bg-two" || j.Status != StatusFailed {
		t.Fatalf("unexpected bg-2 result: %+v", j)
	}

	// Second drain should return empty (no duplicate notifications).
	if again := mgr.DrainUnnotifiedFinished(); len(again) != 0 {
		t.Fatalf("expected 0 unnotified jobs on second drain, got %d", len(again))
	}
}

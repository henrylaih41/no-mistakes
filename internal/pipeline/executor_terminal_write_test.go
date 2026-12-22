package pipeline

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
	_ "modernc.org/sqlite"
)

func TestExecutor_TerminalizesRunWhenInitialStatusWriteFails(t *testing.T) {
	database, p, run, repo := setupTest(t)
	installRunStatusFailureTrigger(t, p.DB(), string(types.RunRunning))
	events := &eventCollector{}
	exec := NewExecutor(database, p, nil, nil, []Step{newPassStep(types.StepReview)}, events.handler)

	err := exec.Execute(context.Background(), run, repo, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "update run status") {
		t.Fatalf("Execute() error = %v", err)
	}
	assertDurableFailedRunAndEvent(t, database, run.ID, events)
}

func TestExecutor_TerminalizesRunWhenFinalCompletedWriteFails(t *testing.T) {
	database, p, run, repo := setupTest(t)
	installRunStatusFailureTrigger(t, p.DB(), string(types.RunCompleted))
	events := &eventCollector{}
	exec := NewExecutor(database, p, nil, nil, []Step{newPassStep(types.StepReview)}, events.handler)

	err := exec.Execute(context.Background(), run, repo, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "update run status") {
		t.Fatalf("Execute() error = %v", err)
	}
	assertDurableFailedRunAndEvent(t, database, run.ID, events)
}

func TestExecutor_FailsReviewAndRunWhenReviewBaseWriteFails(t *testing.T) {
	database, p, run, repo := setupTest(t)
	installWriteFailureTrigger(t, p.DB(), "BEFORE INSERT ON step_rounds")
	events := &eventCollector{}
	review := &mockStep{name: types.StepReview, outcome: &StepOutcome{
		ReviewApprovedHeadSHA: run.HeadSHA,
		ReviewBase:            db.ReviewBase{Branch: "integration", SHA: run.BaseSHA},
	}}
	exec := NewExecutor(database, p, nil, nil, []Step{review}, events.handler)
	if err := exec.Execute(context.Background(), run, repo, t.TempDir()); err == nil || !strings.Contains(err.Error(), "record review base") {
		t.Fatalf("Execute() error = %v, want review base write failure", err)
	}
	assertDurableFailedRunAndEvent(t, database, run.ID, events)
	steps, err := database.GetStepsByRun(run.ID)
	if err != nil || len(steps) != 1 {
		t.Fatalf("review step = %+v, %v", steps, err)
	}
	s := steps[0]
	if s.Status != types.StepStatusFailed || s.Error == nil || !strings.Contains(*s.Error, "record review base") || s.DurationMS == nil {
		t.Fatalf("review did not record its failure: %+v", s)
	}
	event := events.find(ipc.EventStepCompleted, types.StepReview)
	if event == nil || event.Status == nil || *event.Status != string(s.Status) || event.Error == nil || *event.Error != *s.Error || event.DurationMS == nil || *event.DurationMS != *s.DurationMS {
		t.Fatalf("completion event does not match failed review: %+v", event)
	}
}

func installRunStatusFailureTrigger(t *testing.T, path, status string) {
	t.Helper()
	installWriteFailureTrigger(t, path, "BEFORE UPDATE OF status ON runs WHEN NEW.status = '"+status+"'")
}

func installWriteFailureTrigger(t *testing.T, path, condition string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, err = raw.Exec(`CREATE TRIGGER reject_test_write ` + condition + `
		BEGIN
			SELECT RAISE(FAIL, 'injected write failure');
		END`)
	if err != nil {
		t.Fatal(err)
	}
}

func assertDurableFailedRunAndEvent(t *testing.T, database *db.DB, runID string, events *eventCollector) {
	t.Helper()
	got, err := database.GetRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != types.RunFailed {
		t.Fatalf("durable run status = %s, want failed", got.Status)
	}
	completed := events.findRunEvent(ipc.EventRunCompleted)
	if completed == nil || completed.Status == nil || *completed.Status != string(types.RunFailed) {
		t.Fatalf("terminal event = %+v, want failed run_completed", completed)
	}
}

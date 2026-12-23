package pipeline

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func execParkedRunSQL(t *testing.T, p *paths.Paths, query string, args ...any) {
	t.Helper()
	control, err := sql.Open("sqlite", p.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if _, err := control.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestExecutor_RequestedSkipsSurviveReviewRecovery(t *testing.T) {
	for _, tc := range []struct {
		name string
		skip []types.StepName
	}{
		{"delivery", []types.StepName{types.StepPush, types.StepPR, types.StepCI}},
		{"selective", []types.StepName{types.StepTest, types.StepPR}},
		{"none", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, p, run, repo := setupTest(t)
			workDir := t.TempDir()
			review := newApprovalStep(types.StepReview, reviewCarryTwoFindings)
			review.outcome.ReviewApprovedHeadSHA = run.HeadSHA
			steps := []Step{
				review, newPassStep(types.CustomGateStepName(types.StepReview, "policy")),
				newPassStep(types.StepTest), newPassStep(types.StepPush), newPassStep(types.StepPR), newPassStep(types.StepCI),
			}
			live := NewExecutor(database, p, nil, nil, steps, nil)
			live.SetSkippedSteps(tc.skip)
			events := collectEvents(live)
			done, _ := startExecutor(t, live, run, repo, workDir)
			waitForStepEvent(t, events, ipc.EventStepCompleted, types.StepReview)

			// Fork the same parked run. Cancelling the first executor would
			// change its gate and run status, unlike a process crash.
			snapshot := paths.WithRoot(t.TempDir())
			execParkedRunSQL(t, p, "VACUUM INTO ?", snapshot.DB())
			approve := func(exec *Executor, done <-chan error, events *eventCollector) {
				t.Helper()
				before, err := exec.db.GetStepsByRun(run.ID)
				if err != nil || len(before) != len(steps) {
					t.Fatalf("parked steps = %v, error = %v", before, err)
				}
				for _, sr := range before[1:] {
					if sr.Status != types.StepStatusPending {
						t.Fatalf("%s already %s before Review approval", sr.StepName, sr.Status)
					}
				}
				if err := exec.Respond(types.StepReview, types.ActionApprove, nil); err != nil {
					t.Fatal(err)
				}
				waitExecutorDone(t, done)
				finished, err := exec.db.GetRun(run.ID)
				if err != nil || finished.Status != types.RunCompleted || finished.ReviewApprovedHeadSHA == nil || *finished.ReviewApprovedHeadSHA != run.HeadSHA {
					t.Fatalf("expected completion with the original reviewed head, got %+v, error = %v", finished, err)
				}
				for index, sr := range before[1:] {
					status := types.StepStatusCompleted
					if slices.Contains(tc.skip, sr.StepName) {
						status = types.StepStatusSkipped
						if calls := steps[index+1].(*mockStep).callCount(); calls != 0 {
							t.Fatalf("skipped %s ran %d times", sr.StepName, calls)
						}
					}
					after, err := exec.db.GetStepResult(sr.ID)
					if err != nil || after.Status != status || after.SkipReason != nil {
						t.Fatalf("%s result = %+v, error = %v, want %s", sr.StepName, after, err, status)
					}
					if (after.StartedAt == nil) != (status == types.StepStatusSkipped) {
						t.Fatalf("unexpected start time for %s with status %s", sr.StepName, status)
					}
					event := events.find(ipc.EventStepCompleted, sr.StepName)
					if event == nil || event.Status == nil || *event.Status != string(status) {
						t.Fatalf("%s event = %+v, want %s", sr.StepName, event, status)
					}
				}
			}
			approve(live, done, events)

			reopened, err := db.Open(snapshot.DB())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			parked, err := reopened.GetRun(run.ID)
			if err != nil || parked == nil {
				t.Fatalf("reopen parked run = %+v, error = %v", parked, err)
			}
			fresh := NewExecutor(reopened, snapshot, nil, nil, steps, nil)
			recoveredEvents := collectEvents(fresh)
			resumed, _ := startExecutorCall(t, func(ctx context.Context) error {
				return fresh.Resume(ctx, parked, repo, workDir)
			})
			waitForStepEvent(t, recoveredEvents, ipc.EventStepCompleted, types.StepReview)
			approve(fresh, resumed, recoveredEvents)
			if review.callCount() != 1 {
				t.Fatalf("Review ran %d times, want one original pass", review.callCount())
			}
		})
	}
}

func TestExecutor_InvalidSkipRequestRefusesRecovery(t *testing.T) {
	gate := types.CustomGateStepName(types.StepReview, "policy")
	for _, tc := range []struct {
		name string
		step types.StepName
		flag any
	}{
		{"missing decision", types.StepPush, nil},
		{"unknown integer", types.StepPush, 2},
		{"text boolean", types.StepPush, "false"},
		{"custom gate", gate, 1},
		{"parked review", types.StepReview, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, p, run, _ := setupTest(t)
			_, parked := seedRecoveredReviewGate(t, database, run, reviewCarryTwoFindings, types.StepStatusAwaitingApproval, "")
			steps := []Step{newPassStep(types.StepReview), newPassStep(gate), newPassStep(types.StepPush)}
			for _, step := range steps[1:] {
				if _, err := database.InsertStepResultWithSkip(run.ID, step.Name(), step.Name() == types.StepPush); err != nil {
					t.Fatal(err)
				}
			}
			if err := ValidateRecoveredRun(database, parked, steps); err != nil {
				t.Fatal(err)
			}
			execParkedRunSQL(t, p, "UPDATE step_results SET skip_requested = ? WHERE run_id = ? AND step_name = ?", tc.flag, run.ID, tc.step)
			if err := ValidateRecoveredRun(database, parked, steps); err == nil || !strings.Contains(err.Error(), "skip request") {
				t.Fatalf("expected invalid skip request to prevent recovery, got %v", err)
			}
		})
	}
}

func TestExecutor_FailedSkipWriteStopsBeforeReview(t *testing.T) {
	database, p, run, repo := setupTest(t)
	installWriteFailureTrigger(t, p.DB(), "BEFORE INSERT ON step_results WHEN NEW.skip_requested = 1")
	review := newPassStep(types.StepReview)
	exec := NewExecutor(database, p, nil, nil, []Step{review, newPassStep(types.StepPush)}, nil)
	exec.SetSkippedSteps([]types.StepName{types.StepPush})
	events := collectEvents(exec)
	if err := exec.Execute(t.Context(), run, repo, t.TempDir()); err == nil || review.callCount() != 0 {
		t.Fatalf("failed skip request write did not stop execution before Review, got %v", err)
	}
	assertDurableFailedRunAndEvent(t, database, run.ID, events)
}

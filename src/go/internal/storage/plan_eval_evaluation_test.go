package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPlanEval_EvaluationRound_RoundsIdempotencyAndTakeover(t *testing.T) {
	st := openPlanEvalStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	version := "v" + uuid.NewString()[:8]
	evaluator := "eval-" + uuid.NewString()[:8]
	other := evaluator + "-other"
	prefix := uuid.NewString()

	in := newPlanEvalTaskCreate(version, `[]`, 1)
	in.Task.Mode = PlanEvalTaskGenerateOnly
	task, _, err := st.CreatePlanEvalTask(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	execution := onlyExecution(t, st, task.ID)
	if _, err := st.ClaimPlanEvalExecution(ctx, execution.ID, version, "worker-1", "claim-1", now, time.Minute); err != nil {
		t.Fatal(err)
	}
	const content = `{"type":"master_plan"}`
	artifact := &PlanEvalArtifact{ID: uuid.NewString(), ArtifactType: "master_plan", Content: content, Sha256: "abc"}
	if _, _, err := st.SubmitPlanEvalGenerate(ctx, execution.ID, PlanEvalWorkerLease{AgentVersion: version, WorkerID: "worker-1", LeaseEpoch: 1}, "submit-1", "fingerprint-1", now,
		&PlanEvalGenerateOutcome{Artifact: artifact, SchemaResult: &PlanEvalCheckResult{ID: uuid.NewString(), CheckID: "schema", Status: PlanEvalCheckPass}}); err != nil {
		t.Fatal(err)
	}
	settled, _ := st.PlanEvalExecutionInput(ctx, execution.ID)
	if storedTask, _ := st.GetPlanEvalTask(ctx, task.ID); settled.EvaluateStatus != PlanEvalEvaluateNotEvaluated || storedTask.Status != PlanEvalTaskDone {
		t.Fatalf("generate-only execution=%s task=%s, want not_evaluated/done", settled.EvaluateStatus, storedTask.Status)
	}

	selected := PlanEvalEvaluationArtifact{
		ArtifactID: artifact.ID, ExecutionID: execution.ID, ScenarioID: "scenario", ArtifactType: "master_plan", Sha256: "abc",
		SchemaValid: true, CheckIDs: []string{"first", "second"},
	}
	rules := []PlanEvalFrozenRule{
		{ScenarioID: "scenario", CheckID: "first", Version: 1, ArtifactType: "master_plan", Source: "function run(){}"},
		{ScenarioID: "scenario", CheckID: "second", Version: 1, ArtifactType: "master_plan", Source: "function run(){}"},
	}
	create := func(key, fingerprint string) *PlanEvalEvaluationRunCreate {
		return &PlanEvalEvaluationRunCreate{
			Run:           &PlanEvalEvaluationRun{ID: uuid.NewString(), TaskID: task.ID, Submitter: "admin-1", IdempotencyKey: key, ParamsFingerprint: fingerprint},
			Artifacts:     []PlanEvalEvaluationArtifact{selected},
			Rules:         rules,
			SchemaResults: []PlanEvalEvaluationResult{{ArtifactID: artifact.ID, CheckID: "schema", Status: PlanEvalCheckPass}},
		}
	}

	first, replayed, err := st.CreatePlanEvalEvaluationRun(ctx, create(prefix+"-1", "fp-1"))
	if err != nil || replayed || first.Round != 1 || first.Status != PlanEvalEvaluationQueued || first.LeaseUntil != nil || first.EvaluatorVersion != "" {
		t.Fatalf("first round: %+v replayed=%v (%v)", first, replayed, err)
	}
	if again, replayed, err := st.CreatePlanEvalEvaluationRun(ctx, create(prefix+"-1", "fp-1")); err != nil || !replayed || again.ID != first.ID {
		t.Fatalf("replay: %+v replayed=%v (%v)", again, replayed, err)
	}
	var conflict *PlanEvalEvaluationConflictError
	if _, _, err := st.CreatePlanEvalEvaluationRun(ctx, create(prefix+"-1", "fp-2")); !errors.As(err, &conflict) || conflict.ExistingRunID != first.ID {
		t.Fatalf("changed selection under the same key: %v", err)
	}
	second, replayed, err := st.CreatePlanEvalEvaluationRun(ctx, create(prefix+"-2", "fp-1"))
	if err != nil || replayed || second.Round != 2 {
		t.Fatalf("second round: %+v replayed=%v (%v)", second, replayed, err)
	}
	shared := make(chan string, 8)
	failures := make(chan error, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, _, err := st.CreatePlanEvalEvaluationRun(ctx, create(prefix+"-3", "fp-1"))
			if err != nil {
				failures <- err
				return
			}
			shared <- run.ID
		}()
	}
	wg.Wait()
	close(shared)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for id := range shared {
		ids[id] = true
	}
	if len(ids) != 1 {
		t.Fatalf("concurrent requests created %d rounds", len(ids))
	}
	var third *PlanEvalEvaluationRun
	for id := range ids {
		third, _ = st.GetPlanEvalEvaluationRun(ctx, id)
	}
	if runs, _ := st.ListPlanEvalEvaluationRuns(ctx, task.ID); len(runs) != 3 || runs[0].Round != 1 || runs[1].Round != 2 || runs[2].Round != 3 {
		t.Fatalf("rounds of the task: %+v", runs)
	}
	plain, _, err := st.CreatePlanEvalTask(ctx, newPlanEvalTaskCreate(version, `[]`, 1))
	if err != nil {
		t.Fatal(err)
	}
	later := create(uuid.NewString(), "fp-1")
	later.Run.TaskID = plain.ID
	if run, _, err := st.CreatePlanEvalEvaluationRun(ctx, later); err != nil || run.Round != 2 {
		t.Fatalf("first stored round of a default task: %+v (%v)", run, err)
	}
	missing := create(uuid.NewString(), "fp-1")
	missing.Run.TaskID = uuid.NewString()
	if _, _, err := st.CreatePlanEvalEvaluationRun(ctx, missing); err != ErrPlanEvalNotFound {
		t.Fatalf("unknown task: %v", err)
	}

	find := func(runID string, works []PlanEvalEvaluationRoundWork) *PlanEvalEvaluationRoundWork {
		for i := range works {
			if works[i].RunID == runID {
				return &works[i]
			}
		}
		return nil
	}
	claim := func(at time.Time, leaseFor time.Duration, by string) []PlanEvalEvaluationRoundWork {
		t.Helper()
		works, err := st.ClaimPlanEvalEvaluationRuns(ctx, at, leaseFor, by, 50)
		if err != nil {
			t.Fatal(err)
		}
		return works
	}

	work := find(first.ID, claim(now, time.Minute, evaluator))
	if work == nil || len(work.Units) != 1 || work.Units[0].Content != content || work.Units[0].ArtifactID != artifact.ID ||
		work.Units[0].AsOf != settled.AsOf || work.Units[0].RequestJSON != settled.RequestJSON || work.Units[0].SnapshotJSON != settled.SnapshotJSON ||
		len(work.Units[0].Rules) != 2 {
		t.Fatalf("claimed round: %+v", work)
	}
	if find(first.ID, claim(now.Add(time.Second), time.Minute, evaluator)) != nil {
		t.Fatal("a round under a valid lease was claimed twice")
	}
	verdict := func(check, reason string) PlanEvalEvaluationResult {
		return PlanEvalEvaluationResult{RunID: first.ID, ArtifactID: artifact.ID, CheckID: check, RuleVersion: 1, Status: PlanEvalCheckPass, Reason: reason}
	}
	if err := st.SavePlanEvalEvaluationResults(ctx, first.ID, work.LeaseUntil, []PlanEvalEvaluationResult{verdict("first", "ok")}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if row, _ := st.GetPlanEvalEvaluationRun(ctx, first.ID); row.Status != PlanEvalEvaluationRunning || row.EvaluatorVersion != evaluator {
		t.Fatalf("round with one check saved: %+v", row)
	}
	if err := st.SavePlanEvalEvaluationResults(ctx, first.ID, work.LeaseUntil.Add(time.Second), []PlanEvalEvaluationResult{verdict("second", "ok")}, now.Add(3*time.Second)); err != ErrPlanEvalStaleLease {
		t.Fatalf("a lease that is not the holder's saved a verdict: %v", err)
	}
	taken := find(first.ID, claim(now.Add(2*time.Minute), time.Minute, evaluator))
	if taken == nil || len(taken.Units) != 1 || len(taken.Units[0].Rules) != 1 || taken.Units[0].Rules[0].CheckID != "second" {
		t.Fatalf("takeover: %+v", taken)
	}
	if err := st.SavePlanEvalEvaluationResults(ctx, first.ID, work.LeaseUntil, []PlanEvalEvaluationResult{verdict("first", "must not overwrite")}, now.Add(2*time.Minute)); err != ErrPlanEvalStaleLease {
		t.Fatalf("the previous holder overwrote its verdict: %v", err)
	}
	if err := st.SavePlanEvalEvaluationResults(ctx, first.ID, taken.LeaseUntil, []PlanEvalEvaluationResult{verdict("second", "ok")}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if row, _ := st.GetPlanEvalEvaluationRun(ctx, first.ID); row.Status != PlanEvalEvaluationDone || row.LeaseUntil != nil || row.CompletedAt == nil {
		t.Fatalf("finished round: %+v", row)
	}
	results, _ := st.ListPlanEvalEvaluationResults(ctx, []string{first.ID})
	if len(results) != 3 {
		t.Fatalf("a check was recorded more than once: %+v", results)
	}
	for _, result := range results {
		if result.RunID != first.ID || result.Reason == "must not overwrite" {
			t.Fatalf("verdict of another round or an overwritten verdict: %+v", result)
		}
	}

	claim(now.Add(3*time.Minute), time.Millisecond, evaluator)
	if find(second.ID, claim(now.Add(4*time.Minute), time.Minute, other)) != nil || find(third.ID, claim(now.Add(4*time.Minute), time.Minute, other)) != nil {
		t.Fatal("another service version took over a pinned round")
	}
	for _, abandoned := range []*PlanEvalEvaluationRun{second, third} {
		if row, _ := st.GetPlanEvalEvaluationRun(ctx, abandoned.ID); row.Status != PlanEvalEvaluationFailed || row.ErrorCode != PlanEvalEvaluatorVersionUnavailable || row.LeaseUntil != nil || row.CompletedAt == nil {
			t.Fatalf("abandoned round: %+v", row)
		}
	}
	fourth, _, err := st.CreatePlanEvalEvaluationRun(ctx, create(uuid.NewString(), "fp-1"))
	if err != nil || fourth.Round != 4 {
		t.Fatalf("fourth round: %+v (%v)", fourth, err)
	}
	claim(now.Add(5*time.Minute), time.Millisecond, evaluator)
	if find(fourth.ID, claim(now.Add(6*time.Minute), time.Minute, "")) != nil {
		t.Fatal("a replica without a version took over a pinned round")
	}
	if row, _ := st.GetPlanEvalEvaluationRun(ctx, fourth.ID); row.Status != PlanEvalEvaluationRunning || row.EvaluatorVersion != evaluator {
		t.Fatalf("a replica without a version changed a pinned round: %+v", row)
	}
	if find(fourth.ID, claim(now.Add(6*time.Minute), time.Minute, evaluator)) == nil {
		t.Fatal("the round's own service version could not resume it")
	}

	rejected := PlanEvalEvaluationArtifact{ArtifactID: uuid.NewString(), ExecutionID: execution.ID, ScenarioID: "scenario", ArtifactType: "master_plan", Sha256: "def"}
	onlySchema := &PlanEvalEvaluationRunCreate{
		Run:           &PlanEvalEvaluationRun{ID: uuid.NewString(), TaskID: task.ID, Submitter: "admin-1", IdempotencyKey: uuid.NewString(), ParamsFingerprint: "fp-schema"},
		Artifacts:     []PlanEvalEvaluationArtifact{rejected},
		Rules:         rules,
		SchemaResults: []PlanEvalEvaluationResult{{ArtifactID: rejected.ArtifactID, CheckID: "schema", Status: PlanEvalCheckFail}},
	}
	schemaOnly, _, err := st.CreatePlanEvalEvaluationRun(ctx, onlySchema)
	if err != nil || schemaOnly.Round != 5 {
		t.Fatalf("schema-only round: %+v (%v)", schemaOnly, err)
	}
	if find(schemaOnly.ID, claim(now.Add(6*time.Minute), time.Minute, evaluator)) != nil {
		t.Fatal("a Schema-rejected artifact was handed to business rules")
	}
	if row, _ := st.GetPlanEvalEvaluationRun(ctx, schemaOnly.ID); row.Status != PlanEvalEvaluationDone {
		t.Fatalf("schema-only round: %+v", row)
	}

	latest, err := st.LatestPlanEvalEvaluationRuns(ctx, []string{task.ID, plain.ID, uuid.NewString()})
	if err != nil || len(latest) != 2 {
		t.Fatalf("latest round per task: %+v (%v)", latest, err)
	}
	newest := map[string]int{}
	for _, run := range latest {
		newest[run.TaskID] = run.Round
	}
	if newest[task.ID] != schemaOnly.Round || newest[plain.ID] != 2 {
		t.Fatalf("latest round per task: %v", newest)
	}
}

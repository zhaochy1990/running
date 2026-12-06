package onboardingsync

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestOnboardingPipelineMySQL_MigrationPreservesOptionalCheckpointAndOwner(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	h.service.managedCreation = false
	ctx := t.Context()
	legacy, err := h.service.CreateOrClaim(ctx, h.createBinding(t), "coros")
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{storage.OnboardingSyncStageRecentRaw, storage.OnboardingSyncStageRecentAnalysis, storage.OnboardingSyncStageExtendedRaw, storage.OnboardingSyncStageHistoricalRaw} {
		if stage != storage.OnboardingSyncStageRecentRaw {
			if _, err := h.store.AddOnboardingSyncStage(ctx, legacy.SessionID, stage, "fixture:"+stage, nil); err != nil {
				t.Fatal(err)
			}
		}
		cov, err := h.store.GetOnboardingSyncStageCoverage(ctx, legacy.SessionID, stage)
		if err != nil {
			t.Fatal(err)
		}
		cov.Status = storage.OnboardingSyncCoverageCompleted
		if err := h.store.UpdateOnboardingSyncStageCoverage(ctx, cov); err != nil {
			t.Fatal(err)
		}
	}
	aux := storage.OnboardingSyncStageAuxiliary
	if _, err := h.store.AddOnboardingSyncStage(ctx, legacy.SessionID, aux, "fixture:aux", []storage.OnboardingSyncWorkItemSpec{
		{Kind: raceDetectionStep, RangeFrom: historyFloorDay, RangeTo: legacy.AnchorDay},
		{Kind: routeShapesStep, RangeFrom: historyFloorDay, RangeTo: legacy.AnchorDay},
	}); err != nil {
		t.Fatal(err)
	}
	items, err := h.store.ListOnboardingSyncWorkItems(ctx, legacy.SessionID, aux)
	if err != nil {
		t.Fatal(err)
	}
	race, shapes := findItem(items, raceDetectionStep), findItem(items, routeShapesStep)
	checkpoint := `{"processed":["old-label"]}`
	if err := h.store.SaveOnboardingSyncWorkItemCheckpoint(ctx, shapes.ID, checkpoint); err != nil {
		t.Fatal(err)
	}
	failure := "vendor feed interrupted"
	if err := h.store.MarkOnboardingSyncWorkItem(ctx, shapes.ID, storage.OnboardingSyncItemFailed, "", &failure); err != nil {
		t.Fatal(err)
	}
	raceCredential := "stride:v1:range:race_detection:" + historyFloorDay + ".." + legacy.AnchorDay + ":obs=" + historyFloorDay + ".." + legacy.AnchorDay + ":n=1"
	if err := h.store.MarkOnboardingSyncWorkItem(ctx, race.ID, storage.OnboardingSyncItemDone, raceCredential, nil); err != nil {
		t.Fatal(err)
	}

	active, err := h.store.ListOnboardingSyncDispatches(ctx, legacy.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var firstID, auxID string
	now := time.Now().UTC()
	for _, d := range active {
		if d.Stage == storage.OnboardingSyncStageRecentRaw {
			firstID = *d.JobID
			j, err := h.store.Jobs().Get(ctx, firstID)
			if err != nil {
				t.Fatal(err)
			}
			j.Status = job.StatusDone
			if err := h.store.Jobs().Update(ctx, j); err != nil {
				t.Fatal(err)
			}
		}
		if d.Stage == aux {
			auxID = uuid.NewString()
			if err := h.store.Jobs().Create(ctx, &job.Job{ID: auxID, UserID: legacy.UserID, Type: catalog.JobTypeOnboardingRecentSync, Status: job.StatusFailed, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.store.MarkOnboardingSyncDispatchDispatched(ctx, d, auxID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.store.SetOnboardingSyncSessionState(ctx, legacy.SessionID, storage.OnboardingSyncStateCompletedWithGaps, nil); err != nil {
		t.Fatal(err)
	}

	lease, err := h.store.AcquireWatchExecLease(ctx, legacy.UserID, firstID, storage.DefaultWatchExecLeaseTTL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := MigrateLegacySession(ctx, h.store, legacy.SessionID, true); err == nil {
		t.Fatal("migration accepted a lingering legacy write lease")
	}
	if err := h.store.ReleaseWatchExecLease(ctx, legacy.UserID, firstID, lease); err != nil {
		t.Fatal(err)
	}

	candidate := &job.Job{ID: uuid.NewString(), UserID: legacy.UserID, Type: catalog.JobTypeHistoricalCalibrationRecompute, Status: job.StatusQueued, IdempotencyKey: "onbhist:" + legacy.SessionID + ":fixture", CreatedAt: now, UpdatedAt: now}
	if reserved, err := h.store.ReserveLegacyOnboardingHistoricalJob(ctx, legacy.SessionID, candidate); err != nil || !reserved {
		t.Fatalf("reserve before migration: %v %v", reserved, err)
	}
	if _, err := MigrateLegacySession(ctx, h.store, legacy.SessionID, true); err == nil {
		t.Fatal("migration accepted an existing queued legacy job")
	}
	candidate.Status = job.StatusDone
	if err := h.store.Jobs().Update(ctx, candidate); err != nil {
		t.Fatal(err)
	}

	result, err := MigrateLegacySession(ctx, h.store, legacy.SessionID, true)
	if err != nil || result.Backfill == nil || !result.Applied {
		t.Fatalf("migration: %+v %v", result, err)
	}
	initial := result.Initial.Steps[0]
	if initial.LegacyJobID != firstID || initial.JobID != "" {
		t.Fatalf("initial step links: %+v", initial)
	}
	steps := map[string]job.PipelineStep{}
	for _, step := range result.Backfill.Steps {
		steps[step.Name] = step
	}
	for _, kind := range []string{raceDetectionStep, routeShapesStep} {
		if step := steps[kind]; step.JobID != "" || step.LegacyJobID != auxID {
			t.Fatalf("auxiliary step links: %+v", step)
		}
	}
	for _, kind := range []string{calibrationStep, metricsStep} {
		if step := steps[kind]; step.Outcome != "skipped" || step.Reason != "legacy_recompute_not_recorded" {
			t.Fatalf("unrecorded historical step: %+v", step)
		}
	}
	if steps[calibrationStep].LegacyJobID != candidate.ID {
		t.Fatalf("calibration pointer %+v", steps[calibrationStep])
	}

	cloned, err := h.store.ListOnboardingSyncWorkItems(ctx, legacy.SessionID, routeShapesStep)
	if err != nil || len(cloned) != 1 || cloned[0].Checkpoint == nil || *cloned[0].Checkpoint != checkpoint || cloned[0].Status != storage.OnboardingSyncItemFailed {
		t.Fatalf("cloned route checkpoint: %+v, %v", cloned, err)
	}
	raceArchive, err := h.store.ListOnboardingSyncWorkItems(ctx, legacy.SessionID, raceDetectionStep)
	if err != nil || len(raceArchive) != 1 || raceArchive[0].FetchCredential == nil || *raceArchive[0].FetchCredential != raceCredential {
		t.Fatalf("archived race credential: %+v %v", raceArchive, err)
	}

	candidate.ID, candidate.IdempotencyKey, candidate.Status = uuid.NewString(), candidate.IdempotencyKey+":late", job.StatusQueued
	if reserved, err := h.store.ReserveLegacyOnboardingHistoricalJob(ctx, legacy.SessionID, candidate); err != nil || reserved {
		t.Fatalf("reserve after migration: %v %v", reserved, err)
	}

	if _, err := h.service.Retry(ctx, legacy.UserID); err != nil {
		t.Fatal(err)
	}
	replayed := h.child(t, legacy.SessionID)
	for _, step := range replayed.Steps {
		if step.Name == routeShapesStep {
			if step.JobID == "" || step.LegacyJobID != auxID || step.RetryGeneration != 1 {
				t.Fatalf("replayed route step %+v", step)
			}
		} else if step.JobID != "" {
			t.Fatalf("settled step was requeued: %+v", step)
		}
	}
}

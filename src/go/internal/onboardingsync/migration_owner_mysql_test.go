package onboardingsync

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestOnboardingPipelineMySQL_ArchivedLegacyOwnerRejectsStaleSweepWrites(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	h.service.managedCreation = false
	ctx := t.Context()
	legacy, err := h.service.CreateOrClaim(ctx, h.createBinding(t), "coros")
	if err != nil {
		t.Fatal(err)
	}
	dispatches, err := h.store.ListOnboardingSyncDispatches(ctx, legacy.SessionID)
	if err != nil || len(dispatches) != 1 || dispatches[0].JobID == nil {
		t.Fatalf("initial dispatch: %+v, %v", dispatches, err)
	}
	dispatch := dispatches[0]
	settled, err := h.store.JobByID(ctx, *dispatch.JobID)
	if err != nil {
		t.Fatal(err)
	}
	settled.Status = job.StatusDone
	if err := h.store.Jobs().Update(ctx, settled); err != nil {
		t.Fatal(err)
	}
	coverage, err := h.store.GetOnboardingSyncStageCoverage(ctx, legacy.SessionID, dispatch.Stage)
	if err != nil || coverage == nil {
		t.Fatalf("legacy coverage: %+v, %v", coverage, err)
	}
	coverage.Status = storage.OnboardingSyncCoverageCompleted
	if err := h.store.UpdateOnboardingSyncStageCoverage(ctx, coverage); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetOnboardingSyncSessionState(ctx, legacy.SessionID, storage.OnboardingSyncStateCompleted, nil); err != nil {
		t.Fatal(err)
	}
	imported, err := MigrateLegacySession(ctx, h.store, legacy.SessionID, true)
	if err != nil || !imported.Applied {
		t.Fatalf("legacy import: %+v, %v", imported, err)
	}

	if err := h.store.SetOnboardingSyncSessionState(ctx, legacy.SessionID, storage.OnboardingSyncStateDispatching, nil); err != nil {
		t.Fatal(err)
	}
	observed, err := h.store.GetOnboardingSyncSessionByID(ctx, legacy.SessionID)
	if err != nil || observed == nil || observed.InitialRunID != legacy.SessionID {
		t.Fatalf("legacy state update displaced managed owner: %+v, %v", observed, err)
	}
	if err := h.store.ApplyLegacyOnboardingDispatchDone(ctx, dispatch, settled.ID, func(*storage.Store) error {
		t.Error("legacy completion attempted to write managed coverage")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordOnboardingSyncDispatchFailure(ctx, dispatch, "late failure"); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.GetOnboardingSyncStageCoverage(ctx, legacy.SessionID, dispatch.Stage)
	if err != nil || after == nil || after.Status != storage.OnboardingSyncCoverageCompleted || after.LastError != nil {
		t.Fatalf("legacy replay changed coverage: %+v, %v", after, err)
	}
	if err := h.store.EnsureOnboardingSyncStage(ctx, legacy.SessionID, storage.OnboardingSyncStageRecentAnalysis,
		coverage.TargetFrom, coverage.TargetTo, "late-stage"); err != nil {
		t.Fatal(err)
	}
	if stages, err := h.store.ListOnboardingSyncDispatches(ctx, legacy.SessionID); err != nil || len(stages) != 1 {
		t.Fatalf("archived owner accepted another stage: %+v, %v", stages, err)
	}

	now := time.Now().UTC()
	lateJob := &job.Job{ID: uuid.NewString(), UserID: legacy.UserID, Type: settled.Type, Status: job.StatusQueued,
		CreatedAt: now, UpdatedAt: now, IdempotencyKey: dispatch.IdempotencyKey}
	if err := h.store.Jobs().Create(ctx, lateJob); !errors.Is(err, storage.ErrLegacyOnboardingOwnerChanged) {
		t.Fatalf("late job error = %v, want owner changed", err)
	}
	if _, err := h.store.JobByID(ctx, lateJob.ID); !job.IsNotFound(err) {
		t.Fatalf("late job reservation was persisted: %v", err)
	}
}

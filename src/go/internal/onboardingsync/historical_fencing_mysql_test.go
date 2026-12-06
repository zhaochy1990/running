package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestOnboardingPipelineMySQL_HistoricalWritersRejectReclaimedAttempt(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	day := sess.AnchorDay
	policy, err := h.store.CalibrationPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}

	calibration, calibrationClaim, currentCalibration := reclaimedHistoricalClaim(t, h, sess, calibrationStep, catalog.JobTypeHistoricalCalibrationRecompute)
	calibrationSpec := storage.HistoricalRecomputeClaimSpec{
		RunID: calibration, UserID: sess.UserID, Provider: sess.Provider, JobID: calibrationClaim.ID,
		AnalysisAsOfDay: day, TargetFromDay: day, TargetToDay: day, DaysTotal: 1,
		BindingRevision: sess.BindingRevision, PolicyVersion: policy.ActiveVersion, PolicyRevision: policy.Revision,
	}
	if _, err := h.store.ClaimOrCreateHistoricalRecomputeRun(currentCalibration, calibrationSpec); err != nil {
		t.Fatal(err)
	}
	batch := []storage.HistoricalRecomputeDayPublication{
		{Day: day, Status: storage.HistoricalRecomputeDayUnavailable, Reason: "no_evidence"},
	}

	verifyStale := func(attempt *job.Job, writes ...func(context.Context) error) {
		t.Helper()
		handler := ManagedHistoricalHandler(h.store, func(ctx context.Context, _ *job.Job, _ job.Heartbeat) (string, error) {
			for i, write := range writes {
				if err := write(ctx); !errors.Is(err, job.ErrStateChanged) {
					return "", fmt.Errorf("write %d returned %v, want stale claim", i, err)
				}
			}
			return `{"status":"in_progress"}`, nil
		}, true, HistoricalInputsValidator{})
		if _, err := handler(ctx, attempt, nil); err != nil {
			t.Fatal(err)
		}
	}
	verifyStale(calibrationClaim,
		func(ctx context.Context) error {
			_, err := h.store.ClaimOrCreateHistoricalRecomputeRun(ctx, calibrationSpec)
			return err
		},
		func(ctx context.Context) error {
			_, err := h.store.AdoptHistoricalRecomputeRun(ctx, calibration, calibrationClaim.ID)
			return err
		},
		func(ctx context.Context) error {
			_, err := h.store.CommitHistoricalRecomputeBatch(ctx, calibration, calibrationClaim.ID, batch)
			return err
		},
		func(ctx context.Context) error {
			_, err := h.store.FreezeHistoricalRecomputeRun(ctx, calibration, calibrationClaim.ID)
			return err
		},
		func(ctx context.Context) error {
			return h.store.SupersedeHistoricalRecomputeRun(ctx, calibration, "stale_worker")
		},
		func(ctx context.Context) error {
			return h.store.FailHistoricalRecomputeRun(ctx, calibration, "stale_worker")
		},
	)
	if _, err := h.store.CommitHistoricalRecomputeBatch(currentCalibration, calibration, calibrationClaim.ID, batch); err != nil {
		t.Fatal(err)
	}
	frozen, err := h.store.FreezeHistoricalRecomputeRun(currentCalibration, calibration, calibrationClaim.ID)
	if err != nil || frozen.BundleFingerprint == nil {
		t.Fatalf("freeze current attempt = %+v, %v", frozen, err)
	}

	metrics, metricsClaim, currentMetrics := reclaimedHistoricalClaim(t, h, sess, metricsStep, catalog.JobTypeHistoricalMetricsRecompute)
	digestFrom, digestTo := storage.OnboardingHistoricalDigestBounds(storage.OnboardingHistoricalActor, "0000-01-01", day)
	digest, err := h.store.OnboardingAnalysisDigest(ctx, sess.UserID, digestFrom, digestTo)
	if err != nil {
		t.Fatal(err)
	}
	calibrationDigest, err := h.store.HistoricalCalibrationDigest(ctx, sess.UserID, day, day)
	if err != nil {
		t.Fatal(err)
	}
	metricsSpec := storage.HistoricalMetricsClaimSpec{
		RunID: metrics, UserID: sess.UserID, Provider: sess.Provider, JobID: metricsClaim.ID,
		AnalysisAsOfDay: day, TargetFromDay: day, TargetToDay: day,
		BindingRevision: sess.BindingRevision, PolicyVersion: policy.ActiveVersion, PolicyRevision: policy.Revision,
		CreatedBy: storage.OnboardingHistoricalActor,
		InputFingerprint: storage.HistoricalMetricsFingerprint(day, day, day, sess.BindingRevision, policy,
			digest, calibrationDigest, calibration, *frozen.BundleFingerprint),
		CalibrationRunID: calibration, CalibrationBundleFingerprint: *frozen.BundleFingerprint,
	}
	if _, err := h.store.ClaimOrCreateHistoricalMetricsRun(currentMetrics, metricsSpec); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(storage.DailyTrainingLoad{UserID: sess.UserID, Date: day, AlgorithmVersion: 1, ComputedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	row := &storage.HistoricalMetricsStaged{RunID: metrics, Kind: storage.HistoricalMetricsKindDailyLoad, ItemKey: day, Payload: string(payload)}
	if err := h.store.StageHistoricalMetrics(currentMetrics, []*storage.HistoricalMetricsStaged{row}); err != nil {
		t.Fatal(err)
	}
	verifyStale(metricsClaim,
		func(ctx context.Context) error {
			_, err := h.store.ClaimOrCreateHistoricalMetricsRun(ctx, metricsSpec)
			return err
		},
		func(ctx context.Context) error {
			return h.store.AdvanceHistoricalMetricsCheckpoint(ctx, metrics, storage.HistoricalMetricsPhasePublish, 1, metricsClaim.ID)
		},
		func(ctx context.Context) error {
			return h.store.StageHistoricalMetrics(ctx, []*storage.HistoricalMetricsStaged{row})
		},
		func(ctx context.Context) error {
			_, err := h.store.PublishHistoricalMetricsRun(ctx, metrics)
			return err
		},
		func(ctx context.Context) error {
			return h.store.FinalizeHistoricalMetricsRun(ctx, metrics, storage.HistoricalMetricsStateCompleted, "stale-result", storage.HistoricalMetricsStagedCounts{}, storage.HistoricalMetricsTotals{})
		},
		func(ctx context.Context) error {
			return h.store.SupersedeHistoricalMetricsRun(ctx, metrics, "stale_worker")
		},
		func(ctx context.Context) error { return h.store.FailHistoricalMetricsRun(ctx, metrics, "stale_worker") },
	)
	if err := h.store.AdvanceHistoricalMetricsCheckpoint(currentMetrics, metrics, storage.HistoricalMetricsPhasePublish, 1, metricsClaim.ID); err != nil {
		t.Fatal(err)
	}
	counts, err := h.store.PublishHistoricalMetricsRun(currentMetrics, metrics)
	if err != nil || counts.DailyLoad != 1 {
		t.Fatalf("publish current attempt = %+v, %v", counts, err)
	}
	if err := h.store.FinalizeHistoricalMetricsRun(currentMetrics, metrics, storage.HistoricalMetricsStateCompleted, "current-result", counts, storage.HistoricalMetricsTotals{}); err != nil {
		t.Fatal(err)
	}
}

func reclaimedHistoricalClaim(t *testing.T, h *onboardingPipelineHarness, sess *storage.OnboardingSyncSession, step, jobType string) (string, *job.Job, context.Context) {
	t.Helper()
	ctx := t.Context()
	runID := uuid.NewString()
	input, err := json.Marshal(map[string]string{"session_id": sess.SessionID, "run_id": runID})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	j := &job.Job{ID: uuid.NewString(), UserID: sess.UserID, Status: job.StatusQueued, Managed: true,
		Type: jobType, StepName: step, InputJSON: string(input), CreatedAt: now, UpdatedAt: now}
	store := h.store.Jobs()
	if err := store.Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	old, claimed, err := store.Claim(ctx, j.ID, now)
	if err != nil || !claimed {
		t.Fatalf("first claim = %+v, %v, %v", old, claimed, err)
	}
	running := job.StatusRunning
	if _, err := store.TransitionJob(ctx, j.ID, job.JobTransition{ClaimAttempt: &old.Attempts, From: &running, To: job.StatusQueued}); err != nil {
		t.Fatal(err)
	}
	current, claimed, err := store.Claim(ctx, j.ID, now)
	if err != nil || !claimed {
		t.Fatalf("replacement claim = %+v, %v, %v", current, claimed, err)
	}
	return runID, old, storage.WithManagedOnboardingWrite(ctx, current, sess.BindingRevision)
}

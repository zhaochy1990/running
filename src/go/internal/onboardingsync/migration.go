package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/storage"
)

func MigrateLegacySession(ctx context.Context, store *storage.Store, id string, apply bool) (*storage.OnboardingMigrationResult, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, err
	}
	reg := pipeline.NewRegistry()
	RegisterPipelines(reg)
	return store.MigrateLegacyOnboarding(ctx, id, apply, func(e storage.OnboardingLegacyEvidence) (*job.PipelineRun, *job.PipelineRun, error) {
		return legacyRuns(reg, e)
	})
}

func legacyRuns(reg *pipeline.Registry, e storage.OnboardingLegacyEvidence) (*job.PipelineRun, *job.PipelineRun, error) {
	s := e.Session
	data, err := json.Marshal(storage.OnboardingPipelineInput{
		SessionID: s.SessionID, Provider: s.Provider, BindingRevision: s.BindingRevision, AnchorDay: s.AnchorDay, AnchorAtUTC: s.AnchorAtUTC,
	})
	if err != nil {
		return nil, nil, err
	}
	makeRun := func(name, id, idem string) *job.PipelineRun {
		def, _ := reg.Get(name)
		run := &job.PipelineRun{RunID: id, Name: name, UserID: s.UserID, CreatedBy: storage.OnboardingLegacyMigrationActor, InputJSON: string(data), Managed: true, IdempotencyKey: idem,
			CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt, Status: job.StatusDone, Outcome: "completed"}
		for _, spec := range def.Steps {
			run.Steps = append(run.Steps, job.PipelineStep{Name: spec.Name, JobType: spec.JobType, Status: job.StatusQueued, ContinueOnFailure: spec.ContinueOnFailure})
		}
		return run
	}
	initial := makeRun(storage.OnboardingInitialPipeline, s.SessionID, storage.OnboardingInitialPipeline+":"+strconv.FormatInt(s.BindingRevision, 10))
	recent := e.Coverage[storage.OnboardingSyncStageRecentRaw]
	if recent == nil {
		return nil, nil, errors.New("legacy onboarding has no recorded recent data stage")
	}
	copyLegacyCoverage(&initial.Steps[0], recent, e.Dispatches[recent.Stage])
	initial.UpdatedAt = recent.UpdatedAt
	settleLegacyRun(initial, recent.UpdatedAt, s.State == storage.OnboardingSyncStateSuperseded)
	if initial.Steps[0].Status != job.StatusDone {
		return initial, nil, nil
	}
	backID, err := uuid.NewRandom()
	if err != nil {
		return nil, nil, err
	}
	history := makeRun(storage.OnboardingBackfillPipeline, backID.String(), "pipeline-child:"+s.SessionID)
	history.ParentRunID = s.SessionID
	history.CreatedAt = time.Time{}
	didStart := false
	recordHistoryTime := func(createdAt, updatedAt time.Time) {
		didStart = true
		if history.CreatedAt.IsZero() || createdAt.Before(history.CreatedAt) {
			history.CreatedAt = createdAt
		}
		if updatedAt.After(history.UpdatedAt) {
			history.UpdatedAt = updatedAt
		}
	}
	calibrated := e.Calibration != nil && (e.Calibration.State == storage.HistoricalRecomputeStateCompleted ||
		e.Calibration.State == storage.HistoricalRecomputeStateCompletedWithGaps)
	for i := range history.Steps {
		step := &history.Steps[i]
		if c := e.Coverage[step.Name]; c != nil {
			recordHistoryTime(c.CreatedAt, c.UpdatedAt)
			copyLegacyCoverage(step, c, e.Dispatches[step.Name])
		}
		switch step.Name {
		case raceDetectionStep, routeShapesStep:
			if item := e.Auxiliary[step.Name]; item != nil {
				recordHistoryTime(item.CreatedAt, item.UpdatedAt)
				copyLegacyJobID(step, e.Coverage[storage.OnboardingSyncStageAuxiliary], e.Dispatches[storage.OnboardingSyncStageAuxiliary])
				switch item.Status {
				case storage.OnboardingSyncItemDone:
					step.Status = job.StatusDone
				case storage.OnboardingSyncItemGap:
					step.Status, step.Outcome = job.StatusDone, "completed_with_gaps"
				case storage.OnboardingSyncItemFailed:
					step.Status = job.StatusFailed
					if item.Error != nil {
						step.ErrorMessage = *item.Error
					}
				}
			}
		case analysisRefreshStep:
			step.Status, step.Outcome, step.Reason = job.StatusDone, "skipped", "legacy_refresh_not_recorded"
		case calibrationStep:
			candidate := e.HistoricalJobs[step.JobType]
			if run := e.Calibration; run != nil {
				recordHistoryTime(run.CreatedAt, run.UpdatedAt)
				copyLegacyHistoricalStep(step, run.State, run.LastError, run.LastJobID)
			}
			if candidate != nil {
				recordHistoryTime(candidate.CreatedAt, candidate.UpdatedAt)
			}
			settleLegacyHistoricalStep(step, candidate, s.HistoricalAnalysisReason, !calibrated && e.Metrics == nil)
		case metricsStep:
			candidate := e.HistoricalJobs[step.JobType]
			if run := e.Metrics; run != nil {
				recordHistoryTime(run.CreatedAt, run.UpdatedAt)
				copyLegacyHistoricalStep(step, run.State, run.LastError, run.LastJobID)
			}
			if candidate != nil {
				recordHistoryTime(candidate.CreatedAt, candidate.UpdatedAt)
			}
			settleLegacyHistoricalStep(step, candidate, s.HistoricalAnalysisReason, calibrated || e.Metrics != nil)
		}
	}
	if !didStart {
		return initial, nil, nil
	}
	settleLegacyRun(history, history.UpdatedAt, s.State == storage.OnboardingSyncStateSuperseded)
	return initial, history, nil
}

func copyLegacyJobID(step *job.PipelineStep, coverage *storage.OnboardingSyncStageCoverage, dispatch *storage.OnboardingSyncDispatch) {
	if dispatch != nil && dispatch.JobID != nil {
		step.LegacyJobID = *dispatch.JobID
	} else if coverage != nil && coverage.JobID != nil {
		step.LegacyJobID = *coverage.JobID
	}
}

func copyLegacyCoverage(step *job.PipelineStep, c *storage.OnboardingSyncStageCoverage, d *storage.OnboardingSyncDispatch) {
	copyLegacyJobID(step, c, d)
	switch c.Status {
	case storage.OnboardingSyncCoverageCompleted:
		step.Status = job.StatusDone
	case storage.OnboardingSyncCoverageCompletedWithGaps:
		step.Status, step.Outcome = job.StatusDone, "completed_with_gaps"
	case storage.OnboardingSyncCoverageFailed:
		step.Status = job.StatusFailed
		if c.LastError != nil {
			step.ErrorMessage = *c.LastError
		}
	}
}

func copyLegacyHistoricalStep(step *job.PipelineStep, state string, message, jobID *string) {
	if jobID != nil {
		step.LegacyJobID = *jobID
	}
	switch state {
	case "completed", "completed_with_gaps":
		step.Status, step.Outcome = job.StatusDone, state
	case "failed":
		step.Status = job.StatusFailed
		if message != nil {
			step.ErrorMessage = *message
		}
	}
}

func settleLegacyHistoricalStep(step *job.PipelineStep, candidate *job.Job, reason *string, ownsFailure bool) {
	if step.LegacyJobID == "" && candidate != nil {
		step.LegacyJobID = candidate.ID
	}
	if step.Status == job.StatusDone {
		return
	}
	if reason != nil && *reason != "" && ownsFailure {
		step.Status, step.ErrorCode = job.StatusFailed, *reason
	}
	if candidate != nil && candidate.Status == job.StatusFailed {
		step.Status, step.ErrorCode, step.ErrorMessage = job.StatusFailed, candidate.ErrorCode, candidate.ErrorMessage
	}
	if step.Status == job.StatusFailed && step.ErrorMessage == "" {
		step.ErrorMessage = step.ErrorCode
	}
	if step.Status == job.StatusQueued {
		step.Status, step.Outcome, step.Reason = job.StatusDone, "skipped", "legacy_recompute_not_recorded"
	}
}

func settleLegacyRun(run *job.PipelineRun, at time.Time, superseded bool) {
	run.CompletedAt = &at
	if superseded {
		run.Status, run.Outcome, run.Reason = job.StatusFailed, "superseded", "binding_revision_changed"
		return
	}
	for i := range run.Steps {
		step := &run.Steps[i]
		run.CurrentStep = i
		if step.Status == job.StatusQueued || step.Status == job.StatusFailed && !step.ContinueOnFailure {
			if step.Status == job.StatusQueued {
				step.Status, step.ErrorCode, step.ErrorMessage = job.StatusFailed, "legacy_work_incomplete", "Legacy data is incomplete and can resume from its saved checkpoint."
			}
			run.Status, run.Outcome, run.Reason, run.ErrorMessage = job.StatusFailed, "", step.ErrorCode, step.ErrorMessage
			return
		}
		if step.Outcome == "completed_with_gaps" || step.Status == job.StatusFailed {
			run.Outcome = "completed_with_gaps"
		}
	}
}

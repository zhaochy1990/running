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
	if e.Coverage[storage.OnboardingSyncStageRecentRaw] == nil {
		return nil, nil, errors.New("legacy onboarding has no recorded recent data stage")
	}
	copyLegacyCoverage(&initial.Steps[0], e.Coverage[storage.OnboardingSyncStageRecentRaw])
	settleLegacyRun(initial, s.UpdatedAt, s.State == storage.OnboardingSyncStateSuperseded)
	if initial.Steps[0].Status != job.StatusDone {
		return initial, nil, nil
	}
	backID, err := uuid.NewRandom()
	if err != nil {
		return nil, nil, err
	}
	history := makeRun(storage.OnboardingBackfillPipeline, backID.String(), "pipeline-child:"+s.SessionID)
	history.ParentRunID = s.SessionID
	didStart := false
	for i := range history.Steps {
		step := &history.Steps[i]
		if c := e.Coverage[step.Name]; c != nil {
			didStart = true
			copyLegacyCoverage(step, c)
			if c.CreatedAt.Before(history.CreatedAt) || history.CreatedAt.Equal(s.CreatedAt) {
				history.CreatedAt = c.CreatedAt
			}
		}
		switch step.Name {
		case raceDetectionStep, routeShapesStep:
			if item := e.Auxiliary[step.Name]; item != nil {
				didStart = true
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
			if c := e.Coverage[storage.OnboardingSyncStageRecentAnalysis]; c != nil {
				copyLegacyCoverage(step, c)
			}
		case calibrationStep:
			if run := e.Calibration; run != nil {
				didStart = true
				copyLegacyHistoricalStep(step, run.State, run.LastError)
			}
		case metricsStep:
			if run := e.Metrics; run != nil {
				didStart = true
				copyLegacyHistoricalStep(step, run.State, run.LastError)
			}
		}
	}
	if !didStart {
		return initial, nil, nil
	}
	settleLegacyRun(history, s.UpdatedAt, s.State == storage.OnboardingSyncStateSuperseded)
	return initial, history, nil
}

func copyLegacyCoverage(step *job.PipelineStep, c *storage.OnboardingSyncStageCoverage) {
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

func copyLegacyHistoricalStep(step *job.PipelineStep, state string, message *string) {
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
			run.Status, run.Outcome, run.ErrorMessage = job.StatusFailed, "", step.ErrorMessage
			return
		}
		if step.Outcome == "completed_with_gaps" || step.Status == job.StatusFailed {
			run.Outcome = "completed_with_gaps"
		}
	}
}

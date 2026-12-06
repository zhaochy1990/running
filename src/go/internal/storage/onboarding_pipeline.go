package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
)

const (
	OnboardingInitialPipeline  = "onboarding_initial_sync"
	OnboardingBackfillPipeline = "onboarding_backfill"
)

type OnboardingPipelineInput struct {
	SessionID       string    `json:"session_id"`
	Provider        string    `json:"provider"`
	BindingRevision int64     `json:"binding_revision"`
	AnchorDay       string    `json:"anchor_day"`
	AnchorAtUTC     time.Time `json:"anchor_at_utc"`
}

func onboardingPipelineKey(revision int64) string {
	return fmt.Sprintf("%s:%d", OnboardingInitialPipeline, revision)
}

func (s *Store) ClaimOnboardingPipeline(ctx context.Context, userID, provider string, create bool, prepare func(string, int64) (*job.PipelineRun, *job.Job, error)) (*OnboardingSyncSession, string, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, "", err
	}
	var run *job.PipelineRun
	var legacy *OnboardingSyncSession
	var firstJob string
	err = withDeadlockRetry(func() error {
		run, legacy, firstJob = nil, nil, ""
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var binding WatchBindingState
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", uid).First(&binding).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if binding.Provider == nil || *binding.Provider != provider {
				return ErrOnboardingSyncStaleBinding
			}
			store := &Store{db: tx}
			run, err = store.PipelineRunByIdempotencyKey(ctx, uid, onboardingPipelineKey(binding.Revision))
			if err == nil {
				return nil
			}
			if !job.IsNotFound(err) {
				return err
			}
			var existing OnboardingSyncSession
			err = tx.Where("user_id = ? AND binding_revision = ?", uid, binding.Revision).Order("created_at DESC").First(&existing).Error
			if err == nil {
				legacy = &existing
				return nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) || !create {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				return nil
			}
			var full int64
			if err := tx.Model(&pipelineRunModel{}).Where("user_id = ? AND name = ? AND status IN ?", uid, "onboarding", []job.Status{job.StatusQueued, job.StatusRunning}).Count(&full).Error; err != nil || full > 0 {
				return err
			}
			prepared, j, err := prepare(onboardingPipelineKey(binding.Revision), binding.Revision)
			if err != nil {
				return err
			}
			if err := (&pipelineStore{db: tx}).CreateManaged(ctx, prepared, j); err != nil {
				return err
			}
			run, firstJob = prepared, j.ID
			return nil
		})
	})
	if err != nil || run == nil {
		return legacy, "", err
	}
	session, err := s.onboardingPipelineSession(ctx, run)
	return session, firstJob, err
}

func (s *Store) onboardingPipelineSession(ctx context.Context, run *job.PipelineRun) (*OnboardingSyncSession, error) {
	if run.Name != OnboardingInitialPipeline || !run.Managed {
		return nil, nil
	}
	var input OnboardingPipelineInput
	if err := json.Unmarshal([]byte(run.InputJSON), &input); err != nil {
		return nil, err
	}
	sess := &OnboardingSyncSession{
		SessionID: run.RunID, InitialRunID: run.RunID, UserID: run.UserID, Provider: input.Provider,
		BindingRevision: input.BindingRevision, AnchorDay: input.AnchorDay, AnchorAtUTC: input.AnchorAtUTC,
		State: OnboardingSyncStateRunning, ShellReady: true, CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt,
	}
	binding, err := s.GetWatchBinding(ctx, run.UserID)
	if err != nil {
		return nil, err
	}
	if binding == nil || binding.Provider == nil || *binding.Provider != input.Provider || binding.Revision != input.BindingRevision {
		sess.State = OnboardingSyncStateSuperseded
		return sess, nil
	}
	active := run
	if child, err := s.PipelineChild(ctx, run.RunID); err == nil && child != nil {
		sess.BackfillRunID = child.RunID
		sess.UpdatedAt = child.UpdatedAt
		active = child
	} else if err != nil && !job.IsNotFound(err) {
		return nil, err
	}
	for _, step := range run.Steps {
		sess.FailRetryCount += step.RetryGeneration
	}
	if active != run {
		for _, step := range active.Steps {
			sess.FailRetryCount += step.RetryGeneration
		}
	}
	sess.DispatchGeneration = sess.FailRetryCount
	switch {
	case active.Outcome == "superseded":
		sess.State = OnboardingSyncStateSuperseded
	case active.Status == job.StatusFailed:
		sess.State = OnboardingSyncStateFailed
		sess.LastError = &active.ErrorMessage
	case (active != run || run.CreatedBy == OnboardingLegacyMigrationActor) && active.Status == job.StatusDone:
		sess.State = OnboardingSyncStateCompleted
		if active.Outcome == "completed_with_gaps" || run.Outcome == "completed_with_gaps" {
			sess.State = OnboardingSyncStateCompletedWithGaps
		}
	}
	return sess, nil
}

func (s *Store) PrepareOnboardingPipelineStage(ctx context.Context, sessionID, stage string, items []OnboardingSyncWorkItemSpec, from, to string) error {
	return withDeadlockRetry(func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var run pipelineRunModel
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("run_id = ?", sessionID).First(&run).Error; err != nil {
				return err
			}
			var cov OnboardingSyncStageCoverage
			err := tx.Where("session_id = ? AND stage = ?", sessionID, stage).First(&cov).Error
			if err == nil {
				return nil
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			now := time.Now().UTC()
			for _, item := range items {
				if from == "" || item.RangeFrom < from {
					from = item.RangeFrom
				}
				if item.RangeTo > to {
					to = item.RangeTo
				}
				if err := tx.Create(&OnboardingSyncWorkItem{
					SessionID: sessionID, Stage: stage, Kind: item.Kind, RangeFrom: item.RangeFrom,
					RangeTo: item.RangeTo, Status: OnboardingSyncItemPending, CreatedAt: now, UpdatedAt: now,
				}).Error; err != nil {
					return err
				}
			}
			return tx.Create(&OnboardingSyncStageCoverage{
				SessionID: sessionID, Stage: stage, Status: OnboardingSyncCoveragePending,
				TargetFrom: from, TargetTo: to, CreatedAt: now, UpdatedAt: now,
			}).Error
		})
	})
}

func (s *Store) PipelineSuccessorIDs(ctx context.Context, parentIDs []string) (map[string]string, error) {
	ids := make(map[string]string)
	if len(parentIDs) == 0 {
		return ids, nil
	}
	var rows []pipelineRunModel
	err := s.db.WithContext(ctx).Select("run_id", "parent_run_id").Where("parent_run_id IN ?", parentIDs).Find(&rows).Error
	for _, row := range rows {
		if row.ParentRunID != nil {
			ids[*row.ParentRunID] = row.RunID
		}
	}
	return ids, err
}

func (s *Store) ClaimOnboardingAnalysisRefresh(ctx context.Context, initialID string, candidate *job.Job, fingerprint string, milestone bool, window time.Duration) (*job.Job, error) {
	var reserved *job.Job
	err := withDeadlockRetry(func() error {
		reserved = nil
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var run pipelineRunModel
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("run_id = ?", candidate.PipelineRunID).First(&run).Error; err != nil {
				return err
			}
			var analysis OnboardingRecentAnalysis
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ?", initialID).First(&analysis).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return nil
				}
				return err
			}
			if analysis.InputFingerprint != fingerprint || job.Status(run.Status).Terminal() {
				return nil
			}
			if err := tx.Model(&analysis).UpdateColumn("stale", true).Error; err != nil {
				return err
			}
			var active int64
			if err := tx.Model(&jobModel{}).Where("pipeline_run_id = ? AND step_name IN ? AND status IN ?",
				candidate.PipelineRunID, []string{"recent_analysis", candidate.StepName}, []job.Status{job.StatusQueued, job.StatusRunning}).Count(&active).Error; err != nil || active > 0 {
				return err
			}
			if !milestone {
				var recent int64
				if err := tx.Model(&jobModel{}).Where("pipeline_run_id = ? AND step_name = ? AND created_at >= ?",
					candidate.PipelineRunID, candidate.StepName, candidate.CreatedAt.Add(-window)).Count(&recent).Error; err != nil || recent > 0 {
					return err
				}
			}
			if err := (&jobStore{db: tx}).Create(ctx, candidate); err != nil {
				if errors.Is(err, job.ErrConflict) {
					return nil
				}
				return err
			}
			reserved = candidate
			return nil
		})
	})
	return reserved, err
}

func (s *Store) HasOtherOnboardingAnalysisRefresh(ctx context.Context, runID, jobID string) (bool, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&jobModel{}).Where("pipeline_run_id = ? AND id <> ? AND step_name = ? AND status IN ?", runID, jobID, "recent_analysis_coalesced", []job.Status{job.StatusQueued, job.StatusRunning}).Count(&count).Error
	return count > 0, err
}

func supersedeActiveOnboardingPipelines(tx *gorm.DB, uid string, now time.Time) error {
	if !tx.Migrator().HasColumn(&pipelineRunModel{}, "managed") {
		return nil
	}
	names := []string{OnboardingInitialPipeline, OnboardingBackfillPipeline}
	var ids []string
	if err := tx.Model(&pipelineRunModel{}).Where("user_id = ? AND managed = ? AND name IN ? AND status IN ?", uid, true, names, []job.Status{job.StatusQueued, job.StatusRunning}).
		Clauses(clause.Locking{Strength: "UPDATE"}).Order("run_id").Pluck("run_id", &ids).Error; err != nil || len(ids) == 0 {
		return err
	}
	if err := tx.Model(&jobModel{}).Where("pipeline_run_id IN ? AND status = ?", ids, job.StatusQueued).
		UpdateColumns(map[string]any{"status": job.StatusFailed, "error_code": "binding_revision_changed", "completed_at": now, "updated_at": now, "applied_at": now}).Error; err != nil {
		return err
	}
	return tx.Model(&pipelineRunModel{}).Where("run_id IN ?", ids).
		UpdateColumns(map[string]any{"status": job.StatusFailed, "outcome": "superseded", "reason": "binding_revision_changed", "completed_at": now, "updated_at": now}).Error
}

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

const (
	OnboardingInitialPipeline  = "onboarding_initial_sync"
	OnboardingBackfillPipeline = "onboarding_backfill"
)

var ErrOnboardingPipelineKeyConflict = errors.New("reserved onboarding run key is held by an unrelated pipeline")
var ErrOnboardingAnalysisInputsChanged = errors.New("recent analysis inputs changed before publication")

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
			keyConflict := err == nil
			if keyConflict {
				if run.Name == OnboardingInitialPipeline && run.Managed {
					return nil
				}
				run = nil
				err = &job.ErrNotFound{Key: onboardingPipelineKey(binding.Revision)}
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
			if keyConflict {
				return ErrOnboardingPipelineKeyConflict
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
	autoRetries, err := s.ManagedPipelineFailureRetries(ctx, run.RunID)
	if err != nil {
		return nil, err
	}
	sess.FailRetryCount = autoRetries
	for _, step := range run.Steps {
		sess.FailRetryCount += step.RetryGeneration
	}
	if active != run {
		autoRetries, err := s.ManagedPipelineFailureRetries(ctx, active.RunID)
		if err != nil {
			return nil, err
		}
		sess.FailRetryCount += autoRetries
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
	prepare := func(tx *gorm.DB) error {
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
	}
	if claim, ok := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); ok {
		return s.withManagedOnboardingClaim(ctx, claim.job, claim.revision, func(scoped *Store) error {
			return prepare(scoped.db)
		})
	}
	return withDeadlockRetry(func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var run pipelineRunModel
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("run_id = ?", sessionID).First(&run).Error; err != nil {
				return err
			}
			return prepare(tx)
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
				candidate.PipelineRunID, []string{"recent_analysis", "recent_analysis_refresh", candidate.StepName}, []job.Status{job.StatusQueued, job.StatusRunning}).Count(&active).Error; err != nil || active > 0 {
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
	var rows []pipelineRunModel
	if err := tx.Where("user_id = ? AND managed = ? AND name IN ? AND status IN ?", uid, true, names, []job.Status{job.StatusQueued, job.StatusRunning}).
		Clauses(clause.Locking{Strength: "UPDATE"}).Order("run_id").Find(&rows).Error; err != nil {
		return err
	}
	const reason = "binding_revision_changed"
	for _, row := range rows {
		run, err := row.toDomain()
		if err != nil {
			return err
		}
		for i := range run.Steps {
			step := &run.Steps[i]
			if step.Status.Terminal() {
				continue
			}
			step.Status, step.Outcome, step.Reason = job.StatusDone, "skipped", reason
			if step.JobID != "" {
				step.Status, step.Outcome = job.StatusFailed, "superseded"
			}
		}
		steps, err := json.Marshal(run.Steps)
		if err != nil {
			return err
		}
		if err := tx.Model(&jobModel{}).Where("pipeline_run_id = ? AND status = ?", row.RunID, job.StatusQueued).
			UpdateColumns(map[string]any{"status": job.StatusFailed, "error_code": reason, "completed_at": now, "updated_at": now, "applied_at": now}).Error; err != nil {
			return err
		}
		if err := tx.Model(&row).UpdateColumns(map[string]any{"status": job.StatusFailed, "outcome": "superseded", "reason": reason,
			"steps_json": string(steps), "completed_at": now, "updated_at": now}).Error; err != nil {
			return err
		}
	}
	return nil
}

type managedOnboardingWriteKey struct{}

type managedOnboardingWrite struct {
	job      *job.Job
	revision int64
}

func WithManagedOnboardingWrite(ctx context.Context, claim *job.Job, revision int64) context.Context {
	return context.WithValue(ctx, managedOnboardingWriteKey{}, managedOnboardingWrite{job: claim, revision: revision})
}

type managedAnalysisInputsKey struct{}

type managedAnalysisInputs struct {
	fromDay, asOfDay, anchorDay, fingerprint string
}

func WithManagedOnboardingAnalysisInputs(ctx context.Context, fromDay, asOfDay, anchorDay, fingerprint string) context.Context {
	return context.WithValue(ctx, managedAnalysisInputsKey{}, managedAnalysisInputs{
		fromDay: fromDay, asOfDay: asOfDay, anchorDay: anchorDay, fingerprint: fingerprint,
	})
}

func (s *Store) onboardingWrite(ctx context.Context, write func(*gorm.DB) error) error {
	if claim, ok := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); ok {
		return s.onboardingWriteWithClaim(ctx, claim, write)
	}
	return write(s.db.WithContext(ctx))
}

func (s *Store) onboardingTransaction(ctx context.Context, write func(*gorm.DB) error, options ...*sql.TxOptions) error {
	if claim, ok := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); ok {
		return s.onboardingWriteWithClaim(ctx, claim, write, options...)
	}
	return s.db.WithContext(ctx).Transaction(write, options...)
}

func (s *Store) onboardingWriteWithClaim(ctx context.Context, claim managedOnboardingWrite, write func(*gorm.DB) error, options ...*sql.TxOptions) error {
	return s.withManagedOnboardingClaim(ctx, claim.job, claim.revision, func(scoped *Store) error {
		if inputs, ok := ctx.Value(managedAnalysisInputsKey{}).(managedAnalysisInputs); ok {
			if err := scoped.validateManagedRecentAnalysisInputs(ctx, claim.job.UserID, claim.revision, inputs); err != nil {
				return err
			}
		}
		return write(scoped.db)
	}, options...)
}

func (s *Store) PublishManagedRecentAnalysis(ctx context.Context, claim *job.Job, revision int64, fromDay string, result *OnboardingRecentAnalysis) error {
	return s.withManagedOnboardingClaim(ctx, claim, revision, func(scoped *Store) error {
		inputs := managedAnalysisInputs{fromDay: fromDay, asOfDay: result.AsOfDay, anchorDay: result.AnchorDay, fingerprint: result.InputFingerprint}
		if err := scoped.validateManagedRecentAnalysisInputs(ctx, claim.UserID, revision, inputs); err != nil {
			return err
		}
		return scoped.UpsertOnboardingRecentAnalysis(ctx, result)
	})
}

func (s *Store) validateManagedRecentAnalysisInputs(ctx context.Context, userID string, revision int64, inputs managedAnalysisInputs) error {
	policy, err := s.CalibrationPolicy(ctx)
	if err != nil {
		return err
	}
	digest, err := s.OnboardingAnalysisDigest(ctx, userID, inputs.fromDay, inputs.asOfDay)
	if err != nil {
		return err
	}
	if inputs.asOfDay != timefmt.ShanghaiToday().Format(time.DateOnly) ||
		inputs.fingerprint != AnalysisFingerprint(inputs.anchorDay, inputs.asOfDay, revision, policy, digest) {
		return ErrOnboardingAnalysisInputsChanged
	}
	return nil
}

func (s *Store) withManagedOnboardingClaim(ctx context.Context, claim *job.Job, revision int64, write func(*Store) error, options ...*sql.TxOptions) error {
	return withDeadlockRetry(func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var binding WatchBindingState
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", claim.UserID).First(&binding).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && (binding.Provider == nil || binding.Revision != revision) {
				return job.NewPermanentError("binding_revision_changed", ErrOnboardingSyncStaleBinding)
			}
			if err != nil {
				return err
			}
			if err := validateManagedOnboardingAttempt(tx, claim); err != nil {
				return err
			}
			return write(&Store{db: tx})
		}, options...)
	})
}

func validateManagedOnboardingAttempt(tx *gorm.DB, claim *job.Job) error {
	var row jobModel
	err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND user_id = ? AND managed = ? AND status = ? AND attempts = ?", claim.ID, claim.UserID, true, job.StatusRunning, claim.Attempts).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return job.ErrStateChanged
	}
	return err
}

type OnboardingAnalysisRefreshCandidate struct {
	InitialRunID  string
	BackfillRunID string
}

func (s *Store) DueOnboardingAnalysisRefresh(ctx context.Context, before time.Time, limit int) ([]OnboardingAnalysisRefreshCandidate, error) {
	var rows []OnboardingAnalysisRefreshCandidate
	err := s.db.WithContext(ctx).Table("onboarding_recent_analysis AS a").
		Select("a.session_id AS initial_run_id, r.run_id AS backfill_run_id").
		Joins("JOIN pipeline_runs AS r ON r.parent_run_id = a.session_id AND r.name = ?", OnboardingBackfillPipeline).
		Where("r.managed = ? AND r.status IN ?", true, []job.Status{job.StatusQueued, job.StatusRunning}).
		Where("a.refresh_checked_at IS NULL OR a.refresh_checked_at <= ?", before).
		Order("a.refresh_checked_at, a.session_id").Limit(limit).Scan(&rows).Error
	return rows, err
}

func (s *Store) ClaimOnboardingAnalysisRefreshCheck(ctx context.Context, id string, before, now time.Time) (bool, error) {
	update := s.db.WithContext(ctx).Model(&OnboardingRecentAnalysis{}).
		Where("session_id = ? AND (refresh_checked_at IS NULL OR refresh_checked_at <= ?)", id, before).
		UpdateColumn("refresh_checked_at", now)
	return update.RowsAffected != 0, update.Error
}

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/provider"
)

type OnboardingLegacyEvidence struct {
	Session        *OnboardingSyncSession
	Coverage       map[string]*OnboardingSyncStageCoverage
	Dispatches     map[string]*OnboardingSyncDispatch
	Auxiliary      map[string]*OnboardingSyncWorkItem
	HistoricalJobs map[string]*job.Job
	Calibration    *HistoricalRecomputeRun
	Metrics        *HistoricalMetricsRun
}

type OnboardingMigrationResult struct {
	Initial  *job.PipelineRun `json:"initial_run,omitempty"`
	Backfill *job.PipelineRun `json:"backfill_run,omitempty"`
	Applied  bool             `json:"applied"`
	Existing bool             `json:"existing"`
}

func (s *Store) MigrateLegacyOnboarding(ctx context.Context, id string, apply bool, build func(OnboardingLegacyEvidence) (*job.PipelineRun, *job.PipelineRun, error)) (*OnboardingMigrationResult, error) {
	var result OnboardingMigrationResult
	err := withDeadlockRetry(func() error {
		result = OnboardingMigrationResult{}
		transaction := func(tx *gorm.DB) error {
			store := &Store{db: tx}
			var sess OnboardingSyncSession
			q := tx.WithContext(ctx).Where("session_id = ?", id)
			if apply {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.First(&sess).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return &job.ErrNotFound{Key: id}
				}
				return err
			}
			// Check for an existing conversion after locking the legacy owner. A
			// concurrent migration or sweep may have committed while we waited.
			if run, err := store.PipelineRunByID(ctx, id); err == nil {
				if run.Name != OnboardingInitialPipeline || !run.Managed {
					return fmt.Errorf("legacy onboarding ID matches an unrelated run")
				}
				result.Initial, result.Existing = run, true
				result.Backfill, err = store.PipelineChild(ctx, id)
				if job.IsNotFound(err) {
					return nil
				}
				return err
			} else if !job.IsNotFound(err) {
				return err
			}
			if !sess.Terminal() {
				return errors.New("legacy onboarding must finish before migration")
			}
			stageJobKey := OnboardingSyncJobKeyPrefix + id + ":%"
			var live int64
			if err := tx.Model(&jobModel{}).Where("user_id = ? AND status IN ? AND (idempotency_key LIKE ? OR idempotency_key LIKE ?)",
				sess.UserID, []job.Status{job.StatusQueued, job.StatusRunning}, stageJobKey, "onbhist:"+id+":%").Count(&live).Error; err != nil {
				return err
			}
			if live != 0 {
				return errors.New("legacy onboarding still has active jobs")
			}
			if err := tx.Table("watch_exec_leases AS lease").Joins("JOIN jobs ON jobs.id = lease.holder AND jobs.user_id = lease.user_id").
				Where("lease.user_id = ? AND jobs.idempotency_key LIKE ? AND lease.heartbeat_at >= ?", sess.UserID, stageJobKey,
					time.Now().UTC().Add(-DefaultWatchExecLeaseTTL)).Count(&live).Error; err != nil {
				return err
			}
			if live != 0 {
				return errors.New("legacy onboarding still holds a watch write lease")
			}
			historical, err := store.ReadOnboardingHistoricalRuns(ctx, &sess)
			if err != nil {
				return err
			}
			if historical.ActiveCalibration != nil || historical.ActiveMetrics != nil {
				return errors.New("user still has active historical recomputation")
			}
			covs, err := store.ListOnboardingSyncStageCoverage(ctx, id)
			if err != nil {
				return err
			}
			items, err := store.ListOnboardingSyncWorkItems(ctx, id, OnboardingSyncStageAuxiliary)
			if err != nil {
				return err
			}
			dispatches, err := store.ListOnboardingSyncDispatches(ctx, id)
			if err != nil {
				return err
			}
			var historicalJobs []jobModel
			if err := tx.Select("id", "job_type", "status", "error_code", "error_message", "created_at", "updated_at").
				Where("user_id = ? AND idempotency_key LIKE ?", sess.UserID, "onbhist:"+id+":%").
				Order("created_at DESC, id DESC").Find(&historicalJobs).Error; err != nil {
				return err
			}
			evidence := OnboardingLegacyEvidence{
				Session: &sess, Coverage: make(map[string]*OnboardingSyncStageCoverage), Dispatches: make(map[string]*OnboardingSyncDispatch),
				Auxiliary: make(map[string]*OnboardingSyncWorkItem), HistoricalJobs: make(map[string]*job.Job),
				Calibration: historical.Calibration, Metrics: historical.Metrics,
			}
			for _, c := range covs {
				evidence.Coverage[c.Stage] = c
			}
			for _, d := range dispatches {
				evidence.Dispatches[d.Stage] = d
			}
			for _, item := range items {
				evidence.Auxiliary[item.Kind] = item
			}
			for i := range historicalJobs {
				j := &historicalJobs[i]
				if evidence.HistoricalJobs[j.Type] == nil {
					evidence.HistoricalJobs[j.Type] = j.toDomain()
				}
			}
			result.Initial, result.Backfill, err = build(evidence)
			if err != nil || !apply {
				return err
			}
			pipelines := &pipelineStore{db: tx}
			if err := pipelines.Create(ctx, result.Initial); err != nil {
				return err
			}
			if result.Backfill != nil {
				if err := pipelines.Create(ctx, result.Backfill); err != nil {
					return err
				}
				if err := migrateLegacyAuxiliaryEvidence(tx, evidence); err != nil {
					return err
				}
			}
			res := tx.Model(&OnboardingSyncSession{}).Where("session_id = ?", id).
				UpdateColumns(map[string]any{"state": OnboardingSyncStateSuperseded, "updated_at": time.Now().UTC()})
			if res.Error != nil {
				return res.Error
			}
			result.Applied = true
			return nil
		}
		if apply {
			return s.db.WithContext(ctx).Transaction(transaction)
		}
		return transaction(s.db.WithContext(ctx))
	})
	return &result, err
}

func migrateLegacyAuxiliaryEvidence(tx *gorm.DB, evidence OnboardingLegacyEvidence) error {
	for _, stage := range []string{OnboardingSyncItemKindRaceDetection, OnboardingSyncItemKindRouteShapes} {
		old := evidence.Auxiliary[stage]
		if old == nil {
			continue
		}
		item := *old
		item.ID, item.Stage = 0, stage
		item.Checkpoint, item.CheckpointOverflow = splitOnboardingSyncText(old.Checkpoint)
		if err := tx.Create(&item).Error; err != nil {
			return err
		}
		coverage := OnboardingSyncStageCoverage{
			SessionID: item.SessionID, Stage: stage, Status: OnboardingSyncCoveragePending,
			TargetFrom: item.RangeFrom, TargetTo: item.RangeTo,
			LastError: item.Error, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
		}
		if auxiliary := evidence.Dispatches[OnboardingSyncStageAuxiliary]; auxiliary != nil && auxiliary.JobID != nil {
			coverage.JobID = auxiliary.JobID
		} else if auxiliary := evidence.Coverage[OnboardingSyncStageAuxiliary]; auxiliary != nil {
			coverage.JobID = auxiliary.JobID
		}
		switch item.Status {
		case OnboardingSyncItemDone:
			coverage.Status = OnboardingSyncCoverageCompleted
		case OnboardingSyncItemGap:
			coverage.Status = OnboardingSyncCoverageCompletedWithGaps
			coverage.GapsJSON, coverage.GapsJSONOverflow = splitOnboardingSyncText(item.RecordedRangeGaps())
		case OnboardingSyncItemFailed:
			coverage.Status = OnboardingSyncCoverageFailed
		}
		if item.FetchCredential != nil && (item.Status == OnboardingSyncItemDone || item.Status == OnboardingSyncItemGap) {
			coverage.ScannedFrom, coverage.ScannedTo = &item.RangeFrom, &item.RangeTo
			if from, to, ok := provider.RangeCredentialObservedWindow(*item.FetchCredential); ok {
				coverage.ObservedFrom, coverage.ObservedTo = &from, &to
			}
		}
		if err := tx.Create(&coverage).Error; err != nil {
			return err
		}
	}
	return nil
}

// ReserveLegacyOnboardingHistoricalJob serializes a legacy sweep's new job
// with migration. A still-queued job makes migration wait for the old owner.
func (s *Store) ReserveLegacyOnboardingHistoricalJob(ctx context.Context, sessionID string, candidate *job.Job) (bool, error) {
	reserved := false
	err := withDeadlockRetry(func() error {
		reserved = false
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var owner OnboardingSyncSession
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("session_id = ? AND user_id = ?", sessionID, candidate.UserID).Take(&owner).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && owner.State == OnboardingSyncStateSuperseded {
				return nil
			}
			if err != nil {
				return err
			}
			if err := (&jobStore{db: tx}).Create(ctx, candidate); err != nil {
				return err
			}
			reserved = true
			return nil
		})
	})
	return reserved, err
}

const OnboardingLegacyMigrationActor = "legacy_onboarding_migration"

func (s *Store) ClaimMigratedOnboardingBackfill(ctx context.Context, sess *OnboardingSyncSession, prepare func(*job.PipelineRun) (*job.PipelineRun, *job.Job, error)) (string, error) {
	var firstID string
	err := withDeadlockRetry(func() error {
		firstID = ""
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var binding WatchBindingState
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", sess.UserID).First(&binding).Error; err != nil {
				return err
			}
			if binding.Revision != sess.BindingRevision || binding.Provider == nil || *binding.Provider != sess.Provider {
				return ErrOnboardingSyncStaleBinding
			}
			var row pipelineRunModel
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("run_id = ?", sess.InitialRunID).First(&row).Error; err != nil {
				return err
			}
			root, err := row.toDomain()
			if err != nil || root.Name != OnboardingInitialPipeline || root.CreatedBy != OnboardingLegacyMigrationActor || root.Status != job.StatusDone {
				return err
			}
			var n int64
			if err := tx.Model(&pipelineRunModel{}).Where("parent_run_id = ?", root.RunID).Count(&n).Error; err != nil || n != 0 {
				return err
			}
			child, first, err := prepare(root)
			if err != nil {
				return err
			}
			child.ParentRunID = root.RunID
			if err := (&pipelineStore{db: tx}).CreateManaged(ctx, child, first); err != nil {
				return err
			}
			firstID = first.ID
			return nil
		})
	})
	return firstID, err
}

package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
)

type OnboardingLegacyEvidence struct {
	Session     *OnboardingSyncSession
	Coverage    map[string]*OnboardingSyncStageCoverage
	Auxiliary   map[string]*OnboardingSyncWorkItem
	Calibration *HistoricalRecomputeRun
	Metrics     *HistoricalMetricsRun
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
			if !sess.Terminal() {
				return errors.New("legacy onboarding must finish before migration")
			}
			var live int64
			if err := tx.Model(&jobModel{}).Where("user_id = ? AND status IN ? AND (idempotency_key LIKE ? OR idempotency_key LIKE ?)",
				sess.UserID, []job.Status{job.StatusQueued, job.StatusRunning}, OnboardingSyncJobKeyPrefix+id+":%", "onbhist:"+id+":%").Count(&live).Error; err != nil {
				return err
			}
			if live != 0 {
				return errors.New("legacy onboarding still has active jobs")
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
			evidence := OnboardingLegacyEvidence{Session: &sess, Coverage: make(map[string]*OnboardingSyncStageCoverage), Auxiliary: make(map[string]*OnboardingSyncWorkItem),
				Calibration: historical.Calibration, Metrics: historical.Metrics}
			for _, c := range covs {
				evidence.Coverage[c.Stage] = c
			}
			for _, item := range items {
				evidence.Auxiliary[item.Kind] = item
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

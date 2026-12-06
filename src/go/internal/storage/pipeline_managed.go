package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
)

const managedPublishInterval = 15 * time.Second
const backgroundYieldLimit = 30 * time.Second

func (s *Store) PipelineChild(ctx context.Context, parentRunID string) (*job.PipelineRun, error) {
	var m pipelineRunModel
	err := s.db.WithContext(ctx).Where("parent_run_id = ?", parentRunID).Take(&m).Error
	if err == gorm.ErrRecordNotFound {
		return nil, &job.ErrNotFound{Key: parentRunID}
	}
	if err != nil {
		return nil, err
	}
	return m.toDomain()
}

func (s *Store) ManagedPipelineFailureRetries(ctx context.Context, runID string) (int, error) {
	if runID == "" {
		return 0, nil
	}
	var count int
	err := s.db.WithContext(ctx).Model(&jobModel{}).
		Where("pipeline_run_id = ? AND managed = ?", runID, true).
		Select("COALESCE(SUM(failure_retries), 0)").Scan(&count).Error
	return count, err
}

func (s *Store) PipelineJobs(ctx context.Context, runID string, limit int) ([]*job.Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	var rows []jobModel
	err := s.db.WithContext(ctx).Where("pipeline_run_id = ?", runID).
		Order("created_at DESC, id DESC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return domainJobs(rows), nil
}

func (s *Store) PipelineRecentStepJobs(ctx context.Context, runID string, limit int) ([]*job.Job, error) {
	db := s.db.WithContext(ctx)
	ranked := db.Model(&jobModel{}).
		Select("jobs.*, ROW_NUMBER() OVER (PARTITION BY step_name ORDER BY created_at DESC, id DESC) AS step_rank").
		Where("pipeline_run_id = ?", runID)
	var rows []jobModel
	err := db.Table("(?) AS ranked_jobs", ranked).Where("step_rank <= ?", limit).
		Order("created_at DESC, id DESC").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return domainJobs(rows), nil
}

func (s *pipelineStore) FindByIdempotencyKey(ctx context.Context, userID, key string) (*job.PipelineRun, error) {
	return s.byIdempotencyKey(ctx, userID, key)
}

func (s *pipelineStore) CreateManaged(ctx context.Context, run *job.PipelineRun, first *job.Job) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		p := &pipelineStore{db: tx}
		if err := p.Create(ctx, run); err != nil {
			return err
		}
		if first == nil {
			return nil
		}
		return p.CreateJob(ctx, first)
	})
}

func (s *pipelineStore) CreateJob(ctx context.Context, j *job.Job) error {
	return (&jobStore{db: s.db}).Create(ctx, j)
}

func (s *pipelineStore) ReadJob(ctx context.Context, id string) (*job.Job, error) {
	return (&jobStore{db: s.db}).Get(ctx, id)
}

func (s *pipelineStore) MarkJobApplied(ctx context.Context, id string, now time.Time) error {
	return s.db.WithContext(ctx).Model(&jobModel{}).
		Where("id = ? AND managed = ? AND applied_at IS NULL", id, true).
		UpdateColumn("applied_at", now).Error
}

func (s *pipelineStore) MutateManaged(ctx context.Context, runID string, fn func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error {
	_, err := s.mutate(ctx, runID, func(run *job.PipelineRun, tx *gorm.DB) (bool, error) {
		return fn(run, &pipelineStore{db: tx})
	})
	return err
}

func (s *Store) MutateManagedOnboardingRetry(ctx context.Context, runID, userID, provider string, revision int64, fn func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	return withDeadlockRetry(func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var binding WatchBindingState
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", uid).First(&binding).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOnboardingSyncStaleBinding
			}
			if err != nil {
				return err
			}
			if binding.Provider == nil || *binding.Provider != provider || binding.Revision != revision {
				return ErrOnboardingSyncStaleBinding
			}
			return (&pipelineStore{db: tx}).MutateManaged(ctx, runID, func(run *job.PipelineRun, work job.ManagedPipelineTx) (bool, error) {
				if run.UserID != uid || !run.Managed || (run.Name != OnboardingInitialPipeline && run.Name != OnboardingBackfillPipeline) {
					return false, ErrOnboardingSyncStaleBinding
				}
				var input OnboardingPipelineInput
				if err := json.Unmarshal([]byte(run.InputJSON), &input); err != nil {
					return false, err
				}
				if input.Provider != provider || input.BindingRevision != revision {
					return false, ErrOnboardingSyncStaleBinding
				}
				return fn(run, work)
			})
		})
	})
}

func (s *pipelineStore) ManagedPending(ctx context.Context, now time.Time, limit int) ([]*job.Job, error) {
	var rows []jobModel
	q := s.db.WithContext(ctx).Model(&jobModel{}).
		Where("managed = ? AND status = ?", true, job.StatusQueued).
		Where("(available_at IS NULL OR available_at <= ?) AND (publish_after IS NULL OR publish_after <= ?)", now, now)
	order := clause.OrderBy{Expression: clause.Expr{
		SQL:                "CASE WHEN background = ? OR created_at <= ? THEN 0 ELSE 1 END, updated_at ASC, id ASC",
		Vars:               []any{false, now.Add(-backgroundYieldLimit)},
		WithoutParentheses: true,
	}}
	err := managedPriority(q, now).Clauses(order).Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return domainJobs(rows), nil
}

func (s *pipelineStore) ManagedTerminal(ctx context.Context, limit int) ([]*job.Job, error) {
	var rows []jobModel
	err := s.db.WithContext(ctx).Where("managed = ? AND status IN ? AND applied_at IS NULL",
		true, []job.Status{job.StatusDone, job.StatusFailed}).
		Order("updated_at ASC, id ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return domainJobs(rows), nil
}

func domainJobs(rows []jobModel) []*job.Job {
	jobs := make([]*job.Job, len(rows))
	for i := range rows {
		jobs[i] = rows[i].toDomain()
	}
	return jobs
}

func managedPriority(q *gorm.DB, now time.Time) *gorm.DB {
	return q.Where(`(jobs.managed = ? OR jobs.background = ? OR jobs.created_at <= ? OR NOT EXISTS
		(SELECT 1 FROM jobs AS urgent WHERE urgent.user_id = jobs.user_id AND urgent.id <> jobs.id
		  AND urgent.background = ? AND urgent.status = ?
		  AND (urgent.available_at IS NULL OR urgent.available_at <= ?)
		  AND (urgent.managed = ? OR COALESCE(urgent.error_code, '') <> ?)))`,
		false, false, now.Add(-backgroundYieldLimit), false, job.StatusQueued, now, true, job.RetryableErrorCode)
}

func (s *jobStore) ClaimManagedPublish(ctx context.Context, jobID string, now time.Time) (*job.Job, bool, error) {
	var row *job.Job
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var m jobModel
		query := tx.Model(&jobModel{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("jobs.id = ? AND jobs.managed = ? AND jobs.status = ?", jobID, true, job.StatusQueued).
			Where("(jobs.available_at IS NULL OR jobs.available_at <= ?) AND (jobs.publish_after IS NULL OR jobs.publish_after <= ?)", now, now)
		err := managedPriority(query, now).Take(&m).Error
		if err == gorm.ErrRecordNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Model(&jobModel{}).Where("id = ?", jobID).
			UpdateColumn("publish_after", now.Add(managedPublishInterval)).Error; err != nil {
			return err
		}
		row = m.toDomain()
		return nil
	})
	return row, row != nil, err
}

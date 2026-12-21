package storage

import (
	"context"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

const maxUnclaimedCloseScan = 500

func (s *Store) FailUnclaimedQueuedJobs(
	ctx context.Context, olderThan, now time.Time, errorCode string, jobTypes []string, closable func(*job.Job) bool,
) (int64, error) {
	return (&jobStore{db: s.db}).failUnclaimed(ctx, olderThan, now, errorCode, jobTypes, closable)
}

func (s *jobStore) failUnclaimed(
	ctx context.Context, olderThan, now time.Time, errorCode string, jobTypes []string, closable func(*job.Job) bool,
) (int64, error) {
	if closable == nil {
		return 0, nil
	}
	query := s.db.WithContext(ctx).
		Where("status = ? AND attempts = 0 AND heartbeat_at IS NULL AND (stage IS NULL OR stage = '') AND created_at < ?",
			string(job.StatusQueued), olderThan)
	if len(jobTypes) > 0 {
		query = query.Where("job_type IN ?", jobTypes)
	}
	var rows []jobModel
	if err := query.Order("created_at ASC").Limit(maxUnclaimedCloseScan).Find(&rows).Error; err != nil {
		return 0, err
	}
	var failed int64
	for i := range rows {
		candidate := rows[i].toDomain()
		if !closable(candidate) {
			continue
		}
		result := s.db.WithContext(ctx).Model(&jobModel{}).
			Where("id = ? AND status = ? AND attempts = 0 AND heartbeat_at IS NULL AND created_at < ? AND (stage IS NULL OR stage = '')",
				candidate.ID, string(job.StatusQueued), olderThan).
			Updates(map[string]any{
				"status":        string(job.StatusFailed),
				"error_code":    errorCode,
				"error_message": "queued request was never claimed; closed by reconcile",
				"completed_at":  now,
				"updated_at":    now,
			})
		if result.Error != nil {
			return failed, result.Error
		}
		failed += result.RowsAffected
	}
	return failed, nil
}

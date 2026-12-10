package storage

import (
	"context"
	"errors"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrCoachJobRetry = errors.New("invalid coach plan job retry")

type coachPlanJobRelease struct {
	JobID      string   `gorm:"primaryKey;type:char(36)"`
	Job        jobModel `gorm:"foreignKey:JobID;references:ID;constraint:OnDelete:CASCADE"`
	Generation string   `gorm:"type:varbinary(80);not null"`
	ReleaseID  *string  `gorm:"type:char(36);index"`
	CreatedAt  time.Time
}

type internalJobCreator struct {
	db         *gorm.DB
	generation string
}

func (s *Store) InternalJobCreator(generation string) *internalJobCreator {
	return &internalJobCreator{db: s.db, generation: generation}
}

func isCoachPlanJob(jobType string) bool {
	switch jobType {
	case MasterPlanJobType, "generate_rolling_block", "generate_adjustment", "generate_maintenance":
		return true
	default:
		return false
	}
}

func (s *internalJobCreator) Create(ctx context.Context, j *job.Job) error {
	if s.generation != "" && isCoachPlanJob(j.Type) {
		return s.createPlanJob(ctx, j)
	}
	return (&jobStore{db: s.db}).Create(ctx, j)
}

func (s *internalJobCreator) CreateRetry(ctx context.Context, j *job.Job, priorID string) error {
	if !isCoachPlanJob(j.Type) {
		return ErrCoachJobRetry
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		jobs := &jobStore{db: tx}
		prior, err := jobs.Get(ctx, priorID)
		if job.IsNotFound(err) {
			return ErrCoachJobRetry
		}
		if err != nil {
			return err
		}
		if prior.UserID != j.UserID || prior.Type != j.Type || prior.Status != job.StatusFailed || prior.InputJSON != j.InputJSON {
			return ErrCoachJobRetry
		}
		if err := jobs.Create(ctx, j); err != nil {
			return err
		}

		var pin coachPlanJobRelease
		err = tx.First(&pin, "job_id = ?", priorID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return tx.Create(&coachPlanJobRelease{JobID: j.ID, Generation: pin.Generation, ReleaseID: pin.ReleaseID, CreatedAt: j.CreatedAt}).Error
	})
}

func (s *internalJobCreator) createPlanJob(ctx context.Context, j *job.Job) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := (&jobStore{db: tx}).Create(ctx, j); err != nil {
			return err
		}
		var active coachSkillActive
		err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&active, "generation = ?", s.generation).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		return tx.Create(&coachPlanJobRelease{JobID: j.ID, Generation: s.generation, ReleaseID: active.ReleaseID, CreatedAt: j.CreatedAt}).Error
	})
}

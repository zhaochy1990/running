package storage

import (
	"context"
	"errors"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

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

func (s *internalJobCreator) Create(ctx context.Context, j *job.Job) error {
	if s.generation != "" {
		switch j.Type {
		case MasterPlanJobType, "generate_rolling_block", "generate_adjustment", "generate_maintenance":
			return s.createPlanJob(ctx, j)
		}
	}
	return (&jobStore{db: s.db}).Create(ctx, j)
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

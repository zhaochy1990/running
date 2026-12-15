package storage

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

const GatewaySkillTrialEntryPoint = "skill_trial"

type GatewaySkillTrial struct {
	ID            string          `gorm:"size:36;primaryKey"`
	TokenDigest   string          `gorm:"size:64;not null"`
	ActorID       string          `gorm:"size:191;not null"`
	AthleteID     string          `gorm:"size:36;not null"`
	AsOf          string          `gorm:"size:10;not null"`
	SkillID       string          `gorm:"size:64;not null"`
	SkillVersion  uint64          `gorm:"not null"`
	DraftRevision uint64          `gorm:"not null"`
	Digest        string          `gorm:"size:64;not null"`
	SourceVersion uint64          `gorm:"not null"`
	ToolVersions  json.RawMessage `gorm:"type:json;not null"`
	PackTools     json.RawMessage `gorm:"type:json"`
	SkillRefs     json.RawMessage `gorm:"type:json"`
	UsedCalls     int             `gorm:"not null"`
	StartedAt     time.Time       `gorm:"not null"`
	ExpiresAt     time.Time       `gorm:"index;not null"`
	FinishedAt    *time.Time
}

func (s *Store) StartGatewaySkillTrial(ctx context.Context, trial GatewaySkillTrial) error {
	return s.db.WithContext(ctx).Create(&trial).Error
}

func skillTrialScope(db *gorm.DB, id, digest string, now time.Time) *gorm.DB {
	return db.Where("id = ? AND token_digest = ? AND finished_at IS NULL AND expires_at > ?", id, digest, now)
}

func (s *Store) ActiveGatewaySkillTrial(ctx context.Context, id, digest string) (GatewaySkillTrial, error) {
	var trial GatewaySkillTrial
	err := skillTrialScope(s.db.WithContext(ctx), id, digest, time.Now().UTC()).Take(&trial).Error
	return trial, gatewayLookupError(err)
}

func (s *Store) ClaimGatewaySkillTrialCall(ctx context.Context, id, digest string, limit int) (bool, error) {
	update := skillTrialScope(s.db.WithContext(ctx).Model(&GatewaySkillTrial{}), id, digest, time.Now().UTC()).
		Where("used_calls < ?", limit).UpdateColumn("used_calls", gorm.Expr("used_calls + 1"))
	return update.RowsAffected == 1, update.Error
}

func (s *Store) FinishGatewaySkillTrial(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Model(&GatewaySkillTrial{}).Where("id = ?", id).
		Updates(map[string]any{"finished_at": time.Now().UTC(), "token_digest": ""}).Error
}

func (s *Store) GatewaySkillTrialCalls(ctx context.Context, trialID string) ([]GatewayCall, error) {
	calls := []GatewayCall{}
	err := s.db.WithContext(ctx).Where("entry_point = ? AND turn_id = ?", GatewaySkillTrialEntryPoint, trialID).
		Order("started_at ASC, id ASC").Find(&calls).Error
	return calls, err
}

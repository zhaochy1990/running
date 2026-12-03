package storage

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const firstWatchBindingRewardPoints = 5

var (
	ErrWatchBindingPersistence   = errors.New("storage: could not complete watch binding")
	errWatchBindingAccountErased = errors.New("storage: watch binding account erased")
)

type FirstWatchBinding struct {
	UserID   string    `gorm:"column:user_id;type:char(36);primaryKey"`
	EventID  string    `gorm:"column:event_id;type:char(36);not null;uniqueIndex"`
	Provider string    `gorm:"column:provider;type:varchar(32);not null"`
	BoundAt  time.Time `gorm:"column:bound_at;type:datetime(6);not null"`
}

func (FirstWatchBinding) TableName() string { return "first_watch_bindings" }

func settleFirstWatchBinding(tx *gorm.DB, uid, provider string, now time.Time) error {
	var existing FirstWatchBinding
	err := tx.Select("user_id").Where("user_id = ?", uid).Take(&existing).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	binding := FirstWatchBinding{UserID: uid, EventID: uuid.NewString(), Provider: provider, BoundAt: now}
	if err := tx.Create(&binding).Error; err != nil {
		return err
	}
	remark := "首次绑表奖励"
	ledger := PointTransaction{
		ID: uuid.NewString(), UserID: uid, Type: PointTypeEarnWatchBind,
		Amount: firstWatchBindingRewardPoints, Ref: binding.EventID, Remark: &remark, CreatedAt: binding.BoundAt,
	}
	if err := tx.Create(&ledger).Error; err != nil {
		return err
	}
	return addPointBalance(tx, uid, firstWatchBindingRewardPoints, now)
}

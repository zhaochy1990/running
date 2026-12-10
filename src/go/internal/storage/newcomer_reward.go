package storage

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"gorm.io/gorm"
)

func newcomerRewardLedger(tx *gorm.DB, userID, rewardType string) (*PointTransaction, error) {
	var ledger PointTransaction
	err := tx.Where("user_id = ? AND type = ?", userID, rewardType).Take(&ledger).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &ledger, err
}

func awardNewcomerReward(tx *gorm.DB, ledger PointTransaction, now time.Time) (*PointTransaction, error) {
	existing, err := newcomerRewardLedger(tx, ledger.UserID, ledger.Type)
	if err != nil || existing != nil {
		return existing, err
	}
	ledger.ID = uuid.NewString()
	if err := tx.Create(&ledger).Error; err != nil {
		return nil, err
	}
	if err := addPointBalance(tx, ledger.UserID, ledger.Amount, now); err != nil {
		return nil, err
	}
	return &ledger, nil
}

package storage

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const registrationRewardPoints = 5

var ErrRegistrationEventConflict = errors.New("registration event already belongs to another account")

type RegistrationReceipt struct {
	UserID          string    `gorm:"column:user_id;type:char(36);primaryKey"`
	EventID         string    `gorm:"column:event_id;type:char(36);not null;uniqueIndex"`
	RegisteredAt    time.Time `gorm:"column:registered_at;type:datetime(6);not null"`
	InvitationToken string    `gorm:"column:invitation_token;type:mediumtext"`
}

func (RegistrationReceipt) TableName() string { return "registration_receipts" }

func (s *Store) SettleRegistrationReceipt(ctx context.Context, receipt RegistrationReceipt) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		fence, err := lockAccountWrites(tx, receipt.UserID)
		if err != nil || fence.Erased {
			return err
		}

		var owners []string
		if err := tx.Model(&RegistrationReceipt{}).
			Where("user_id = ? OR event_id = ?", receipt.UserID, receipt.EventID).
			Pluck("user_id", &owners).Error; err != nil {
			return err
		}
		for _, owner := range owners {
			if owner != receipt.UserID {
				return ErrRegistrationEventConflict
			}
		}
		if len(owners) > 0 {
			return nil
		}
		if err := tx.Create(&receipt).Error; err != nil {
			if number, ok := mysqlErrNo(err); ok && number == 1062 {
				return ErrRegistrationEventConflict
			}
			return err
		}

		remark := "注册奖励"
		ledger := PointTransaction{
			ID: uuid.NewString(), UserID: receipt.UserID, Type: PointTypeEarnRegister,
			Amount: registrationRewardPoints, Ref: receipt.EventID, Remark: &remark, CreatedAt: receipt.RegisteredAt,
		}
		if err := tx.Create(&ledger).Error; err != nil {
			return err
		}
		return addPointBalance(tx, receipt.UserID, registrationRewardPoints, time.Now().UTC())
	})
}

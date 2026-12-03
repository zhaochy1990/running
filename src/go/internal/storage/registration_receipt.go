package storage

import (
	"context"
	"errors"
	"slices"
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
	inviterID, err := s.registrationInviter(ctx, receipt)
	if err != nil {
		return err
	}
	receipt.InvitationToken = ""
	subjects := []string{receipt.UserID}
	if inviterID != "" {
		subjects = append(subjects, inviterID)
		slices.Sort(subjects)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, subject := range subjects {
			fence, err := lockAccountWrites(tx, subject)
			if err != nil {
				return err
			}
			if fence.Erased {
				if subject == receipt.UserID {
					return nil
				}
				inviterID = ""
			}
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
		now := time.Now().UTC()
		if err := addPointBalance(tx, receipt.UserID, registrationRewardPoints, now); err != nil {
			return err
		}
		if inviterID != "" {
			return settleFriendInvitation(tx, receipt.UserID, inviterID, receipt.RegisteredAt, now)
		}
		return nil
	})
}

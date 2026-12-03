package storage

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
)

func (s *Store) applyNewcomerBackfill(ctx context.Context, report *NewcomerBackfillReport) error {
	db := s.db.WithContext(ctx)
	ids, err := report.candidates(db)
	if err != nil {
		return err
	}
	eligibleAccountQuery := report.Options.authAccountsQuery() + " AND u.id = ? FOR SHARE OF u"
	for _, id := range ids {
		row := excludedNewcomerBackfillRow(id)
		err := db.Transaction(func(tx *gorm.DB) error {
			fence, err := lockAccountWrites(tx, id)
			if err != nil || fence.Erased {
				return err
			}

			var eligibleID string
			if err := tx.Raw(eligibleAccountQuery, report.Options.Before, id).Scan(&eligibleID).Error; err != nil {
				return err
			}
			if eligibleID == "" {
				return nil
			}
			row, err = readNewcomerBackfillRow(tx, id)
			if err != nil {
				return err
			}

			now := time.Now().UTC()
			ref := "historical_backfill:" + report.Options.BatchID
			for _, reward := range []struct {
				kind, title string
				tier        *NewcomerBackfillTier
			}{
				{PointTypeEarnRegister, "注册奖励", &row.Register},
				{PointTypeEarnWatchBind, "首次绑表奖励", &row.Watch},
			} {
				if reward.tier.Status != "eligible" {
					continue
				}
				remark := reward.title + "（历史补发）"
				ledger, err := awardNewcomerReward(tx, PointTransaction{
					UserID: id, Type: reward.kind, Amount: reward.tier.Points,
					Ref: ref, Remark: &remark, CreatedAt: now,
				}, now)
				if err != nil {
					return err
				}
				reward.tier.Status = "awarded"
				reward.tier.LedgerID, reward.tier.Ref = ledger.ID, ledger.Ref
			}
			return row.readBalance(tx)
		})
		if err != nil {
			report.HasMore = true
			return fmt.Errorf("apply account %s: %w", id, err)
		}
		report.record(row)
	}
	return nil
}

func excludedNewcomerBackfillRow(userID string) NewcomerBackfillRow {
	return NewcomerBackfillRow{
		UserID: userID, Register: NewcomerBackfillTier{Status: "excluded"},
		Watch: NewcomerBackfillTier{Status: "excluded"},
	}
}

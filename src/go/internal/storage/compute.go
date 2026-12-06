// compute.go adds the onboarding-compute persistence surface to Store: upserting
// the running-calibration snapshot and replacing the personal-bests set. These
// are the write side of the onboarding_compute handler (ADR 0015); reads for the
// compute inputs live alongside the watch readers.
package storage

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type CalibrationPublication struct {
	Snapshot  *RunningCalibrationSnapshot
	PaceZones []RunningCalibrationPaceZone
	HRZones   []RunningCalibrationHRZone
}

// UpsertRunningCalibrationSnapshot writes one calibration snapshot, upserting on
// the unique (user_id, as_of_date, algorithm_version, algorithm_revision) key,
// and returns its row id (needed later to link daily_training_load.calibration_id).
// A recompute for the same as_of_date + version + revision overwrites in place;
// a different algorithm_revision is a distinct row and never touches the
// historical v4 identity (#995).
func (s *Store) UpsertRunningCalibrationSnapshot(ctx context.Context, snap *RunningCalibrationSnapshot) (uint64, error) {
	uid, err := canonicalUserID(snap.UserID)
	if err != nil {
		return 0, err
	}
	snap.UserID = uid
	if snap.ComputedAt.IsZero() {
		snap.ComputedAt = time.Now().UTC()
	}
	rows := []RunningCalibrationSnapshot{*snap}
	if err := upsertCalibrationSnapshots(s.db.WithContext(ctx), rows); err != nil {
		return 0, err
	}
	snap.ID = rows[0].ID
	if snap.ID != 0 {
		return snap.ID, nil
	}
	// Update path: MySQL's ON DUPLICATE KEY UPDATE does not repopulate the id,
	// so read it back by the unique key.
	stored, err := calibrationSnapshotsByDay(s.db.WithContext(ctx), *snap, []string{snap.AsOfDate})
	if err != nil {
		return 0, err
	}
	row, ok := stored[snap.AsOfDate]
	if !ok {
		return 0, gorm.ErrRecordNotFound
	}
	return row.ID, nil
}

func upsertCalibrationSnapshots(db *gorm.DB, snapshots []RunningCalibrationSnapshot) error {
	return db.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(&snapshots, 100).Error
}

func calibrationSnapshotsByDay(db *gorm.DB, identity RunningCalibrationSnapshot, days []string) (map[string]RunningCalibrationSnapshot, error) {
	var rows []RunningCalibrationSnapshot
	if err := db.Select("id", "as_of_date", "source_json").
		Where("user_id = ? AND algorithm_version = ? AND algorithm_revision = ? AND as_of_date IN ?",
			identity.UserID, identity.AlgorithmVersion, identity.AlgorithmRevision, days).
		Order("as_of_date, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]RunningCalibrationSnapshot, len(rows))
	for _, row := range rows {
		out[row.AsOfDate] = row
	}
	return out, nil
}

// ReplaceActivityTrainingLoad upserts per-activity load rows (on user_id,label_id).
func (s *Store) ReplaceActivityTrainingLoad(ctx context.Context, userID string, rows []ActivityTrainingLoad) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range rows {
		rows[i].UserID = uid
		if rows[i].ComputedAt.IsZero() {
			rows[i].ComputedAt = now
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.
			Clauses(clause.OnConflict{UpdateAll: true}).
			CreateInBatches(&rows, 200).Error
	})
}

// ReplaceDailyTrainingLoad upserts daily PMC rows (on user_id,date).
func (s *Store) ReplaceDailyTrainingLoad(ctx context.Context, userID string, rows []DailyTrainingLoad) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range rows {
		rows[i].UserID = uid
		if rows[i].ComputedAt.IsZero() {
			rows[i].ComputedAt = now
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.
			Clauses(clause.OnConflict{UpdateAll: true}).
			CreateInBatches(&rows, 200).Error
	})
}

// ReplaceCalibrationZones replaces the zone rows for one snapshot across the two
// split tables (delete by snapshot_id then insert), mirroring the Python
// _save_zones DELETE+INSERT but with pace and heart-rate zones stored apart.
func (s *Store) ReplaceCalibrationZones(ctx context.Context, userID string, snapshotID uint64, paceZones []RunningCalibrationPaceZone, hrZones []RunningCalibrationHRZone) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	for i := range paceZones {
		paceZones[i].UserID = uid
		paceZones[i].SnapshotID = snapshotID
	}
	for i := range hrZones {
		hrZones[i].UserID = uid
		hrZones[i].SnapshotID = snapshotID
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return replaceCalibrationZones(tx, uid, []uint64{snapshotID}, paceZones, hrZones)
	})
}

func replaceCalibrationZones(db *gorm.DB, uid string, snapshotIDs []uint64, paceZones []RunningCalibrationPaceZone, hrZones []RunningCalibrationHRZone) error {
	if err := db.Where("user_id = ? AND snapshot_id IN ?", uid, snapshotIDs).Delete(&RunningCalibrationPaceZone{}).Error; err != nil {
		return err
	}
	if err := db.Where("user_id = ? AND snapshot_id IN ?", uid, snapshotIDs).Delete(&RunningCalibrationHRZone{}).Error; err != nil {
		return err
	}
	if len(paceZones) > 0 {
		if err := db.CreateInBatches(&paceZones, 100).Error; err != nil {
			return err
		}
	}
	if len(hrZones) > 0 {
		if err := db.CreateInBatches(&hrZones, 100).Error; err != nil {
			return err
		}
	}
	return nil
}

// ReplaceActivityZones replaces one activity's STRIDE-calibrated zone rows in a
// transaction (delete-then-insert), mirroring the Python post-sync handler which
// clears `zones` before reinserting so a recompute never leaves stale rows. The
// unique (user_id, label_id, zone_type, zone_index) index guarantees each zone
// appears once.
func (s *Store) ReplaceActivityZones(ctx context.Context, userID, labelID string, rows []ActivityZone) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].UserID = uid
		rows[i].LabelID = labelID
	}
	return s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ? AND label_id = ?", uid, labelID).
			Delete(&ActivityZone{}).Error; err != nil {
			return err
		}
		if len(rows) > 0 {
			if err := tx.CreateInBatches(&rows, 100).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplacePersonalBests replaces a user's entire personal-bests set in one
// transaction (delete-then-insert), mirroring Python persist_personal_bests
// which rewrites the cached PB table wholesale.
func (s *Store) ReplacePersonalBests(ctx context.Context, userID string, pbs []PersonalBest) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for i := range pbs {
		pbs[i].UserID = uid
		if pbs[i].UpdatedAt.IsZero() {
			pbs[i].UpdatedAt = now
		}
	}
	return s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ?", uid).Delete(&PersonalBest{}).Error; err != nil {
			return err
		}
		if len(pbs) == 0 {
			return nil
		}
		return tx.CreateInBatches(&pbs, 100).Error
	})
}

// UpsertPersonalBests upserts the given PB rows on their (user_id, distance) key
// WITHOUT deleting the others — the incremental compute's counterpart to
// ReplacePersonalBests. It writes only the distances a new activity improved,
// leaving every untouched distance's existing best in place.
func (s *Store) UpsertPersonalBests(ctx context.Context, userID string, pbs []PersonalBest) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	if len(pbs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for i := range pbs {
		pbs[i].UserID = uid
		if pbs[i].UpdatedAt.IsZero() {
			pbs[i].UpdatedAt = now
		}
	}
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.
			Clauses(clause.OnConflict{UpdateAll: true}).
			CreateInBatches(&pbs, 100).Error
	})
}

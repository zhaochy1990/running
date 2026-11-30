package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Rebuildable, user-scoped v3 evidence. The authoritative activities select
// membership and order; a cache row can never introduce an activity.
type V3CalibrationEvidence struct {
	UserID      string `gorm:"type:char(36);primaryKey"`
	LabelID     string `gorm:"type:varchar(191);primaryKey"`
	InputHash   []byte `gorm:"type:binary(32);not null"`
	Payload     []byte `gorm:"type:longblob;not null"`
	ActivityDay string `gorm:"type:date;not null"`
	// A concurrent account/activity deletion must also erase derived evidence.
	Activity *Activity `gorm:"belongsTo:Activity;foreignKey:UserID,LabelID;references:UserID,LabelID;constraint:OnDelete:CASCADE"`
}

func (V3CalibrationEvidence) TableName() string { return "running_calibration_v3_evidence" }

type v3InputRow struct {
	Activity           `gorm:"embedded"`
	LastLap            uint64
	InputHash, Payload []byte
}

// Changed laps are replaced with fresh IDs; identical re-deliveries keep their
// IDs (replaceActivityLaps, shared by both watch writers). Their MAX(id) detects a lap-only replacement,
// including a transition to an empty collection. Other source fields and the
// verified blob identity are taken from the same repeatable-read view.
func (r *v3InputRow) signature(format int) ([]byte, error) {
	// Older partial pointers can be read, but the blob's contents have no
	// authoritative revision to key persistent reuse on.
	if r.TsBlobKey != nil && *r.TsBlobKey != "" && (r.TsSHA256 == nil || *r.TsSHA256 == "") {
		return nil, nil
	}
	raw, err := json.Marshal([]any{
		format, r.LabelID, r.Date, r.Sport, r.SportType,
		r.DistanceM, r.DurationS, r.AvgHR, r.MaxHR, r.AvgPower,
		r.TsBlobKey, r.TsPointCount, r.TsSHA256, r.LastLap,
	})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

type V3EvidenceVisitor struct {
	Running func(Activity) bool
	// Return false for a miss or an unreadable/obsolete payload.
	Reuse func(Activity, []byte) bool
	Build func(Activity, []TimeseriesPoint, []Lap) ([]byte, error)
}

func selectV3InputRows(db *gorm.DB, uid string, start, end time.Time) ([]v3InputRow, error) {
	var rows []v3InputRow
	// Keep the order (including same-day ties) of ActivitiesInWindow.
	err := db.Table("activities AS a").
		Select(`a.label_id, a.date, a.sport, a.sport_type, a.distance_m, a.duration_s,
                    a.avg_hr, a.max_hr, a.avg_power, a.ts_blob_key, a.ts_point_count, a.ts_sha256,
                    COALESCE((SELECT MAX(l.id) FROM laps l
                              WHERE l.user_id=a.user_id AND l.label_id=a.label_id), 0) AS last_lap,
                    c.input_hash, c.payload`).
		Joins("LEFT JOIN running_calibration_v3_evidence c ON c.user_id=a.user_id AND c.label_id=a.label_id").
		Where("a.user_id=? AND DATE(a.date + INTERVAL 8 HOUR) BETWEEN ? AND ?", uid, start.Format("2006-01-02"), end.Format("2006-01-02")).
		Order("a.date,a.label_id").Scan(&rows).Error
	return rows, err
}

func ensureV3Evidence(ctx context.Context, view *Store, uid string, r *v3InputRow, format int, visit V3EvidenceVisitor) (*V3CalibrationEvidence, error) {
	if !visit.Running(r.Activity) {
		return nil, nil
	}
	sig, err := r.signature(format)
	if err != nil {
		return nil, err
	}
	if sig != nil && bytes.Equal(sig, r.InputHash) && visit.Reuse(r.Activity, r.Payload) {
		return nil, nil
	}
	points, err := view.ActivityTimeseries(ctx, uid, r.LabelID)
	if err != nil {
		return nil, err
	}
	laps, err := view.ActivityLaps(ctx, uid, r.LabelID)
	if err != nil {
		return nil, err
	}
	payload, err := visit.Build(r.Activity, points, laps)
	if err != nil {
		return nil, err
	}
	if sig == nil {
		return nil, nil
	}
	cache := V3CalibrationEvidence{UserID: uid, LabelID: r.LabelID, ActivityDay: timefmt.ShanghaiDayStr(r.Date), InputHash: sig, Payload: payload}
	return &cache, nil
}

func visitV3Evidence(ctx context.Context, tx *gorm.DB, view *Store, uid string, start, end time.Time, format int, visit V3EvidenceVisitor) error {
	rows, err := selectV3InputRows(tx, uid, start, end)
	if err != nil {
		return err
	}
	var fresh []V3CalibrationEvidence
	for i := range rows {
		cache, err := ensureV3Evidence(ctx, view, uid, &rows[i], format, visit)
		if err != nil {
			return err
		}
		if cache != nil {
			fresh = append(fresh, *cache)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(&fresh, 100).Error
}

func (s *Store) VisitV3CalibrationEvidence(ctx context.Context, user string, start, end time.Time, format int, visit V3EvidenceVisitor) error {
	uid, err := canonicalUserID(user)
	if err != nil {
		return err
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return visitV3Evidence(ctx, tx, &Store{db: tx, tsBlob: s.tsBlob, tsCache: s.tsCache}, uid, start, end, format, visit)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return fmt.Errorf("v3 evidence range: %w", err)
	}
	return nil
}

func v3EvidenceRetentionFloor(db *gorm.DB, uid, own string) (string, error) {
	if !db.Migrator().HasTable(&HistoricalRecomputeRun{}) {
		return own, nil
	}
	var earliest *string
	err := db.Raw("SELECT DATE_FORMAT(MIN(DATE_SUB(target_from_day, INTERVAL ? DAY)), '%Y-%m-%d') FROM historical_recompute_runs WHERE user_id = ? AND state IN ?",
		HistoricalRecomputeEvidenceDays, uid, []string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).Scan(&earliest).Error
	if err != nil {
		return "", fmt.Errorf("v3 evidence retention floor: %w", err)
	}
	if earliest != nil && *earliest != "" && *earliest < own {
		return *earliest, nil
	}
	return own, nil
}

func (s *Store) VisitV3CalibrationWindow(ctx context.Context, user string, start, end time.Time, format int, visit V3EvidenceVisitor) ([]DailyHealth, error) {
	uid, err := canonicalUserID(user)
	if err != nil {
		return nil, err
	}
	var health []DailyHealth
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := visitV3Evidence(ctx, tx, &Store{db: tx, tsBlob: s.tsBlob, tsCache: s.tsCache}, uid, start, end, format, visit); err != nil {
			return err
		}
		floor, err := v3EvidenceRetentionFloor(tx, uid, start.Format("2006-01-02"))
		if err != nil {
			return err
		}
		if err := tx.Where("user_id=? AND activity_day < ?", uid, floor).Delete(&V3CalibrationEvidence{}).Error; err != nil {
			return err
		}
		// The legacy reader admits both YYYYMMDD and YYYY-MM-DD health dates.
		// Keep noncanonical rows for the full-path parser (including padded dates).
		return tx.Model(&DailyHealth{}).Select("date,rhr").
			Where("user_id=? AND rhr IS NOT NULL", uid).
			Where("(REPLACE(date, '-', '') BETWEEN ? AND ? OR date NOT REGEXP '^[0-9]{4}-?[0-9]{2}-?[0-9]{2}$')",
				calibration.V3RestingHRStart(end).Format("20060102"), end.Format("20060102")).
			Scan(&health).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("v3 evidence window: %w", err)
	}
	return health, nil
}

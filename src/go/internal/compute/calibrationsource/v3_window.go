package calibrationsource

import (
	"context"
	"slices"
	"time"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

const v3EvidencePrefetchDays = 31

type V3EvidenceSource interface {
	VisitV3CalibrationEvidence(ctx context.Context, user string, start, end time.Time, format int, visit storage.V3EvidenceVisitor) error
	DailyHealthWithRHR(ctx context.Context, userID string) ([]storage.DailyHealth, error)
}

type V3EvidenceRow struct {
	Day      time.Time
	LabelID  string
	Evidence calibration.V3ActivityEvidence
	Reused   bool
}

func EvidenceOf(rows []V3EvidenceRow) []calibration.V3ActivityEvidence {
	out := make([]calibration.V3ActivityEvidence, len(rows))
	for i := range rows {
		out[i] = rows[i].Evidence
	}
	return out
}

type V3RollingEvidence struct {
	source        V3EvidenceSource
	user          string
	lookbackDays  int
	lastDay       time.Time
	health        []calibration.HealthRow
	rows          []V3EvidenceRow
	loadedThrough time.Time
	Reused        int
	Built         int
}

func NewV3RollingEvidence(ctx context.Context, source V3EvidenceSource, user string, lookbackDays int, lastDay time.Time) (*V3RollingEvidence, error) {
	healthRows, err := source.DailyHealthWithRHR(ctx, user)
	if err != nil {
		return nil, err
	}
	return &V3RollingEvidence{source: source, user: user, lookbackDays: lookbackDays, lastDay: lastDay, health: mapHealth(healthRows)}, nil
}

func (w *V3RollingEvidence) Health() []calibration.HealthRow {
	return w.health
}

func (w *V3RollingEvidence) Day(ctx context.Context, day time.Time) ([]V3EvidenceRow, error) {
	var err error
	switch {
	case w.loadedThrough.IsZero():
		err = w.load(ctx, day.AddDate(0, 0, -w.lookbackDays), w.lookahead(day))
	case day.After(w.loadedThrough):
		err = w.load(ctx, w.loadedThrough.AddDate(0, 0, 1), w.lookahead(day))
	}
	if err != nil {
		return nil, err
	}
	expiry := day.AddDate(0, 0, -w.lookbackDays)
	first, _ := slices.BinarySearchFunc(w.rows, expiry, func(r V3EvidenceRow, t time.Time) int { return r.Day.Compare(t) })
	w.rows = append(w.rows[:0], w.rows[first:]...)
	end, _ := slices.BinarySearchFunc(w.rows, day, func(r V3EvidenceRow, t time.Time) int {
		if r.Day.After(t) {
			return 1
		}
		return -1
	})
	return w.rows[:end], nil
}

func (w *V3RollingEvidence) lookahead(day time.Time) time.Time {
	end := day.AddDate(0, 0, v3EvidencePrefetchDays)
	if end.After(w.lastDay) {
		return w.lastDay
	}
	return end
}

func (w *V3RollingEvidence) load(ctx context.Context, start, end time.Time) error {
	if start.After(end) {
		return nil
	}
	err := w.source.VisitV3CalibrationEvidence(ctx, w.user, start, end, calibration.V3EvidenceVersion, v3EvidenceVisitor(w.add))
	if err != nil {
		return err
	}
	w.loadedThrough = end
	return nil
}

func (w *V3RollingEvidence) add(a storage.Activity, evidence calibration.V3ActivityEvidence, reused bool) {
	w.rows = append(w.rows, V3EvidenceRow{Day: timefmt.ShanghaiDay(a.Date), LabelID: a.LabelID, Evidence: evidence, Reused: reused})
	if reused {
		w.Reused++
	} else {
		w.Built++
	}
}

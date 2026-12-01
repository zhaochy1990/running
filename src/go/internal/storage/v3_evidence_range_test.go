package storage

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/tsstore"
)

type v3CountingBlobStore struct {
	tsstore.Store
	gets int
	keys map[string]struct{}
}

func (c *v3CountingBlobStore) Get(ctx context.Context, key string) ([]byte, error) {
	payload, err := c.Store.Get(ctx, key)
	if err == nil {
		c.gets++
		c.keys[key] = struct{}{}
	}
	return payload, err
}

func newV3CountingBlobStore() *v3CountingBlobStore {
	return &v3CountingBlobStore{Store: tsstore.NewMemStore(), keys: map[string]struct{}{}}
}

type v3EvidenceVisitLog struct {
	visits []string
}

func (l *v3EvidenceVisitLog) visitor(running func(Activity) bool) V3EvidenceVisitor {
	if running == nil {
		running = func(Activity) bool { return true }
	}
	return V3EvidenceVisitor{
		Running: running,
		Reuse: func(_ Activity, raw []byte) bool {
			if len(raw) == 0 {
				return false
			}
			l.visits = append(l.visits, "reuse:"+string(raw))
			return true
		},
		Build: func(a Activity, _ []TimeseriesPoint, _ []Lap) ([]byte, error) {
			l.visits = append(l.visits, "build:"+a.LabelID)
			return []byte(a.LabelID), nil
		},
	}
}

func (l *v3EvidenceVisitLog) reset() {
	l.visits = nil
}

func sameVisits(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func v3EvidenceRows(t *testing.T, st *Store, uid string) int64 {
	t.Helper()
	var n int64
	if err := st.db.Model(&V3CalibrationEvidence{}).Where("user_id = ?", uid).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func seedV3EvidenceActivity(t *testing.T, st *Store, uid, label string, date time.Time, sport string, points int) {
	t.Helper()
	distance, seconds := 10000.0, 3000.0
	ts := make([]TimeseriesPoint, points)
	for i := range ts {
		meters, bpm := float64(i*10), 150+i%20
		ts[i] = TimeseriesPoint{Distance: &meters, HeartRate: &bpm}
	}
	if err := st.UpsertActivity(t.Context(), &Activity{
		UserID: uid, LabelID: label, Sport: &sport, SportType: 100, Date: date,
		DistanceM: &distance, DurationS: &seconds, Provider: "coros", SyncedAt: time.Now().UTC(),
	}, []Lap{{LapType: "lap", LapIndex: 0}}, ts, nil); err != nil {
		t.Fatal(err)
	}
}

func TestV3EvidenceRangeLoadReusesBuildsAndNeverPrunes(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	if err := st.AutoMigrateWatch(ctx); err != nil {
		t.Fatal(err)
	}
	blobs := newV3CountingBlobStore()
	st.SetTSBlobStore(blobs)
	uid := uuid.NewString()
	for _, table := range []string{"activities", "laps", "running_calibration_v3_evidence"} {
		addUserTableCleanup(t, st, table, uid)
	}
	day := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	shanghaiHour := func(d time.Time, hour int) time.Time { return d.Add(time.Duration(hour-8) * time.Hour) }
	seedV3EvidenceActivity(t, st, uid, "z-early", shanghaiHour(day, 1), "run_outdoor", 30)
	seedV3EvidenceActivity(t, st, uid, "a-late", shanghaiHour(day, 22), "run_outdoor", 30)
	seedV3EvidenceActivity(t, st, uid, "strength", shanghaiHour(day, 12), "strength", 30)
	seedV3EvidenceActivity(t, st, uid, "later", shanghaiHour(day.AddDate(0, 0, 40), 9), "run_outdoor", 30)

	running := func(a Activity) bool { return a.Sport != nil && *a.Sport == "run_outdoor" }
	log := &v3EvidenceVisitLog{}
	wholeWindow := []string{"build:z-early", "build:a-late", "build:later"}
	load := func(start, end time.Time) []string {
		t.Helper()
		log.reset()
		if err := st.VisitV3CalibrationEvidence(ctx, uid, start, end, 1, log.visitor(running)); err != nil {
			t.Fatal(err)
		}
		return append([]string(nil), log.visits...)
	}
	if got := load(day.AddDate(0, 0, -180), day.AddDate(0, 0, 60)); !sameVisits(got, wholeWindow) {
		t.Fatalf("cold range visits = %v, want %v", got, wholeWindow)
	}
	if blobs.gets != 3 || len(blobs.keys) != 3 {
		t.Fatalf("cold range read %d curves (%d unique), want 3", blobs.gets, len(blobs.keys))
	}
	warmWindow := []string{"reuse:z-early", "reuse:a-late", "reuse:later"}
	if got := load(day.AddDate(0, 0, -180), day.AddDate(0, 0, 60)); !sameVisits(got, warmWindow) {
		t.Fatalf("warm range visits = %v, want %v", got, warmWindow)
	}
	if blobs.gets != 3 {
		t.Fatalf("warm range read curves again: %d gets", blobs.gets)
	}
	if got := load(day.AddDate(0, 0, 40), day.AddDate(0, 0, 40)); !sameVisits(got, []string{"reuse:later"}) {
		t.Fatalf("single-day range visits = %v", got)
	}
	if got := load(day.AddDate(0, 0, 400), day.AddDate(0, 0, 400)); len(got) != 0 {
		t.Fatalf("empty range visits = %v", got)
	}
	if n := v3EvidenceRows(t, st, uid); n != 3 {
		t.Fatalf("a range load pruned evidence: %d rows left", n)
	}
}

func TestV3EvidenceRetentionCoversActiveHistoricalRecompute(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	for _, migrate := range []func(context.Context) error{st.AutoMigrateWatch, st.AutoMigrateHistoricalRecompute} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	uid := uuid.NewString()
	for _, table := range []string{"activities", "laps", "running_calibration_v3_evidence", "historical_recompute_runs"} {
		addUserTableCleanup(t, st, table, uid)
	}
	old := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	seedV3EvidenceActivity(t, st, uid, "old-run", old.Add(2*time.Hour), "run_outdoor", 30)
	asOf := old.AddDate(0, 0, 200)
	log := &v3EvidenceVisitLog{}
	rebuild := func() {
		t.Helper()
		if _, err := st.VisitV3CalibrationWindow(ctx, uid, old, old, 1, log.visitor(nil)); err != nil {
			t.Fatal(err)
		}
	}
	dailySync := func() {
		t.Helper()
		if _, err := st.VisitV3CalibrationWindow(ctx, uid, asOf.AddDate(0, 0, -180), asOf, 1, log.visitor(nil)); err != nil {
			t.Fatal(err)
		}
	}
	activeRun := func(targetFrom time.Time) *HistoricalRecomputeRun {
		t.Helper()
		claim, err := st.ClaimOrCreateHistoricalRecomputeRun(ctx, HistoricalRecomputeClaimSpec{
			RunID: uuid.NewString(), UserID: uid, Provider: "coros", CreatedBy: "test",
			AnalysisAsOfDay: asOf.Format("2006-01-02"), TargetFromDay: targetFrom.Format("2006-01-02"), TargetToDay: asOf.Format("2006-01-02"),
		})
		if err != nil {
			t.Fatal(err)
		}
		return claim.Run
	}

	rebuild()
	dailySync()
	if n := v3EvidenceRows(t, st, uid); n != 0 {
		t.Fatalf("daily sync kept expired evidence without an active recompute: %d rows", n)
	}

	rebuild()
	run := activeRun(old.AddDate(0, 0, 150))
	dailySync()
	if n := v3EvidenceRows(t, st, uid); n != 1 {
		t.Fatalf("daily sync pruned evidence the active recompute still reaches: %d rows", n)
	}
	if err := st.SupersedeHistoricalRecomputeRun(ctx, run.RunID, "data_revision_changed"); err != nil {
		t.Fatal(err)
	}
	dailySync()
	if n := v3EvidenceRows(t, st, uid); n != 0 {
		t.Fatalf("daily sync kept evidence after the recompute ended: %d rows", n)
	}

	rebuild()
	activeRun(old.AddDate(0, 0, 200))
	dailySync()
	if n := v3EvidenceRows(t, st, uid); n != 0 {
		t.Fatalf("a recompute that cannot reach the day still protected it: %d rows", n)
	}
}

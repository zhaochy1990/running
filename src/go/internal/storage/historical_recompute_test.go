package storage

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
)

func historicalRecomputeTestRun(t *testing.T, st *Store, uid, owner, from, to string) *HistoricalRecomputeRun {
	t.Helper()
	if err := st.AutoMigrateWatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimOrCreateHistoricalRecomputeRun(t.Context(), HistoricalRecomputeClaimSpec{
		RunID: uuid.NewString(), UserID: uid, Provider: "coros",
		AnalysisAsOfDay: to, TargetFromDay: from, TargetToDay: to,
		BindingRevision: 1, PolicyVersion: 3, InputFingerprint: "fp", DaysTotal: 3, CreatedBy: "test", JobID: owner,
	})
	if err != nil {
		t.Fatal(err)
	}
	return claim.Run
}

func historicalRecomputeTestTables(t *testing.T, st *Store, uid string) {
	t.Helper()
	addUserTableCleanup(t, st, "historical_recompute_runs", uid)
	for _, table := range []string{"running_calibration_snapshot", "running_calibration_pace_zone", "running_calibration_hr_zone"} {
		addUserTableCleanup(t, st, table, uid)
	}
	t.Cleanup(func() {
		if err := st.db.Exec("DELETE FROM historical_recompute_days WHERE run_id IN (SELECT run_id FROM historical_recompute_runs WHERE user_id = ?)", uid).Error; err != nil {
			t.Errorf("cleanup historical_recompute_days: %v", err)
		}
	})
}

func historicalRecomputePublication(uid, day string, thresholdHR *float64) HistoricalRecomputeDayPublication {
	if thresholdHR == nil {
		return HistoricalRecomputeDayPublication{Day: day, Status: HistoricalRecomputeDayUnavailable, Reason: "no_evidence"}
	}
	source := `{"schema_version":1,"state":"available","strategy":"v3","data_cutoff_day":"` + day + `"}`
	return HistoricalRecomputeDayPublication{
		Day: day, Status: HistoricalRecomputeDayReady,
		CalibrationPublication: CalibrationPublication{
			Snapshot: &RunningCalibrationSnapshot{
				UserID: uid, AsOfDate: day, AlgorithmVersion: 3, ThresholdHR: thresholdHR, ThresholdHRConfidence: "high",
				ThresholdSpeedConfidence: "none", HRMaxConfidence: "none", SpeedDurationConfidence: "none", SourceJSON: &source,
			},
			PaceZones: []RunningCalibrationPaceZone{{Name: "T", MinSpeedMps: thresholdHR, Confidence: "medium"}},
			HRZones:   []RunningCalibrationHRZone{{Name: "T", MinBpm: thresholdHR, MaxBpm: thresholdHR, Confidence: "high"}},
		},
	}
}

func TestHistoricalRecomputeBatchRollsBackEverythingWhenALateWriteFails(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	run := historicalRecomputeTestRun(t, st, uid, "job-a", "2026-06-28", "2026-06-30")
	one, two := 160.0, 161.0
	committed, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-28", &one),
	})
	if err != nil {
		t.Fatal(err)
	}
	failing := historicalRecomputePublication(uid, "2026-06-29", &two)
	failing.Reason = strings.Repeat("r", 65)
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		failing, historicalRecomputePublication(uid, "2026-06-30", &two),
	}); err == nil {
		t.Fatal("a ledger row that cannot be stored was accepted")
	}
	if ledger := historicalRecomputeLedger(t, st, run.RunID); len(ledger) != 1 || ledger["2026-06-28"] == nil {
		t.Fatalf("a failed batch left ledger rows: %v", ledger)
	}
	for _, day := range []string{"2026-06-29", "2026-06-30"} {
		if snap, err := st.LatestRunningCalibrationSnapshotForVersion(ctx, uid, 3, day); err != nil || (snap != nil && snap.AsOfDate == day) {
			t.Fatalf("day %s of the failed batch is published: %+v %v", day, snap, err)
		}
	}
	var zones, hrZones int64
	if err := st.db.Model(&RunningCalibrationPaceZone{}).Where("user_id = ?", uid).Count(&zones).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.db.Model(&RunningCalibrationHRZone{}).Where("user_id = ?", uid).Count(&hrZones).Error; err != nil {
		t.Fatal(err)
	}
	if zones != 1 || hrZones != 1 {
		t.Fatalf("zone rows after the failed batch: pace=%d hr=%d, want only the committed day's", zones, hrZones)
	}
	current, err := st.GetHistoricalRecomputeRun(ctx, run.RunID)
	if err != nil || derefString(current.CheckpointDay) != committed.CheckpointDay {
		t.Fatalf("the failed batch moved the checkpoint: %+v err=%v", current, err)
	}
}

func historicalRecomputeLedger(t *testing.T, st *Store, runID string) map[string]*HistoricalRecomputeDay {
	t.Helper()
	rows, err := st.ListHistoricalRecomputeDays(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*HistoricalRecomputeDay{}
	for _, r := range rows {
		out[r.Day] = r
	}
	return out
}

func historicalRecomputeValueRows(t *testing.T, st *Store, model any, uid string, snapshotID uint64) int64 {
	t.Helper()
	var n int64
	if err := st.db.Model(model).Where("user_id = ? AND snapshot_id = ?", uid, snapshotID).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHistoricalRecomputeBatchCommitsSnapshotsZonesAndLedgerTogether(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	run := historicalRecomputeTestRun(t, st, uid, "job-a", "2026-06-28", "2026-06-30")

	adopted, err := st.AdoptHistoricalRecomputeRun(ctx, run.RunID, "job-a")
	if err != nil {
		t.Fatal(err)
	}
	if adopted.State != HistoricalRecomputeStateRunning || adopted.ChunkSeq != 0 || derefString(adopted.LastJobID) != "job-a" {
		t.Fatalf("creator adoption = %s seq=%d job=%q", adopted.State, adopted.ChunkSeq, derefString(adopted.LastJobID))
	}

	ten, eleven := 160.0, 161.0
	out, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-28", &ten),
		historicalRecomputePublication(uid, "2026-06-29", nil),
		historicalRecomputePublication(uid, "2026-06-30", &eleven),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Days) != 3 || out.CheckpointDay != "2026-06-30" {
		t.Fatalf("batch outcome = %+v", out)
	}
	for _, d := range out.Days {
		if d.Day == "2026-06-29" {
			if d.Status != HistoricalRecomputeDayUnavailable || d.SnapshotID != nil || d.Fingerprint != "" {
				t.Fatalf("unavailable day = %+v", d)
			}
			continue
		}
		if d.SnapshotID == nil || d.Fingerprint == "" {
			t.Fatalf("snapshot day = %+v", d)
		}
		snap, err := st.LatestRunningCalibrationSnapshotForVersion(ctx, uid, 3, d.Day)
		if err != nil || snap == nil || snap.ID != *d.SnapshotID || snap.AsOfDate != d.Day {
			t.Fatalf("day %s snapshot = %+v, err=%v", d.Day, snap, err)
		}
		if calibration.ParseSource(snap.SourceJSON).Fingerprint != d.Fingerprint {
			t.Fatalf("day %s ledger fingerprint is not the persisted one", d.Day)
		}
		if pace, hr := historicalRecomputeValueRows(t, st, &RunningCalibrationPaceZone{}, uid, snap.ID),
			historicalRecomputeValueRows(t, st, &RunningCalibrationHRZone{}, uid, snap.ID); pace != 1 || hr != 1 {
			t.Fatalf("day %s zones pace=%d hr=%d", d.Day, pace, hr)
		}
	}
	if ledger := historicalRecomputeLedger(t, st, run.RunID); len(ledger) != 3 {
		t.Fatalf("ledger has %d rows", len(ledger))
	}
	current, err := st.GetHistoricalRecomputeRun(ctx, run.RunID)
	if err != nil || derefString(current.CheckpointDay) != "2026-06-30" || current.State != HistoricalRecomputeStateRunning {
		t.Fatalf("run after batch = %+v err=%v", current, err)
	}

	freeze, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-a")
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := st.ListHistoricalRecomputeDays(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]HistoricalRecomputeDay, len(ledger))
	for i, r := range ledger {
		rows[i] = *r
	}
	if freeze.State != HistoricalRecomputeStateCompletedWithGaps || freeze.BundleFingerprint == nil ||
		*freeze.BundleFingerprint != HistoricalRecomputeBundleFingerprint(rows) {
		t.Fatalf("frozen run = %+v", freeze)
	}
	if freeze.DaysTotal != 3 || freeze.DaysReady != 2 || freeze.DaysUnavailable != 1 || freeze.DaysPartial != 0 {
		t.Fatalf("frozen counts = %+v", freeze)
	}
	again, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-a")
	if err != nil || again.BundleFingerprint == nil || *again.BundleFingerprint != *freeze.BundleFingerprint {
		t.Fatalf("re-freeze = %+v err=%v", again, err)
	}
}

func TestHistoricalRecomputeBatchKeepsSettledDaysAndCheckpointForward(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	run := historicalRecomputeTestRun(t, st, uid, "job-a", "2026-06-28", "2026-06-30")
	one, two, three := 160.0, 161.0, 162.0
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-29", &one), historicalRecomputePublication(uid, "2026-06-30", &two),
	}); err != nil {
		t.Fatal(err)
	}
	settled := historicalRecomputeLedger(t, st, run.RunID)
	if len(settled) != 2 {
		t.Fatalf("ledger has %d rows", len(settled))
	}
	settledValues := map[string]float64{"2026-06-29": one, "2026-06-30": two}
	out, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-28", &three), historicalRecomputePublication(uid, "2026-06-30", &three),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Days) != 1 || out.Days[0].Day != "2026-06-28" || out.CheckpointDay != "2026-06-30" {
		t.Fatalf("overlapping batch outcome = %+v", out)
	}
	for day, row := range settled {
		snap, err := st.LatestRunningCalibrationSnapshotForVersion(ctx, uid, 3, day)
		if err != nil || snap == nil || snap.ID != *row.SnapshotID || *snap.ThresholdHR != settledValues[day] {
			t.Fatalf("settled day %s was rewritten: %+v err=%v", day, snap, err)
		}
	}
	current, err := st.GetHistoricalRecomputeRun(ctx, run.RunID)
	if err != nil || derefString(current.CheckpointDay) != "2026-06-30" {
		t.Fatalf("checkpoint regressed: %+v err=%v", current, err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-27", &three),
	}); !errors.Is(err, ErrHistoricalRecomputeDayOutsideWindow) {
		t.Fatalf("out-of-window commit err = %v", err)
	}
	if ledger := historicalRecomputeLedger(t, st, run.RunID); len(ledger) != 3 {
		t.Fatalf("out-of-window day entered the ledger: %v", ledger)
	}
}

func TestHistoricalRecomputeBatchRefusesForeignOwnerAndInactiveRun(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	run := historicalRecomputeTestRun(t, st, uid, "job-a", "2026-06-28", "2026-06-30")
	value := 160.0
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-28", &value),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-b", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-29", &value),
	}); !errors.Is(err, ErrHistoricalRecomputeNotOwner) {
		t.Fatalf("foreign commit err = %v", err)
	}
	if _, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-b"); !errors.Is(err, ErrHistoricalRecomputeNotOwner) {
		t.Fatalf("foreign freeze err = %v", err)
	}
	if ledger := historicalRecomputeLedger(t, st, run.RunID); len(ledger) != 1 {
		t.Fatalf("foreign commit wrote rows: %v", ledger)
	}

	taken, err := st.AdoptHistoricalRecomputeRun(ctx, run.RunID, "job-b")
	if err != nil {
		t.Fatal(err)
	}
	if taken.ChunkSeq != 1 || derefString(taken.LastJobID) != "job-b" {
		t.Fatalf("takeover = seq %d job %q", taken.ChunkSeq, derefString(taken.LastJobID))
	}
	if same, err := st.AdoptHistoricalRecomputeRun(ctx, run.RunID, "job-b"); err != nil || same.ChunkSeq != 1 {
		t.Fatalf("owner re-adoption bumped the generation: %+v err=%v", same, err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-30", &value),
	}); !errors.Is(err, ErrHistoricalRecomputeNotOwner) {
		t.Fatalf("previous owner commit err = %v", err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-b", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-29", &value),
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.SupersedeHistoricalRecomputeRun(ctx, run.RunID, "data_revision_changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-b", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-30", &value),
	}); !errors.Is(err, ErrHistoricalRecomputeNotActive) {
		t.Fatalf("superseded commit err = %v", err)
	}
	if frozen, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-b"); err != nil || frozen.State != HistoricalRecomputeStateSuperseded || frozen.BundleFingerprint != nil {
		t.Fatalf("superseded freeze = %+v err=%v", frozen, err)
	}
	if ledger := historicalRecomputeLedger(t, st, run.RunID); len(ledger) != 2 {
		t.Fatalf("inactive run accepted writes: %v", ledger)
	}
	if adopted, err := st.AdoptHistoricalRecomputeRun(ctx, run.RunID, "job-c"); err != nil || adopted.State != HistoricalRecomputeStateSuperseded || adopted.ChunkSeq != 1 {
		t.Fatalf("terminal adoption mutated the run: %+v err=%v", adopted, err)
	}
}

func TestHistoricalRecomputeBatchVerifiesOnlyMatchingSameDayRows(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	value, other := 160.0, 164.0
	publish := func(owner string, threshold *float64) HistoricalRecomputeDay {
		t.Helper()
		run := historicalRecomputeTestRun(t, st, uid, owner, "2026-06-28", "2026-06-28")
		out, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, owner, []HistoricalRecomputeDayPublication{
			historicalRecomputePublication(uid, "2026-06-28", threshold),
		})
		if err != nil || len(out.Days) != 1 {
			t.Fatalf("publish by %s = %+v err=%v", owner, out, err)
		}
		if _, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, owner); err != nil {
			t.Fatal(err)
		}
		return out.Days[0]
	}
	if row := publish("job-a", &value); row.VerifiedExisting {
		t.Fatalf("a day's first publication counted as verified: %+v", row)
	}
	if row := publish("job-b", &value); !row.VerifiedExisting {
		t.Fatalf("an identical same-day row was not recognized: %+v", row)
	}
	if row := publish("job-c", &other); row.VerifiedExisting {
		t.Fatalf("a changed same-day row counted as verified: %+v", row)
	}
}

func TestHistoricalRecomputeFreezeRequiresEveryTargetDay(t *testing.T) {
	st := openTestStore(t)
	if err := st.AutoMigrateHistoricalRecompute(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	uid := uuid.NewString()
	historicalRecomputeTestTables(t, st, uid)
	run := historicalRecomputeTestRun(t, st, uid, "job-a", "2026-06-28", "2026-06-30")
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-28", nil),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-a"); !errors.Is(err, ErrHistoricalRecomputeIncomplete) {
		t.Fatalf("incomplete freeze err = %v", err)
	}
	if current, err := st.GetHistoricalRecomputeRun(ctx, run.RunID); err != nil || current.State != HistoricalRecomputeStateRunning || current.BundleFingerprint != nil {
		t.Fatalf("incomplete run was frozen: %+v err=%v", current, err)
	}
	if active, err := st.LatestTerminalHistoricalRecomputeRunByUser(ctx, uid); err != nil || active != nil {
		t.Fatalf("incomplete run is consumable: %+v err=%v", active, err)
	}
	if _, err := st.CommitHistoricalRecomputeBatch(ctx, run.RunID, "job-a", []HistoricalRecomputeDayPublication{
		historicalRecomputePublication(uid, "2026-06-29", nil), historicalRecomputePublication(uid, "2026-06-30", nil),
	}); err != nil {
		t.Fatal(err)
	}
	frozen, err := st.FreezeHistoricalRecomputeRun(ctx, run.RunID, "job-a")
	if err != nil || frozen.State != HistoricalRecomputeStateCompletedWithGaps || frozen.DaysTotal != 3 || frozen.DaysUnavailable != 3 {
		t.Fatalf("complete freeze = %+v err=%v", frozen, err)
	}
}

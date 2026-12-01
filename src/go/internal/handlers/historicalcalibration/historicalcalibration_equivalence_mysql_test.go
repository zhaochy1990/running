package historicalcalibration

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/compute/watchmap"
	handlerscompute "github.com/zhaochy1990/stride/internal/handlers/compute"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/tsstore"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

type seededAthlete struct {
	Runs []string
}

func seedAthlete(t *testing.T, st *storage.Store, uid string, asOf time.Time) seededAthlete {
	t.Helper()
	ctx := t.Context()
	firstTargetDay := asOf.AddDate(0, 0, -(TargetDays - 1))
	firstWindowStart := firstTargetDay.AddDate(0, 0, -EvidenceActivityDays)
	healthFrom := firstTargetDay.AddDate(0, 0, 40)
	run, strength := "run_outdoor", "strength"
	var runs []string
	add := func(label string, day time.Time, sport string, pace, minutes float64, shape int) {
		t.Helper()
		seconds := minutes * 60
		distance := pace * seconds
		a := &storage.Activity{
			UserID: uid, LabelID: label, Sport: &sport, SportType: 100,
			Date:      day.Add(time.Duration(-6+len(label)%14) * time.Hour),
			DistanceM: fptr(distance), DurationS: fptr(seconds), AvgHR: iptr(150 + len(label)%20),
			MaxHR: iptr(178 + len(label)%12), AvgPower: iptr(215 + len(label)%40), Provider: "coros", SyncedAt: time.Now().UTC(),
		}
		var laps []storage.Lap
		var points []storage.TimeseriesPoint
		switch shape {
		case 1:
			laps = []storage.Lap{{LapIndex: 0, LapType: "lap", DurationS: fptr(seconds / 2), DistanceM: fptr(distance / 2), AvgHR: iptr(*a.AvgHR + 6)}}
		case 2:
		default:
			if shape == 3 {
				a.MaxHR = nil
			}
			base := 138.0 + float64(len(label)%9)
			for sec := 0; sec < int(seconds); sec += 60 {
				var hr *int
				if shape != 3 {
					hr = iptr(int(base + float64(sec)*0.003))
					if sec%1800 == 900 {
						hr = iptr(int(base + 24))
					}
				}
				points = append(points, storage.TimeseriesPoint{
					Timestamp: i64ptr(int64(sec)), Distance: fptr(pace * float64(sec)),
					Speed: fptr(pace + 0.04*float64(sec%7)), HeartRate: hr, Power: iptr(*a.AvgPower + sec%25),
				})
			}
		}
		if err := st.UpsertActivity(ctx, a, laps, points, nil); err != nil {
			t.Fatalf("seed %s: %v", label, err)
		}
		if sport == run && !day.Before(firstWindowStart) && !day.After(asOf) {
			runs = append(runs, label)
		}
	}
	add("edge-before-every-window", firstWindowStart.AddDate(0, 0, -1), run, 3.55, 55, 0)
	add("edge-leaves-the-window-180-days-later", healthFrom.AddDate(0, 0, 1), run, 3.55, 55, 0)
	for i := 10; i <= int(asOf.Sub(healthFrom).Hours()/24); i++ {
		day := healthFrom.AddDate(0, 0, i)
		if i%36 == 8 || i%36 == 26 {
			add(fmt.Sprintf("run-%03d", i), day, run, 3.2+float64(i%40)/20, float64(25+i%70), (i/36)%4)
		}
		if i%72 == 40 {
			add(fmt.Sprintf("gym-%03d", i), day, strength, 0, 40, 2)
		}
	}
	add("edge-opens-the-last-window", asOf.AddDate(0, 0, -EvidenceActivityDays), run, 3.9, 50, 0)
	add("as-of-day", asOf, run, 3.75, 60, 0)
	add("after-as-of-day", asOf.AddDate(0, 0, 2), run, 3.75, 60, 0)
	health := make([]storage.DailyHealth, 0, 300)
	for i := 0; i <= int(asOf.Sub(healthFrom).Hours()/24); i++ {
		if i%13 == 0 {
			continue
		}
		day := healthFrom.AddDate(0, 0, i)
		date := day.Format("2006-01-02")
		if i%17 == 0 {
			date = day.Format("20060102")
		}
		health = append(health, storage.DailyHealth{UserID: uid, Date: date, RHR: iptr(44 + (i*7)%13)})
	}
	if err := openReplayAdmin(t).db.CreateInBatches(&health, 200).Error; err != nil {
		t.Fatalf("seed health: %v", err)
	}
	return seededAthlete{Runs: runs}
}

func iptr(v int) *int       { return &v }
func i64ptr(v int64) *int64 { return &v }

type publishedDay struct {
	Snapshot   *storage.RunningCalibrationSnapshot
	Pace       []storage.RunningCalibrationPaceZone
	HR         []storage.RunningCalibrationHRZone
	SnapshotID uint64
	ComputedAt time.Time
}

type dayRecord struct {
	Day         string
	Status      string
	Reason      string
	Fingerprint string
	publishedDay
	Source calibration.SourceSummary
}

type passReport struct {
	Name           string `json:"name"`
	WallMS         int64  `json:"wall_ms"`
	CurveReads     int    `json:"curve_reads"`
	UniqueCurves   int    `json:"unique_curves"`
	QueueWaitMS    int64  `json:"queue_wait_ms"`
	EvidenceMS     int64  `json:"evidence_prep_ms"`
	ComputeMS      int64  `json:"day_compute_ms"`
	WriteMS        int64  `json:"batch_write_ms"`
	FreezeMS       int64  `json:"final_freeze_ms"`
	EvidenceReused int    `json:"evidence_reused"`
	EvidenceBuilt  int    `json:"evidence_built"`
	Batches        int    `json:"batches"`
	Bundle         string `json:"bundle_fingerprint"`
	Cache          string `json:"cache"`
}

type replayDayComparison struct {
	Day                     string `json:"day"`
	ReferenceSnapshotID     uint64 `json:"reference_snapshot_id"`
	ReferenceComputedAt     string `json:"reference_computed_at"`
	SingleWorkerSnapshotID  uint64 `json:"single_worker_snapshot_id"`
	SingleWorkerComputedAt  string `json:"single_worker_computed_at"`
	ReferenceStatus         string `json:"reference_status"`
	ReferenceReason         string `json:"reference_reason"`
	ReferenceFingerprint    string `json:"reference_fingerprint"`
	SingleWorkerStatus      string `json:"single_worker_status"`
	SingleWorkerReason      string `json:"single_worker_reason"`
	SingleWorkerFingerprint string `json:"single_worker_fingerprint"`
	SnapshotFieldsEqual     bool   `json:"snapshot_fields_equal"`
	ZonesEqual              bool   `json:"zones_equal"`
	SourceSummaryEqual      bool   `json:"source_summary_equal"`
}

type replayFile struct {
	User             string                `json:"user"`
	CodeVersion      string                `json:"code_version"`
	BindingRevision  int64                 `json:"binding_revision"`
	PolicyVersion    int                   `json:"policy_version"`
	PolicyRevision   uint64                `json:"policy_revision"`
	Reference        string                `json:"reference"`
	Resets           []string              `json:"resets"`
	AsOfDay          string                `json:"as_of_day"`
	TargetDays       int                   `json:"target_days"`
	InputFingerprint string                `json:"input_fingerprint"`
	Database         string                `json:"database"`
	CurveStore       string                `json:"curve_store"`
	Runs             []passReport          `json:"runs"`
	Days             []replayDayComparison `json:"days"`
	ColdDiff         []string              `json:"cold_diff"`
	HotDiff          []string              `json:"hot_diff"`
}

func sameBusinessFields(want, got dayRecord) (snapshot, zones, source bool) {
	if want.Snapshot == nil || got.Snapshot == nil {
		snapshot = want.Snapshot == nil && got.Snapshot == nil
	} else {
		snapshot = reflect.DeepEqual(want.Snapshot, got.Snapshot)
	}
	zones = reflect.DeepEqual(want.Pace, got.Pace) && reflect.DeepEqual(want.HR, got.HR)
	source = reflect.DeepEqual(want.Source, got.Source)
	return snapshot, zones, source
}

func replayDays(reference, singleWorker map[string]dayRecord) []replayDayComparison {
	out := make([]replayDayComparison, 0, len(reference))
	for _, day := range sortedKeys(reference) {
		w, g := reference[day], singleWorker[day]
		snapshot, zones, source := sameBusinessFields(w, g)
		out = append(out, replayDayComparison{
			Day:                 day,
			ReferenceSnapshotID: w.SnapshotID, ReferenceComputedAt: w.ComputedAt.UTC().Format(time.RFC3339Nano),
			SingleWorkerSnapshotID: g.SnapshotID, SingleWorkerComputedAt: g.ComputedAt.UTC().Format(time.RFC3339Nano),
			ReferenceStatus: w.Status, ReferenceReason: w.Reason, ReferenceFingerprint: w.Fingerprint,
			SingleWorkerStatus: g.Status, SingleWorkerReason: g.Reason, SingleWorkerFingerprint: g.Fingerprint,
			SnapshotFieldsEqual: snapshot, ZonesEqual: zones, SourceSummaryEqual: source,
		})
	}
	return out
}

func codeVersion() string {
	if v := os.Getenv("STRIDE_T07_REPLAY_CODE_VERSION"); v != "" {
		return v
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	var revision, stamped string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.time":
			stamped = setting.Value
		}
	}
	if revision == "" {
		return "unknown"
	}
	return revision + " " + stamped
}

func writeReplayFile(t *testing.T, report replayFile) string {
	t.Helper()
	dir := os.Getenv("STRIDE_T07_REPLAY_REPORT_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fmt.Sprintf("t07-replay-%s-%s.json", report.User, report.AsOfDay))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readPublishedDay(t *testing.T, st *storage.Store, uid, day string) publishedDay {
	t.Helper()
	ctx := t.Context()
	snap, err := st.LatestRunningCalibrationSnapshotForVersion(ctx, uid, 3, day)
	if err != nil || snap == nil || snap.AsOfDate != day {
		return publishedDay{}
	}
	bundle, err := st.ReadEffectiveRunningCalibration(ctx, uid, day, storage.CalibrationActive)
	if err != nil || bundle.Snapshot == nil || bundle.Snapshot.ID != snap.ID {
		t.Fatalf("day %s: zones of snapshot %d are not readable together: %+v %v", day, snap.ID, bundle.Snapshot, err)
	}
	out := publishedDay{Snapshot: snap, Pace: bundle.PaceZones, HR: bundle.HRZones, SnapshotID: snap.ID, ComputedAt: snap.ComputedAt}
	snap.ID, snap.ComputedAt = 0, time.Time{}
	for i := range bundle.PaceZones {
		bundle.PaceZones[i].ID, bundle.PaceZones[i].SnapshotID, bundle.PaceZones[i].UserID = 0, 0, ""
	}
	for i := range bundle.HRZones {
		bundle.HRZones[i].ID, bundle.HRZones[i].SnapshotID, bundle.HRZones[i].UserID = 0, 0, ""
	}
	return out
}

func publishedRecord(t *testing.T, st *storage.Store, uid, day, status, reason, fingerprint string) dayRecord {
	t.Helper()
	record := dayRecord{Day: day, Status: status, Reason: reason, Fingerprint: fingerprint}
	record.publishedDay = readPublishedDay(t, st, uid, day)
	if record.Snapshot != nil {
		record.Source = calibration.ParseSource(record.Snapshot.SourceJSON)
	}
	return record
}

func referenceHealthDay(s string) (time.Time, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(s) < 8 {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", s[:8])
	return t, err == nil
}

func referencePass(t *testing.T, st *storage.Store, uid string, asOf time.Time) (map[string]dayRecord, passReport) {
	t.Helper()
	report := passReport{Name: "per-day"}
	records := map[string]dayRecord{}
	health, err := st.DailyHealthWithRHR(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	ctx, reads := storage.WithTSReadStats(t.Context())
	started := time.Now()
	for day := asOf.AddDate(0, 0, -(TargetDays - 1)); !day.After(asOf); day = day.AddDate(0, 0, 1) {
		activities, err := st.ActivitiesInWindow(ctx, uid, "", day.AddDate(0, 0, -(EvidenceActivityDays-1)), day)
		if err != nil {
			t.Fatal(err)
		}
		running := 0
		for i := range activities {
			if watchmap.IsRunningSport(watchmap.SportFromRow(activities[i].Sport, activities[i].SportType)) {
				running++
			}
		}
		healthStart := day.AddDate(0, 0, -(EvidenceHealthDays - 1))
		healthDays := 0
		for _, h := range health {
			if d, ok := referenceHealthDay(h.Date); ok && !d.Before(healthStart) && !d.After(day) {
				healthDays++
			}
		}
		key := day.Format("2006-01-02")
		if running == 0 && healthDays == 0 {
			records[key] = dayRecord{Day: key, Status: storage.HistoricalRecomputeDayUnavailable, Reason: "no_evidence"}
			continue
		}
		out, err := handlerscompute.RunCalibrationAsOfDay(ctx, st, uid, day, 3)
		if err != nil {
			t.Fatalf("reference day %s: %v", key, err)
		}
		status, reason := storage.HistoricalRecomputeDayPartial, "insufficient_evidence"
		if out.CentersDone {
			status, reason = storage.HistoricalRecomputeDayReady, ""
		}
		records[key] = publishedRecord(t, st, uid, key, status, reason, out.Fingerprint)
	}
	report.WallMS = time.Since(started).Milliseconds()
	report.CurveReads, report.UniqueCurves = reads.CurveReads(), reads.UniqueCurves()
	report.Bundle = bundleOf(records)
	return records, report
}

func bundleOf(records map[string]dayRecord) string {
	days := sortedKeys(records)
	ledger := make([]storage.HistoricalRecomputeDay, len(days))
	for i, day := range days {
		ledger[i] = storage.HistoricalRecomputeDay{Day: day, Status: records[day].Status, Fingerprint: records[day].Fingerprint}
	}
	return storage.HistoricalRecomputeBundleFingerprint(ledger)
}

func diffDayRecords(want, got map[string]dayRecord) []string {
	diffs := []string{}
	for _, day := range sortedKeys(want) {
		w, g := want[day], got[day]
		if g.Day == "" {
			diffs = append(diffs, fmt.Sprintf("%s: missing", day))
			continue
		}
		if w.Status != g.Status || w.Reason != g.Reason || w.Fingerprint != g.Fingerprint {
			diffs = append(diffs, fmt.Sprintf("%s: ledger %s/%s/%s, want %s/%s/%s", day, g.Status, g.Reason, g.Fingerprint, w.Status, w.Reason, w.Fingerprint))
		}
		if (w.Snapshot == nil) != (g.Snapshot == nil) {
			diffs = append(diffs, fmt.Sprintf("%s: snapshot published %v, want %v", day, g.Snapshot != nil, w.Snapshot != nil))
			continue
		}
		if w.Snapshot == nil {
			continue
		}
		if !reflect.DeepEqual(w.Snapshot, g.Snapshot) {
			diffs = append(diffs, fmt.Sprintf("%s: snapshot\n got %+v\nwant %+v", day, *g.Snapshot, *w.Snapshot))
		}
		if !reflect.DeepEqual(w.Pace, g.Pace) || !reflect.DeepEqual(w.HR, g.HR) {
			diffs = append(diffs, fmt.Sprintf("%s: zones\n got pace=%+v hr=%+v\nwant pace=%+v hr=%+v", day, g.Pace, g.HR, w.Pace, w.HR))
		}
		if !reflect.DeepEqual(w.Source, g.Source) {
			diffs = append(diffs, fmt.Sprintf("%s: source summary\n got %+v\nwant %+v", day, g.Source, w.Source))
		}
	}
	for _, day := range sortedKeys(got) {
		if _, ok := want[day]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: unexpected", day))
		}
	}
	return diffs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type replayAdmin struct {
	db *gorm.DB
}

func openReplayAdmin(t *testing.T) replayAdmin {
	t.Helper()
	db, err := gorm.Open(gormmysql.Open(os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sql, err := db.DB(); err == nil {
			_ = sql.Close()
		}
	})
	return replayAdmin{db: db}
}

func (a replayAdmin) resetOutputs(t *testing.T, uid string) {
	t.Helper()
	for _, table := range []string{"running_calibration_pace_zone", "running_calibration_hr_zone"} {
		if err := a.db.Exec("DELETE FROM "+table+" WHERE user_id = ?", uid).Error; err != nil {
			t.Fatalf("reset %s: %v", table, err)
		}
	}
	if err := a.db.Exec("DELETE FROM running_calibration_snapshot WHERE user_id = ? AND algorithm_version = ?", uid, 3).Error; err != nil {
		t.Fatalf("reset snapshots: %v", err)
	}
}

func (a replayAdmin) resetEvidence(t *testing.T, uid string) {
	t.Helper()
	if err := a.db.Exec("DELETE FROM running_calibration_v3_evidence WHERE user_id = ?", uid).Error; err != nil {
		t.Fatalf("reset evidence: %v", err)
	}
}

func (a replayAdmin) evidenceRows(t *testing.T, uid string) int64 {
	t.Helper()
	var n int64
	if err := a.db.Table("running_calibration_v3_evidence").Where("user_id = ?", uid).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func incrementalPass(t *testing.T, jobs *storage.Store, blobs tsstore.Store, uid, asOfDay string) (runResult, map[string]dayRecord, map[string]*storage.HistoricalRecomputeDay) {
	t.Helper()
	fresh, err := storage.Open(os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	fresh.SetTSBlobStore(blobs)
	enqueued := time.Now()
	out := invoke(t, New(Config{Store: fresh, Enabled: true}), jobs, uid, jobInput{Request: true, AsOfDay: asOfDay})
	if out.err != nil {
		t.Fatalf("single-worker run: %v", out.err)
	}
	requireTerminal(t, out.result)
	mustRun(t, fresh, out.result.RunID)
	out.result.Stats.WallMS = max(time.Since(enqueued).Milliseconds(), 1)
	ledger := ledgerRows(t, fresh, out.result.RunID)
	records := make(map[string]dayRecord, len(ledger))
	for day, row := range ledger {
		records[day] = publishedRecord(t, fresh, uid, day, row.Status, row.Reason, row.Fingerprint)
	}
	return out.result, records, ledger
}

func reportOf(name, cache string, result runResult) passReport {
	return passReport{Name: name, Cache: cache, WallMS: result.Stats.WallMS, CurveReads: result.Stats.CurveReads, UniqueCurves: result.Stats.UniqueCurves,
		QueueWaitMS: result.Stats.QueueWaitMS, EvidenceMS: result.Stats.EvidencePrepMS, ComputeMS: result.Stats.DayComputeMS,
		WriteMS: result.Stats.BatchWriteMS, FreezeMS: result.Stats.FinalFreezeMS,
		EvidenceReused: result.Stats.EvidenceReused, EvidenceBuilt: result.Stats.EvidenceBuilt, Batches: result.Stats.Batches, Bundle: result.BundleFingerprint}
}

type replayOutcome struct {
	Report     replayFile
	ReportPath string
}

func compareWithReference(t *testing.T, st *storage.Store, blobs tsstore.Store, uid, asOfDay string) replayOutcome {
	t.Helper()
	admin := openReplayAdmin(t)
	asOf, err := time.Parse("2006-01-02", asOfDay)
	if err != nil {
		t.Fatal(err)
	}

	admin.resetOutputs(t, uid)
	admin.resetEvidence(t, uid)
	reference, referenceReport := referencePass(t, st, uid, asOf)
	referenceHot, referenceHotReport := referencePass(t, st, uid, asOf)
	referenceHotReport.Name = "per-day hot"
	referenceReport.Cache = "fresh worker; v3 outputs and activity evidence cleared"
	referenceHotReport.Cache = "same worker; v3 outputs of the previous pass kept; curve cache as left by it"
	if diffs := diffDayRecords(reference, referenceHot); len(diffs) > 0 || referenceReport.Bundle != referenceHotReport.Bundle {
		t.Fatalf("the per-day implementation is not stable across two passes:\n%s", strings.Join(diffs[:min(len(diffs), 12)], "\n"))
	}
	if len(reference) != TargetDays {
		t.Fatalf("the reference settled %d days, want %d", len(reference), TargetDays)
	}

	admin.resetOutputs(t, uid)
	admin.resetEvidence(t, uid)
	cold, coldRecords, coldLedger := incrementalPass(t, st, blobs, uid, asOfDay)
	coldReport := reportOf("single-worker cold", "fresh worker (new store, empty curve cache); v3 outputs and activity evidence cleared", cold)
	if n := admin.evidenceRows(t, uid); n != int64(cold.Stats.EvidenceBuilt) {
		t.Fatalf("the cold run built %d evidence rows but persisted %d", cold.Stats.EvidenceBuilt, n)
	}

	admin.resetOutputs(t, uid)
	hot, hotRecords, hotLedger := incrementalPass(t, st, blobs, uid, asOfDay)
	hotReport := reportOf("single-worker hot", "fresh worker (new store, empty curve cache); activity evidence prepared by the cold run kept; v3 outputs cleared", hot)

	coldDiff, hotDiff := diffDayRecords(reference, coldRecords), diffDayRecords(reference, hotRecords)
	outcome := replayOutcome{Report: replayFile{
		User: uid, AsOfDay: asOfDay, TargetDays: TargetDays, InputFingerprint: cold.InputFingerprint,
		CodeVersion: codeVersion(), BindingRevision: cold.BindingRevision, PolicyVersion: cold.PolicyVersion, PolicyRevision: cold.PolicyRevision,
		Reference: "compute.RunCalibrationAsOfDay over every target day with its evidence probe (the per-day step devops#1011 shipped)",
		Resets:    []string{"before the reference: v3 outputs + activity evidence", "before the single-worker cold run: v3 outputs + activity evidence", "before the single-worker hot run: v3 outputs"},
		Database:  replayDatabaseLabel(), CurveStore: os.Getenv("STRIDE_T07_REPLAY_BLOBS"),
		Runs:     []passReport{referenceReport, referenceHotReport, coldReport, hotReport},
		Days:     replayDays(reference, coldRecords),
		ColdDiff: coldDiff, HotDiff: hotDiff,
	}}
	if outcome.Report.CurveStore == "" {
		outcome.Report.CurveStore = "in-memory"
	}
	outcome.ReportPath = writeReplayFile(t, outcome.Report)
	for name, diffs := range map[string][]string{"cold": coldDiff, "hot": hotDiff} {
		if len(diffs) > 0 {
			t.Fatalf("the %s single-worker run differs from the per-day implementation on %d days:\n%s", name, len(diffs), strings.Join(diffs[:min(len(diffs), 12)], "\n"))
		}
	}
	for name, result := range map[string]runResult{"cold": cold, "hot": hot} {
		run := mustRun(t, st, result.RunID)
		if result.BundleFingerprint != referenceReport.Bundle || derefStr(run.BundleFingerprint) != referenceReport.Bundle ||
			derefStr(run.CheckpointDay) != asOfDay || run.DaysTotal != TargetDays || result.AnalysisAsOfDay != asOfDay {
			t.Fatalf("the %s run froze %+v, want the per-day bundle %s over %s..%s", name, run, referenceReport.Bundle, asOf.AddDate(0, 0, -(TargetDays-1)).Format("2006-01-02"), asOfDay)
		}
	}
	for name, ledger := range map[string]map[string]*storage.HistoricalRecomputeDay{"cold": coldLedger, "hot": hotLedger} {
		if len(ledger) != TargetDays {
			t.Fatalf("the %s ledger covers %d days, want %d", name, len(ledger), TargetDays)
		}
		for day, row := range ledger {
			if row.VerifiedExisting {
				t.Fatalf("the %s run counted day %s as verified although its output was reset", name, day)
			}
		}
	}
	if cold.InputFingerprint != hot.InputFingerprint {
		t.Fatalf("the four groups did not run on the same inputs: %s vs %s", cold.InputFingerprint, hot.InputFingerprint)
	}
	coldRun, hotRun := outcome.Report.Runs[2], outcome.Report.Runs[3]
	if coldRun.CurveReads != coldRun.EvidenceBuilt || coldRun.UniqueCurves != coldRun.EvidenceBuilt || coldRun.EvidenceReused != 0 {
		t.Fatalf("a cold run must read every curve it builds exactly once: %+v", coldRun)
	}
	if hotRun.CurveReads != 0 || hotRun.EvidenceBuilt != 0 || hotRun.EvidenceReused != coldRun.EvidenceBuilt {
		t.Fatalf("a hot run must reuse the prepared evidence and read no curve: hot %+v, cold %+v", hotRun, coldRun)
	}
	return outcome
}

func mustRun(t *testing.T, st *storage.Store, runID string) *storage.HistoricalRecomputeRun {
	t.Helper()
	run, err := st.GetHistoricalRecomputeRun(t.Context(), runID)
	if err != nil || run == nil {
		t.Fatalf("run %s: %+v %v", runID, run, err)
	}
	return run
}

func (o replayOutcome) log(t *testing.T) {
	t.Helper()
	speedup := func(perDay, singleWorker passReport) string {
		return fmt.Sprintf("%.1fx", float64(perDay.WallMS)/float64(max(singleWorker.WallMS, 1)))
	}
	runs := o.Report.Runs
	o.Report.logTo(t, runs...)
	t.Logf("report=%s", o.ReportPath)
	t.Logf("speedup cold=%s hot=%s", speedup(runs[0], runs[2]), speedup(runs[1], runs[3]))
}

func (f replayFile) logTo(t *testing.T, runs ...passReport) {
	t.Helper()
	logReplayFile(t, &f)
	for _, r := range runs {
		logPass(t, r)
	}
}

func logReplayFile(t *testing.T, report *replayFile) {
	t.Helper()
	t.Logf("T07 replay user=%s as_of=%s input_fingerprint=%s binding=%d policy=%d/%d code=%s database=%s curve_store=%s",
		report.User, report.AsOfDay, report.InputFingerprint, report.BindingRevision, report.PolicyVersion, report.PolicyRevision,
		report.CodeVersion, report.Database, report.CurveStore)
}

func logPass(t *testing.T, r passReport) {
	t.Helper()
	t.Logf("%-19s wall=%dms queue=%dms evidence=%dms compute=%dms write=%dms freeze=%dms curve_reads=%d unique_curves=%d evidence_reused=%d evidence_built=%d bundle=%s",
		r.Name, r.WallMS, r.QueueWaitMS, r.EvidenceMS, r.ComputeMS, r.WriteMS, r.FreezeMS, r.CurveReads, r.UniqueCurves, r.EvidenceReused, r.EvidenceBuilt, r.Bundle)
}

func TestHistoricalCalibrationMatchesPerDayImplementation(t *testing.T) {
	h := newHarness(t, 0)
	uid := uuid.NewString()
	seedBinding(t, h.store, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedAthlete(t, h.store, uid, asOf)

	outcome := compareWithReference(t, h.store, h.blobs.Store, uid, "2026-06-30")
	outcome.log(t)
	if outcome.Report.Runs[2].CurveReads == 0 {
		t.Fatalf("the synthetic athlete produced no curve reads")
	}
	for _, day := range outcome.Report.Days {
		if !day.SnapshotFieldsEqual || !day.ZonesEqual || !day.SourceSummaryEqual {
			t.Fatalf("day %s is reported as different: %+v", day.Day, day)
		}
	}
}

func replayTarget(t *testing.T) (string, string) {
	t.Helper()
	user := os.Getenv("STRIDE_T07_REPLAY_USER")
	if user == "" {
		t.Skip("opt-in devops#1103 real-data acceptance: STRIDE_T07_REPLAY_USER (athlete UUID) + STRIDE_T07_REPLAY_BLOBS (local curve directory) + STRIDE_WORKER_TEST_MYSQL_DSN pointing at a disposable loopback database whose name contains \"replay\"; it publishes same-day v3 rows and resets v3 outputs and evidence for that athlete")
	}
	if _, err := uuid.Parse(user); err != nil {
		t.Fatal("STRIDE_T07_REPLAY_USER must be the athlete's STRIDE user UUID")
	}
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid replay DSN")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil || cfg.Net != "tcp" || !net.ParseIP(host).IsLoopback() || !strings.Contains(cfg.DBName, "replay") {
		t.Fatal("the real-data replay publishes and resets v3 rows: it requires a loopback MySQL database whose name contains \"replay\"")
	}
	return user, dsn
}

func replayAsOfDay() string {
	if asOfDay := os.Getenv("STRIDE_T07_REPLAY_AS_OF"); asOfDay != "" {
		return asOfDay
	}
	return timefmt.ShanghaiToday().Format("2006-01-02")
}

func replayStore(t *testing.T) (string, string, *storage.Store, *tsstore.FileStore) {
	t.Helper()
	user, dsn := replayTarget(t)
	blobs, err := tsstore.NewFileStore(os.Getenv("STRIDE_T07_REPLAY_BLOBS"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	st.SetTSBlobStore(blobs)
	return user, replayAsOfDay(), st, blobs
}

func replayDatabaseLabel() string {
	dsn, _ := mysqldriver.ParseDSN(os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN"))
	if dsn == nil {
		return ""
	}
	return dsn.Addr + "/" + dsn.DBName
}

func TestHistoricalCalibrationRealDataReplay(t *testing.T) {
	user, asOfDay, st, blobs := replayStore(t)
	compareWithReference(t, st, blobs, user, asOfDay).log(t)
}

func TestHistoricalCalibrationRealDataSingleWorker(t *testing.T) {
	if os.Getenv("STRIDE_T07_REPLAY_SINGLE") == "" {
		t.Skip("opt-in devops#1103 real-data acceptance: set STRIDE_T07_REPLAY_SINGLE=1 with the replay env to run only the single-worker cold and hot passes on the athlete")
	}
	user, asOfDay, st, blobs := replayStore(t)
	admin := openReplayAdmin(t)
	admin.resetOutputs(t, user)
	admin.resetEvidence(t, user)
	cold, _, _ := incrementalPass(t, st, blobs, user, asOfDay)
	admin.resetOutputs(t, user)
	hot, _, _ := incrementalPass(t, st, blobs, user, asOfDay)
	if cold.InputFingerprint != hot.InputFingerprint || cold.BundleFingerprint != hot.BundleFingerprint {
		t.Fatalf("the cold and hot single-worker runs disagree: cold %+v, hot %+v", cold, hot)
	}
	if cold.Stats.CurveReads != cold.Stats.EvidenceBuilt || cold.Stats.UniqueCurves != cold.Stats.EvidenceBuilt {
		t.Fatalf("a cold run must read every curve it builds exactly once: %+v", cold.Stats)
	}
	if hot.Stats.CurveReads != 0 || hot.Stats.EvidenceBuilt != 0 || hot.Stats.EvidenceReused != cold.Stats.EvidenceBuilt {
		t.Fatalf("a hot run must reuse the prepared evidence and read no curve: hot %+v, cold %+v", hot.Stats, cold.Stats)
	}
	replayFile{
		User: user, AsOfDay: asOfDay, TargetDays: TargetDays, InputFingerprint: cold.InputFingerprint,
		CodeVersion: codeVersion(), BindingRevision: cold.BindingRevision, PolicyVersion: cold.PolicyVersion, PolicyRevision: cold.PolicyRevision,
		Database: replayDatabaseLabel(), CurveStore: os.Getenv("STRIDE_T07_REPLAY_BLOBS"),
	}.logTo(t, reportOf("single-worker cold", "", cold), reportOf("single-worker hot", "", hot))
	if expect := os.Getenv("STRIDE_T07_REPLAY_EXPECT_BUNDLE"); expect != "" && expect != cold.BundleFingerprint {
		t.Fatalf("bundle %s, want %s", cold.BundleFingerprint, expect)
	}
}

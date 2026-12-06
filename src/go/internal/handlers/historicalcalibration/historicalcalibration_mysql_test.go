// historicalcalibration_mysql_test.go is the devops#1011 (T07) executor
// suite: the real run/ledger tables, the real per-day calibration estimate,
// real binding/policy rows and the real job store on real MySQL. Named
// TestHistoricalCalibration* so the CI step running this package against MySQL
// picks it up.
//
// Covered acceptance criteria (AC6): event-date cutoff (no future health or
// activity leaks into a day's baseline), missing-evidence honesty
// (partial/unavailable, never retried as faults), one job driving a whole run
// with batched commits, recovery after a worker is lost or a batch write
// fails, takeover fencing, policy-change and rebind supersede (an old run
// refuses to publish), and merged dispatch of concurrent requests.
package historicalcalibration

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/tsstore"
)

type countingBlobStore struct {
	tsstore.Store
	gets   int
	curves map[string]struct{}
}

func (c *countingBlobStore) Get(ctx context.Context, key string) ([]byte, error) {
	payload, err := c.Store.Get(ctx, key)
	if err == nil {
		c.gets++
		c.curves[key] = struct{}{}
	}
	return payload, err
}

func openStore(t *testing.T) (*storage.Store, *countingBlobStore) {
	t.Helper()
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN to run historical calibration integration tests")
	}
	st, err := storage.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ctx := context.Background()
	for _, migrate := range []func(context.Context) error{st.AutoMigrate, st.AutoMigrateWatch, st.AutoMigrateHistoricalRecompute, st.AutoMigrateHistoricalMetrics} {
		if err := migrate(ctx); err != nil {
			t.Fatalf("automigrate: %v", err)
		}
	}
	blobs := &countingBlobStore{Store: tsstore.NewMemStore(), curves: map[string]struct{}{}}
	st.SetTSBlobStore(blobs)
	t.Cleanup(func() { _ = st.Close() })
	return st, blobs
}

type harness struct {
	store *storage.Store
	blobs *countingBlobStore
	h     job.Handler
	batch int
}

func newHarness(t *testing.T, batchDays int) *harness {
	t.Helper()
	st, blobs := openStore(t)
	return &harness{store: st, blobs: blobs, h: New(Config{Store: st, Enabled: true, BatchDays: batchDays}), batch: batchDays}
}

type invocation struct {
	job    *job.Job
	result runResult
	err    error
}

// invokeQuiet creates a durable queued job row (the worker's truth), invokes
// the handler on it, and terminalizes it like the dispatcher would. A handler
// error is reported in the invocation and leaves the row queued, exactly as a
// scheduled retry or a lost worker would; the second result is a harness
// fault. Safe to call off the test goroutine.
func invokeQuiet(h job.Handler, st *storage.Store, uid string, in jobInput) (invocation, error) {
	ctx := context.Background()
	input, err := json.Marshal(in)
	if err != nil {
		return invocation{}, err
	}
	now := time.Now().UTC()
	j := &job.Job{
		ID: uuid.NewString(), UserID: uid, Type: JobType,
		Status: job.StatusQueued, InputJSON: string(input),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := st.Jobs().Create(ctx, j); err != nil {
		return invocation{}, err
	}
	resJSON, herr := h(ctx, j, nil)
	if herr != nil {
		return invocation{job: j, err: herr}, nil
	}
	if _, err := st.Jobs().TransitionJob(ctx, j.ID, job.JobTransition{
		From: ptrStatus(job.StatusQueued), To: job.StatusRunning}); err != nil {
		return invocation{job: j}, err
	}
	if _, err := st.Jobs().TransitionJob(ctx, j.ID, job.JobTransition{
		From: ptrStatus(job.StatusRunning), To: job.StatusDone, ResultJSON: &resJSON}); err != nil {
		return invocation{job: j}, err
	}
	var out runResult
	if err := json.Unmarshal([]byte(resJSON), &out); err != nil {
		return invocation{job: j}, err
	}
	return invocation{job: j, result: out}, nil
}

func invoke(t *testing.T, h job.Handler, st *storage.Store, uid string, in jobInput) invocation {
	t.Helper()
	out, err := invokeQuiet(h, st, uid, in)
	if err != nil {
		t.Fatalf("run job: %v", err)
	}
	return out
}

func (h *harness) request(t *testing.T, uid, asOfDay string) invocation {
	t.Helper()
	out := invoke(t, h.h, h.store, uid, jobInput{Request: true, AsOfDay: asOfDay})
	if out.err != nil {
		t.Fatalf("request job: %v", out.err)
	}
	return out
}

func (h *harness) resume(t *testing.T, uid, runID string, seq int) invocation {
	t.Helper()
	out := invoke(t, h.h, h.store, uid, jobInput{RunID: runID, ChunkSeq: seq})
	if out.err != nil {
		t.Fatalf("continuation job: %v", out.err)
	}
	return out
}

func ptrStatus(s job.Status) *job.Status { return &s }

var errWorkerLost = errors.New("simulated worker loss after a committed batch")

type commitBoundary struct {
	*storage.Store
	commits              int
	loseAfter            int
	breakLedgerNthCommit int
	beforeCommit         func(nth int)
}

type inputsChangingStore struct {
	*storage.Store
	change  func()
	changed bool
}

func (s *inputsChangingStore) VisitV3CalibrationEvidence(ctx context.Context, user string, start, end time.Time, format int, visit storage.V3EvidenceVisitor) error {
	err := s.Store.VisitV3CalibrationEvidence(ctx, user, start, end, format, visit)
	if err == nil && !s.changed {
		s.changed = true
		s.change()
	}
	return err
}

func (b *commitBoundary) CommitHistoricalRecomputeBatch(ctx context.Context, runID, jobID string, days []storage.HistoricalRecomputeDayPublication) (storage.HistoricalRecomputeBatchOutcome, error) {
	b.commits++
	if b.beforeCommit != nil {
		b.beforeCommit(b.commits)
	}
	if b.commits == b.breakLedgerNthCommit {
		days = append([]storage.HistoricalRecomputeDayPublication(nil), days...)
		days[len(days)-1].Reason = strings.Repeat("r", 65)
	}
	out, err := b.Store.CommitHistoricalRecomputeBatch(ctx, runID, jobID, days)
	if err == nil && b.commits == b.loseAfter {
		return out, errWorkerLost
	}
	return out, err
}

func loseWorkerAfterBatch(t *testing.T, h *harness, uid, asOfDay string, batches int) (*storage.HistoricalRecomputeRun, *job.Job) {
	t.Helper()
	boundary := &commitBoundary{Store: h.store, loseAfter: batches}
	out := invoke(t, New(Config{Store: boundary, Enabled: true, BatchDays: h.batch}), h.store, uid, jobInput{Request: true, AsOfDay: asOfDay})
	if !errors.Is(out.err, errWorkerLost) || boundary.commits != batches {
		t.Fatalf("lost worker: err=%v commits=%d, want %d commits then a loss", out.err, boundary.commits, batches)
	}
	run, err := h.store.ActiveHistoricalRecomputeRunByUser(t.Context(), uid)
	if err != nil || run == nil || derefStr(run.LastJobID) != out.job.ID {
		t.Fatalf("run after the loss: %+v %v", run, err)
	}
	return run, out.job
}

func seedBinding(t *testing.T, st *storage.Store, uid string) int64 {
	t.Helper()
	rev, err := st.EnsureWatchBinding(context.Background(), uid, "coros")
	if err != nil {
		t.Fatalf("binding: %v", err)
	}
	return rev
}

func seedActivity(t *testing.T, st *storage.Store, uid, labelID string, day time.Time) {
	t.Helper()
	dist, dur := 10000.0, 3000.0
	if err := st.UpsertActivity(context.Background(), &storage.Activity{
		UserID: uid, LabelID: labelID, SportType: 100, Date: day,
		DistanceM: &dist, DurationS: &dur, Provider: "coros", SyncedAt: time.Now().UTC(),
	}, nil, nil, nil); err != nil {
		t.Fatalf("upsert activity %s: %v", labelID, err)
	}
}

func seedHealth(t *testing.T, st *storage.Store, uid, day string, rhr int) {
	t.Helper()
	v := rhr
	if err := st.UpsertDailyHealth(context.Background(), &storage.DailyHealth{
		UserID: uid, Date: day, RHR: &v,
	}); err != nil {
		t.Fatalf("upsert health %s: %v", day, err)
	}
}

func ledgerRows(t *testing.T, st *storage.Store, runID string) map[string]*storage.HistoricalRecomputeDay {
	t.Helper()
	rows, err := st.ListHistoricalRecomputeDays(t.Context(), runID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	out := make(map[string]*storage.HistoricalRecomputeDay, len(rows))
	for _, r := range rows {
		out[r.Day] = r
	}
	return out
}

func requireTerminal(t *testing.T, res runResult) {
	t.Helper()
	if res.Status != storage.HistoricalRecomputeStateCompleted && res.Status != storage.HistoricalRecomputeStateCompletedWithGaps {
		t.Fatalf("terminal status = %q (%s), want completed*", res.Status, res.SupersedeReason)
	}
}

func jobCount(t *testing.T, st *storage.Store, uid string) int {
	t.Helper()
	jobs, _, err := st.ListAllJobs(t.Context(), job.PipelineListOptions{UserID: uid, PipelineName: JobType})
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs)
}

func TestHistoricalCalibrationSingleJobFreezesWholeWindow(t *testing.T) {
	h := newHarness(t, 10)
	st := h.store
	ctx := t.Context()
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seeded := seedAthlete(t, st, uid, asOf)

	out := h.request(t, uid, "2026-06-30")
	requireTerminal(t, out.result)
	if out.result.BundleFingerprint == "" || out.result.DaysProcessed != TargetDays {
		t.Fatalf("result = %+v", out.result)
	}
	if out.result.Stats.Batches != (TargetDays+h.batch-1)/h.batch {
		t.Fatalf("batches = %d, want one per %d days", out.result.Stats.Batches, h.batch)
	}
	if jobCount(t, st, uid) != 1 {
		t.Fatalf("a single-worker run chained extra jobs: %d jobs", jobCount(t, st, uid))
	}
	run, err := st.GetHistoricalRecomputeRun(ctx, out.result.RunID)
	if err != nil || run == nil {
		t.Fatalf("run: %+v %v", run, err)
	}
	if run.State != out.result.Status || derefStr(run.BundleFingerprint) != out.result.BundleFingerprint ||
		derefStr(run.CheckpointDay) != "2026-06-30" || derefStr(run.LastJobID) != out.job.ID || run.DaysTotal != TargetDays {
		t.Fatalf("frozen run = %+v", run)
	}
	if len(ledgerRows(t, st, run.RunID)) != TargetDays {
		t.Fatalf("ledger does not cover the target window")
	}
	if active, err := st.LatestOnboardingHistoricalJob(ctx, uid, JobType, time.Time{}, true); err != nil || active != nil {
		t.Fatalf("the finished run still has a live job: %+v %v", active, err)
	}
	if got, want := out.result.Stats, (runStats{CurveReads: len(seeded.Runs), UniqueCurves: len(seeded.Runs), EvidenceBuilt: len(seeded.Runs)}); got.CurveReads != want.CurveReads ||
		got.UniqueCurves != want.UniqueCurves || got.EvidenceBuilt != want.EvidenceBuilt || got.EvidenceReused != 0 {
		t.Fatalf("a cold run read %+v, want every one of %d curves exactly once and no reuse", got, len(seeded.Runs))
	}

	settled := ledgerRows(t, st, run.RunID)
	redelivered := h.resume(t, uid, run.RunID, run.ChunkSeq)
	if redelivered.result.Status != out.result.Status || redelivered.result.BundleFingerprint != out.result.BundleFingerprint || redelivered.result.DaysProcessed != 0 {
		t.Fatalf("redelivery of a finished run = %+v", redelivered.result)
	}
	for day, before := range settled {
		if after := ledgerRows(t, st, run.RunID)[day]; after == nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("redelivery rewrote day %s:\n%+v\n%+v", day, before, after)
		}
	}
	fresh := h.request(t, uid, "2026-06-30")
	if fresh.result.RunID == out.result.RunID || fresh.result.BundleFingerprint != out.result.BundleFingerprint {
		t.Fatalf("a fresh request over the same inputs produced another bundle: %+v", fresh.result)
	}
}

// AC2: a day's baseline uses only events on/before that day. Health rows
// AFTER the run's as-of day (and activities after it) must not leak into any
// published snapshot; the published value must equal the canonical estimator
// applied to the truncated evidence.
func TestHistoricalCalibrationEventDateCutoff(t *testing.T) {
	h := newHarness(t, 400)
	st := h.store
	ctx := t.Context()
	uid := uuid.NewString()
	seedBinding(t, st, uid)

	asOf, err := time.Parse("2006-01-02", "2026-06-30")
	if err != nil {
		t.Fatal(err)
	}
	// RHR 50 on every health day up to asOf; RHR 20 on 30 days AFTER asOf.
	// The RHR baseline is the P10 of the day's 90-day window: a leaked future
	// low row would drag it from 50 down toward 20 — an unambiguous signal.
	for d := 0; d < 90; d++ {
		seedHealth(t, st, uid, asOf.AddDate(0, 0, -d).Format("2006-01-02"), 50)
	}
	for d := 1; d <= 30; d++ {
		seedHealth(t, st, uid, asOf.AddDate(0, 0, d).Format("2006-01-02"), 20)
	}
	// One activity one week AFTER asOf: outside the target window entirely.
	seedActivity(t, st, uid, "fut-1", asOf.AddDate(0, 0, 7))
	// Activities inside the window so speed/threshold paths have evidence.
	seedActivity(t, st, uid, "past-1", asOf.AddDate(0, 0, -30))
	seedActivity(t, st, uid, "past-2", asOf.AddDate(0, 0, -3))

	res := h.request(t, uid, "2026-06-30")
	requireTerminal(t, res.result)
	// The as-of day's snapshot RHR baseline must equal the canonical estimate
	// over the truncated [asOf-89, asOf] rows — NOT the full row set.
	snap, err := st.LatestRunningCalibrationSnapshotForVersion(ctx, uid, 3, "2026-06-30")
	if err != nil || snap == nil {
		t.Fatalf("as-of snapshot: %+v %v", snap, err)
	}
	if snap.AsOfDate != "2026-06-30" {
		t.Fatalf("as-of snapshot resolved %q, want the exact day", snap.AsOfDate)
	}
	if snap.RHRBaseline == nil {
		t.Fatalf("as-of snapshot has no RHR baseline despite 90 in-window health days")
	}
	var truncated []calibration.HealthRow
	for d := 89; d >= 0; d-- {
		truncated = append(truncated, calibration.HealthRow{Date: asOf.AddDate(0, 0, -d), RHR: fptr(50)})
	}
	want := calibration.EstimateRHRBaseline(truncated, asOf)
	if want == nil || *want != *snap.RHRBaseline {
		t.Fatalf("RHR baseline = %v, want canonical truncated-window estimate %v", *snap.RHRBaseline, want)
	}
	// Teeth check: the SAME rows evaluated 31 days later (where the 20s ARE
	// inside the window) move the estimator — so equality above proves the
	// future rows were invisible at asOf, not inert.
	var all []calibration.HealthRow
	for d := 89; d >= 0; d-- {
		all = append(all, calibration.HealthRow{Date: asOf.AddDate(0, 0, -d), RHR: fptr(50)})
	}
	for d := 1; d <= 30; d++ {
		all = append(all, calibration.HealthRow{Date: asOf.AddDate(0, 0, d), RHR: fptr(20)})
	}
	later := calibration.EstimateRHRBaseline(all, asOf.AddDate(0, 0, 31))
	if later == nil || *later == *snap.RHRBaseline {
		t.Fatalf("teeth check failed: later-window estimate %v should differ from %v", later, *snap.RHRBaseline)
	}
	// No snapshot may exist beyond the as-of day.
	days, err := st.ListHistoricalRecomputeDays(ctx, res.result.RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range days {
		if d.Day > "2026-06-30" {
			t.Fatalf("ledger day %s is beyond the as-of day", d.Day)
		}
	}
}

// AC2/AC3: evidence-free days record unavailable and write NO snapshot; days
// with evidence but no estimable center record partial with an honest
// snapshot; neither outcome is an error and the run completes with gaps.
func TestHistoricalCalibrationMissingEvidenceHonesty(t *testing.T) {
	h := newHarness(t, 400)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)

	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	// A single sampleless running activity 10 days before asOf: evidence for
	// days >= that activity, but nothing that yields a threshold center
	// without samples/HR (partial).
	seedActivity(t, st, uid, "solo-1", asOf.AddDate(0, 0, -10))

	res := h.request(t, uid, "2026-06-30")
	if res.result.Status != storage.HistoricalRecomputeStateCompletedWithGaps {
		t.Fatalf("status = %q, want completed_with_gaps (evidence-free days exist)", res.result.Status)
	}
	ledger, err := st.ListHistoricalRecomputeDays(t.Context(), res.result.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger) != 365 {
		t.Fatalf("ledger rows = %d, want 365", len(ledger))
	}
	unavailable := 0
	for _, d := range ledger {
		if d.Status == storage.HistoricalRecomputeDayUnavailable {
			unavailable++
		}
	}
	if unavailable == 0 {
		t.Fatalf("no unavailable day recorded despite the user's first evidence being 10 days before as-of")
	}
	// Days before the first activity: unavailable, no snapshot id.
	for _, d := range ledger {
		if d.Day < "2026-06-20" {
			if d.Status != storage.HistoricalRecomputeDayUnavailable {
				t.Fatalf("day %s status = %q, want unavailable (no evidence)", d.Day, d.Status)
			}
			if d.SnapshotID != nil {
				t.Fatalf("evidence-free day %s wrote a snapshot", d.Day)
			}
		}
	}
	// Days with evidence: ready or partial — both carry a snapshot row.
	for _, d := range ledger {
		if d.Day >= "2026-06-20" && d.Status != storage.HistoricalRecomputeDayUnavailable && d.SnapshotID == nil {
			t.Fatalf("evidence day %s (%s) has no snapshot row", d.Day, d.Status)
		}
	}
}

func TestHistoricalCalibrationResumesAfterWorkerLoss(t *testing.T) {
	h := newHarness(t, 7)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedAthlete(t, st, uid, asOf)

	whole := h.request(t, uid, "2026-06-30")
	requireTerminal(t, whole.result)
	uninterrupted := ledgerRows(t, st, whole.result.RunID)
	admin := openReplayAdmin(t)
	admin.resetOutputs(t, uid)
	admin.resetEvidence(t, uid)

	run, lost := loseWorkerAfterBatch(t, h, uid, "2026-06-30", 3)
	committed := ledgerRows(t, st, run.RunID)
	if len(committed) != 3*h.batch || derefStr(run.CheckpointDay) != asOf.AddDate(0, 0, -(TargetDays-1)+3*h.batch-1).Format("2006-01-02") {
		t.Fatalf("after the loss: %d ledger rows, checkpoint %s", len(committed), derefStr(run.CheckpointDay))
	}
	firstUnsettled := asOf.AddDate(0, 0, -(TargetDays-1)+3*h.batch).Format("2006-01-02")
	if snapshot, err := st.LatestRunningCalibrationSnapshotForVersion(t.Context(), uid, 3, firstUnsettled); err != nil || (snapshot != nil && snapshot.AsOfDate == firstUnsettled) {
		t.Fatalf("a day beyond the checkpoint was published: %+v %v", snapshot, err)
	}
	if frozen, err := st.LatestTerminalHistoricalRecomputeRunByUser(t.Context(), uid); err != nil || frozen != nil && frozen.RunID == run.RunID {
		t.Fatalf("a half-finished run is consumable: %+v %v", frozen, err)
	}

	retry := invoke(t, New(Config{Store: &commitBoundary{Store: st, loseAfter: 2}, Enabled: true, BatchDays: h.batch}), st, uid, jobInput{RunID: run.RunID, ChunkSeq: run.ChunkSeq})
	if !errors.Is(retry.err, errWorkerLost) {
		t.Fatalf("retry: %v", retry.err)
	}
	if len(ledgerRows(t, st, run.RunID)) != 5*h.batch {
		t.Fatalf("the retry did not resume from the checkpoint")
	}

	resumed := h.resume(t, uid, run.RunID, run.ChunkSeq)
	requireTerminal(t, resumed.result)
	if resumed.result.DaysProcessed != TargetDays-5*h.batch || resumed.job.ID == lost.ID {
		t.Fatalf("takeover = %+v", resumed.result)
	}
	final := ledgerRows(t, st, run.RunID)
	if len(final) != TargetDays || resumed.result.BundleFingerprint != whole.result.BundleFingerprint {
		t.Fatalf("resumed bundle %s with %d rows, uninterrupted bundle %s", resumed.result.BundleFingerprint, len(final), whole.result.BundleFingerprint)
	}
	for day, before := range committed {
		after := final[day]
		if after == nil || after.Status != before.Status || after.Fingerprint != before.Fingerprint ||
			!sameID(after.SnapshotID, before.SnapshotID) || after.Reason != before.Reason {
			t.Fatalf("committed day %s changed across the takeover:\n%+v\n%+v", day, before, after)
		}
	}
	assertSameLedger(t, uninterrupted, final)
	if current, err := st.GetHistoricalRecomputeRun(t.Context(), run.RunID); err != nil || derefStr(current.LastJobID) != resumed.job.ID || current.ChunkSeq != 2 {
		t.Fatalf("run after the takeover = %+v err=%v", current, err)
	}
}

func assertSameLedger(t *testing.T, want, got map[string]*storage.HistoricalRecomputeDay) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d ledger rows, want %d", len(got), len(want))
	}
	for day, w := range want {
		if g := got[day]; g == nil || g.Status != w.Status || g.Reason != w.Reason || g.Fingerprint != w.Fingerprint {
			t.Fatalf("day %s differs from the uninterrupted run: got %+v, want %+v", day, g, w)
		}
	}
}

func TestHistoricalCalibrationSurvivesFailedBatchWrite(t *testing.T) {
	h := newHarness(t, 7)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedAthlete(t, st, uid, asOf)

	whole := h.request(t, uid, "2026-06-30")
	requireTerminal(t, whole.result)
	uninterrupted := ledgerRows(t, st, whole.result.RunID)
	admin := openReplayAdmin(t)
	admin.resetOutputs(t, uid)
	admin.resetEvidence(t, uid)

	boundary := &commitBoundary{Store: st, breakLedgerNthCommit: 2}
	first := invoke(t, New(Config{Store: boundary, Enabled: true, BatchDays: h.batch}), st, uid, jobInput{Request: true, AsOfDay: "2026-06-30"})
	if first.err == nil || errors.Is(first.err, errWorkerLost) {
		t.Fatalf("failed batch write: %v", first.err)
	}
	run, err := st.ActiveHistoricalRecomputeRunByUser(t.Context(), uid)
	if err != nil || run == nil {
		t.Fatalf("run after the failed write: %+v %v", run, err)
	}
	ledger := ledgerRows(t, st, run.RunID)
	if len(ledger) != h.batch {
		t.Fatalf("a failed batch left %d ledger rows, want %d", len(ledger), h.batch)
	}
	for day := range ledger {
		if day > asOf.AddDate(0, 0, -(TargetDays-h.batch)).Format("2006-01-02") {
			t.Fatalf("failed batch leaked day %s", day)
		}
	}
	failedFirstDay := asOf.AddDate(0, 0, -(TargetDays-1)+h.batch).Format("2006-01-02")
	if snapshot, err := st.LatestRunningCalibrationSnapshotForVersion(t.Context(), uid, 3, failedFirstDay); err != nil || (snapshot != nil && snapshot.AsOfDate == failedFirstDay) {
		t.Fatalf("a snapshot of the failed batch is visible: %+v %v", snapshot, err)
	}

	resumed := invoke(t, h.h, st, uid, jobInput{RunID: run.RunID, ChunkSeq: run.ChunkSeq})
	if resumed.err != nil {
		t.Fatal(resumed.err)
	}
	requireTerminal(t, resumed.result)
	if resumed.result.DaysProcessed != TargetDays-h.batch {
		t.Fatalf("resumed = %+v", resumed.result)
	}
	assertSameLedger(t, uninterrupted, ledgerRows(t, st, run.RunID))
}

func TestHistoricalCalibrationRefusesToCommitWhenInputsChangeInsideTheBatch(t *testing.T) {
	h := newHarness(t, 30)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedAthlete(t, st, uid, asOf)
	firstDay := asOf.AddDate(0, 0, -(TargetDays - 1)).Format("2006-01-02")

	changed := &inputsChangingStore{Store: st, change: func() {
		seedActivity(t, st, uid, "synced-while-the-first-batch-was-computed", asOf.AddDate(0, 0, -2))
	}}
	out := invoke(t, New(Config{Store: changed, Enabled: true}), st, uid, jobInput{Request: true, AsOfDay: "2026-06-30"})
	if out.err != nil {
		t.Fatal(out.err)
	}
	if !changed.changed || out.result.Status != storage.HistoricalRecomputeStateSuperseded || out.result.SupersedeReason != "data_revision_changed" {
		t.Fatalf("a run whose inputs changed while its first batch was computed = %+v (changed=%v)", out.result, changed.changed)
	}
	if ledger := ledgerRows(t, st, out.result.RunID); len(ledger) != 0 {
		t.Fatalf("the batch computed under the old inputs was committed: %d days", len(ledger))
	}
	if snap, err := st.LatestRunningCalibrationSnapshotForVersion(t.Context(), uid, 3, firstDay); err != nil || (snap != nil && snap.AsOfDate == firstDay) {
		t.Fatalf("a day of the stale batch is published: %+v %v", snap, err)
	}
}

func TestHistoricalCalibrationTakeoverFencesThePreviousOwner(t *testing.T) {
	h := newHarness(t, 5)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedAthlete(t, st, uid, asOf)

	zombieAtCommit := make(chan int)
	takeoverDone := make(chan struct{})
	zombieStore := &commitBoundary{Store: st, beforeCommit: func(nth int) {
		if nth == 2 {
			zombieAtCommit <- nth
			<-takeoverDone
		}
	}}
	zombieResult := make(chan invocation, 1)
	zombieFault := make(chan error, 1)
	go func() {
		out, err := invokeQuiet(New(Config{Store: zombieStore, Enabled: true, BatchDays: h.batch}), st, uid, jobInput{Request: true, AsOfDay: "2026-06-30"})
		zombieResult <- out
		zombieFault <- err
	}()
	select {
	case <-zombieAtCommit:
	case <-time.After(60 * time.Second):
		t.Fatal("the interrupted worker never reached its second batch")
	}
	run, err := st.ActiveHistoricalRecomputeRunByUser(t.Context(), uid)
	if err != nil || run == nil || len(ledgerRows(t, st, run.RunID)) != h.batch {
		t.Fatalf("before the takeover: %+v %v", run, err)
	}
	takeover := invoke(t, New(Config{Store: &commitBoundary{Store: st, loseAfter: 1}, Enabled: true, BatchDays: h.batch}), st, uid, jobInput{RunID: run.RunID, ChunkSeq: run.ChunkSeq})
	if !errors.Is(takeover.err, errWorkerLost) {
		t.Fatalf("takeover: %v", takeover.err)
	}
	close(takeoverDone)

	zombie := <-zombieResult
	if fault := <-zombieFault; fault != nil {
		t.Fatal(fault)
	}
	if zombie.err != nil {
		t.Fatal(zombie.err)
	}
	if zombie.result.Status != "merged" || zombie.result.Stats.Batches != 1 || zombie.result.DaysProcessed != h.batch {
		t.Fatalf("the fenced zombie answered %+v", zombie.result)
	}
	current, err := st.GetHistoricalRecomputeRun(t.Context(), run.RunID)
	if err != nil || derefStr(current.LastJobID) != takeover.job.ID || current.ChunkSeq != 1 || derefStr(current.CheckpointDay) != asOf.AddDate(0, 0, -(TargetDays-1)+2*h.batch-1).Format("2006-01-02") {
		t.Fatalf("run after the fence = %+v err=%v", current, err)
	}
	if len(ledgerRows(t, st, run.RunID)) != 2*h.batch {
		t.Fatalf("the zombie's batch was committed")
	}
}

// AC5: a policy revision change while the run is unfinished supersedes it —
// the resumed job refuses to publish (no further snapshots), the run row
// records the reason, and a new request starts a fresh run.
func TestHistoricalCalibrationPolicyChangeSupersedes(t *testing.T) {
	h := newHarness(t, 30)
	st := h.store
	ctx := t.Context()
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedActivity(t, st, uid, "p-1", asOf.AddDate(0, 0, -5))
	for d := 0; d < 20; d++ {
		seedHealth(t, st, uid, asOf.AddDate(0, 0, -d).Format("2006-01-02"), 50)
	}
	run, _ := loseWorkerAfterBatch(t, h, uid, "2026-06-30", 1)
	before := len(ledgerRows(t, st, run.RunID))

	policy, err := st.CalibrationPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bumped, err := st.ReplaceCalibrationPolicy(ctx, policy.Revision, policy)
	if err != nil {
		t.Fatalf("policy bump: %v", err)
	}
	if bumped.Revision == policy.Revision {
		t.Fatalf("policy revision did not bump")
	}

	next := h.resume(t, uid, run.RunID, run.ChunkSeq)
	if next.result.Status != storage.HistoricalRecomputeStateSuperseded || next.result.SupersedeReason != "policy_revision_changed" {
		t.Fatalf("post-bump job = %+v, want superseded/policy_revision_changed", next.result)
	}
	if after := len(ledgerRows(t, st, run.RunID)); after != before {
		t.Fatalf("superseded job published %d new day rows", after-before)
	}
	if current, err := st.GetHistoricalRecomputeRun(ctx, run.RunID); err != nil || current.State != storage.HistoricalRecomputeStateSuperseded || derefStr(current.SupersedeReason) != "policy_revision_changed" {
		t.Fatalf("run row = %+v err=%v", current, err)
	}
	// A new explicit request under the new policy revision creates a fresh run.
	fresh := h.request(t, uid, "2026-06-30")
	if fresh.result.RunID == run.RunID || fresh.result.Status == storage.HistoricalRecomputeStateSuperseded {
		t.Fatalf("fresh request = %+v", fresh.result)
	}
}

// AC5: a rebind (binding revision change) while the run is unfinished
// supersedes it — the old binding's job refuses to publish into the new
// binding's identity.
func TestHistoricalCalibrationRebindSupersedes(t *testing.T) {
	h := newHarness(t, 30)
	st := h.store
	uid := uuid.NewString()
	rev := seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedActivity(t, st, uid, "b-1", asOf.AddDate(0, 0, -5))
	run, _ := loseWorkerAfterBatch(t, h, uid, "2026-06-30", 1)

	// A provider switch goes through the credential seam (EnsureWatchBinding
	// is an idempotent ensure and never bumps — the identity event is the
	// re-login with a different provider).
	pid := "garmin-42"
	if err := st.SaveCredential(context.Background(), &storage.ProviderCredential{
		UserID: uid, Provider: "garmin", ProviderUserID: &pid,
		Secret: []byte("s"), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	b, err := st.GetWatchBinding(context.Background(), uid)
	if err != nil || b == nil || b.Revision == rev {
		t.Fatalf("rebind did not bump revision: %+v %v", b, err)
	}
	next := h.resume(t, uid, run.RunID, run.ChunkSeq)
	if next.result.Status != storage.HistoricalRecomputeStateSuperseded || next.result.SupersedeReason != "binding_revision_changed" {
		t.Fatalf("post-rebind job = %+v, want superseded/binding_revision_changed", next.result)
	}
}

// AC5: while a run's job is live, a repeat explicit request merges onto that
// single active run (no second run, no parallel execution), while a
// data-revision change supersedes the active run and starts a fresh one.
func TestHistoricalCalibrationMergeDispatch(t *testing.T) {
	h := newHarness(t, 30)
	st := h.store
	ctx := t.Context()
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	asOf, _ := time.Parse("2006-01-02", "2026-06-30")
	seedActivity(t, st, uid, "m-1", asOf.AddDate(0, 0, -5))
	run, _ := loseWorkerAfterBatch(t, h, uid, "2026-06-30", 1)

	merged := h.request(t, uid, "2026-06-30")
	if merged.result.Status != "merged" || merged.result.RunID != run.RunID {
		t.Fatalf("repeat request = %+v, want merged onto %s", merged.result, run.RunID)
	}
	active, err := st.ActiveHistoricalRecomputeRunByUser(ctx, uid)
	if err != nil || active == nil || active.RunID != run.RunID {
		t.Fatalf("active run = %+v %v, want exactly %s", active, err, run.RunID)
	}

	// Data revision change: a new activity inside the window moves the digest;
	// the next explicit request supersedes the old run and creates a fresh one.
	seedActivity(t, st, uid, "m-2", asOf.AddDate(0, 0, -2))
	fresh := h.request(t, uid, "2026-06-30")
	if fresh.result.RunID == run.RunID {
		t.Fatalf("data-changed request reused the stale run")
	}
	old, err := st.GetHistoricalRecomputeRun(ctx, run.RunID)
	if err != nil || old.State != storage.HistoricalRecomputeStateSuperseded {
		t.Fatalf("stale run state = %+v err=%v, want superseded", old, err)
	}
	if fresh.result.Status == storage.HistoricalRecomputeStateSuperseded {
		t.Fatalf("fresh run was born superseded")
	}
}

// AC5 (concurrency): two racing claims collapse onto one active run.
func TestHistoricalCalibrationConcurrentClaimSingleRun(t *testing.T) {
	h := newHarness(t, 30)
	st := h.store
	uid := uuid.NewString()
	seedBinding(t, st, uid)
	spec := storage.HistoricalRecomputeClaimSpec{
		RunID: uuid.NewString(), UserID: uid, Provider: "coros",
		AnalysisAsOfDay: "2026-06-30", TargetFromDay: "2025-07-02", TargetToDay: "2026-06-30",
		BindingRevision: 1, PolicyVersion: 3, PolicyRevision: 0,
		InputFingerprint: "fp", DaysTotal: 365,
	}
	type result struct {
		runID   string
		created bool
	}
	resCh := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := spec
			if i == 1 {
				s.RunID = uuid.NewString() // same identity, distinct pre-generated id
			}
			claim, err := st.ClaimOrCreateHistoricalRecomputeRun(context.Background(), s)
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
				return
			}
			resCh <- result{runID: claim.Run.RunID, created: claim.Created}
		}(i)
	}
	wg.Wait()
	close(resCh)
	var runs []result
	for r := range resCh {
		runs = append(runs, r)
	}
	if len(runs) != 2 {
		t.Fatalf("claims returned %d results", len(runs))
	}
	if runs[0].runID != runs[1].runID {
		t.Fatalf("racing claims created two runs: %s vs %s", runs[0].runID, runs[1].runID)
	}
	active, err := st.ActiveHistoricalRecomputeRunByUser(context.Background(), uid)
	if err != nil || active == nil {
		t.Fatalf("active run: %+v %v", active, err)
	}
}

func sameID(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func fptr(v float64) *float64 { return &v }

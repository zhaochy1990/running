package historicalcalibration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/storage"
)

func replayRunSince(t *testing.T, admin replayAdmin, user string, since time.Time) *storage.HistoricalRecomputeRun {
	t.Helper()
	var runs []storage.HistoricalRecomputeRun
	if err := admin.db.Where("user_id = ? AND created_at >= ?", user, since).Order("created_at DESC").Limit(1).Find(&runs).Error; err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		return nil
	}
	return &runs[0]
}

func replayWaitRunTerminal(t *testing.T, ctx context.Context, admin replayAdmin, user string, since time.Time) (*storage.HistoricalRecomputeRun, time.Duration) {
	t.Helper()
	started := time.Now()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if run := replayRunSince(t, admin, user, since); run != nil && run.Terminal() {
			return run, time.Since(started)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the run started at %s did not finish", since.Format(time.RFC3339))
		case <-ticker.C:
		}
	}
}

func replayWaitRunCheckpoint(t *testing.T, ctx context.Context, admin replayAdmin, user string, since time.Time) (*storage.HistoricalRecomputeRun, map[string]replayLedgerRow) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if run := replayRunSince(t, admin, user, since); run != nil && run.CheckpointDay != nil {
			return run, replayLedger(t, admin, run.RunID)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the run started at %s never committed a batch", since.Format(time.RFC3339))
		case <-ticker.C:
		}
	}
}

func replayFleetJobs(t *testing.T, admin replayAdmin, user string, since time.Time) (total, byNew, byOld int64) {
	t.Helper()
	var row struct {
		Total     int64
		WithStats int64
	}
	if err := admin.db.Raw("SELECT COUNT(*) AS total, COALESCE(SUM(result_json LIKE '%\"stats\"%'), 0) AS with_stats FROM jobs WHERE user_id = ? AND job_type = ? AND created_at >= ?", user, JobType, since).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Total, row.WithStats, row.Total - row.WithStats
}

func replayWaitOtherJobRunning(t *testing.T, ctx context.Context, admin replayAdmin, user, excludeJobID string, since time.Time) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var n int64
		if err := admin.db.Table("jobs").Where("user_id = ? AND job_type = ? AND status = ? AND id <> ? AND created_at >= ?", user, JobType, "running", excludeJobID, since).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the old worker never started a second job")
		case <-ticker.C:
		}
	}
}

func TestHistoricalCalibrationRealDataMixedFleetReplay(t *testing.T) {
	oldBinary := os.Getenv("STRIDE_T07_REPLAY_OLD_WORKER_BIN")
	if oldBinary == "" {
		t.Skip("opt-in devops#1103 rollout check: set STRIDE_T07_REPLAY_OLD_WORKER_BIN to a test binary of the previous worker (same helper process test) plus the broker replay env to hand one T07 run over between an old and a new worker sharing the queue")
	}
	user, dsn := replayTarget(t)
	asOfDay := replayAsOfDay()
	st, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	admin := openReplayAdmin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Hour)
	defer cancel()
	enq := openReplayEnqueuer(t, ctx, st)
	baseline := replayBrokerPass(t, ctx, st, enq, admin, user, asOfDay, "cold")
	t.Logf("baseline bundle=%s", baseline.result.BundleFingerprint)

	admin.resetOutputs(t, user)
	admin.resetEvidence(t, user)
	old := startReplayWorkerBinary(t, oldBinary)
	since := time.Now()
	requestID, _ := enqueueReplayRequest(t, ctx, enq, user, asOfDay, "mixed-old-first")
	interrupted, committed := replayWaitRunCheckpoint(t, ctx, admin, user, since)
	replayWaitOtherJobRunning(t, ctx, admin, user, requestID, since)
	fresh := startReplayWorker(t)
	old.kill(t)
	oldFirst, oldFirstTook := replayWaitRunTerminal(t, ctx, admin, user, since)
	fresh.stop(t)
	total, byNew, byOld := replayFleetJobs(t, admin, user, since)
	t.Logf("old-first: state=%s chunk_seq=%d days=%d/%d/%d old_committed_through=%s jobs=%d new=%d old=%d killed_old_to_done=%s bundle=%s",
		oldFirst.State, oldFirst.ChunkSeq, oldFirst.DaysReady, oldFirst.DaysPartial, oldFirst.DaysUnavailable, *interrupted.CheckpointDay, total, byNew, byOld, oldFirstTook.Round(time.Millisecond), derefStr(oldFirst.BundleFingerprint))
	if oldFirst.State != storage.HistoricalRecomputeStateCompleted || derefStr(oldFirst.BundleFingerprint) != baseline.result.BundleFingerprint || oldFirst.DaysTotal != TargetDays {
		t.Fatalf("the run the old worker started and the new worker finished froze %s over %d days in %s, want %s over %d", derefStr(oldFirst.BundleFingerprint), oldFirst.DaysTotal, oldFirst.State, baseline.result.BundleFingerprint, TargetDays)
	}
	if byOld == 0 || byNew == 0 {
		t.Fatalf("the run was not mixed: %d old jobs, %d new jobs", byOld, byNew)
	}
	after := replayLedger(t, admin, oldFirst.RunID)
	if len(after) != TargetDays {
		t.Fatalf("the mixed ledger covers %d days", len(after))
	}
	for day, row := range committed {
		if after[day] != row {
			t.Fatalf("day %s committed by the old worker changed: %+v, was %+v", day, after[day], row)
		}
	}

	admin.resetOutputs(t, user)
	admin.resetEvidence(t, user)
	freshSecond := startReplayWorker(t)
	since = time.Now()
	enqueueReplayRequest(t, ctx, enq, user, asOfDay, "mixed-new-first")
	interrupted, committed = replayWaitRunCheckpoint(t, ctx, admin, user, since)
	freshSecond.kill(t)
	oldSecond := startReplayWorkerBinary(t, oldBinary)
	newFirst, newFirstTook := replayWaitRunTerminal(t, ctx, admin, user, since)
	oldSecond.stop(t)
	total, byNew, byOld = replayFleetJobs(t, admin, user, since)
	t.Logf("new-first: state=%s chunk_seq=%d days=%d/%d/%d interrupted_after=%s jobs=%d new=%d old=%d took=%s bundle=%s",
		newFirst.State, newFirst.ChunkSeq, newFirst.DaysReady, newFirst.DaysPartial, newFirst.DaysUnavailable, *interrupted.CheckpointDay, total, byNew, byOld, newFirstTook.Round(time.Millisecond), derefStr(newFirst.BundleFingerprint))
	if newFirst.RunID != interrupted.RunID || newFirst.State != storage.HistoricalRecomputeStateCompleted || derefStr(newFirst.BundleFingerprint) != baseline.result.BundleFingerprint {
		t.Fatalf("the run the new worker started and the old worker finished is %s in %s with bundle %s, want %s completed with %s", newFirst.RunID, newFirst.State, derefStr(newFirst.BundleFingerprint), interrupted.RunID, baseline.result.BundleFingerprint)
	}
	if byOld == 0 {
		t.Fatalf("no old-version job took part in the second run")
	}
	after = replayLedger(t, admin, newFirst.RunID)
	if len(after) != TargetDays {
		t.Fatalf("the takeover ledger covers %d days", len(after))
	}
	for day, row := range committed {
		if after[day] != row {
			t.Fatalf("day %s committed by the new worker changed under the old worker: %+v, was %+v", day, after[day], row)
		}
	}
}

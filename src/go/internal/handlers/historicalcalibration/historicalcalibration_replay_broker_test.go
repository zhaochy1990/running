package historicalcalibration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/mq"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/storage"
)

const (
	replayWorkerFlag     = "STRIDE_T07_REPLAY_WORKER"
	replayWorkerReady    = "T07_REPLAY_WORKER_READY"
	replayCurveReadEvent = "tsblob_get_ok"
	replayWorkQueue      = "t07.replay.jobs"
)

var replayTopology = mq.Topology{Work: replayWorkQueue, Retry: replayWorkQueue + ".retry", Poison: replayWorkQueue + ".poison"}

func replayDuration(t *testing.T, name string, fallback time.Duration) time.Duration {
	t.Helper()
	if v := os.Getenv(name); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return d
	}
	return fallback
}

func replayBrokerLabel() string {
	u, err := url.Parse(os.Getenv("STRIDE_T07_REPLAY_AMQP_URL"))
	if err != nil {
		return ""
	}
	if _, has := u.User.Password(); has {
		u.User = url.User(u.User.Username())
	}
	return u.String() + " " + replayTopology.Work
}

func replayBlobStoreLabel() string {
	if os.Getenv("STRIDE_T07_REPLAY_BROKER_STORE") == "file" {
		return "file " + os.Getenv("STRIDE_T07_REPLAY_BLOBS")
	}
	return "cos " + os.Getenv("STRIDE_T07_REPLAY_COS_BUCKET") + "/" + os.Getenv("STRIDE_T07_REPLAY_COS_REGION")
}

func replayDispatcher(store *storage.Store, pub *mq.Publisher, lease time.Duration) *job.Dispatcher {
	enq := job.NewStoreEnqueuer(store.Jobs(), pub)
	orch := pipeline.New(store.Pipelines(), enq, pipeline.NewRegistry())
	reg := job.NewRegistry()
	reg.MustRegister(JobType, New(Config{Store: store, Enabled: true}))
	return job.NewDispatcher(store.Jobs(), reg, pub, orch,
		job.RetryPolicy{MaxAttempts: 5, BaseBackoff: 5 * time.Second, MaxBackoff: 5 * time.Minute},
		job.WithLogger(zap.NewNop()), job.WithLease(lease))
}

func TestHistoricalCalibrationReplayWorkerProcess(t *testing.T) {
	if os.Getenv(replayWorkerFlag) != "1" {
		t.Skip("helper process started by TestHistoricalCalibrationRealDataBrokerReplay")
	}
	_, dsn := replayTarget(t)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetTSBlobStore(replayBlobStore(t))
	for _, migrate := range []func(context.Context) error{store.AutoMigrate, store.AutoMigrateWatch, store.AutoMigrateHistoricalRecompute, store.AutoMigrateHistoricalMetrics} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := mq.DialWithRetry(ctx, os.Getenv("STRIDE_T07_REPLAY_AMQP_URL"), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.DeclareTopology(replayTopology); err != nil {
		t.Fatal(err)
	}
	pub, err := conn.NewPublisher(replayTopology)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	consumer, err := conn.NewConsumer(replayTopology, 1, mq.WithConsumerLogger(zap.NewNop()))
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	lease := replayDuration(t, "STRIDE_T07_REPLAY_CLAIM_LEASE", 2*time.Minute)
	dispatcher := replayDispatcher(store, pub, lease)
	reclaimed := make(chan struct{})
	go func() {
		defer close(reclaimed)
		_, _ = dispatcher.ReclaimStale(ctx, lease)
		ticker := time.NewTicker(replayDuration(t, "STRIDE_T07_REPLAY_RECLAIM_INTERVAL", 30*time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = dispatcher.ReclaimStale(ctx, lease)
			}
		}
	}()
	fmt.Println(replayWorkerReady)
	_ = consumer.Run(ctx, dispatcher.Dispatch)
	stop()
	<-reclaimed
}

type replayWorkerProcess struct {
	cmd     *exec.Cmd
	logPath string
	logFile *os.File
	done    chan error
	stopped bool
}

func waitForReplayReady(scanner *bufio.Scanner, logFile *os.File) error {
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = io.WriteString(logFile, line+"\n")
		if strings.Contains(line, replayWorkerReady) {
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return errors.New("replay worker exited before it was ready")
}

func startReplayWorker(t *testing.T) *replayWorkerProcess {
	t.Helper()
	return startReplayWorkerBinary(t, os.Args[0])
}

func startReplayWorkerBinary(t *testing.T, binary string) *replayWorkerProcess {
	t.Helper()
	dir := os.Getenv("STRIDE_T07_REPLAY_REPORT_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(dir, "t07-replay-worker-"+time.Now().Format("150405.000000")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logFile.Close() })
	cmd := exec.Command(binary, "-test.run=^TestHistoricalCalibrationReplayWorkerProcess$", "-test.v", "-test.timeout=120m")
	cmd.Env = append(os.Environ(), replayWorkerFlag+"=1")
	cmd.Stderr = logFile
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := &replayWorkerProcess{cmd: cmd, logPath: logFile.Name(), logFile: logFile, done: make(chan error, 1)}
	ready := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		ready <- waitForReplayReady(scanner, logFile)
		_, _ = io.Copy(logFile, stdout)
		w.done <- cmd.Wait()
	}()
	select {
	case err := <-ready:
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("the replay worker failed to start: %v (log %s)", err, w.logPath)
		}
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the replay worker was not ready within 60s (log %s)", w.logPath)
	}
	return w
}

func (w *replayWorkerProcess) awaitExit(timeout time.Duration) {
	select {
	case <-w.done:
	case <-time.After(timeout):
		_ = w.cmd.Process.Kill()
		<-w.done
	}
}

func (w *replayWorkerProcess) kill(t *testing.T) {
	t.Helper()
	if err := w.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	w.awaitExit(30 * time.Second)
}

func (w *replayWorkerProcess) stop(t *testing.T) {
	t.Helper()
	if w.stopped {
		return
	}
	w.stopped = true
	if err := w.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = w.cmd.Process.Kill()
	}
	w.awaitExit(45 * time.Second)
	_ = w.logFile.Sync()
}

func (w *replayWorkerProcess) curveReads() int {
	raw, err := os.ReadFile(w.logPath)
	if err != nil {
		return -1
	}
	return strings.Count(string(raw), replayCurveReadEvent)
}

type brokerPass struct {
	JobID            string     `json:"job_id"`
	Attempts         int        `json:"attempts"`
	JobDurationMS    int64      `json:"job_created_to_completed_ms"`
	EnqueueToDoneMS  int64      `json:"enqueue_to_observed_done_ms"`
	CurveReadLogRows int        `json:"curve_read_log_rows"`
	WorkerLog        string     `json:"worker_log"`
	Timing           passReport `json:"timing"`
	result           runResult
}

type brokerRecovery struct {
	Pass                 brokerPass `json:"pass"`
	InterruptedAfterDays int        `json:"interrupted_after_days"`
	ResumedDays          int        `json:"resumed_days"`
	KilledToDoneMS       int64      `json:"killed_to_done_ms"`
	CommittedDaysKept    bool       `json:"committed_days_kept"`
	KilledWorkerLog      string     `json:"killed_worker_log"`
	KilledWorkerReads    int        `json:"killed_worker_curve_read_log_rows"`
}

type brokerReplayReport struct {
	User              string             `json:"user"`
	AsOfDay           string             `json:"as_of_day"`
	TargetDays        int                `json:"target_days"`
	InputFingerprint  string             `json:"input_fingerprint"`
	CodeVersion       string             `json:"code_version"`
	Database          string             `json:"database"`
	Broker            string             `json:"broker"`
	BlobStore         string             `json:"blob_store"`
	ClaimLeaseMS      int64              `json:"claim_lease_ms"`
	ReclaimIntervalMS int64              `json:"reclaim_interval_ms"`
	Cold              brokerPass         `json:"cold"`
	Hot               brokerPass         `json:"hot"`
	Recovery          *brokerRecovery    `json:"recovery,omitempty"`
	FailedBatch       *brokerFailedBatch `json:"failed_batch,omitempty"`
}

type replayLedgerRow struct {
	Day         string `gorm:"column:day"`
	SnapshotID  uint64 `gorm:"column:snapshot_id"`
	Fingerprint string `gorm:"column:fingerprint"`
	CreatedAt   string `gorm:"column:created_at"`
}

func openReplayEnqueuer(t *testing.T, ctx context.Context, store *storage.Store) *job.StoreEnqueuer {
	t.Helper()
	conn, err := mq.DialWithRetry(ctx, os.Getenv("STRIDE_T07_REPLAY_AMQP_URL"), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.DeclareTopology(replayTopology); err != nil {
		t.Fatal(err)
	}
	pub, err := conn.NewPublisher(replayTopology)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	return job.NewStoreEnqueuer(store.Jobs(), pub)
}

func enqueueReplayRequest(t *testing.T, ctx context.Context, enq *job.StoreEnqueuer, user, asOfDay, name string) (string, time.Time) {
	t.Helper()
	input, err := json.Marshal(jobInput{Request: true, AsOfDay: asOfDay})
	if err != nil {
		t.Fatal(err)
	}
	enqueued := time.Now()
	jobID, err := enq.Enqueue(ctx, job.EnqueueSpec{Type: JobType, UserID: user, InputJSON: string(input),
		IdempotencyKey: fmt.Sprintf("t07-replay-%s-%s-%d", name, user[:8], enqueued.UnixNano())})
	if err != nil {
		t.Fatalf("enqueue the %s request: %v", name, err)
	}
	return jobID, enqueued
}

func waitReplayJob(t *testing.T, ctx context.Context, store *storage.Store, jobID string) (*job.Job, time.Time) {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		j, err := store.Jobs().Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status.Terminal() {
			return j, time.Now()
		}
		select {
		case <-ctx.Done():
			t.Fatalf("gave up waiting for job %s in status %s", jobID, j.Status)
		case <-ticker.C:
		}
	}
}

func brokerPassOf(t *testing.T, name string, j *job.Job, enqueued, done time.Time, worker *replayWorkerProcess) brokerPass {
	t.Helper()
	if j.Status != job.StatusDone {
		t.Fatalf("the %s job ended %s %s/%s (log %s)", name, j.Status, j.ErrorCode, j.ErrorMessage, worker.logPath)
	}
	var result runResult
	if err := json.Unmarshal([]byte(j.ResultJSON), &result); err != nil {
		t.Fatalf("the %s job result: %v", name, err)
	}
	if result.Status != storage.HistoricalRecomputeStateCompleted && result.Status != storage.HistoricalRecomputeStateCompletedWithGaps {
		t.Fatalf("the %s job reported %s %s (log %s)", name, result.Status, result.SupersedeReason, worker.logPath)
	}
	out := brokerPass{
		JobID: j.ID, Attempts: j.Attempts, EnqueueToDoneMS: done.Sub(enqueued).Milliseconds(),
		CurveReadLogRows: worker.curveReads(), WorkerLog: worker.logPath,
		Timing: reportOf("broker "+name, "", result), result: result,
	}
	if j.CompletedAt != nil {
		out.JobDurationMS = j.CompletedAt.Sub(j.CreatedAt).Milliseconds()
	}
	return out
}

func replayBrokerPass(t *testing.T, ctx context.Context, store *storage.Store, enq *job.StoreEnqueuer, admin replayAdmin, user, asOfDay, name string) brokerPass {
	t.Helper()
	admin.resetOutputs(t, user)
	if name == "cold" {
		admin.resetEvidence(t, user)
	}
	worker := startReplayWorker(t)
	jobID, enqueued := enqueueReplayRequest(t, ctx, enq, user, asOfDay, name)
	j, done := waitReplayJob(t, ctx, store, jobID)
	worker.stop(t)
	return brokerPassOf(t, name, j, enqueued, done, worker)
}

func replayActiveRun(t *testing.T, admin replayAdmin, user string) *storage.HistoricalRecomputeRun {
	t.Helper()
	var runs []storage.HistoricalRecomputeRun
	if err := admin.db.Where("user_id = ? AND state IN ?", user, []string{storage.HistoricalRecomputeStatePending, storage.HistoricalRecomputeStateRunning}).
		Order("created_at DESC").Limit(1).Find(&runs).Error; err != nil {
		t.Fatal(err)
	}
	if len(runs) == 0 {
		return nil
	}
	return &runs[0]
}

func replayLedger(t *testing.T, admin replayAdmin, runID string) map[string]replayLedgerRow {
	t.Helper()
	var rows []replayLedgerRow
	if err := admin.db.Raw("SELECT day, IFNULL(snapshot_id, 0) AS snapshot_id, fingerprint, CAST(created_at AS CHAR) AS created_at FROM historical_recompute_days WHERE run_id = ? ORDER BY day", runID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make(map[string]replayLedgerRow, len(rows))
	for _, row := range rows {
		out[row.Day] = row
	}
	return out
}

func replayRecoveryPass(t *testing.T, ctx context.Context, store *storage.Store, enq *job.StoreEnqueuer, admin replayAdmin, user, asOfDay string, uninterrupted runResult) brokerRecovery {
	t.Helper()
	admin.resetOutputs(t, user)
	admin.resetEvidence(t, user)
	killed := startReplayWorker(t)
	jobID, enqueued := enqueueReplayRequest(t, ctx, enq, user, asOfDay, "recovery")
	var interrupted *storage.HistoricalRecomputeRun
	var committed map[string]replayLedgerRow
	for committed == nil {
		if run := replayActiveRun(t, admin, user); run != nil && run.CheckpointDay != nil {
			interrupted = run
			committed = replayLedger(t, admin, run.RunID)
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the recovery run never committed a batch")
		case <-time.After(20 * time.Millisecond):
		}
	}
	killed.kill(t)
	killedAt := time.Now()
	killedLog, killedReads := killed.logPath, killed.curveReads()
	resumed := startReplayWorker(t)
	j, done := waitReplayJob(t, ctx, store, jobID)
	resumed.stop(t)
	out := brokerRecovery{Pass: brokerPassOf(t, "recovery", j, enqueued, done, resumed), InterruptedAfterDays: len(committed),
		KilledToDoneMS: done.Sub(killedAt).Milliseconds(), KilledWorkerLog: killedLog, KilledWorkerReads: killedReads}
	result := out.Pass.result
	run := mustRun(t, store, interrupted.RunID)
	after := replayLedger(t, admin, interrupted.RunID)
	for day, row := range committed {
		if after[day] != row {
			t.Fatalf("day %s changed after the takeover: %+v, was %+v", day, after[day], row)
		}
	}
	out.CommittedDaysKept, out.ResumedDays = true, result.DaysProcessed
	if result.RunID != interrupted.RunID {
		t.Fatalf("the resumed job ran %s, want the interrupted run %s", result.RunID, interrupted.RunID)
	}
	if len(committed) >= TargetDays || len(after) != TargetDays {
		t.Fatalf("the interrupted run settled %d days and the resumed ledger covers %d, want fewer than %d and %d", len(committed), len(after), TargetDays, TargetDays)
	}
	if result.BundleFingerprint != uninterrupted.BundleFingerprint || derefStr(run.BundleFingerprint) != uninterrupted.BundleFingerprint {
		t.Fatalf("the resumed run froze %s / %s, want the uninterrupted bundle %s", result.BundleFingerprint, derefStr(run.BundleFingerprint), uninterrupted.BundleFingerprint)
	}
	if j.Attempts != 2 {
		t.Fatalf("the recovered job records %d attempts, want 2: the killed worker's and the takeover's", j.Attempts)
	}
	return out
}

type brokerFailedBatch struct {
	Pass                 brokerPass `json:"pass"`
	FailedAfterDays      int        `json:"failed_after_days"`
	ResumedDays          int        `json:"resumed_days"`
	CommittedDaysKept    bool       `json:"committed_days_kept"`
	FailedBatchSnapshots int        `json:"failed_batch_snapshot_rows_after_failure"`
	KilledToDoneMS       int64      `json:"killed_to_done_ms"`
}

const (
	replayFaultTable   = "t07_replay_batch_fault"
	replayFaultTrigger = "t07_replay_fail_ledger"
)

func (a replayAdmin) installBatchFault(t *testing.T) {
	t.Helper()
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS " + replayFaultTable + " (id TINYINT PRIMARY KEY, fail TINYINT NOT NULL)",
		"INSERT IGNORE INTO " + replayFaultTable + " (id, fail) VALUES (1, 0)",
		"DROP TRIGGER IF EXISTS " + replayFaultTrigger,
		"CREATE TRIGGER " + replayFaultTrigger + " BEFORE INSERT ON historical_recompute_days FOR EACH ROW BEGIN IF (SELECT fail FROM " + replayFaultTable + " WHERE id = 1) = 1 THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 't07 replay: injected ledger write failure'; END IF; END",
	} {
		if err := a.db.Exec(stmt).Error; err != nil {
			t.Fatalf("install the batch write fault: %v", err)
		}
	}
	t.Cleanup(func() {
		_ = a.db.Exec("DROP TRIGGER IF EXISTS " + replayFaultTrigger).Error
		_ = a.db.Exec("DROP TABLE IF EXISTS " + replayFaultTable).Error
	})
}

func (a replayAdmin) setBatchFault(fail bool) {
	a.db.Exec("UPDATE "+replayFaultTable+" SET fail = ? WHERE id = 1", fail)
}

func waitReplayJobRetry(t *testing.T, ctx context.Context, store *storage.Store, jobID string) *job.Job {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		j, err := store.Jobs().Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == job.StatusQueued && j.ErrorCode == job.RetryableErrorCode {
			return j
		}
		if j.Status.Terminal() {
			t.Fatalf("the job ended %s %s/%s before the injected failure could be observed", j.Status, j.ErrorCode, j.ErrorMessage)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("gave up waiting for job %s to be scheduled for retry (status %s)", jobID, j.Status)
		case <-ticker.C:
		}
	}
}

func replaySnapshotsAfter(t *testing.T, admin replayAdmin, user, day string) int64 {
	t.Helper()
	var n int64
	if err := admin.db.Table("running_calibration_snapshot").Where("user_id = ? AND algorithm_version = 3 AND as_of_date > ?", user, day).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func replayFailedBatchPass(t *testing.T, ctx context.Context, store *storage.Store, enq *job.StoreEnqueuer, admin replayAdmin, user, asOfDay string, uninterrupted runResult) brokerFailedBatch {
	t.Helper()
	admin.resetOutputs(t, user)
	admin.resetEvidence(t, user)
	admin.installBatchFault(t)
	worker := startReplayWorker(t)
	jobID, enqueued := enqueueReplayRequest(t, ctx, enq, user, asOfDay, "failed-batch")
	var runID, checkpoint string
	var committed map[string]replayLedgerRow
	for committed == nil {
		if run := replayActiveRun(t, admin, user); run != nil && run.CheckpointDay != nil {
			runID, checkpoint, committed = run.RunID, *run.CheckpointDay, replayLedger(t, admin, run.RunID)
			admin.setBatchFault(true)
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the failed-batch run never committed a batch")
		case <-time.After(20 * time.Millisecond):
		}
	}
	failed := waitReplayJobRetry(t, ctx, store, jobID)
	worker.kill(t)
	killedAt := time.Now()
	after := replayLedger(t, admin, runID)
	out := brokerFailedBatch{FailedAfterDays: len(committed), FailedBatchSnapshots: int(replaySnapshotsAfter(t, admin, user, checkpoint))}
	out.CommittedDaysKept = len(after) == len(committed)
	for day, row := range committed {
		if after[day] != row {
			out.CommittedDaysKept = false
		}
	}
	admin.setBatchFault(false)
	resumed := startReplayWorker(t)
	j, done := waitReplayJob(t, ctx, store, jobID)
	resumed.stop(t)
	out.Pass, out.KilledToDoneMS = brokerPassOf(t, "failed-batch", j, enqueued, done, resumed), done.Sub(killedAt).Milliseconds()
	out.ResumedDays = out.Pass.result.DaysProcessed
	if !out.CommittedDaysKept || out.FailedBatchSnapshots != 0 {
		t.Fatalf("the failed batch leaked: committed days kept=%v, snapshots after the checkpoint %d, error %s", out.CommittedDaysKept, out.FailedBatchSnapshots, failed.ErrorMessage)
	}
	final := replayLedger(t, admin, runID)
	if len(final) != TargetDays || out.Pass.result.BundleFingerprint != uninterrupted.BundleFingerprint || out.Pass.result.RunID != runID {
		t.Fatalf("the run after the failed batch settled %d days on run %s with bundle %s, want %d days on %s with %s", len(final), out.Pass.result.RunID, out.Pass.result.BundleFingerprint, TargetDays, runID, uninterrupted.BundleFingerprint)
	}
	if j.Attempts != 2 {
		t.Fatalf("the job records %d attempts after one injected failure, want 2", j.Attempts)
	}
	return out
}

func writeBrokerReplayReport(t *testing.T, report brokerReplayReport) string {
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
	path := filepath.Join(dir, fmt.Sprintf("t07-broker-replay-%s-%s.json", report.User, report.AsOfDay))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func logBrokerPass(t *testing.T, p brokerPass) {
	t.Helper()
	r := p.Timing
	t.Logf("%-24s wall=%dms job=%dms enqueue_to_done=%dms attempts=%d queue=%dms evidence=%dms compute=%dms write=%dms freeze=%dms curve_reads=%d unique=%d reused=%d built=%d batches=%d curve_log_rows=%d bundle=%s",
		r.Name, r.WallMS, p.JobDurationMS, p.EnqueueToDoneMS, p.Attempts, r.QueueWaitMS, r.EvidenceMS, r.ComputeMS, r.WriteMS, r.FreezeMS,
		r.CurveReads, r.UniqueCurves, r.EvidenceReused, r.EvidenceBuilt, r.Batches, p.CurveReadLogRows, r.Bundle)
}

func TestHistoricalCalibrationRealDataBrokerReplay(t *testing.T) {
	if os.Getenv("STRIDE_T07_REPLAY_AMQP_URL") == "" {
		t.Skip("opt-in devops#1103 real-data acceptance: set STRIDE_T07_REPLAY_AMQP_URL (a disposable RabbitMQ) plus the replay env and STRIDE_T07_REPLAY_COS_* (or STRIDE_T07_REPLAY_BROKER_STORE=file) to drive T07 through the real job store, broker, dispatcher and lease reclaim on the athlete's real data")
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

	cold := replayBrokerPass(t, ctx, st, enq, admin, user, asOfDay, "cold")
	if cold.result.Stats.CurveReads != cold.result.Stats.EvidenceBuilt || cold.result.Stats.UniqueCurves != cold.result.Stats.EvidenceBuilt || cold.result.Stats.EvidenceReused != 0 {
		t.Fatalf("a cold run must read every curve it builds exactly once: %+v", cold.result.Stats)
	}
	if n := admin.evidenceRows(t, user); n != int64(cold.result.Stats.EvidenceBuilt) {
		t.Fatalf("the cold run built %d evidence rows but persisted %d", cold.result.Stats.EvidenceBuilt, n)
	}
	if cold.CurveReadLogRows != cold.result.Stats.CurveReads {
		t.Fatalf("the worker logged %d curve reads, the handler counted %d (log %s)", cold.CurveReadLogRows, cold.result.Stats.CurveReads, cold.WorkerLog)
	}
	hot := replayBrokerPass(t, ctx, st, enq, admin, user, asOfDay, "hot")
	if hot.result.Stats.CurveReads != 0 || hot.result.Stats.EvidenceBuilt != 0 || hot.result.Stats.EvidenceReused != cold.result.Stats.EvidenceBuilt || hot.CurveReadLogRows != 0 {
		t.Fatalf("a hot run must reuse the prepared evidence and read no curve: %+v (log %s)", hot.result.Stats, hot.WorkerLog)
	}
	if cold.result.InputFingerprint != hot.result.InputFingerprint || cold.result.BundleFingerprint != hot.result.BundleFingerprint || hot.result.AnalysisAsOfDay != asOfDay {
		t.Fatalf("the broker cold and hot runs disagree: cold %+v, hot %+v", cold.result, hot.result)
	}
	for _, p := range []brokerPass{cold, hot} {
		run := mustRun(t, st, p.result.RunID)
		if run.DaysTotal != TargetDays || derefStr(run.CheckpointDay) != asOfDay || p.result.DaysProcessed != TargetDays || p.Attempts != 1 {
			t.Fatalf("the %s run %s covers %d days, processed %d, checkpoint %s, attempts %d", p.Timing.Name, run.RunID, run.DaysTotal, p.result.DaysProcessed, derefStr(run.CheckpointDay), p.Attempts)
		}
	}
	recovery := replayRecoveryPass(t, ctx, st, enq, admin, user, asOfDay, cold.result)
	failedBatch := replayFailedBatchPass(t, ctx, st, enq, admin, user, asOfDay, cold.result)
	report := brokerReplayReport{
		User: user, AsOfDay: asOfDay, TargetDays: TargetDays, InputFingerprint: cold.result.InputFingerprint,
		CodeVersion: codeVersion(), Database: replayDatabaseLabel(), Broker: replayBrokerLabel(), BlobStore: replayBlobStoreLabel(),
		ClaimLeaseMS:      replayDuration(t, "STRIDE_T07_REPLAY_CLAIM_LEASE", 2*time.Minute).Milliseconds(),
		ReclaimIntervalMS: replayDuration(t, "STRIDE_T07_REPLAY_RECLAIM_INTERVAL", 30*time.Second).Milliseconds(),
		Cold:              cold, Hot: hot, Recovery: &recovery, FailedBatch: &failedBatch,
	}
	path := writeBrokerReplayReport(t, report)
	logReplayFile(t, &replayFile{User: user, AsOfDay: asOfDay, InputFingerprint: cold.result.InputFingerprint, CodeVersion: codeVersion(),
		BindingRevision: cold.result.BindingRevision, PolicyVersion: cold.result.PolicyVersion, PolicyRevision: cold.result.PolicyRevision,
		Database: report.Database, CurveStore: report.BlobStore})
	t.Logf("broker=%s claim_lease=%dms reclaim_interval=%dms report=%s", report.Broker, report.ClaimLeaseMS, report.ReclaimIntervalMS, path)
	for _, p := range []brokerPass{cold, hot, recovery.Pass, failedBatch.Pass} {
		logBrokerPass(t, p)
	}
	t.Logf("recovery interrupted_after_days=%d resumed_days=%d job_attempts=%d committed_days_kept=%v killed_worker_curve_read_log_rows=%d killed_to_done=%dms",
		recovery.InterruptedAfterDays, recovery.ResumedDays, recovery.Pass.Attempts, recovery.CommittedDaysKept, recovery.KilledWorkerReads, recovery.KilledToDoneMS)
	t.Logf("failed_batch failed_after_days=%d resumed_days=%d job_attempts=%d committed_days_kept=%v snapshots_after_checkpoint=%d killed_to_done=%dms",
		failedBatch.FailedAfterDays, failedBatch.ResumedDays, failedBatch.Pass.Attempts, failedBatch.CommittedDaysKept, failedBatch.FailedBatchSnapshots, failedBatch.KilledToDoneMS)
	if expect := os.Getenv("STRIDE_T07_REPLAY_EXPECT_BUNDLE"); expect != "" && expect != cold.result.BundleFingerprint {
		t.Fatalf("bundle %s, want %s", cold.result.BundleFingerprint, expect)
	}
}

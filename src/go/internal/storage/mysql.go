package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/tsstore"
)

// Store owns the GORM handle and exposes the job/pipeline stores.
type Store struct {
	db *gorm.DB
	// tsBlob is the injected timeseries blob backend for the Phase 1
	// dual-write (devops#785) and the Phase 2 pointer-first read (devops#786);
	// nil keeps the pre-blob behaviour. See SetTSBlobStore in tsblob.go and
	// readActivityBlob in tsread.go.
	tsBlob tsstore.Store
	// tsCache is the process-local LRU of decoded timeseries point sets
	// (devops#786 AC2), created in Open and used only by the blob read path.
	tsCache *tsPointCache
}

// Open connects to MySQL, forcing the DSN to parseTime=true & loc=UTC so
// timestamps never undergo an implicit timezone conversion (ADR 0003).
func Open(dsn string) (*Store, error) {
	normalized, err := forceUTCDSN(dsn)
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(mysql.Open(normalized), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		// Cache prepared statements: a sync issues the same INSERT/SELECT shapes
		// thousands of times, so preparing once per connection removes repeated
		// parse/plan round-trips. The cache is bounded (default is unbounded)
		// because CreateInBatches emits a distinct SQL shape per final-batch row
		// count (a marathon's timeseries vs a short jog), so in the long-lived
		// worker an unbounded LRU would accumulate shapes across users until it
		// hit MySQL's max_prepared_stmt_count (default 16382). At MaxSize*MaxOpen
		// = 256*25 the server-side statement count stays well under that ceiling.
		PrepareStmt:        true,
		PrepareStmtMaxSize: 256,
		PrepareStmtTTL:     10 * time.Minute,
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	})
	if err != nil {
		return nil, fmt.Errorf("storage: open mysql: %w", err)
	}
	if err := tunePool(db); err != nil {
		return nil, err
	}
	return &Store{db: db, tsCache: newTSPointCache(tsReadCacheEntries)}, nil
}

// tunePool sizes the underlying database/sql connection pool. The default idle
// cap is 2, which serializes the parallel detail-fetch committer and other
// concurrent queries onto too few connections and churns TCP/TLS to Azure MySQL.
// Lifetimes bound how long a connection is reused so managed MySQL's own idle
// cutoff never hands us a dead connection.
func tunePool(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("storage: pool handle: %w", err)
	}
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(10)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	return nil
}

// forceUTCDSN parses a go-sql-driver DSN and forces parseTime + UTC location and
// session time zone. It returns an error if the DSN is unparseable.
func forceUTCDSN(dsn string) (string, error) {
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		return "", fmt.Errorf("storage: parse dsn: %w", err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	return cfg.FormatDSN(), nil
}

// AutoMigrate creates/updates the jobs and pipeline_runs tables. It first
// applies a transitional rename of the legacy partition_key/user_id columns to
// the new user_id (subject) / created_by (actor) shape, so an existing database
// upgrades in place; on a fresh database the renames are skipped and the tables
// are created directly in the new shape.
func (s *Store) AutoMigrate(ctx context.Context) error {
	db := s.db.WithContext(ctx)
	if err := s.migrateLegacyPartitionColumns(db); err != nil {
		return err
	}
	if err := db.AutoMigrate(&jobModel{}, &pipelineRunModel{}); err != nil {
		return fmt.Errorf("storage: automigrate: %w", err)
	}
	return nil
}

// migrateLegacyPartitionColumns renames pre-rename columns/indexes to the new
// shape. Each step is guarded by a HasColumn/HasIndex check so it is idempotent
// and a no-op on a fresh database. AutoMigrate then reconciles types, nullability
// and rebuilds the new indexes.
func (s *Store) migrateLegacyPartitionColumns(db *gorm.DB) error {
	m := db.Migrator()

	if m.HasTable(&jobModel{}) {
		if m.HasColumn(&jobModel{}, "partition_key") && !m.HasColumn(&jobModel{}, "user_id") {
			if err := m.RenameColumn(&jobModel{}, "partition_key", "user_id"); err != nil {
				return fmt.Errorf("storage: rename jobs.partition_key: %w", err)
			}
		}
		for _, idx := range []string{"idx_jobs_partition", "uq_jobs_partition_idem"} {
			if m.HasIndex(&jobModel{}, idx) {
				if err := m.DropIndex(&jobModel{}, idx); err != nil {
					return fmt.Errorf("storage: drop jobs index %s: %w", idx, err)
				}
			}
		}
	}

	if m.HasTable(&pipelineRunModel{}) {
		// Order matters: the legacy user_id (triggerer) becomes created_by first,
		// then partition_key (subject) takes over the user_id column name.
		if m.HasColumn(&pipelineRunModel{}, "user_id") && !m.HasColumn(&pipelineRunModel{}, "created_by") {
			if err := m.RenameColumn(&pipelineRunModel{}, "user_id", "created_by"); err != nil {
				return fmt.Errorf("storage: rename pipeline_runs.user_id: %w", err)
			}
		}
		if m.HasColumn(&pipelineRunModel{}, "partition_key") {
			if err := m.RenameColumn(&pipelineRunModel{}, "partition_key", "user_id"); err != nil {
				return fmt.Errorf("storage: rename pipeline_runs.partition_key: %w", err)
			}
		}
		for _, idx := range []string{"idx_runs_partition", "uq_runs_partition_idem", "idx_runs_user"} {
			if m.HasIndex(&pipelineRunModel{}, idx) {
				if err := m.DropIndex(&pipelineRunModel{}, idx); err != nil {
					return fmt.Errorf("storage: drop pipeline_runs index %s: %w", idx, err)
				}
			}
		}
	}
	return nil
}

// Jobs returns the job.Store implementation.
func (s *Store) Jobs() job.Store { return &jobStore{db: s.db} }

// Pipelines returns the job.PipelineStore implementation.
func (s *Store) Pipelines() job.PipelineStore { return &pipelineStore{db: s.db} }

// JobByIdempotencyKey returns the job with the given idempotency key for the
// user, or a job.ErrNotFound. Used by the HTTP API to resolve a duplicate
// create (same key) back to the existing job.
func (s *Store) JobByIdempotencyKey(ctx context.Context, userID, key string) (*job.Job, error) {
	return (&jobStore{db: s.db}).byIdempotencyKey(ctx, userID, key)
}

// PipelineRunByIdempotencyKey returns the run with the given idempotency key for
// the user, or a job.ErrNotFound.
func (s *Store) PipelineRunByIdempotencyKey(ctx context.Context, userID, key string) (*job.PipelineRun, error) {
	return (&pipelineStore{db: s.db}).byIdempotencyKey(ctx, userID, key)
}

// PipelineRunsByUser returns the pipeline runs for userID (the subject), most
// recent first (capped at maxPipelineRunsPerUser). Used by GET
// /api/users/{uid}/pipelines.
func (s *Store) PipelineRunsByUser(ctx context.Context, userID string) ([]*job.PipelineRun, error) {
	return (&pipelineStore{db: s.db}).listByUser(ctx, userID)
}

// PipelineRunByID returns the run row by id, or a job.ErrNotFound. Used by the
// onboarding-sync reconcile (devops#1006) to observe an adopted legacy run.
func (s *Store) PipelineRunByID(ctx context.Context, runID string) (*job.PipelineRun, error) {
	return (&pipelineStore{db: s.db}).Get(ctx, runID)
}

// JobByID returns the job row by id, or a job.ErrNotFound. Used by the
// onboarding-sync reconcile (devops#1006) to observe stage dispatch jobs.
func (s *Store) JobByID(ctx context.Context, jobID string) (*job.Job, error) {
	return (&jobStore{db: s.db}).Get(ctx, jobID)
}

// ListAllPipelineRuns returns pipeline runs across all users (admin surface),
// newest first, filtered by the non-empty options and paginated. Used by the
// admin pipeline-status endpoint.
func (s *Store) ListAllPipelineRuns(ctx context.Context, opts job.PipelineListOptions) ([]*job.PipelineRun, int64, error) {
	return (&pipelineStore{db: s.db}).listAll(ctx, opts)
}

// TransitionJob applies a compare-and-set state change to a job row (ADR 0033).
// Returns job.ErrNotFound when the row is absent and job.ErrStateChanged when
// the From guard does not match.
func (s *Store) TransitionJob(ctx context.Context, jobID string, tr job.JobTransition) (*job.Job, error) {
	return (&jobStore{db: s.db}).transition(ctx, jobID, tr)
}

// ListAllJobs lists standalone jobs (pipeline_run_id empty) across all users,
// newest first, filtered and paginated. Together with ListAllPipelineRuns this
// is the unified admin async-run surface (ADR 0033).
func (s *Store) ListAllJobs(ctx context.Context, opts job.PipelineListOptions) ([]*job.Job, int64, error) {
	return (&jobStore{db: s.db}).listAll(ctx, opts)
}

// FailStaleRunningJobs fails every running job whose heartbeat is older than
// olderThan and whose job_type is in jobTypes, tagged with errorCode. An empty
// jobTypes matches every type. Returns how many rows were failed (ADR 0033).
func (s *Store) FailStaleRunningJobs(ctx context.Context, olderThan, now time.Time, errorCode string, jobTypes []string) (int64, error) {
	return (&jobStore{db: s.db}).failStaleRunning(ctx, olderThan, now, errorCode, jobTypes)
}

// mysqlErrNo returns the MySQL server error number if err is (or wraps) a
// *mysql.MySQLError, following the %w chain.
func mysqlErrNo(err error) (uint16, bool) {
	var me *gomysql.MySQLError
	if errors.As(err, &me) {
		return me.Number, true
	}
	return 0, false
}

// isDuplicateKey reports whether err is a MySQL duplicate-entry (1062) error,
// which fires when the unique (user_id, idempotency_key) index is violated.
func isDuplicateKey(err error) bool {
	n, ok := mysqlErrNo(err)
	return ok && n == 1062
}

// isDeadlock reports InnoDB's deadlock (1213) so a transaction can be retried
// once: after the rollback the loser observes the winner's committed rows and
// returns a stable domain error instead of a transient 500.
func isDeadlock(err error) bool {
	n, ok := mysqlErrNo(err)
	return ok && n == 1213
}

// deterministicWriteErrs are MySQL server error numbers where the SAME write
// fails identically on every retry: the row's data violates the schema, so a
// retry only burns the job's attempt budget before poisoning. These are
// integrity/data violations — NOT transient faults like deadlock (1213) or
// lock-wait timeout (1205), which stay retryable. Foreign-key (1452) is
// deliberately excluded: it can be a concurrency race that a retry resolves.
var deterministicWriteErrs = map[uint16]struct{}{
	1062: {}, // ER_DUP_ENTRY: unique-index violation (e.g. uq_watch_zones)
	1048: {}, // ER_BAD_NULL_ERROR: NULL into a NOT NULL column
	1406: {}, // ER_DATA_TOO_LONG: value wider than the column
	1366: {}, // ER_TRUNCATED_WRONG_VALUE_FOR_FIELD: wrong type/encoding for column
	1264: {}, // ER_WARN_DATA_OUT_OF_RANGE: numeric/datetime value out of column range (strict mode)
	1265: {}, // ER_WARN_DATA_TRUNCATED: value truncated for column (strict mode)
	1292: {}, // ER_TRUNCATED_WRONG_VALUE: bad datetime/number literal for column (strict mode)
	3819: {}, // ER_CHECK_CONSTRAINT_VIOLATED
}

// IsDeterministicWriteError reports whether err is a MySQL write failure that
// cannot be fixed by retrying (see deterministicWriteErrs). Job handlers use it
// to fail fast (job.NewPermanentError) instead of exhausting the retry budget on
// an error that will recur on every attempt.
func IsDeterministicWriteError(err error) bool {
	n, ok := mysqlErrNo(err)
	if !ok {
		return false
	}
	_, deterministic := deterministicWriteErrs[n]
	return deterministic
}

// Ping verifies connectivity (used by the health check).
func (s *Store) Ping(ctx context.Context) error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}

// Close releases the underlying connection pool.
func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// --- job.Store -----------------------------------------------------------

type jobStore struct{ db *gorm.DB }

func (s *jobStore) Create(ctx context.Context, j *job.Job) error {
	if strings.HasPrefix(j.IdempotencyKey, OnboardingSyncJobKeyPrefix) {
		return s.createLegacyOnboardingJob(ctx, j)
	}
	return s.create(ctx, j)
}

func (s *jobStore) create(ctx context.Context, j *job.Job) error {
	err := s.db.WithContext(ctx).Create(toJobModel(j)).Error
	if isDuplicateKey(err) {
		return job.ErrConflict
	}
	return err
}

func (s *jobStore) Get(ctx context.Context, jobID string) (*job.Job, error) {
	var m jobModel
	err := s.db.WithContext(ctx).
		Where("id = ?", jobID).
		First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, &job.ErrNotFound{Key: jobID}
	}
	if err != nil {
		return nil, err
	}
	return m.toDomain(), nil
}

// byIdempotencyKey looks up a job by (user_id, idempotency_key).
func (s *jobStore) byIdempotencyKey(ctx context.Context, userID, key string) (*job.Job, error) {
	var m jobModel
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND idempotency_key = ?", userID, key).
		First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, &job.ErrNotFound{Key: userID + "|idem|" + key}
	}
	if err != nil {
		return nil, err
	}
	return m.toDomain(), nil
}

func (s *jobStore) Update(ctx context.Context, j *job.Job) error {
	if j.Status == job.StatusQueued && j.ErrorCode == job.RetryableErrorCode &&
		strings.HasPrefix(j.IdempotencyKey, OnboardingSyncJobKeyPrefix) {
		return s.requeueOnboardingJobAfterFailure(ctx, j)
	}
	// Save writes all columns for the row identified by the primary key (id).
	return s.db.WithContext(ctx).Save(toJobModel(j)).Error
}

func (s *jobStore) Claim(ctx context.Context, jobID string, now time.Time) (*job.Job, bool, error) {
	var claimed *job.Job
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var queued jobModel
		query := tx.Model(&jobModel{}).Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("jobs.id = ? AND jobs.status = ?", jobID, string(job.StatusQueued)).
			Where("(jobs.managed = ? OR jobs.available_at IS NULL OR jobs.available_at <= ?)", false, now)
		err := managedPriority(query, now).Take(&queued).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		result := tx.Model(&jobModel{}).Where("id = ? AND status = ?", jobID, string(job.StatusQueued)).
			Updates(map[string]interface{}{
				"status":        string(job.StatusRunning),
				"attempts":      gorm.Expr("attempts + 1"),
				"error_code":    "",
				"error_message": "",
				"updated_at":    now,
				"heartbeat_at":  gorm.Expr("CASE WHEN managed = ? THEN ? ELSE heartbeat_at END", true, now),
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		var m jobModel
		if err := tx.Where("id = ?", jobID).First(&m).Error; err != nil {
			return err
		}
		claimed = m.toDomain()
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return claimed, claimed != nil, nil
}

// ListStaleRunning returns running jobs whose lease is older than olderThan,
// longest-expired first, at most limit. The lease is heartbeat_at, falling back
// to updated_at when heartbeat_at is NULL (jobs predating the lease contract).
// It is the read half of the stale-running reclaim.
func (s *jobStore) ListStaleRunning(ctx context.Context, olderThan time.Time, limit int) ([]*job.Job, error) {
	var rows []jobModel
	err := s.db.WithContext(ctx).
		Where("status = ? AND COALESCE(heartbeat_at, updated_at) < ?", string(job.StatusRunning), olderThan).
		Order("COALESCE(heartbeat_at, updated_at) ASC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	jobs := make([]*job.Job, len(rows))
	for i := range rows {
		jobs[i] = rows[i].toDomain()
	}
	return jobs, nil
}

// TransitionJob is the job.Store face of transition.
func (s *jobStore) TransitionJob(ctx context.Context, jobID string, tr job.JobTransition) (*job.Job, error) {
	return s.transition(ctx, jobID, tr)
}

// transition applies a compare-and-set state change (ADR 0033). From guards the
// update against a concurrent writer; a nil From updates unconditionally. The
// row is re-read and returned on success.
func (s *jobStore) transition(ctx context.Context, jobID string, tr job.JobTransition) (*job.Job, error) {
	updates := map[string]any{
		"status":     string(tr.To),
		"updated_at": time.Now().UTC().Truncate(time.Millisecond),
	}
	if tr.AvailableAt != nil {
		updates["available_at"] = *tr.AvailableAt
	}
	if tr.ResetPublish {
		updates["publish_after"] = nil
	}
	if tr.FailureRetry {
		updates["failure_retries"] = gorm.Expr("failure_retries + 1")
	}
	if tr.Attempts != nil {
		updates["attempts"] = *tr.Attempts
	}
	if tr.AttemptsDelta != nil && *tr.AttemptsDelta != 0 {
		// Expressed as an expression, not a value, so concurrent claims serialize
		// on the row lock instead of racing a read-modify-write.
		updates["attempts"] = gorm.Expr("attempts + ?", *tr.AttemptsDelta)
	}
	if tr.ClearError {
		updates["error_code"] = nil
		updates["error_message"] = nil
	}
	if tr.Stage != nil {
		updates["stage"] = *tr.Stage
	}
	if tr.ProgressPct != nil {
		updates["progress_pct"] = *tr.ProgressPct
	}
	if tr.ErrorCode != nil && !tr.ClearError {
		updates["error_code"] = *tr.ErrorCode
	}
	if tr.ErrorMessage != nil && !tr.ClearError {
		updates["error_message"] = *tr.ErrorMessage
	}
	if tr.ResultJSON != nil {
		updates["result_json"] = *tr.ResultJSON
	}
	if tr.HeartbeatAt != nil {
		updates["heartbeat_at"] = *tr.HeartbeatAt
	}
	if tr.CompletedAt != nil {
		updates["completed_at"] = *tr.CompletedAt
	} else if tr.To.Terminal() {
		// A terminal transition must stamp completed_at even if the caller did
		// not supply it, so stale-running and completion audits stay coherent.
		updates["completed_at"] = updates["updated_at"]
	}

	query := s.db.WithContext(ctx).Model(&jobModel{}).Where("id = ?", jobID)
	if tr.From != nil {
		query = query.Where("status = ?", string(*tr.From))
	}
	if tr.ClaimAttempt != nil {
		query = query.Where("attempts = ?", *tr.ClaimAttempt)
	}
	if tr.AttemptsLT != nil {
		query = query.Where("attempts < ?", *tr.AttemptsLT)
	}
	if tr.LeaseBefore != nil {
		// Re-check the lease at write time so a worker that renewed after the
		// stale scan is never disturbed by the reclaim.
		query = query.Where("COALESCE(heartbeat_at, updated_at) < ?", *tr.LeaseBefore)
	}
	result := query.Updates(updates)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		// Distinguish a missing row from a CAS mismatch so the API can answer
		// 404 vs 409 correctly.
		var m jobModel
		err := s.db.WithContext(ctx).Where("id = ?", jobID).First(&m).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, &job.ErrNotFound{Key: jobID}
		}
		if err != nil {
			return nil, err
		}
		return nil, job.ErrStateChanged
	}

	var updated jobModel
	if err := s.db.WithContext(ctx).Where("id = ?", jobID).First(&updated).Error; err != nil {
		return nil, err
	}
	return updated.toDomain(), nil
}

// listAll lists standalone jobs (not owned by a pipeline run) across all users,
// newest first, filtered and paginated like pipeline runs (the unified admin
// async surface, ADR 0033).
func (s *jobStore) listAll(ctx context.Context, opts job.PipelineListOptions) ([]*job.Job, int64, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultPipelineRunsPage
	}
	if limit > maxPipelineRunsPage {
		limit = maxPipelineRunsPage
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	base := s.db.WithContext(ctx).Model(&jobModel{}).Where("pipeline_run_id = ''")
	if opts.UserID != "" {
		base = base.Where("user_id = ?", opts.UserID)
	}
	if opts.PipelineName != "" {
		base = base.Where("job_type = ?", opts.PipelineName)
	}
	if opts.Status != "" {
		base = base.Where("status = ?", opts.Status)
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var rows []jobModel
	if err := base.Session(&gorm.Session{}).
		Order("created_at DESC").
		Limit(limit).
		Offset(offset).
		Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	jobs := make([]*job.Job, len(rows))
	for i := range rows {
		jobs[i] = rows[i].toDomain()
	}
	return jobs, total, nil
}

// failStaleRunning fails running jobs whose heartbeat is older than olderThan
// and whose job_type is in jobTypes, tagging them with errorCode (the plan-job
// stale-running reconcile backstop, ADR 0033).
//
// Only rows that have actually stamped a heartbeat are eligible: a NULL
// heartbeat never opted into the heartbeat contract. jobTypes is the caller's
// own scope — the plan-job worker passes its plan types so this backstop never
// retires a Go-owned row, which also stamps a heartbeat (ADR 0034).
func (s *jobStore) failStaleRunning(ctx context.Context, olderThan, now time.Time, errorCode string, jobTypes []string) (int64, error) {
	query := s.db.WithContext(ctx).Model(&jobModel{}).
		Where("status = ? AND heartbeat_at IS NOT NULL AND heartbeat_at < ?", string(job.StatusRunning), olderThan)
	if len(jobTypes) > 0 {
		query = query.Where("job_type IN ?", jobTypes)
	}
	result := query.Updates(map[string]any{
		"status":        string(job.StatusFailed),
		"error_code":    errorCode,
		"error_message": "stale running job failed by reconcile",
		"completed_at":  now,
		"updated_at":    now,
	})
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

// --- job.PipelineStore ---------------------------------------------------

type pipelineStore struct{ db *gorm.DB }

func (s *pipelineStore) Create(ctx context.Context, r *job.PipelineRun) error {
	m, err := toPipelineModel(r)
	if err != nil {
		return err
	}
	err = s.db.WithContext(ctx).Create(m).Error
	if isDuplicateKey(err) {
		return job.ErrConflict
	}
	return err
}

func (s *pipelineStore) Get(ctx context.Context, runID string) (*job.PipelineRun, error) {
	var m pipelineRunModel
	err := s.db.WithContext(ctx).
		Where("run_id = ?", runID).
		First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, &job.ErrNotFound{Key: runID}
	}
	if err != nil {
		return nil, err
	}
	return m.toDomain()
}

// byIdempotencyKey looks up a pipeline run by (user_id, idempotency_key).
func (s *pipelineStore) byIdempotencyKey(ctx context.Context, userID, key string) (*job.PipelineRun, error) {
	var m pipelineRunModel
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND idempotency_key = ?", userID, key).
		First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, &job.ErrNotFound{Key: userID + "|idem|" + key}
	}
	if err != nil {
		return nil, err
	}
	return m.toDomain()
}

// maxPipelineRunsPerUser caps a per-user listing so a user with a long history
// cannot force an unbounded result set (the endpoint is on a public ingress).
const maxPipelineRunsPerUser = 200

// listByUser returns the runs for userID (the subject), newest first, capped at
// maxPipelineRunsPerUser. An empty userID returns no rows (never a full scan).
func (s *pipelineStore) listByUser(ctx context.Context, userID string) ([]*job.PipelineRun, error) {
	if userID == "" {
		return []*job.PipelineRun{}, nil
	}
	var models []pipelineRunModel
	err := s.db.WithContext(ctx).
		Where("user_id = ?", userID).
		Order("created_at DESC").
		Limit(maxPipelineRunsPerUser).
		Find(&models).Error
	if err != nil {
		return nil, err
	}
	runs := make([]*job.PipelineRun, 0, len(models))
	for i := range models {
		r, err := models[i].toDomain()
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, nil
}

// defaultPipelineRunsPage is the page size when a listing omits limit.
const defaultPipelineRunsPage = 50

// maxPipelineRunsPage caps a global listing page so the admin endpoint can
// never trigger an unbounded full-table scan.
const maxPipelineRunsPage = 200

// listAll returns pipeline runs across all users (admin surface), newest first,
// filtered by the non-empty options and paginated by Limit/Offset. It also
// returns the total row count matching the filters (before pagination) so
// callers can page. A non-positive Limit falls back to defaultPipelineRunsPage
// and is capped at maxPipelineRunsPage; a negative Offset is treated as 0.
func (s *pipelineStore) listAll(ctx context.Context, opts job.PipelineListOptions) ([]*job.PipelineRun, int64, error) {
	base := s.db.WithContext(ctx).Model(&pipelineRunModel{})
	if opts.UserID != "" {
		base = base.Where("user_id = ?", opts.UserID)
	}
	if opts.PipelineName != "" {
		base = base.Where("name = ?", opts.PipelineName)
	}
	if opts.Status != "" {
		base = base.Where("status = ?", opts.Status)
	}

	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultPipelineRunsPage
	}
	if limit > maxPipelineRunsPage {
		limit = maxPipelineRunsPage
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	var models []pipelineRunModel
	// Session(&gorm.Session{}) clones the filtered query with a fresh statement
	// so the Count's select clauses cannot leak into the Find.
	err := base.Session(&gorm.Session{}).
		Order("created_at DESC").
		Limit(limit).
		Offset(offset).
		Find(&models).Error
	if err != nil {
		return nil, 0, err
	}
	runs := make([]*job.PipelineRun, 0, len(models))
	for i := range models {
		r, err := models[i].toDomain()
		if err != nil {
			return nil, 0, err
		}
		runs = append(runs, r)
	}
	return runs, total, nil
}

func (s *pipelineStore) Update(ctx context.Context, r *job.PipelineRun) error {
	m, err := toPipelineModel(r)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Save(m).Error
}

// Mutate serializes a read-modify-write transition with SELECT ... FOR UPDATE.
// The callback runs inside the transaction, and the mutated JSON step state is
// saved before the lock is released. Callers must keep external side effects
// (broker publication and completion listeners) outside this transaction.
func (s *pipelineStore) Mutate(ctx context.Context, runID string, fn func(*job.PipelineRun) (bool, error)) (bool, error) {
	return s.mutate(ctx, runID, func(run *job.PipelineRun, _ *gorm.DB) (bool, error) {
		return fn(run)
	})
}

func (s *pipelineStore) mutate(ctx context.Context, runID string, fn func(*job.PipelineRun, *gorm.DB) (bool, error)) (bool, error) {
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var m pipelineRunModel
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("run_id = ?", runID).First(&m).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &job.ErrNotFound{Key: runID}
		}
		if err != nil {
			return err
		}
		run, err := m.toDomain()
		if err != nil {
			return err
		}
		changed, err = fn(run, tx)
		if err != nil || !changed {
			return err
		}
		updated, err := toPipelineModel(run)
		if err != nil {
			return err
		}
		return tx.Save(updated).Error
	})
	return changed, err
}

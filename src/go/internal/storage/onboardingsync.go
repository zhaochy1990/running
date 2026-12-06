package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
)

const (
	OnboardingSyncStateRunning           = "running"
	OnboardingSyncStateCompleted         = "completed"
	OnboardingSyncStateCompletedWithGaps = "completed_with_gaps"
	OnboardingSyncStateFailed            = "failed"
	OnboardingSyncStateSuperseded        = "superseded"
)

const (
	OnboardingSyncStageRecentRaw      = "recent_raw"
	OnboardingSyncStageRecentAnalysis = "recent_analysis"
	OnboardingSyncStageExtendedRaw    = "extended_raw"
	OnboardingSyncStageHistoricalRaw  = "historical_raw"
)

// Auxiliary work-item kinds (the auxiliary stage's two independent retryable
// tasks, devops#1010 AC5: race detection must settle before the final analysis
// it feeds; route shape failure never blocks raw readiness).
const (
	OnboardingSyncItemKindRaceDetection = "race_detection"
	OnboardingSyncItemKindRouteShapes   = "route_shapes"
)

// Raw-channel work-item kinds (recent/extended/historical stages).
const (
	OnboardingSyncItemKindActivities = "activities"
	OnboardingSyncItemKindHealth     = "health"
	OnboardingSyncItemKindDashboard  = "dashboard"
)

// Work item states. pending = not yet fetched; done = complete fetch, the
// credential column holds the complete-fetch proof a retry reuses; gap =
// permanently unobtainable (recorded, never faked as success); failed =
// retryable error.
const (
	OnboardingSyncItemPending = "pending"
	OnboardingSyncItemDone    = "done"
	OnboardingSyncItemGap     = "gap"
	OnboardingSyncItemFailed  = "failed"
)

// Stage coverage states.
const (
	OnboardingSyncCoveragePending           = "pending"
	OnboardingSyncCoverageRunning           = "running"
	OnboardingSyncCoverageCompleted         = "completed"
	OnboardingSyncCoverageCompletedWithGaps = "completed_with_gaps"
	OnboardingSyncCoverageFailed            = "failed"
)

// Recent-analysis published statuses (devops#1009): one row per session holds
// the LAST published result. ready = every domain landed; partial = at least
// one domain ready and one unavailable (e.g. calibration ok but load/ zones/
// L1 unavailable for missing historical calibration); unavailable = every
// domain unavailable. The row keeps its TRUE as-of day and input fingerprint:
// a same-day re-run with changed inputs supersedes it, and while a refresh is
// pending/running it is only flagged stale — never silently rewritten.
const (
	OnboardingAnalysisStatusReady       = "ready"
	OnboardingAnalysisStatusPartial     = "partial"
	OnboardingAnalysisStatusUnavailable = "unavailable"
)

type OnboardingSyncSession struct {
	InitialRunID       string
	BackfillRunID      string
	SessionID          string
	UserID             string
	Provider           string
	BindingRevision    int64
	AnchorDay          string
	AnchorAtUTC        time.Time
	State              string
	ShellReady         bool
	DispatchGeneration int
	FailRetryCount     int
	LastError          *string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Terminal reports whether the session's state is final. A superseded session
// is terminal too — rebind-isolated rows never resume.
func (s OnboardingSyncSession) Terminal() bool {
	switch s.State {
	case OnboardingSyncStateCompleted, OnboardingSyncStateCompletedWithGaps,
		OnboardingSyncStateFailed, OnboardingSyncStateSuperseded:
		return true
	}
	return false
}

// OnboardingSyncWorkItem is one server-chosen range item of a stage.
type OnboardingSyncWorkItem struct {
	ID        int64  `gorm:"column:id;primaryKey"`
	SessionID string `gorm:"column:session_id;type:char(36);not null;index"`
	Stage     string `gorm:"column:stage;type:varchar(32);not null"`
	// Kind selects the data channel: activities | health | dashboard for the
	// raw stages; race_detection | route_shapes for the auxiliary stage.
	Kind      string `gorm:"column:kind;type:varchar(16);not null"`
	RangeFrom string `gorm:"column:range_from;type:char(10);not null"`
	RangeTo   string `gorm:"column:range_to;type:char(10);not null"`
	Status    string `gorm:"column:status;type:varchar(16);not null"`
	// FetchCredential is the complete-fetch proof, written ONLY after the
	// item's terminal outcome was derived — the record an explicit retry
	// reuses. A gap item keeps its derived credential as well: it carries the
	// storage-derived observed window stage aggregation reads back out
	// (devops#1010); it is never a reuse proof (gap items are not re-run).
	FetchCredential *string `gorm:"column:fetch_credential;type:varchar(191)"`
	// Checkpoint is the chunked backfill stages' durable resume cursor
	// (devops#1010): an opaque-to-storage blob the executor writes after each
	// bounded chunk (provider scan cursor + the channel's running
	// observed/gap accounting). It is advisory state on a pending item — a
	// lost checkpoint costs a conservative re-scan (existence probes skip
	// already-stored rows), never correctness.
	Checkpoint         *string   `gorm:"column:checkpoint;type:text"`
	CheckpointOverflow *string   `gorm:"column:checkpoint_overflow;type:mediumtext"`
	Error              *string   `gorm:"column:error;type:text"`
	RangeGapDetails    *string   `gorm:"column:range_gap_details;type:mediumtext"`
	CreatedAt          time.Time `gorm:"column:created_at;type:datetime(6);not null"`
	UpdatedAt          time.Time `gorm:"column:updated_at;type:datetime(6);not null"`
}

func (OnboardingSyncWorkItem) TableName() string { return "onboarding_sync_work_items" }

// The typed note is bound to the flattened legacy error. An old worker
// only updates error, so a different error invalidates its predecessor's note.
type onboardingRangeGapNote struct {
	Reason string          `json:"reason"`
	Gaps   json.RawMessage `json:"gaps"`
}

func (item *OnboardingSyncWorkItem) RecordedRangeGaps() *string {
	if item.Error == nil || item.RangeGapDetails == nil {
		return nil
	}
	var note onboardingRangeGapNote
	if json.Unmarshal([]byte(*item.RangeGapDetails), &note) != nil || note.Reason != *item.Error || len(note.Gaps) == 0 {
		return nil
	}
	gaps := string(note.Gaps)
	return &gaps
}

// Preserve the legacy TEXT types across rolling restarts. A NULL JSON marker
// stands in for oversized snapshots; older writers replace it with normal
// output, at which point the old overflow is ignored.
const onboardingSyncOverflowMarker = "null"

func splitOnboardingSyncText(value *string) (primary, overflow *string) {
	if value != nil && len(*value) > 65_535 {
		marker := onboardingSyncOverflowMarker
		return &marker, value
	}
	return value, nil
}

func readOnboardingSyncText(primary, overflow *string) *string {
	if primary != nil && *primary == onboardingSyncOverflowMarker && overflow != nil {
		return overflow
	}
	return primary
}

// OnboardingSyncStageCoverage separates, per stage, the target window (what the
// server aims to cover), the scanned window (what has been walked) and the
// observed window (what data actually exists) plus recorded gaps. No column is
// inferred from another: a scanned range with no observed data is a gap, not
// coverage.
type OnboardingSyncStageCoverage struct {
	ID        int64  `gorm:"column:id;primaryKey"`
	SessionID string `gorm:"column:session_id;type:char(36);not null;uniqueIndex:idx_onbsync_coverage_stage"`
	Stage     string `gorm:"column:stage;type:varchar(32);not null;uniqueIndex:idx_onbsync_coverage_stage"`
	Status    string `gorm:"column:status;type:varchar(32);not null"`
	// Target / scanned / observed windows, Shanghai natural days
	// (YYYY-MM-DD). observed_* stay NULL until an executor reports them.
	TargetFrom   string  `gorm:"column:target_from;type:char(10);not null"`
	TargetTo     string  `gorm:"column:target_to;type:char(10);not null"`
	ScannedFrom  *string `gorm:"column:scanned_from;type:char(10)"`
	ScannedTo    *string `gorm:"column:scanned_to;type:char(10)"`
	ObservedFrom *string `gorm:"column:observed_from;type:char(10)"`
	ObservedTo   *string `gorm:"column:observed_to;type:char(10)"`
	// GapsJSON lists recorded gaps as [{"from":..,"to":..,"kind":..,"reason":..}].
	GapsJSON         *string   `gorm:"column:gaps_json;type:text"`
	GapsJSONOverflow *string   `gorm:"column:gaps_json_overflow;type:mediumtext"`
	JobID            *string   `gorm:"column:job_id;type:varchar(64)"`
	LastError        *string   `gorm:"column:last_error;type:text"`
	CreatedAt        time.Time `gorm:"column:created_at;type:datetime(6);not null"`
	UpdatedAt        time.Time `gorm:"column:updated_at;type:datetime(6);not null"`
}

func (OnboardingSyncStageCoverage) TableName() string { return "onboarding_sync_stage_coverage" }

// OnboardingRecentAnalysis is the published recent-analysis result of one
// first-sync session (devops#1009): the as-of day it was computed for, the
// input fingerprint it was computed from, per-domain outcomes, and the
// stale/refresh bookkeeping. Raw readiness (recent_raw) and analysis readiness
// are INDEPENDENT: an analysis failure never touches raw rows, and a stale
// published result keeps its real as-of until the refresh that supersedes it
// lands.
type OnboardingRecentAnalysis struct {
	RefreshCheckedAt *time.Time `gorm:"column:refresh_checked_at;type:datetime(6);index"`
	ID               int64      `gorm:"column:id;primaryKey"`
	SessionID        string     `gorm:"column:session_id;type:char(36);not null;uniqueIndex"`
	UserID           string     `gorm:"column:user_id;type:char(36);not null;index"`
	// AsOfDay is the Shanghai natural day the analysis was computed for — the
	// executor's run day, deliberately separate from the session's fixed scan
	// AnchorDay (devops#1009: 固定扫描anchor与analysis_as_of_day分开).
	AsOfDay string `gorm:"column:as_of_day;type:char(10);not null"`
	// AnchorDay echoes the session anchor for provenance.
	AnchorDay string `gorm:"column:anchor_day;type:char(10);not null"`
	// InputFingerprint is the pinned input revision (see AnalysisFingerprint):
	// as-of day + binding revision + calibration policy + recent data digest.
	InputFingerprint string `gorm:"column:input_fingerprint;type:char(64);not null"`
	// PolicyVersion / PolicyRevision are the calibration policy the pinned
	// fingerprint captured (a policy bump invalidates even when no snapshot id
	// changed).
	PolicyVersion  int    `gorm:"column:policy_version;type:int;not null"`
	PolicyRevision uint64 `gorm:"column:policy_revision;type:bigint unsigned;not null"`
	Status         string `gorm:"column:status;type:varchar(32);not null"`
	// DomainsJSON is {"calibration|load|zones|ability":{"status":..,"reason":..}}.
	DomainsJSON *string `gorm:"column:domains_json;type:text"`
	// CoverageFrom/To are the observed Shanghai-day window of the recent
	// activities the result actually analyzed (nil = none observed).
	CoverageFrom *string `gorm:"column:coverage_from;type:char(10)"`
	CoverageTo   *string `gorm:"column:coverage_to;type:char(10)"`
	// Stale flags that a newer input revision exists and a refresh is
	// pending/running — the row keeps its true as-of until superseded.
	Stale      bool      `gorm:"column:stale;not null;default:false"`
	ComputedAt time.Time `gorm:"column:computed_at;type:datetime(6);not null"`
	CreatedAt  time.Time `gorm:"column:created_at;type:datetime(6);not null"`
	UpdatedAt  time.Time `gorm:"column:updated_at;type:datetime(6);not null"`
}

func (OnboardingRecentAnalysis) TableName() string { return "onboarding_recent_analysis" }

// onboardingSyncModels is the migration set for AutoMigrateOnboardingSync.
func onboardingSyncModels() []any {
	return []any{
		&OnboardingSyncWorkItem{}, &OnboardingSyncStageCoverage{},
		&OnboardingRecentAnalysis{},
	}
}

func (s *Store) AutoMigrateOnboardingSync(ctx context.Context) error {
	db := s.db.WithContext(ctx)
	var err error
	for range 6 {
		err = db.AutoMigrate(onboardingSyncModels()...)
		var mysqlErr *gomysql.MySQLError
		if !errors.As(err, &mysqlErr) || mysqlErr.Number != 1060 {
			break
		}
		// A concurrent API or worker added a column after schema inspection.
	}

	if err != nil {
		return fmt.Errorf("storage: automigrate onboarding sync: %w", err)
	}
	return nil
}

// OnboardingSyncWorkItemSpec describes one range work item to create inside the
// claim transaction. RangeFrom/RangeTo are inclusive Shanghai natural days.
type OnboardingSyncWorkItemSpec struct {
	Kind      string
	RangeFrom string
	RangeTo   string
}

var ErrOnboardingSyncStaleBinding = errors.New("storage: onboarding sync claim raced a rebind")

// withDeadlockRetry re-runs fn on MySQL deadlock (1213) and lock-wait-timeout
// (1205) errors, up to three extra attempts with a short backoff. Both are
// transient serialization losses the caller's transaction can simply re-run.
func withDeadlockRetry(fn func() error) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		err = fn()
		if !isRetryableLockError(err) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return err
}

func isRetryableLockError(err error) bool {
	var myerr *gomysql.MySQLError
	if errors.As(err, &myerr) {
		return myerr.Number == 1213 || myerr.Number == 1205
	}
	return false
}

func (s *Store) GetOnboardingSyncSession(ctx context.Context, userID string) (*OnboardingSyncSession, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	binding, err := s.GetWatchBinding(ctx, uid)
	if err != nil || binding == nil || binding.Provider == nil {
		return nil, err
	}
	run, err := s.PipelineRunByIdempotencyKey(ctx, uid, onboardingPipelineKey(binding.Revision))
	if job.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	view, err := s.onboardingPipelineSession(ctx, run)
	if view != nil && view.State == OnboardingSyncStateSuperseded {
		return nil, nil
	}
	return view, err
}

func (s *Store) GetOnboardingSyncSessionByID(ctx context.Context, sessionID string) (*OnboardingSyncSession, error) {
	run, err := s.PipelineRunByID(ctx, sessionID)
	if job.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s.onboardingPipelineSession(ctx, run)
}

// ListOnboardingSyncWorkItems returns the session's work items (optionally one
// stage), ordered by kind then range — the set an explicit retry scans for
// done items to reuse.
func (s *Store) ListOnboardingSyncWorkItems(ctx context.Context, sessionID, stage string) ([]*OnboardingSyncWorkItem, error) {
	q := s.db.WithContext(ctx).Where("session_id = ?", sessionID)
	if stage != "" {
		q = q.Where("stage = ?", stage)
	}
	var rows []*OnboardingSyncWorkItem
	err := q.Order("kind ASC, range_from ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("storage: list onboarding sync work items: %w", err)
	}
	for _, row := range rows {
		row.Checkpoint = readOnboardingSyncText(row.Checkpoint, row.CheckpointOverflow)
	}
	return rows, nil
}

// MarkOnboardingSyncWorkItem records a work item outcome. A done item carries
// its complete-fetch credential; a gap item keeps its credential too — the
// storage-derived observed window it encodes is what stage aggregation reads
// back out (devops#1010: a gap whose window holds data must not lose its
// observed window), while its reason goes to error. Status transitions are
// one-way out of pending (a done item is never re-fetched by a retry — the
// credential is reused; a gap item is never re-run at all).
func (s *Store) MarkOnboardingSyncWorkItem(ctx context.Context, id int64, status string, credential string, errMsg *string) error {
	return s.markOnboardingSyncWorkItem(ctx, id, status, credential, errMsg, nil)
}

// MarkOnboardingSyncWorkItemWithGaps preserves both the legacy reason and
// the new precise ranges in the same pending-to-terminal update.
func (s *Store) MarkOnboardingSyncWorkItemWithGaps(ctx context.Context, id int64, status, credential string, reason, gaps *string) error {
	var detail *string
	if reason != nil && gaps != nil {
		payload, err := json.Marshal(onboardingRangeGapNote{Reason: *reason, Gaps: json.RawMessage(*gaps)})
		if err != nil {
			return fmt.Errorf("storage: encode onboarding gap details: %w", err)
		}
		encoded := string(payload)
		detail = &encoded
	}
	return s.markOnboardingSyncWorkItem(ctx, id, status, credential, reason, detail)
}

func (s *Store) markOnboardingSyncWorkItem(ctx context.Context, id int64, status, credential string, errMsg, detail *string) error {
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		updates := map[string]any{"status": status, "updated_at": time.Now().UTC()}
		if credential != "" {
			updates["fetch_credential"] = credential
		}
		updates["error"] = errMsg
		updates["range_gap_details"] = detail
		res := db.Model(&OnboardingSyncWorkItem{}).
			Where("id = ? AND status = ?", id, OnboardingSyncItemPending).
			Updates(updates)
		if res.Error != nil {
			return fmt.Errorf("storage: mark onboarding sync work item: %w", res.Error)
		}
		return nil
	})
}

// SaveOnboardingSyncWorkItemCheckpoint persists a chunked backfill item's
// resume cursor (devops#1010). The checkpoint only ever advances a PENDING
// item — once an item is terminal its credential is the record, and a racing
// chunk continuation must not resurrect it.
func (s *Store) SaveOnboardingSyncWorkItemCheckpoint(ctx context.Context, id int64, checkpoint string) error {
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		primary, overflow := splitOnboardingSyncText(&checkpoint)
		res := db.Model(&OnboardingSyncWorkItem{}).
			Where("id = ? AND status = ?", id, OnboardingSyncItemPending).
			Updates(map[string]any{"checkpoint": primary, "checkpoint_overflow": overflow, "updated_at": time.Now().UTC()})
		if res.Error != nil {
			return fmt.Errorf("storage: save onboarding sync work item checkpoint: %w", res.Error)
		}
		return nil
	})
}

// ResetFailedOnboardingSyncWorkItems arms one stage's failed items for the
// retry generation: failed → pending. Keep the latest error visible during
// the retry until the next attempt records its outcome. Done/gap items are
// reused.
func (s *Store) ResetFailedOnboardingSyncWorkItems(ctx context.Context, sessionID, stage string) (int64, error) {
	var count int64
	err := s.onboardingWrite(ctx, func(db *gorm.DB) error {
		var err error
		count, err = resetFailedOnboardingSyncWorkItems(db, sessionID, stage)
		return err
	})
	return count, err
}

func resetFailedOnboardingSyncWorkItems(db *gorm.DB, sessionID, stage string) (int64, error) {
	res := db.Model(&OnboardingSyncWorkItem{}).
		Where("session_id = ? AND stage = ? AND status = ?", sessionID, stage, OnboardingSyncItemFailed).
		Updates(map[string]any{
			"status": OnboardingSyncItemPending, "updated_at": time.Now().UTC(),
		})
	if res.Error != nil {
		return 0, fmt.Errorf("storage: reset failed onboarding sync work items: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// GetOnboardingSyncStageCoverage returns the session's coverage row for a
// stage, or nil.
func (s *Store) GetOnboardingSyncStageCoverage(ctx context.Context, sessionID, stage string) (*OnboardingSyncStageCoverage, error) {
	var cov OnboardingSyncStageCoverage
	err := s.db.WithContext(ctx).
		Where("session_id = ? AND stage = ?", sessionID, stage).First(&cov).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get onboarding sync stage coverage: %w", err)
	}
	cov.GapsJSON = readOnboardingSyncText(cov.GapsJSON, cov.GapsJSONOverflow)
	return &cov, nil
}

// ListOnboardingSyncStageCoverage returns all coverage rows for a session.
func (s *Store) ListOnboardingSyncStageCoverage(ctx context.Context, sessionID string) ([]*OnboardingSyncStageCoverage, error) {
	var rows []*OnboardingSyncStageCoverage
	err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).Order("stage ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("storage: list onboarding sync stage coverage: %w", err)
	}
	for _, row := range rows {
		row.GapsJSON = readOnboardingSyncText(row.GapsJSON, row.GapsJSONOverflow)
	}
	return rows, nil
}

func (s *Store) UpdateOnboardingSyncStageCoverage(ctx context.Context, cov *OnboardingSyncStageCoverage) error {
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		cov.UpdatedAt = time.Now().UTC()
		primary, overflow := splitOnboardingSyncText(cov.GapsJSON)
		if err := db.Model(&OnboardingSyncStageCoverage{}).
			Where("id = ?", cov.ID).Updates(map[string]any{
			"status": cov.Status, "scanned_from": cov.ScannedFrom, "scanned_to": cov.ScannedTo,
			"observed_from": cov.ObservedFrom, "observed_to": cov.ObservedTo,
			"gaps_json": primary, "gaps_json_overflow": overflow, "job_id": cov.JobID, "last_error": cov.LastError,
			"updated_at": cov.UpdatedAt,
		}).Error; err != nil {
			return fmt.Errorf("storage: update onboarding sync stage coverage: %w", err)
		}
		return nil
	})
}

// ActivityShanghaiDaysInRange returns the sorted distinct Shanghai natural
// days (YYYY-MM-DD) on which the user has a stored activity whose start
// instant falls in [from, to] (inclusive, Shanghai calendar). The backfill
// executor derives a channel's terminal observed window and honest gap set
// from this — coverage always reads from what the store actually holds, never
// from chunk bookkeeping (devops#1010). The day is DATE_FORMAT-ed to a CHAR
// label: under parseTime=true a MySQL DATE scans into Go as time.Time and
// string-converts to RFC3339, which the credential's obs= window (and every
// day-label comparison downstream) would reject.
func (s *Store) ActivityShanghaiDaysInRange(ctx context.Context, userID, from, to string) ([]string, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	var days []string
	err = s.db.WithContext(ctx).Raw(
		"SELECT DISTINCT DATE_FORMAT(CONVERT_TZ(`date`, '+00:00', '+08:00'), '%Y-%m-%d') AS day FROM activities "+
			"WHERE user_id = ? AND CONVERT_TZ(`date`, '+00:00', '+08:00') >= ? "+
			"AND CONVERT_TZ(`date`, '+00:00', '+08:00') < DATE_ADD(?, INTERVAL 1 DAY) "+
			"ORDER BY day", uid, from, to).Scan(&days).Error
	if err != nil {
		return nil, fmt.Errorf("storage: activity shanghai days in range: %w", err)
	}
	return days, nil
}

// DailyHealthDaysInRange returns the sorted distinct dates (YYYY-MM-DD) the
// user holds a daily_health OR daily_hrv row for inside [from, to] — a health
// day is observed when either signal exists (the Garmin day walk writes
// whichever channel had signal).
func (s *Store) DailyHealthDaysInRange(ctx context.Context, userID, from, to string) ([]string, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	var days []string
	err = s.db.WithContext(ctx).Raw(
		"SELECT DISTINCT t.day FROM ("+
			"SELECT `date` AS day FROM daily_health WHERE user_id = ? AND `date` >= ? AND `date` <= ? "+
			"UNION SELECT `date` AS day FROM daily_hrv WHERE user_id = ? AND `date` >= ? AND `date` <= ?"+
			") t ORDER BY t.day", uid, from, to, uid, from, to).Scan(&days).Error
	if err != nil {
		return nil, fmt.Errorf("storage: daily health days in range: %w", err)
	}
	return days, nil
}

// AppendOnboardingSyncWorkItems idempotently appends range work items the
// analysis executor's cross-midnight top-up needs (days after the fixed scan
// anchor): an item with the same (kind, range) is left untouched — its
// terminal state and credential survive. The stage's coverage TARGET is not
// touched here: it is extended only after the top-up fetch succeeded, so a
// failed top-up never retracts the raw stage's readiness.
func (s *Store) AppendOnboardingSyncWorkItems(ctx context.Context, sessionID, stage string, specs []OnboardingSyncWorkItemSpec) error {
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		now := time.Now().UTC()
		return db.Transaction(func(tx *gorm.DB) error {
			for _, spec := range specs {
				var count int64
				if err := tx.Model(&OnboardingSyncWorkItem{}).
					Where("session_id = ? AND stage = ? AND kind = ? AND range_from = ? AND range_to = ?",
						sessionID, stage, spec.Kind, spec.RangeFrom, spec.RangeTo).
					Count(&count).Error; err != nil {
					return fmt.Errorf("storage: append work item probe: %w", err)
				}
				if count > 0 {
					continue
				}
				if err := tx.Create(&OnboardingSyncWorkItem{
					SessionID: sessionID, Stage: stage, Kind: spec.Kind,
					RangeFrom: spec.RangeFrom, RangeTo: spec.RangeTo,
					Status: OnboardingSyncItemPending, CreatedAt: now, UpdatedAt: now,
				}).Error; err != nil {
					return fmt.Errorf("storage: append work item: %w", err)
				}
			}
			return nil
		})
	})
}

// ExtendOnboardingSyncStageTarget widens a stage coverage row's target window
// to newTo (guarded: only forward). The analysis top-up calls it after the
// extension fetch succeeded, so scanned/observed/target move together.
func (s *Store) ExtendOnboardingSyncStageTarget(ctx context.Context, sessionID, stage, newTo string) error {
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		res := db.Model(&OnboardingSyncStageCoverage{}).
			Where("session_id = ? AND stage = ? AND target_to < ?", sessionID, stage, newTo).
			Update("target_to", newTo)
		if res.Error != nil {
			return fmt.Errorf("storage: extend stage target: %w", res.Error)
		}
		if res.RowsAffected > 0 {
			return db.Model(&OnboardingSyncStageCoverage{}).
				Where("session_id = ? AND stage = ?", sessionID, stage).
				Update("updated_at", time.Now().UTC()).Error
		}
		return nil
	})
}

// GetOnboardingRecentAnalysis returns the session's published recent-analysis
// result row, or nil when none has landed yet.
func (s *Store) GetOnboardingRecentAnalysis(ctx context.Context, sessionID string) (*OnboardingRecentAnalysis, error) {
	var row OnboardingRecentAnalysis
	err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get onboarding recent analysis: %w", err)
	}
	return &row, nil
}

// UpsertOnboardingRecentAnalysis publishes the session's recent-analysis
// result: an existing row is superseded in place (same session → one live
// result; the refresh that lands later overwrites as-of/fingerprint/status and
// clears stale).
func (s *Store) UpsertOnboardingRecentAnalysis(ctx context.Context, row *OnboardingRecentAnalysis) error {
	now := time.Now().UTC()
	row.UpdatedAt = now
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "session_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"user_id", "as_of_day", "anchor_day", "input_fingerprint", "policy_version",
			"policy_revision", "status", "domains_json", "coverage_from", "coverage_to",
			"stale", "computed_at", "updated_at",
		}),
	}).Create(row).Error
	if err != nil {
		return fmt.Errorf("storage: upsert onboarding recent analysis: %w", err)
	}
	return nil
}

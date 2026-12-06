// historical_recompute.go is the explicit historical-calibration recompute run
// data layer (devops#1011, epic devops#1004 T07): one auditable run row per
// explicit request plus the per-day evidence ledger.
//
// Run: historical_recompute_runs holds at most one ACTIVE (pending/running)
// run per user. The claim transaction create-or-merges atomically: a repeat
// request under the SAME pinned input revision (analysis as-of day, 365-day
// target, binding revision, calibration policy, input fingerprint) merges into
// the existing run (新的请求合并派发); a request under a DIFFERENT revision
// supersedes the active run and starts a fresh one — an old run's batches can
// never publish as the new revision's result (旧块拒绝发布并 supersede).
//
// Day ledger: historical_recompute_days records every target day's explicit
// outcome (ready | partial | unavailable) with the published snapshot's
// fingerprint. It is BOTH the honesty record (证据缺失如实报告) and the
// durable resume cursor: a restarted worker resumes from the first day
// without a ledger row, so the same logical run survives takeovers and
// crashes without recomputing settled days.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Historical-recompute run lifecycle states.
const (
	HistoricalRecomputeStatePending           = "pending"
	HistoricalRecomputeStateRunning           = "running"
	HistoricalRecomputeStateCompleted         = "completed"
	HistoricalRecomputeStateCompletedWithGaps = "completed_with_gaps"
	HistoricalRecomputeStateSuperseded        = "superseded"
	HistoricalRecomputeStateFailed            = "failed"
)

// Historical-recompute per-day outcome statuses (the evidence ledger).
const (
	HistoricalRecomputeDayReady       = "ready"
	HistoricalRecomputeDayPartial     = "partial"
	HistoricalRecomputeDayUnavailable = "unavailable"
)

// HistoricalRecomputeRun is one explicit historical-calibration recompute run.
// Every revision input is PINNED at claim time and verified again before each
// batch commits and at final publication (fencing): binding revision,
// calibration policy version + revision, and the input fingerprint over the
// run's evidence window. A mid-run change supersedes the run instead of
// letting old batches publish against new revisions.
type HistoricalRecomputeRun struct {
	RunID  string `gorm:"column:run_id;type:char(36);primaryKey"`
	UserID string `gorm:"column:user_id;type:char(36);not null;index"`
	// Provider is the bound watch provider at claim time (audit).
	Provider string `gorm:"column:provider;type:varchar(32);not null"`
	// AnalysisAsOfDay is the run's explicit analysis as-of day — the Shanghai
	// natural day the 365-day target window ends on. Deliberately independent
	// of any sync anchor or "today": the operator pins what the run targets
	// (AC1: 明确 analysis_as_of_day).
	AnalysisAsOfDay string `gorm:"column:analysis_as_of_day;type:char(10);not null"`
	// TargetFromDay/TargetToDay are the inclusive 365-day target window
	// (asOf-364 .. asOf).
	TargetFromDay string `gorm:"column:target_from_day;type:char(10);not null"`
	TargetToDay   string `gorm:"column:target_to_day;type:char(10);not null"`
	// Pinned input revisions.
	BindingRevision int64  `gorm:"column:binding_revision;type:bigint;not null"`
	PolicyVersion   int    `gorm:"column:policy_version;type:int;not null"`
	PolicyRevision  uint64 `gorm:"column:policy_revision;type:bigint unsigned;not null"`
	// InputFingerprint pins the data revision (see HistoricalRecomputeFingerprint).
	InputFingerprint string `gorm:"column:input_fingerprint;type:char(64);not null"`
	State            string `gorm:"column:state;type:varchar(32);not null;index"`
	// SupersedeReason names why an active run was superseded
	// (binding_revision_changed | policy_revision_changed | data_revision_changed |
	// input_revision_changed).
	SupersedeReason *string `gorm:"column:supersede_reason;type:varchar(64)"`
	// CheckpointDay is the last target day of a committed batch; it only moves
	// inside that batch's transaction (the day ledger is the authoritative
	// resume cursor).
	CheckpointDay *string `gorm:"column:checkpoint_day;type:char(10)"`
	ChunkSeq      int     `gorm:"column:chunk_seq;type:int;not null;default:0"`
	DaysTotal     int     `gorm:"column:days_total;type:int;not null;default:0"`
	DaysReady     int     `gorm:"column:days_ready;type:int;not null;default:0"`
	DaysPartial   int     `gorm:"column:days_partial;type:int;not null;default:0"`
	// DaysUnavailable counts evidence-free days (recorded, never retried).
	DaysUnavailable int `gorm:"column:days_unavailable;type:int;not null;default:0"`
	// BundleFingerprint is the frozen bundle fingerprint over the whole day
	// ledger, written at final publication (AC4: 保存 frozen bundle/fingerprint).
	BundleFingerprint *string `gorm:"column:bundle_fingerprint;type:char(64)"`
	// LastJobID is the job that owns the run's commits (merge check and
	// commit token).
	LastJobID *string   `gorm:"column:last_job_id;type:varchar(64)"`
	LastError *string   `gorm:"column:last_error;type:text"`
	CreatedBy string    `gorm:"column:created_by;type:varchar(64);not null;default:''"`
	CreatedAt time.Time `gorm:"column:created_at;type:datetime(6);not null"`
	UpdatedAt time.Time `gorm:"column:updated_at;type:datetime(6);not null"`
}

func (HistoricalRecomputeRun) TableName() string { return "historical_recompute_runs" }

// Terminal reports whether the run's state is final.
func (r HistoricalRecomputeRun) Terminal() bool {
	switch r.State {
	case HistoricalRecomputeStateCompleted, HistoricalRecomputeStateCompletedWithGaps,
		HistoricalRecomputeStateSuperseded, HistoricalRecomputeStateFailed:
		return true
	}
	return false
}

// HistoricalRecomputeDay is one target day's explicit outcome in the run's
// evidence ledger. A day is settled once: a batch commit skips days that
// already have a ledger row, and the unique key keeps one authoritative row.
type HistoricalRecomputeDay struct {
	ID         int64   `gorm:"column:id;primaryKey"`
	RunID      string  `gorm:"column:run_id;type:char(36);not null;uniqueIndex:uq_histrec_day,priority:1"`
	Day        string  `gorm:"column:day;type:char(10);not null;uniqueIndex:uq_histrec_day,priority:2"`
	Status     string  `gorm:"column:status;type:varchar(16);not null"`
	Reason     string  `gorm:"column:reason;type:varchar(64);not null;default:''"`
	SnapshotID *uint64 `gorm:"column:snapshot_id;type:bigint unsigned"`
	// Fingerprint is the published snapshot's persisted fingerprint (empty for
	// evidence-free days, which write no snapshot).
	Fingerprint string `gorm:"column:fingerprint;type:char(64);not null;default:''"`
	// VerifiedExisting marks days whose freshly computed fingerprint matched a
	// pre-existing same-day row (canonical 验证 rather than rebuild).
	VerifiedExisting bool      `gorm:"column:verified_existing;type:boolean;not null;default:false"`
	CreatedAt        time.Time `gorm:"column:created_at;type:datetime(6);not null"`
	UpdatedAt        time.Time `gorm:"column:updated_at;type:datetime(6);not null"`
}

func (HistoricalRecomputeDay) TableName() string { return "historical_recompute_days" }

func historicalRecomputeModels() []any {
	return []any{&HistoricalRecomputeRun{}, &HistoricalRecomputeDay{}}
}

// AutoMigrateHistoricalRecompute creates/updates the explicit historical
// recompute tables (devops#1011). Called by `stride worker` (the only writer)
// and tests.
func (s *Store) AutoMigrateHistoricalRecompute(ctx context.Context) error {
	if err := s.db.WithContext(ctx).AutoMigrate(historicalRecomputeModels()...); err != nil {
		return fmt.Errorf("storage: automigrate historical recompute: %w", err)
	}
	return nil
}

// HistoricalRecomputeClaimSpec parameterizes the atomic create-or-merge. The
// caller pre-generates RunID (the idempotency key embeds it).
type HistoricalRecomputeClaimSpec struct {
	RunID            string
	UserID           string
	Provider         string
	AnalysisAsOfDay  string
	TargetFromDay    string
	TargetToDay      string
	BindingRevision  int64
	PolicyVersion    int
	PolicyRevision   uint64
	InputFingerprint string
	DaysTotal        int
	CreatedBy        string
	Now              time.Time
	JobID            string
}

// HistoricalRecomputeClaimResult is the claim outcome: the run to execute and
// whether THIS call created it (false = merged into an existing active run).
type HistoricalRecomputeClaimResult struct {
	Run            *HistoricalRecomputeRun
	Created        bool
	SupersededFrom *string
}

// historicalRecomputeIdentity is the pinned-revision equality the merge
// decision uses: every field that names WHAT the run computes.
func historicalRecomputeIdentity(r HistoricalRecomputeRun) string {
	return fmt.Sprintf("%s|%s|%s|%d|%d/%d|%s", r.AnalysisAsOfDay, r.TargetFromDay, r.TargetToDay,
		r.BindingRevision, r.PolicyVersion, r.PolicyRevision, r.InputFingerprint)
}

// ClaimOrCreateHistoricalRecomputeRun atomically create-or-merges the user's
// active explicit recompute run. Same pinned identity → the same run returns
// (merge); a different identity → the active run is superseded with reason
// input_revision_changed and a fresh run is created. At most one active run
// per user exists at any time, so concurrent explicit requests collapse onto
// one dispatch (新的请求合并派发).
func (s *Store) ClaimOrCreateHistoricalRecomputeRun(ctx context.Context, spec HistoricalRecomputeClaimSpec) (*HistoricalRecomputeClaimResult, error) {
	if _, err := uuid.Parse(spec.UserID); err != nil {
		return nil, fmt.Errorf("storage: historical recompute user must be a UUID: %w", err)
	}
	if spec.RunID == "" {
		return nil, fmt.Errorf("storage: historical recompute claim requires a pre-generated run id")
	}
	now := spec.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res := &HistoricalRecomputeClaimResult{}
	claim := func(tx *gorm.DB) error {
		*res = HistoricalRecomputeClaimResult{}
		if err := guardHistoricalReservation(ctx, tx, spec.UserID, spec.BindingRevision, &HistoricalMetricsRun{}); err != nil {
			return err
		}
		var active []HistoricalRecomputeRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("user_id = ? AND state IN ?", spec.UserID,
				[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).
			Order("created_at DESC").Find(&active).Error; err != nil {
			return err
		}
		newIdentity := fmt.Sprintf("%s|%s|%s|%d|%d/%d|%s", spec.AnalysisAsOfDay, spec.TargetFromDay, spec.TargetToDay,
			spec.BindingRevision, spec.PolicyVersion, spec.PolicyRevision, spec.InputFingerprint)
		for i := range active {
			a := active[i]
			if managedHistoricalClaimConflicts(ctx, a.BindingRevision, a.LastJobID) {
				return ErrManagedHistoricalRunBusy
			}
			if historicalRecomputeIdentity(a) == newIdentity {
				res.Run, res.Created = &active[i], false
				return nil // merge: same pinned revision → same logical run
			}
		}
		// Different pinned revision (or none): every active run is superseded
		// before the new one exists — the old run's job may still be running,
		// but its next publish fence refuses it.
		for i := range active {
			reason := "input_revision_changed"
			if err := tx.Model(&HistoricalRecomputeRun{}).
				Where("run_id = ? AND state IN ?", active[i].RunID,
					[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).
				Updates(map[string]any{"state": HistoricalRecomputeStateSuperseded,
					"supersede_reason": reason, "updated_at": now}).Error; err != nil {
				return err
			}
			id := active[i].RunID
			res.SupersededFrom = &id
		}
		row := HistoricalRecomputeRun{
			RunID: spec.RunID, UserID: spec.UserID, Provider: spec.Provider,
			AnalysisAsOfDay: spec.AnalysisAsOfDay,
			TargetFromDay:   spec.TargetFromDay, TargetToDay: spec.TargetToDay,
			BindingRevision: spec.BindingRevision, PolicyVersion: spec.PolicyVersion,
			PolicyRevision: spec.PolicyRevision, InputFingerprint: spec.InputFingerprint,
			State: HistoricalRecomputeStatePending, DaysTotal: spec.DaysTotal,
			CreatedBy: spec.CreatedBy, CreatedAt: now, UpdatedAt: now,
		}
		if spec.JobID != "" {
			row.LastJobID = &spec.JobID
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		res.Run, res.Created = &row, true
		return nil
	}
	txErr := withDeadlockRetry(func() error {
		return s.onboardingTransaction(ctx, claim)
	})
	if txErr != nil {
		return nil, txErr
	}
	return res, nil
}

// GetHistoricalRecomputeRun reads one run row.
func (s *Store) GetHistoricalRecomputeRun(ctx context.Context, runID string) (*HistoricalRecomputeRun, error) {
	var rows []HistoricalRecomputeRun
	if err := s.db.WithContext(ctx).Where("run_id = ?", runID).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// ActiveHistoricalRecomputeRunByUser returns the user's active run, or nil.
func (s *Store) ActiveHistoricalRecomputeRunByUser(ctx context.Context, userID string) (*HistoricalRecomputeRun, error) {
	var rows []HistoricalRecomputeRun
	if err := s.db.WithContext(ctx).
		Where("user_id = ? AND state IN ?", userID,
			[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).
		Order("created_at DESC").Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// LatestTerminalHistoricalRecomputeRunByUser returns the user's newest
// terminal calibration run with a frozen bundle (completed or
// completed_with_gaps), or nil — the frozen baseline a downstream metrics
// recompute (devops#1012) consumes as one consistent vintage (ADR 0046).
func (s *Store) LatestTerminalHistoricalRecomputeRunByUser(ctx context.Context, userID string) (*HistoricalRecomputeRun, error) {
	var rows []HistoricalRecomputeRun
	if err := s.db.WithContext(ctx).
		Where("user_id = ? AND state IN ? AND bundle_fingerprint IS NOT NULL", userID,
			[]string{HistoricalRecomputeStateCompleted, HistoricalRecomputeStateCompletedWithGaps}).
		Order("created_at DESC").Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// ListHistoricalRecomputeDays returns the run's whole evidence ledger, sorted
// by day (the resume decision reads it once per job).
func (s *Store) ListHistoricalRecomputeDays(ctx context.Context, runID string) ([]*HistoricalRecomputeDay, error) {
	var rows []*HistoricalRecomputeDay
	if err := s.db.WithContext(ctx).Where("run_id = ?", runID).Order("day ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

const HistoricalRecomputeEvidenceDays = calibration.ContractEvidenceWindowDays

var (
	ErrHistoricalRecomputeNotOwner         = errors.New("storage: historical recompute run is owned by another job")
	ErrHistoricalRecomputeNotActive        = errors.New("storage: historical recompute run is not active")
	ErrHistoricalRecomputeIncomplete       = errors.New("storage: historical recompute ledger does not cover the target window")
	ErrHistoricalRecomputeDayOutsideWindow = errors.New("storage: historical recompute day is outside the target window")
	ErrManagedHistoricalRunBusy            = errors.New("storage: historical recompute for this binding is already active")
)

func managedHistoricalClaimConflicts(ctx context.Context, revision int64, owner *string) bool {
	claim, managed := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite)
	return managed && claim.revision == revision && derefString(owner) != claim.job.ID
}

func guardHistoricalReservation(ctx context.Context, tx *gorm.DB, userID string, revision int64, opposite any) error {
	query := tx.Model(opposite).Where("user_id = ? AND binding_revision = ? AND state IN ?", userID, revision,
		[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning})
	if _, managed := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); !managed {
		var binding WatchBindingState
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("user_id").Where("user_id = ?", userID).Find(&binding).Error; err != nil {
			return err
		}
		if binding.UserID == "" {
			return nil
		}
		managedJobs := tx.Model(&jobModel{}).Select("id").Where("user_id = ? AND managed = ?", userID, true)
		query = query.Where("last_job_id IN (?)", managedJobs)
	}
	var active bool
	if err := query.Select("1").Limit(1).Scan(&active).Error; err != nil {
		return err
	}
	if active {
		return ErrManagedHistoricalRunBusy
	}
	return nil
}

type HistoricalRecomputeDayPublication struct {
	Day    string
	Status string
	Reason string
	CalibrationPublication
}

type HistoricalRecomputeBatchOutcome struct {
	Days          []HistoricalRecomputeDay
	CheckpointDay string
}

func lockHistoricalRecomputeRun(tx *gorm.DB, runID string) (*HistoricalRecomputeRun, error) {
	var rows []HistoricalRecomputeRun
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("run_id = ?", runID).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("storage: historical recompute run %s not found", runID)
	}
	return &rows[0], nil
}

func (s *Store) AdoptHistoricalRecomputeRun(ctx context.Context, runID, jobID string) (*HistoricalRecomputeRun, error) {
	if jobID == "" {
		return nil, errors.New("storage: historical recompute adoption requires a job id")
	}
	var out HistoricalRecomputeRun
	err := s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
		run, err := lockHistoricalRecomputeRun(tx, runID)
		if err != nil {
			return err
		}
		out = *run
		if run.Terminal() {
			return nil
		}
		updates := map[string]any{"updated_at": time.Now().UTC()}
		if run.State == HistoricalRecomputeStatePending {
			updates["state"] = HistoricalRecomputeStateRunning
			out.State = HistoricalRecomputeStateRunning
		}
		if derefString(run.LastJobID) != jobID {
			updates["last_job_id"] = jobID
			updates["chunk_seq"] = run.ChunkSeq + 1
			out.LastJobID, out.ChunkSeq = &jobID, run.ChunkSeq+1
		}
		return tx.Model(&HistoricalRecomputeRun{}).Where("run_id = ?", runID).Updates(updates).Error
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func unsettledHistoricalRecomputeDays(tx *gorm.DB, run *HistoricalRecomputeRun, days []HistoricalRecomputeDayPublication) ([]HistoricalRecomputeDayPublication, error) {
	keys := make([]string, 0, len(days))
	for _, d := range days {
		if d.Day < run.TargetFromDay || d.Day > run.TargetToDay {
			return nil, fmt.Errorf("%w: %s not in %s..%s", ErrHistoricalRecomputeDayOutsideWindow, d.Day, run.TargetFromDay, run.TargetToDay)
		}
		keys = append(keys, d.Day)
	}
	var settled []string
	if err := tx.Model(&HistoricalRecomputeDay{}).Where("run_id = ? AND day IN ?", run.RunID, keys).
		Pluck("day", &settled).Error; err != nil {
		return nil, err
	}
	done := make(map[string]bool, len(settled))
	for _, day := range settled {
		done[day] = true
	}
	pending := make([]HistoricalRecomputeDayPublication, 0, len(days))
	for _, d := range days {
		if !done[d.Day] {
			pending = append(pending, d)
		}
	}
	return pending, nil
}

func writeHistoricalRecomputeDays(ctx context.Context, tx *gorm.DB, runID string, pending []HistoricalRecomputeDayPublication) ([]HistoricalRecomputeDay, error) {
	now := time.Now().UTC()
	ledger := make([]HistoricalRecomputeDay, len(pending))
	slots := make([]int, len(pending))
	var snapshots []RunningCalibrationSnapshot
	var fingerprints []string
	var paceSets [][]RunningCalibrationPaceZone
	var hrSets [][]RunningCalibrationHRZone
	for i := range pending {
		p := pending[i]
		slots[i] = -1
		ledger[i] = HistoricalRecomputeDay{RunID: runID, Day: p.Day, Status: p.Status, Reason: p.Reason, CreatedAt: now, UpdatedAt: now}
		if p.Snapshot == nil {
			continue
		}
		snap, pace, hr, _, err := prepareCalibrationPublication(p.Snapshot, p.PaceZones, p.HRZones)
		if err != nil {
			return nil, err
		}
		if snap.ComputedAt.IsZero() {
			snap.ComputedAt = now
		}
		slots[i] = len(snapshots)
		snapshots = append(snapshots, *snap)
		fingerprints = append(fingerprints, calibration.ParseSource(snap.SourceJSON).Fingerprint)
		paceSets = append(paceSets, pace)
		hrSets = append(hrSets, hr)
	}
	if len(snapshots) == 0 {
		return ledger, tx.Create(&ledger).Error
	}
	identity := snapshots[0]
	days := make([]string, len(snapshots))
	for i := range snapshots {
		days[i] = snapshots[i].AsOfDate
	}
	prior, err := calibrationSnapshotsByDay(tx, identity, days)
	if err != nil {
		return nil, err
	}
	if err := upsertCalibrationSnapshots(tx, snapshots); err != nil {
		return nil, err
	}
	stored, err := calibrationSnapshotsByDay(tx, identity, days)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(snapshots))
	var paceRows []RunningCalibrationPaceZone
	var hrRows []RunningCalibrationHRZone
	for i := range snapshots {
		row, ok := stored[snapshots[i].AsOfDate]
		if !ok {
			return nil, fmt.Errorf("storage: historical recompute day %s has no snapshot after publish", snapshots[i].AsOfDate)
		}
		ids = append(ids, row.ID)
		for _, zone := range paceSets[i] {
			zone.UserID, zone.SnapshotID = identity.UserID, row.ID
			paceRows = append(paceRows, zone)
		}
		for _, zone := range hrSets[i] {
			zone.UserID, zone.SnapshotID = identity.UserID, row.ID
			hrRows = append(hrRows, zone)
		}
	}
	if err := replaceCalibrationZones(tx, identity.UserID, ids, paceRows, hrRows); err != nil {
		return nil, err
	}
	for p := range pending {
		slot := slots[p]
		if slot < 0 {
			continue
		}
		day := snapshots[slot].AsOfDate
		id := stored[day].ID
		ledger[p].SnapshotID, ledger[p].Fingerprint = &id, fingerprints[slot]
		ledger[p].VerifiedExisting = prior[day].ID != 0 && calibration.ParseSource(prior[day].SourceJSON).Fingerprint == fingerprints[slot]
	}
	if err := tx.Create(&ledger).Error; err != nil {
		return nil, err
	}
	return ledger, nil
}

func (s *Store) CommitHistoricalRecomputeBatch(ctx context.Context, runID, jobID string, days []HistoricalRecomputeDayPublication) (HistoricalRecomputeBatchOutcome, error) {
	var out HistoricalRecomputeBatchOutcome
	commit := func() error {
		out = HistoricalRecomputeBatchOutcome{}
		return s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
			run, err := lockHistoricalRecomputeRun(tx, runID)
			if err != nil {
				return err
			}
			if run.Terminal() {
				return ErrHistoricalRecomputeNotActive
			}
			if jobID == "" || derefString(run.LastJobID) != jobID {
				return ErrHistoricalRecomputeNotOwner
			}
			pending, err := unsettledHistoricalRecomputeDays(tx, run, days)
			if err != nil {
				return err
			}
			out.CheckpointDay = derefString(run.CheckpointDay)
			if len(pending) == 0 {
				return nil
			}
			ledger, err := writeHistoricalRecomputeDays(ctx, tx, runID, pending)
			if err != nil {
				return err
			}
			for _, row := range ledger {
				if row.Day > out.CheckpointDay {
					out.CheckpointDay = row.Day
				}
			}
			out.Days = ledger
			updates := map[string]any{"checkpoint_day": out.CheckpointDay, "updated_at": time.Now().UTC()}
			if run.State == HistoricalRecomputeStatePending {
				updates["state"] = HistoricalRecomputeStateRunning
			}
			return tx.Model(&HistoricalRecomputeRun{}).Where("run_id = ?", runID).Updates(updates).Error
		})
	}
	if err := withDeadlockRetry(commit); err != nil {
		return HistoricalRecomputeBatchOutcome{}, err
	}
	return out, nil
}

// HistoricalRecomputeDayCounts aggregates the ledger's outcome counts.
type HistoricalRecomputeDayCounts struct {
	Total       int
	Ready       int
	Partial     int
	Unavailable int
}

func foldHistoricalRecomputeDays(rows []*HistoricalRecomputeDay) HistoricalRecomputeDayCounts {
	var out HistoricalRecomputeDayCounts
	for _, r := range rows {
		out.Total++
		switch r.Status {
		case HistoricalRecomputeDayReady:
			out.Ready++
		case HistoricalRecomputeDayPartial:
			out.Partial++
		case HistoricalRecomputeDayUnavailable:
			out.Unavailable++
		}
	}
	return out
}

func historicalRecomputeTargetDayCount(run *HistoricalRecomputeRun) (int, error) {
	from, err := time.Parse("2006-01-02", run.TargetFromDay)
	if err != nil {
		return 0, fmt.Errorf("storage: historical recompute bad target from %q: %w", run.TargetFromDay, err)
	}
	to, err := time.Parse("2006-01-02", run.TargetToDay)
	if err != nil {
		return 0, fmt.Errorf("storage: historical recompute bad target to %q: %w", run.TargetToDay, err)
	}
	if to.Before(from) {
		return 0, fmt.Errorf("storage: historical recompute target window %s..%s is empty", run.TargetFromDay, run.TargetToDay)
	}
	return int(to.Sub(from).Hours()/24) + 1, nil
}

func (s *Store) FreezeHistoricalRecomputeRun(ctx context.Context, runID, jobID string) (*HistoricalRecomputeRun, error) {
	var out HistoricalRecomputeRun
	err := s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
		run, err := lockHistoricalRecomputeRun(tx, runID)
		if err != nil {
			return err
		}
		out = *run
		if run.Terminal() {
			return nil
		}
		if jobID == "" || derefString(run.LastJobID) != jobID {
			return ErrHistoricalRecomputeNotOwner
		}
		scoped := *s
		scoped.db = tx
		rows, err := scoped.ListHistoricalRecomputeDays(ctx, runID)
		if err != nil {
			return err
		}
		expected, err := historicalRecomputeTargetDayCount(run)
		if err != nil {
			return err
		}
		if len(rows) != expected {
			return fmt.Errorf("%w: %d of %d days settled", ErrHistoricalRecomputeIncomplete, len(rows), expected)
		}
		values := make([]HistoricalRecomputeDay, len(rows))
		for i, r := range rows {
			values[i] = *r
		}
		counts := foldHistoricalRecomputeDays(rows)
		state := HistoricalRecomputeStateCompleted
		if counts.Partial > 0 || counts.Unavailable > 0 {
			state = HistoricalRecomputeStateCompletedWithGaps
		}
		bundle := HistoricalRecomputeBundleFingerprint(values)
		if err := tx.Model(&HistoricalRecomputeRun{}).Where("run_id = ?", runID).Updates(map[string]any{
			"state": state, "bundle_fingerprint": bundle,
			"days_total": counts.Total, "days_ready": counts.Ready,
			"days_partial": counts.Partial, "days_unavailable": counts.Unavailable,
			"updated_at": time.Now().UTC(),
		}).Error; err != nil {
			return err
		}
		out.State, out.BundleFingerprint = state, &bundle
		out.DaysTotal, out.DaysReady, out.DaysPartial, out.DaysUnavailable =
			counts.Total, counts.Ready, counts.Partial, counts.Unavailable
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SupersedeHistoricalRecomputeRun marks an active run superseded with a
// reason. Idempotent; only active states transition.
func (s *Store) SupersedeHistoricalRecomputeRun(ctx context.Context, runID, reason string) error {
	return s.onboardingWrite(ctx, func(tx *gorm.DB) error {
		return tx.Model(&HistoricalRecomputeRun{}).
			Where("run_id = ? AND state IN ?", runID,
				[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).
			Updates(map[string]any{"state": HistoricalRecomputeStateSuperseded,
				"supersede_reason": reason, "updated_at": time.Now().UTC()}).Error
	})
}

// FailHistoricalRecomputeRun records a terminal failure (chunk budget or
// unrecoverable executor error).
func (s *Store) FailHistoricalRecomputeRun(ctx context.Context, runID, msg string) error {
	return s.onboardingWrite(ctx, func(tx *gorm.DB) error {
		return tx.Model(&HistoricalRecomputeRun{}).
			Where("run_id = ? AND state IN ?", runID,
				[]string{HistoricalRecomputeStatePending, HistoricalRecomputeStateRunning}).
			Updates(map[string]any{"state": HistoricalRecomputeStateFailed,
				"last_error": msg, "updated_at": time.Now().UTC()}).Error
	})
}

// HistoricalRecomputeFingerprint pins one explicit recompute run's input
// revision: the analysis as-of day, the 365-day target window, the binding
// revision, the calibration policy version + revision, and the evidence-window
// data digest (see OnboardingAnalysisDigest). It hashes INPUT DATA, never
// artifact ids: a same-day snapshot whose inputs changed underneath it still
// invalidates the run (同日 snapshot ID 不变不能阻止重算).
func HistoricalRecomputeFingerprint(asOf, targetFrom, targetTo string, bindingRevision int64, policy RunningCalibrationPolicy, d OnboardingAnalysisDigest) string {
	maxSync := "-"
	if d.ActivityMaxSyncedAt != nil {
		maxSync = d.ActivityMaxSyncedAt.UTC().Format(time.RFC3339Nano)
	}
	healthMax := "-"
	if d.HealthMaxDate != nil {
		healthMax = *d.HealthMaxDate
	}
	hrvMax := "-"
	if d.HRVMaxDate != nil {
		hrvMax = *d.HRVMaxDate
	}
	candidate := -1
	if policy.CandidateVersion != nil {
		candidate = *policy.CandidateVersion
	}
	payload := fmt.Sprintf("hist-v1|asof=%s|target=%s..%s|binding=%d|policy=%d/%d/%d|act=%d/%s/%.2f/%.2f|health=%d/%s/%d/%d/%d|hrv=%d/%s/%d",
		asOf, targetFrom, targetTo, bindingRevision,
		policy.ActiveVersion, policy.Revision, candidate,
		d.ActivityCount, maxSync, d.ActivityDistanceSum, d.ActivityDurationSum,
		d.HealthDayCount, healthMax, d.HealthRHRSum, d.HealthSleepSum, d.HealthScoreSum,
		d.HRVDayCount, hrvMax, d.HRVAvgSum)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// HistoricalRecomputeBundleFingerprint freezes the run's whole day ledger into
// one fingerprint: sorted "day|status|fingerprint" triples hashed together.
// It is the set-identity marker the final publication stores (AC4) and later
// derived recompute steps (load/PMC/ability) can consume as one consistent
// baseline bundle instead of a mixed vintage.
func HistoricalRecomputeBundleFingerprint(days []HistoricalRecomputeDay) string {
	sorted := make([]HistoricalRecomputeDay, len(days))
	copy(sorted, days)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j].Day < sorted[j-1].Day; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	payload := "bundle-v1"
	for _, d := range sorted {
		fp := d.Fingerprint
		if fp == "" {
			fp = "-"
		}
		payload += "|" + d.Day + "/" + d.Status + "/" + fp
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

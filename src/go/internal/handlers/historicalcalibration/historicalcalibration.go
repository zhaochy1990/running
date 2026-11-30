// Package historicalcalibration provides the worker job handler for job type
// "historical_calibration_recompute" (devops#1011, devops#1103, epic
// devops#1004 T07): the explicit, auditable, default-off historical-calibration
// recompute run.
//
// Semantics this executor owns (the ticket's acceptance criteria):
//
//   - Independent run (AC1): every run row explicitly declares its
//     analysis_as_of_day, 365-day target window and pinned binding/data/policy
//     revisions. Nothing here is triggered by a GET, an ordinary calibration
//     step or a listener — the only entry is an operator-dispatched job of
//     this type, and the handler stays inert unless the rollout flag is on.
//   - Event cutoff (AC2): each target day D is estimated through the canonical
//     per-day estimate over the activities of [D-180, D] and the health rows of
//     [D-89, D] — the estimator's own as-of windows. No future event contributes
//     to a day's baseline, and the active/candidate policy is never touched
//     (v3-only; a non-v3 active policy is refused, ADR 0045/0046).
//   - Single worker, batched commits (devops#1103): one job holds the run and
//     walks the target window oldest-first, reusing the per-activity evidence
//     of the v3 delta update in a rolling window so every curve is read at
//     most once. Snapshots, both zone sets, the day ledger and the checkpoint
//     commit together every BatchDays target days; a worker that takes over
//     resumes from the first day without a ledger row.
//   - Frozen bundle + visibility (AC4): each day's snapshot publishes under
//     the same (user, day, version) natural key as the ordinary path — every
//     row individually consistent as-of its day — and the run's final
//     publication freezes the whole ledger into one bundle fingerprint with
//     the pinned input revisions, the set marker downstream derived recompute
//     steps (load/PMC/ability, later tickets) must consume as one consistent
//     baseline.
//   - Revision isolation (AC5): before every batch publishes and again at final
//     publication the run re-verifies its pinned binding revision,
//     policy revision and data fingerprint; a change supersedes the run — old
//     batches refuse to publish — and concurrent explicit requests
//     create-or-merge onto at most one active run per user. No production
//     backfill is executed by this ticket: the flag is off by default and the
//     spec authorizes development of the capability only.
package historicalcalibration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/compute/calibrationsource"
	handlerscompute "github.com/zhaochy1990/stride/internal/handlers/compute"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

// JobType is the registered job_type (mirrors
// catalog.JobTypeHistoricalCalibrationRecompute; kept local so the package is
// self-contained like onboardingrecent).
const JobType = "historical_calibration_recompute"

// Fixed window semantics (epic devops#1004): the V1 historical derivation
// target is the 365 calendar days ending at the run's analysis as-of day, and
// a day's evidence may reach 180 activity days / 90 health days back.
const (
	TargetDays           = 365
	EvidenceActivityDays = handlerscompute.CalibrationLookbackDays
	EvidenceHealthDays   = 90
)

// BatchDays target days share one commit. maxChunkSeq bounds a run's job
// takeovers so a pathological loop surfaces as a failed run instead of
// spinning forever; retries of the same job do not count.
const (
	BatchDays   = 30
	maxChunkSeq = 200
)

// Store is the persistence + canonical-input surface the executor needs
// (satisfied by *storage.Store).
type Store interface {
	// The calibration policy, revision and override reads.
	handlerscompute.CalibrationStore
	calibrationsource.V3EvidenceSource
	// Run tables.
	ClaimOrCreateHistoricalRecomputeRun(ctx context.Context, spec storage.HistoricalRecomputeClaimSpec) (*storage.HistoricalRecomputeClaimResult, error)
	GetHistoricalRecomputeRun(ctx context.Context, runID string) (*storage.HistoricalRecomputeRun, error)
	ListHistoricalRecomputeDays(ctx context.Context, runID string) ([]*storage.HistoricalRecomputeDay, error)
	AdoptHistoricalRecomputeRun(ctx context.Context, runID, jobID string) (*storage.HistoricalRecomputeRun, error)
	CommitHistoricalRecomputeBatch(ctx context.Context, runID, jobID string, days []storage.HistoricalRecomputeDayPublication) (storage.HistoricalRecomputeBatchOutcome, error)
	FreezeHistoricalRecomputeRun(ctx context.Context, runID, jobID string) (*storage.HistoricalRecomputeRun, error)
	SupersedeHistoricalRecomputeRun(ctx context.Context, runID, reason string) error
	FailHistoricalRecomputeRun(ctx context.Context, runID, msg string) error
	// Pinned-revision inputs.
	GetWatchBinding(ctx context.Context, userID string) (*storage.WatchBindingState, error)
	OnboardingAnalysisDigest(ctx context.Context, userID, fromDay, toDay string) (storage.OnboardingAnalysisDigest, error)
	// Job lookups (merge liveness).
	JobByID(ctx context.Context, jobID string) (*job.Job, error)
}

// Config wires the handler. Enabled is the rollout flag (default off):
// disabled workers fail any stray job permanently instead of running an
// unauthorized historical recompute. BatchDays overrides the batch size (tests).
type Config struct {
	Store     Store
	Enabled   bool
	BatchDays int
}

// jobInput is the job's InputJSON. Request jobs (operator-dispatched) carry
// Request=true and optionally pin the analysis as-of day; continuation jobs
// carry the run they resume.
type jobInput struct {
	Request         bool   `json:"request,omitempty"`
	AsOfDay         string `json:"as_of_day,omitempty"`
	BindingRevision int64  `json:"binding_revision,omitempty"`
	RunID           string `json:"run_id,omitempty"`
	ChunkSeq        int    `json:"chunk_seq,omitempty"`
}

// runResult is the executor's ResultJSON: the run's explicit outcome echo for
// observability and audit.
type runResult struct {
	User              string                               `json:"user"`
	RunID             string                               `json:"run_id"`
	Status            string                               `json:"status"` // in_progress | completed | completed_with_gaps | superseded | merged
	AnalysisAsOfDay   string                               `json:"as_of_day"`
	TargetFrom        string                               `json:"target_from"`
	TargetTo          string                               `json:"target_to"`
	BindingRevision   int64                                `json:"binding_revision"`
	PolicyVersion     int                                  `json:"policy_version"`
	PolicyRevision    uint64                               `json:"policy_revision"`
	InputFingerprint  string                               `json:"input_fingerprint"`
	CheckpointDay     string                               `json:"checkpoint_day,omitempty"`
	ChunkSeq          int                                  `json:"chunk_seq"`
	DaysProcessed     int                                  `json:"days_processed"`
	Counts            storage.HistoricalRecomputeDayCounts `json:"counts"`
	BundleFingerprint string                               `json:"bundle_fingerprint,omitempty"`
	SupersedeReason   string                               `json:"supersede_reason,omitempty"`
	SupersededFrom    string                               `json:"superseded_run,omitempty"`
	CreatedRun        bool                                 `json:"created_run,omitempty"`
	Stats             runStats                             `json:"stats"`
}

type runStats struct {
	WallMS         int64 `json:"wall_ms"`
	QueueWaitMS    int64 `json:"queue_wait_ms"`
	EvidencePrepMS int64 `json:"evidence_prep_ms"`
	DayComputeMS   int64 `json:"day_compute_ms"`
	BatchWriteMS   int64 `json:"batch_write_ms"`
	FinalFreezeMS  int64 `json:"final_freeze_ms"`
	Batches        int   `json:"batches"`
	CurveReads     int   `json:"curve_reads"`
	UniqueCurves   int   `json:"unique_curves"`
	EvidenceReused int   `json:"evidence_reused"`
	EvidenceBuilt  int   `json:"evidence_built"`
}

// New returns the historical_calibration_recompute job.Handler.
func New(cfg Config) job.Handler {
	batchDays := cfg.BatchDays
	if batchDays <= 0 {
		batchDays = BatchDays
	}
	return func(ctx context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		if !cfg.Enabled {
			// Default-off capability: a job may reach a worker whose flag is
			// still off (mixed fleet or a stray enqueue). Fail permanently and
			// visibly — never silently run an unauthorized recompute. Checked
			// before the wiring so a disabled worker needs no live deps.
			return "", job.NewPermanentError("historical_recompute_disabled",
				errors.New("historicalcalibration: the explicit historical recompute rollout flag is off"))
		}
		if cfg.Store == nil {
			return "", job.NewPermanentError("bad_wiring",
				errors.New("historicalcalibration: store is required"))
		}
		user := j.UserID
		if _, err := uuid.Parse(user); err != nil {
			return "", job.NewPermanentError("bad_partition",
				fmt.Errorf("historicalcalibration: partition key must be a user UUID: %w", err))
		}
		var in jobInput
		if j.InputJSON != "" {
			if err := json.Unmarshal([]byte(j.InputJSON), &in); err != nil {
				return "", job.NewPermanentError("bad_payload", fmt.Errorf("historicalcalibration: parse input: %w", err))
			}
		}
		e := &executor{cfg: cfg, batchDays: batchDays, user: user, job: j, hb: hb, started: time.Now()}
		var run *storage.HistoricalRecomputeRun
		var created, merged bool
		var supersededFrom string
		switch {
		case in.RunID != "":
			// Continuation of one specific run.
			r, err := cfg.Store.GetHistoricalRecomputeRun(ctx, in.RunID)
			if err != nil {
				return "", err
			}
			if r == nil || r.UserID != user {
				return "", job.NewPermanentError("run_gone",
					fmt.Errorf("historicalcalibration: run %s not found", in.RunID))
			}
			if !r.Terminal() && in.ChunkSeq > 0 && in.ChunkSeq < r.ChunkSeq && derefStr(r.LastJobID) != j.ID {
				return e.resultJSON(r, "merged"), nil
			}
			run = r
		default:
			// Explicit request: resolve current revisions, create-or-merge.
			r, c, m, sup, err := e.claim(ctx, in.AsOfDay, in.BindingRevision, j.CreatedBy)
			if err != nil {
				return "", err
			}
			run, created, merged = r, c, m
			if sup != nil {
				supersededFrom = *sup
			}
		}
		e.supersededFrom = supersededFrom
		e.createdRun = created

		// Terminal fast paths (idempotent redelivery / merged requests).
		if merged {
			return e.resultJSON(run, "merged"), nil
		}
		switch run.State {
		case storage.HistoricalRecomputeStateCompleted, storage.HistoricalRecomputeStateCompletedWithGaps:
			return e.resultJSON(run, run.State), nil
		case storage.HistoricalRecomputeStateSuperseded:
			return e.resultJSON(run, storage.HistoricalRecomputeStateSuperseded), nil
		case storage.HistoricalRecomputeStateFailed:
			return "", job.NewPermanentError("run_failed",
				fmt.Errorf("historicalcalibration: run %s already failed: %s", run.RunID, derefStr(run.LastError)))
		}
		return e.advanceRun(ctx, run)
	}
}

// executor carries one job invocation's context.
type executor struct {
	cfg            Config
	batchDays      int
	user           string
	job            *job.Job
	hb             job.Heartbeat
	started        time.Time
	supersededFrom string
	createdRun     bool
	daysProcessed  int
	window         *calibrationsource.V3RollingEvidence
	curveReads     *storage.TSReadStats
	stats          runStats
}

// claim resolves the CURRENT pinned revisions and atomically create-or-merges
// the user's active run (AC5 合并派发): same identity → merge (and if a job
// is still live, this request only observes), different identity → the old
// run is superseded and a fresh run starts under the new revision.
func (e *executor) claim(ctx context.Context, asOfDay string, bindingRevision int64, createdBy string) (*storage.HistoricalRecomputeRun, bool, bool, *string, error) {
	store := e.cfg.Store
	binding, err := store.GetWatchBinding(ctx, e.user)
	if err != nil {
		return nil, false, false, nil, err
	}
	if binding == nil {
		return nil, false, false, nil, job.NewPermanentError("no_watch_binding",
			errors.New("historicalcalibration: user has no watch binding to pin a revision"))
	}
	if bindingRevision != 0 && binding.Revision != bindingRevision {
		return nil, false, false, nil, job.NewPermanentError("binding_revision_changed", errors.New("historicalcalibration: watch binding changed before automatic dispatch"))
	}
	if asOfDay == "" {
		asOfDay = timefmt.ShanghaiToday().Format("2006-01-02")
	}
	asOf, err := time.Parse("2006-01-02", asOfDay)
	if err != nil {
		return nil, false, false, nil, job.NewPermanentError("bad_as_of_day",
			fmt.Errorf("historicalcalibration: bad as_of_day %q: %w", asOfDay, err))
	}
	targetFrom := asOf.AddDate(0, 0, -(TargetDays - 1)).Format("2006-01-02")
	targetTo := asOfDay
	policy, err := store.CalibrationPolicy(ctx)
	if err != nil {
		return nil, false, false, nil, err
	}
	// v3-only (AC2: 不变更 active/candidate 策略): historical per-day writes
	// for the v3 model are the authorized V1 scope; an active-v4 policy has no
	// authorized historical write path yet (ADR 0045 active-candidate gates).
	if policy.ActiveVersion != calibration.ModelVersion {
		return nil, false, false, nil, job.NewPermanentError("policy_active_version_not_supported",
			fmt.Errorf("historicalcalibration: active policy version %d has no authorized historical per-day write path", policy.ActiveVersion))
	}
	// The data revision digest covers every input day the run may read: the
	// earliest target day's 180-day activity evidence reaches targetFrom-179.
	evidenceFrom := asOf.AddDate(0, 0, -(TargetDays-1)-(EvidenceActivityDays-1)).Format("2006-01-02")
	digestFrom, digestTo := storage.OnboardingHistoricalDigestBounds(createdBy, evidenceFrom, targetTo)
	digest, err := store.OnboardingAnalysisDigest(ctx, e.user, digestFrom, digestTo)
	if err != nil {
		return nil, false, false, nil, err
	}
	fp := storage.HistoricalRecomputeFingerprint(asOfDay, targetFrom, targetTo, binding.Revision, policy, digest)
	claim, err := store.ClaimOrCreateHistoricalRecomputeRun(ctx, storage.HistoricalRecomputeClaimSpec{
		RunID: uuid.NewString(), UserID: e.user, Provider: derefStr(binding.Provider),
		AnalysisAsOfDay: asOfDay, TargetFromDay: targetFrom, TargetToDay: targetTo,
		BindingRevision: binding.Revision, PolicyVersion: policy.ActiveVersion,
		PolicyRevision: policy.Revision, InputFingerprint: fp,
		DaysTotal: TargetDays, CreatedBy: createdBy, JobID: e.job.ID,
	})
	if err != nil {
		return nil, false, false, nil, err
	}
	if !claim.Created {
		// Merged into a live run: if its owning job is still queued or
		// running, this request observes instead of executing beside it.
		if claim.Run.LastJobID != nil && *claim.Run.LastJobID != e.job.ID {
			if j, err := e.cfg.Store.JobByID(ctx, *claim.Run.LastJobID); err == nil && j != nil && !j.Status.Terminal() {
				return claim.Run, false, true, claim.SupersededFrom, nil
			}
		}
	}
	return claim.Run, claim.Created, false, claim.SupersededFrom, nil
}

type pinnedInputStore interface {
	GetWatchBinding(context.Context, string) (*storage.WatchBindingState, error)
	CalibrationPolicy(context.Context) (storage.RunningCalibrationPolicy, error)
	OnboardingAnalysisDigest(context.Context, string, string, string) (storage.OnboardingAnalysisDigest, error)
}

// CheckPinnedInputs re-verifies the run's pinned revisions against CURRENT reality
// (AC5: revision 变化后旧块拒绝发布). Returns the supersede reason, or "" when
// the pinned revision still holds.
func CheckPinnedInputs(ctx context.Context, store pinnedInputStore, run *storage.HistoricalRecomputeRun) (string, error) {
	binding, err := store.GetWatchBinding(ctx, run.UserID)
	if err != nil {
		return "", err
	}
	if binding == nil || binding.Revision != run.BindingRevision {
		return "binding_revision_changed", nil
	}
	policy, err := store.CalibrationPolicy(ctx)
	if err != nil {
		return "", err
	}
	if policy.ActiveVersion != run.PolicyVersion || policy.Revision != run.PolicyRevision {
		return "policy_revision_changed", nil
	}
	asOf, err := time.Parse("2006-01-02", run.AnalysisAsOfDay)
	if err != nil {
		return "", fmt.Errorf("historicalcalibration: bad run as-of day %q: %w", run.AnalysisAsOfDay, err)
	}
	evidenceFrom := asOf.AddDate(0, 0, -(TargetDays-1)-(EvidenceActivityDays-1)).Format("2006-01-02")
	digestFrom, digestTo := storage.OnboardingHistoricalDigestBounds(run.CreatedBy, evidenceFrom, run.TargetToDay)
	digest, err := store.OnboardingAnalysisDigest(ctx, run.UserID, digestFrom, digestTo)
	if err != nil {
		return "", err
	}
	fp := storage.HistoricalRecomputeFingerprint(run.AnalysisAsOfDay, run.TargetFromDay, run.TargetToDay, run.BindingRevision, policy, digest)
	if fp != run.InputFingerprint {
		return "data_revision_changed", nil
	}
	return "", nil
}

func (e *executor) advanceRun(ctx context.Context, run *storage.HistoricalRecomputeRun) (string, error) {
	store := e.cfg.Store
	run, err := store.AdoptHistoricalRecomputeRun(ctx, run.RunID, e.job.ID)
	if err != nil {
		return "", err
	}
	if run.Terminal() {
		return e.resultJSON(run, run.State), nil
	}
	if run.ChunkSeq >= maxChunkSeq {
		msg := fmt.Sprintf("run exceeded %d job takeovers", maxChunkSeq)
		if err := store.FailHistoricalRecomputeRun(ctx, run.RunID, msg); err != nil {
			return "", err
		}
		return "", job.NewPermanentError("chunk_budget_exceeded", errors.New(msg))
	}
	days, err := pendingDays(run)
	if err != nil {
		return "", err
	}
	ledger, err := store.ListHistoricalRecomputeDays(ctx, run.RunID)
	if err != nil {
		return "", err
	}
	settled := make(map[string]bool, len(ledger))
	for _, row := range ledger {
		settled[row.Day] = true
	}
	first := slices.IndexFunc(days, func(day string) bool { return !settled[day] })
	if first < 0 {
		return e.freeze(ctx, run, len(days))
	}

	lastDay, err := time.Parse("2006-01-02", run.TargetToDay)
	if err != nil {
		return "", err
	}
	ctx, e.curveReads = storage.WithTSReadStats(ctx)
	e.window, err = calibrationsource.NewV3RollingEvidence(ctx, store, run.UserID, EvidenceActivityDays, lastDay)
	if err != nil {
		return "", err
	}
	var batch []storage.HistoricalRecomputeDayPublication
	for _, day := range days[first:] {
		if settled[day] {
			continue
		}
		publication, err := e.settleDay(ctx, day)
		if err != nil {
			// An infra fault mid-batch is retryable at the JOB level: the
			// ledger keeps every settled batch, so the re-run resumes exactly
			// here. Evidence gaps are NOT errors (AC3) — they are recorded
			// inside settleDay.
			return "", err
		}
		batch = append(batch, publication)
		if len(batch) < e.batchDays {
			continue
		}
		if result, err := e.commit(ctx, run, first, len(days), batch); err != nil || result != "" {
			return result, err
		}
		batch = nil
	}
	if len(batch) > 0 {
		if result, err := e.commit(ctx, run, first, len(days), batch); err != nil || result != "" {
			return result, err
		}
	}
	return e.freeze(ctx, run, len(days))
}

func (e *executor) settleDay(ctx context.Context, day string) (storage.HistoricalRecomputeDayPublication, error) {
	asOf, err := time.Parse("2006-01-02", day)
	if err != nil {
		return storage.HistoricalRecomputeDayPublication{}, fmt.Errorf("historicalcalibration: bad target day %q: %w", day, err)
	}
	// The evidence probe decides whether the day has anything to estimate at
	// all: running activities over the 180-day probe window plus RHR days over
	// the 90-day health window (the estimator drops non-running sports — a
	// strength-only day is no calibration evidence).
	loading := time.Now()
	rows, err := e.window.Day(ctx, asOf)
	e.stats.EvidencePrepMS += millisSince(loading)
	if err != nil {
		return storage.HistoricalRecomputeDayPublication{}, err
	}
	probeStart := asOf.AddDate(0, 0, -(EvidenceActivityDays - 1))
	runningEvidence := 0
	for _, r := range rows {
		if !r.Day.Before(probeStart) {
			runningEvidence++
		}
	}
	healthStart := asOf.AddDate(0, 0, -(EvidenceHealthDays - 1))
	healthDays := 0
	for _, h := range e.window.Health() {
		if !h.Date.Before(healthStart) && !h.Date.After(asOf) {
			healthDays++
		}
	}
	if runningEvidence == 0 && healthDays == 0 {
		// A day with zero evidence in both windows writes NO snapshot and
		// records unavailable — explicitly not an error (AC3 证据缺失如实报告).
		return storage.HistoricalRecomputeDayPublication{Day: day, Status: storage.HistoricalRecomputeDayUnavailable, Reason: "no_evidence"}, nil
	}
	computing := time.Now()
	estimate, err := handlerscompute.EstimateCalibrationV3FromEvidence(e.user, asOf, calibrationsource.EvidenceOf(rows), e.window.Health())
	e.stats.DayComputeMS += millisSince(computing)
	if err != nil {
		return storage.HistoricalRecomputeDayPublication{}, err
	}
	publication := storage.HistoricalRecomputeDayPublication{
		Day: day, Status: storage.HistoricalRecomputeDayPartial, Reason: "insufficient_evidence",
		CalibrationPublication: estimate.CalibrationPublication,
	}
	if estimate.CentersDone {
		publication.Status, publication.Reason = storage.HistoricalRecomputeDayReady, ""
	}
	return publication, nil
}

func (e *executor) commit(ctx context.Context, run *storage.HistoricalRecomputeRun, settledBefore, total int, batch []storage.HistoricalRecomputeDayPublication) (string, error) {
	reason, err := CheckPinnedInputs(ctx, e.cfg.Store, run)
	if err != nil {
		return "", err
	}
	if reason != "" {
		return e.supersede(ctx, run, reason)
	}
	writing := time.Now()
	out, err := e.cfg.Store.CommitHistoricalRecomputeBatch(ctx, run.RunID, e.job.ID, batch)
	e.stats.BatchWriteMS += millisSince(writing)
	if errors.Is(err, storage.ErrHistoricalRecomputeNotOwner) || errors.Is(err, storage.ErrHistoricalRecomputeNotActive) {
		return e.observe(ctx, run.RunID)
	}
	if err != nil {
		return "", err
	}
	e.stats.Batches++
	e.daysProcessed += len(out.Days)
	checkpoint := out.CheckpointDay
	run.CheckpointDay = &checkpoint
	e.heartbeat("historical_calibration", progress(settledBefore+e.daysProcessed, total))
	return "", nil
}

func (e *executor) freeze(ctx context.Context, run *storage.HistoricalRecomputeRun, total int) (string, error) {
	// Final publication: re-verify the pinned revisions one last time, then
	// freeze the whole ledger into the bundle fingerprint (AC4/AC5).
	reason, err := CheckPinnedInputs(ctx, e.cfg.Store, run)
	if err != nil {
		return "", err
	}
	if reason != "" {
		return e.supersede(ctx, run, reason)
	}
	freezing := time.Now()
	frozen, err := e.cfg.Store.FreezeHistoricalRecomputeRun(ctx, run.RunID, e.job.ID)
	e.stats.FinalFreezeMS += millisSince(freezing)
	if errors.Is(err, storage.ErrHistoricalRecomputeNotOwner) {
		return e.observe(ctx, run.RunID)
	}
	if err != nil {
		return "", err
	}
	e.heartbeat("historical_calibration", progress(total, total))
	return e.resultJSON(frozen, frozen.State), nil
}

func (e *executor) supersede(ctx context.Context, run *storage.HistoricalRecomputeRun, reason string) (string, error) {
	if err := e.cfg.Store.SupersedeHistoricalRecomputeRun(ctx, run.RunID, reason); err != nil {
		return "", err
	}
	run.State, run.SupersedeReason = storage.HistoricalRecomputeStateSuperseded, &reason
	return e.resultJSON(run, storage.HistoricalRecomputeStateSuperseded), nil
}

func (e *executor) observe(ctx context.Context, runID string) (string, error) {
	run, err := e.cfg.Store.GetHistoricalRecomputeRun(ctx, runID)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", fmt.Errorf("historicalcalibration: run %s not found", runID)
	}
	if run.Terminal() {
		return e.resultJSON(run, run.State), nil
	}
	return e.resultJSON(run, "merged"), nil
}

// pendingDays lists the run's target days oldest-first.
func pendingDays(run *storage.HistoricalRecomputeRun) ([]string, error) {
	from, err := time.Parse("2006-01-02", run.TargetFromDay)
	if err != nil {
		return nil, fmt.Errorf("historicalcalibration: bad target from %q: %w", run.TargetFromDay, err)
	}
	to, err := time.Parse("2006-01-02", run.TargetToDay)
	if err != nil {
		return nil, fmt.Errorf("historicalcalibration: bad target to %q: %w", run.TargetToDay, err)
	}
	if to.Before(from) {
		return nil, fmt.Errorf("historicalcalibration: target window %s..%s is empty", run.TargetFromDay, run.TargetToDay)
	}
	days := make([]string, 0, int(to.Sub(from).Hours()/24)+1)
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		days = append(days, d.Format("2006-01-02"))
	}
	return days, nil
}

func millisSince(t time.Time) int64 {
	return max(time.Since(t).Milliseconds(), 0)
}

func (e *executor) resultJSON(run *storage.HistoricalRecomputeRun, status string) string {
	out := runResult{
		User: run.UserID, RunID: run.RunID, Status: status,
		AnalysisAsOfDay: run.AnalysisAsOfDay,
		TargetFrom:      run.TargetFromDay, TargetTo: run.TargetToDay,
		BindingRevision: run.BindingRevision, PolicyVersion: run.PolicyVersion,
		PolicyRevision: run.PolicyRevision, InputFingerprint: run.InputFingerprint,
		ChunkSeq:      run.ChunkSeq,
		DaysProcessed: e.daysProcessed,
		Counts: storage.HistoricalRecomputeDayCounts{
			Total: run.DaysTotal, Ready: run.DaysReady,
			Partial: run.DaysPartial, Unavailable: run.DaysUnavailable,
		},
		SupersededFrom: e.supersededFrom,
		CreatedRun:     e.createdRun,
		Stats:          e.runStats(),
	}
	if run.CheckpointDay != nil {
		out.CheckpointDay = *run.CheckpointDay
	}
	if run.BundleFingerprint != nil {
		out.BundleFingerprint = *run.BundleFingerprint
	}
	if run.SupersedeReason != nil {
		out.SupersedeReason = *run.SupersedeReason
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func (e *executor) runStats() runStats {
	stats := e.stats
	stats.WallMS = millisSince(e.started)
	if e.job != nil {
		stats.QueueWaitMS = max(e.started.Sub(e.job.CreatedAt).Milliseconds(), 0)
	}
	if e.curveReads != nil {
		stats.CurveReads, stats.UniqueCurves = e.curveReads.CurveReads(), e.curveReads.UniqueCurves()
	}
	if e.window != nil {
		stats.EvidenceReused, stats.EvidenceBuilt = e.window.Reused, e.window.Built
	}
	return stats
}

func progress(done, total int) int {
	if total <= 0 {
		return 100
	}
	p := done * 100 / total
	if p > 100 {
		p = 100
	}
	return p
}

// heartbeat tolerates a nil Heartbeat (direct handler invocations in tests).
func (e *executor) heartbeat(stage string, pct int) {
	if e.hb != nil {
		_ = e.hb(stage, pct)
	}
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/logging"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
)

// Server-controlled window defaults (epic devops#1004): the recent stage
// targets the last 90 Shanghai natural days of activities and 28 of health.
// Clients cannot widen, narrow, or parallelize these — the server decides.
const (
	DefaultRecentActivityDays = 90
	DefaultRecentHealthDays   = 28
)

// Background backfill window defaults (devops#1010, epic devops#1004 T06):
// after the recent stages complete, the extended stage widens activities to
// 180 and health to 90 obtainable days; the historical stage then walks every
// activity the provider still serves plus, for Garmin, health up to 365 days
// (COROS's batch endpoint returns one fixed window — it only declares what it
// actually returned, so the historical stage carries no COROS health item).
const (
	DefaultExtendedActivityDays = 180
	DefaultExtendedHealthDays   = 90
	DefaultHistoricalHealthDays = 365
)

// historyFloorDay is the open-ended activities window's lower bound: consumer
// GPS history predating it is not plausible (Garmin treats pre-2000 starts as
// unclassifiable), so the historical activities window is "everything from
// 2000-01-01 to the extended window's lower edge" — the walk still stops only
// on the vendor list's end or a proven boundary, never on the floor itself.
const historyFloorDay = "2000-01-01"

const (
	StageStatusInProgress      = "in_progress"
	maxChunkSeq                = 5000
	defaultSweepLimit          = 100
	AnalysisDigestLookbackDays = 364
)

type StageResult struct {
	Stage        string     `json:"stage"`
	Status       string     `json:"status"` // completed | completed_with_gaps
	ScannedFrom  *string    `json:"scanned_from,omitempty"`
	ScannedTo    *string    `json:"scanned_to,omitempty"`
	ObservedFrom *string    `json:"observed_from,omitempty"`
	ObservedTo   *string    `json:"observed_to,omitempty"`
	Gaps         []StageGap `json:"gaps,omitempty"`
}

// StageGap is the provider's range evidence as projected by the sync API.
type StageGap = provider.RangeGap

// ErrNoProvider reports the user has no bound watch provider (the POST
// capability gate's failure).
var ErrNoProvider = errors.New("onboardingsync: user has no watch provider")

// ErrNoSession reports the user has no first-sync session (GET before POST).
var ErrNoSession = errors.New("onboardingsync: no onboarding sync session")

type Config struct {
	Pipelines *pipeline.Orchestrator
	Store     *storage.Store
	Logger    *zap.Logger
}

type Service struct {
	pipelines *pipeline.Orchestrator
	store     *storage.Store
	log       *zap.Logger
}

func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Pipelines == nil {
		return nil, errors.New("onboardingsync: store and pipeline orchestrator are required")
	}
	log := cfg.Logger
	if log == nil {
		log = logging.Default()
	}
	return &Service{pipelines: cfg.Pipelines, store: cfg.Store, log: log}, nil
}

// recentWorkItems derives the server-controlled recent stage windows from the
// fixed anchor day. The anchor is the Shanghai calendar day of the claim; the
// windows are inclusive natural-day ranges (anchor-89..anchor = 90 days of
// activities, anchor-27..anchor = 28 days of health + the dashboard snapshot).
func recentWorkItems(anchor time.Time) map[string][]storage.OnboardingSyncWorkItemSpec {
	actFrom := anchor.AddDate(0, 0, -(DefaultRecentActivityDays - 1)).Format("2006-01-02")
	hlthFrom := anchor.AddDate(0, 0, -(DefaultRecentHealthDays - 1)).Format("2006-01-02")
	to := anchor.Format("2006-01-02")
	return map[string][]storage.OnboardingSyncWorkItemSpec{
		storage.OnboardingSyncStageRecentRaw: {
			{Kind: "activities", RangeFrom: actFrom, RangeTo: to},
			{Kind: "health", RangeFrom: hlthFrom, RangeTo: to},
			{Kind: "dashboard", RangeFrom: to, RangeTo: to},
		},
	}
}

func sessionStageItems(providerName string, anchor time.Time) map[string][]storage.OnboardingSyncWorkItemSpec {
	day := func(n int) string { return anchor.AddDate(0, 0, -n).Format("2006-01-02") }
	items := map[string][]storage.OnboardingSyncWorkItemSpec{
		storage.OnboardingSyncStageExtendedRaw: {
			// anchor-179..anchor-90: the 180-day activity target minus the
			// recent stage's 90 days.
			{Kind: storage.OnboardingSyncItemKindActivities, RangeFrom: day(DefaultExtendedActivityDays - 1), RangeTo: day(DefaultRecentActivityDays)},
			// anchor-89..anchor-28: health to 90 days minus the recent 28.
			{Kind: storage.OnboardingSyncItemKindHealth, RangeFrom: day(DefaultExtendedHealthDays - 1), RangeTo: day(DefaultRecentHealthDays)},
		},
		storage.OnboardingSyncStageHistoricalRaw: {
			// Every activity the provider still serves below the extended
			// window (the walk stops at the vendor list's end, not the floor).
			{Kind: storage.OnboardingSyncItemKindActivities, RangeFrom: historyFloorDay, RangeTo: day(DefaultExtendedActivityDays)},
		},
	}
	// Garmin health extends to 365 days (anchor-364..anchor-90). COROS's batch
	// endpoint has no per-day walk and no year window — it only ever declares
	// the days its single batch actually returned (COROS 只声明实际可得范围).
	if providerName == "garmin" {
		items[storage.OnboardingSyncStageHistoricalRaw] = append(
			items[storage.OnboardingSyncStageHistoricalRaw],
			storage.OnboardingSyncWorkItemSpec{Kind: storage.OnboardingSyncItemKindHealth, RangeFrom: day(DefaultHistoricalHealthDays - 1), RangeTo: day(DefaultExtendedHealthDays)},
		)
	}
	return items
}

type stageInput struct {
	SessionID string `json:"session_id"`
	Stage     string `json:"stage"`
}

func (s *Service) Retry(ctx context.Context, userID string) (*storage.OnboardingSyncSession, error) {
	sess, err := s.store.GetOnboardingSyncSession(ctx, userID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, ErrNoSession
	}
	return s.retryManaged(ctx, sess)
}

type StageCoverageStore interface {
	GetOnboardingSyncStageCoverage(ctx context.Context, sessionID, stage string) (*storage.OnboardingSyncStageCoverage, error)
	UpdateOnboardingSyncStageCoverage(ctx context.Context, cov *storage.OnboardingSyncStageCoverage) error
}

func ApplyStageResult(ctx context.Context, store StageCoverageStore, sessionID, stage, resultJSON string, log *zap.Logger) {
	if log == nil {
		log = logging.Default()
	}
	if err := recordStageResult(ctx, store, sessionID, stage, resultJSON, nil); err != nil {
		log.Warn("onboardingsync: coverage update failed", zap.String("session", sessionID), zap.Error(err))
	}
}

func recordStageResult(ctx context.Context, store StageCoverageStore, sessionID, stage, resultJSON string, jobID *string) error {
	cov, err := store.GetOnboardingSyncStageCoverage(ctx, sessionID, stage)
	if err != nil {
		return err
	}
	if cov == nil {
		return nil
	}
	if jobID != nil {
		cov.JobID = jobID
	}
	var res StageResult
	if err := json.Unmarshal([]byte(resultJSON), &res); err != nil {
		return err
	}
	if res.Stage != stage {
		return fmt.Errorf("onboardingsync: job reported stage %q for %q", res.Stage, stage)
	}
	if res.Status == StageStatusInProgress {
		cov.Status = storage.OnboardingSyncCoverageRunning
		cov.LastError = nil
		cov.ScannedFrom, cov.ScannedTo = res.ScannedFrom, res.ScannedTo
		cov.ObservedFrom, cov.ObservedTo = res.ObservedFrom, res.ObservedTo
		gaps := provider.MergeRangeGaps(CoverageGaps(cov), res.Gaps)
		if len(gaps) > 0 {
			if b, err := json.Marshal(gaps); err == nil {
				str := string(b)
				cov.GapsJSON = &str
			}
		}
		return store.UpdateOnboardingSyncStageCoverage(ctx, cov)
	}
	cov.Status = storage.OnboardingSyncCoverageCompleted
	cov.LastError = nil
	cov.GapsJSON = nil
	if terminalCoverageStatus(res.Status, res.Gaps) == storage.OnboardingSyncCoverageCompletedWithGaps {
		cov.Status = storage.OnboardingSyncCoverageCompletedWithGaps
	}
	cov.ScannedFrom, cov.ScannedTo = res.ScannedFrom, res.ScannedTo
	cov.ObservedFrom, cov.ObservedTo = res.ObservedFrom, res.ObservedTo
	if len(res.Gaps) > 0 {
		if b, err := json.Marshal(res.Gaps); err == nil {
			str := string(b)
			cov.GapsJSON = &str
		}
	}
	return store.UpdateOnboardingSyncStageCoverage(ctx, cov)
}

func (s *Service) UnfinishedRecentActivityWindow(ctx context.Context, userID, providerName string) (provider.DayWindow, bool) {
	sess, err := s.store.GetOnboardingSyncSession(ctx, userID)
	if err != nil || sess == nil || sess.Terminal() || sess.Provider != providerName {
		return provider.DayWindow{}, false
	}
	items, err := s.store.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	if err != nil {
		return provider.DayWindow{}, false
	}
	for _, it := range items {
		if it.Kind == storage.OnboardingSyncItemKindActivities {
			return provider.DayWindow{From: it.RangeFrom, To: it.RangeTo}, true
		}
	}
	return provider.DayWindow{}, false
}

// Readiness is one stage's user-facing readiness level.
type Readiness string

const (
	ReadinessNotStarted    Readiness = "not_started"
	ReadinessPending       Readiness = "pending"
	ReadinessRunning       Readiness = "running"
	ReadinessReady         Readiness = "ready"
	ReadinessReadyWithGaps Readiness = "ready_with_gaps"
	ReadinessFailed        Readiness = "failed"
	// ReadinessPartial and ReadinessUnavailable are the recent-analysis
	// levels (devops#1009): the API reports analysis availability EXPLICITLY
	// from the published per-domain outcomes — never inferred from a
	// pipeline-done bit. partial = some domains ready, some unavailable
	// (e.g. calibration ok but load/zones/L1 unavailable for missing
	// historical calibration); unavailable = no domain produced a result.
	ReadinessPartial     Readiness = "partial"
	ReadinessUnavailable Readiness = "unavailable"
)

// StageView is one stage's GET projection: target / scanned / observed kept
// separate, gaps listed, readiness derived (never asserted).
type StageView struct {
	Stage        string     `json:"stage"`
	Status       string     `json:"status"`
	Readiness    Readiness  `json:"readiness"`
	TargetFrom   string     `json:"target_from"`
	TargetTo     string     `json:"target_to"`
	ScannedFrom  *string    `json:"scanned_from,omitempty"`
	ScannedTo    *string    `json:"scanned_to,omitempty"`
	ObservedFrom *string    `json:"observed_from,omitempty"`
	ObservedTo   *string    `json:"observed_to,omitempty"`
	Gaps         []StageGap `json:"gaps,omitempty"`
	JobID        *string    `json:"job_id,omitempty"`
	Error        *string    `json:"error,omitempty"`
}

type View struct {
	InitialRunID             string              `json:"initial_run_id,omitempty"`
	BackfillRunID            string              `json:"backfill_run_id,omitempty"`
	SessionID                string              `json:"session_id"`
	State                    string              `json:"state"`
	ShellReady               bool                `json:"shell_ready"`
	Provider                 string              `json:"provider"`
	BindingRevision          int64               `json:"binding_revision"`
	AnchorDay                string              `json:"anchor_day"`
	DispatchGeneration       int                 `json:"dispatch_generation"`
	FailRetryCount           int                 `json:"fail_retry_count"`
	RetryCount               int                 `json:"retry_count"` // compatibility alias for DispatchGeneration
	Error                    *string             `json:"error,omitempty"`
	Stages                   []StageView         `json:"stages"`
	Readiness                ViewReadiness       `json:"readiness"`
	HistoricalAnalysisPoll   bool                `json:"historical_analysis_poll,omitempty"`
	HistoricalAnalysisReason *string             `json:"historical_analysis_reason,omitempty"`
	RecentAnalysis           *RecentAnalysisView `json:"recent_analysis_detail,omitempty"`
	CreatedAt                time.Time           `json:"created_at"`
	UpdatedAt                time.Time           `json:"updated_at"`
}

// AnalysisDomainView is one analysis domain's explicit outcome.
type AnalysisDomainView struct {
	Status string `json:"status"` // ready | partial | unavailable
	Reason string `json:"reason,omitempty"`
}

// RecentAnalysisView is the published recent-analysis result's projection:
// its TRUE as-of day (deliberately separate from the session's fixed anchor
// day), per-domain outcomes, the input fingerprint it was computed from, and
// the stale/refreshing bookkeeping (a stale row keeps its real as-of until the
// refresh supersedes it — devops#1009).
type RecentAnalysisView struct {
	AsOfDay    string                        `json:"as_of_day"`
	Status     string                        `json:"status"` // ready | partial | unavailable
	Stale      bool                          `json:"stale"`
	Refreshing bool                          `json:"refreshing"`
	Domains    map[string]AnalysisDomainView `json:"domains,omitempty"`
	// CoverageFrom/To: the observed Shanghai-day window of recent activities
	// the published result actually analyzed (omitted when none).
	CoverageFrom *string   `json:"coverage_from,omitempty"`
	CoverageTo   *string   `json:"coverage_to,omitempty"`
	ComputedAt   time.Time `json:"computed_at"`
}

// ViewReadiness is the summary the client surfaces. Each field is one of the
// Readiness levels.
type ViewReadiness struct {
	ShellReady         bool      `json:"shell_ready"`
	RecentData         Readiness `json:"recent_data"`
	RecentAnalysis     Readiness `json:"recent_analysis"`
	ExtendedData       Readiness `json:"extended_data"`
	HistoricalData     Readiness `json:"historical_data"`
	HistoricalAnalysis Readiness `json:"historical_analysis"`
	Auxiliary          Readiness `json:"auxiliary"`
}

// View assembles the read-only session projection for a user, or
// ErrNoSession. It performs no writes whatsoever (GET 严格只读).
func (s *Service) View(ctx context.Context, userID string) (*View, error) {
	sess, err := s.store.GetOnboardingSyncSession(ctx, userID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, ErrNoSession
	}
	covs, err := s.store.ListOnboardingSyncStageCoverage(ctx, sess.SessionID)
	if err != nil {
		return nil, err
	}
	initial, err := s.store.PipelineRunByID(ctx, sess.InitialRunID)
	if err != nil {
		return nil, err
	}
	steps := make(map[string]job.PipelineStep)
	for _, step := range initial.Steps {
		steps[step.Name] = step
	}
	var backfill *job.PipelineRun
	if sess.BackfillRunID != "" {
		backfill, err = s.store.PipelineRunByID(ctx, sess.BackfillRunID)
		if err != nil {
			return nil, err
		}
		for _, step := range backfill.Steps {
			steps[step.Name] = step
		}
	}
	analysisRow, err := s.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil {
		return nil, err
	}
	v := &View{
		SessionID: sess.SessionID, InitialRunID: sess.InitialRunID, BackfillRunID: sess.BackfillRunID, State: sess.State, ShellReady: sess.ShellReady,
		Provider: sess.Provider, BindingRevision: sess.BindingRevision,
		AnchorDay:          sess.AnchorDay,
		DispatchGeneration: sess.DispatchGeneration, FailRetryCount: sess.FailRetryCount,
		RetryCount: sess.DispatchGeneration, Error: sess.LastError,
		CreatedAt: sess.CreatedAt, UpdatedAt: sess.UpdatedAt,
		Readiness: ViewReadiness{ShellReady: sess.ShellReady,
			RecentData: ReadinessPending, RecentAnalysis: ReadinessNotStarted, ExtendedData: ReadinessNotStarted,
			HistoricalData: ReadinessNotStarted, HistoricalAnalysis: ReadinessNotStarted,
			Auxiliary: ReadinessNotStarted},
	}
	if analysisRow != nil {
		detail := &RecentAnalysisView{
			AsOfDay: analysisRow.AsOfDay, Status: analysisRow.Status,
			Stale: analysisRow.Stale, Domains: map[string]AnalysisDomainView{},
			CoverageFrom: analysisRow.CoverageFrom, CoverageTo: analysisRow.CoverageTo,
			ComputedAt: analysisRow.ComputedAt,
		}
		if analysisRow.DomainsJSON != nil {
			_ = json.Unmarshal([]byte(*analysisRow.DomainsJSON), &detail.Domains)
		}
		v.RecentAnalysis = detail
	}
	statuses := effectiveCoverageStatuses(covs)
	var items []*storage.OnboardingSyncWorkItem
	if sess.Provider == "coros" || !sess.Terminal() || sess.State == storage.OnboardingSyncStateFailed || sess.State == storage.OnboardingSyncStateCompletedWithGaps {
		items, err = s.store.ListOnboardingSyncWorkItems(ctx, sess.SessionID, "")
		if err != nil {
			return nil, err
		}
	}
	attemptGaps, terminalGaps := workItemGapViews(items)
	allStagesCompleted := len(covs) > 0
	for _, cov := range covs {
		sv := StageView{
			Stage: cov.Stage, Status: statuses[cov.Stage],
			TargetFrom: cov.TargetFrom, TargetTo: cov.TargetTo,
			ScannedFrom: cov.ScannedFrom, ScannedTo: cov.ScannedTo,
			ObservedFrom: cov.ObservedFrom, ObservedTo: cov.ObservedTo,
			JobID: cov.JobID, Error: cov.LastError,
		}
		gaps := CoverageGaps(cov)
		if sess.Provider == "coros" {
			for i, gap := range gaps {
				if gap.HealthHistoryDays == 0 {
					gaps[i].HealthHistoryDays = legacyHealthLookback(gap, cov.Stage, sess.AnchorDay, items)
				}
			}
		}
		// A worker from before gap classification could finish the stage
		// after a newer worker saved the terminal item. Its result may
		// omit a refusal inside the observed bounds.
		if cov.Status == storage.OnboardingSyncCoverageCompletedWithGaps && len(terminalGaps[cov.Stage]) > 0 {
			gaps = restoreTerminalGaps(gaps, terminalGaps[cov.Stage])
			sv.Status = storage.OnboardingSyncCoverageCompletedWithGaps
		}
		sv.Gaps = append(gaps, attemptGaps[cov.Stage]...)
		step := steps[cov.Stage]
		if step.Status == job.StatusFailed {
			sv.Status = storage.OnboardingSyncCoverageFailed
			if step.ErrorMessage != "" {
				sv.Error = &step.ErrorMessage
			}
		}
		if step.JobID != "" {
			sv.JobID = &step.JobID
		}
		allStagesCompleted = allStagesCompleted && sv.Status == storage.OnboardingSyncCoverageCompleted
		switch cov.Stage {
		case storage.OnboardingSyncStageRecentRaw:
			sv.Readiness = stageReadiness(cov, sv.Status, gaps)
			v.Readiness.RecentData = sv.Readiness
		case storage.OnboardingSyncStageRecentAnalysis:
			sv.Readiness = analysisReadiness(sv.Status, analysisRow)
			v.Readiness.RecentAnalysis = sv.Readiness
			if v.RecentAnalysis != nil {
				v.RecentAnalysis.Refreshing = step.Status == job.StatusRunning || sv.Status == storage.OnboardingSyncCoverageRunning
			}
		case storage.OnboardingSyncStageHistoricalRaw:
			sv.Readiness = stageReadiness(cov, sv.Status, gaps)
			v.Readiness.HistoricalData = sv.Readiness
		case storage.OnboardingSyncStageExtendedRaw:
			// The extended window is historical coverage too; once the
			// historical stage exists it supersedes this level.
			sv.Readiness = stageReadiness(cov, sv.Status, gaps)
			v.Readiness.ExtendedData = sv.Readiness
			if v.Readiness.HistoricalData == ReadinessNotStarted {
				v.Readiness.HistoricalData = sv.Readiness
			}
		default:
			sv.Readiness = stageReadiness(cov, sv.Status, gaps)
		}
		v.Stages = append(v.Stages, sv)
	}
	if backfill != nil {
		if err := s.projectManagedReadiness(ctx, sess, backfill, v); err != nil {
			return nil, err
		}
	}
	if v.State == storage.OnboardingSyncStateCompletedWithGaps && allStagesCompleted && v.Readiness.Auxiliary != ReadinessFailed {
		v.State = storage.OnboardingSyncStateCompleted
	}
	return v, nil
}

// analysisReadiness derives the recent-analysis readiness level EXPLICITLY
// from the stage coverage plus the published result row (devops#1009 AC5):
// ready/partial/unavailable come from the row's per-domain outcomes, never
// from a pipeline-done bit, and a stale published row keeps its own level
// while its refresh runs.
func analysisReadiness(status string, row *storage.OnboardingRecentAnalysis) Readiness {
	if row != nil && (status == storage.OnboardingSyncCoveragePending || status == storage.OnboardingSyncCoverageRunning) {
		return analysisRowLevel(row)
	}
	switch status {
	case storage.OnboardingSyncCoverageRunning:
		return ReadinessRunning
	case storage.OnboardingSyncCoverageFailed:
		return ReadinessFailed
	case storage.OnboardingSyncCoverageCompleted, storage.OnboardingSyncCoverageCompletedWithGaps:
		if row != nil {
			return analysisRowLevel(row)
		}
	}
	return ReadinessPending
}

// analysisRowLevel maps the published row's status onto a readiness level.
func analysisRowLevel(row *storage.OnboardingRecentAnalysis) Readiness {
	switch row.Status {
	case storage.OnboardingAnalysisStatusReady:
		return ReadinessReady
	case storage.OnboardingAnalysisStatusPartial:
		return ReadinessPartial
	case storage.OnboardingAnalysisStatusUnavailable:
		return ReadinessUnavailable
	}
	return ReadinessPending
}

// stageReadiness derives one stage's readiness from its coverage row:
// ready requires a COMPLETED scan whose observed window actually covers the
// target and no recorded gaps; ready_with_gaps is terminal but not coverage.
func stageReadiness(cov *storage.OnboardingSyncStageCoverage, status string, gaps []StageGap) Readiness {
	switch status {
	case storage.OnboardingSyncCoverageCompleted:
		if len(gaps) > 0 {
			// Keep the coverage signal for existing clients. The stage status
			// is completed, while these dates still lack evidence.
			return ReadinessReadyWithGaps
		}
		if cov.ObservedFrom == nil || cov.ObservedTo == nil {
			return ReadinessRunning // done scan, no observation yet: not ready
		}
		if *cov.ObservedFrom > cov.TargetFrom || *cov.ObservedTo < cov.TargetTo {
			return ReadinessRunning // observation does not cover the target
		}
		return ReadinessReady
	case storage.OnboardingSyncCoverageCompletedWithGaps:
		return ReadinessReadyWithGaps
	case storage.OnboardingSyncCoverageFailed:
		return ReadinessFailed
	case storage.OnboardingSyncCoverageRunning:
		return ReadinessRunning
	default: // pending
		return ReadinessPending
	}
}

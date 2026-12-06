package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

const (
	raceDetectionStep     = "race_detection"
	routeShapesStep       = "route_shapes"
	calibrationStep       = "historical_calibration"
	metricsStep           = "historical_metrics"
	analysisRefreshStep   = "recent_analysis_refresh"
	analysisRefreshWindow = 5 * time.Minute
)

type pipelineStore interface {
	ClaimOnboardingPipeline(context.Context, string, string, bool, func(string, int64) (*job.PipelineRun, *job.Job, error)) (*storage.OnboardingSyncSession, string, error)
	PipelineRunByID(context.Context, string) (*job.PipelineRun, error)
	ClaimMigratedOnboardingBackfill(context.Context, *storage.OnboardingSyncSession, func(*job.PipelineRun) (*job.PipelineRun, *job.Job, error)) (string, error)
}

func RegisterPipelines(reg *pipeline.Registry) {
	recent := pipeline.StepDef{Name: storage.OnboardingSyncStageRecentRaw, JobType: catalog.JobTypeOnboardingRecentSync,
		InputJSON: stageInputJSON(storage.OnboardingSyncStageRecentRaw)}
	reg.MustRegister(pipeline.Def{Name: storage.OnboardingInitialPipeline, Managed: true,
		FollowOn: storage.OnboardingBackfillPipeline, Steps: []pipeline.StepDef{recent}})
	backfill := func(stage string) pipeline.StepDef {
		return pipeline.StepDef{Name: stage, JobType: catalog.JobTypeOnboardingRecentSync, Background: true,
			InputJSON: stageInputJSON(stage), Continue: continueRawStage}
	}
	shapes := backfill(routeShapesStep)
	shapes.ContinueOnFailure = true
	reg.MustRegister(pipeline.Def{Name: storage.OnboardingBackfillPipeline, Managed: true, Steps: []pipeline.StepDef{
		{Name: storage.OnboardingSyncStageRecentAnalysis, JobType: catalog.JobTypeOnboardingRecentAnalysis,
			InputJSON: stageInputJSON(storage.OnboardingSyncStageRecentAnalysis), Continue: continueAnalysisWait, ContinuationDelay: analysisWaitDelay},
		backfill(storage.OnboardingSyncStageExtendedRaw),
		backfill(storage.OnboardingSyncStageHistoricalRaw),
		{Name: analysisRefreshStep, JobType: catalog.JobTypeOnboardingRecentAnalysis, Background: true,
			InputJSON: stageInputJSON(storage.OnboardingSyncStageRecentAnalysis), Continue: continueAnalysisWait, ContinuationDelay: analysisWaitDelay},
		backfill(raceDetectionStep),
		shapes,
		{Name: calibrationStep, JobType: catalog.JobTypeHistoricalCalibrationRecompute, Background: true,
			InputJSON: `{"run_id":"","chunk_seq":0,"request":true}`, Continue: continueHistoricalStage, ContinuationDelay: historicalContinuationDelay, Rewind: rewindHistoricalInputs},
		{Name: metricsStep, JobType: catalog.JobTypeHistoricalMetricsRecompute, Background: true,
			InputJSON: `{"run_id":"","chunk_seq":0,"request":true}`, Continue: continueHistoricalStage, ContinuationDelay: historicalContinuationDelay, Rewind: rewindHistoricalInputs},
	}})
}

func stageInputJSON(stage string) string {
	b, _ := json.Marshal(stageInput{Stage: stage})
	return string(b)
}

func continueRawStage(j *job.Job) (string, bool) {
	if j.ChunkSeq+1 >= maxChunkSeq {
		return "", false
	}
	var result StageResult
	err := json.Unmarshal([]byte(j.ResultJSON), &result)
	return "", err == nil && result.Status == StageStatusInProgress
}

type historicalStepResult struct {
	Status           string `json:"status"`
	RunID            string `json:"run_id,omitempty"`
	CalibrationRunID string `json:"calibration_run_id,omitempty"`
	ChunkSeq         int    `json:"chunk_seq,omitempty"`
	Reason           string `json:"reason,omitempty"`
	SupersedeReason  string `json:"supersede_reason,omitempty"`
	AnalysisDay      string `json:"as_of_day,omitempty"`
}

func continueHistoricalStage(j *job.Job) (string, bool) {
	var out historicalStepResult
	if json.Unmarshal([]byte(j.ResultJSON), &out) != nil {
		return "", false
	}
	if out.Status == "waiting_recompute" {
		return "", true
	}
	if out.Status != StageStatusInProgress || out.RunID == "" {
		return "", false
	}
	b, _ := json.Marshal(map[string]any{"run_id": out.RunID, "chunk_seq": out.ChunkSeq, "request": false})
	return string(b), true
}

func (s *Service) claimManaged(ctx context.Context, userID, provider string, now time.Time) (*storage.OnboardingSyncSession, error) {
	store, ok := s.store.(pipelineStore)
	if !ok || s.pipelines == nil {
		return nil, nil
	}
	create := s.managedCreation && (len(s.managedUsers) == 0 || s.managedUsers[userID]) && s.inFlightLegacyRun(ctx, userID) == ""
	sess, firstJob, err := store.ClaimOnboardingPipeline(ctx, userID, provider, create, func(key string, rev int64) (*job.PipelineRun, *job.Job, error) {
		id := uuid.NewString()
		in := storage.OnboardingPipelineInput{
			SessionID: id, Provider: provider, BindingRevision: rev, AnchorDay: timefmt.ShanghaiDayStr(now), AnchorAtUTC: now.UTC(),
		}
		b, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		return s.pipelines.PrepareManagedWithID(id, storage.OnboardingInitialPipeline, userID, userID, key, string(b))
	})
	if err == nil && firstJob != "" {
		if err := s.pipelines.PublishManaged(ctx, firstJob); err != nil {
			s.log.Warn("onboarding pipeline awaiting durable job delivery", zap.String("job_id", firstJob), zap.Error(err))
		}
	}
	return sess, err
}

func (s *Service) retryManaged(ctx context.Context, sess *storage.OnboardingSyncSession) (*storage.OnboardingSyncSession, error) {
	id := sess.InitialRunID
	if sess.BackfillRunID != "" {
		id = sess.BackfillRunID
	}
	if s.pipelines == nil {
		return nil, errors.New("onboarding pipeline runner unavailable")
	}
	guardedStore, ok := s.store.(interface {
		MutateManagedOnboardingRetry(context.Context, string, string, string, int64, func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error
	})
	if !ok {
		return nil, errors.New("onboarding pipeline retry reservation unavailable")
	}
	reserve := func(ctx context.Context, runID string, fn func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error {
		return guardedStore.MutateManagedOnboardingRetry(ctx, runID, sess.UserID, sess.Provider, sess.BindingRevision, fn)
	}
	if err := s.pipelines.RetryManagedWithReservation(ctx, id, reserve); err != nil {
		if !errors.Is(err, pipeline.ErrNoFailedStep) {
			return nil, err
		}
		if sess.BackfillRunID == "" && sess.State == storage.OnboardingSyncStateCompleted {
			if store, ok := s.store.(pipelineStore); ok {
				first, err := store.ClaimMigratedOnboardingBackfill(ctx, sess, func(root *job.PipelineRun) (*job.PipelineRun, *job.Job, error) {
					return s.pipelines.PrepareManaged(storage.OnboardingBackfillPipeline, root.UserID, "", "pipeline-child:"+root.RunID, root.InputJSON)
				})
				if err != nil {
					return nil, err
				}
				if first != "" {
					if err := s.pipelines.PublishManaged(ctx, first); err != nil {
						s.log.Warn("migrated onboarding job awaiting publication", zap.String("job_id", first), zap.Error(err))
					}
				}
			}
		}
	}
	return s.store.GetOnboardingSyncSession(ctx, sess.UserID)
}

func ManagedStageHandler(store *storage.Store, orchestrator *pipeline.Orchestrator, next job.Handler, log *zap.Logger) job.Handler {
	return func(ctx context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		if !j.Managed {
			return next(ctx, j, hb)
		}
		var input stageInput
		if err := json.Unmarshal([]byte(j.InputJSON), &input); err != nil {
			return "", job.NewPermanentError("bad_payload", err)
		}
		sess, err := store.GetOnboardingSyncSessionByID(ctx, input.SessionID)
		if err != nil {
			return "", err
		}
		if sess == nil || sess.UserID != j.UserID || sess.State == storage.OnboardingSyncStateSuperseded {
			return `{"status":"superseded","reason":"binding_revision_changed"}`, nil
		}
		ctx = storage.WithManagedOnboardingWrite(ctx, j, sess.BindingRevision)
		items, from, to, err := managedStageItems(sess, input.Stage)
		if err != nil {
			return "", job.NewPermanentError("bad_payload", err)
		}
		if err := store.PrepareOnboardingPipelineStage(ctx, sess.SessionID, input.Stage, items, from, to); err != nil {
			return "", err
		}
		if j.StepName == analysisRefreshStep && j.Background {
			busy, err := store.HasOtherOnboardingAnalysisRefresh(ctx, j.PipelineRunID, j.ID)
			if err != nil {
				return "", err
			}
			if busy {
				return `{"status":"waiting_analysis"}`, nil
			}
		}
		result, err := next(ctx, j, hb)
		if errors.Is(err, storage.ErrOnboardingAnalysisInputsChanged) && j.StepName != "recent_analysis_coalesced" {
			return `{"status":"waiting_analysis"}`, nil
		}
		if err != nil {
			return "", err
		}
		var coverage StageResult
		if err := json.Unmarshal([]byte(result), &coverage); err != nil || coverage.Stage != input.Stage {
			return "", fmt.Errorf("onboarding pipeline: invalid %s coverage", input.Stage)
		}
		if coverage.Status == StageStatusInProgress && j.ChunkSeq+1 >= maxChunkSeq {
			return "", job.NewPermanentError("chunk_budget_exceeded", fmt.Errorf("onboarding stage %s exceeded %d chunks", input.Stage, maxChunkSeq))
		}
		if err := recordStageResult(ctx, store, sess.SessionID, input.Stage, result, &j.ID); err != nil {
			return "", err
		}
		log.Info("onboarding pipeline checkpoint committed", zap.String("run_id", j.PipelineRunID),
			zap.String("initial_run_id", sess.InitialRunID), zap.String("step", j.StepName),
			zap.Int("chunk_seq", j.ChunkSeq), zap.String("job_id", j.ID), zap.String("status", coverage.Status),
			zap.Time("checkpoint_at", time.Now().UTC()))
		if input.Stage == storage.OnboardingSyncStageExtendedRaw ||
			input.Stage == storage.OnboardingSyncStageHistoricalRaw && coverage.Status == StageStatusInProgress {
			if err := refreshRecentAnalysis(ctx, store, orchestrator, sess, j, coverage.Status != StageStatusInProgress); err != nil {
				log.Warn("onboarding analysis refresh scheduling failed", zap.String("run_id", j.PipelineRunID), zap.Error(err))
			}
		}
		return result, nil
	}
}

func managedStageItems(sess *storage.OnboardingSyncSession, stage string) ([]storage.OnboardingSyncWorkItemSpec, string, string, error) {
	anchor, err := time.Parse("2006-01-02", sess.AnchorDay)
	if err != nil {
		return nil, "", "", err
	}
	switch stage {
	case storage.OnboardingSyncStageRecentRaw:
		return recentWorkItems(anchor)[stage], "", "", nil
	case storage.OnboardingSyncStageRecentAnalysis:
		return nil, anchor.AddDate(0, 0, 1-DefaultRecentActivityDays).Format("2006-01-02"), sess.AnchorDay, nil
	case storage.OnboardingSyncStageExtendedRaw, storage.OnboardingSyncStageHistoricalRaw:
		return sessionStageItems(sess.Provider, anchor)[stage], "", "", nil
	case raceDetectionStep, routeShapesStep:
		return []storage.OnboardingSyncWorkItemSpec{{Kind: stage, RangeFrom: historyFloorDay, RangeTo: sess.AnchorDay}}, "", "", nil
	default:
		return nil, "", "", fmt.Errorf("unknown onboarding stage %s", stage)
	}
}

func refreshRecentAnalysis(ctx context.Context, store *storage.Store, orch *pipeline.Orchestrator, sess *storage.OnboardingSyncSession, j *job.Job, milestone bool) error {
	published, err := store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || published == nil {
		return err
	}
	now := time.Now().UTC()
	asOf := timefmt.ShanghaiToday()
	asOfDay := asOf.Format("2006-01-02")
	digest, err := store.OnboardingAnalysisDigest(ctx, sess.UserID, asOf.AddDate(0, 0, -AnalysisDigestLookbackDays).Format("2006-01-02"), asOfDay)
	if err != nil {
		return err
	}
	policy, err := store.CalibrationPolicy(ctx)
	if err != nil {
		return err
	}
	fingerprint := storage.AnalysisFingerprint(sess.AnchorDay, asOfDay, sess.BindingRevision, policy, digest)
	if fingerprint == published.InputFingerprint {
		return nil
	}
	input, _ := json.Marshal(stageInput{SessionID: sess.SessionID, Stage: storage.OnboardingSyncStageRecentAnalysis})
	key := fmt.Sprintf("pipeline:%s:recent-analysis:%d", j.PipelineRunID, now.Unix()/int64(analysisRefreshWindow/time.Second))
	if milestone {
		key = "pipeline:" + j.PipelineRunID + ":recent-analysis:" + j.StepName
	}
	reserved, err := store.ClaimOnboardingAnalysisRefresh(ctx, sess.SessionID, &job.Job{
		ID: uuid.NewString(), UserID: sess.UserID, PipelineRunID: j.PipelineRunID, Type: catalog.JobTypeOnboardingRecentAnalysis,
		Status: job.StatusQueued, Managed: true, Background: true, StepName: "recent_analysis_coalesced",
		IdempotencyKey: key, InputJSON: string(input), CreatedAt: now, UpdatedAt: now,
	}, published.InputFingerprint, milestone, analysisRefreshWindow)
	if err != nil || reserved == nil {
		return err
	}
	return orch.PublishManaged(ctx, reserved.ID)
}

func (s *Service) viewDispatches(ctx context.Context, sess *storage.OnboardingSyncSession) (map[string]*storage.OnboardingSyncDispatch, error) {
	byStage := make(map[string]*storage.OnboardingSyncDispatch)
	if sess.InitialRunID == "" {
		dispatches, err := s.store.ListOnboardingSyncDispatches(ctx, sess.SessionID)
		for _, d := range dispatches {
			byStage[d.Stage] = d
		}
		return byStage, err
	}
	for _, id := range []string{sess.InitialRunID, sess.BackfillRunID} {
		if id == "" {
			continue
		}
		run, err := s.runs.PipelineRunByID(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, step := range run.Steps {
			d := &storage.OnboardingSyncDispatch{Stage: step.Name, ChunkSeq: step.ChunkSeq, Status: storage.OnboardingSyncDispatchPending}
			if step.JobID != "" {
				d.JobID = &step.JobID
			}
			switch step.Status {
			case job.StatusDone:
				d.Status = storage.OnboardingSyncDispatchDone
			case job.StatusFailed:
				d.Status = storage.OnboardingSyncDispatchFailed
			case job.StatusRunning:
				d.Status = storage.OnboardingSyncDispatchDispatched
			}
			byStage[step.Name] = d
		}
	}
	return byStage, nil
}

func (s *Service) projectManagedReadiness(ctx context.Context, sess *storage.OnboardingSyncSession, v *View) error {
	if sess.BackfillRunID == "" {
		return nil
	}
	run, err := s.runs.PipelineRunByID(ctx, sess.BackfillRunID)
	if err != nil {
		return err
	}
	if v.RecentAnalysis != nil && v.RecentAnalysis.Stale && !run.Status.Terminal() {
		v.RecentAnalysis.Refreshing = true
	}
	auxiliary := map[string]Readiness{}
	for _, step := range run.Steps {
		for i := range v.Stages {
			if v.Stages[i].Stage == step.Name && step.ErrorMessage != "" {
				v.Stages[i].Error = &step.ErrorMessage
			}
		}
		switch step.Name {
		case raceDetectionStep, routeShapesStep:
			auxiliary[step.Name] = managedStepReadiness(step)
		case calibrationStep, metricsStep:
			switch {
			case step.Outcome == "skipped":
				v.HistoricalAnalysisReason = &step.Reason
				v.Readiness.HistoricalAnalysis = ReadinessPending
			case step.Status == job.StatusFailed:
				v.Readiness.HistoricalAnalysis = ReadinessFailed
				if step.ErrorCode != "" {
					v.HistoricalAnalysisReason = &step.ErrorCode
				}
			case step.Name == metricsStep && step.Status == job.StatusDone && s.historical != nil:
				published, err := s.historical.OnboardingHistoricalPublication(ctx, sess)
				if err != nil {
					return err
				}
				if published != nil {
					v.Readiness.HistoricalAnalysis = managedStepReadiness(step)
					if published.State == storage.HistoricalMetricsStateCompletedWithGaps {
						v.Readiness.HistoricalAnalysis = ReadinessReadyWithGaps
					}
					if err := s.projectPublishedRecentEvidence(ctx, published, v); err != nil {
						return err
					}
				}
			case step.Status == job.StatusRunning:
				v.Readiness.HistoricalAnalysis = ReadinessRunning
			}
		}
	}
	race, shapes := auxiliary[raceDetectionStep], auxiliary[routeShapesStep]
	switch {
	case race == ReadinessFailed || shapes == ReadinessFailed:
		v.Readiness.Auxiliary = ReadinessFailed
	case race == ReadinessRunning || shapes == ReadinessRunning:
		v.Readiness.Auxiliary = ReadinessRunning
	case race == ReadinessReady && shapes == ReadinessReady:
		v.Readiness.Auxiliary = ReadinessReady
	case (race == ReadinessReady || race == ReadinessReadyWithGaps) && (shapes == ReadinessReady || shapes == ReadinessReadyWithGaps):
		v.Readiness.Auxiliary = ReadinessReadyWithGaps
	}
	return nil
}

func managedStepReadiness(step job.PipelineStep) Readiness {
	switch step.Status {
	case job.StatusRunning:
		return ReadinessRunning
	case job.StatusFailed:
		return ReadinessFailed
	case job.StatusDone:
		if step.Outcome == "completed_with_gaps" {
			return ReadinessReadyWithGaps
		}
		return ReadinessReady
	default:
		return ReadinessNotStarted
	}
}

func continueAnalysisWait(j *job.Job) (string, bool) {
	var result historicalStepResult
	return "", json.Unmarshal([]byte(j.ResultJSON), &result) == nil && result.Status == "waiting_analysis"
}

func analysisWaitDelay(_ *job.Job) time.Duration {
	return 5 * time.Second
}

func (s *Service) sweepManagedAnalysisRefresh(ctx context.Context) {
	store, ok := s.store.(*storage.Store)
	if !ok || s.pipelines == nil {
		return
	}
	now := time.Now().UTC()
	before := now.Add(-30 * time.Second)
	candidates, err := store.DueOnboardingAnalysisRefresh(ctx, before, s.limit)
	if err != nil {
		s.log.Warn("onboarding pipeline analysis scan failed", zap.Error(err))
		return
	}
	for _, candidate := range candidates {
		if err := s.checkManagedAnalysisRefresh(ctx, store, candidate, before, now); err != nil {
			s.log.Warn("onboarding pipeline analysis check failed", zap.String("run_id", candidate.BackfillRunID), zap.Error(err))
		}
	}
}

func (s *Service) checkManagedAnalysisRefresh(ctx context.Context, store *storage.Store, candidate storage.OnboardingAnalysisRefreshCandidate, before, now time.Time) error {
	claimed, err := store.ClaimOnboardingAnalysisRefreshCheck(ctx, candidate.InitialRunID, before, now)
	if err != nil || !claimed {
		return err
	}
	sess, err := store.GetOnboardingSyncSessionByID(ctx, candidate.InitialRunID)
	if err != nil || sess == nil || sess.Terminal() || sess.BackfillRunID != candidate.BackfillRunID {
		return err
	}
	return refreshRecentAnalysis(ctx, store, s.pipelines, sess, &job.Job{PipelineRunID: candidate.BackfillRunID}, false)
}

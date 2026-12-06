package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

type HistoricalInputsValidator struct {
	Calibration func(context.Context, *storage.HistoricalRecomputeRun) (string, error)
	Metrics     func(context.Context, *storage.HistoricalMetricsRun) (string, error)
}

func ManagedHistoricalHandler(store *storage.Store, next job.Handler, auto bool, validator HistoricalInputsValidator) job.Handler {
	return func(ctx context.Context, j *job.Job, hb job.Heartbeat) (string, error) {
		if !j.Managed {
			if j.CreatedBy == storage.OnboardingHistoricalActor {
				return "", job.NewPermanentError("pipeline_required", errors.New("historical onboarding job requires a pipeline"))
			}
			return next(ctx, j, hb)
		}
		if !auto {
			return `{"status":"skipped","reason":"automatic_historical_recompute_disabled"}`, nil
		}
		var scope storage.OnboardingPipelineInput
		if err := json.Unmarshal([]byte(j.InputJSON), &scope); err != nil {
			return "", job.NewPermanentError("bad_payload", err)
		}
		sess, err := store.GetOnboardingSyncSessionByID(ctx, scope.SessionID)
		if err != nil {
			return "", err
		}
		if sess == nil || sess.UserID != j.UserID || sess.State == storage.OnboardingSyncStateSuperseded {
			return `{"status":"superseded","reason":"binding_revision_changed"}`, nil
		}
		ctx = storage.WithManagedOnboardingWrite(ctx, j, sess.BindingRevision)
		input := map[string]any{}
		if err := json.Unmarshal([]byte(j.InputJSON), &input); err != nil {
			return "", job.NewPermanentError("bad_payload", err)
		}
		result, found, err := resolveHistoricalStep(ctx, store, sess, j, input, validator)
		if found || err != nil {
			return result, err
		}
		b, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		managed := *j
		managed.InputJSON = string(b)
		managed.CreatedBy = storage.OnboardingHistoricalActor
		result, err = next(ctx, &managed, hb)
		if errors.Is(err, storage.ErrManagedHistoricalRunBusy) {
			return `{"status":"waiting_recompute"}`, nil
		}
		if err != nil {
			return "", err
		}
		var state historicalStepResult
		if err := json.Unmarshal([]byte(result), &state); err != nil {
			return "", err
		}
		if state.Status == "merged" {
			return `{"status":"waiting_recompute"}`, nil
		}
		if j.StepName == calibrationStep && (state.Status == "completed" || state.Status == "completed_with_gaps") {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(result), &fields); err != nil {
				return "", err
			}
			id, err := json.Marshal(state.RunID)
			if err != nil {
				return "", err
			}
			fields["calibration_run_id"] = id
			b, err := json.Marshal(fields)
			return string(b), err
		}
		return result, nil
	}
}

func resolveHistoricalStep(ctx context.Context, store *storage.Store, sess *storage.OnboardingSyncSession, j *job.Job, input map[string]any, validator HistoricalInputsValidator) (string, bool, error) {
	if id, _ := input["run_id"].(string); id != "" {
		return "", false, nil
	}
	runs, err := store.ReadOnboardingHistoricalRuns(ctx, sess)
	if err != nil {
		return "", false, err
	}
	if run := runs.ActiveCalibration; run != nil && run.BindingRevision < sess.BindingRevision {
		if err := store.SupersedeHistoricalRecomputeRun(ctx, run.RunID, "binding_revision_changed"); err != nil {
			return "", false, err
		}
		runs.ActiveCalibration = nil
	}
	if run := runs.ActiveMetrics; run != nil && run.BindingRevision < sess.BindingRevision {
		if err := store.SupersedeHistoricalMetricsRun(ctx, run.RunID, "binding_revision_changed"); err != nil {
			return "", false, err
		}
		runs.ActiveMetrics = nil
	}
	asOf, _ := input["as_of_day"].(string)
	if asOf == "" {
		asOf = timefmt.ShanghaiToday().Format("2006-01-02")
		input["as_of_day"] = asOf
	}
	policy, err := store.CalibrationPolicy(ctx)
	if err != nil {
		return "", false, err
	}
	if j.StepName == calibrationStep {
		if run := runs.ActiveCalibration; run != nil {
			return adoptHistoricalWork(ctx, store, j, run.RunID, run.LastJobID, run.ChunkSeq, input)
		}
		if runs.ActiveMetrics != nil {
			return `{"status":"waiting_recompute"}`, true, nil
		}
		r := runs.Calibration
		if r != nil && r.BundleFingerprint != nil && (r.State == storage.HistoricalRecomputeStateCompleted || r.State == storage.HistoricalRecomputeStateCompletedWithGaps) &&
			r.AnalysisAsOfDay == asOf && r.BindingRevision == sess.BindingRevision && r.PolicyVersion == policy.ActiveVersion && r.PolicyRevision == policy.Revision {
			reason, err := validator.Calibration(ctx, r)
			if err != nil {
				return "", false, err
			}
			if reason == "" {
				b, err := json.Marshal(historicalStepResult{
					Status: r.State, RunID: r.RunID, CalibrationRunID: r.RunID, AnalysisDay: r.AnalysisAsOfDay,
				})
				return string(b), true, err
			}
		}
		return "", false, nil
	}
	if run := runs.ActiveMetrics; run != nil {
		return adoptHistoricalWork(ctx, store, j, run.RunID, run.LastJobID, run.ChunkSeq, input)
	}
	if runs.ActiveCalibration != nil {
		return `{"status":"waiting_recompute"}`, true, nil
	}
	calID, _ := input["calibration_run_id"].(string)
	if calID == "" && runs.Calibration != nil && runs.Calibration.BundleFingerprint != nil {
		calID = runs.Calibration.RunID
		asOf = runs.Calibration.AnalysisAsOfDay
		input["calibration_run_id"], input["as_of_day"] = calID, asOf
	}
	publication, err := store.OnboardingHistoricalPublication(ctx, sess)
	if err != nil {
		return "", false, err
	}
	if publication != nil && publication.CalibrationRunID == calID && publication.AnalysisAsOfDay == asOf &&
		publication.PolicyVersion == policy.ActiveVersion && publication.PolicyRevision == policy.Revision {
		reason, err := validator.Metrics(ctx, publication)
		if err != nil {
			return "", false, err
		}
		if reason == "" {
			b, err := json.Marshal(historicalStepResult{Status: publication.State, RunID: publication.RunID, CalibrationRunID: calID, AnalysisDay: asOf})
			return string(b), true, err
		}
	}
	return "", false, nil
}

func adoptHistoricalWork(ctx context.Context, store *storage.Store, j *job.Job, runID string, lastID *string, chunk int, input map[string]any) (string, bool, error) {
	if lastID != nil && *lastID != "" {
		prior, err := store.JobByID(ctx, *lastID)
		if err != nil && !job.IsNotFound(err) {
			return "", false, err
		}
		if prior != nil && prior.Managed && prior.PipelineRunID == j.PipelineRunID && prior.StepName == j.StepName {
			input["run_id"], input["chunk_seq"] = runID, chunk
			return "", false, nil
		}
	}
	if j.ChunkSeq >= maxChunkSeq {
		return "", true, job.NewPermanentError("external_recompute_wait_exhausted", context.DeadlineExceeded)
	}
	return `{"status":"waiting_recompute"}`, true, nil
}

func historicalContinuationDelay(j *job.Job) time.Duration {
	var out historicalStepResult
	if json.Unmarshal([]byte(j.ResultJSON), &out) == nil && out.Status == "waiting_recompute" {
		return 30 * time.Second
	}
	return 0
}

func rewindHistoricalInputs(j *job.Job) (string, string, time.Duration) {
	var state historicalStepResult
	reason := j.ErrorCode
	if json.Unmarshal([]byte(j.ResultJSON), &state) == nil && state.Status == "superseded" {
		reason = state.SupersedeReason
		if reason == "" {
			reason = state.Reason
		}
	}
	switch reason {
	case "data_revision_changed", "input_revision_changed", "policy_revision_changed", "calibration_bundle_changed", "calibration_run_active":
		return calibrationStep, `{"request":true,"run_id":"","chunk_seq":0,"as_of_day":""}`, 5 * time.Second
	default:
		return "", "", 0
	}
}

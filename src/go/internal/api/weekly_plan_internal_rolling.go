package api

import (
	"context"
	"errors"
	"net/http"

	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

const (
	rollingApplyModeInsertOnly = "insert_only"
	rollingApplyModeReplace    = "replace"
)

type weeklyPlanBoundaryRequest struct {
	WeekStart string `json:"week_start"`
	PlanID    string `json:"plan_id"`
	Revision  int64  `json:"revision"`
}

type weeklyPlanExistsResponse struct {
	Error     string `json:"error"`
	Mode      string `json:"mode"`
	WeekStart string `json:"week_start"`
	PlanID    string `json:"plan_id"`
	Revision  int64  `json:"revision"`
}

type rollingPublishRejection struct {
	status int
	code   string
}

var rollingPublishGuardConflicts = []struct {
	cause error
	code  string
}{
	{storage.ErrWeeklyPlanDayChanged, "rolling_day_changed"},
	{storage.ErrWeeklyPlanBoundaryChanged, "rolling_state_changed"},
	{storage.ErrRollingInjuryStateActive, "rolling_state_changed"},
	{storage.ErrMasterPlanRevisionChanged, "weekly_plan_changed"},
}

func rollingApplyMode(body batchApplyWeeklyPlansRequest) (string, bool) {
	switch body.Mode {
	case "", rollingApplyModeReplace:
		return rollingApplyModeReplace, body.FixedWorkoutIDs == nil && body.OmittedWeek == "" && body.RollingWeeks == nil && body.ExpectedInputs == "" && body.Protocol == 0 && body.JobID == "" && body.ClaimAttempt == nil && body.ExpectedMasterRevision == nil && body.ExpectedDay == "" && body.Boundary == nil
	case rollingApplyModeInsertOnly:
		return rollingApplyModeInsertOnly, true
	}
	return "", false
}

func rollingGuardFor(body batchApplyWeeklyPlansRequest) (*storage.RollingPublishGuard, *rollingPublishRejection) {
	if body.ExpectedInputs == "" || body.Protocol != job.RollingScopeProtocol || body.JobID == "" || body.ClaimAttempt == nil || *body.ClaimAttempt < 1 ||
		body.ExpectedMasterRevision == nil || *body.ExpectedMasterRevision < 0 {
		return nil, &rollingPublishRejection{http.StatusBadRequest, "rolling_guard_required"}
	}
	if _, ok := job.ParseRollingDay(body.ExpectedDay); !ok {
		return nil, &rollingPublishRejection{http.StatusBadRequest, "rolling_guard_required"}
	}
	guard := &storage.RollingPublishGuard{ExpectedMasterRevision: body.ExpectedMasterRevision, ExpectedDay: body.ExpectedDay}
	for _, boundary := range body.Boundary {
		if _, ok := job.ParseRollingDay(boundary.WeekStart); !ok || boundary.Revision < 0 {
			return nil, &rollingPublishRejection{http.StatusBadRequest, "invalid request body"}
		}
		guard.Boundary = append(guard.Boundary, storage.WeeklyPlanBoundaryExpectation{
			WeekStart: boundary.WeekStart, PlanID: boundary.PlanID, Revision: boundary.Revision,
		})
	}
	return guard, nil
}

func (w *weeklyPlanRoutes) rollingPublishGuard(
	ctx context.Context, userID string, body batchApplyWeeklyPlansRequest, weekStarts []string,
) (*storage.RollingPublishGuard, *rollingPublishRejection) {
	mode, ok := rollingApplyMode(body)
	if !ok {
		return nil, &rollingPublishRejection{http.StatusBadRequest, "invalid request body"}
	}
	if mode == rollingApplyModeReplace {
		return nil, nil
	}
	guard, rejection := rollingGuardFor(body)
	if rejection != nil {
		return nil, rejection
	}
	if w.jobs == nil {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_guard_unsupported"}
	}
	stored, err := w.jobs.Get(ctx, body.JobID)
	var notFound *job.ErrNotFound
	switch {
	case err == nil:
	case errors.As(err, &notFound):
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	default:
		w.log.Error("rolling publish guard read job failed", zapErr(err), zap.String("user_id", userID), zap.String("job_id", body.JobID))
		return nil, &rollingPublishRejection{http.StatusInternalServerError, "internal error"}
	}
	if stored == nil || stored.UserID != userID || stored.Type != job.RollingJobType || stored.Status != job.StatusRunning {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	if stored.Attempts != *body.ClaimAttempt {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	masterPlanID, scope, trusted := job.DecodeRollingRequest(stored.InputJSON)
	if !trusted {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
	}
	if masterPlanID == "" || masterPlanID != body.MasterPlanID {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	if scope.Day != body.ExpectedDay || *scope.MasterRevision != *body.ExpectedMasterRevision {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
	}
	guard.FixedWorkoutIDs = body.FixedWorkoutIDs
	guard.OmittedWeek = body.OmittedWeek
	guard.ExpectedInputs = body.ExpectedInputs
	guard.JobID = body.JobID
	guard.ClaimAttempt = *body.ClaimAttempt
	guard.InputJSON = stored.InputJSON
	for _, doc := range body.Weeks {
		sessions, _ := doc["sessions"].([]any)
		for _, raw := range sessions {
			session, _ := raw.(map[string]any)
			day, _ := session["date"].(string)
			if day < scope.EarliestDate || (day == scope.Day && (scope.Origin != "scan" || scope.WeekStarts[0] != day)) {
				return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
			}
		}
	}
	if !scope.Covers(weekStarts) {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
	}
	return guard, nil
}

func rollingPublishConflictCode(err error) (string, bool) {
	for _, conflict := range rollingPublishGuardConflicts {
		if errors.Is(err, conflict.cause) {
			return conflict.code, true
		}
	}
	return "", false
}

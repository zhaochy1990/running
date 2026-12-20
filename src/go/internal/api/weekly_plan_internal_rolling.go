package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

const (
	rollingApplyModeInsertOnly = "insert_only"
	rollingApplyModeReplace    = "replace"
	rollingPublishProtocol     = 1
	rollingBlockJobType        = "generate_rolling_block"
	rollingScopeKindBlock      = "block"
	rollingScopeKindTargetOnly = "target_only"
	rollingScopeOriginChat     = "chat"
	rollingScopeOriginScan     = "scan"
)

type rollingScopePayload struct {
	Protocol       int      `json:"protocol"`
	Kind           string   `json:"kind"`
	Origin         string   `json:"origin"`
	Day            string   `json:"day"`
	MasterRevision *int64   `json:"master_revision"`
	StartWeek      int      `json:"start_week"`
	EndWeek        int      `json:"end_week"`
	EarliestDate   string   `json:"earliest_date"`
	WeekStarts     []string `json:"week_starts"`
	Targets        []string `json:"targets"`
	Omittable      []string `json:"omittable"`
}

type rollingJobEnvelope struct {
	MasterPlanID string          `json:"master_plan_id"`
	Scope        json.RawMessage `json:"scope"`
}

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

func parseRollingDay(value string) (time.Time, bool) {
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil || parsed.Format("2006-01-02") != value {
		return time.Time{}, false
	}
	return parsed, true
}

func rollingUniqueSubset(part []string, whole []string) bool {
	seen := make(map[string]bool, len(part))
	for _, item := range part {
		if seen[item] || !slices.Contains(whole, item) {
			return false
		}
		seen[item] = true
	}
	return true
}

func (scope *rollingScopePayload) valid() bool {
	if scope.Protocol != rollingPublishProtocol || scope.MasterRevision == nil || *scope.MasterRevision < 0 || scope.StartWeek < 1 {
		return false
	}
	if scope.EndWeek < scope.StartWeek || len(scope.WeekStarts) != scope.EndWeek-scope.StartWeek+1 {
		return false
	}
	day, dayOK := parseRollingDay(scope.Day)
	earliest, earliestOK := parseRollingDay(scope.EarliestDate)
	if !dayOK || !earliestOK {
		return false
	}
	for index, weekStart := range scope.WeekStarts {
		monday, ok := parseRollingDay(weekStart)
		if !ok || monday.Weekday() != time.Monday {
			return false
		}
		if index == 0 {
			continue
		}
		previous, _ := parseRollingDay(scope.WeekStarts[index-1])
		if !monday.Equal(previous.AddDate(0, 0, 7)) {
			return false
		}
	}
	if len(scope.Targets) == 0 || !rollingUniqueSubset(scope.Targets, scope.WeekStarts) || !rollingUniqueSubset(scope.Omittable, scope.Targets) {
		return false
	}
	first, _ := parseRollingDay(scope.WeekStarts[0])
	last, _ := parseRollingDay(scope.WeekStarts[len(scope.WeekStarts)-1])
	lastSunday := last.AddDate(0, 0, 6)
	if earliest.Before(day) || earliest.After(lastSunday) {
		return false
	}
	switch scope.Kind {
	case rollingScopeKindBlock:
		if scope.Origin != rollingScopeOriginChat && scope.Origin != rollingScopeOriginScan {
			return false
		}
		return !day.Before(first) && !day.After(lastSunday)
	case rollingScopeKindTargetOnly:
		serviceMondayOffset := (int(day.Weekday()) - int(time.Monday) + 7) % 7
		serviceMonday := day.AddDate(0, 0, -serviceMondayOffset)
		return len(scope.WeekStarts) == 1 && scope.Targets[0] == scope.WeekStarts[0] && len(scope.Omittable) == 0 &&
			scope.Origin == rollingScopeOriginChat && earliest.Equal(first) && serviceMonday.Equal(first.AddDate(0, 0, -7))
	}
	return false
}

func decodeRollingScope(inputJSON string) (rollingJobEnvelope, *rollingScopePayload, bool) {
	var envelope rollingJobEnvelope
	if err := json.Unmarshal([]byte(inputJSON), &envelope); err != nil || len(envelope.Scope) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Scope), []byte("null")) {
		return envelope, nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(envelope.Scope))
	decoder.DisallowUnknownFields()
	var scope rollingScopePayload
	if err := decoder.Decode(&scope); err != nil || !scope.valid() {
		return envelope, nil, false
	}
	return envelope, &scope, true
}

func rollingApplyMode(body batchApplyWeeklyPlansRequest) (string, bool) {
	switch body.Mode {
	case "":
		return rollingApplyModeReplace, true
	case rollingApplyModeReplace:
		return rollingApplyModeReplace, true
	case rollingApplyModeInsertOnly:
		return rollingApplyModeInsertOnly, true
	}
	return "", false
}

func rollingGuardFor(body batchApplyWeeklyPlansRequest) (*storage.RollingPublishGuard, *rollingPublishRejection) {
	if body.Protocol != rollingPublishProtocol || body.JobID == "" || body.ClaimAttempt == nil || *body.ClaimAttempt < 1 ||
		!rollingValidDay(body.ExpectedDay) || body.ExpectedMasterRevision == nil || *body.ExpectedMasterRevision < 0 {
		return nil, &rollingPublishRejection{http.StatusBadRequest, "rolling_guard_required"}
	}
	guard := &storage.RollingPublishGuard{ExpectedMasterRevision: body.ExpectedMasterRevision, ExpectedDay: body.ExpectedDay}
	for _, boundary := range body.Boundary {
		if !rollingValidDay(boundary.WeekStart) || boundary.Revision < 0 {
			return nil, &rollingPublishRejection{http.StatusBadRequest, "invalid request body"}
		}
		guard.Boundary = append(guard.Boundary, storage.WeeklyPlanBoundaryExpectation{
			WeekStart: boundary.WeekStart, PlanID: boundary.PlanID, Revision: boundary.Revision,
		})
	}
	return guard, nil
}

func rollingValidDay(value string) bool {
	_, ok := parseRollingDay(value)
	return ok
}

func (w *weeklyPlanRoutes) authorizeRollingPublish(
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
	if stored == nil || stored.UserID != userID || stored.Type != rollingBlockJobType || stored.Status != job.StatusRunning {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	if body.ClaimAttempt != nil && stored.Attempts != *body.ClaimAttempt {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	envelope, scope, trusted := decodeRollingScope(stored.InputJSON)
	if !trusted {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
	}
	if envelope.MasterPlanID == "" || envelope.MasterPlanID != body.MasterPlanID {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_job_mismatch"}
	}
	if scope.Day != body.ExpectedDay || *scope.MasterRevision != *body.ExpectedMasterRevision {
		return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
	}
	for _, weekStart := range weekStarts {
		if !slices.Contains(scope.WeekStarts, weekStart) {
			return nil, &rollingPublishRejection{http.StatusConflict, "rolling_scope_violation"}
		}
	}
	if scope.Kind == rollingScopeKindTargetOnly && (len(weekStarts) != 1 || weekStarts[0] != scope.Targets[0]) {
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

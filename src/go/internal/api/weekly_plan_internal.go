package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

// Internal rolling materialization channel (#858 PR-A): the TS plan-job worker
// applies weekly docs a rolling kernel produced in one batch and
// lists the weeks already materialized for a master plan. Same X-Internal-Token
// tier as the internal job surface (ADR 0033); the admin JWT tier and the user
// tier cannot enter.

type batchApplyWeeklyPlansRequest struct {
	FixedWorkoutIDs        []string                    `json:"fixed_workout_ids,omitempty"`
	MasterPlanID           string                      `json:"master_plan_id" binding:"required"`
	Weeks                  []map[string]any            `json:"weeks"`
	RollingWeeks           []map[string]any            `json:"rolling_weeks"`
	Mode                   string                      `json:"mode"`
	Protocol               int                         `json:"protocol"`
	JobID                  string                      `json:"job_id"`
	ClaimAttempt           *int                        `json:"claim_attempt"`
	OmittedWeek            string                      `json:"omitted_week,omitempty"`
	ExpectedInputs         string                      `json:"expected_inputs"`
	ExpectedDay            string                      `json:"expected_day"`
	ExpectedMasterRevision *int64                      `json:"expected_master_revision"`
	Boundary               []weeklyPlanBoundaryRequest `json:"boundary"`
}

type batchApplyWeeklyPlanResult struct {
	WeekStart string `json:"week_start"`
	PlanID    string `json:"plan_id"`
	Revision  int64  `json:"revision"`
	Replaced  bool   `json:"replaced"`
}

type batchApplyWeeklyPlansResponse struct {
	Results    []batchApplyWeeklyPlanResult `json:"results"`
	Mode       string                       `json:"mode"`
	Protocol   int                          `json:"protocol,omitempty"`
	WeekStarts []string                     `json:"week_starts"`
}

type internalWeekRowResponse struct {
	BrokenPredecessor bool      `json:"broken_predecessor,omitempty"`
	CatchUpStart      bool      `json:"catch_up_start,omitempty"`
	OmittedPrevious   bool      `json:"omitted_previous,omitempty"`
	Materialized      bool      `json:"materialized"`
	CreatedAt         time.Time `json:"created_at"`
	WeekStart         string    `json:"week_start"`
	MasterPlanID      *string   `json:"master_plan_id"`
	PlanID            string    `json:"plan_id"`
	Revision          int64     `json:"revision"`
}

type listInternalWeeksResponse struct {
	ExpectedInputs      string                    `json:"expected_inputs,omitempty"`
	Scope               *job.RollingScope         `json:"scope,omitempty"`
	Mode                string                    `json:"mode,omitempty"`
	Weeks               []internalWeekRowResponse `json:"weeks"`
	Protocol            int                       `json:"protocol"`
	InsertOnlySupported bool                      `json:"insert_only_supported"`
}

// registerInternal mounts the rolling weekly channel on the default-deny
// authenticated group (internal tier only; the handlers re-check the tier).
func (w *weeklyPlanRoutes) registerInternal(rg *gin.RouterGroup) {
	if w.store == nil {
		return
	}
	rg.POST("/api/internal/users/:user_id/plan/weeks/batch-apply", w.batchApply)
	rg.GET("/api/internal/users/:user_id/plan/weeks", w.listInternalWeeks)
}

// batchApply validates and applies a batch of weekly docs for one master plan.
// A week with an existing active row under the same master plan is replaced
// with revision+1; a row under a different master plan is a 409 (changing
// plans goes through the master-plan apply/update path). The whole batch is one
// storage transaction — validation, replacement and workout materialization
// commit or roll back together — so any failure leaves every week untouched and
// a redelivery stays safe.
//
//	@Summary		Batch-apply weekly docs (internal, rolling channel)
//	@Description	Internal-only (#858). Applies a batch of validated weekly-plan docs linked to one master plan. Same-plan weeks replace with revision+1; weeks owned by a different master plan are rejected with 409. Any invalid week rejects the whole batch.
//	@Tags			weekly-plan
//	@Accept			json
//	@Produce		json
//	@Param			user_id	path		string							true	"Target user UUID"
//	@Param			body	body		batchApplyWeeklyPlansRequest	true	"Master plan id plus the weekly docs to apply"
//	@Success		201		{object}	batchApplyWeeklyPlansResponse
//	@Failure		400		{object}	errorResponse
//	@Failure		401		{object}	errorResponse
//	@Failure		403		{object}	errorResponse
//	@Failure		409		{object}	errorResponse
//	@Failure		413		{object}	errorResponse
//	@Failure		422		{object}	errorResponse
//	@Failure		500		{object}	errorResponse
//	@Security		InternalToken
//	@Router			/api/internal/users/{user_id}/plan/weeks/batch-apply [post]
func (w *weeklyPlanRoutes) batchApply(c *gin.Context) {
	if callerFrom(c).Tier != TierInternal {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	userID := c.Param("user_id")
	if _, err := uuid.Parse(userID); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_user"})
		return
	}

	var body batchApplyWeeklyPlansRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		if isBodyTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, errorResponse{Error: "weekly_plan_too_large"})
			return
		}
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid request body"})
		return
	}
	masterPlanID, err := uuid.Parse(body.MasterPlanID)
	if err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_master_plan"})
		return
	}
	if body.Mode == rollingApplyModeInsertOnly {
		if body.Weeks != nil {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid request body"})
			return
		}
		body.Weeks = body.RollingWeeks
	}
	if len(body.Weeks) == 0 {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "empty_weeks"})
		return
	}

	ctx := c.Request.Context()
	requestedWeeks := make([]string, 0, len(body.Weeks))
	for _, document := range body.Weeks {
		weekName, _ := document["week_name"].(string)
		weekStart, _, ok := weekIdentity(weekName)
		if !ok {
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
			return
		}
		requestedWeeks = append(requestedWeeks, weekStart)
	}
	guard, rejection := w.rollingPublishGuard(ctx, userID, body, requestedWeeks)
	if rejection != nil {
		c.JSON(rejection.status, errorResponse{Error: rejection.code})
		return
	}
	insertOnly := guard != nil
	mode, _ := rollingApplyMode(body)
	// Phase 1 validates every week and pre-resolves the replacement
	// expectation, so content errors and cross-plan conflicts are rejected
	// before anything is written.
	seen := make(map[string]bool, len(body.Weeks))
	items := make([]storage.WeeklyPlanBatchItem, 0, len(body.Weeks))
	for index, document := range body.Weeks {
		weekName, _ := document["week_name"].(string)
		weekStart, _, ok := weekIdentity(weekName)
		if !ok {
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
			return
		}
		if seen[weekStart] {
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "duplicate_week"})
			return
		}
		seen[weekStart] = true
		content, err := validateAppliedWeeklyPlan(document, weekName)
		if err != nil {
			w.log.Warn("batch apply week content invalid", zapErr(err), zap.String("user_id", userID), zap.Int("week_index", index))
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
			return
		}
		active, err := w.store.GetActiveWeeklyPlan(ctx, userID, weekStart)
		if err != nil {
			w.log.Error("batch apply read active week failed", zapErr(err), zap.String("user_id", userID))
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
			return
		}
		var replacement *storage.WeeklyPlanReplacement
		if active != nil {
			if active.MasterPlanID == nil || *active.MasterPlanID != masterPlanID.String() {
				// A weekly row belongs to another master plan: replacing it is a
				// plan change, which is the master apply/update path's decision.
				c.JSON(http.StatusConflict, errorResponse{Error: "weekly_plan_master_plan_conflict"})
				return
			}
			if insertOnly {
				c.JSON(http.StatusConflict, weeklyPlanExistsResponse{
					Error: "weekly_plan_exists", Mode: rollingApplyModeInsertOnly,
					WeekStart: weekStart, PlanID: active.PlanID, Revision: active.Revision,
				})
				return
			}
			replacement = &storage.WeeklyPlanReplacement{PlanID: active.PlanID, Revision: active.Revision}
		}
		items = append(items, storage.WeeklyPlanBatchItem{
			WeekStart: weekStart, Content: string(content), Replacement: replacement,
		})
	}

	// Phase 2 applies the whole batch in one storage transaction: revision
	// expectations, cross-plan checks and workout materialization commit or
	// roll back together, so a conflict on any week leaves every week untouched.
	var applied []storage.WeeklyPlanBatchResult
	if insertOnly {
		applied, err = w.store.ApplyRollingWeeklyPlans(ctx, userID, items, masterPlanID.String(), *guard)
	} else {
		applied, err = w.store.ApplyStructuredWeeklyPlansBatch(ctx, userID, items, masterPlanID.String())
	}
	if errors.Is(err, storage.ErrWeeklyPlanInvalidBatch) {
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}
	if errors.Is(err, storage.ErrWeeklyPlanMasterPlanConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "weekly_plan_master_plan_conflict"})
		return
	}
	if insertOnly && errors.Is(err, storage.ErrWeeklyPlanExists) {
		c.JSON(http.StatusConflict, weeklyPlanExistsResponse{Error: "weekly_plan_exists", Mode: rollingApplyModeInsertOnly})
		return
	}
	if insertOnly {
		if code, conflicted := rollingPublishConflictCode(err); conflicted {
			c.JSON(http.StatusConflict, errorResponse{Error: code})
			return
		}
	}
	if errors.Is(err, storage.ErrMasterPlanConflict) || errors.Is(err, storage.ErrWeeklyPlanExists) || errors.Is(err, storage.ErrWeeklyPlanConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "weekly_plan_changed"})
		return
	}
	if err != nil {
		w.log.Error("batch apply failed", zapErr(err), zap.String("user_id", userID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	results := make([]batchApplyWeeklyPlanResult, 0, len(applied))
	for _, week := range applied {
		results = append(results, batchApplyWeeklyPlanResult{
			WeekStart: week.WeekStart, PlanID: week.PlanID,
			Revision: week.Revision, Replaced: week.Replaced,
		})
	}
	c.JSON(http.StatusCreated, batchApplyWeeklyPlansResponse{Results: results, Mode: mode, Protocol: body.Protocol, WeekStarts: requestedWeeks})
}

// listInternalWeeks returns the weeks materialized for one master plan
// (oldest first), so the rolling worker can compute lastGeneratedWeek.
//
//	@Summary		List materialized weeks (internal, rolling channel)
//	@Description	Internal-only (#858). Returns the active weekly rows linked to a master plan: week_start, master_plan_id and revision, oldest first.
//	@Tags			weekly-plan
//	@Produce		json
//	@Param			user_id			path	string	true	"Target user UUID"
//	@Param			master_plan_id	query	string	true	"Master plan UUID"
//	@Success		200	{object}	listInternalWeeksResponse
//	@Failure		400	{object}	errorResponse
//	@Failure		401	{object}	errorResponse
//	@Failure		403	{object}	errorResponse
//	@Failure		500	{object}	errorResponse
//	@Security		InternalToken
//	@Router			/api/internal/users/{user_id}/plan/weeks [get]
func (w *weeklyPlanRoutes) listInternalWeeks(c *gin.Context) {
	if callerFrom(c).Tier != TierInternal {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	userID := c.Param("user_id")
	if _, err := uuid.Parse(userID); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_user"})
		return
	}
	masterPlanID := c.Query("master_plan_id")
	if _, err := uuid.Parse(masterPlanID); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_master_plan"})
		return
	}

	plans, err := w.store.ListActiveWeeklyPlans(c.Request.Context(), userID)
	if err != nil {
		w.log.Error("internal list weekly weeks failed", zapErr(err), zap.String("user_id", userID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	var materialized map[string]bool
	if reader, ok := w.store.(interface {
		MaterializedRuns(context.Context, string, []storage.WeeklyPlan) (map[string]bool, error)
	}); ok {
		materialized, err = reader.MaterializedRuns(c.Request.Context(), userID, plans)
		if err != nil {
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
			return
		}
	}
	weeks := make([]internalWeekRowResponse, 0, len(plans))
	for _, plan := range plans {
		if (plan.MasterPlanID == nil || *plan.MasterPlanID != masterPlanID) && (c.Query("boundary_week") == "" || len(plan.WeekStart) < 10 || c.Query("boundary_week") != plan.WeekStart[:10]) {
			continue
		}
		start, err := parseStoredWeekStart(plan.WeekStart)
		if err != nil || start.Weekday() != time.Monday {
			w.log.Error("internal weekly row has invalid identity", zap.String("plan_id", plan.PlanID), zap.String("week_start", plan.WeekStart))
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
			return
		}
		weeks = append(weeks, internalWeekRowResponse{
			BrokenPredecessor: plan.CatchUpProof != nil, CreatedAt: plan.CreatedAt, Materialized: materialized[plan.PlanID], WeekStart: start.Format("2006-01-02"), MasterPlanID: plan.MasterPlanID, PlanID: plan.PlanID, Revision: plan.Revision,
		})
	}
	sort.Slice(weeks, func(i, j int) bool { return weeks[i].WeekStart < weeks[j].WeekStart })
	for i := range weeks {
		if !weeks[i].BrokenPredecessor {
			if i == 0 {
				continue
			}
			prev, _ := job.ParseRollingDay(weeks[i-1].WeekStart)
			if prev.AddDate(0, 0, 7).Format(time.DateOnly) == weeks[i].WeekStart {
				continue
			}
		}
		if reader, ok := w.store.(interface {
			VerifiedRollingGaps(context.Context, string, []storage.WeeklyPlan) (map[string]bool, map[string]bool, error)
		}); ok {
			proof, resumed, err := reader.VerifiedRollingGaps(c.Request.Context(), userID, plans)
			if err != nil {
				c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
				return
			}
			for k := range weeks {
				weeks[k].CatchUpStart = k > 0 && weeks[k-1].Materialized && weeks[k].Materialized && resumed[weeks[k].PlanID]
				if weeks[k].CatchUpStart {
					weeks[k].BrokenPredecessor = false
				}
				weeks[k].OmittedPrevious = weeks[k].Materialized && proof[weeks[k].PlanID]
			}
		}
		break
	}
	result := listInternalWeeksResponse{Weeks: weeks, Protocol: job.RollingScopeProtocol, InsertOnlySupported: w.jobs != nil}
	if id := c.Query("rolling_job_id"); id != "" && w.jobs != nil {
		reader, ok := w.store.(interface {
			RollingInputs(context.Context, string, *job.RollingScope) (string, error)
		})
		if !ok {
			c.JSON(http.StatusConflict, errorResponse{Error: "rolling_guard_unsupported"})
			return
		}
		stored, err := w.jobs.Get(c.Request.Context(), id)
		if err != nil || stored == nil || stored.UserID != userID || stored.Type != job.RollingJobType || stored.Status != job.StatusRunning {
			c.JSON(http.StatusConflict, errorResponse{Error: "rolling_job_mismatch"})
			return
		}
		plan, scope, valid := job.DecodeRollingRequest(stored.InputJSON)
		if !valid || plan != masterPlanID {
			c.JSON(http.StatusConflict, errorResponse{Error: "rolling_scope_violation"})
			return
		}
		result.Mode = rollingApplyModeInsertOnly
		result.Scope = scope
		result.ExpectedInputs, err = reader.RollingInputs(c.Request.Context(), userID, scope)
		if err != nil {
			w.log.Error("rolling inputs read failed", zapErr(err))
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
			return
		}
	}
	c.JSON(http.StatusOK, result)
}

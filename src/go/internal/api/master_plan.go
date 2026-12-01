package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/logging"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

// ─────────────────────────────────────────────────────────────────────────────
// Dependencies (ADR 0024). The master-plan read surface is a sibling registrar
// with its own store port, mounted on the shared authed group.
// ─────────────────────────────────────────────────────────────────────────────

// MasterPlanStore is the MySQL persistence needed by the unified current-plan
// reader. GetCurrentMasterPlan returns either content representation and never
// falls back to Python, Azure, files, or SQLite.
type MasterPlanStore interface {
	GetCurrentMasterPlan(ctx context.Context, userID string) (*storage.MasterPlan, error)
	RunningWeekSummaries(ctx context.Context, userID string, windows []storage.WeekWindow) (map[int]storage.RunningWeekSummary, error)
	TrainingDoseWeekSummaries(ctx context.Context, userID string, windows []storage.WeekWindow) (map[int]storage.TrainingDoseWeekSummary, error)
	ApplyStructuredMasterPlanWithWeeks(ctx context.Context, userID, goalID, content, applyToken string, replacement *storage.MasterPlanReplacement, items []storage.WeeklyPlanBatchItem, asOf ...string) (*storage.MasterPlan, *storage.MasterPlan, error)
	UpdateActiveMasterPlan(ctx context.Context, userID, goalID, content string, expectation *storage.MasterPlanReplacement) (*storage.MasterPlan, error)
	// ListActiveWeeklyPlans feeds the read merge (#858): the athlete's weekly
	// rows overlay/extend the snapshot weeks on the current-plan read.
	ListActiveWeeklyPlans(ctx context.Context, userID string) ([]storage.WeeklyPlan, error)
	// DeleteStaleFutureWeeklyPlans / SupersedePendingAdjustments are the
	// plan-change cleanups (#858): stale current/future weekly rows of the
	// replaced plan and its anchored pending proposals are removed when a new
	// plan lands. Finished weeks are history and stay readable.
	DeleteStaleFutureWeeklyPlans(ctx context.Context, userID, keepMasterPlanID string, now time.Time) (int64, error)
	SupersedePendingAdjustments(ctx context.Context, userID string) (int64, error)
}

type masterPlanRoutes struct {
	store MasterPlanStore
	jobs  JobGetter
	log   *zap.Logger
}

func newMasterPlanRoutes(store MasterPlanStore, jobs JobGetter, log *zap.Logger) *masterPlanRoutes {
	if log == nil {
		log = logging.Default()
	}
	return &masterPlanRoutes{store: store, jobs: jobs, log: log}
}

// register mounts the current season-plan read endpoints and the user-side
// apply-from-content mutation (#585) on the already-authenticated group.
// /me remains as a compatibility alias for Web clients.
func (m *masterPlanRoutes) register(rg *gin.RouterGroup) {
	if m.store == nil {
		return
	}
	rg.GET("/api/users/me/master-plan/current", m.getCurrent)
	rg.GET("/api/users/:user_id/master-plan/current", m.getCurrentForUser)
	rg.POST("/api/users/me/master-plan/apply", m.applyFromContent)
}

// registerAdminWrites mounts the narrow administrator-only master plan
// import/update paths on the parent authenticated group. The handlers still
// verify TierAdmin so user and internal callers cannot use them.
func (m *masterPlanRoutes) registerAdminWrites(rg *gin.RouterGroup) {
	if m.store == nil {
		return
	}
	rg.POST("/api/users/:user_id/master-plan", m.apply)
	rg.PATCH("/api/users/:user_id/master-plan", m.update)
}

type applyMasterPlanRequest struct {
	Content                map[string]any `json:"content" binding:"required"`
	ReplaceExisting        bool           `json:"replace_existing"`
	ExpectedActivePlanID   *string        `json:"expected_active_plan_id"`
	ExpectedActiveRevision *int64         `json:"expected_active_revision"`
}

type applyMasterPlanResponse struct {
	InitialWeeks   initialWeekResult         `json:"initial_weeks"`
	Success        bool                      `json:"success"`
	Plan           currentSeasonPlanEnvelope `json:"plan"`
	ReplacedPlanID *string                   `json:"replaced_plan_id"`
}

type updateMasterPlanRequest struct {
	Content                map[string]any `json:"content" binding:"required"`
	ExpectedActivePlanID   *string        `json:"expected_active_plan_id"`
	ExpectedActiveRevision *int64         `json:"expected_active_revision"`
}

type updateMasterPlanResponse struct {
	Success bool                      `json:"success"`
	Plan    currentSeasonPlanEnvelope `json:"plan"`
}

// apply imports a validated structured Master Plan for an existing athlete.
// A caller must explicitly identify the active plan it confirmed replacing;
// the store then archives that exact revision and inserts the new active row
// atomically.
//
//	@Summary		Apply a structured Master Plan as an administrator
//	@Description	Creates a new active master plan for an athlete. Only the admin JWT tier may call it; user and internal callers are denied. Replacing one requires replace_existing plus the confirmed active plan id and revision; the prior plan is archived atomically.
//	@Tags			master-plan
//	@Accept			json
//	@Produce		json
//	@Param			user_id	path		string					 true	"Target user UUID"
//	@Param			body		body		applyMasterPlanRequest true	"Structured plan and replacement decision"
//	@Success		201			{object}	applyMasterPlanResponse
//	@Failure		400			{object}	errorResponse
//	@Failure		401			{object}	errorResponse
//	@Failure		403			{object}	errorResponse
//	@Failure		409			{object}	errorResponse
//	@Failure		413			{object}	errorResponse
//	@Failure		422			{object}	errorResponse
//	@Failure		500			{object}	errorResponse
//	@Security		BearerAuth
//	@Router			/api/users/{user_id}/master-plan [post]
func (m *masterPlanRoutes) apply(c *gin.Context) {
	if callerFrom(c).Tier != TierAdmin {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	uid := c.Param("user_id")
	if _, err := uuid.Parse(uid); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_user"})
		return
	}

	var request applyMasterPlanRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		if isBodyTooLarge(err) {
			m.log.Warn("apply master plan body too large", zapErr(err), zap.String("user_id", uid))
			c.JSON(http.StatusRequestEntityTooLarge, errorResponse{Error: "master_plan_too_large"})
			return
		}
		m.log.Warn("apply master plan bind failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}
	exp, err := parseReplacementExpectation(request.ReplaceExisting, request.ExpectedActivePlanID, request.ExpectedActiveRevision)
	if err != nil {
		m.log.Warn("apply master plan invalid replacement expectation", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_replacement"})
		return
	}
	var replacement *storage.MasterPlanReplacement
	if exp != nil {
		replacement = &storage.MasterPlanReplacement{PlanID: exp.PlanID, Revision: exp.Revision}
	}
	content, goalID, err := validateAppliedMasterPlan(request.Content)
	if err != nil {
		m.log.Warn("apply master plan content invalid", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}

	if err := m.verifyCandidate(c.Request.Context(), uid, request.Content, ""); err != nil {
		if errors.Is(err, errInvalidCandidate) {
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_candidate"})
		} else {
			m.log.Error("candidate lookup failed", zapErr(err), zap.String("user_id", uid))
			c.JSON(http.StatusServiceUnavailable, errorResponse{Error: "candidate_unavailable"})
		}
		return
	}
	today := timefmt.ShanghaiToday().Format("2006-01-02")
	weeks, skipped, replayed, err := m.prepareInitialWeeks(c.Request.Context(), uid, request.Content, replacement, "", today)
	if err != nil {
		m.log.Warn("initial weekly plan preparation failed", zapErr(err), zap.String("user_id", uid))
		if errors.Is(err, storage.ErrMasterPlanExists) {
			c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_exists"})
		} else if errors.Is(err, storage.ErrWeeklyPlanMasterPlanConflict) {
			c.JSON(http.StatusConflict, errorResponse{Error: "initial_week_conflict"})
		} else {
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		}
		return
	}
	created, replaced, err := m.store.ApplyStructuredMasterPlanWithWeeks(c.Request.Context(), uid, goalID, string(content), "", replacement, weeks, today)
	if errors.Is(err, storage.ErrMasterPlanExists) {
		c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_exists"})
		return
	}
	if errors.Is(err, storage.ErrMasterPlanConflict) || errors.Is(err, storage.ErrWeeklyPlanExists) || errors.Is(err, storage.ErrWeeklyPlanConflict) || errors.Is(err, storage.ErrWeeklyPlanMasterPlanConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_changed"})
		return
	}
	if err != nil {
		m.log.Error("apply structured master plan failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	envelope, _, _, err := buildCurrentEnvelope(created, nil, timefmt.ShanghaiToday(), m.log)
	if err != nil {
		m.log.Error("applied master plan is invalid", zapErr(err), zap.String("plan_id", created.PlanID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	var replacedID *string
	if replaced != nil {
		replacedID = &replaced.PlanID
	}
	c.JSON(http.StatusCreated, applyMasterPlanResponse{
		InitialWeeks:   initialWeeksResult(weeks, skipped, replayed),
		Success:        true,
		Plan:           envelope,
		ReplacedPlanID: replacedID,
	})
}

// applyFromContent is the user-side apply-from-content endpoint (#585): the
// coach card carries the full v2 plan content plus a one-shot apply_token, and
// the athlete applies it explicitly — until then nothing is persisted. The
// token is the idempotency key: replaying it returns the already-applied plan
// instead of creating a second one. Replacing an existing active plan requires
// the confirmed active plan id + revision (the card flow prechecks current and
// shows the replace dialog first).
type applyFromContentMasterPlanRequest struct {
	Content                map[string]any `json:"content" binding:"required"`
	ApplyToken             string         `json:"apply_token" binding:"required"`
	ExpectedActivePlanID   *string        `json:"expected_active_plan_id"`
	ExpectedActiveRevision *int64         `json:"expected_active_revision"`
}

type applyFromContentMasterPlanResponse struct {
	InitialWeeks   initialWeekResult         `json:"initial_weeks"`
	Success        bool                      `json:"success"`
	Plan           currentSeasonPlanEnvelope `json:"plan"`
	PlanID         string                    `json:"plan_id"`
	ReplacedPlanID *string                   `json:"replaced_plan_id"`
}

// applyFromContent applies a coach-generated season plan for the caller.
//
//	@Summary		Apply a coach-generated season plan (apply-from-content)
//	@Description	User-tier. Validates the structured content, then atomically supersedes the confirmed active plan and inserts the new active row. apply_token is the idempotency key: replaying a token returns the already-applied plan (replayed=true) and changes nothing.
//	@Tags			master-plan
//	@Accept			json
//	@Produce		json
//	@Param			body	body	applyFromContentMasterPlanRequest	true	"Structured plan, apply token and replacement decision"
//	@Success		201		{object}	applyFromContentMasterPlanResponse
//	@Success		200		{object}	applyFromContentMasterPlanResponse	"Idempotent replay of an already-applied token"
//	@Failure		400		{object}	errorResponse
//	@Failure		401		{object}	errorResponse
//	@Failure		403		{object}	errorResponse
//	@Failure		409		{object}	errorResponse
//	@Failure		413		{object}	errorResponse
//	@Failure		422		{object}	errorResponse
//	@Failure		500		{object}	errorResponse
//	@Security		BearerAuth
//	@Router			/api/users/me/master-plan/apply [post]
func (m *masterPlanRoutes) applyFromContent(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	var request applyFromContentMasterPlanRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		if isBodyTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, errorResponse{Error: "master_plan_too_large"})
			return
		}
		m.log.Warn("apply master plan from content bind failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}
	if _, err := uuid.Parse(request.ApplyToken); err != nil {
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_apply_token"})
		return
	}
	// The confirm dialog replaces the whole active plan or nothing: an
	// expectation is required exactly when an active plan exists. nil means
	// "no active plan"; the store answers ErrMasterPlanExists when one does.
	exp, err := parseReplacementExpectation(request.ExpectedActivePlanID != nil, request.ExpectedActivePlanID, request.ExpectedActiveRevision)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_replacement"})
		return
	}
	var replacement *storage.MasterPlanReplacement
	if exp != nil {
		replacement = &storage.MasterPlanReplacement{PlanID: exp.PlanID, Revision: exp.Revision}
	}
	content, goalID, err := validateAppliedMasterPlan(request.Content)
	if err != nil {
		m.log.Warn("apply master plan from content invalid", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}
	if err := m.verifyCandidate(c.Request.Context(), uid, request.Content, request.ApplyToken); err != nil {
		if errors.Is(err, errInvalidCandidate) {
			c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_candidate"})
		} else {
			m.log.Error("candidate lookup failed", zapErr(err), zap.String("user_id", uid))
			c.JSON(http.StatusServiceUnavailable, errorResponse{Error: "candidate_unavailable"})
		}
		return
	}
	today := timefmt.ShanghaiToday().Format("2006-01-02")
	weeks, skipped, replayed, err := m.prepareInitialWeeks(c.Request.Context(), uid, request.Content, replacement, request.ApplyToken, today)
	if err != nil {
		m.log.Warn("initial weekly plan preparation failed", zapErr(err), zap.String("user_id", uid))
		if errors.Is(err, storage.ErrMasterPlanExists) {
			c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_exists"})
		} else if errors.Is(err, storage.ErrWeeklyPlanMasterPlanConflict) {
			c.JSON(http.StatusConflict, errorResponse{Error: "initial_week_conflict"})
		} else {
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		}
		return
	}
	created, replaced, err := m.store.ApplyStructuredMasterPlanWithWeeks(c.Request.Context(), uid, goalID, string(content), request.ApplyToken, replacement, weeks, today)
	if errors.Is(err, storage.ErrMasterPlanExists) {
		c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_exists"})
		return
	}
	if errors.Is(err, storage.ErrMasterPlanConflict) || errors.Is(err, storage.ErrWeeklyPlanExists) || errors.Is(err, storage.ErrWeeklyPlanConflict) || errors.Is(err, storage.ErrWeeklyPlanMasterPlanConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_changed"})
		return
	}
	if err != nil {
		m.log.Error("apply master plan from content failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	envelope, _, _, err := buildCurrentEnvelope(created, nil, timefmt.ShanghaiToday(), m.log)
	if err != nil {
		m.log.Error("applied master plan is invalid", zapErr(err), zap.String("plan_id", created.PlanID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	var replacedID *string
	if replaced != nil {
		replacedID = &replaced.PlanID
	}
	// A replayed token returns the already-applied row — the same envelope as a
	// fresh apply, so callers treat both alike (the store guarantees no second
	// plan is created).
	c.JSON(http.StatusCreated, applyFromContentMasterPlanResponse{
		InitialWeeks:   initialWeeksResult(weeks, skipped, replayed),
		Success:        true,
		Plan:           envelope,
		PlanID:         created.PlanID,
		ReplacedPlanID: replacedID,
	})
}

// update revises the athlete's active structured Master Plan in place: the plan
// keeps its plan_id and the revision is bumped by one. The caller must confirm
// the exact active plan id + revision it is editing, so a concurrent apply or
// update between fetch and PATCH surfaces as 409 instead of a lost update.
//
//	@Summary		Update the active structured Master Plan
//	@Description	Revises the active master plan in place (same plan_id, revision + 1). Only the admin JWT tier may call it. Requires expected_active_plan_id plus expected_active_revision of the plan being edited; a stale identity returns 409.
//	@Tags			master-plan
//	@Accept			json
//	@Produce		json
//	@Param			user_id	path		string					 true	"Target user UUID"
//	@Param			body		body		updateMasterPlanRequest true	"Replacement content and the confirmed active plan identity"
//	@Success		200			{object}	updateMasterPlanResponse
//	@Failure		400			{object}	errorResponse
//	@Failure		401			{object}	errorResponse
//	@Failure		403			{object}	errorResponse
//	@Failure		404			{object}	errorResponse
//	@Failure		409			{object}	errorResponse
//	@Failure		413			{object}	errorResponse
//	@Failure		422			{object}	errorResponse
//	@Failure		500			{object}	errorResponse
//	@Security		BearerAuth
//	@Router			/api/users/{user_id}/master-plan [patch]
func (m *masterPlanRoutes) update(c *gin.Context) {
	if callerFrom(c).Tier != TierAdmin {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	uid := c.Param("user_id")
	if _, err := uuid.Parse(uid); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_user"})
		return
	}

	var request updateMasterPlanRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		if isBodyTooLarge(err) {
			m.log.Warn("update master plan body too large", zapErr(err), zap.String("user_id", uid))
			c.JSON(http.StatusRequestEntityTooLarge, errorResponse{Error: "master_plan_too_large"})
			return
		}
		m.log.Warn("update master plan bind failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}
	// Candidate first-batch documents may only enter through the atomic POST
	// apply transaction, never through the in-place admin update endpoint.
	if _, hasWeeks := request.Content["weekly_docs"]; hasWeeks {
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "candidate_requires_apply"})
		return
	}
	if _, hasCandidate := request.Content["candidate_job_id"]; hasCandidate {
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "candidate_requires_apply"})
		return
	}
	exp, err := parseReplacementExpectation(true, request.ExpectedActivePlanID, request.ExpectedActiveRevision)
	if err != nil {
		m.log.Warn("update master plan invalid replacement expectation", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_replacement"})
		return
	}
	content, goalID, err := validateAppliedMasterPlan(request.Content)
	if err != nil {
		m.log.Warn("update master plan content invalid", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusUnprocessableEntity, errorResponse{Error: "invalid_content"})
		return
	}

	updated, err := m.store.UpdateActiveMasterPlan(c.Request.Context(), uid, goalID, string(content), &storage.MasterPlanReplacement{
		PlanID: exp.PlanID, Revision: exp.Revision,
	})
	if errors.Is(err, storage.ErrMasterPlanNotFound) {
		c.JSON(http.StatusNotFound, errorResponse{Error: "master_plan_not_found"})
		return
	}
	if errors.Is(err, storage.ErrMasterPlanConflict) {
		c.JSON(http.StatusConflict, errorResponse{Error: "master_plan_changed"})
		return
	}
	if err != nil {
		m.log.Error("update active master plan failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	// 同一 plan_id 的原地更新也走清理：keep=本计划 id（同链周行保留），但内容已
	// 变——当前/未来周的异链遗留行清掉、锚定旧内容的 pending 提案整体 supersede，
	// 已结束的历史周保持原样。
	if err := m.cleanupReplacedSeason(c.Request.Context(), uid, updated.PlanID); err != nil {
		m.log.Error("cleanup replaced season artifacts failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	envelope, _, _, err := buildCurrentEnvelope(updated, nil, timefmt.ShanghaiToday(), m.log)
	if err != nil {
		m.log.Error("updated master plan is invalid", zapErr(err), zap.String("plan_id", updated.PlanID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	c.JSON(http.StatusOK, updateMasterPlanResponse{Success: true, Plan: envelope})
}

var errInvalidCandidate = errors.New("invalid plan candidate")

// verifyCandidate binds full weekly documents to the completed, user-owned job
// result the caller reviewed. Legacy content without a first batch keeps the
// existing apply path. A changed, foreign or missing artifact fails closed; the
// rule itself lives in storage so the transaction re-check cannot drift.
func (m *masterPlanRoutes) verifyCandidate(ctx context.Context, uid string, content map[string]any, token string) error {
	id, err := storage.CandidateJobID(content, uid, token)
	if errors.Is(err, storage.ErrCandidateInvalid) {
		return errInvalidCandidate
	}
	if err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	if m.jobs == nil {
		return fmt.Errorf("candidate job reader is unavailable")
	}
	stored, err := m.jobs.Get(ctx, id)
	if job.IsNotFound(err) {
		return errInvalidCandidate
	}
	if err != nil {
		return err
	}
	if !storage.CandidateArtifactMatches(content, uid, stored) {
		return errInvalidCandidate
	}
	return nil
}

type initialWeekResult struct {
	Applied  []string `json:"applied"`
	Skipped  []string `json:"skipped"`
	Replayed bool     `json:"replayed"`
}

func initialWeeksResult(items []storage.WeeklyPlanBatchItem, skipped []string, replayed bool) initialWeekResult {
	applied := make([]string, 0, len(items))
	for _, item := range items {
		applied = append(applied, item.WeekStart)
	}
	if skipped == nil {
		skipped = []string{}
	}
	return initialWeekResult{Applied: applied, Skipped: skipped, Replayed: replayed}
}

// prepareInitialWeeks freezes earlier arrangements against the latest applied
// rows. Their identity/revision is checked again by the store transaction.
func (m *masterPlanRoutes) prepareInitialWeeks(ctx context.Context, uid string, content map[string]any, replacement *storage.MasterPlanReplacement, token, today string) ([]storage.WeeklyPlanBatchItem, []string, bool, error) {
	docs, _ := content["weekly_docs"].([]any)
	if token != "" {
		current, err := m.store.GetCurrentMasterPlan(ctx, uid)
		if err != nil {
			return nil, nil, false, err
		}
		if current != nil && current.ApplyToken != nil && *current.ApplyToken == token {
			return nil, nil, true, nil
		}
	}
	items := make([]storage.WeeklyPlanBatchItem, 0, len(docs))
	skipped := make([]string, 0)
	if len(docs) == 0 {
		return items, skipped, false, nil
	}
	rows, err := m.store.ListActiveWeeklyPlans(ctx, uid)
	if err != nil {
		return nil, nil, false, err
	}
	byStart := make(map[string]storage.WeeklyPlan, len(rows))
	for _, row := range rows {
		start := row.WeekStart
		if len(start) >= 10 {
			start = start[:10]
		}
		byStart[start] = row
	}
	for _, value := range docs {
		doc := value.(map[string]any) // already validated
		name := doc["week_name"].(string)
		start, end, _ := weekIdentity(name)
		if end.Format("2006-01-02") <= today {
			skipped = append(skipped, start)
			continue
		}
		active, exists := byStart[start]
		var expected *storage.WeeklyPlanReplacement
		if exists {
			if replacement == nil {
				// An owned week means an active season is in place; the caller
				// simply did not confirm replacing it.
				if active.MasterPlanID != nil {
					return nil, nil, false, storage.ErrMasterPlanExists
				}
				return nil, nil, false, storage.ErrWeeklyPlanMasterPlanConflict
			}
			if active.MasterPlanID == nil || *active.MasterPlanID != replacement.PlanID {
				return nil, nil, false, storage.ErrWeeklyPlanMasterPlanConflict
			}
			expected = &storage.WeeklyPlanReplacement{PlanID: active.PlanID, Revision: active.Revision}
		}
		toApply := doc
		cutoff := ""
		if start <= today {
			var old map[string]any
			if !exists {
				// With no old week there is nothing to publish for past days.
				// Empty nutrition entries preserve the weekly contract without
				// manufacturing historical recommendations from the candidate.
				nutrition := make([]any, 0, 7)
				for _, value := range doc["nutrition"].([]any) {
					day := value.(map[string]any)["date"].(string)
					if day <= today {
						nutrition = append(nutrition, map[string]any{"schema": "plan-nutrition/v1", "date": day, "kcal_target": nil, "carbs_g": nil, "protein_g": nil, "fat_g": nil, "water_ml": nil, "meals": []any{}, "notes_md": nil})
					}
				}
				old = map[string]any{"sessions": []any{}, "nutrition": nutrition}
			} else {
				if active.ContentVersion != storage.WeeklyPlanContentStructured {
					skipped = append(skipped, start)
					continue
				}
				if err := json.Unmarshal([]byte(active.Content), &old); err != nil {
					return nil, nil, false, fmt.Errorf("invalid active week %s: %w", start, err)
				}
			}
			merged, ok := mergeAdjustedWeeklyPlan(doc, old, today)
			if !ok {
				skipped = append(skipped, start)
				continue
			}
			toApply, cutoff = merged, today
		}
		encoded, err := validateAppliedWeeklyPlan(toApply, name)
		if err != nil {
			return nil, nil, false, err
		}
		items = append(items, storage.WeeklyPlanBatchItem{WeekStart: start, Content: string(encoded), Replacement: expected, ProtectThrough: cutoff})
	}
	return items, skipped, false, nil
}

// validateAppliedMasterPlan enforces the canonical content_version=2 contract
// at the API seam before anything is written: goal.goal_id must be a UUID and
// the content must satisfy the same structural rules the current-plan reader
// applies (validateStructuredPlanDoc), plus the deep checks that only write
// paths enforce (deepValidateStructuredContent — workout_structure schema and
// phase/milestone/week linkage; the read path stays lenient on legacy rows).
// A plan that would fail to serve is rejected with 422 instead of being
// committed and then erroring on read.
func validateAppliedMasterPlan(content map[string]any) ([]byte, string, error) {
	if raw, exists := content["weekly_docs"]; exists {
		docs, ok := raw.([]any)
		if !ok || len(docs) > 6 {
			return nil, "", errors.New("invalid initial weekly docs")
		}
		seen := map[string]bool{}
		seasonWeeks := map[string]int{}
		for _, week := range toMapSlice(content["weeks"]) {
			seasonWeeks[asString(week["week_start"])] = asInt(week["week_index"])
		}
		for _, rawDoc := range docs {
			doc, ok := rawDoc.(map[string]any)
			if !ok {
				return nil, "", errors.New("invalid initial weekly doc")
			}
			name, _ := doc["week_name"].(string)
			start, _, valid := weekIdentity(name)
			if !valid || seen[start] {
				return nil, "", errors.New("invalid or duplicate initial week")
			}
			seen[start] = true
			weekIndex, belongs := seasonWeeks[start]
			if !belongs || weekIndex < 1 || start < asString(content["start_date"]) || start > asString(content["end_date"]) {
				return nil, "", errors.New("initial week is outside the candidate season")
			}
			if _, present := doc["week_index"]; present && asInt(doc["week_index"]) != weekIndex {
				return nil, "", errors.New("initial week index does not match candidate season")
			}
			if _, err := validateAppliedWeeklyPlan(doc, name); err != nil {
				return nil, "", err
			}
		}
	}
	goal, ok := content["goal"].(map[string]any)
	if !ok {
		return nil, "", errors.New("goal is required")
	}
	goalID, ok := goal["goal_id"].(string)
	if !ok || strings.TrimSpace(goalID) == "" {
		return nil, "", errors.New("goal.goal_id is required")
	}
	if _, err := uuid.Parse(goalID); err != nil {
		return nil, "", errors.New("goal.goal_id must be a UUID")
	}

	jsonBytes, err := json.Marshal(content)
	if err != nil {
		return nil, "", fmt.Errorf("failed to marshal content: %w", err)
	}
	var parsed mpContent
	if err := json.Unmarshal(jsonBytes, &parsed); err != nil {
		return nil, "", errors.New("content is not valid structured master plan JSON")
	}
	if err := validateStructuredPlanDoc(content, parsed); err != nil {
		return nil, "", err
	}
	if raw, present := content["display_phases"]; present && parseDisplayPhases(raw, parsed.TotalWeeks) == nil {
		return nil, "", errors.New("display phases must cover all plan weeks in order and end with the taper phase")
	}
	if err := deepValidateStructuredContent(content); err != nil {
		return nil, "", err
	}
	return jsonBytes, goalID, nil
}

// deepValidateStructuredContent enforces the write-path-only checks (#589):
// key_sessions[].workout_structure must match the P1-generated lenient
// run-workout schema (LLM output — noise keys tolerated, note/hr_cap_bpm/schema
// discriminator optional), and the phase/milestone/week references must be
// internally consistent. Absent workout_structure stays tolerated here for
// legacy and hand-authored rows; only a present-but-malformed structure is
// rejected.
func deepValidateStructuredContent(doc map[string]any) error {
	phaseIDs := map[string]bool{}
	for _, raw := range toMapSlice(doc["phases"]) {
		if id := asString(raw["id"]); id != "" {
			phaseIDs[id] = true
		}
	}
	milestoneIDs := map[string]bool{}
	for _, raw := range toMapSlice(doc["milestones"]) {
		id := asString(raw["id"])
		if id == "" {
			continue
		}
		if !phaseIDs[asString(raw["phase_id"])] {
			return fmt.Errorf("milestone %q references unknown phase", id)
		}
		milestoneIDs[id] = true
	}
	for _, raw := range toMapSlice(doc["phases"]) {
		refs, _ := raw["milestone_ids"].([]any)
		for _, ref := range refs {
			id, _ := ref.(string)
			if !milestoneIDs[id] {
				return fmt.Errorf("phase %q references unknown milestone %q", asString(raw["id"]), id)
			}
		}
	}
	for _, week := range toMapSlice(doc["weeks"]) {
		if phaseID := asString(week["phase_id"]); phaseID != "" && !phaseIDs[phaseID] {
			return fmt.Errorf("week %d references unknown phase %q", asInt(week["week_index"]), phaseID)
		}
		for i, session := range toMapSlice(week["key_sessions"]) {
			raw, present := session["workout_structure"]
			if !present || raw == nil {
				continue // absent / null: tolerated (legacy rows, strength keys)
			}
			structure, ok := raw.(map[string]any)
			if !ok {
				return fmt.Errorf("key_sessions[%d].workout_structure: must be an object", i)
			}
			if err := runWorkoutLenientSchema.Validate(structure); err != nil {
				return fmt.Errorf("key_sessions[%d].workout_structure: %w", i, err)
			}
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// GET /api/users/me/master-plan/current
// ─────────────────────────────────────────────────────────────────────────────

// getCurrent returns the user's active season plan as a content-versioned
// envelope. Only canonical absence is a 404; every storage or validation failure
// is surfaced as 500.
//
//	@Summary		Get the current user's active season training plan
//	@Tags			master-plan
//	@Produce		json
//	@Success		200	{object}	currentSeasonPlanEnvelope
//	@Failure		401	{object}	errorResponse
//	@Failure		404	{object}	map[string]string
//	@Failure		500	{object}	errorResponse
//	@Security		BearerAuth
//	@Router			/api/users/me/master-plan/current [get]
func (m *masterPlanRoutes) getCurrent(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	m.getCurrentForUserID(c, uid)
}

// getCurrentForUser returns one user's current plan. User JWTs may read only
// their own subject; verified admin JWTs and the internal token may read any
// user. The target must be a UUID before the storage adapter is called.
//
//	@Summary		Get a user's active season training plan
//	@Tags			master-plan
//	@Produce		json
//	@Param			user_id	path		string	true	"User id (JWT sub)"
//	@Success		200			{object}	currentSeasonPlanEnvelope
//	@Failure		400			{object}	errorResponse
//	@Failure		401			{object}	errorResponse
//	@Failure		403			{object}	errorResponse
//	@Failure		404			{object}	map[string]string
//	@Failure		500			{object}	errorResponse
//	@Security		InternalToken
//	@Security		BearerAuth
//	@Router			/api/users/{user_id}/master-plan/current [get]
func (m *masterPlanRoutes) getCurrentForUser(c *gin.Context) {
	uid := c.Param("user_id")
	if _, err := uuid.Parse(uid); err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "user must be a UUID"})
		return
	}
	caller := callerFrom(c)
	if caller.Tier == TierUser && uid != caller.UserID {
		c.JSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		return
	}
	m.getCurrentForUserID(c, uid)
}

func (m *masterPlanRoutes) getCurrentForUserID(c *gin.Context, uid string) {
	row, err := m.store.GetCurrentMasterPlan(c.Request.Context(), uid)
	if err != nil {
		m.log.Error("get current master plan failed", zapErr(err))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	if row == nil {
		c.JSON(http.StatusNotFound, gin.H{"detail": "当前没有激活的赛季训练计划"})
		return
	}
	// #858 读合并：小程序读周行 = 快照周 ∪ 已落库 weekly 行（滚动批/调整提案的
	// 最新课表覆盖快照同周）。mergeWeeklyPlanWeeks 只做 JSON 字段透传。
	weeklyRows, err := m.store.ListActiveWeeklyPlans(c.Request.Context(), uid)
	if err != nil {
		m.log.Error("list weekly plans for read merge failed", zapErr(err), zap.String("user_id", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}

	envelope, windows, weekFinished, err := buildCurrentEnvelope(row, weeklyRows, timefmt.ShanghaiToday(), m.log)
	if err != nil {
		m.log.Error("current master plan is invalid", zapErr(err), zap.String("plan_id", row.PlanID))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	if len(windows) > 0 {
		run, rerr := m.store.RunningWeekSummaries(c.Request.Context(), uid, windows)
		dose, derr := m.store.TrainingDoseWeekSummaries(c.Request.Context(), uid, windows)
		if rerr != nil || derr != nil {
			m.log.Error("master plan weekly actuals failed", zapErr(cmpErr(rerr, derr)))
			c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
			return
		}
		if doc, ok := envelope.Plan.(map[string]any); ok {
			if weeks, ok := doc["weeks"].([]map[string]any); ok {
				overlayActuals(weeks, run, dose, weekFinished)
			}
		}
	}
	c.JSON(http.StatusOK, envelope)
}

// cleanupReplacedSeason is retained for the admin in-place update path.
// Season applies perform their cleanup in the storage transaction instead.
// The in-place update cleanup: current/future weekly rows of any other master plan are deleted
// (their weeks are meaningless after the switch and UNIQUE(user_id, week_start)
// would block the new plan from writing the same week), while finished weeks
// remain untouched as training history. Every pending plan_adjustment is
// superseded (the popup proposal anchors the replaced plan's weeks); accepted
// and dismissed proposals are history and stay.
//
// 取舍：清理在 apply 事务提交之后紧随执行（非同事务）——两者都幂等，apply 提交
// 与清理之间崩溃只会留下旧链行，下次 apply 重放同一清理即可；期间新计划
// 滚动批写同周会被 409 拒并按批重试，窗口极窄，可接受。
func (m *masterPlanRoutes) cleanupReplacedSeason(ctx context.Context, userID, keepPlanID string) error {
	weekly, err := m.store.DeleteStaleFutureWeeklyPlans(ctx, userID, keepPlanID, time.Now())
	if err != nil {
		return err
	}
	adjustments, err := m.store.SupersedePendingAdjustments(ctx, userID)
	if err != nil {
		return err
	}
	if weekly > 0 || adjustments > 0 {
		m.log.Info("cleaned replaced season artifacts",
			zap.String("user_id", userID), zap.Int64("weekly_rows", weekly), zap.Int64("pending_adjustments", adjustments))
	}
	return nil
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// ─────────────────────────────────────────────────────────────────────────────
// Unified envelope and structured response builder
// ─────────────────────────────────────────────────────────────────────────────

type currentSeasonPlanEnvelope struct {
	ContentVersion int8      `json:"content_version" enums:"1,2"`
	Status         string    `json:"status" enums:"active"`
	PlanID         string    `json:"plan_id"`
	GoalID         string    `json:"goal_id"`
	Revision       *int64    `json:"revision" extensions:"x-nullable"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	Plan           any       `json:"plan"`
}

func buildCurrentEnvelope(row *storage.MasterPlan, weeklyRows []storage.WeeklyPlan, today time.Time, log *zap.Logger) (currentSeasonPlanEnvelope, []storage.WeekWindow, map[int]bool, error) {
	if row == nil || strings.TrimSpace(row.Content) == "" {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("current plan content is empty")
	}
	if _, err := uuid.Parse(row.PlanID); err != nil {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("current plan_id is invalid")
	}
	if _, err := uuid.Parse(row.GoalID); err != nil {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("current goal_id is invalid")
	}
	if row.Status != storage.MasterPlanStatusActive || row.CreatedAt.IsZero() || row.UpdatedAt.IsZero() {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("current plan metadata is invalid")
	}
	envelope := currentSeasonPlanEnvelope{
		ContentVersion: row.ContentVersion,
		Status:         row.Status,
		PlanID:         row.PlanID,
		GoalID:         row.GoalID,
		Revision:       row.Revision,
		CreatedAt:      row.CreatedAt,
		UpdatedAt:      row.UpdatedAt,
	}
	if row.ContentVersion == storage.MasterPlanContentMarkdown {
		envelope.Plan = row.Content
		return envelope, nil, nil, nil
	}
	if row.ContentVersion != storage.MasterPlanContentStructured {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("unsupported content_version %d", row.ContentVersion)
	}
	if row.Revision == nil || *row.Revision < 1 {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("structured plan revision must be positive")
	}
	doc, windows, weekFinished, err := buildCurrentResponse(row, weeklyRows, today)
	if err != nil {
		return currentSeasonPlanEnvelope{}, nil, nil, err
	}
	goal, ok := doc["goal"].(map[string]any)
	if !ok || asString(goal["goal_id"]) == "" {
		return currentSeasonPlanEnvelope{}, nil, nil, fmt.Errorf("structured plan goal is required")
	}
	if embeddedGoal := asString(goal["goal_id"]); embeddedGoal != row.GoalID {
		log.Warn("master plan embedded goal_id drift", zap.String("plan_id", row.PlanID))
		goal["goal_id"] = row.GoalID
	}
	for _, key := range []string{"plan_id", "user_id", "status", "version", "revision", "created_at", "updated_at"} {
		delete(doc, key)
	}
	envelope.Plan = doc
	return envelope, windows, weekFinished, nil
}

type mpPhase struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	StartDate   string `json:"start_date"`
	EndDate     string `json:"end_date"`
	IsCompleted bool   `json:"is_completed"`
}

type mpMilestone struct {
	ID              string  `json:"id"`
	Date            string  `json:"date"`
	Target          string  `json:"target"`
	CompletedActual *string `json:"completed_actual"`
}

// mpContent captures the subset of the stored MasterPlan JSON needed to compute
// the derived position fields and the expanded week rows.
type mpContent struct {
	StartDate  string        `json:"start_date"`
	EndDate    string        `json:"end_date"`
	TotalWeeks int           `json:"total_weeks"`
	Phases     []mpPhase     `json:"phases"`
	Milestones []mpMilestone `json:"milestones"`
}

// buildCurrentResponse reshapes the stored MasterPlan JSON into the #6 response:
// the plan body passes through verbatim, `weekly_key_sessions` is dropped, `weeks`
// is replaced with the expanded rows (with no-data actuals), and three
// date-derived fields are added. It also returns the per-week activity windows to
// aggregate actuals over, and which of those weeks are already finished (so a
// still-open current week is never reported as a "complete" dose).
//
// #858 read merge: weeklyRows (the athlete's materialized weekly-plan rows, may
// be nil on non-read paths) overlay the snapshot weeks of the same week_start
// and extend the list beyond the snapshot — see mergeWeeklyPlanWeeks.
func buildCurrentResponse(plan *storage.MasterPlan, weeklyRows []storage.WeeklyPlan, today time.Time) (map[string]any, []storage.WeekWindow, map[int]bool, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(plan.Content), &doc); err != nil {
		return nil, nil, nil, err
	}
	var parsed mpContent
	if err := json.Unmarshal([]byte(plan.Content), &parsed); err != nil {
		return nil, nil, nil, err
	}
	if err := validateStructuredPlanDoc(doc, parsed); err != nil {
		return nil, nil, nil, err
	}

	rawWeeks := toMapSlice(doc["weeks"])
	if len(rawWeeks) == 0 {
		rawWeeks = toMapSlice(doc["weekly_key_sessions"])
	}
	if _, candidate := doc["weekly_docs"]; candidate {
		// Current and past candidate sessions are projections. A skipped week
		// may still belong to the old plan (or have no row), so only an actual
		// weekly row may supply those summaries.
		currentWeek := timefmt.ShanghaiWeekStart(today).Format("2006-01-02")
		for _, week := range rawWeeks {
			if start := asString(week["week_start"]); start != "" && start <= currentWeek {
				week["key_sessions"] = []any{}
			}
		}
	}
	rawWeeks = mergeWeeklyPlanWeeks(parsed, rawWeeks, weeklyRows)

	weeks, windows, weekFinished := buildWeekRows(parsed, rawWeeks, today)
	applyDisplayPhases(doc, parsed, weeks)
	doc["current_phase_id"] = currentPhaseID(parsed.Phases, today)
	doc["current_week_number"] = currentWeekNumber(parsed, rawWeeks, today)
	doc["next_milestone"] = nextMilestone(parsed.Milestones, today)
	doc["weeks"] = weeks
	delete(doc, "weekly_key_sessions")
	// Candidate documents may include past or otherwise skipped weeks; current
	// reads expose applied weekly rows rather than the unapplied candidate.
	delete(doc, "weekly_docs")
	delete(doc, "candidate_job_id")
	delete(doc, "candidate_user_id")
	return doc, windows, weekFinished, nil
}

// weeklyDocWeek captures the merge-relevant fields of a weekly-plan/v1 doc
// stored in a weekly_plan row. A nil pointer means "absent — keep the snapshot
// value". Go performs NO training-science derivation here: key_sessions and the
// km targets were pre-computed by the TS rolling layer and are passed through.
type weeklyDocWeek struct {
	weekIndex   int
	phaseName   string
	kmLow       *float64
	kmHigh      *float64
	keySessions []any
	isRecovery  *bool
}

func parseWeeklyDocWeek(content string) *weeklyDocWeek {
	var doc map[string]any
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		return nil
	}
	week := &weeklyDocWeek{}
	if index, ok := asFloat(doc["week_index"]); ok && index > 0 {
		week.weekIndex = int(index)
	}
	week.phaseName = asString(doc["phase_name"])
	if low, ok := asFloat(doc["target_weekly_km_low"]); ok {
		week.kmLow = &low
	}
	if high, ok := asFloat(doc["target_weekly_km_high"]); ok {
		week.kmHigh = &high
	}
	if sessions, ok := doc["key_sessions"].([]any); ok {
		week.keySessions = sessions
	}
	if recovery, ok := doc["is_recovery_week"].(bool); ok {
		week.isRecovery = &recovery
	}
	return week
}

// derivedWeekIndex computes the plan-relative 1-based week number of weekStart
// against the plan's start_date; 0 when weekStart predates the plan.
func derivedWeekIndex(planStart, weekStart string) int {
	start, okStart := parseDate(planStart)
	week, okWeek := parseDate(weekStart)
	if !okStart || !okWeek || week.Before(start) {
		return 0
	}
	return int(week.Sub(start).Hours()/24)/7 + 1
}

// mergeWeeklyPlanWeeks overlays the athlete's weekly-plan rows onto the
// snapshot weeks (#858 read merge, pure function):
//   - a weekly row whose week_start matches a snapshot week overrides the
//     merge-relevant fields; absent fields fall back to the snapshot values;
//   - a weekly row beyond the snapshot appends a new week row (sorted by
//     week_index);
//   - a weekly doc missing week_index derives it from week_start relative to
//     the plan's start_date;
//   - unreadable rows (bad JSON / unparseable identity) are skipped — the read
//     degrades to the snapshot instead of failing.
func mergeWeeklyPlanWeeks(c mpContent, rawWeeks []map[string]any, rows []storage.WeeklyPlan) []map[string]any {
	if len(rows) == 0 {
		return rawWeeks
	}
	byWeekStart := make(map[string]map[string]any, len(rawWeeks))
	for _, week := range rawWeeks {
		if start := asString(week["week_start"]); start != "" {
			byWeekStart[start] = week
		}
	}
	merged := rawWeeks
	appended := make([]map[string]any, 0)
	for _, row := range rows {
		if row.ContentVersion != storage.WeeklyPlanContentStructured || row.Content == "" {
			continue
		}
		weekStart, err := parseStoredWeekStart(row.WeekStart)
		if err != nil {
			continue
		}
		start := weekStart.Format("2006-01-02")
		doc := parseWeeklyDocWeek(row.Content)
		if doc == nil {
			continue
		}
		// 周行身份一致性：week_start 必须落在计划起点之后（不是本计划的周就不进
		// 合并）；week_index 缺失时按 week_start 相对 start_date 推算。
		if derivedWeekIndex(c.StartDate, start) == 0 {
			continue
		}
		index := doc.weekIndex
		if index == 0 {
			index = derivedWeekIndex(c.StartDate, start)
		}
		if snapshot, ok := byWeekStart[start]; ok {
			// Overlay: absent weekly fields keep the snapshot value.
			snapshot["week_index"] = index
			if doc.phaseName != "" {
				snapshot["phase_name"] = doc.phaseName
			}
			if doc.kmLow != nil {
				snapshot["target_weekly_km_low"] = *doc.kmLow
			}
			if doc.kmHigh != nil {
				snapshot["target_weekly_km_high"] = *doc.kmHigh
			}
			if doc.keySessions != nil {
				snapshot["key_sessions"] = doc.keySessions
			}
			if doc.isRecovery != nil {
				snapshot["is_recovery_week"] = *doc.isRecovery
			}
			continue
		}
		// Append beyond the snapshot. phase_id resolves by date containment
		// (mechanical lookup, not training science); absent fields stay nil.
		week := map[string]any{
			"week_index":       index,
			"week_start":       start,
			"key_sessions":     []any{},
			"is_recovery_week": false,
		}
		if end, ok := parseDate(start); ok {
			if phase := phaseForWeek(c.Phases, end, end.AddDate(0, 0, 6)); phase != nil {
				week["phase_id"] = phase.ID
				week["phase_name"] = phase.Name
			}
		}
		if doc.phaseName != "" {
			week["phase_name"] = doc.phaseName
		}
		if doc.kmLow != nil {
			week["target_weekly_km_low"] = *doc.kmLow
		}
		if doc.kmHigh != nil {
			week["target_weekly_km_high"] = *doc.kmHigh
		}
		if doc.keySessions != nil {
			week["key_sessions"] = doc.keySessions
		}
		if doc.isRecovery != nil {
			week["is_recovery_week"] = *doc.isRecovery
		}
		appended = append(appended, week)
	}
	if len(appended) > 0 {
		sort.SliceStable(appended, func(i, j int) bool {
			return asInt(appended[i]["week_index"]) < asInt(appended[j]["week_index"])
		})
		merged = append(append([]map[string]any{}, rawWeeks...), appended...)
	}
	return merged
}

func validateStructuredPlanDoc(doc map[string]any, parsed mpContent) error {
	goal, ok := doc["goal"].(map[string]any)
	if !ok || strings.TrimSpace(asString(goal["goal_id"])) == "" || goal["target_time"] == nil {
		return fmt.Errorf("structured plan goal is invalid")
	}
	if parsed.StartDate == "" || parsed.EndDate == "" || parsed.TotalWeeks < 1 {
		return fmt.Errorf("structured plan dates and total_weeks are required")
	}
	start, ok := parseExactDate(parsed.StartDate)
	if !ok {
		return fmt.Errorf("structured plan start_date is invalid")
	}
	end, ok := parseExactDate(parsed.EndDate)
	if !ok || end.Before(start) {
		return fmt.Errorf("structured plan end_date is invalid")
	}

	phases, ok := doc["phases"].([]any)
	if !ok {
		return fmt.Errorf("structured plan phases are required")
	}
	for _, raw := range phases {
		phase, ok := raw.(map[string]any)
		if !ok || !validPhase(phase) {
			return fmt.Errorf("structured plan phase is invalid")
		}
	}
	milestones, ok := doc["milestones"].([]any)
	if !ok {
		return fmt.Errorf("structured plan milestones are required")
	}
	for _, raw := range milestones {
		milestone, ok := raw.(map[string]any)
		if !ok || !validMilestone(milestone) {
			return fmt.Errorf("structured plan milestone is invalid")
		}
	}
	weeksValue, hasWeeks := doc["weeks"]
	if !hasWeeks {
		weeksValue = doc["weekly_key_sessions"]
	}
	weeks, ok := weeksValue.([]any)
	if !ok {
		return fmt.Errorf("structured plan weeks are required")
	}
	for _, raw := range weeks {
		week, ok := raw.(map[string]any)
		if !ok || !validWeek(week) {
			return fmt.Errorf("structured plan week is invalid")
		}
	}
	principles, ok := doc["training_principles"].([]any)
	if !ok || !allStrings(principles) || strings.TrimSpace(asString(doc["generated_by"])) == "" {
		return fmt.Errorf("structured plan principles or generator are invalid")
	}
	return nil
}

func validPhase(phase map[string]any) bool {
	start, okStart := parseExactDate(asString(phase["start_date"]))
	end, okEnd := parseExactDate(asString(phase["end_date"]))
	return strings.TrimSpace(asString(phase["id"])) != "" && strings.TrimSpace(asString(phase["name"])) != "" &&
		okStart && okEnd && !end.Before(start) && isNumber(phase["weekly_distance_km_low"]) &&
		isNumber(phase["weekly_distance_km_high"]) && isStringArray(phase["key_session_types"]) && isStringArray(phase["milestone_ids"])
}

func validMilestone(milestone map[string]any) bool {
	_, okDate := parseExactDate(asString(milestone["date"]))
	return strings.TrimSpace(asString(milestone["id"])) != "" && strings.TrimSpace(asString(milestone["type"])) != "" &&
		strings.TrimSpace(asString(milestone["phase_id"])) != "" && milestone["target"] != nil && okDate
}

func validWeek(week map[string]any) bool {
	_, okDate := parseExactDate(asString(week["week_start"]))
	keySessions, ok := week["key_sessions"].([]any)
	if !ok || !allMaps(keySessions) {
		return false
	}
	return asInt(week["week_index"]) > 0 && okDate && strings.TrimSpace(asString(week["phase_id"])) != "" &&
		isNullableNumber(week["target_weekly_km_low"]) && isNullableNumber(week["target_weekly_km_high"])
}

func parseExactDate(value string) (time.Time, bool) {
	if len(value) != len("2006-01-02") {
		return time.Time{}, false
	}
	return parseDate(value)
}

func allStrings(values []any) bool {
	for _, value := range values {
		if _, ok := value.(string); !ok {
			return false
		}
	}
	return true
}

func allMaps(values []any) bool {
	for _, value := range values {
		if _, ok := value.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func isStringArray(value any) bool {
	values, ok := value.([]any)
	return ok && allStrings(values)
}

func isNumber(value any) bool {
	_, ok := asFloat(value)
	return ok
}

func isNullableNumber(value any) bool {
	return value == nil || isNumber(value)
}

// currentPhaseID returns the id of the phase whose [start,end] contains today,
// or nil. Mirrors the Python "first phase containing today" rule.
func currentPhaseID(phases []mpPhase, today time.Time) any {
	for _, p := range phases {
		s, ok1 := parseDate(p.StartDate)
		e, ok2 := parseDate(p.EndDate)
		if ok1 && ok2 && !today.Before(s) && !today.After(e) {
			return p.ID
		}
	}
	return nil
}

// currentWeekNumber returns the 1-based week index containing today (by explicit
// week_start windows first, then by plan-start arithmetic), or nil outside range.
func currentWeekNumber(c mpContent, rawWeeks []map[string]any, today time.Time) any {
	for _, w := range rawWeeks {
		ws, ok := parseDate(asString(w["week_start"]))
		if !ok {
			continue
		}
		if !today.Before(ws) && !today.After(ws.AddDate(0, 0, 6)) {
			return asInt(w["week_index"])
		}
	}
	ps, ok1 := parseDate(c.StartDate)
	pe, ok2 := parseDate(c.EndDate)
	if !ok1 || !ok2 || today.Before(ps) || today.After(pe) {
		return nil
	}
	return int(today.Sub(ps).Hours()/24)/7 + 1
}

// nextMilestone returns the earliest not-yet-completed milestone with a
// days_until countdown, or nil.
func nextMilestone(ms []mpMilestone, today time.Time) any {
	incomplete := make([]mpMilestone, 0, len(ms))
	for _, m := range ms {
		if m.CompletedActual == nil {
			incomplete = append(incomplete, m)
		}
	}
	if len(incomplete) == 0 {
		return nil
	}
	sort.SliceStable(incomplete, func(i, j int) bool { return incomplete[i].Date < incomplete[j].Date })
	m := incomplete[0]
	md, ok := parseDate(m.Date)
	if !ok {
		return nil
	}
	return map[string]any{
		"id":         m.ID,
		"date":       m.Date,
		"target":     m.Target,
		"days_until": int(md.Sub(today).Hours() / 24),
	}
}

// buildWeekRows expands the plan's weeks (explicit weeks + synthetic started
// lead-in weeks) and augments each with planned/derived fields plus no-data
// actual_* placeholders. It also returns the activity windows to aggregate over
// (one per started week, end clamped to today) and which weeks are already
// finished. The caller overlays the fetched actuals via overlayActuals.
func buildWeekRows(c mpContent, rawWeeks []map[string]any, today time.Time) ([]map[string]any, []storage.WeekWindow, map[int]bool) {
	explicit := map[int]map[string]any{}
	maxIdx := 0
	for _, w := range rawWeeks {
		wi := asInt(w["week_index"])
		if wi > 0 {
			explicit[wi] = w
			if wi > maxIdx {
				maxIdx = wi
			}
		}
	}

	totalWeeks := c.TotalWeeks
	if maxIdx > totalWeeks {
		totalWeeks = maxIdx
	}
	planStart, okStart := parseDate(c.StartDate)

	var rows []map[string]any
	if !okStart || totalWeeks <= 0 {
		idxs := make([]int, 0, len(explicit))
		for i := range explicit {
			idxs = append(idxs, i)
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			rows = append(rows, explicit[i])
		}
	} else {
		for wi := 1; wi <= totalWeeks; wi++ {
			if w, ok := explicit[wi]; ok {
				rows = append(rows, w)
				continue
			}
			start := planStart.AddDate(0, 0, (wi-1)*7)
			end := start.AddDate(0, 0, 6)
			ph := phaseForWeek(c.Phases, start, end)
			if ph == nil {
				continue
			}
			if !(ph.IsCompleted || !start.After(today)) {
				continue
			}
			rows = append(rows, map[string]any{
				"week_index":            wi,
				"week_start":            start.Format("2006-01-02"),
				"phase_id":              ph.ID,
				"target_weekly_km_low":  nil,
				"target_weekly_km_high": nil,
				"key_sessions":          []any{},
				"is_recovery_week":      false,
				"is_taper_week":         false,
			})
		}
	}

	var windows []storage.WeekWindow
	weekFinished := map[int]bool{}
	for _, row := range rows {
		idx := asInt(row["week_index"])
		start, ok := parseDate(asString(row["week_start"]))
		var end time.Time
		hasEnd := false
		if ok {
			end = start.AddDate(0, 0, 6)
			hasEnd = true
			row["week_end"] = end.Format("2006-01-02")
			row["is_completed"] = end.Before(today)
		} else {
			row["week_end"] = nil
			row["is_completed"] = false
		}
		row["planned_distance_km"] = plannedWeeklyKm(row)
		row["actual_avg_pace_s_km"] = nil
		row["actual_avg_pace_fmt"] = ""
		row["actual_avg_hr"] = nil
		row["actual_run_count"] = 0
		row["actual_duration_s"] = 0
		row["actual_training_dose"] = nil
		row["actual_training_dose_coverage"] = 0.0
		row["actual_training_dose_status"] = "unknown"

		hasStarted := ok && !start.After(today)
		if hasStarted {
			row["actual_distance_km"] = 0.0
			if idx > 0 && hasEnd {
				actualEnd := end
				if today.Before(end) {
					actualEnd = today
				}
				windows = append(windows, storage.WeekWindow{
					Index: idx,
					From:  start.Format("2006-01-02"),
					To:    actualEnd.Format("2006-01-02"),
				})
				weekFinished[idx] = end.Before(today)
			}
		}
	}
	return rows, windows, weekFinished
}

// overlayActuals writes the fetched running + dose summaries onto the expanded
// week rows. A dose "complete" for a week that has not yet finished is downgraded
// to "partial" (its load can still change until the day closes).
func overlayActuals(rows []map[string]any, run map[int]storage.RunningWeekSummary, dose map[int]storage.TrainingDoseWeekSummary, weekFinished map[int]bool) {
	for _, row := range rows {
		idx := asInt(row["week_index"])
		if d, ok := dose[idx]; ok {
			status := d.Status
			if status == "complete" && !weekFinished[idx] {
				status = "partial"
			}
			row["actual_training_dose"] = d.Dose
			row["actual_training_dose_coverage"] = d.Coverage
			row["actual_training_dose_status"] = status
		}
		if r, ok := run[idx]; ok {
			row["actual_distance_km"] = r.DistanceKm
			row["actual_avg_pace_s_km"] = r.AvgPaceSKm
			row["actual_avg_pace_fmt"] = formatPace(r.AvgPaceSKm)
			row["actual_avg_hr"] = r.AvgHR
			row["actual_run_count"] = r.RunCount
			row["actual_duration_s"] = r.TotalDurationS
		}
	}
}

// formatPace renders seconds-per-km as "M:SS"; "" when absent or non-positive.
func formatPace(sec *int) string {
	if sec == nil || *sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%02d", *sec/60, *sec%60)
}

func phaseForWeek(phases []mpPhase, weekStart, weekEnd time.Time) *mpPhase {
	for i := range phases {
		ps, ok1 := parseDate(phases[i].StartDate)
		pe, ok2 := parseDate(phases[i].EndDate)
		if !ok1 || !ok2 {
			continue
		}
		if !ps.After(weekEnd) && !pe.Before(weekStart) {
			return &phases[i]
		}
	}
	return nil
}

// plannedWeeklyKm mirrors the Python rule: prefer the high bound (unless nil/0),
// else the low bound, rounded to 1dp; nil when neither is present.
func plannedWeeklyKm(row map[string]any) any {
	high, hasHigh := asFloat(row["target_weekly_km_high"])
	low, hasLow := asFloat(row["target_weekly_km_low"])
	var v float64
	switch {
	case hasHigh && high != 0:
		v = high
	case hasLow:
		v = low
	default:
		return nil
	}
	return math.Round(v*10) / 10
}

// ── tiny JSON-any coercion helpers ───────────────────────────────────────────

func parseDate(s string) (time.Time, bool) {
	if len(s) < 10 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func toMapSlice(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	}
	return 0, false
}

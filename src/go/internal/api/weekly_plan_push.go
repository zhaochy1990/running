// weekly_plan_push.go adds the watch-workout push endpoint to the weekly-plan
// surface. Go port of Python routes/plan.py::push_planned_session:
//
//	POST /api/:user/plan/sessions/:date/:sessionIndex/push?target_date=...
//
// The handler reads the canonical structured plan, finds the planned session,
// validates kind/spec/capability + optional ±7-day move, best-effort clears
// prior [STRIDE] watch entries, pushes the normalized workout to the user's
// bound watch provider, and atomically records a scheduled_workout row
// (superseding the prior one).
package api

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
)

// How far a user can move a planned session when pushing to the watch (mirrors
// Python _PUSH_DATE_WINDOW_DAYS). Symmetric around the planned date.
const pushDateWindowDays = 7

// WorkoutPusher pushes normalized workouts to the user's bound watch provider.
// It is the api-package seam for the cmd-layer adapter that resolves the
// provider binding (registry) and constructs the concrete adapter — the api
// package stays free of provider/registry imports (ADR 0013/0018).
type WorkoutPusher interface {
	ClearCustomWorkout(ctx context.Context, user string, prior *storage.ScheduledWorkout) (bool, error)
	// Info returns the user's bound provider static info (name + capabilities).
	Info(ctx context.Context, user string) (provider.ProviderInfo, error)
	// PushRunWorkout pushes a normalized run workout, returning the watch-side id.
	PushRunWorkout(ctx context.Context, user string, w provider.RunWorkout) (string, error)
	// PushStrengthWorkout pushes a normalized strength workout.
	PushStrengthWorkout(ctx context.Context, user string, w provider.StrengthWorkout) (string, error)
	WorkoutTargetAvailable(ctx context.Context, user, date, name string, targetOnly bool) (bool, error)
}

// ScheduledWorkoutStore reads/writes scheduled_workout execution rows. Satisfied
// by *storage.Store.
type ScheduledWorkoutStore interface {
	ConfirmScheduledWorkoutRemoval(ctx context.Context, userID, workoutID string, id int64) (bool, error)
	GetLatestScheduledWorkoutForPlanSession(ctx context.Context, userID, weekFolder, plannedDate string, sessionIndex int) (*storage.ScheduledWorkout, error)
	GetLatestScheduledWorkoutForWorkout(ctx context.Context, userID, workoutID string) (*storage.ScheduledWorkout, error)
	RecordPushedScheduledWorkout(ctx context.Context, userID string, in storage.RecordPushedWorkoutInput) (int64, error)
}

// pushPlannedSession godoc
//
//	@Summary		Push a planned run/strength session to the user's watch
//	@Description	Finds the planned session in the active structured weekly plan, translates its spec to the bound watch provider, clears prior [STRIDE] watch entries (best-effort), pushes, and records a scheduled_workout row. target_date optionally moves the session within ±7 days of the planned date.
//	@Tags			weekly-plan
//	@Accept			json
//	@Produce		json
//	@Param			user			path		string	true	"User id (JWT sub)"
//	@Param			date			path		string	true	"Planned session date (ISO YYYY-MM-DD)"
//	@Param			sessionIndex	path		int		true	"Session index within the day (0-based)"
//	@Param			target_date		query		string	false	"Optional ISO YYYY-MM-DD date to actually push to (within ±7 days of the planned date)"
//	@Success		200				{object}	pushPlannedSessionResponse
//	@Failure		400				{object}	object	"Unsupported kind / missing spec / bad target_date / provider lacks capability"
//	@Failure		401				{object}	errorResponse
//	@Failure		403				{object}	errorResponse
//	@Failure		404				{object}	errorResponse	"No planned session found"
//	@Failure		409				{object}	object	"Structured plan not fresh"
//	@Failure		502				{object}	object	"Upstream watch service rejected the push"
//	@Security		InternalToken
//	@Security		BearerAuth
//	@Router			/api/{user}/plan/sessions/{date}/{sessionIndex}/push [post]
func (w *weeklyPlanRoutes) pushPlannedSession(c *gin.Context) {
	user := c.Param("user")
	if !authorizeUser(c, user) {
		return
	}
	date := c.Param("date")
	sessionIndex, err := strconv.Atoi(c.Param("sessionIndex"))
	if err != nil || sessionIndex < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid session_index"})
		return
	}
	targetDate := c.Query("target_date")
	ctx := c.Request.Context()

	// Canonical plan lookup: the session lives in the active weekly plan whose
	// Shanghai week (Monday-start) contains the planned date.
	weekStart, err := weekStartForDate(date)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "date must be ISO YYYY-MM-DD"})
		return
	}
	plan, err := w.store.GetActiveWeeklyPlan(ctx, user, weekStart)
	if err != nil {
		w.log.Error("get active weekly plan failed", zapErr(err), zap.String("user", user))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	if plan == nil {
		w.log.Warn("push: no active weekly plan for date",
			zap.String("user", user),
			zap.String("date", date),
			zap.String("week_start", weekStart),
			zap.Int("session_index", sessionIndex))
		c.JSON(http.StatusNotFound, gin.H{"detail": "Planned session not found"})
		return
	}
	if plan.ContentVersion != storage.WeeklyPlanContentStructured {
		c.JSON(http.StatusConflict, gin.H{
			"detail": map[string]any{
				"error":             "structured plan not fresh, click 重新解析 first",
				"structured_status": nil,
			},
		})
		return
	}

	kind, specJSON, ok, err := findPlanSession(plan.Content, date, sessionIndex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "Stored spec is not a valid normalized workout: " + err.Error()})
		return
	}
	if !ok {
		// Diagnostic: count sessions + list (date, session_index, kind) tuples so
		// we can tell at a glance whether the mismatch is a wrong date, wrong
		// index, malformed rows silently skipped by findPlanSession, etc.
		summary := sessionIndexDebugSummary(plan.Content, date, sessionIndex)
		w.log.Warn("push: session not found in plan",
			zap.String("user", user),
			zap.String("date", date),
			zap.String("week_start", weekStart),
			zap.Int("session_index", sessionIndex),
			zap.String("plan_id", plan.PlanID),
			zap.Int8("content_version", plan.ContentVersion),
			zap.String("sessions_summary", summary))
		c.JSON(http.StatusNotFound, gin.H{"detail": "Planned session not found"})
		return
	}
	if kind != "run" && kind != "strength" {
		c.JSON(http.StatusBadRequest, gin.H{"detail": fmt.Sprintf("Push only supports kind=run or kind=strength; got %q", kind)})
		return
	}
	if specJSON == "" {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "Planned session has no spec (aspirational); cannot push"})
		return
	}

	// Provider capability gate.
	info, err := w.pusher.Info(ctx, user)
	if err != nil {
		w.log.Error("resolve watch provider failed", zapErr(err), zap.String("user", user))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	requiredCap := provider.CapPushRunWorkout
	workoutLabel := "run workouts"
	if kind == "strength" {
		requiredCap = provider.CapPushStrengthWorkout
		workoutLabel = "strength workouts"
	}
	if !info.Capabilities.Has(requiredCap) {
		c.JSON(http.StatusBadRequest, gin.H{
			"detail": fmt.Sprintf("Provider %q does not support pushing %s", info.Name, workoutLabel),
		})
		return
	}

	// Build the normalized workout from the stored spec, resolving push_date
	// (optional target_date within ±7 days keeps the watch date consistent with
	// the spec's internal date field).
	workout, err := buildPushableWorkout(kind, specJSON, date, targetDate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}

	// Prior execution state for this canonical session.
	prior, err := w.swstore.GetLatestScheduledWorkoutForPlanSession(ctx, user, weekStart, date, sessionIndex)
	if err != nil {
		w.log.Error("get latest scheduled workout failed", zapErr(err), zap.String("user", user))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	priorID, problem := prepareWatchPush(ctx, w.pusher, w.swstore, user, "", info, workout, prior)
	if problem != nil {
		c.JSON(problem.status, problem.response())
		return
	}

	// Push to the watch.
	var providerWorkoutID string
	if kind == "run" {
		providerWorkoutID, err = w.pusher.PushRunWorkout(ctx, user, *workout.Run)
	} else {
		providerWorkoutID, err = w.pusher.PushStrengthWorkout(ctx, user, *workout.Strength)
	}
	if err != nil {
		w.log.Error("push workout failed",
			zapErr(err), zap.String("user", user), zap.String("provider", info.Name), zap.String("kind", kind))
		c.JSON(http.StatusBadGateway, gin.H{"detail": "Could not push workout to watch service"})
		return
	}

	newID, err := w.swstore.RecordPushedScheduledWorkout(ctx, user, storage.RecordPushedWorkoutInput{
		WeekFolder:        weekStart,
		PlannedDate:       date,
		SessionIndex:      sessionIndex,
		PushDate:          workout.Date,
		Kind:              kind,
		Name:              workout.Name,
		SpecJSON:          workout.SpecJSON,
		Provider:          info.Name,
		ProviderWorkoutID: providerWorkoutID,
		PriorID:           priorID,
	})
	if err != nil {
		w.log.Error("record pushed scheduled workout failed", zapErr(err), zap.String("user", user))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}

	c.JSON(http.StatusOK, pushPlannedSessionResponse{
		OK:                 true,
		PlannedSessionID:   sessionAPIID(weekStart, date, sessionIndex),
		ScheduledWorkoutID: newID,
		Provider:           info.Name,
		ProviderWorkoutID:  providerWorkoutID,
		PushDate:           workout.Date,
	})
}

// pushPlannedSessionResponse mirrors the Python route's success shape (the
// frontend PushPlannedSessionResponse).
type pushPlannedSessionResponse struct {
	OK                 bool   `json:"ok"`
	PlannedSessionID   int64  `json:"planned_session_id"`
	ScheduledWorkoutID int64  `json:"scheduled_workout_id"`
	Provider           string `json:"provider"`
	ProviderWorkoutID  string `json:"provider_workout_id"`
	PushDate           string `json:"push_date"`
}

// pushableWorkout is a parsed + date-resolved normalized workout ready to push.
type pushableWorkout struct {
	Kind     string
	Name     string
	Date     string // final push date (target_date or planned date)
	SpecJSON string // stored spec JSON, re-serialized when the date moved
	Run      *provider.RunWorkout
	Strength *provider.StrengthWorkout
}

// buildPushableWorkout parses the stored spec (run-workout/v1 or
// strength-workout/v1), validates it, and resolves the push date. When
// target_date is given it must be within ±pushDateWindowDays of the planned
// date. The workout's internal date is re-stamped whenever it differs from the
// resolved push date — that covers both a target_date move and the move
// endpoint's re-publish (devops#740), where the row date is already the new
// date but the spec still embeds the old one; the provider consumes the
// embedded date, so a stale one lands the watch entry on the old day.
func buildPushableWorkout(kind, specJSON, plannedDate, targetDate string) (*pushableWorkout, error) {
	pushDate, err := resolvePushDate(plannedDate, targetDate)
	if err != nil {
		return nil, err
	}
	out := &pushableWorkout{Kind: kind, Date: pushDate}
	if kind == "run" {
		run, err := provider.RunWorkoutFromJSON([]byte(specJSON))
		if err != nil {
			return nil, fmt.Errorf("stored spec is not a valid normalized run workout: %w", err)
		}
		if run.Date != pushDate {
			run.Date = pushDate
			re, err := json.Marshal(run)
			if err != nil {
				return nil, fmt.Errorf("re-serialize run workout: %w", err)
			}
			specJSON = string(re)
		}
		out.Name, out.Run, out.SpecJSON = run.Name, run, specJSON
		return out, nil
	}
	str, err := provider.StrengthWorkoutFromJSON([]byte(specJSON))
	if err != nil {
		return nil, fmt.Errorf("stored spec is not a valid normalized strength workout: %w", err)
	}
	if str.Date != pushDate {
		str.Date = pushDate
		re, err := json.Marshal(str)
		if err != nil {
			return nil, fmt.Errorf("re-serialize strength workout: %w", err)
		}
		specJSON = string(re)
	}
	out.Name, out.Strength, out.SpecJSON = str.Name, str, specJSON
	return out, nil
}

// resolvePushDate validates an optional target_date (ISO) within ±7 days of the
// planned date and returns the effective push date.
func resolvePushDate(plannedDate, targetDate string) (string, error) {
	if targetDate == "" {
		return plannedDate, nil
	}
	pd, err := time.Parse("2006-01-02", plannedDate)
	if err != nil {
		return "", fmt.Errorf("planned date must be ISO YYYY-MM-DD")
	}
	td, err := time.Parse("2006-01-02", targetDate)
	if err != nil {
		return "", fmt.Errorf("target_date must be ISO YYYY-MM-DD")
	}
	delta := int(td.Sub(pd).Hours() / 24)
	if delta < 0 {
		delta = -delta
	}
	if delta > pushDateWindowDays {
		return "", fmt.Errorf(
			"target_date %s is %d days from planned date %s; allowed window is ±%d days",
			targetDate, delta, plannedDate, pushDateWindowDays)
	}
	return targetDate, nil
}

// findPlanSession locates the session at (date, session_index) inside the
// structured weekly-plan content and returns its kind + spec JSON ("" when the
// session has no spec). A parse failure of the plan document or the session's
// spec is an error (the caller 400s — mirrors Python's from_dict validation).
func findPlanSession(content, date string, sessionIndex int) (kind, specJSON string, ok bool, err error) {
	var document struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(content), &document); err != nil {
		return "", "", false, fmt.Errorf("plan content is not valid structured JSON: %w", err)
	}
	for _, raw := range document.Sessions {
		var s struct {
			Date         string          `json:"date"`
			SessionIndex int             `json:"session_index"`
			Kind         string          `json:"kind"`
			Spec         json.RawMessage `json:"spec"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			continue // skip malformed session rows, keep scanning
		}
		if s.Date == date && s.SessionIndex == sessionIndex {
			spec := ""
			if len(s.Spec) > 0 && string(s.Spec) != "null" {
				spec = string(s.Spec)
			}
			return s.Kind, spec, true, nil
		}
	}
	return "", "", false, nil
}

// sessionIndexDebugSummary produces a compact one-line summary of every session
// in the plan (date / index / kind), plus the count of malformed rows that
// findPlanSession would silently skip. Used only in 404 warn logs — never on
// the happy path, since it re-parses the whole document.
func sessionIndexDebugSummary(content, wantedDate string, wantedIndex int) string {
	var document struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(content), &document); err != nil {
		return "<unparseable content>"
	}
	malformed := 0
	parts := make([]string, 0, len(document.Sessions))
	for i, raw := range document.Sessions {
		var s struct {
			Date         string `json:"date"`
			SessionIndex *int   `json:"session_index"`
			Kind         string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			malformed++
			parts = append(parts, fmt.Sprintf("#%d:<malformed>", i))
			continue
		}
		idx := "null"
		if s.SessionIndex != nil {
			idx = fmt.Sprintf("%d", *s.SessionIndex)
		}
		parts = append(parts, fmt.Sprintf("%s/%s/%s", s.Date, idx, s.Kind))
	}
	matched := "(no match)"
	for i, raw := range document.Sessions {
		var s struct {
			Date         string `json:"date"`
			SessionIndex int    `json:"session_index"`
		}
		if json.Unmarshal(raw, &s) == nil && s.Date == wantedDate && s.SessionIndex == wantedIndex {
			matched = fmt.Sprintf("(matched row #%d)", i)
			break
		}
	}
	return fmt.Sprintf("total=%d malformed=%d wanted=%s/%d %s sessions=[%s]",
		len(document.Sessions), malformed, wantedDate, wantedIndex, matched, strings.Join(parts, " "))
}

// weekStartForDate returns the Shanghai Monday (YYYY-MM-DD) of the week
// containing date — the weekly_plan.week_start identity for the plan whose
// sessions include date.
func weekStartForDate(date string) (string, error) {
	d, err := time.Parse("2006-01-02", date)
	if err != nil {
		return "", fmt.Errorf("date must be ISO YYYY-MM-DD")
	}
	offset := (int(d.Weekday()) + 6) % 7 // days since Monday
	return d.AddDate(0, 0, -offset).Format("2006-01-02"), nil
}

// sessionAPIID mirrors Python session_api_id: a stable numeric compatibility id
// (sha256 of folder\0date\0index, first 6 bytes big-endian). Canonical identity
// remains the (date, session_index) tuple.
func sessionAPIID(folder, date string, sessionIndex int) int64 {
	raw := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", folder, date, sessionIndex)))
	// First 6 bytes big-endian, like Python's int.from_bytes(..., "big").
	return int64(binary.BigEndian.Uint64(append([]byte{0, 0}, raw[:6]...)))
}

func prepareWatchPush(ctx context.Context, pusher WorkoutPusher, store ScheduledWorkoutStore, user, workoutID string, info provider.ProviderInfo, workout *pushableWorkout, prior *storage.ScheduledWorkout) (*int64, *customWatchSyncError) {
	pushed := prior != nil && prior.Status == storage.ScheduledWorkoutStatusPushed
	if !info.Capabilities.Has(provider.CapDeleteWorkout) {
		if pushed {
			return nil, &customWatchSyncError{status: http.StatusBadRequest, detail: fmt.Sprintf("Provider %q does not support deletion; remove the prior workout from the watch manually before re-pushing", info.Name)}
		}
		return nil, nil
	}
	if prior != nil && !pushed {
		switch prior.Status {
		case storage.ScheduledWorkoutStatusCompleted, storage.ScheduledWorkoutStatusSkipped, storage.ScheduledWorkoutStatusSuperseded, storage.ScheduledWorkoutStatusDraft:
		default:
			return nil, &customWatchSyncError{status: http.StatusConflict, detail: "原课状态不明，请核对手表日程"}
		}
	}
	if !pushed || prior.Date != workout.Date {
		available, err := pusher.WorkoutTargetAvailable(ctx, user, workout.Date, workout.Name, !pushed)
		if err != nil {
			return nil, &customWatchSyncError{status: http.StatusConflict, detail: "手表日程读取失败，请稍后再试"}
		}
		if !available {
			return nil, &customWatchSyncError{status: http.StatusConflict, detail: "请核对手表日程及同名课"}
		}
	}
	if !pushed {
		return nil, nil
	}
	if prior.Provider == nil || *prior.Provider != info.Name || prior.Name == "" || prior.ProviderWorkoutID == nil || *prior.ProviderWorkoutID == "" {
		return nil, &customWatchSyncError{status: http.StatusConflict, detail: "原课身份不明，请核对手表日程"}
	}
	cleared, err := pusher.ClearCustomWorkout(ctx, user, prior)
	if err != nil || !cleared {
		return nil, &customWatchSyncError{status: http.StatusConflict, detail: "请核对手表原课是否已移除"}
	}
	removed, err := store.ConfirmScheduledWorkoutRemoval(ctx, user, workoutID, prior.ID)
	if err != nil {
		return nil, &customWatchSyncError{status: http.StatusInternalServerError, detail: "Could not record watch removal"}
	}
	if !removed {
		return nil, &customWatchSyncError{status: http.StatusConflict, detail: "原课已变化，请刷新后再试"}
	}
	return &prior.ID, nil
}

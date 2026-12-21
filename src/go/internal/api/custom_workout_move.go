// custom_workout_move.go adds the date-move endpoint for user-authored
// workouts (devops#696):
//
//	POST /api/users/me/custom-workouts/:workoutId/move   {"date": "YYYY-MM-DD"}
//
// The DB date change always lands first and is never blocked by watch sync
// (unlike upsert/save_token, which never reconciles the pushed state). When
// the workout was already pushed, the watch copy is re-published to the new
// date best-effort via the shared push cycle (sweep old+new dates, push,
// supersede the prior scheduled_workout row); any failure only downgrades the
// response's watch_synced to false. Move has no date window — custom workout
// dates are arbitrary — and same-day moves are a no-op.
package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/storage"
)

// moveCustomWorkoutRequest is the move body: the target calendar date.
type moveCustomWorkoutRequest struct {
	Date string `json:"date" binding:"required"`
}

// moveCustomWorkoutResponse is the moved row (planSessionDTO fields inlined)
// plus watch_synced: false only when a pushed copy exists on the watch but the
// re-publish to the new date failed.
type moveCustomWorkoutResponse struct {
	planSessionDTO
	WatchSynced bool   `json:"watch_synced"`
	WatchDetail string `json:"watch_detail,omitempty"`
}

// moveCustomWorkout moves the caller's custom workout to another date: DB
// first (never blocked by watch sync), then the best-effort watch re-publish
// when the workout was already pushed. No swagger annotation on purpose — the
// response embeds planSessionDTO (json.RawMessage spec), which swag cannot
// express; same as the sibling upsert/list/delete handlers.
func (w *workoutRoutes) moveCustomWorkout(c *gin.Context) {
	uid, ok := requireUser(c)
	if !ok {
		return
	}
	workoutID := c.Param("workoutId")
	ctx := c.Request.Context()

	var req moveCustomWorkoutRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusUnprocessableEntity, validationErrorResponse{Detail: bindingDetail(err)})
		return
	}
	if _, err := time.Parse("2006-01-02", req.Date); err != nil {
		c.JSON(http.StatusUnprocessableEntity, validationErrorResponse{Detail: []validationDetailItem{{
			Loc: []string{"body", "date"}, Msg: "must be YYYY-MM-DD",
		}}})
		return
	}

	row, err := w.store.GetCustomWorkout(ctx, uid, workoutID)
	if err != nil {
		w.log.Error("get custom workout failed", zapErr(err), zap.String("user", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	if row == nil {
		c.JSON(http.StatusNotFound, errorResponse{Error: "workout not found"})
		return
	}

	// Prior watch execution state drives the best-effort re-publish (nil on
	// partial services without watch stores — nothing on the watch to move).
	prior, known := w.latestPushedForWorkout(ctx, uid, workoutID)

	// Same-day move is a no-op: nothing to update; report the current sync
	// state (a prior push stranded on another date by an earlier failed move
	// stays reported as out of sync).
	if row.Date == req.Date {
		w.respondMoved(c, *row, known && (prior == nil || prior.Date == req.Date), prior != nil, "")
		return
	}

	// DB first — the date change commits even when the watch re-publish fails.
	if err := w.store.UpdateCustomWorkoutDate(ctx, uid, workoutID, req.Date); err != nil {
		if errors.Is(err, storage.ErrCustomWorkoutNotFound) {
			c.JSON(http.StatusNotFound, errorResponse{Error: "workout not found"})
			return
		}
		w.log.Error("update custom workout date failed", zapErr(err), zap.String("user", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	moved, err := w.store.GetCustomWorkout(ctx, uid, workoutID)
	if err != nil {
		w.log.Error("reload custom workout failed", zapErr(err), zap.String("user", uid))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	if moved == nil {
		c.JSON(http.StatusNotFound, errorResponse{Error: "workout not found"})
		return
	}

	// Best-effort watch re-publish: the stored date is already the new date,
	// so the push cycle runs with no target_date and the ±7-day window is
	// trivially satisfied. Any failure — including a provider without delete
	// capability — only downgrades watch_synced; it never fails the move.
	watchSynced := known
	var watchDetail string
	pushed := prior != nil
	if prior != nil {
		if _, serr := w.syncCustomWorkoutToWatch(ctx, uid, moved, ""); serr != nil {
			w.log.Warn("best-effort watch re-publish after move failed; watch_synced=false",
				zap.String("user", uid), zap.String("workout", workoutID),
				zap.Int("status", serr.status), zap.String("detail", serr.detail))
			watchSynced = false
			if serr.status == http.StatusConflict {
				watchDetail = serr.detail
			}
			latest, _ := w.latestPushedForWorkout(ctx, uid, workoutID)
			pushed = latest != nil
		}
	}
	w.respondMoved(c, *moved, watchSynced, pushed, watchDetail)
}

// respondMoved writes the move response: the row's DTO plus the watch-sync
// outcome. pushed mirrors listPlanSessions semantics (a pushed
// scheduled_workout row exists for this workout_id).
func (w *workoutRoutes) respondMoved(c *gin.Context, row storage.Workout, watchSynced, pushed bool, detail string) {
	dto := newPlanSessionDTO(row)
	dto.Pushed = pushed
	c.JSON(http.StatusOK, moveCustomWorkoutResponse{planSessionDTO: dto, WatchSynced: watchSynced, WatchDetail: detail})
}

func (w *workoutRoutes) latestPushedForWorkout(ctx context.Context, uid, workoutID string) (*storage.ScheduledWorkout, bool) {
	if w.swstore == nil {
		return nil, false
	}
	sw, err := w.swstore.GetLatestScheduledWorkoutForWorkout(ctx, uid, workoutID)
	if err != nil {
		w.log.Warn("get latest scheduled workout failed", zapErr(err), zap.String("user", uid))
		return nil, false
	}
	if sw == nil || sw.Status != storage.ScheduledWorkoutStatusPushed {
		return nil, sw == nil || sw.Status == storage.ScheduledWorkoutStatusCompleted
	}
	return sw, true
}

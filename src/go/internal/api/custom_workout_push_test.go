// Tests for POST /api/users/me/custom-workouts/:workoutId/push — the
// custom-workout watch push (devops#587). Fake workout store + pusher +
// scheduled-workout store; no provider or MySQL involved. Identity, window and
// capability semantics mirror the weekly push; the identity is workout_id.
package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
)

const customRunSpec = `{"schema":"run-workout/v1","name":"[STRIDE] 4km×3组","date":"2026-08-12","note":null,"blocks":[{"repeat":1,"steps":[{"step_kind":"work","duration":{"kind":"distance_m","value":4000},"target":{"kind":"pace_s_km","low":230,"high":240},"note":null,"hr_cap_bpm":null,"rest":{"kind":"time_s","value":180}}]}]}`

func customWorkoutRow(id string, userID string) *storage.Workout {
	spec := customRunSpec
	uid := userID
	return &storage.Workout{
		WorkoutID: id, UserID: uid, Date: "2026-08-12",
		Source: storage.WorkoutSourceCustom, Kind: "run", Name: "[STRIDE] 4km×3组",
		SpecJSON: &spec,
	}
}

// newCustomPushHarness wires a workout store with one custom run owned by
// "u1", a capable pusher and a recording scheduled-workout store.
func newCustomPushHarness(t *testing.T) (*mpHarness, *fakeWorkoutStore, *fakePusher, *fakeScheduledWorkoutStore) {
	t.Helper()
	h, store := newWorkoutHarness(t)
	pusher := &fakePusher{info: provider.ProviderInfo{
		Name: "coros", DisplayName: "高驰",
		Capabilities: provider.Capabilities{
			provider.CapPushRunWorkout: true, provider.CapPushStrengthWorkout: true, provider.CapDeleteWorkout: true,
		},
	}}
	swstore := &fakeScheduledWorkoutStore{}
	h.svc = NewService(Config{
		Auth:                  h.svc.auth,
		MasterPlanStore:       h.store,
		WorkoutStore:          store,
		WorkoutPusher:         pusher,
		ScheduledWorkoutStore: swstore,
	})
	store.customs = map[string]*storage.Workout{"w-custom": customWorkoutRow("w-custom", "u1")}
	return h, store, pusher, swstore
}

func (h *mpHarness) postCustomPush(t *testing.T, sub, workoutID, query string) *httptest.ResponseRecorder {
	t.Helper()
	return h.do("POST", "/api/users/me/custom-workouts/"+workoutID+"/push"+query, h.bearer(t, sub))
}

func TestPushCustomWorkoutHappyPath(t *testing.T) {
	h, _, pusher, swstore := newCustomPushHarness(t)

	resp := h.postCustomPush(t, "u1", "w-custom", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("push: %d %s", resp.Code, resp.Body.String())
	}
	if pusher.runCalls != 1 {
		t.Fatalf("runCalls = %d, want 1", pusher.runCalls)
	}
	if len(swstore.recorded) != 1 {
		t.Fatalf("recorded = %d, want 1", len(swstore.recorded))
	}
	rec := swstore.recorded[0]
	if rec.WorkoutID != "w-custom" {
		t.Fatalf("recorded WorkoutID = %q, want w-custom", rec.WorkoutID)
	}
	if rec.WeekFolder != "" || rec.PlannedDate != "" {
		t.Fatalf("custom row must not carry plan identity: %+v", rec)
	}
	if rec.PushDate != "2026-08-12" {
		t.Fatalf("PushDate = %q", rec.PushDate)
	}
}

func TestPushCustomWorkoutIdempotentReplaySupersedesPrior(t *testing.T) {
	h, _, pusher, swstore := newCustomPushHarness(t)
	pushed := int64(11)
	pushDate := "2026-08-12"
	pushedPriorFor(swstore, pushDate)

	resp := h.postCustomPush(t, "u1", "w-custom", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("push: %d %s", resp.Code, resp.Body.String())
	}
	rec := swstore.recorded[0]
	if rec.PriorID == nil || *rec.PriorID != pushed {
		t.Fatalf("PriorID = %v, want %d (supersede prior pushed row)", rec.PriorID, pushed)
	}
	// Prior date == new date → single sweep date.
	if len(pusher.deleteCalls) != 1 {
		t.Fatalf("deleteCalls = %v, want exactly the target date", pusher.deleteCalls)
	}
}

func TestPushCustomWorkoutNotFoundAndWrongOwner(t *testing.T) {
	h, _, _, _ := newCustomPushHarness(t)

	if resp := h.postCustomPush(t, "u1", "w-missing", ""); resp.Code != http.StatusNotFound {
		t.Fatalf("missing workout: %d, want 404", resp.Code)
	}
	// 越权：w-custom 属于 u1，u2 不可见（也拿不到 403 以外的信息）。
	if resp := h.postCustomPush(t, "u2", "w-custom", ""); resp.Code != http.StatusNotFound {
		t.Fatalf("cross-user push: %d, want 404", resp.Code)
	}
}

func TestPushCustomWorkoutTargetDateWindow(t *testing.T) {
	h, _, _, _ := newCustomPushHarness(t)

	// ±7 天内合法。
	if resp := h.postCustomPush(t, "u1", "w-custom", "?target_date=2026-08-19"); resp.Code != http.StatusOK {
		t.Fatalf("within-window move: %d %s", resp.Code, resp.Body.String())
	}
	// 超窗 8 天 → 400。
	if resp := h.postCustomPush(t, "u1", "w-custom", "?target_date=2026-08-20"); resp.Code != http.StatusBadRequest {
		t.Fatalf("out-of-window move: %d, want 400", resp.Code)
	}
	// 非 ISO → 400。
	if resp := h.postCustomPush(t, "u1", "w-custom", "?target_date=08/20/2026"); resp.Code != http.StatusBadRequest {
		t.Fatalf("bad target_date: %d, want 400", resp.Code)
	}
}

func TestPushCustomWorkoutProviderCapabilityGate(t *testing.T) {
	h, _, pusher, _ := newCustomPushHarness(t)
	pusher.info = provider.ProviderInfo{Name: "garmin", DisplayName: "Garmin", Capabilities: provider.Capabilities{}}

	resp := h.postCustomPush(t, "u1", "w-custom", "")
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("capability gate: %d, want 400", resp.Code)
	}
	want := `does not support pushing run workouts`
	if !strings.Contains(resp.Body.String(), want) {
		t.Fatalf("body %q, want substring %q", resp.Body.String(), want)
	}
}

func TestPushCustomWorkoutNoSpecRejected(t *testing.T) {
	h, store, _, _ := newCustomPushHarness(t)
	noSpec := customWorkoutRow("w-nospec", "u1")
	noSpec.SpecJSON = nil
	store.customs["w-nospec"] = noSpec

	if resp := h.postCustomPush(t, "u1", "w-nospec", ""); resp.Code != http.StatusBadRequest {
		t.Fatalf("no-spec push: %d, want 400", resp.Code)
	}
}

func TestPushCustomWorkoutStrengthKindRoutesToStrengthPusher(t *testing.T) {
	h, store, pusher, _ := newCustomPushHarness(t)
	strengthSpec := `{"schema":"strength-workout/v1","name":"[STRIDE] 力量","date":"2026-08-12","note":null,"exercises":[{"canonical_id":"T01","display_name":"深蹲","sets":3,"target_kind":"reps","target_value":10,"rest_seconds":90,"note":null,"provider_id":"T01"}]}`
	row := customWorkoutRow("w-strength", "u1")
	row.Kind = "strength"
	row.SpecJSON = &strengthSpec
	store.customs["w-strength"] = row

	resp := h.postCustomPush(t, "u1", "w-strength", "")
	if resp.Code != http.StatusOK {
		t.Fatalf("strength push: %d %s", resp.Code, resp.Body.String())
	}
	if pusher.strCalls != 1 {
		t.Fatalf("strCalls = %d, want 1", pusher.strCalls)
	}
}

func TestRePushAfterUnconfirmedRemovalDoesNotSupersede(t *testing.T) {
	h, _, pusher, swstore := newCustomPushHarness(t)
	pushedPriorFor(swstore, "2026-08-11")
	pusher.deleteErr = errors.New("offline")
	response := h.postCustomPush(t, "u1", "w-custom", "")
	if response.Code != http.StatusConflict || pusher.runCalls != 0 || len(swstore.recorded) != 0 || swstore.prior.Status != storage.ScheduledWorkoutStatusPushed {
		t.Fatalf("failed prior removal was treated as superseded: %d", response.Code)
	}
}

func TestRePushRecoversAfterConfirmedRemoval(t *testing.T) {
	for _, move := range []bool{false, true} {
		h, _, device, rows := newCustomPushHarness(t)
		pushedPriorFor(rows, "2026-08-12")
		device.pushErr = errors.New("push failed")
		if move {
			r := h.postCustomMove(t, "u1", "w-custom", `{"date":"2026-08-15"}`)
			got := decodeMoveBody(t, r)
			if got.WatchSynced || got.Pushed {
				t.Errorf("move claims obsolete push after failure")
			}
		} else if r := h.postCustomPush(t, "u1", "w-custom", ""); r.Code != http.StatusBadGateway {
			t.Fatal(r.Code)
		}
		if rows.prior.Status != "skipped" {
			t.Errorf("confirmed removal left %s", rows.prior.Status)
		}
		if move {
			got := decodeMoveBody(t, h.postCustomMove(t, "u1", "w-custom", `{"date":"2026-08-15"}`))
			if got.WatchSynced || got.Pushed || device.runCalls != 1 {
				t.Error("repeated move misreported sync or duplicated a push")
			}
		}
		device.absent = true
		device.pushErr = nil
		r := h.postCustomPush(t, "u1", "w-custom", "")
		if r.Code != http.StatusOK || device.runCalls != 2 || len(rows.recorded) != 1 || rows.recorded[0].PriorID != nil {
			t.Fatalf("retry %d calls %d records %d", r.Code, device.runCalls, len(rows.recorded))
		}
	}
}

func TestRePushLosingThePriorRowCannotSend(t *testing.T) {
	h, _, device, rows := newCustomPushHarness(t)
	pushedPriorFor(rows, "2026-08-12")
	device.onDelete = func() { rows.prior = &storage.ScheduledWorkout{ID: 12, Date: "2026-08-12", Status: "pushed"} }
	r := h.postCustomPush(t, "u1", "w-custom", "")
	if r.Code != http.StatusConflict || device.runCalls != 0 || rows.prior.Status != "pushed" {
		t.Fatal("stale removal published another pointer")
	}
}

func TestCustomMoveUnknownPushStateIsNotSynced(t *testing.T) {
	h, _, device, rows := newCustomPushHarness(t)
	rows.lookupErr = errors.New("unavailable")
	for _, date := range []string{"2026-08-12", "2026-08-15"} {
		got := decodeMoveBody(t, h.postCustomMove(t, "u1", "w-custom", `{"date":"`+date+`"}`))
		if got.WatchSynced || device.runCalls != 0 || got.Date != date {
			t.Errorf("unknown watch state on %s", date)
		}
	}
}

func TestCustomWatchRemovalRequiresConfirmation(t *testing.T) {
	for _, remove := range []bool{false, true} {
		for _, confirmed := range []bool{false, true} {
			h, _, device, rows := newCustomPushHarness(t)
			rows.prior = pushedSwRow("w-custom", "coros", "17", "2026-08-12")
			rows.priorWorkoutID = "w-custom"
			device.absent = true
			device.emptyDay = confirmed
			if remove {
				r := h.do(http.MethodDelete, "/api/users/me/custom-workouts/w-custom", h.bearer(t, "u1"))
				if r.Code != http.StatusNoContent || device.runCalls != 0 {
					t.Fatal(r.Code)
				}
			} else {
				r := h.postCustomPush(t, "u1", "w-custom", "")
				if confirmed && (r.Code != http.StatusOK || device.runCalls != 1 || len(rows.recorded) != 1) || !confirmed && (r.Code != http.StatusConflict || device.runCalls != 0) {
					t.Errorf("empty=%v code=%d sends=%d", confirmed, r.Code, device.runCalls)
				}
			}
			if (rows.prior.Status == storage.ScheduledWorkoutStatusSkipped) != confirmed {
				t.Errorf("delete=%v empty=%v status=%s", remove, confirmed, rows.prior.Status)
			}
		}
	}
}

func TestRePushRejectsUnidentifiedPrior(t *testing.T) {
	h, _, device, rows := newCustomPushHarness(t)
	pushedPriorFor(rows, "2026-08-12")
	rows.prior.Name = ""
	r := h.postCustomPush(t, "u1", "w-custom", "")
	if r.Code != http.StatusConflict || device.runCalls != 0 || len(device.deleteCalls) != 0 {
		t.Fatal("unknown prior was sent or deleted")
	}
}

func TestCustomTargetNameNeverAuthorizesDeletion(t *testing.T) {
	for _, mode := range []string{"first", "moved", "retry", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			h, _, device, rows := newCustomPushHarness(t)
			sends, deletes := 0, 0
			if mode == "retry" {
				pushedPriorFor(rows, "2026-08-12")
				device.pushErr = errors.New("failed")
				r := h.postCustomPush(t, "u1", "w-custom", "")
				if r.Code != http.StatusBadGateway || rows.prior.Status != "skipped" || len(device.deleteCalls) != 1 {
					t.Fatal("first attempt did not retire only the prior")
				}
				device.pushErr = nil
				sends, deletes = 1, 1
			}
			if mode == "moved" {
				pushedPriorFor(rows, "2026-08-11")
			}
			device.occupied = true
			if mode == "unknown" {
				device.deleteErr = errors.New("schedule unavailable")
			}
			r := h.postCustomPush(t, "u1", "w-custom", "")
			if device.targetOnly != (mode != "moved") {
				t.Errorf("unexpected target-only mode %t", device.targetOnly)
			}
			if r.Code != http.StatusConflict || device.runCalls != sends || len(device.deleteCalls) != deletes || len(rows.recorded) != 0 {
				t.Errorf("status=%d sends=%d deletes=%v", r.Code, device.runCalls, device.deleteCalls)
			}
			if mode == "retry" {
				device.occupied = false
				next := h.postCustomPush(t, "u1", "w-custom", "")
				if next.Code != http.StatusOK || len(device.deleteCalls) != 1 || device.runCalls != 2 || len(rows.recorded) != 1 {
					t.Fatal("retry did not recover after resolving collision")
				}
			}
			if mode == "moved" && rows.prior.Status != "pushed" {
				t.Error("moved prior lost before target verified")
			}
		})
	}
}

func TestCustomPushHistoryWithoutPendingDeletion(t *testing.T) {
	for _, status := range []string{"completed", "skipped", "draft", "superseded", "unknown"} {
		h, _, device, rows := newCustomPushHarness(t)
		pushedPriorFor(rows, "2026-08-11")
		rows.prior.Status = status
		r := h.postCustomPush(t, "u1", "w-custom", "")
		if len(device.deleteCalls) != 0 || rows.prior.Status != status {
			t.Fatalf("%s: changed history", status)
		}
		if status == "unknown" {
			if r.Code != http.StatusConflict || device.runCalls != 0 {
				t.Fatal("unknown status allowed")
			}
		} else if r.Code != http.StatusOK || !device.targetOnly || device.runCalls != 1 || len(rows.recorded) != 1 || rows.recorded[0].PriorID != nil {
			t.Fatalf("%s: expected read-only target check and one push", status)
		}
	}
}

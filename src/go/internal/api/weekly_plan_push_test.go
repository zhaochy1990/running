// Tests for POST /api/:user/plan/sessions/:date/:sessionIndex/push — the
// watch workout-push endpoint. Uses fake pusher + fake scheduled-workout store
// so no provider or MySQL is involved.
package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
)

// ─────────────────────────────────────────────────────────────────────────────
// Fakes
// ─────────────────────────────────────────────────────────────────────────────

type fakePusher struct {
	occupied    bool
	checked     []string
	targetOnly  bool
	emptyDay    bool
	absent      bool
	onDelete    func()
	info        provider.ProviderInfo
	pushRunID   string
	runCalls    int
	strCalls    int
	deleteCalls []string              // (date, name) pairs, flattened
	pushedRuns  []provider.RunWorkout // workouts handed to PushRunWorkout, in order
	pushErr     error
	deleteErr   error
}

func (f *fakePusher) Info(context.Context, string) (provider.ProviderInfo, error) {
	return f.info, nil
}

func (f *fakePusher) PushRunWorkout(_ context.Context, _ string, w provider.RunWorkout) (string, error) {
	f.runCalls++
	f.pushedRuns = append(f.pushedRuns, w)
	if f.pushErr != nil {
		return "", f.pushErr
	}
	f.pushRunID = w.Name
	return "R-1", nil
}

func (f *fakePusher) PushStrengthWorkout(_ context.Context, _ string, w provider.StrengthWorkout) (string, error) {
	f.strCalls++
	if f.pushErr != nil {
		return "", f.pushErr
	}
	f.pushRunID = w.Name
	return "S-1", nil
}

func (f *fakePusher) DeleteScheduledWorkout(_ context.Context, _, date, name string) (bool, error) {
	f.deleteCalls = append(f.deleteCalls, date+"\x00"+name)
	if f.onDelete != nil {
		f.onDelete()
	}
	if f.absent {
		return false, nil
	}
	if f.deleteErr != nil {
		return false, f.deleteErr
	}
	return true, nil
}

func (f *fakeScheduledWorkoutStore) ConfirmScheduledWorkoutRemoval(_ context.Context, _, workout string, id int64) (bool, error) {
	if f.prior != nil && f.prior.ID == id && f.priorWorkoutID == workout && f.prior.Status == storage.ScheduledWorkoutStatusPushed {
		f.prior.Status = storage.ScheduledWorkoutStatusSkipped
		return true, nil
	}
	return false, nil
}

type fakeScheduledWorkoutStore struct {
	lookupErr      error
	prior          *storage.ScheduledWorkout
	priorWorkoutID string
	nextID         int64
	recorded       []storage.RecordPushedWorkoutInput
}

func (f *fakeScheduledWorkoutStore) GetLatestScheduledWorkoutForPlanSession(
	context.Context, string, string, string, int,
) (*storage.ScheduledWorkout, error) {
	return f.prior, nil
}

func (f *fakeScheduledWorkoutStore) GetLatestScheduledWorkoutForWorkout(
	_ context.Context, _ string, workoutID string,
) (*storage.ScheduledWorkout, error) {
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	if f.priorWorkoutID == workoutID {
		return f.prior, nil
	}
	return nil, nil
}

func (f *fakeScheduledWorkoutStore) RecordPushedScheduledWorkout(
	_ context.Context, _ string, in storage.RecordPushedWorkoutInput,
) (int64, error) {
	f.nextID++
	f.recorded = append(f.recorded, in)
	return f.nextID, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Harness
// ─────────────────────────────────────────────────────────────────────────────

type pushHarness struct {
	svc     *Service
	store   *fakeWeeklyPlanStore
	pusher  *fakePusher
	swstore *fakeScheduledWorkoutStore
	key     any
}

func newPushHarness(t *testing.T) *pushHarness {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	store := &fakeWeeklyPlanStore{
		plans: map[string][]storage.WeeklyPlan{}, summaries: map[string][]storage.WeekSummary{},
		activities: map[string][]storage.Activity{},
		feedback:   map[string]storage.WeeklyFeedback{},
		now:        time.Date(2026, 8, 11, 1, 2, 3, 0, time.UTC),
	}
	verifier, err := NewJWTVerifierFromKeyWithAdmin(&key.PublicKey, testIssuer, testAudience, testAdminAudience)
	if err != nil {
		t.Fatalf("admin verifier: %v", err)
	}
	pusher := &fakePusher{info: provider.ProviderInfo{
		Name: "coros", DisplayName: "高驰",
		Capabilities: provider.Capabilities{
			provider.CapPushRunWorkout: true, provider.CapPushStrengthWorkout: true, provider.CapDeleteWorkout: true,
		},
	}}
	swstore := &fakeScheduledWorkoutStore{}
	svc := NewService(Config{
		Auth:                  NewAuthenticator(testToken, verifier),
		WeeklyPlanStore:       store,
		WorkoutPusher:         pusher,
		ScheduledWorkoutStore: swstore,
	})
	return &pushHarness{svc: svc, store: store, pusher: pusher, swstore: swstore, key: key}
}

func (h *pushHarness) bearer(t *testing.T, sub string) map[string]string {
	t.Helper()
	claims := jwt.MapClaims{
		"sub": sub, "iss": testIssuer, "aud": testAudience,
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := tok.SignedString(h.key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return map[string]string{"Authorization": "Bearer " + signed}
}

func (h *pushHarness) post(t *testing.T, user, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp := httptest.NewRecorder()
	h.svc.Router().ServeHTTP(resp, req)
	return resp
}

// ─────────────────────────────────────────────────────────────────────────────
// Fixtures
// ─────────────────────────────────────────────────────────────────────────────

// structuredPlanContent builds a weekly-plan/v1 document with a run session
// (spec) and a strength session (spec) on consecutive days.
func structuredPlanContent(weekStart string) string {
	low, _ := provider.ParsePaceSKM("5:40")
	high, _ := provider.ParsePaceSKM("5:20")
	runSpec, _ := json.Marshal(provider.RunWorkout{
		Schema: provider.RunWorkoutSchema,
		Name:   "[STRIDE] Easy 10K",
		Date:   weekStart,
		Blocks: []provider.WorkoutBlock{{
			Repeat: 1,
			Steps: []provider.WorkoutStep{{
				StepKind: provider.StepWork,
				Duration: provider.DurationOfDistanceKM(10),
				Target:   provider.PaceRangeSKM(float64(low), float64(high)),
			}},
		}},
	})
	strengthSpec, _ := json.Marshal(provider.StrengthWorkout{
		Schema: provider.StrengthWorkoutSchema,
		Name:   "[STRIDE] 力量训练",
		Date:   weekStart,
		Exercises: []provider.StrengthExerciseSpec{{
			CanonicalID: "squat", DisplayName: "深蹲", Sets: 3,
			TargetKind: provider.StrengthTargetReps, TargetValue: 12, RestSeconds: 90,
		}},
	})
	nutrition := []any{}
	document := map[string]any{
		"schema": "weekly-plan/v1",
		"sessions": []any{
			map[string]any{
				"schema": "plan-session/v1", "date": weekStart, "session_index": 0,
				"kind": "run", "summary": "Easy run", "spec": json.RawMessage(runSpec),
			},
			map[string]any{
				"schema": "plan-session/v1", "date": weekStart, "session_index": 1,
				"kind": "strength", "summary": "力量", "spec": json.RawMessage(strengthSpec),
			},
			map[string]any{
				"schema": "plan-session/v1", "date": weekStart, "session_index": 2,
				"kind": "rest", "summary": "Rest", "spec": nil,
			},
		},
		"nutrition": nutrition,
	}
	raw, _ := json.Marshal(document)
	return string(raw)
}

func seedPushablePlan(h *pushHarness, userID, weekStart string) {
	content := structuredPlanContent(weekStart)
	h.store.plans[userID] = []storage.WeeklyPlan{{
		PlanID: "plan-1", UserID: userID, WeekStart: weekStart,
		ContentVersion: storage.WeeklyPlanContentStructured,
		Content:        content,
		Status:         storage.WeeklyPlanStatusActive,
		Revision:       1,
	}}
}

// structuredPlanContentStoredShape returns the same plan as
// structuredPlanContent but with each spec's `schema` discriminator removed,
// mirroring rows stored before #584 (the strip used to include spec schema).
// provider.RunWorkoutFromJSON / StrengthWorkoutFromJSON tolerate both shapes,
// so push must accept schema-less legacy specs.
func structuredPlanContentStoredShape(weekStart string) string {
	var doc map[string]any
	if err := json.Unmarshal([]byte(structuredPlanContent(weekStart)), &doc); err != nil {
		panic(err)
	}
	for _, item := range doc["sessions"].([]any) {
		session := item.(map[string]any)
		if spec, ok := session["spec"].(map[string]any); ok {
			delete(spec, "schema")
			session["spec"] = spec
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// ─────────────────────────────────────────────────────────────────────────────
// Tests
// ─────────────────────────────────────────────────────────────────────────────

func TestPushPlannedSessionRunSuccess(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-a"
	weekStart := "2026-08-10" // Monday
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var body pushPlannedSessionResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.OK || body.Provider != "coros" || body.ProviderWorkoutID != "R-1" || body.PushDate != weekStart {
		t.Fatalf("body=%+v", body)
	}
	if body.ScheduledWorkoutID != 1 {
		t.Errorf("scheduled_workout_id = %d, want 1", body.ScheduledWorkoutID)
	}
	if h.pusher.runCalls != 1 || h.pusher.strCalls != 0 {
		t.Errorf("runCalls=%d strCalls=%d, want 1/0", h.pusher.runCalls, h.pusher.strCalls)
	}
	if len(h.swstore.recorded) != 1 {
		t.Fatalf("recorded = %d, want 1", len(h.swstore.recorded))
	}
	rec := h.swstore.recorded[0]
	if rec.Kind != "run" || rec.PushDate != weekStart || rec.Provider != "coros" || rec.ProviderWorkoutID != "R-1" ||
		rec.PlannedDate != weekStart || rec.SessionIndex != 0 || rec.WeekFolder != weekStart {
		t.Errorf("recorded = %+v", rec)
	}
	if rec.PriorID != nil {
		t.Errorf("PriorID = %v, want nil (no prior)", rec.PriorID)
	}
	// The delete sweep runs for the push date even without a tracked prior
	// (clears stale untracked [STRIDE] entries).
	if !h.pusher.targetOnly || len(h.pusher.deleteCalls) != 0 || len(h.pusher.checked) != 1 {
		t.Errorf("unexpected deletes %v or target reads %v", h.pusher.deleteCalls, h.pusher.checked)
	}
}

func TestPushPlannedSessionStrengthSuccess(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-b"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/1/push", h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if h.pusher.strCalls != 1 {
		t.Errorf("strCalls = %d, want 1", h.pusher.strCalls)
	}
}

func TestPushPlannedSessionAcceptsStoredSpecWithoutSchema(t *testing.T) {
	// Regression: weekly-plan rows stored before #584 had the spec.schema
	// discriminator stripped, so the push endpoint must accept schema-less
	// stored specs (previously it 400'd with "unexpected run workout schema \"\"").
	h := newPushHarness(t)
	userID := "user-push-stored"
	weekStart := "2026-08-10"
	h.store.plans[userID] = []storage.WeeklyPlan{{
		PlanID: "plan-stored", UserID: userID, WeekStart: weekStart,
		ContentVersion: storage.WeeklyPlanContentStructured,
		Content:        structuredPlanContentStoredShape(weekStart),
		Status:         storage.WeeklyPlanStatusActive,
		Revision:       1,
	}}

	// Run session spec without schema.
	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("run push status=%d body=%s", resp.Code, resp.Body.String())
	}
	if h.pusher.runCalls != 1 {
		t.Errorf("runCalls = %d, want 1", h.pusher.runCalls)
	}

	// Strength session spec without schema.
	resp = h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/1/push", h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("strength push status=%d body=%s", resp.Code, resp.Body.String())
	}
	if h.pusher.strCalls != 1 {
		t.Errorf("strCalls = %d, want 1", h.pusher.strCalls)
	}
}

func TestPushPlannedSessionTargetDateMoves(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-c"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)
	target := "2026-08-11" // +1 day, within window

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push?target_date="+target, h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var body pushPlannedSessionResponse
	_ = json.Unmarshal(resp.Body.Bytes(), &body)
	if body.PushDate != target {
		t.Errorf("push_date = %q, want %q", body.PushDate, target)
	}
	rec := h.swstore.recorded[0]
	if rec.PushDate != target || rec.PlannedDate != weekStart {
		t.Errorf("recorded push/planned = %q/%q", rec.PushDate, rec.PlannedDate)
	}
	// The re-serialized spec JSON must carry the moved date (watch lands right).
	if !strings.Contains(rec.SpecJSON, `"date":"`+target+`"`) {
		t.Errorf("spec_json date not moved: %s", rec.SpecJSON)
	}
	// Sweep only the target date (no prior).
	if len(h.pusher.deleteCalls) != 0 || len(h.pusher.checked) != 1 || h.pusher.checked[0] != target {
		t.Errorf("unexpected deletes %v or target reads %v", h.pusher.deleteCalls, h.pusher.checked)
	}
}

func TestPushPlannedSessionTargetDateOutsideWindow(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-d"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push?target_date=2026-08-20", h.bearer(t, userID))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", resp.Code, resp.Body.String())
	}
	if h.pusher.runCalls != 0 {
		t.Errorf("push called despite window violation")
	}
}

func TestPushPlannedSessionNotFound(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-e"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/2026-09-01/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s, want 404", resp.Code, resp.Body.String())
	}
}

func TestPushPlannedSessionNoPlanNotFound(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-f"
	weekStart := "2026-08-10"

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s, want 404 (no plan at all)", resp.Code, resp.Body.String())
	}
}

func TestPushPlannedSessionRestKindRejected(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-g"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/2/push", h.bearer(t, userID))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", resp.Code, resp.Body.String())
	}
	if h.pusher.runCalls != 0 {
		t.Errorf("push called for rest session")
	}
}

func TestPushPlannedSessionProviderLacksCapability(t *testing.T) {
	h := newPushHarness(t)
	h.pusher.info.Capabilities = provider.Capabilities{provider.CapPushRunWorkout: true}
	userID := "user-push-h"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/1/push", h.bearer(t, userID))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400 (strength unsupported)", resp.Code, resp.Body.String())
	}
	if h.pusher.strCalls != 0 {
		t.Errorf("strength push called without capability")
	}
}

func TestPushPlannedSessionRePushSupersedesPrior(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-i"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)
	priorID := int64(7)
	priorDate := "2026-08-09"
	watchID, providerName := "17", "coros"
	h.swstore.prior = &storage.ScheduledWorkout{ID: priorID, Date: priorDate, Status: storage.ScheduledWorkoutStatusPushed, Kind: "run", Name: "[STRIDE] Easy 10K", Provider: &providerName, ProviderWorkoutID: &watchID}
	target := "2026-08-12"
	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push?target_date="+target, h.bearer(t, userID))
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if h.pusher.targetOnly || len(h.pusher.deleteCalls) != 1 || !strings.HasPrefix(h.pusher.deleteCalls[0], priorDate+"\x00") || len(h.pusher.checked) != 1 || h.pusher.checked[0] != target {
		t.Errorf("unexpected deletes %v or checks %v", h.pusher.deleteCalls, h.pusher.checked)
	}
	rec := h.swstore.recorded[0]
	if rec.PriorID == nil || *rec.PriorID != priorID {
		t.Errorf("PriorID = %v, want %d", rec.PriorID, priorID)
	}
}

func TestPushPlannedSessionPushFailure502(t *testing.T) {
	h := newPushHarness(t)
	h.pusher.pushErr = context.DeadlineExceeded
	userID := "user-push-j"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502", resp.Code, resp.Body.String())
	}
	if len(h.swstore.recorded) != 0 {
		t.Errorf("push failure must not record a scheduled_workout")
	}
}

func TestPushPlannedSessionMarkdownPlanConflict(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-f2"
	weekStart := "2026-08-10"
	// Active plan exists but is legacy Markdown (no structured sessions) → 409
	// "structured plan not fresh" (mirrors Python's guard).
	h.store.plans[userID] = []storage.WeeklyPlan{{
		PlanID: "plan-md", UserID: userID, WeekStart: weekStart,
		ContentVersion: storage.WeeklyPlanContentMarkdown,
		Content:        "# week\n\nrun 10km",
		Status:         storage.WeeklyPlanStatusActive, Revision: 1,
	}}

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s, want 409", resp.Code, resp.Body.String())
	}
}

func TestPushPlannedSessionProviderLacksDeleteWithPrior(t *testing.T) {
	h := newPushHarness(t)
	h.pusher.info.Capabilities = provider.Capabilities{provider.CapPushRunWorkout: true} // no DELETE_WORKOUT
	userID := "user-push-i2"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)
	priorID := int64(5)
	h.swstore.prior = &storage.ScheduledWorkout{
		ID: priorID, Date: weekStart, Status: storage.ScheduledWorkoutStatusPushed,
		Kind: "run", Name: "[STRIDE] Easy 10K",
	}

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, userID))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400 (provider cannot delete prior push)", resp.Code, resp.Body.String())
	}
	if h.pusher.runCalls != 0 {
		t.Errorf("push called despite blocked re-push")
	}
}

func TestPushPlannedSessionForbiddenOtherUser(t *testing.T) {
	h := newPushHarness(t)
	userID := "user-push-k"
	weekStart := "2026-08-10"
	seedPushablePlan(h, userID, weekStart)

	resp := h.post(t, userID, "/api/"+userID+"/plan/sessions/"+weekStart+"/0/push", h.bearer(t, "someone-else"))
	if resp.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want 403", resp.Code)
	}
}

// buildPushableWorkout's date-stamping contract (devops#740): the workout's
// embedded spec date must equal the resolved push date whenever the two differ
// — whether the difference comes from target_date or, as in the move path,
// from the row date having moved while spec_json still embeds the old date.
func TestBuildPushableWorkoutRestampsEmbeddedDate(t *testing.T) {
	const strengthSpec = `{"schema":"strength-workout/v1","name":"[STRIDE] 力量","date":"2026-08-12","note":null,"exercises":[{"canonical_id":"T01","display_name":"深蹲","sets":3,"target_kind":"reps","target_value":10,"rest_seconds":90,"note":null,"provider_id":"T01"}]}`

	t.Run("move path: spec embeds old date, row date is the new one", func(t *testing.T) {
		out, err := buildPushableWorkout("run", customRunSpec, "2026-08-15", "")
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if out.Date != "2026-08-15" || out.Run.Date != "2026-08-15" {
			t.Fatalf("dates = %q/%q, want both 2026-08-15", out.Date, out.Run.Date)
		}
		if !strings.Contains(out.SpecJSON, `"date":"2026-08-15"`) || strings.Contains(out.SpecJSON, "2026-08-12") {
			t.Fatalf("spec embeds a stale date: %s", out.SpecJSON)
		}
	})

	t.Run("move path: strength spec embeds old date", func(t *testing.T) {
		out, err := buildPushableWorkout("strength", strengthSpec, "2026-08-15", "")
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if out.Date != "2026-08-15" || out.Strength.Date != "2026-08-15" {
			t.Fatalf("dates = %q/%q, want both 2026-08-15", out.Date, out.Strength.Date)
		}
		if !strings.Contains(out.SpecJSON, `"date":"2026-08-15"`) {
			t.Fatalf("spec not re-stamped: %s", out.SpecJSON)
		}
	})

	t.Run("aligned dates: spec is passed through byte-identical", func(t *testing.T) {
		out, err := buildPushableWorkout("run", customRunSpec, "2026-08-12", "")
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if out.SpecJSON != customRunSpec {
			t.Fatalf("spec re-serialized needlessly:\n got %s\nwant %s", out.SpecJSON, customRunSpec)
		}
	})

	t.Run("target_date still restamps an aligned spec", func(t *testing.T) {
		out, err := buildPushableWorkout("run", customRunSpec, "2026-08-12", "2026-08-15")
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if out.Date != "2026-08-15" || out.Run.Date != "2026-08-15" {
			t.Fatalf("dates = %q/%q, want both 2026-08-15", out.Date, out.Run.Date)
		}
	})
}

func (f *fakePusher) ClearCustomWorkout(ctx context.Context, user string, prior *storage.ScheduledWorkout) (bool, error) {
	deleted, err := f.DeleteScheduledWorkout(ctx, user, prior.Date, prior.Name)
	return deleted || f.emptyDay, err
}

func (f *fakePusher) WorkoutTargetAvailable(_ context.Context, _, date, name string, targetOnly bool) (bool, error) {
	f.targetOnly = targetOnly
	f.checked = append(f.checked, date)
	return !f.occupied, f.deleteErr
}

func TestPlannedSessionCannotSweepSameName(t *testing.T) {
	h := newPushHarness(t)
	user := "user-plan-collision"
	seedPushablePlan(h, user, "2026-08-10")
	h.pusher.occupied = true
	r := h.post(t, user, "/api/"+user+"/plan/sessions/2026-08-10/0/push", h.bearer(t, user))
	if r.Code != http.StatusConflict || len(h.pusher.deleteCalls) != 0 || h.pusher.runCalls != 0 {
		t.Fatalf("code=%d deletes=%d pushes=%d", r.Code, len(h.pusher.deleteCalls), h.pusher.runCalls)
	}
}

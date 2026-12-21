package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

const (
	rollingTestJobID  = "11111111-2222-3333-4444-555555555501"
	rollingTestUserID = "d31c2cbc-c3f5-4a10-92d0-73fa3281a101"
	rollingTestMaster = "937f592a-9354-4ee4-8a5c-5b2593511001"
	rollingFullGuard  = `"expected_inputs":"rolling/1:test","mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","claim_attempt":1,"expected_day":"2030-02-23","expected_master_revision":3,`
)

type fakeRollingJobGetter struct{ jobs map[string]*job.Job }

func (f fakeRollingJobGetter) Get(_ context.Context, jobID string) (*job.Job, error) {
	if found, ok := f.jobs[jobID]; ok {
		return found, nil
	}
	return nil, &job.ErrNotFound{Key: jobID}
}

func (f *fakeWeeklyPlanStore) ApplyRollingWeeklyPlans(
	ctx context.Context, userID string, items []storage.WeeklyPlanBatchItem, masterPlanID string, guard storage.RollingPublishGuard,
) ([]storage.WeeklyPlanBatchResult, error) {
	f.rollingGuard = &guard
	if f.rollingErr != nil {
		return nil, f.rollingErr
	}
	inserts := append([]storage.WeeklyPlanBatchItem(nil), items...)
	for index := range inserts {
		inserts[index].Replacement = nil
	}
	return f.ApplyStructuredWeeklyPlansBatch(ctx, userID, inserts, masterPlanID)
}

func newRollingBatchHarness(t *testing.T, jobs map[string]*job.Job) *weeklyPlanHarness {
	t.Helper()
	h := newWeeklyPlanHarness(t)
	verifier, err := NewJWTVerifierFromKeyWithAdmin(&h.key.PublicKey, testIssuer, testAudience, testAdminAudience)
	if err != nil {
		t.Fatalf("admin verifier: %v", err)
	}
	h.svc = NewService(Config{
		Auth:            NewAuthenticator(testToken, verifier),
		WeeklyPlanStore: h.store,
		Jobs:            fakeRollingJobGetter{jobs: jobs},
	})
	return h
}

func rollingTargetScope(day, target string, revision int64) string {
	return fmt.Sprintf(`{"protocol":1,"kind":"target_only","origin":"chat","day":%q,"master_row_id":"row","master_revision":%d,"start_week":9,"end_week":9,"earliest_date":%q,"week_starts":[%q],"targets":[%q],"omittable":[]}`,
		day, revision, target, target, target)
}

func rollingBlockScope() string {
	return `{"protocol":1,"kind":"block","origin":"scan","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07","2030-01-14"],"omittable":["2030-01-07"]}`
}

func rollingJob(scope string, mutate func(*job.Job)) *job.Job {
	stored := &job.Job{
		ID:        rollingTestJobID,
		UserID:    rollingTestUserID,
		Type:      "generate_rolling_block",
		Status:    job.StatusRunning,
		InputJSON: `{"request_id":"req-01","master_plan_id":"` + rollingTestMaster + `","as_of":"2030-02-23T12:00:00Z","scope":` + scope + `}`,
		Attempts:  1,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if mutate != nil {
		mutate(stored)
	}
	return stored
}

func rollingHarnessFor(t *testing.T, stored *job.Job) *weeklyPlanHarness {
	t.Helper()
	jobs := map[string]*job.Job{}
	if stored != nil {
		jobs[stored.ID] = stored
	}
	return newRollingBatchHarness(t, jobs)
}

func rollingBatchBody(guard, master string, weekNames ...string) string {
	weeks := make([]string, 0, len(weekNames))
	for _, weekName := range weekNames {
		raw, _ := json.Marshal(rollingWeeklyPlanDoc(weekName))
		weeks = append(weeks, string(raw))
	}
	field := "weeks"
	if strings.Contains(guard, `"mode":"insert_only"`) {
		field = "rolling_weeks"
	}
	return fmt.Sprintf(`{%s"master_plan_id":%q,%q:[%s]}`, guard, master, field, strings.Join(weeks, ","))
}

func rollingPost(h *weeklyPlanHarness, body string) *httptest.ResponseRecorder {
	return h.doBody(http.MethodPost, "/api/internal/users/"+rollingTestUserID+"/plan/weeks/batch-apply", internalHdr(), strings.NewReader(body))
}

func assertRollingRejected(t *testing.T, name string, resp *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if resp.Code != status || !strings.Contains(resp.Body.String(), `"error":"`+code+`"`) {
		t.Fatalf("%s: status=%d body=%s", name, resp.Code, resp.Body.String())
	}
}

func TestInternalBatchApplyInsertOnlyRequiresGuardFields(t *testing.T) {
	h := newRollingBatchHarness(t, nil)
	cases := map[string]string{
		"missing job":       `"mode":"insert_only","protocol":1,"expected_day":"2030-02-23","expected_master_revision":3,`,
		"missing day":       `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","claim_attempt":1,"expected_master_revision":3,`,
		"missing claim":     `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","expected_day":"2030-02-23","expected_master_revision":3,`,
		"zero claim":        `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","claim_attempt":0,"expected_day":"2030-02-23","expected_master_revision":3,`,
		"missing revision":  `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","expected_day":"2030-02-23",`,
		"future protocol":   `"mode":"insert_only","protocol":2,"job_id":"` + rollingTestJobID + `","expected_day":"2030-02-23","expected_master_revision":3,`,
		"missing protocol":  `"mode":"insert_only","job_id":"` + rollingTestJobID + `","expected_day":"2030-02-23","expected_master_revision":3,`,
		"malformed day":     `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","expected_day":"2030-2-23","expected_master_revision":3,`,
		"negative revision": `"mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","expected_day":"2030-02-23","expected_master_revision":-1,`,
	}
	for name, guard := range cases {
		assertRollingRejected(t, name, rollingPost(h, rollingBatchBody(guard, rollingTestMaster, "2030-02-25_03-03")), http.StatusBadRequest, "rolling_guard_required")
	}
	assertRollingRejected(t, "unknown mode", rollingPost(h, rollingBatchBody(`"mode":"replace_all",`, rollingTestMaster, "2030-02-25_03-03")), http.StatusBadRequest, "invalid request body")
	if len(h.store.plans) != 0 {
		t.Fatalf("weeks leaked: %+v", h.store.plans)
	}
}

func TestInternalBatchApplyInsertOnlyRejectsUntrustedJob(t *testing.T) {
	mismatches := map[string]*job.Job{
		"absent job": nil,
		"other user": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) {
			j.UserID = "d31c2cbc-c3f5-4a10-92d0-73fa3281a102"
		}),
		"other type": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) { j.Type = "generate_master_plan" }),
		"not running": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) {
			j.Status = job.StatusQueued
		}),
		"finished": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) { j.Status = job.StatusDone }),
		"superseded claim": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) {
			j.Attempts = 2
		}),
		"no master plan": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) {
			j.InputJSON = strings.Replace(j.InputJSON, `"master_plan_id":"`+rollingTestMaster+`",`, "", 1)
		}),
		"other master plan": rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), func(j *job.Job) {
			j.InputJSON = strings.Replace(j.InputJSON, rollingTestMaster, "937f592a-9354-4ee4-8a5c-5b2593511002", 1)
		}),
	}
	for name, stored := range mismatches {
		h := rollingHarnessFor(t, stored)
		assertRollingRejected(t, name, rollingPost(h, rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), http.StatusConflict, "rolling_job_mismatch")
		if len(h.store.plans) != 0 {
			t.Fatalf("%s: weeks leaked: %+v", name, h.store.plans)
		}
	}

	reclaimed := rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil)
	reclaimed.Attempts = 2
	h := rollingHarnessFor(t, reclaimed)
	currentClaim := strings.Replace(rollingFullGuard, `"claim_attempt":1`, `"claim_attempt":2`, 1)
	if resp := rollingPost(h, rollingBatchBody(currentClaim, rollingTestMaster, "2030-02-25_03-03")); resp.Code != http.StatusCreated {
		t.Fatalf("current claim status=%d body=%s", resp.Code, resp.Body.String())
	}
}

func TestInternalBatchApplyInsertOnlyRejectsScopesTheContractRejects(t *testing.T) {
	target := rollingTargetScope("2030-02-23", "2030-02-25", 3)
	rejected := []string{
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-08","2030-01-14"],"targets":["2030-01-07","2030-01-14"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-14","2030-01-14"],"targets":["2030-01-14"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-14","2030-01-07"],"targets":["2030-01-14"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-19","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-20","week_starts":["2030-01-07","2030-01-21"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":[],"targets":[],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":0,"end_week":2,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-21"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07","2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":["2030-01-14"]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-11","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-25","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-12-30","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"cron","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		`{"protocol":1,"kind":"block","origin":"chat","day":"2030-02-30","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07"],"omittable":[]}`,
		strings.Replace(target, `"week_starts":["2030-02-25"],"targets":["2030-02-25"]`, `"week_starts":["2030-02-25","2030-03-04"],"targets":["2030-02-25"],"end_week":10`, 1),
		strings.Replace(target, `"targets":["2030-02-25"]`, `"targets":[]`, 1),
		strings.Replace(target, `"omittable":[]`, `"omittable":["2030-02-25"]`, 1),
		strings.Replace(target, `"earliest_date":"2030-02-25"`, `"earliest_date":"2030-02-26"`, 1),
		strings.Replace(target, `"origin":"chat"`, `"origin":"scan"`, 1),
		strings.Replace(target, `"protocol":1`, `"protocol":2`, 1),
		strings.Replace(target, `"master_row_id":"row","master_revision":3`, `"master_row_id":"row","master_revision":-1`, 1),
		strings.Replace(target, `"master_row_id":"row","master_revision":3`, `"master_row_id":"row","master_revision":null`, 1),
		strings.Replace(target, `"master_row_id":"row","master_revision":3`, `"master_row_id":"row","master_revision":1.5`, 1),
		strings.Replace(target, `"kind":"target_only","origin":"chat","day":"2030-02-23","master_row_id":"row","master_revision":3,"start_week":9,"end_week":9,"earliest_date":"2030-02-25","week_starts":["2030-02-25"],"targets":["2030-02-25"],"omittable":[]`, `"kind":"block","origin":"chat","day":"2030-02-16","master_row_id":"row","master_revision":3,"start_week":9,"end_week":9,"earliest_date":"2030-02-25","week_starts":["2030-02-25"],"targets":["2030-02-25"],"omittable":[]`, 1),
		strings.Replace(target, `"day":"2030-02-23"`, `"day":"2030-02-25"`, 1),
		strings.Replace(target, `"day":"2030-02-23"`, `"day":"2030-02-16"`, 1),
		strings.Replace(target, `"week_starts":["2030-02-25"]`, `"week_starts":["2030-02-25",1]`, 1),
	}
	for index, scope := range rejected {
		h := rollingHarnessFor(t, rollingJob(scope, nil))
		assertRollingRejected(t, fmt.Sprintf("scope %d", index), rollingPost(h, rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), http.StatusConflict, "rolling_scope_violation")
		if len(h.store.plans) != 0 {
			t.Fatalf("scope %d: weeks leaked: %+v", index, h.store.plans)
		}
	}

	withoutScope := rollingJob(target, func(j *job.Job) {
		j.InputJSON = `{"request_id":"req-01","master_plan_id":"` + rollingTestMaster + `"}`
	})
	assertRollingRejected(t, "legacy job without scope", rollingPost(rollingHarnessFor(t, withoutScope), rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), http.StatusConflict, "rolling_scope_violation")
	unknownField := rollingJob(strings.Replace(target, `"omittable":[]`, `"omittable":[],"spoof":true`, 1), nil)
	assertRollingRejected(t, "unknown scope field", rollingPost(rollingHarnessFor(t, unknownField), rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), http.StatusConflict, "rolling_scope_violation")
}

func TestInternalBatchApplyInsertOnlyRejectsWritesOutsideScope(t *testing.T) {
	h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
	violations := map[string]string{
		"other week":       rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-03-04_03-10"),
		"two weeks":        rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03", "2030-03-04_03-10"),
		"stale day":        rollingBatchBody(strings.Replace(rollingFullGuard, "2030-02-23", "2030-02-22", 1), rollingTestMaster, "2030-02-25_03-03"),
		"stale revision":   rollingBatchBody(strings.Replace(rollingFullGuard, `"expected_master_revision":3`, `"expected_master_revision":4`, 1), rollingTestMaster, "2030-02-25_03-03"),
		"other master":     rollingBatchBody(rollingFullGuard, "937f592a-9354-4ee4-8a5c-5b2593511002", "2030-02-25_03-03"),
		"bad boundary day": rollingBatchBody(rollingFullGuard+`"boundary":[{"week_start":"2030-02-3"}]`, rollingTestMaster, "2030-02-25_03-03"),
	}
	codes := map[string]string{
		"other master":     "rolling_job_mismatch",
		"bad boundary day": "invalid request body",
	}
	statuses := map[string]int{"bad boundary day": http.StatusBadRequest}
	for name, body := range violations {
		code, bounded := codes[name]
		if !bounded {
			code = "rolling_scope_violation"
		}
		status, bounded := statuses[name]
		if !bounded {
			status = http.StatusConflict
		}
		assertRollingRejected(t, name, rollingPost(h, body), status, code)
	}
	if len(h.store.plans) != 0 {
		t.Fatalf("weeks leaked: %+v", h.store.plans)
	}

	blockGuard := strings.Replace(rollingFullGuard, "2030-02-23", "2030-01-12", 1)
	for _, weeks := range [][]string{{"2030-01-14_01-20"}, {"2030-01-07_01-13", "2030-01-14_01-20"}} {
		h = rollingHarnessFor(t, rollingJob(rollingBlockScope(), nil))
		body := rollingBatchBody(blockGuard, rollingTestMaster, weeks...)
		if len(weeks) > 1 {
			assertRollingRejected(t, "elapsed session", rollingPost(h, body), http.StatusConflict, "rolling_scope_violation")
			doc := rollingWeeklyPlanDoc(weeks[0])
			session := doc["sessions"].([]any)[0].(map[string]any)
			session["date"] = "2030-01-13"
			doc["sessions"] = []any{session}
			raw, _ := json.Marshal(doc)
			orig, _ := json.Marshal(rollingWeeklyPlanDoc(weeks[0]))
			body = strings.Replace(body, string(orig), string(raw), 1)
		}
		resp := rollingPost(h, body)
		if resp.Code != http.StatusCreated || len(h.store.plans[rollingTestUserID]) != len(weeks) {
			t.Fatalf("block scope weeks=%v status=%d body=%s", weeks, resp.Code, resp.Body.String())
		}
	}
	assertRollingRejected(t, "block beyond window", rollingPost(h, rollingBatchBody(blockGuard, rollingTestMaster, "2030-01-21_01-27")), http.StatusConflict, "rolling_scope_violation")
}

func TestInternalBatchApplyInsertOnlyAppliesTargetWeekAndEchoesHandshake(t *testing.T) {
	h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
	raw, _ := json.Marshal(rollingWeeklyPlanDoc("2030-02-25_03-03"))
	body := fmt.Sprintf(`{%s"master_plan_id":%q,"rolling_weeks":[%s],"boundary":[{"week_start":"2030-02-18","plan_id":"plan-boundary","revision":2}]}`,
		rollingFullGuard, rollingTestMaster, raw)

	resp := rollingPost(h, body)
	if resp.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var applied batchApplyWeeklyPlansResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &applied); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if applied.Mode != "insert_only" || applied.Protocol != 1 || len(applied.WeekStarts) != 1 || applied.WeekStarts[0] != "2030-02-25" {
		t.Fatalf("handshake=%+v", applied)
	}
	if len(applied.Results) != 1 || applied.Results[0].PlanID == "" || applied.Results[0].Revision != 1 || applied.Results[0].Replaced {
		t.Fatalf("results=%+v", applied.Results)
	}
	guard := h.store.rollingGuard
	if guard == nil || guard.ExpectedDay != "2030-02-23" || guard.ExpectedMasterRevision == nil || *guard.ExpectedMasterRevision != 3 {
		t.Fatalf("guard=%+v", guard)
	}
	if len(guard.Boundary) != 1 || guard.Boundary[0].WeekStart != "2030-02-18" || guard.Boundary[0].PlanID != "plan-boundary" || guard.Boundary[0].Revision != 2 {
		t.Fatalf("boundary=%+v", guard.Boundary)
	}

	list := h.do(http.MethodGet, "/api/internal/users/"+rollingTestUserID+"/plan/weeks?master_plan_id="+rollingTestMaster, internalHdr())
	var listed listInternalWeeksResponse
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || list.Code != http.StatusOK {
		t.Fatalf("list status=%d err=%v", list.Code, err)
	}
	if listed.Protocol != 1 || !listed.InsertOnlySupported || len(listed.Weeks) != 1 || listed.Weeks[0].PlanID != applied.Results[0].PlanID || listed.Weeks[0].WeekStart != "2030-02-25" {
		t.Fatalf("listed=%+v", listed)
	}
}

func TestInternalBatchApplyInsertOnlyLeavesExistingWeekUntouched(t *testing.T) {
	h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
	first := rollingPost(h, rollingBatchBody(`"mode":"replace",`, rollingTestMaster, "2030-02-25_03-03"))
	if first.Code != http.StatusCreated {
		t.Fatalf("seed status=%d body=%s", first.Code, first.Body.String())
	}
	resp := rollingPost(h, rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03"))
	var existing weeklyPlanExistsResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &existing); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rows := h.store.plans[rollingTestUserID]
	if resp.Code != http.StatusConflict || existing.Error != "weekly_plan_exists" || existing.Mode != "insert_only" || existing.WeekStart != "2030-02-25" || existing.PlanID != rows[0].PlanID || existing.Revision != 1 {
		t.Fatalf("status=%d body=%s rows=%+v", resp.Code, resp.Body.String(), rows)
	}
	if len(rows) != 1 || rows[0].Revision != 1 || h.store.rollingGuard != nil {
		t.Fatalf("existing week changed: %+v guard=%+v", rows, h.store.rollingGuard)
	}
}

func TestInternalBatchApplyInsertOnlyMapsGuardConflicts(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"day changed", storage.ErrWeeklyPlanDayChanged, "rolling_day_changed"},
		{"boundary changed", storage.ErrWeeklyPlanBoundaryChanged, "rolling_state_changed"},
		{"injury active", storage.ErrRollingInjuryStateActive, "rolling_state_changed"},
		{"revision advanced", storage.ErrMasterPlanRevisionChanged, "weekly_plan_changed"},
		{"season switched", storage.ErrMasterPlanConflict, "weekly_plan_changed"},
		{"week inserted concurrently", storage.ErrWeeklyPlanExists, "weekly_plan_exists"},
		{"other plan won the week", storage.ErrWeeklyPlanMasterPlanConflict, "weekly_plan_master_plan_conflict"},
		{"content invalid", storage.ErrWeeklyPlanInvalidBatch, "invalid_content"},
	}
	for _, testCase := range cases {
		h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
		h.store.rollingErr = testCase.err
		status := http.StatusConflict
		if testCase.code == "invalid_content" {
			status = http.StatusUnprocessableEntity
		}
		assertRollingRejected(t, testCase.name, rollingPost(h, rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), status, testCase.code)
		if h.store.rollingGuard == nil {
			t.Fatalf("%s: guard was not forwarded to storage", testCase.name)
		}
	}
}

func TestInternalBatchApplyInsertOnlyUnavailableWithoutJobStore(t *testing.T) {
	h := newWeeklyPlanHarness(t)
	assertRollingRejected(t, "no job store", rollingPost(h, rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03")), http.StatusConflict, "rolling_guard_unsupported")
	list := h.do(http.MethodGet, "/api/internal/users/"+rollingTestUserID+"/plan/weeks?master_plan_id="+rollingTestMaster, internalHdr())
	var listed listInternalWeeksResponse
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || listed.InsertOnlySupported {
		t.Fatalf("handshake without job store: %s err=%v", list.Body.String(), err)
	}
}

func TestInternalBatchApplyExplicitReplaceModeKeepsReplacement(t *testing.T) {
	h := newWeeklyPlanHarness(t)
	for attempt := 1; attempt <= 2; attempt++ {
		resp := rollingPost(h, rollingBatchBody(`"mode":"replace",`, rollingTestMaster, "2030-02-25_03-03"))
		if resp.Code != http.StatusCreated {
			t.Fatalf("attempt %d status=%d body=%s", attempt, resp.Code, resp.Body.String())
		}
		var applied batchApplyWeeklyPlansResponse
		if err := json.Unmarshal(resp.Body.Bytes(), &applied); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if applied.Mode != "replace" || applied.Protocol != 0 || applied.Results[0].Revision != int64(attempt) || applied.Results[0].Replaced != (attempt == 2) {
			t.Fatalf("attempt %d applied=%+v", attempt, applied)
		}
	}
}

func TestInternalBatchApplyInsertOnlyRejectsInvalidWeekBeforeWriting(t *testing.T) {
	h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
	malformed := `{"master_plan_id":"` + rollingTestMaster + `","mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","claim_attempt":1,"expected_day":"2030-02-23","expected_master_revision":3,"rolling_weeks":[{"week_name":"2030-02-26_03-04"}]}`
	assertRollingRejected(t, "malformed week", rollingPost(h, malformed), http.StatusUnprocessableEntity, "invalid_content")
	empty := `{"master_plan_id":"` + rollingTestMaster + `","mode":"insert_only","protocol":1,"job_id":"` + rollingTestJobID + `","claim_attempt":1,"expected_day":"2030-02-23","expected_master_revision":3,"rolling_weeks":[]}`
	assertRollingRejected(t, "empty weeks", rollingPost(h, empty), http.StatusBadRequest, "empty_weeks")
	duplicated := rollingBatchBody(rollingFullGuard, rollingTestMaster, "2030-02-25_03-03", "2030-02-25_03-03")
	assertRollingRejected(t, "duplicated week", rollingPost(h, duplicated), http.StatusConflict, "rolling_scope_violation")
	block := rollingHarnessFor(t, rollingJob(rollingBlockScope(), nil))
	assertRollingRejected(t, "duplicated block week", rollingPost(block, rollingBatchBody(strings.Replace(rollingFullGuard, "2030-02-23", "2030-01-12", 1), rollingTestMaster, "2030-01-14_01-20", "2030-01-14_01-20")), http.StatusUnprocessableEntity, "duplicate_week")
	if len(h.store.plans) != 0 || len(block.store.plans) != 0 {
		t.Fatalf("weeks leaked: %+v %+v", h.store.plans, block.store.plans)
	}
}

func TestRollingGuardCannotFallBackToReplace(t *testing.T) {
	for _, mode := range []string{"", `"mode":"replace",`} {
		h := rollingHarnessFor(t, rollingJob(rollingTargetScope("2030-02-23", "2030-02-25", 3), nil))
		body := rollingBatchBody(strings.Replace(rollingFullGuard, `"mode":"insert_only",`, mode, 1), rollingTestMaster, "2030-02-25_03-03")
		resp := rollingPost(h, body)
		if resp.Code < 400 || len(h.store.plans) != 0 {
			t.Fatalf("mode %q can replace: %d", mode, resp.Code)
		}
	}
}

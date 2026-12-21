package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

const unclaimedScopedInput = `{"request_id":"req-01","master_plan_id":"937f592a-9354-4ee4-8a5c-5b2593511001","scope":{"protocol":1,"kind":"target_only","origin":"chat","day":"2030-02-23","master_row_id":"row","master_revision":3,"start_week":9,"end_week":9,"earliest_date":"2030-02-25","week_starts":["2030-02-25"],"targets":["2030-02-25"],"omittable":[]}}`

func seedUnclaimed(t *testing.T, h *harness, rows ...*job.Job) {
	t.Helper()
	for _, row := range rows {
		if err := h.jobs.Create(t.Context(), row); err != nil {
			t.Fatalf("seed %s: %v", row.ID, err)
		}
	}
}

func unclaimedState(t *testing.T, h *harness, id string) *job.Job {
	t.Helper()
	stored, err := h.jobs.Get(t.Context(), id)
	if err != nil || stored == nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return stored
}

func TestFailUnclaimedQueuedJobsClosesOnlyScopedRollingRequests(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	old := now.Add(-30 * time.Minute)
	seedUnclaimed(t, h,
		&job.Job{ID: "unclaimed-published", UserID: "u-1", Type: job.RollingJobType, Status: job.StatusQueued, Stage: job.StagePublished, InputJSON: unclaimedScopedInput, IdempotencyKey: "rolling:u-1:m:9:20300223", CreatedAt: old, UpdatedAt: old},
		&job.Job{ID: "unclaimed-orphan", UserID: "u-1", Type: job.RollingJobType, Status: job.StatusQueued, InputJSON: unclaimedScopedInput, IdempotencyKey: "rolling:u-1:m:9:20300224", CreatedAt: old, UpdatedAt: old},
		&job.Job{ID: "unclaimed-retry", UserID: "u-1", Type: job.RollingJobType, Status: job.StatusQueued, InputJSON: unclaimedScopedInput, IdempotencyKey: "rolling:u-1:m:9:20300225:retry", CreatedAt: old, UpdatedAt: old},
		&job.Job{ID: "unclaimed-legacy", UserID: "u-1", Type: job.RollingJobType, Status: job.StatusQueued, InputJSON: `{"request_id":"req-01"}`, CreatedAt: old, UpdatedAt: old},
		&job.Job{ID: "unclaimed-recent", UserID: "u-1", Type: job.RollingJobType, Status: job.StatusQueued, InputJSON: unclaimedScopedInput, IdempotencyKey: "rolling:u-1:m:9:20300226", CreatedAt: now.Add(-time.Minute), UpdatedAt: now},
		&job.Job{ID: "unclaimed-other", UserID: "u-1", Type: "generate_master_plan", Status: job.StatusQueued, InputJSON: unclaimedScopedInput, IdempotencyKey: "master:u-1:1", CreatedAt: old, UpdatedAt: old},
	)

	body := `{"older_than":"` + now.Add(-15*time.Minute).Format(time.RFC3339) + `"}`
	resp := h.do(http.MethodPost, "/api/internal/jobs/unclaimed", body, internalHdr())
	if resp.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", resp.Code, resp.Body.String())
	}
	var out struct {
		Failed int64 `json:"failed"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Failed != 1 {
		t.Fatalf("failed = %d, want 1", out.Failed)
	}
	closed := unclaimedState(t, h, "unclaimed-orphan")
	if closed.Status != job.StatusFailed || closed.ErrorCode != job.RollingQueueUnclaimedCode {
		t.Fatalf("orphan after = %+v", closed)
	}
	for _, id := range []string{"unclaimed-published", "unclaimed-retry", "unclaimed-legacy", "unclaimed-recent", "unclaimed-other"} {
		if kept := unclaimedState(t, h, id); kept.Status != job.StatusQueued || kept.ErrorCode != "" {
			t.Fatalf("%s after = %+v, want still queued", id, kept)
		}
	}
}

func TestFailUnclaimedQueuedJobsRejectsMalformedAndForeignCallers(t *testing.T) {
	h := newPipelineAdminHarness(t)
	for _, body := range []string{`{}`, `{"older_than":"not-a-time"}`, `{"older_than":20300223}`} {
		if resp := h.do(http.MethodPost, "/api/internal/jobs/unclaimed", body, internalHdr()); resp.Code != http.StatusBadRequest {
			t.Fatalf("body %s code = %d, want 400 (%s)", body, resp.Code, resp.Body.String())
		}
	}
	body := `{"older_than":"2030-02-23T12:00:00Z"}`
	if resp := h.do(http.MethodPost, "/api/internal/jobs/unclaimed", body, h.bearerWithClaims(t, "u-1", testAudience, "")); resp.Code != http.StatusForbidden {
		t.Fatalf("user code = %d, want 403 (%s)", resp.Code, resp.Body.String())
	}
	admin := h.bearerWithClaims(t, "admin-1", testAdminAudience, "admin")
	if resp := h.do(http.MethodPost, "/api/internal/jobs/unclaimed", body, admin); resp.Code != http.StatusForbidden {
		t.Fatalf("admin code = %d, want 403 (%s)", resp.Code, resp.Body.String())
	}
}

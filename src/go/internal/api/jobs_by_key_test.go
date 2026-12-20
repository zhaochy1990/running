package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/zhaochy1990/stride/internal/job"
)

func TestInternalJobLookupByKey(t *testing.T) {
	h := newHarness(t)
	stored := &job.Job{ID: "11111111-1111-4111-8111-111111111114", UserID: "u-1", Type: "generate_rolling_block", Status: job.StatusQueued, IdempotencyKey: "rolling:u-1:m-1:7:20300223", InputJSON: `{"request_id":"r"}`}
	if err := h.jobs.Create(t.Context(), stored); err != nil {
		t.Fatalf("seed: %v", err)
	}
	path := "/api/internal/jobs/by-key?" + url.Values{"user_id": {"u-1"}, "idempotency_key": {stored.IdempotencyKey}}.Encode()
	resp := h.do(http.MethodGet, path, "", internalHdr())
	if resp.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", resp.Code, resp.Body.String())
	}
	var out jobStateResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil || out.JobID != stored.ID {
		t.Fatalf("response = %+v err=%v", out, err)
	}
	if resp := h.do(http.MethodGet, "/api/internal/jobs/by-key?user_id=u-1&idempotency_key=rolling:u-1:m-1:8:20300302", "", internalHdr()); resp.Code != http.StatusNotFound {
		t.Fatalf("missing key code = %d, want 404 (%s)", resp.Code, resp.Body.String())
	}
	if resp := h.do(http.MethodGet, "/api/internal/jobs/by-key?user_id=u-2&idempotency_key="+stored.IdempotencyKey, "", internalHdr()); resp.Code != http.StatusNotFound {
		t.Fatalf("foreign user code = %d, want 404 (%s)", resp.Code, resp.Body.String())
	}
	for _, query := range []string{"", "?user_id=u-1", "?idempotency_key=k"} {
		if resp := h.do(http.MethodGet, "/api/internal/jobs/by-key"+query, "", internalHdr()); resp.Code != http.StatusBadRequest {
			t.Fatalf("query %q code = %d, want 400", query, resp.Code)
		}
	}
}

func TestInternalJobLookupByKeyRequiresInternalTier(t *testing.T) {
	h := newPipelineAdminHarness(t)
	if resp := h.do(http.MethodGet, "/api/internal/jobs/by-key?user_id=u-1&idempotency_key=k", "", h.bearerWithClaims(t, "u-1", testAudience, "")); resp.Code != http.StatusForbidden {
		t.Fatalf("user code = %d, want 403 (%s)", resp.Code, resp.Body.String())
	}
}

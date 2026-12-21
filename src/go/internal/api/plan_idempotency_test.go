package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestPublicJobCreationRejectsPlanSystemIdempotencyKeys(t *testing.T) {
	h := newHarness(t)
	userID := "3c9b7b0e-6a3d-4a68-9d6f-0f2f4c1f2a61"
	token := h.userToken(t, userID)
	keys := []string{
		"rolling:" + userID + ":11111111-2222-3333-4444-555555555555:7:20300223",
		"ROLLING:target:" + userID + ":11111111-2222-3333-4444-555555555555:3:20300302:20300223",
		"ｒｏｌｌｉｎｇ:" + userID,
		"adjust:" + userID + ":2026-08-17:20260824",
		"maintenance:" + userID + ":2026-08-17:20260824",
	}
	for _, key := range keys {
		headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": key}
		response := h.do(http.MethodPost, "/jobs", `{"type":"watch_sync"}`, headers)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("key %q returned %d, want 400: %s", key, response.Code, response.Body.String())
		}
		var result errorResponse
		mustJSON(t, response, &result)
		if result.Error != reservedIdempotencyKeyError {
			t.Fatalf("key %q returned unexpected error %q", key, result.Error)
		}
	}
	if len(h.jobs.byID) > 0 {
		t.Fatal("plan-system keys created jobs")
	}

	for index, key := range keys {
		body := fmt.Sprintf(`{"job_id":"%s","user_id":"%s","job_type":"generate_rolling_block","idempotency_key":%q,"input_json":"{}"}`,
			uuid.NewString(), userID, key)
		response := h.do(http.MethodPost, "/api/internal/jobs", body, internalHdr())
		if response.Code != http.StatusCreated {
			t.Fatalf("internal create rejected plan-system key %q (index %d): %d %s", key, index, response.Code, response.Body.String())
		}
	}
}

func TestPublicJobCreationStillAcceptsAnOrdinaryIdempotencyKey(t *testing.T) {
	h := newHarness(t)
	userID := "b48b4f4d-2c3e-4a9d-8a11-9a1f0b6c7f52"
	token := h.userToken(t, userID)
	headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "daily-manual-sync:1"}
	first := h.do(http.MethodPost, "/jobs", `{"type":"watch_sync"}`, headers)
	if first.Code != http.StatusAccepted {
		t.Fatalf("initial request returned %d, want 202: %s", first.Code, first.Body.String())
	}
	replay := h.do(http.MethodPost, "/jobs", `{"type":"watch_sync"}`, headers)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay returned %d, want 200: %s", replay.Code, replay.Body.String())
	}
}

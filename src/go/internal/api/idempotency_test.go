package api

import (
	"fmt"
	"net/http"
	"testing"
)

func TestManualStartsRejectReservedIdempotencyKeys(t *testing.T) {
	h := newHarness(t)
	const userID = "7f0ad7c2-799f-4e55-9650-52e43761a91c"
	token := h.userToken(t, userID)
	for _, tt := range []struct {
		name     string
		path     string
		body     string
		keys     []string
		bodyKey  bool
		internal bool
	}{
		{
			name: "pipelines",
			path: "/pipelines",
			body: `{"name":"onboarding"}`,
			keys: []string{"onboarding_initial_sync:1", "PIPELINE-CHILD:run", "onbóarding_initial_sync:1"},
		},
		{
			name:     "sync",
			path:     "/api/" + userID + "/sync",
			body:     `{"mode":"incremental"}`,
			keys:     []string{"onboarding_initial_sync:1", "pipeline-child:run"},
			internal: true,
		},
		{
			name: "jobs",
			path: "/jobs",
			body: `{"type":"watch_sync"}`,
			keys: []string{"pipeline:run:0:0:1", "onbsync:session", "onbhist:session", "ＰＩＰＥＬＩＮＥ：run"},
		},
		{
			name:     "internal jobs",
			path:     "/api/internal/jobs",
			body:     `{"job_id":"50683e0f-762b-4a6e-b304-68e8f0398edb","job_type":"coach_plan","idempotency_key":%q}`,
			keys:     []string{"pipeline:run:0:0:1"},
			bodyKey:  true,
			internal: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, key := range tt.keys {
				headers := map[string]string{"Authorization": "Bearer " + token}
				if tt.internal {
					headers = internalHdr()
				}
				body := tt.body
				if tt.bodyKey {
					body = fmt.Sprintf(body, key)
				} else {
					headers["Idempotency-Key"] = key
				}
				response := h.do(http.MethodPost, tt.path, body, headers)
				if response.Code != http.StatusBadRequest {
					t.Fatalf("key %q returned %d, want 400: %s", key, response.Code, response.Body.String())
				}
				var result errorResponse
				mustJSON(t, response, &result)
				if result.Error != reservedIdempotencyKeyError {
					t.Fatalf("key %q returned unexpected error %q", key, result.Error)
				}
			}
		})
	}
	if len(h.runs.byID) > 0 || len(h.jobs.byID) > 0 {
		t.Fatal("reserved keys created runs or jobs")
	}
}

func TestManualPipelineOrdinaryIdempotencyKeyReplaysExistingRun(t *testing.T) {
	h := newHarness(t)
	token := h.userToken(t, "manual-pipeline-user")
	headers := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": "daily-pipeline:manual"}
	const body = `{"name":"onboarding"}`
	first := h.do(http.MethodPost, "/pipelines", body, headers)
	if first.Code != http.StatusAccepted {
		t.Fatalf("initial request returned %d, want 202: %s", first.Code, first.Body.String())
	}
	replay := h.do(http.MethodPost, "/pipelines", body, headers)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay returned %d, want 200: %s", replay.Code, replay.Body.String())
	}
	var started, deduplicated startPipelineResponse
	mustJSON(t, first, &started)
	mustJSON(t, replay, &deduplicated)
	if deduplicated.RunID != started.RunID || !deduplicated.Deduplicated || len(h.runs.byID) != 1 {
		t.Fatalf("unexpected replay result: %+v, original run: %+v", deduplicated, started)
	}
}

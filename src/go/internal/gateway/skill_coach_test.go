package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestCoachCallTaggedWithPublishedSkill(t *testing.T) {
	ctx := context.Background()
	store := gatewayTestDatabase(t)
	must(t, store.AutoMigrateGateway(ctx))

	user := uuid.NewString()
	database := gatewayTestDatabase(t)
	must(t, database.AutoMigrateWatch(ctx))
	date := time.Date(2026, time.January, 1, 16, 1, 0, 0, time.UTC)
	must(t, database.UpsertActivity(ctx, &storage.Activity{
		UserID: user, LabelID: "label", SportType: 100, Date: date, SyncedAt: date, Provider: "coros",
	}, nil, nil, nil))
	t.Setenv("GATEWAY_SKILL_COACH_TEST", "t")
	upstream := httptest.NewServer(api.NewService(api.Config{Auth: api.NewAuthenticator("t", nil), ActivityStore: database}).Router())
	t.Cleanup(upstream.Close)

	service, err := New(store, Config{
		Sources:     SourcePolicy{"testing": {upstream.URL: {"GATEWAY_SKILL_COACH_TEST"}}},
		CoachSource: "testing", CoachToken: "coach",
		CoachVersions: map[string]uint64{"get_activity_details": 1, "set_activity_feel": 1},
	})
	must(t, err)
	router := service.Router(func(*gin.Context) {}, func(*gin.Context) string { return "operator" }, func(c *gin.Context) { c.Status(200) })
	call := func(method, path, auth string, payload any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(t, err)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		if auth == "coach" {
			req.Header.Set("X-Gateway-Token", "coach")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		equal(t, status, rec.Code, rec.Body.String())
		var body map[string]any
		must(t, json.Unmarshal(rec.Body.Bytes(), &body))
		return body
	}

	prefix := "/api/admin/coach"
	source := DataSource{Name: "Testing fixture", BaseURL: upstream.URL, CredentialRef: "GATEWAY_SKILL_COACH_TEST"}
	call("PUT", prefix+"/data-sources/testing", "admin", map[string]any{"revision": 0, "config": source}, 200)
	call("POST", prefix+"/data-sources/testing/publish", "admin", map[string]int{"revision": 1}, 200)
	templates := ToolTemplates()
	for _, id := range []string{"get_activity_details", "set_activity_feel"} {
		call("PUT", prefix+"/tools/"+id, "admin", map[string]any{"revision": 0, "config": templates[id]}, 200)
		call("POST", prefix+"/tools/"+id+"/publish", "admin", map[string]int{"revision": 1}, 200)
	}
	manifest := "name: 跑步复盘\nsummary: 复盘一次跑步\nrequired_tools:\n  - id: get_activity_details\n    version: 1\nrequired_evidence:\n  - get_activity_details\n"
	call("PUT", prefix+"/skills/run-review/draft", "admin", map[string]any{"revision": 0, "files": map[string]string{"SKILL.md": "先定位活动，再读详情。", "config.yaml": manifest}}, 200)
	published := call("POST", prefix+"/skills/run-review/publish", "admin", map[string]int{"revision": 1}, 200)
	equal(t, float64(1), published["version"])

	coachCall := func(fields map[string]any) map[string]any {
		request := map[string]any{
			"tool_id": "get_activity_details", "tool_version": 1, "context_ref": map[string]any{"user_id": user},
			"turn_id": "thread:turn", "input": map[string]any{"labelId": "label"},
		}
		for key, value := range fields {
			request[key] = value
		}
		return request
	}

	result := call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{"skill_id": "run-review", "skill_version": 1}), 200)
	equal(t, "ok", result["outcome"])
	equal(t, "run-review", result["skill_id"])
	equal(t, float64(1), result["skill_version"])
	equal(t, "testing", result["data_source_id"])
	equal(t, "thread:turn", result["turn_id"])
	audit := call("GET", prefix+"/tool-calls/"+result["call_id"].(string), "admin", nil, 200)
	equal(t, "run-review", audit["skill_id"])
	equal(t, float64(1), audit["skill_version"])
	equal(t, "coach", audit["entry_point"])

	plain := call("POST", "/internal/coach/tool-calls", "coach", coachCall(nil), 200)
	equal(t, "ok", plain["outcome"])
	equal(t, nil, plain["skill_id"])

	undeclared := call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{
		"skill_id": "run-review", "skill_version": 1, "tool_id": "set_activity_feel",
		"input": map[string]any{"labelId": "label", "feelNote": "稍累"},
	}), 403)
	equal(t, "forbidden", undeclared["outcome"])
	equal(t, nil, undeclared["output"])

	equal(t, "skill_version_not_found", call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{"skill_id": "run-review", "skill_version": 2}), 404)["error"])
	equal(t, "invalid_coach_request", call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{"skill_id": "run-review"}), 400)["error"])
	equal(t, "invalid_coach_request", call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{"skill_version": 1}), 400)["error"])
	equal(t, "invalid_coach_request", call("POST", "/internal/coach/tool-calls", "coach", coachCall(map[string]any{"skill_id": "Run Review", "skill_version": 1}), 400)["error"])

	snapshot := call("GET", "/internal/coach/skills/run-review/versions/1", "coach", nil, 200)
	equal(t, published["digest"], snapshot["digest"])
}

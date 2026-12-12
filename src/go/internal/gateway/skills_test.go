package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSkillWorkspacePublishesImmutableSnapshots(t *testing.T) {
	db := gatewayTestDatabase(t)
	must(t, db.AutoMigrateGateway(context.Background()))
	service, err := New(db, Config{CoachToken: "coach", CoachSource: "testing",
		CoachVersions: map[string]uint64{"get_daily_recovery": 1},
		Sources:       SourcePolicy{"testing": {"http://stride-api:8080": {"FIXTURE_TOKEN"}}},
	})
	must(t, err)
	router := service.Router(func(c *gin.Context) {
		if c.GetHeader("Authorization") != "Bearer administrator" {
			c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
		}
	}, func(*gin.Context) string { return "administrator" }, func(c *gin.Context) { c.Status(200) })
	call := func(method, path string, payload any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer administrator")
		req.Header.Set("X-Gateway-Token", "coach")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		equal(t, status, rec.Code, rec.Body.String())
		var data map[string]any
		must(t, json.Unmarshal(rec.Body.Bytes(), &data))
		return data
	}
	const prefix = "/api/admin/coach"
	toolPath := prefix + "/tools/get_daily_recovery"
	call("PUT", toolPath, map[string]any{"revision": 0, "config": ToolTemplates()["get_daily_recovery"]}, 200)
	call("POST", toolPath+"/publish", map[string]int{"revision": 1}, 200)
	files := map[string]string{
		"SKILL.md": "# 恢复分析",
		"config.yaml": `name: 恢复分析
summary: 从每日恢复习惯回答问题
scenarios: [训练后恢复]
required_tools:
  - id: get_daily_recovery
    version: 1
optional_tools:
  - id: get_vendor_hrv_baseline
    version: 1
required_evidence: [get_daily_recovery]
references: [references/coverage.md]
`,
		"references/coverage.md": "覆盖口径一",
	}
	path := prefix + "/skills/recovery"
	draft := map[string]any{"revision": 0, "files": files}
	call("PUT", path+"/draft", draft, 200)
	call("PUT", path+"/draft", draft, 409)
	pub := call("POST", path+"/publish", map[string]int{"revision": 1}, 200)
	equal(t, float64(1), pub["version"])
	digest, ok := pub["digest"].(string)
	equal(t, true, ok)
	equal(t, 64, len(digest))
	files["references/coverage.md"] = "更新后的覆盖口径"
	draft["revision"] = 1
	call("PUT", path+"/draft", draft, 200)
	snapshot := call("GET", "/internal/coach/skills/recovery/versions/1", nil, 200)
	equal(t, digest, snapshot["digest"])
	equal(t, []any{"训练后恢复"}, snapshot["scenarios"])
	equal(t, "覆盖口径一", snapshot["files"].(map[string]any)["references/coverage.md"])
	deps := snapshot["dependencies"].([]any)
	equal(t, true, deps[0].(map[string]any)["available"])
	equal(t, false, deps[1].(map[string]any)["available"])
	call("POST", path+"/publish", map[string]int{"revision": 1}, 409)

	files["../outside.md"] = "外部文件"
	draft["revision"] = 2
	invalidPath := call("PUT", path+"/draft", draft, 422)
	equal(t, "invalid_path", invalidPath["issues"].([]any)[0].(map[string]any)["code"])
	delete(files, "../outside.md")
	files["references/tree"], files["references/tree/entry.md"] = "文件", "树"
	collision := call("PUT", path+"/draft", draft, 422)
	equal(t, "path_conflict", collision["issues"].([]any)[0].(map[string]any)["code"])
	delete(files, "references/tree")
	delete(files, "references/tree/entry.md")
	files["config.yaml"] = strings.Replace(files["config.yaml"], "version: 1", "version: 99", 1) +
		"schemas: [schemas/output.json]\n"
	files["config.yaml"] = strings.Replace(files["config.yaml"], "required_evidence: [get_daily_recovery]", "required_evidence: [get_vendor_hrv_baseline]", 1)
	files["schemas/output.json"] = `{"$ref":"https://outside.invalid/schema.json"}`
	call("PUT", path+"/draft", draft, 200)
	invalid := call("POST", path+"/publish", map[string]int{"revision": 3}, 422)
	codes := map[string]bool{}
	for _, issue := range invalid["issues"].([]any) {
		entry := issue.(map[string]any)
		codes[entry["code"].(string)] = true
	}
	for _, code := range []string{"invalid_schema", "tool_version_unavailable", "invalid_evidence"} {
		equal(t, true, codes[code], code)
	}
}

func TestSkillTrialUsesPinnedToolAndTrustedAthlete(t *testing.T) {
	ctx := context.Background()
	db := gatewayTestDatabase(t)
	must(t, db.AutoMigrateGateway(ctx))
	const athlete = "fa887cbc-173b-495c-877b-bbf60916c756"
	const denied = "da887cbc-173b-495c-877b-bbf60916c756"
	t.Setenv("SKILL_FIXTURE_SECRET", "testing-credential")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.Contains(req.URL.Path, athlete) || req.URL.Query().Get("date_to") != "2026-12-10" {
			t.Errorf("unexpected upstream request: %s", req.URL)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(upstream.Close)

	var router http.Handler
	completed := make(chan skillTrialDelegate, 1)
	callback := func(trial skillTrialDelegate, token, arguments string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/internal/coach/skill-trials/"+trial.TrialID+"/tool-calls", strings.NewReader(arguments))
		req.Header.Set("X-Skill-Trial-Token", token)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	const correct = `{"tool_id":"get_daily_recovery","tool_version":1,"input":{"dateFrom":"2026-12-10","dateTo":"2026-12-10"}}`
	coach := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Internal-Token") != "test-trial-service" || req.URL.Path != "/api/internal/coach/skill-trials" {
			t.Error("Coach request missing internal authorization")
			w.WriteHeader(401)
			return
		}
		var trial skillTrialDelegate
		if err := json.NewDecoder(req.Body).Decode(&trial); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		completed <- trial
		if len(trial.Tools) != 1 {
			t.Errorf("received %d tools, want one", len(trial.Tools))
		}
		for _, example := range []struct {
			token  string
			input  string
			status int
		}{
			{strings.Repeat("0", 64), correct, 401},
			{trial.ToolToken, strings.Replace(correct, "version\":1", "version\":2", 1), 403},
			{trial.ToolToken, strings.Replace(correct, "get_daily_recovery", "get_vendor_hrv_baseline", 1), 403},
			{trial.ToolToken, `{"tool_id":"set_activity_feel","tool_version":1,"input":{"labelId":"test","feelNote":"试跑"}}`, 403},
			{trial.ToolToken, correct, 200},
		} {
			if res := callback(trial, example.token, example.input); res.Code != example.status {
				t.Errorf("callback status = %d, want %d (%s)", res.Code, example.status, res.Body.String())
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(gin.H{"trial_id": trial.TrialID, "reply": "该测试日没有恢复数据。", "outcome": "ok"})
	}))
	t.Cleanup(coach.Close)
	service, err := New(db, Config{
		SkillTrialCoachURL: coach.URL,
		SkillTrialToken:    "test-trial-service",
		Sources:            SourcePolicy{"testing": {upstream.URL: {"SKILL_FIXTURE_SECRET"}}},
		AdminGrants: map[string]map[string]AdminGrant{"operator": {
			"testing": {Access: []string{"read"}, Athletes: []string{athlete}},
		}},
	})
	must(t, err)
	router = service.Router(func(*gin.Context) {}, func(*gin.Context) string { return "operator" }, func(c *gin.Context) { c.Status(200) })
	call := func(method, path string, payload any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(t, err)
		req := httptest.NewRequest(method, "/api/admin/coach"+path, bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		equal(t, status, rec.Code, rec.Body.String())
		var data map[string]any
		must(t, json.Unmarshal(rec.Body.Bytes(), &data))
		return data
	}
	call("PUT", "/tools/get_daily_recovery", gin.H{"revision": 0, "config": ToolTemplates()["get_daily_recovery"]}, 200)
	call("POST", "/tools/get_daily_recovery/publish", gin.H{"revision": 1}, 200)
	call("PUT", "/tools/set_activity_feel", gin.H{"revision": 0, "config": ToolTemplates()["set_activity_feel"]}, 200)
	call("POST", "/tools/set_activity_feel/publish", gin.H{"revision": 1}, 200)
	call("PUT", "/data-sources/testing", gin.H{"revision": 0, "config": DataSource{
		Name: "Testing", BaseURL: upstream.URL, CredentialRef: "SKILL_FIXTURE_SECRET",
	}}, 200)
	call("POST", "/data-sources/testing/publish", gin.H{"revision": 1}, 200)
	call("PUT", "/skills/recovery/draft", gin.H{"revision": 0, "files": map[string]string{
		"SKILL.md":    "# 恢复分析",
		"config.yaml": "name: 恢复分析\nsummary: 恢复建议\nrequired_tools: [{id: get_daily_recovery, version: 1}]\noptional_tools: [{id: set_activity_feel, version: 1}]\nrequired_evidence: [get_daily_recovery]\n",
	}}, 200)
	request := skillTrialRequest{
		SkillID: "recovery", DraftRevision: 1, Question: "恢复怎么样？",
		Context: skillTrialContext{UserID: denied, AsOf: "2026-12-10"},
	}
	call("POST", "/skill-trials", request, 403)
	request.Context.UserID = athlete
	out := call("POST", "/skill-trials", request, 200)
	equal(t, "ok", out["outcome"])
	equal(t, "该测试日没有恢复数据。", out["reply"])
	equal(t, float64(1), out["data_source_version"])
	record := out["trace"].([]any)[0].(map[string]any)
	equal(t, "empty", record["outcome"])
	equal(t, "testing", record["data_source_id"])
	equal(t, out["trial_id"], record["turn_id"])
	equal(t, "satisfied", out["evidence"].([]any)[0].(map[string]any)["status"])
	equal(t, "trial_access_forbidden", out["issues"].([]any)[0].(map[string]any)["code"])
	trial := <-completed
	equal(t, 401, callback(trial, trial.ToolToken, correct).Code)
}

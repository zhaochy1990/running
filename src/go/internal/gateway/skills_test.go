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
	const correct = `{"tool_id":"get_daily_recovery","tool_version":1,"skill_id":"recovery","skill_version":0,"input":{"dateFrom":"2026-12-10","dateTo":"2026-12-10"}}`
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
		if len(trial.SubSkills) != 0 {
			t.Errorf("received %d sub skills, want none", len(trial.SubSkills))
		}
		for _, example := range []struct {
			token  string
			input  string
			status int
		}{
			{strings.Repeat("0", 64), correct, 401},
			{trial.ToolToken, strings.Replace(correct, "version\":1", "version\":2", 1), 403},
			{trial.ToolToken, strings.Replace(correct, "get_daily_recovery", "get_vendor_hrv_baseline", 1), 403},
			{trial.ToolToken, strings.Replace(correct, "\"skill_id\":\"recovery\"", "\"skill_id\":\"unknown-skill\"", 1), 403},
			{trial.ToolToken, `{"tool_id":"set_activity_feel","tool_version":1,"skill_id":"recovery","skill_version":0,"input":{"labelId":"test","feelNote":"试跑"}}`, 403},
			{trial.ToolToken, correct, 200},
		} {
			if res := callback(trial, example.token, example.input); res.Code != example.status {
				t.Errorf("callback status = %d, want %d (%s)", res.Code, example.status, res.Body.String())
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(gin.H{
			"trial_id": trial.TrialID, "reply": "该测试日没有恢复数据。", "outcome": "ok",
			"packs": []gin.H{{"skill_id": "recovery", "draft_revision": 1, "evidence": []gin.H{}}},
		})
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
	equal(t, "recovery", record["skill_id"])
	packs := out["packs"].([]any)
	equal(t, 1, len(packs))
	parent := packs[0].(map[string]any)
	equal(t, "recovery", parent["skill_id"])
	equal(t, float64(1), parent["draft_revision"])
	equal(t, "satisfied", out["evidence"].([]any)[0].(map[string]any)["status"])
	equal(t, "satisfied", parent["evidence"].([]any)[0].(map[string]any)["status"])
	equal(t, "trial_access_forbidden", out["issues"].([]any)[0].(map[string]any)["code"])
	trial := <-completed
	equal(t, 401, callback(trial, trial.ToolToken, correct).Code)
}

func TestSkillWorkspacePublishesNestedSkillReferences(t *testing.T) {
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
	call("PUT", prefix+"/tools/get_daily_recovery", map[string]any{"revision": 0, "config": ToolTemplates()["get_daily_recovery"]}, 200)
	call("POST", prefix+"/tools/get_daily_recovery/publish", map[string]int{"revision": 1}, 200)

	publish := func(id string, config string) map[string]any {
		call("PUT", prefix+"/skills/"+id+"/draft", map[string]any{"revision": 0, "files": map[string]string{
			"SKILL.md": "# " + id, "config.yaml": config,
		}}, 200)
		return call("POST", prefix+"/skills/"+id+"/publish", map[string]int{"revision": 1}, 200)
	}
	recovery := publish("recovery", "name: 恢复分析\nsummary: 恢复\nrequired_tools: [{id: get_daily_recovery, version: 1}]\nrequired_evidence: [get_daily_recovery]\n")
	runReview := publish("run-review", "name: 跑步复盘\nsummary: 复盘\nskill_dependencies: [{id: recovery, version: 1}]\n")
	week := publish("training-week", "name: 训练周复盘\nsummary: 汇总\nskill_dependencies: [{id: run-review, version: 1}]\n")

	pins := week["skill_dependencies"].([]any)
	entry := pins[0].(map[string]any)
	equal(t, "run-review", entry["skill_id"])
	equal(t, float64(1), entry["version"])
	equal(t, runReview["digest"], entry["digest"])
	snapshot := call("GET", "/internal/coach/skills/training-week/versions/1", nil, 200)
	equal(t, week["digest"], snapshot["digest"])
	child := call("GET", "/internal/coach/skills/run-review/versions/1", nil, 200)
	childPins := child["skill_dependencies"].([]any)[0].(map[string]any)
	equal(t, "recovery", childPins["skill_id"])
	equal(t, recovery["digest"], childPins["digest"])

	call("PUT", prefix+"/skills/recovery/draft", map[string]any{"revision": 1, "files": map[string]string{
		"SKILL.md": "# 恢复", "config.yaml": "name: 恢复分析\nsummary: 恢复新版\nrequired_tools: [{id: get_daily_recovery, version: 1}]\nrequired_evidence: [get_daily_recovery]\n",
	}}, 200)
	call("POST", prefix+"/skills/recovery/publish", map[string]int{"revision": 2}, 200)
	call("PUT", prefix+"/skills/run-review/draft", map[string]any{"revision": 1, "files": map[string]string{
		"SKILL.md": "# 跑步复盘", "config.yaml": "name: 跑步复盘\nsummary: 复盘新版\nskill_dependencies: [{id: recovery, version: 2}]\n",
	}}, 200)
	runReviewV2 := call("POST", prefix+"/skills/run-review/publish", map[string]int{"revision": 2}, 200)

	unchanged := call("GET", "/internal/coach/skills/training-week/versions/1", nil, 200)
	equal(t, week["digest"], unchanged["digest"])
	unchangedChild := call("GET", "/internal/coach/skills/run-review/versions/1", nil, 200)
	equal(t, runReview["digest"], unchangedChild["digest"])

	call("PUT", prefix+"/skills/training-week/draft", map[string]any{"revision": 1, "files": map[string]string{
		"SKILL.md": "# 训练周复盘", "config.yaml": "name: 训练周复盘\nsummary: 汇总新版\nskill_dependencies: [{id: run-review, version: 2}]\n",
	}}, 200)
	weekV2 := call("POST", prefix+"/skills/training-week/publish", map[string]int{"revision": 2}, 200)
	v2Pin := weekV2["skill_dependencies"].([]any)[0].(map[string]any)
	equal(t, "run-review", v2Pin["skill_id"])
	equal(t, float64(2), v2Pin["version"])
	equal(t, runReviewV2["digest"], v2Pin["digest"])

	blocked := func(id, config string, previous int) map[string]any {
		call("PUT", prefix+"/skills/"+id+"/draft", map[string]any{"revision": previous, "files": map[string]string{
			"SKILL.md": "# " + id, "config.yaml": config,
		}}, 200)
		return call("POST", prefix+"/skills/"+id+"/publish", map[string]int{"revision": previous + 1}, 422)
	}
	missing := blocked("missing-parent", "name: 缺失引用\nsummary: 引用不存在的子包\nskill_dependencies: [{id: ghost-pack, version: 3}]\n", 0)
	equal(t, true, issueWithCode(missing, "skill_version_unavailable", "引用路径 missing-parent → ghost-pack v3"))
	unpublished := blocked("draft-parent", "name: 引用草稿\nsummary: 引用未发布的子包版本\nskill_dependencies: [{id: unpublished-pack, version: 1}]\n", 0)
	equal(t, true, issueWithCode(unpublished, "skill_version_unavailable", "unpublished-pack v1 未发布"))
	selfRef := blocked("self-ref", "name: 自引用\nsummary: 引用自身\nskill_dependencies: [{id: self-ref, version: 1}]\n", 0)
	equal(t, true, issueWithCode(selfRef, "skill_self_reference", "不能引用自身"))

	publish("four", "name: 四层\nsummary: 四层\nskill_dependencies: [{id: training-week, version: 2}]\n")
	deep := blocked("five", "name: 五层\nsummary: 五层\nskill_dependencies: [{id: recovery, version: 2}, {id: four, version: 1}]\n", 0)
	equal(t, true, issueWithCode(deep, "skill_nesting_too_deep", "five → four → training-week → run-review → recovery"))

	publish("cycle-a", "name: 环A\nsummary: 环A\n")
	publish("cycle-b", "name: 环B\nsummary: 环B\nskill_dependencies: [{id: cycle-a, version: 1}]\n")
	cycle := blocked("cycle-a", "name: 环A\nsummary: 环A新版\nskill_dependencies: [{id: cycle-b, version: 1}]\n", 1)
	equal(t, true, issueWithCode(cycle, "skill_reference_cycle", "cycle-a → cycle-b → cycle-a"))

	call("PUT", prefix+"/skills/tool-collision/draft", map[string]any{"revision": 0, "files": map[string]string{
		"SKILL.md": "# 工具重名", "config.yaml": "name: 工具重名\nsummary: 子包与工具重名\nrequired_tools: [{id: get_daily_recovery, version: 1}]\nskill_dependencies: [{id: get_daily_recovery, version: 1}]\n",
	}}, 200)
	collision := call("POST", prefix+"/skills/tool-collision/publish", map[string]int{"revision": 1}, 422)
	equal(t, true, issueWithCode(collision, "invalid_skill_dependency", "不能与包内工具重名"))
}

func issueWithCode(response map[string]any, code, messagePart string) bool {
	for _, item := range response["issues"].([]any) {
		issue := item.(map[string]any)
		if issue["code"] == code && strings.Contains(issue["message"].(string), messagePart) {
			return true
		}
	}
	return false
}

func TestSkillTrialRunsNestedSkillPacks(t *testing.T) {
	ctx := context.Background()
	db := gatewayTestDatabase(t)
	must(t, db.AutoMigrateGateway(ctx))
	const athlete = "fa887cbc-173b-495c-877b-bbf60916c756"
	t.Setenv("SKILL_FIXTURE_SECRET", "testing-credential")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/api/"+athlete+"/activities/run-1" && req.URL.Query().Get("include") == "coach":
			_, _ = w.Write([]byte(`{"activity":{"label_id":"run-1"},"coach":{"userId":"` + athlete + `","labelId":"run-1","date":"2026-12-09T12:00:00Z","laps":[],"kilometerSplits":[]}}`))
		case req.URL.Path == "/api/internal/coach/users/"+athlete+"/daily-recovery":
			equal(t, "2026-12-10", req.URL.Query().Get("date_to"))
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected upstream request: %s", req.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(upstream.Close)

	var router http.Handler
	requests := 0
	const toolCall = `{"tool_id":"get_activity_details","tool_version":1,"skill_id":"run-review","skill_version":1,"input":{"labelId":"run-1"}}`
	coach := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests += 1
		var delegate skillTrialDelegate
		if err := json.NewDecoder(req.Body).Decode(&delegate); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		equal(t, 0, len(delegate.Tools))
		equal(t, 2, len(delegate.SubSkills))
		child := delegate.SubSkills[0].Snapshot
		grandchild := delegate.SubSkills[1].Snapshot
		equal(t, "run-review", child.SkillID)
		equal(t, uint64(1), child.Version)
		equal(t, 1, len(delegate.SubSkills[0].Tools))
		equal(t, "get_activity_details", delegate.SubSkills[0].Tools[0].ToolID)
		equal(t, "recovery", grandchild.SkillID)
		equal(t, 1, len(delegate.SubSkills[1].Tools))
		equal(t, "get_daily_recovery", delegate.SubSkills[1].Tools[0].ToolID)
		call := func(body string) int {
			request := httptest.NewRequest("POST", "/internal/coach/skill-trials/"+delegate.TrialID+"/tool-calls", strings.NewReader(body))
			request.Header.Set("X-Skill-Trial-Token", delegate.ToolToken)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, request)
			return res.Code
		}
		if requests == 1 {
			equal(t, 403, call(strings.Replace(toolCall, `"skill_id":"run-review"`, `"skill_id":"ghost-pack"`, 1)))
			equal(t, 200, call(toolCall))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(gin.H{
			"trial_id": delegate.TrialID, "reply": "本周训练完成质量稳定。", "outcome": "ok",
			"packs": []gin.H{
				{"skill_id": "training-week", "version": 1, "evidence": []gin.H{}},
				{"skill_id": "run-review", "version": 1, "evidence": []gin.H{{"tool_id": "get_activity_details", "version": 1, "status": "satisfied"}}},
			},
		})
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
	publishTool := func(id string) {
		call("PUT", "/tools/"+id, gin.H{"revision": 0, "config": ToolTemplates()[id]}, 200)
		call("POST", "/tools/"+id+"/publish", gin.H{"revision": 1}, 200)
	}
	publishTool("get_activity_details")
	publishTool("get_daily_recovery")
	publishSkill := func(id, config string) {
		call("PUT", "/skills/"+id+"/draft", gin.H{"revision": 0, "files": map[string]string{
			"SKILL.md": "# " + id, "config.yaml": config,
		}}, 200)
		call("POST", "/skills/"+id+"/publish", gin.H{"revision": 1}, 200)
	}
	publishSkill("recovery", "name: 恢复分析\nsummary: 恢复\nrequired_tools: [{id: get_daily_recovery, version: 1}]\nrequired_evidence: [get_daily_recovery]\n")
	publishSkill("run-review", "name: 跑步复盘\nsummary: 复盘\nrequired_tools: [{id: get_activity_details, version: 1}]\nrequired_evidence: [get_activity_details]\nskill_dependencies: [{id: recovery, version: 1}]\n")
	publishSkill("training-week", "name: 训练周复盘\nsummary: 汇总\nskill_dependencies: [{id: run-review, version: 1}]\n")
	call("PUT", "/data-sources/testing", gin.H{"revision": 0, "config": DataSource{
		Name: "Testing", BaseURL: upstream.URL, CredentialRef: "SKILL_FIXTURE_SECRET",
	}}, 200)
	call("POST", "/data-sources/testing/publish", gin.H{"revision": 1}, 200)

	out := call("POST", "/skill-trials", skillTrialRequest{
		SkillID: "training-week", SkillVersion: 1, Question: "这周训练怎么样？",
		Context: skillTrialContext{UserID: athlete, AsOf: "2026-12-10"},
	}, 200)
	equal(t, "ok", out["outcome"])
	equal(t, "本周训练完成质量稳定。", out["reply"])
	packs := out["packs"].([]any)
	equal(t, 2, len(packs))
	parent := packs[0].(map[string]any)
	equal(t, "training-week", parent["skill_id"])
	equal(t, float64(1), parent["version"])
	child := packs[1].(map[string]any)
	equal(t, "run-review", child["skill_id"])
	equal(t, "satisfied", child["evidence"].([]any)[0].(map[string]any)["status"])
	trace := out["trace"].([]any)
	equal(t, 1, len(trace))
	record := trace[0].(map[string]any)
	equal(t, "run-review", record["skill_id"])
	equal(t, float64(1), record["skill_version"])
	equal(t, "get_activity_details", record["tool_id"])
	equal(t, "ok", record["outcome"])

	incomplete := call("POST", "/skill-trials", skillTrialRequest{
		SkillID: "training-week", SkillVersion: 1, Question: "这周恢复怎么样？",
		Context: skillTrialContext{UserID: athlete, AsOf: "2026-12-10"},
	}, 200)
	equal(t, "evidence_incomplete", incomplete["outcome"])
	equal(t, 2, len(incomplete["packs"].([]any)))
}

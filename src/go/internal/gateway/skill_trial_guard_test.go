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
	"github.com/zhaochy1990/stride/internal/storage"
)

const guardAthlete = "fb887cbc-173b-495c-877b-bbf60916c756"

type guardStack struct {
	router  http.Handler
	call    func(method, path string, payload any, status int) map[string]any
	trial   func(skill string, status int) map[string]any
	publish func(id, config string)
}

func startGuardStack(t *testing.T, coachReply func(delegate skillTrialDelegate, callback func(body string) int) map[string]any) guardStack {
	t.Helper()
	ctx := context.Background()
	db := gatewayTestDatabase(t)
	must(t, db.AutoMigrateGateway(ctx))
	t.Setenv("SKILL_FIXTURE_SECRET", "testing-credential")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/api/"+guardAthlete+"/activities/run-1" && req.URL.Query().Get("include") == "coach":
			_, _ = w.Write([]byte(`{"activity":{"label_id":"run-1"},"coach":{"userId":"` + guardAthlete + `","labelId":"run-1","date":"2026-12-09T12:00:00Z","laps":[],"kilometerSplits":[]}}`))
		case req.URL.Path == "/api/internal/coach/users/"+guardAthlete+"/daily-recovery":
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected upstream request: %s", req.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(upstream.Close)

	var router http.Handler
	coach := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var delegate skillTrialDelegate
		if err := json.NewDecoder(req.Body).Decode(&delegate); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		callback := func(body string) int {
			request := httptest.NewRequest("POST", "/internal/coach/skill-trials/"+delegate.TrialID+"/tool-calls", strings.NewReader(body))
			request.Header.Set("X-Skill-Trial-Token", delegate.ToolToken)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, request)
			return res.Code
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(coachReply(delegate, callback))
	}))
	t.Cleanup(coach.Close)
	service, err := New(db, Config{
		SkillTrialCoachURL: coach.URL,
		SkillTrialToken:    "test-trial-service",
		CoachSource:        "testing", CoachToken: "test-coach", CoachVersions: map[string]uint64{"get_activity_details": 1},
		Sources: SourcePolicy{"testing": {upstream.URL: {"SKILL_FIXTURE_SECRET"}}},
		AdminGrants: map[string]map[string]AdminGrant{"operator": {
			"testing": {Access: []string{"read"}, Athletes: []string{guardAthlete}},
		}},
	})
	must(t, err)
	router = service.Router(func(*gin.Context) {}, func(*gin.Context) string { return "operator" }, func(c *gin.Context) { c.Status(200) })
	call := func(method, path string, payload any, status int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		if path == "/internal/coach/tool-versions" {
			req.Header.Set("X-Gateway-Token", "test-coach")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		equal(t, status, rec.Code, rec.Body.String())
		var data map[string]any
		if len(rec.Body.Bytes()) > 0 {
			var list []any
			if json.Unmarshal(rec.Body.Bytes(), &data) != nil {
				must(t, json.Unmarshal(rec.Body.Bytes(), &list))
				return map[string]any{"items": list}
			}
		}
		return data
	}
	for _, id := range []string{"get_activity_details", "get_daily_recovery"} {
		call("PUT", "/api/admin/coach/tools/"+id, gin.H{"revision": 0, "config": ToolTemplates()[id]}, 200)
		call("POST", "/api/admin/coach/tools/"+id+"/publish", gin.H{"revision": 1}, 200)
	}
	call("PUT", "/api/admin/coach/data-sources/testing", gin.H{"revision": 0, "config": DataSource{
		Name: "Testing", BaseURL: upstream.URL, CredentialRef: "SKILL_FIXTURE_SECRET",
	}}, 200)
	call("POST", "/api/admin/coach/data-sources/testing/publish", gin.H{"revision": 1}, 200)
	publish := func(id, config string) {
		call("PUT", "/api/admin/coach/skills/"+id+"/draft", gin.H{"revision": 0, "files": map[string]string{
			"SKILL.md": "# " + id, "config.yaml": config,
		}}, 200)
		call("POST", "/api/admin/coach/skills/"+id+"/publish", gin.H{"revision": 1}, 200)
	}
	publish("guard-recovery", "name: 恢复\nsummary: 恢复\nrequired_tools: [{id: get_daily_recovery, version: 1}]\nrequired_evidence: [get_daily_recovery]\n")
	publish("guard-review", "name: 复盘\nsummary: 复盘\nrequired_tools: [{id: get_activity_details, version: 1}]\nrequired_evidence: [get_activity_details]\n")
	publish("guard-week", "name: 周总结\nsummary: 周总结\nskill_dependencies: [{id: guard-review, version: 1}, {id: guard-recovery, version: 1}]\n")
	return guardStack{router, call, func(skill string, status int) map[string]any {
		return call("POST", "/api/admin/coach/skill-trials", skillTrialRequest{
			SkillID: skill, SkillVersion: 1, Question: "这周训练和恢复怎么样？",
			Context: skillTrialContext{UserID: guardAthlete, AsOf: "2026-12-10"},
		}, status)
	}, publish}
}

const guardRecoveryCall = `{"tool_id":"get_daily_recovery","tool_version":1,"skill_id":"guard-recovery","skill_version":1,"input":{"dateFrom":"2026-12-01","dateTo":"2026-12-10"}}`
const guardMisattributedCall = `{"tool_id":"get_activity_details","tool_version":1,"skill_id":"guard-recovery","skill_version":1,"input":{"labelId":"run-1"}}`
const guardReviewCall = `{"tool_id":"get_activity_details","tool_version":1,"skill_id":"guard-review","skill_version":1,"input":{"labelId":"run-1"}}`
const guardRootReport = `{"skill_id":"guard-week","version":1,"evidence":[]}`

func TestSkillTrialToolCallsRequireTheClaimedPackToDeclareTheTool(t *testing.T) {
	statuses := make(chan int, 2)
	stack := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		statuses <- callback(guardMisattributedCall)
		statuses <- callback(guardRecoveryCall)
		return map[string]any{"trial_id": delegate.TrialID, "reply": "恢复数据正常。", "outcome": "ok", "packs": []map[string]any{
			{"skill_id": "guard-week", "version": 1, "evidence": []map[string]any{}},
			{"skill_id": "guard-recovery", "version": 1, "evidence": []map[string]any{{"tool_id": "get_daily_recovery", "version": 1, "status": "satisfied"}}},
		}}
	})
	out := stack.trial("guard-week", 200)
	equal(t, 403, <-statuses, "a pack cannot claim a tool it does not declare")
	equal(t, 200, <-statuses)
	equal(t, "ok", out["outcome"])
	trace := out["trace"].([]any)
	equal(t, 1, len(trace))
	equal(t, "get_daily_recovery", trace[0].(map[string]any)["tool_id"])
	equal(t, "guard-recovery", trace[0].(map[string]any)["skill_id"])
}

func TestSkillTrialRejectsRepliesThatHideAPackWithCalls(t *testing.T) {
	hidden := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		equal(t, 200, callback(guardReviewCall))
		return map[string]any{"trial_id": delegate.TrialID, "reply": "声称成功，隐去做出调用的子包。", "outcome": "ok", "packs": []map[string]any{
			{"skill_id": "guard-week", "version": 1, "evidence": []map[string]any{}},
		}}
	})
	out := hidden.trial("guard-week", 502)
	equal(t, "invalid_coach_response", out["error"])
	equal(t, nil, out["reply"])

	honest := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		equal(t, 200, callback(guardReviewCall))
		return map[string]any{"trial_id": delegate.TrialID, "reply": "跑步复盘完成，恢复数据没有取到。", "outcome": "evidence_incomplete", "packs": []map[string]any{
			{"skill_id": "guard-week", "version": 1, "evidence": []map[string]any{}},
			{"skill_id": "guard-review", "version": 1, "evidence": []map[string]any{{"tool_id": "get_activity_details", "version": 1, "status": "satisfied"}}},
			{"skill_id": "guard-recovery", "version": 1, "evidence": []map[string]any{{"tool_id": "get_daily_recovery", "version": 1, "status": "missing"}}},
		}}
	})
	complete := honest.trial("guard-week", 200)
	equal(t, "evidence_incomplete", complete["outcome"])
}

func TestCoachReadsPublishedToolContractsForItsOwnCalls(t *testing.T) {
	stack := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		return map[string]any{"trial_id": delegate.TrialID, "reply": "unused", "outcome": "ok", "packs": []map[string]any{}}
	})
	stack.publish("guard-draft-only", "name: 只有草稿\nsummary: 只有草稿\n")
	versions := stack.call("POST", "/internal/coach/tool-versions", []storage.GatewayToolVersion{{ToolID: "get_activity_details", Version: 1}}, 200)
	items := versions["items"].([]any)
	equal(t, 1, len(items))
	contract := items[0].(map[string]any)
	equal(t, "get_activity_details", contract["tool_id"])
	equal(t, float64(1), contract["version"])
	equal(t, "read", contract["access"])
	if _, ok := contract["description"].(string); !ok {
		t.Errorf("contract is missing its description: %v", contract)
	}
	if _, ok := contract["input_schema"].(map[string]any); !ok {
		t.Errorf("contract is missing its input schema: %v", contract)
	}
	if _, ok := contract["path_params"]; ok {
		t.Errorf("coach contracts must not expose the upstream binding: %v", contract)
	}
	stack.call("POST", "/internal/coach/tool-versions", []storage.GatewayToolVersion{{ToolID: "get_activity_details", Version: 1}, {ToolID: "get_race_history", Version: 1}}, 404)
	stack.call("POST", "/internal/coach/tool-versions", []storage.GatewayToolVersion{{ToolID: "get_activity_details"}}, 400)
	unauthorized := httptest.NewRecorder()
	stack.router.ServeHTTP(unauthorized, httptest.NewRequest("POST", "/internal/coach/tool-versions", strings.NewReader(`[]`)))
	equal(t, 401, unauthorized.Code)
}

func TestSkillManifestValidatesOutputCardsAndPinsSnapshot(t *testing.T) {
	stack := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		return map[string]any{"trial_id": delegate.TrialID, "reply": "ok", "outcome": "ok", "packs": []map[string]any{}}
	})
	stack.publish("card-pack", "name: 复盘卡\nsummary: 复盘卡\nrequired_tools: [{id: get_activity_details, version: 1}]\nrequired_evidence: [get_activity_details]\noutput_cards: [run-review]\n")
	snap := stack.call("GET", "/api/admin/coach/skills/card-pack/versions/1", nil, 200)
	cards := snap["output_cards"].([]any)
	equal(t, 1, len(cards))
	equal(t, "run-review", cards[0])

	stack.call("PUT", "/api/admin/coach/skills/bad-card-pack/draft", gin.H{"revision": 0, "files": map[string]string{
		"SKILL.md": "# bad", "config.yaml": "name: 坏卡\nsummary: 坏卡\noutput_cards: [not-registered]\n",
	}}, 200)
	rejected := stack.call("POST", "/api/admin/coach/skills/bad-card-pack/publish", gin.H{"revision": 1}, 422)
	issues := rejected["issues"].([]any)
	equal(t, "invalid_output_card", issues[0].(map[string]any)["code"])
}

func TestSkillTrialPassesThroughStructuredCardOnOkOutcome(t *testing.T) {
	stack := startGuardStack(t, func(delegate skillTrialDelegate, callback func(string) int) map[string]any {
		equal(t, 200, callback(`{"tool_id":"get_activity_details","tool_version":1,"skill_id":"card-review","skill_version":1,"input":{"labelId":"run-1"}}`))
		return map[string]any{
			"trial_id": delegate.TrialID,
			"reply":    "跑步复盘完成。",
			"outcome":  "ok",
			"packs": []map[string]any{
				{"skill_id": "card-review", "version": 1, "evidence": []map[string]any{{"tool_id": "get_activity_details", "version": 1, "status": "satisfied"}}},
			},
			"card": map[string]any{"$type": "run-review", "data": map[string]any{"schema_version": 1}},
		}
	})
	stack.publish("card-review", "name: 复盘\nsummary: 复盘\nrequired_tools: [{id: get_activity_details, version: 1}]\nrequired_evidence: [get_activity_details]\noutput_cards: [run-review]\n")
	out := stack.trial("card-review", 200)
	equal(t, "ok", out["outcome"])
	card, ok := out["card"].(map[string]any)
	if !ok {
		t.Fatalf("expected structured card on ok trial, got %v", out["card"])
	}
	equal(t, "run-review", card["$type"])
}

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/coachsvc"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestCoachSkillsTrialGuardsAndIdentity(t *testing.T) {
	h := newAdminDeleteHarness(t)
	var forwarded int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded++
		if r.URL.Path != "/api/internal/coach/tool-trials" || r.Header.Get("X-Internal-Token") != testToken || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected forwarded request")
		}
		var data struct {
			Actor   string            `json:"actor_id"`
			Context coachTrialContext `json:"context"`
			ToolID  string            `json:"tool_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Actor != testSub || data.Context.UserID != "fixture" || data.ToolID != "read" {
			t.Errorf("unexpected actor/context: %+v %v", data, err)
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer ts.Close()
	cfg := CoachSkillsConfig{Runtime: coachsvc.NewSkillsClient(ts.URL, testToken), Generation: "gen", TrialUsers: map[string]bool{"fixture": true}}
	h.svc.coachSkills = cfg
	trial := "/api/admin/coach/tool-trials"
	body := map[string]any{"tool_id": "read", "tool_version": "v1", "input": map[string]any{}, "context": coachTrialContext{"fixture", "2026-12-10"}}
	do := func(method, path string, token map[string]string, payload any, want int) {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range token {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.svc.Router().ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("got %d %s for %s, want %d", w.Code, w.Body.String(), path, want)
		}
	}
	admin := h.adminToken(t)
	do("GET", "/api/admin/coach/tools", nil, nil, 401)
	do("GET", "/api/admin/coach/tools", internalHdr(), nil, 403)
	do("GET", "/api/admin/coach/tools", h.token(t, testAudience, ""), nil, 403)
	do("GET", "/api/internal/coach/releases/active?generation=gen", admin, nil, 403)
	do("POST", trial, admin, body, 403)
	h.svc.coachSkills.TrialEnvironment = "isolated"
	body["actor_id"] = "spoof"
	do("POST", trial, admin, body, 422)
	delete(body, "actor_id")
	body["context"] = coachTrialContext{"other", "2026-12-10"}
	do("POST", trial, admin, body, 403)
	body["context"] = coachTrialContext{"fixture", "2026-12-10"}
	do("POST", trial, admin, body, 200)
	if forwarded != 1 {
		t.Fatalf("forwarded %d calls", forwarded)
	}
}

func TestCoachSkillsAdminPublishAndRuntimeAPI(t *testing.T) {
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("MySQL DSN required")
	}
	store, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AutoMigrateCoachSkills(t.Context()); err != nil {
		t.Fatal(err)
	}
	h := newAdminDeleteHarness(t)
	id := "qa-" + uuid.NewString()
	gen := "gen-" + uuid.NewString()
	cat := coachCatalog{Generation: gen, Entries: []coachEntry{{"qa", "问答"}}, Tools: []json.RawMessage{}, Seeds: []storage.CoachSkillPackage{{ID: id, Title: "问答", Version: "v1", Files: map[string]string{"config.yaml": "entry: qa", "SKILL.md": "original"}}}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Internal-Token") != testToken {
			t.Error("incorrect trusted runtime identity")
		}
		switch r.URL.Path {
		case "/api/internal/coach/catalog":
			_ = json.NewEncoder(w).Encode(cat)
		case "/api/internal/coach/validate-skill":
			var p storage.CoachSkillPackage
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Files["config.yaml"] != "entry: qa" {
				w.WriteHeader(422)
				return
			}
			_ = json.NewEncoder(w).Encode(coachValidation{Entry: "qa", Tools: []string{}})
		case "/api/internal/coach/skill-trials":
			var body struct {
				Package storage.CoachSkillPackage `json:"package"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"debug": body.Package.Files["SKILL.md"]})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	h.svc.coachSkills = CoachSkillsConfig{Store: store, Runtime: coachsvc.NewSkillsClient(ts.URL, testToken), Generation: gen, TrialEnvironment: "isolated", TrialUsers: map[string]bool{"tester": true}}
	router := h.svc.Router()
	do := func(method, path string, auth map[string]string, payload any, code int) map[string]any {
		t.Helper()
		data, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range auth {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s, expected %d", method, path, w.Code, w.Body.String(), code)
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	admin := h.adminToken(t)
	base := "/api/admin/coach/"
	skills := base + "skills/" + id
	active := "/api/internal/coach/releases/active?generation=" + gen
	do("POST", base+"bootstrap", admin, nil, 200)
	do("POST", base+"bootstrap", admin, nil, 200)
	if do("GET", active, internalHdr(), nil, 200)["release"] != nil {
		t.Fatal("bootstrap activated a release")
	}
	body := map[string]any{"title": "新版", "description": "说明", "revision": 1, "files": map[string]string{"config.yaml": "entry: qa", "SKILL.md": "updated"}}
	do("PUT", skills+"/draft", admin, body, 200)
	do("PUT", skills+"/draft", admin, body, 409)
	do("POST", skills+"/publish", admin, map[string]any{"version": "v2", "revision": 2}, 200)
	do("POST", skills+"/publish", admin, map[string]any{"version": "v2", "revision": 2}, 409)
	trial := map[string]any{"context": coachTrialContext{"tester", "2026-12-10"}, "skill_id": id, "question": "说明", "files": map[string]string{"config.yaml": "entry: qa", "SKILL.md": "preview"}}
	if result := do("POST", base+"skill-trials", admin, trial, 200); result["debug"] != "preview" {
		t.Fatalf("draft preview: %v", result)
	}
	if res := do("GET", skills, admin, nil, 200); res["draft_revision"] != float64(2) {
		t.Fatal("trial changed draft")
	}
	bindings := storage.CoachBindings{"qa": []storage.CoachSkillRef{{SkillID: id, Version: "v1"}}}
	publish := map[string]any{"expected_generation": gen, "expected_active_release_id": nil, "bindings": bindings}
	first := do("POST", base+"releases", admin, publish, 200)["active_release_id"].(string)
	if clash := do("POST", base+"releases", admin, publish, 409); clash["error"] != "coach_revision_conflict" {
		t.Fatalf("stale activation error: %v", clash)
	}
	snap := do("GET", active, internalHdr(), nil, 200)["release"].(map[string]any)
	if snap["id"] != first || len(snap["skills"].([]any)) != 1 {
		t.Fatalf("invalid snapshot: %v", snap)
	}
	publish["expected_active_release_id"] = first
	bindings["qa"][0].Version = "v2"
	second := do("POST", base+"releases", admin, publish, 200)["active_release_id"].(string)
	rollbackID := do("POST", base+"releases/"+first+"/rollback", admin, map[string]any{"expected_generation": gen, "expected_active_release_id": second}, 200)["active_release_id"]
	cat.Generation = gen + "-next"
	do("POST", skills+"/publish", admin, map[string]any{"version": "v3", "revision": 2}, 409)
	h.svc.coachSkills.Generation = cat.Generation
	router = h.svc.Router()
	old := do("GET", active, internalHdr(), nil, 200)["release"].(map[string]any)
	if old["generation"] != gen || old["id"] != rollbackID {
		t.Fatalf("old generation lost its active release: %v", old)
	}
	if next := do("GET", "/api/internal/coach/releases/active?generation="+cat.Generation, internalHdr(), nil, 200); next["release"] != nil {
		t.Fatalf("new generation should start empty: %v", next)
	}
	publish["expected_active_release_id"] = nil
	if stale := do("POST", base+"releases", admin, publish, 409); stale["error"] != "coach_generation_mismatch" {
		t.Fatalf("stale generation error: %v", stale)
	}
	if byID := do("GET", "/api/internal/coach/releases/"+first, internalHdr(), nil, 200)["release"].(map[string]any); byID["id"] != first {
		t.Fatal("pinned release lookup failed across rollout")
	}
	do("GET", "/api/internal/coach/releases/active?generation=..%2Fother", internalHdr(), nil, 422)
}

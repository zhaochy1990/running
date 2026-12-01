package planeval

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func TestHTTP_DeleteScenarioRemovesOnlyUnreferencedScenarios(t *testing.T) {
	h := openHarness(t)
	const catalogPath = adminPrefix + "/scenarios"
	path := catalogPath + "/"
	for name, headers := range map[string]map[string]string{
		"anonymous": {},
		"end user":  {"Authorization": "Bearer " + h.mint(jwt.MapClaims{"sub": "user-1", "aud": "app-user", "exp": time.Now().Add(time.Hour).Unix()})},
	} {
		if res := h.call(http.MethodDelete, path+uuid.NewString(), nil, headers); res.status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, res.status)
		}
	}
	if res := h.admin(http.MethodDelete, path+uuid.NewString(), nil, nil); res.status != http.StatusNotFound {
		t.Fatalf("missing scenario: %d %s", res.status, res.body)
	}

	snapshot := h.json(h.admin(http.MethodPost, adminPrefix+"/snapshots", testSnapshot(t), nil))
	snapshotID := snapshot["snapshot_id"].(string)
	newScenario := func(name string) string {
		t.Helper()
		res := h.admin(http.MethodPost, catalogPath, ScenarioView{Name: name, ArtifactType: "master_plan", Request: json.RawMessage(`{}`), SnapshotIDs: []string{snapshotID}, Rules: []RuleRef{{ID: PresetRuleID, Version: 1}}}, nil)
		if res.status != http.StatusOK {
			t.Fatalf("create %s: %d %s", name, res.status, res.body)
		}
		return h.json(res)["id"].(string)
	}
	referenced, unreferenced := newScenario("referenced"), newScenario("unreferenced")
	for range 2 {
		if _, _, err := h.svc.CreateTask(context.Background(), "admin-1", uuid.NewString(), CreateTaskRequest{AgentVersion: h.version, ScenarioIDs: []string{referenced}}); err != nil {
			t.Fatal(err)
		}
	}

	res := h.admin(http.MethodDelete, path+referenced, nil, nil)
	body := h.json(res)
	if res.status != http.StatusConflict || body["error"] != "scenario_in_use" || body["detail"] != "该场景已被 2 个任务引用，不能删除。" {
		t.Fatalf("referenced scenario: %d %s", res.status, res.body)
	}
	if res := h.admin(http.MethodDelete, path+unreferenced, nil, nil); res.status != http.StatusOK {
		t.Fatalf("unreferenced scenario: %d %s", res.status, res.body)
	}
	if res := h.admin(http.MethodGet, path+unreferenced, nil, nil); res.status != http.StatusNotFound {
		t.Fatalf("deleted scenario is still served: %d %s", res.status, res.body)
	}
	listed := h.admin(http.MethodGet, catalogPath, nil, nil)
	if listed.status != http.StatusOK || bytes.Contains(listed.body, []byte(unreferenced)) || !bytes.Contains(listed.body, []byte(referenced)) {
		t.Fatalf("scenario list after delete: %d %s", listed.status, listed.body)
	}
}

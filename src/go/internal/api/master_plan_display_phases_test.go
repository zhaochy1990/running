package api

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/storage"
)

func TestGetCurrent_MasterPlanDisplayPhases(t *testing.T) {
	h := newMPHarness(t)
	uid := uuid.NewString()
	plan := mustJSONDoc(t, samplePlanJSON)
	plan["goal"].(map[string]any)["distance"] = "HM"
	plan["training_principles"] = []string{
		"第四阶段·最终质量期（W1-W2）：半马专项与赛前减量",
		"质量课隔日安排",
	}
	active := &storage.MasterPlan{
		PlanID: uuid.NewString(), UserID: uid, GoalID: uuid.NewString(),
		ContentVersion: storage.MasterPlanContentStructured,
		Status:         storage.MasterPlanStatusActive, ActiveFlag: ptrInt8(1),
		Revision: ptrInt64(1), CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	h.store.current[uid] = active
	h.store.weeklyRows = map[string][]storage.WeeklyPlan{
		uid: {weeklyRow(active.PlanID, "2026-06-08", `{"week_index":2,"phase_name":"taper","target_weekly_km_low":42}`)},
	}
	read := func() map[string]any {
		t.Helper()
		body, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		active.Content = string(body)
		w := h.do(http.MethodGet, "/api/users/"+uid+"/master-plan/current", internalHdr())
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		return mustJSONDoc(t, w.Body.String())["plan"].(map[string]any)
	}
	legacy := read()
	if _, ok := legacy["display_phases"]; ok || !reflect.DeepEqual(legacy["training_principles"], []any{
		"第四阶段·最终质量期（W1-W2）：半马专项与赛前减量", "质量课隔日安排",
	}) {
		t.Fatalf("legacy plan changed: %+v", legacy)
	}

	plan["policy"] = mustJSONDoc(t, `{
		"taper_weeks": 2,
		"phases": [{"canonical":"final_quality","name":"第四阶段·最终质量期","start_week":1,"end_week":2,"training_goal":"半马专项与赛前减量"}]
	}`)
	plan["skeleton"] = mustJSONDoc(t, `{
		"weeks": [{"week":1,"canonical":"final_quality","role":"progress"},{"week":2,"canonical":"final_quality","role":"race"}]
	}`)
	historical := read()
	wantPhases := []any{
		map[string]any{"id": "final_quality", "name": "第四阶段·最终质量期", "start_week": float64(1), "end_week": float64(1), "focus": "巩固比赛专项能力，练习目标比赛配速"},
		map[string]any{"id": "taper", "name": "赛前减量期", "start_week": float64(2), "end_week": float64(2), "focus": "降低训练量、消除疲劳，保留适量的比赛配速刺激"},
	}
	wantPrinciples := []any{"第四阶段·最终质量期（W1）：巩固比赛专项能力，练习目标比赛配速", "赛前减量期（W2）：降低训练量、消除疲劳，保留适量的比赛配速刺激", "质量课隔日安排"}
	if !reflect.DeepEqual(historical["display_phases"], wantPhases) || !reflect.DeepEqual(historical["training_principles"], wantPrinciples) {
		t.Fatalf("display phases=%+v principles=%+v", historical["display_phases"], historical["training_principles"])
	}
	if !reflect.DeepEqual(historical["phases"], legacy["phases"]) {
		t.Fatalf("legacy phases were modified: %+v", historical["phases"])
	}
	weeks := toMapSlice(historical["weeks"])
	if weeks[0]["display_phase_id"] != "final_quality" || weeks[1]["display_phase_id"] != "taper" ||
		weeks[1]["phase_name"] != "taper" || asInt(weeks[1]["target_weekly_km_low"]) != 42 {
		t.Fatalf("week display or compatibility fields: %+v", weeks)
	}

	plan["display_phases"] = wantPhases
	plan["training_principles"] = wantPrinciples
	current := read()
	if !reflect.DeepEqual(current, historical) {
		t.Fatal("stored display phases differ from the historical read projection")
	}

	originalWeeklyRows := h.store.weeklyRows[uid]
	h.store.weeklyRows[uid] = []storage.WeeklyPlan{
		weeklyRow(active.PlanID, "2026-06-01", `{"week_index":2}`),
		weeklyRow(active.PlanID, "2026-06-08", `{"week_index":1}`),
	}
	reindexed := toMapSlice(read()["weeks"])
	if len(reindexed) != 2 || reindexed[0]["display_phase_id"] != "final_quality" || reindexed[1]["display_phase_id"] != "taper" {
		t.Fatalf("week references diverged from the returned week indexes: %+v", reindexed)
	}
	h.store.weeklyRows[uid] = originalWeeklyRows

	plan["display_phases"] = []any{wantPhases[1]}
	plan["training_principles"] = wantPrinciples
	if withoutStoredPhases := read(); !reflect.DeepEqual(withoutStoredPhases, historical) {
		t.Fatal("inconsistent saved display phases did not fall back to the stored weekly skeleton")
	}

	delete(plan, "display_phases")
	delete(plan["skeleton"].(map[string]any)["weeks"].([]any)[1].(map[string]any), "role")
	if _, ok := read()["display_phases"]; ok {
		t.Fatal("published display phases without a valid weekly skeleton")
	}

	fixtureBytes, err := os.ReadFile("../../../../tests/fixtures/master_plan_display_phases.json")
	if err != nil {
		t.Fatal(err)
	}
	fixture := mustJSONDoc(t, string(fixtureBytes))
	plan["policy"], plan["skeleton"] = fixture["policy"], fixture["skeleton"]
	if got := read()["display_phases"]; !reflect.DeepEqual(got, fixture["display_phases"]) {
		t.Fatalf("historical projection of the shuffled weekly skeleton: %+v", got)
	}
}

func TestApplyMasterPlanRejectsIncompleteDisplayPhasePartition(t *testing.T) {
	content := mustAppliedContent(t, uuid.NewString())
	content["display_phases"] = []any{
		map[string]any{"id": "taper", "name": "赛前减量期", "start_week": 2, "end_week": 2, "focus": "降低训练量"},
	}
	_, _, err := validateAppliedMasterPlan(content)
	if err == nil || !strings.Contains(err.Error(), "display phases must cover all plan weeks") {
		t.Fatalf("invalid display phase partition error: %v", err)
	}
}

func TestApplyMasterPlanRejectsWrongDisplayPhaseReferences(t *testing.T) {
	content := mustAppliedContent(t, uuid.NewString())
	content["display_phases"] = []any{
		map[string]any{"id": "final_quality", "name": "第四阶段·最终质量期", "start_week": 1, "end_week": 1, "focus": "比赛专项"},
		map[string]any{"id": "taper", "name": "赛前减量期", "start_week": 2, "end_week": 2, "focus": "降低训练量"},
	}
	weeks := toMapSlice(content["weeks"])
	weeks[0]["display_phase_id"] = "taper"
	weeks[1]["display_phase_id"] = "taper"
	_, _, err := validateAppliedMasterPlan(content)
	if err == nil || !strings.Contains(err.Error(), "display phase does not match week") {
		t.Fatalf("invalid display phase reference error: %v", err)
	}
	weeks[0]["display_phase_id"] = "final_quality"
	if _, _, err := validateAppliedMasterPlan(content); err != nil {
		t.Fatalf("valid display phase references: %v", err)
	}
}

func TestDisplayPhasePartitionRejectsNonDanielsOrder(t *testing.T) {
	phases := toMapSlice(mustJSONDoc(t, `{"phases": [
		{"id":"final_quality","name":"第四阶段·最终质量期","start_week":1,"end_week":1,"focus":"专项"},
		{"id":"foundation","name":"第一阶段·基础期","start_week":2,"end_week":2,"focus":"打基础"},
		{"id":"taper","name":"赛前减量期","start_week":3,"end_week":3,"focus":"减量"}
	]}`)["phases"])
	if validDisplayPhasePartition(phases, 3) {
		t.Fatal("accepted reversed Daniels stages")
	}
}

func TestDanielsRaceWeekStaysInTrainingPhase(t *testing.T) {
	for _, id := range []string{"foundation", "final_quality"} {
		doc := map[string]any{
			"policy":   map[string]any{"periodization_version": "daniels_10_2_v1", "limit_to_easy": true, "phases": []any{map[string]any{"canonical": id, "start_week": 1, "end_week": 1, "training_goal": "计划目标"}}},
			"skeleton": map[string]any{"weeks": []any{map[string]any{"week": 1, "canonical": id, "role": "race"}}},
		}
		weeks := []map[string]any{{"week_index": 1}}
		applyDisplayPhases(doc, 1, weeks)
		if weeks[0]["display_phase_id"] != id || validateDisplayPhaseReferences(doc, 1) != nil {
			t.Fatalf("wrong race week: %+v", doc)
		}
	}
}

func TestApplyRequiresDisplayPhasesForDanielsOnly(t *testing.T) {
	content := mustAppliedContent(t, uuid.NewString())
	delete(content, "display_phases")
	if _, _, err := validateAppliedMasterPlan(content); err != nil {
		t.Fatal(err)
	}
	content["policy"] = map[string]any{"periodization_version": "daniels_10_2_v1", "limit_to_easy": true}
	if _, _, err := validateAppliedMasterPlan(content); err == nil || !strings.Contains(err.Error(), "display phases") {
		t.Fatalf("missing Daniels display phases: %v", err)
	}
}

func TestDanielsWriteRejectsMixedPolicyAndUnorderedWeeks(t *testing.T) {
	policy := map[string]any{"periodization_version": "daniels_10_2_v1", "limit_to_easy": true, "phases": []any{map[string]any{"canonical": "foundation", "start_week": 1, "end_week": 2, "training_goal": "轻松跑"}}}
	weeks := []any{map[string]any{"week": 1, "canonical": "foundation", "role": "progress"}, map[string]any{"week": 2, "canonical": "foundation", "role": "race"}}
	doc := map[string]any{"policy": policy, "skeleton": map[string]any{"weeks": weeks}}
	applyDisplayPhases(doc, 2, nil)
	if err := validateDisplayPhaseReferences(doc, 2); err != nil {
		t.Fatal(err)
	}
	delete(policy, "limit_to_easy")
	if validateDisplayPhaseReferences(doc, 2) == nil {
		t.Fatal("missing easy limit accepted")
	}
	policy["limit_to_easy"] = false
	policy["taper_weeks"] = 1
	if validateDisplayPhaseReferences(doc, 2) == nil {
		t.Fatal("mixed policy accepted")
	}
	delete(policy, "taper_weeks")
	weeks[0], weeks[1] = weeks[1], weeks[0]
	if validateDisplayPhaseReferences(doc, 2) == nil {
		t.Fatal("unordered skeleton accepted")
	}
	if phases, _ := historicalDisplayPhases(doc, 2); len(phases) != 1 {
		t.Fatal("historical read should tolerate shuffled skeleton")
	}
}

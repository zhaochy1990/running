package planeval

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const derivedRollingAsOf = "2026-11-08T23:59:59+08:00"

func loadRollingInputArtifact(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/master_plan_rolling_input.json")
	if err != nil {
		t.Fatal(err)
	}
	artifact := loadValidArtifact(t)
	var rolling map[string]any
	if err := json.Unmarshal(raw, &rolling); err != nil {
		t.Fatalf("decode rolling_input: %v", err)
	}
	artifact["rolling_input"] = rolling
	return artifact
}

func loadDerivedRollingSnapshot(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/derived_rolling_snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode derived snapshot: %v", err)
	}
	return doc
}

func TestMasterPlanRollingInputArtifactPassesSchemaGateAndBuiltinRules(t *testing.T) {
	ctx := context.Background()
	artifact := loadRollingInputArtifact(t)
	artifact["plan"].(map[string]any)["goal"].(map[string]any)["race_date"] = "2026-08-30"
	if got := (SchemaCheck{ArtifactType: "master_plan"}).Run(ctx, ruleInput(t, artifact, 5)); got.Status != "pass" {
		t.Fatalf("schema gate: %+v %s", got, got.Detail)
	}
	for _, id := range []string{"weekly_run_days", "no_run_days", "race_goal", "initial_weeks"} {
		input := ruleInput(t, artifact, 5)
		input.Snapshot = json.RawMessage(`{"constraints":{"max_run_days_per_week":5,"no_run_days":[]}}`)
		input.Scenario.Request = json.RawMessage(`{"goals":[{"distance":"FM","race_date":"2026-08-30","target_time":"02:50:00","priority":"A"}]}`)
		if got := builtinCheck(t, id).Run(ctx, input); got.Status != "pass" {
			t.Fatalf("%s: %+v %s", id, got, got.Detail)
		}
	}
}

func TestGenerationRequest_AcceptsRealDerivedRollingSnapshotAndNamesSubmissionErrors(t *testing.T) {
	doc := loadDerivedRollingSnapshot(t)
	records := doc["records"].(map[string]any)
	content := records["active_master_plan"].(map[string]any)["content"].(map[string]any)
	seasonID := content["master_plan_id"].(string)
	request, asOf, err := generationRequest("weekly_plan_batch", string(mustJSON(doc)), "{}")
	if err != nil || asOf != derivedRollingAsOf || !strings.Contains(request, `"master_plan_id":"`+seasonID+`"`) {
		t.Fatalf("derived snapshot rejected: %s %s %+v", request, asOf, err)
	}
	for _, tc := range []struct {
		name    string
		wants   string
		corrupt func(doc, content map[string]any)
	}{
		{"empty policy", "at '/policy/phases'", func(_ map[string]any, content map[string]any) {
			content["policy"].(map[string]any)["phases"] = []any{}
		}},
		{"broken anchor", "at '/anchor/seed'", func(_ map[string]any, content map[string]any) {
			content["anchor"].(map[string]any)["seed"] = "unknown"
		}},
		{"week owned by another season", "records.weekly_plan_weeks[0].master_plan_id: 与 active plan 不一致", func(doc, _ map[string]any) {
			rows := doc["records"].(map[string]any)["weekly_plan_weeks"].([]any)
			rows[0].(map[string]any)["master_plan_id"] = "another-season"
		}},
		{"season identity conflict", "records.weekly_plan_weeks[0].master_plan_id: 与 active plan 不一致", func(_ map[string]any, content map[string]any) {
			content["master_plan_id"] = "another-season"
		}},
		{"scheduled week without a document", "records.weekly_plan_weeks[1].week_start: 重复或缺少完整周课表", func(doc, _ map[string]any) {
			records := doc["records"].(map[string]any)
			rows := records["weekly_plan_weeks"].([]any)
			seasonID := rows[0].(map[string]any)["master_plan_id"]
			records["weekly_plan_weeks"] = append(rows, map[string]any{"week_start": "2026-11-09", "master_plan_id": seasonID, "revision": 1})
		}},
		{"weekly document of another week", "records.weekly_plans[0].week_start: 与 content.week_name 不一致", func(doc, _ map[string]any) {
			docs := doc["records"].(map[string]any)["weekly_plans"].([]any)
			docs[0].(map[string]any)["week_start"] = "2026-10-26"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := loadDerivedRollingSnapshot(t)
			content := doc["records"].(map[string]any)["active_master_plan"].(map[string]any)["content"].(map[string]any)
			tc.corrupt(doc, content)
			_, _, err := generationRequest("weekly_plan_batch", string(mustJSON(doc)), "{}")
			if err == nil {
				t.Fatal("submission accepted the broken derived snapshot")
			}
			if !strings.Contains(err.Detail, tc.wants) {
				t.Fatalf("error must name %q: %+v", tc.wants, err)
			}
		})
	}
}

func TestHTTP_MasterPlanRollingInputArtifactOutlivesWorkerCleanup(t *testing.T) {
	h := openHarness(t)
	content := mustJSON(loadRollingInputArtifact(t))
	sha := sha256Hex(string(content))
	res := h.admin(http.MethodPost, adminPrefix+"/tasks", h.createBody(), map[string]string{"Idempotency-Key": uuid.NewString()})
	if res.status != http.StatusCreated {
		t.Fatalf("create: %d %s", res.status, res.body)
	}
	task := h.json(res)
	taskID := task["id"].(string)
	executionID := task["executions"].([]any)[0].(map[string]any)["id"].(string)
	leased := h.json(h.worker(http.MethodPost, internalPrefix+"/executions/claim", map[string]any{"snapshot_execution_id": executionID, "agent_version": h.version, "worker_id": "worker-1", "claim_request_id": "claim-1"}))
	ack := h.json(h.worker(http.MethodPost, internalPrefix+"/executions/"+executionID+"/result", map[string]any{
		"agent_version": h.version, "worker_id": "worker-1", "submit_id": "submit-1",
		"lease_epoch": int(leased["lease_epoch"].(float64)),
		"result":      map[string]any{"kind": "artifact", "artifact_type": "master_plan", "content": string(content)},
	}))
	if ack["generate_status"] != "done" || ack["evaluate_status"] != "pending" {
		t.Fatalf("complete season artifact ack: %s", ack)
	}
	h.svc.EvaluatePending(context.Background())
	detail := h.json(h.admin(http.MethodGet, adminPrefix+"/tasks/"+taskID, nil, nil))
	if detail["status"] != "done" {
		t.Fatalf("task status: %v", detail["status"])
	}
	execution := detail["executions"].([]any)[0].(map[string]any)
	verdicts := map[string]string{}
	for _, check := range execution["checks"].([]any) {
		verdicts[check.(map[string]any)["check_id"].(string)] = check.(map[string]any)["status"].(string)
	}
	artifact := execution["artifact"].(map[string]any)
	if verdicts[SchemaCheckID] != "pass" || verdicts[PresetRuleID] != "pass" || artifact["schema_valid"] != true || artifact["sha256"] != sha || artifact["size_bytes"].(float64) != float64(len(content)) {
		t.Fatalf("checks or artifact meta: %v %v", execution["checks"], artifact)
	}
	artifactID := artifact["id"].(string)
	readBack := func() string {
		t.Helper()
		raw := h.admin(http.MethodGet, adminPrefix+"/artifacts/"+artifactID, nil, nil)
		if raw.status != http.StatusOK || !bytes.Equal(raw.body, content) || raw.header.Get("X-Plan-Eval-Sha256") != sha {
			t.Fatalf("artifact endpoint: %d sha=%s", raw.status, raw.header.Get("X-Plan-Eval-Sha256"))
		}
		report := h.admin(http.MethodGet, adminPrefix+"/tasks/"+taskID+"/report", nil, nil)
		var exported TaskReportView
		if json.Unmarshal(report.body, &exported) != nil || report.status != http.StatusOK || len(exported.Executions) != 1 || exported.Executions[0].Artifact.Sha256 != sha || exported.ArtifactContents[artifactID] != string(content) {
			t.Fatalf("report: %d %s", report.status, report.body)
		}
		return string(report.body)
	}
	before := readBack()
	h.broker.depth[QueueName(h.version)] = QueueDepth{}
	if cleaned := h.admin(http.MethodPost, adminPrefix+"/agent-versions/"+h.version+"/cleanup", nil, nil); cleaned.status != http.StatusOK {
		t.Fatalf("cleanup: %d %s", cleaned.status, cleaned.body)
	}
	if after := readBack(); after != before {
		t.Fatal("report changed after the worker deployment was removed")
	}
}

package planeval

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

var recordKeys = []string{"run_id", "task_id", "kind", "number", "status", "artifact_ids", "selected", "evaluated", "summary", "result",
	"scenario_checks", "service_version", "created_at", "updated_at", "completed_at"}

func keysOf(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func asObject(t *testing.T, name string, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object: %v", name, value)
	}
	return object
}

func asList(t *testing.T, name string, value any) []any {
	t.Helper()
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("%s is not a list: %v", name, value)
	}
	return list
}

func stringList(t *testing.T, value any) []string {
	t.Helper()
	out := make([]string, 0)
	for _, raw := range asList(t, "string list", value) {
		item, ok := raw.(string)
		if !ok {
			t.Fatalf("string list: %v", value)
		}
		out = append(out, item)
	}
	return out
}

func number(t *testing.T, name string, object map[string]any, key string) float64 {
	t.Helper()
	value, ok := object[key].(float64)
	if !ok {
		t.Fatalf("%s.%s is not a number: %v", name, key, object[key])
	}
	return value
}

func requireKeys(t *testing.T, name string, object map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, present := object[key]; !present {
			t.Fatalf("%s lacks %q: %s", name, key, mustJSON(object))
		}
	}
}

func assertKeys(t *testing.T, name string, object map[string]any, keys ...string) {
	t.Helper()
	slices.Sort(keys)
	if got := keysOf(object); !slices.Equal(got, keys) {
		t.Fatalf("%s has keys %v, want exactly %v", name, got, keys)
	}
}

func assertError(t *testing.T, name string, value any) {
	t.Helper()
	assertKeys(t, name, asObject(t, name, value), "code", "message")
}

func assertSummary(t *testing.T, name string, value any) {
	t.Helper()
	summary := asObject(t, name, value)
	for _, key := range []string{"pass", "fail", "error", "running"} {
		number(t, name, summary, key)
	}
}

func assertRecord(t *testing.T, name string, record map[string]any, extra ...string) {
	t.Helper()
	assertKeys(t, name, record, append(slices.Clone(recordKeys), extra...)...)
	if id, ok := record["run_id"].(string); !ok || id == "" {
		t.Fatalf("%s run_id: %v", name, record["run_id"])
	}
	if _, ok := record["kind"].(string); !ok {
		t.Fatalf("%s kind: %v", name, record["kind"])
	}
	if round := number(t, name, record, "number"); round < 1 || round != float64(int(round)) {
		t.Fatalf("%s number must be a positive integer: %v", name, record["number"])
	}
	switch record["status"] {
	case storage.PlanEvalEvaluationRunning, storage.PlanEvalEvaluationDone, storage.PlanEvalEvaluationFailed:
	default:
		t.Fatalf("%s status %v is outside running | done | failed", name, record["status"])
	}
	stringList(t, record["artifact_ids"])
	number(t, name, record, "selected")
	number(t, name, record, "evaluated")
	if _, ok := record["result"].(string); !ok {
		t.Fatalf("%s result: %v", name, record["result"])
	}
	assertSummary(t, name+" summary", record["summary"])
	for _, raw := range asList(t, name+" scenario_checks", record["scenario_checks"]) {
		group := asObject(t, name+" scenario_checks[]", raw)
		assertKeys(t, name+" scenario_checks[]", group, "scenario_id", "checks")
		if _, ok := group["scenario_id"].(string); !ok {
			t.Fatalf("%s scenario_checks[].scenario_id: %v", name, group["scenario_id"])
		}
		for _, raw := range asList(t, name+" checks", group["checks"]) {
			check := asObject(t, name+" checks[]", raw)
			assertKeys(t, name+" scenario_checks[].checks[]", check, "id", "version")
			if _, ok := check["id"].(string); !ok {
				t.Fatalf("%s checks[].id: %v", name, check)
			}
			if version := number(t, name, check, "version"); version < 1 {
				t.Fatalf("%s checks[].version: %v", name, check)
			}
		}
	}
	if _, ok := record["service_version"].(string); !ok {
		t.Fatalf("%s service_version: %v", name, record["service_version"])
	}
	if _, ok := record["created_at"].(string); !ok {
		t.Fatalf("%s created_at: %v", name, record["created_at"])
	}
	if failure, present := record["error"]; present && failure != nil {
		assertError(t, name+" error", failure)
	}
}

func assertStages(t *testing.T, name string, task map[string]any) (map[string]any, map[string]any) {
	t.Helper()
	generation := asObject(t, name+" generation", task["generation"])
	assertKeys(t, name+" generation", generation, "status", "total", "artifacts", "failed")
	switch generation["status"] {
	case storage.PlanEvalGenerateQueued, storage.PlanEvalTaskRunning, storage.PlanEvalTaskDone:
	default:
		t.Fatalf("%s generation.status %v is outside queued | running | done", name, generation["status"])
	}
	for _, key := range []string{"total", "artifacts", "failed"} {
		number(t, name+" generation", generation, key)
	}
	evaluation := asObject(t, name+" evaluation", task["evaluation"])
	keys := []string{"status", "round", "selected", "evaluated", "summary", "result"}
	for _, optional := range []string{"kind", "error", "waiting_for_artifacts"} {
		if _, present := evaluation[optional]; present {
			keys = append(keys, optional)
		}
	}
	assertKeys(t, name+" evaluation", evaluation, keys...)
	switch evaluation["status"] {
	case EvaluationWaiting, storage.PlanEvalEvaluateSkipped, storage.PlanEvalEvaluatePending, storage.PlanEvalEvaluationRunning,
		storage.PlanEvalEvaluationDone, storage.PlanEvalEvaluationFailed:
	default:
		t.Fatalf("%s evaluation.status %v is outside waiting | skipped | pending | running | done | failed", name, evaluation["status"])
	}
	for _, key := range []string{"round", "selected", "evaluated"} {
		number(t, name+" evaluation", evaluation, key)
	}
	if _, ok := evaluation["result"].(string); !ok {
		t.Fatalf("%s evaluation.result: %v", name, evaluation["result"])
	}
	if kind, present := evaluation["kind"]; present {
		if _, ok := kind.(string); !ok {
			t.Fatalf("%s evaluation.kind: %v", name, kind)
		}
	}
	assertSummary(t, name+" evaluation summary", evaluation["summary"])
	summary := asObject(t, name+" evaluation summary", evaluation["summary"])
	if number(t, name+" evaluation", evaluation, "evaluated") != number(t, name, summary, "pass")+number(t, name, summary, "fail")+number(t, name, summary, "error") {
		t.Fatalf("%s evaluated %v does not match its summary %v", name, evaluation["evaluated"], evaluation["summary"])
	}
	if failure, present := evaluation["error"]; present {
		assertError(t, name+" evaluation.error", failure)
	}
	return generation, evaluation
}

func sameStages(t *testing.T, row, detail map[string]any) {
	t.Helper()
	for _, stage := range []string{"generation", "evaluation"} {
		if !bytes.Equal(mustJSON(row[stage]), mustJSON(detail[stage])) {
			t.Fatalf("list and detail disagree on %s:\nlist   %s\ndetail %s", stage, mustJSON(row[stage]), mustJSON(detail[stage]))
		}
	}
}

func (h *harness) whileSweeperIsPaused(body func()) {
	h.svc.evaluateMu.Lock()
	defer h.svc.evaluateMu.Unlock()
	body()
}

func (h *harness) stagesAgree(t *testing.T, taskID, step string) (generation, stage, row, detail map[string]any) {
	t.Helper()
	row, detail = h.taskRow(t, "", taskID), h.json(h.admin(http.MethodGet, adminPrefix+"/tasks/"+taskID, nil, nil))
	generation, stage = assertStages(t, "list "+step, row)
	assertStages(t, "detail "+step, detail)
	sameStages(t, row, detail)
	return generation, stage, row, detail
}

func TestHTTP_TaskStagesFollowWorkbenchContractInListAndDetail(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "阶段契约", 2, RuleRef{ID: PresetRuleID, Version: 2}, RuleRef{ID: "no_run_days", Version: 1})
	task := h.createTaskFor(t, "", scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	ids := executionIDs(task)

	claim := func(executionID, request string) float64 {
		t.Helper()
		leased := h.json(h.worker(http.MethodPost, internalPrefix+"/executions/claim", map[string]any{
			"snapshot_execution_id": executionID, "agent_version": h.version, "worker_id": "worker-1", "claim_request_id": request,
		}))
		if leased["status"] != storage.PlanEvalGenerateLeased {
			t.Fatalf("claim %s: %v", executionID, leased)
		}
		return leased["lease_epoch"].(float64)
	}
	submit := func(executionID string, epoch float64) {
		t.Helper()
		res := h.worker(http.MethodPost, internalPrefix+"/executions/"+executionID+"/result", map[string]any{
			"agent_version": h.version, "worker_id": "worker-1", "submit_id": "submit-" + executionID[:8], "lease_epoch": int(epoch),
			"result": map[string]any{"kind": "artifact", "artifact_type": "master_plan", "content": validArtifact(t)},
		})
		if res.status != http.StatusOK {
			t.Fatalf("submit %s: %d %s", executionID, res.status, res.body)
		}
	}

	generation, stage, row, detail := h.stagesAgree(t, taskID, "queued")
	requireKeys(t, "list row", row, "id", "agent_version", "status", "scenario_id", "progress", "replicas", "env_names", "launch_error",
		"launch_pending", "created_at", "updated_at", "completed_at", "mode")
	requireKeys(t, "detail", detail, "id", "agent_version", "status", "scenario_id", "progress", "replicas", "env_names", "launch_error",
		"launch_pending", "created_at", "updated_at", "completed_at", "result", "summary", "scenario", "scenarios", "frozen_rules", "executions")
	if generation["status"] != storage.PlanEvalGenerateQueued || number(t, "generation", generation, "total") != 2 ||
		number(t, "generation", generation, "artifacts") != 0 || number(t, "generation", generation, "failed") != 0 {
		t.Fatalf("a queued task: %s", mustJSON(generation))
	}
	if stage["status"] != EvaluationWaiting || stage["kind"] != EvaluationInitial || stage["round"] != float64(1) ||
		number(t, "evaluation", stage, "selected") != 2 || number(t, "evaluation", stage, "evaluated") != 0 {
		t.Fatalf("a queued task: %s", mustJSON(stage))
	}

	if first := h.generate(t, ids[0], validArtifact(t))["artifact_id"].(string); first == "" {
		t.Fatalf("the first generate returned no artifact: %v", first)
	}
	generation, _, _, _ = h.stagesAgree(t, taskID, "one artifact saved")
	if generation["status"] != storage.PlanEvalGenerateQueued || number(t, "generation", generation, "artifacts") != 1 {
		t.Fatalf("with nothing leased: %s", mustJSON(generation))
	}

	epoch := claim(ids[1], "claim-2")
	h.svc.EvaluatePending(ctx)
	generation, stage, _, _ = h.stagesAgree(t, taskID, "partially evaluated")
	if generation["status"] != storage.PlanEvalTaskRunning || number(t, "generation", generation, "artifacts") != 1 {
		t.Fatalf("a generating task: %s", mustJSON(generation))
	}
	if stage["status"] != EvaluationWaiting || number(t, "evaluation", stage, "evaluated") != 1 ||
		number(t, "evaluation", stage, "waiting_for_artifacts") != 1 {
		t.Fatalf("a partially evaluated task: %s", mustJSON(stage))
	}

	submit(ids[1], epoch)
	_, stage, _, detail = h.stagesAgree(t, taskID, "all artifacts saved")
	if stage["status"] != storage.PlanEvalEvaluationRunning || number(t, "evaluation", stage, "evaluated") != 1 ||
		number(t, "evaluation", stage, "selected") != 2 {
		t.Fatalf("a task still checking: %s", mustJSON(stage))
	}
	if detail["status"] != storage.PlanEvalTaskRunning {
		t.Fatalf("a task with an open check is still running: %v", detail["status"])
	}

	h.svc.EvaluatePending(ctx)
	generation, stage, _, detail = h.stagesAgree(t, taskID, "settled")
	if generation["status"] != storage.PlanEvalTaskDone || number(t, "generation", generation, "artifacts") != 2 ||
		number(t, "generation", generation, "failed") != 0 {
		t.Fatalf("a settled task: %s", mustJSON(generation))
	}
	if stage["status"] != storage.PlanEvalEvaluationDone || number(t, "evaluation", stage, "evaluated") != 2 {
		t.Fatalf("a settled task: %s", mustJSON(stage))
	}
	if _, present := stage["error"]; present {
		t.Fatalf("a task without a failed round carries no evaluation.error: %s", mustJSON(stage))
	}
	artifacts := []string{}
	for _, raw := range asList(t, "executions", detail["executions"]) {
		artifacts = append(artifacts, asObject(t, "artifact", asObject(t, "execution", raw)["artifact"])["id"].(string))
	}

	h.svc.cfg.EvaluatorVersion = "2026.12.7"
	var record, latest map[string]any
	h.whileSweeperIsPaused(func() {
		created := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{artifacts[0], artifacts[1]}, ScenarioChecks{
			ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}, RuleRef{ID: "no_run_days", Version: 1}},
		}), map[string]string{"Idempotency-Key": uuid.NewString()})
		if created.status != http.StatusCreated {
			t.Fatalf("create evaluation: %d %s", created.status, created.body)
		}
		record = h.json(created)
		_, latest, row, detail = h.stagesAgree(t, taskID, "with a queued round")
	})
	assertRecord(t, "created record", record)
	if record["kind"] != EvaluationStandalone || record["number"] != float64(2) || record["status"] != storage.PlanEvalEvaluationRunning ||
		record["service_version"] != "" || record["completed_at"] != nil || len(stringList(t, record["artifact_ids"])) != 2 {
		t.Fatalf("a queued round: %s", mustJSON(record))
	}
	if latest["status"] != storage.PlanEvalEvaluationRunning || latest["kind"] != EvaluationStandalone || latest["round"] != float64(2) ||
		number(t, "list evaluation", latest, "evaluated") != 0 {
		t.Fatalf("a queued round in the task: %s", mustJSON(latest))
	}

	h.svc.EvaluatePending(ctx)
	runID := record["run_id"].(string)
	history := h.json(h.admin(http.MethodGet, path+"/evaluations", nil, nil))
	assertKeys(t, "history", history, "task_id", "evaluations")
	rounds := asList(t, "evaluations", history["evaluations"])
	if len(rounds) != 1 {
		t.Fatalf("the history holds the rounds after the task's own evaluation: %s", mustJSON(history))
	}
	listed := asObject(t, "history record", rounds[0])
	assertRecord(t, "history record", listed)
	if listed["run_id"] != runID || listed["task_id"] != taskID || listed["number"] != float64(2) || listed["status"] != storage.PlanEvalEvaluationDone ||
		listed["service_version"] != "2026.12.7" || number(t, "history record", listed, "evaluated") != 2 || listed["completed_at"] == nil {
		t.Fatalf("the listed round: %s", mustJSON(listed))
	}
	groups := asList(t, "scenario_checks", listed["scenario_checks"])
	if len(groups) != 1 || asObject(t, "scenario_checks[]", groups[0])["scenario_id"] != scene {
		t.Fatalf("scenario_checks: %v", groups)
	}
	versions := map[string]float64{}
	for _, raw := range asList(t, "checks", asObject(t, "scenario_checks[]", groups[0])["checks"]) {
		check := asObject(t, "checks[]", raw)
		versions[check["id"].(string)] = check["version"].(float64)
	}
	if len(versions) != 2 || versions[PresetRuleID] != 2 || versions["no_run_days"] != 1 {
		t.Fatalf("scenario_checks versions: %v", versions)
	}

	one := h.json(h.admin(http.MethodGet, path+"/evaluations/"+runID, nil, nil))
	assertRecord(t, "round detail", one, "results")
	for _, key := range recordKeys {
		if !bytes.Equal(mustJSON(one[key]), mustJSON(listed[key])) {
			t.Fatalf("history and detail disagree on %s: %s vs %s", key, mustJSON(one[key]), mustJSON(listed[key]))
		}
	}
	results := asList(t, "results", one["results"])
	if len(results) != 2 {
		t.Fatalf("results: %s", mustJSON(one))
	}
	own, executionOf := map[string]map[string]any{}, map[string]string{}
	for _, raw := range asList(t, "executions", detail["executions"]) {
		execution := asObject(t, "execution", raw)
		artifactID := asObject(t, "artifact", execution["artifact"])["id"].(string)
		own[artifactID], executionOf[artifactID] = execution, execution["id"].(string)
	}
	for _, raw := range results {
		result := asObject(t, "results[]", raw)
		assertKeys(t, "results[]", result, "artifact_id", "execution_id", "result", "checks")
		artifactID := result["artifact_id"].(string)
		if result["execution_id"] != executionOf[artifactID] || result["result"] != own[artifactID]["result"] ||
			!maps.Equal(verdicts(t, result), verdicts(t, own[artifactID])) {
			t.Fatalf("result of %s: %s, the task's own verdict: %s", artifactID, mustJSON(result), mustJSON(own[artifactID]))
		}
		seen := verdicts(t, result)
		if len(seen) != 3 || !strings.HasPrefix(seen[SchemaCheckID], "v0:") || !strings.HasPrefix(seen[PresetRuleID], "v2:") ||
			!strings.HasPrefix(seen["no_run_days"], "v1:") {
			t.Fatalf("checks of %s: %v", artifactID, seen)
		}
		for _, raw := range asList(t, "results[].checks", result["checks"]) {
			requireKeys(t, "results[].checks[]", asObject(t, "results[].checks[]", raw), "check_id", "version", "status", "reason")
		}
	}

	reportRes := h.admin(http.MethodGet, path+"/evaluations/"+runID+"/report", nil, nil)
	report := h.json(reportRes)
	assertKeys(t, "round report", report, append(slices.Clone(recordKeys), "schema", "agent_version", "executions", "execution_inputs", "artifact_contents")...)
	if report["schema"] != "plan-eval-evaluation-report/v1" || report["number"] != float64(2) || report["service_version"] != "2026.12.7" {
		t.Fatalf("round report: %s", mustJSON(report))
	}
	reportExecutions := asList(t, "report executions", report["executions"])
	if len(reportExecutions) != 2 || len(asObject(t, "artifact_contents", report["artifact_contents"])) != 2 {
		t.Fatalf("round report lineage: %s", reportRes.body)
	}
	for _, raw := range asList(t, "report scenario_checks", report["scenario_checks"]) {
		for _, raw := range asList(t, "checks", asObject(t, "scenario_checks[]", raw)["checks"]) {
			if source := asObject(t, "checks[]", raw)["source"]; source == nil || source == "" {
				t.Fatalf("the report lost the frozen rule source: %s", mustJSON(raw))
			}
		}
	}

	var abandoned map[string]any
	h.whileSweeperIsPaused(func() {
		created := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{artifacts[0]}, ScenarioChecks{
			ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}},
		}), map[string]string{"Idempotency-Key": uuid.NewString()})
		if created.status != http.StatusCreated {
			t.Fatalf("create the abandoned round: %d %s", created.status, created.body)
		}
		abandoned = h.json(created)
		work, err := h.svc.store.ClaimPlanEvalEvaluationRuns(ctx, time.Now().Add(-time.Hour), time.Minute, "2026.12.1", 50)
		if err != nil {
			t.Fatal(err)
		}
		claimed := slices.ContainsFunc(work, func(round storage.PlanEvalEvaluationRoundWork) bool { return round.RunID == abandoned["run_id"] })
		if !claimed {
			t.Fatalf("round %v was not claimed by the leaving version", abandoned["run_id"])
		}
		h.svc.cfg.EvaluatorVersion = "2026.12.2"
	})
	h.svc.EvaluatePending(ctx)
	failed := h.json(h.admin(http.MethodGet, path+"/evaluations/"+abandoned["run_id"].(string), nil, nil))
	assertRecord(t, "failed round", failed, "error", "results")
	if failed["number"] != float64(3) || failed["status"] != storage.PlanEvalEvaluationFailed || failed["service_version"] != "2026.12.1" ||
		asObject(t, "failed round error", failed["error"])["code"] != storage.PlanEvalEvaluatorVersionUnavailable {
		t.Fatalf("the abandoned round: %s", mustJSON(failed))
	}
	_, latest, _, _ = h.stagesAgree(t, taskID, "after the failure")
	if latest["status"] != storage.PlanEvalEvaluationFailed || latest["round"] != float64(3) ||
		!bytes.Equal(mustJSON(latest["error"]), mustJSON(failed["error"])) {
		t.Fatalf("the failure in the task: %s", mustJSON(latest))
	}
	if rounds := h.rounds(t, taskID); len(rounds) != 2 || rounds[0]["number"] != float64(2) || rounds[1]["number"] != float64(3) ||
		rounds[1]["status"] != storage.PlanEvalEvaluationFailed {
		t.Fatalf("history after the failure: %s", mustJSON(rounds))
	}
}

func TestHTTP_GenerateOnlyTaskShowsTheSameStagesInListAndDetail(t *testing.T) {
	h := openHarness(t)
	if err := h.svc.SeedRules(context.Background()); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "仅生成契约", 1, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, ModeGenerateOnly, scene)
	taskID := task["id"].(string)
	generation, stage, row, detail := h.stagesAgree(t, taskID, "queued")
	if row["mode"] != ModeGenerateOnly || detail["mode"] != ModeGenerateOnly {
		t.Fatalf("mode: list %v, detail %v", row["mode"], detail["mode"])
	}
	if generation["status"] != storage.PlanEvalGenerateQueued || stage["status"] != storage.PlanEvalEvaluatePending || stage["round"] != float64(0) {
		t.Fatalf("a queued generate-only task: %s / %s", mustJSON(generation), mustJSON(stage))
	}
	h.generate(t, executionIDs(task)[0], validArtifact(t))
	generation, stage, _, _ = h.stagesAgree(t, taskID, "artifact saved")
	if generation["status"] != storage.PlanEvalTaskDone || number(t, "generation", generation, "artifacts") != 1 ||
		stage["status"] != storage.PlanEvalEvaluatePending || stage["round"] != float64(0) {
		t.Fatalf("a generate-only task awaits its first round: %s / %s", mustJSON(generation), mustJSON(stage))
	}
}

func TestHTTP_FirstEvaluationDetailKeepsTheRecordShape(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "首轮契约", 2, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, "", scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	ids := executionIDs(task)

	first := h.generate(t, ids[0], validArtifact(t))["artifact_id"].(string)
	h.svc.EvaluatePending(ctx)
	open := h.json(h.admin(http.MethodGet, path+"/evaluations/initial", nil, nil))
	assertRecord(t, "open first evaluation", open, "waiting_for_artifacts", "results")
	if open["run_id"] != InitialEvaluationID || open["kind"] != EvaluationInitial || open["number"] != float64(1) ||
		open["status"] != storage.PlanEvalEvaluationRunning || number(t, "open first evaluation", open, "selected") != 2 ||
		number(t, "open first evaluation", open, "evaluated") != 1 || number(t, "open first evaluation", open, "waiting_for_artifacts") != 1 ||
		len(stringList(t, open["artifact_ids"])) != 1 || stringList(t, open["artifact_ids"])[0] != first {
		t.Fatalf("open first evaluation: %s", mustJSON(open))
	}
	stage := asObject(t, "list evaluation", h.taskRow(t, "", taskID)["evaluation"])
	if stage["selected"] != open["selected"] || stage["evaluated"] != open["evaluated"] ||
		stage["waiting_for_artifacts"] != open["waiting_for_artifacts"] || !bytes.Equal(mustJSON(stage["summary"]), mustJSON(open["summary"])) {
		t.Fatalf("the first evaluation and the task row disagree: %s vs %s", mustJSON(open), mustJSON(stage))
	}
	results := asList(t, "results", open["results"])
	if len(results) != 1 || asObject(t, "results[]", results[0])["artifact_id"] != first {
		t.Fatalf("results: %s", mustJSON(open))
	}

	h.generate(t, ids[1], validArtifact(t))
	h.svc.EvaluatePending(ctx)
	closed := h.json(h.admin(http.MethodGet, path+"/evaluations/initial", nil, nil))
	assertRecord(t, "closed first evaluation", closed, "results")
	if closed["status"] != storage.PlanEvalEvaluationDone || closed["completed_at"] == nil || number(t, "closed first evaluation", closed, "evaluated") != 2 ||
		len(asList(t, "results", closed["results"])) != 2 {
		t.Fatalf("closed first evaluation: %s", mustJSON(closed))
	}
	for _, raw := range asList(t, "scenario_checks", closed["scenario_checks"]) {
		if asObject(t, "scenario_checks[]", raw)["scenario_id"] != scene {
			t.Fatalf("the first evaluation lost its scenario: %v", raw)
		}
	}
}

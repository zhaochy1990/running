package planeval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

func validArtifact(t *testing.T) string {
	t.Helper()
	return string(mustJSON(loadValidArtifact(t)))
}

func (h *harness) generate(t *testing.T, executionID, content string) map[string]any {
	h.t.Helper()
	leased := h.json(h.worker(http.MethodPost, internalPrefix+"/executions/claim", map[string]any{
		"snapshot_execution_id": executionID, "agent_version": h.version, "worker_id": "worker-1", "claim_request_id": "claim-1",
	}))
	if leased["status"] != "leased" {
		t.Fatalf("claim %s: %v", executionID, leased)
	}
	submitted := h.worker(http.MethodPost, internalPrefix+"/executions/"+executionID+"/result", map[string]any{
		"agent_version": h.version, "worker_id": "worker-1", "submit_id": "submit-1",
		"lease_epoch": int(leased["lease_epoch"].(float64)),
		"result":      map[string]any{"kind": "artifact", "artifact_type": "master_plan", "content": content},
	})
	if submitted.status != http.StatusOK {
		t.Fatalf("submit %s: %d %s", executionID, submitted.status, submitted.body)
	}
	return h.json(submitted)
}

func TestRunRulesStopsOnUnpersistedVerdict(t *testing.T) {
	s := &Service{cfg: Config{RuleTimeout: time.Second, RuleMemoryLimit: DefaultRuleMemoryLimit}}
	rules := []storage.PlanEvalFrozenRule{
		{CheckID: "first", Version: 1, ArtifactType: "master_plan", Source: "function run() { return {status:'pass',reason:'ok'} }"},
		{CheckID: "second", Version: 1, ArtifactType: "*"},
	}
	writeErr := errors.New("write failed")
	var attempted []string
	err := s.runRules(context.Background(), ruleInput(t, loadValidArtifact(t), 5), "master_plan", rules, func(_ context.Context, result CheckResult) error {
		if result.Status != storage.PlanEvalCheckPass {
			t.Fatalf("expected a passing verdict to persist, got %+v", result)
		}
		attempted = append(attempted, result.CheckID)
		return writeErr
	})
	if !errors.Is(err, writeErr) || len(attempted) != 1 || attempted[0] != "first" {
		t.Fatalf("unpersisted verdict: attempted=%v err=%v", attempted, err)
	}
}

func TestHTTP_GenerateOnlyTaskFinishesAwaitingEvaluation(t *testing.T) {
	h := openHarness(t)
	const path = adminPrefix + "/tasks"
	body := h.createBody()
	body["mode"] = "generate_only"
	key := map[string]string{"Idempotency-Key": uuid.NewString()}

	unknown := h.createBody()
	unknown["mode"] = "evaluate_only"
	if res := h.admin(http.MethodPost, path, unknown, map[string]string{"Idempotency-Key": uuid.NewString()}); res.status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown mode: %d %s", res.status, res.body)
	}

	created := h.admin(http.MethodPost, path, body, key)
	if created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	task := h.json(created)
	if task["mode"] != "generate_only" {
		t.Fatalf("mode: %s", created.body)
	}
	taskID := task["id"].(string)
	executionID := task["executions"].([]any)[0].(map[string]any)["id"].(string)

	ack := h.generate(t, executionID, validArtifact(t))
	if ack["generate_status"] != "done" || ack["evaluate_status"] != "not_evaluated" {
		t.Fatalf("ack: %v", ack)
	}
	detail := h.json(h.admin(http.MethodGet, path+"/"+taskID, nil, nil))
	if detail["status"] != storage.PlanEvalTaskDone || detail["result"] != "pending" {
		t.Fatalf("generate-only task must finish awaiting evaluation: %s", mustJSON(detail))
	}
	if summary := detail["summary"].(map[string]any); summary["pending"].(float64) != 1 || summary["pass"].(float64) != 0 || summary["running"].(float64) != 0 {
		t.Fatalf("summary: %v", summary)
	}
	if progress := detail["progress"].(map[string]any); progress["finished"].(float64) != 1 || progress["rule_failed"].(float64) != 0 {
		t.Fatalf("progress: %v", progress)
	}
	execution := detail["executions"].([]any)[0].(map[string]any)
	if evaluate := execution["evaluate"].(map[string]any); evaluate["status"] != "not_evaluated" {
		t.Fatalf("evaluate: %v", evaluate)
	}
	if checks := execution["checks"].([]any); len(checks) != 1 || checks[0].(map[string]any)["check_id"] != SchemaCheckID {
		t.Fatalf("generate-only must record only the Schema verdict: %v", checks)
	}
	if report := h.admin(http.MethodGet, path+"/"+taskID+"/report", nil, nil); report.status != http.StatusOK || !bytes.Contains(report.body, []byte(`"mode":"generate_only"`)) {
		t.Fatalf("generate-only report: %d %s", report.status, report.body)
	}

	defaultTask := h.json(h.admin(http.MethodPost, path, h.createBody(), map[string]string{"Idempotency-Key": uuid.NewString()}))
	if defaultTask["mode"] != nil {
		t.Fatalf("default task exposes a mode: %v", defaultTask["mode"])
	}
	defaultID := defaultTask["executions"].([]any)[0].(map[string]any)["id"].(string)
	if ack := h.generate(t, defaultID, validArtifact(t)); ack["evaluate_status"] != storage.PlanEvalEvaluatePending {
		t.Fatalf("default task ack: %v", ack)
	}
	h.svc.EvaluatePending(context.Background())
	automatic := h.json(h.admin(http.MethodGet, path+"/"+defaultTask["id"].(string), nil, nil))
	if automatic["result"] != "pass" || automatic["summary"].(map[string]any)["pending"] != nil {
		t.Fatalf("default task evaluation: %s", mustJSON(automatic))
	}

	replay := h.admin(http.MethodPost, path, body, key)
	if replay.status != http.StatusOK || h.json(replay)["id"] != taskID {
		t.Fatalf("replay: %d %s", replay.status, replay.body)
	}
	switched := h.createBody()
	if res := h.admin(http.MethodPost, path, switched, key); res.status != http.StatusConflict || h.json(res)["error"] != "idempotency_conflict" {
		t.Fatalf("mode change must conflict: %d %s", res.status, res.body)
	}
}

func (h *harness) scenarioWith(t *testing.T, name string, count int, rules ...RuleRef) string {
	t.Helper()
	ids := make([]string, 0, count)
	for range count {
		res := h.admin(http.MethodPost, adminPrefix+"/snapshots", testSnapshot(t), nil)
		if res.status != http.StatusOK {
			t.Fatalf("snapshot: %d %s", res.status, res.body)
		}
		ids = append(ids, h.json(res)["snapshot_id"].(string))
	}
	res := h.admin(http.MethodPost, adminPrefix+"/scenarios", ScenarioView{Name: name, ArtifactType: "master_plan", SnapshotIDs: ids, Rules: rules}, nil)
	if res.status != http.StatusOK {
		t.Fatalf("scenario: %d %s", res.status, res.body)
	}
	return h.json(res)["id"].(string)
}

func (h *harness) publishNextWeeklyRule(t *testing.T) int {
	t.Helper()
	latest := 0
	for _, raw := range h.json(h.admin(http.MethodGet, adminPrefix+"/rules", nil, nil))["rules"].([]any) {
		if rule := raw.(map[string]any); rule["ID"] == PresetRuleID {
			if version := int(rule["Version"].(float64)); version > latest {
				latest = version
			}
		}
	}
	v2 := h.json(h.admin(http.MethodGet, adminPrefix+"/rules/"+PresetRuleID+"/2", nil, nil))
	res := h.admin(http.MethodPost, adminPrefix+"/rules", storage.PlanEvalRule{ID: PresetRuleID, Version: latest + 1, Name: "每周跑步日上限", ArtifactType: "*", Source: v2["Source"].(string)}, nil)
	if res.status != http.StatusCreated {
		t.Fatalf("publish rule version %d: %d %s", latest+1, res.status, res.body)
	}
	return latest + 1
}

func (h *harness) createTaskFor(t *testing.T, mode string, scenarioIDs ...string) map[string]any {
	t.Helper()
	body := h.createBody()
	body["scenario_ids"] = scenarioIDs
	if mode != "" {
		body["mode"] = mode
	}
	res := h.admin(http.MethodPost, adminPrefix+"/tasks", body, map[string]string{"Idempotency-Key": uuid.NewString()})
	if res.status != http.StatusCreated {
		t.Fatalf("create task: %d %s", res.status, res.body)
	}
	return h.json(res)
}

func executionIDs(task map[string]any) []string {
	ids := []string{}
	for _, raw := range task["executions"].([]any) {
		ids = append(ids, raw.(map[string]any)["id"].(string))
	}
	return ids
}

func (h *harness) taskRow(t *testing.T, query, taskID string) map[string]any {
	t.Helper()
	for _, raw := range h.json(h.admin(http.MethodGet, adminPrefix+"/tasks?limit=200"+query, nil, nil))["tasks"].([]any) {
		if row := raw.(map[string]any); row["id"] == taskID {
			return row
		}
	}
	t.Fatalf("task %s not listed", taskID)
	return nil
}

func (h *harness) rounds(t *testing.T, taskID string) []map[string]any {
	t.Helper()
	res := h.admin(http.MethodGet, adminPrefix+"/tasks/"+taskID+"/evaluations", nil, nil)
	if res.status != http.StatusOK {
		t.Fatalf("history: %d %s", res.status, res.body)
	}
	rounds := []map[string]any{}
	for _, raw := range h.json(res)["evaluations"].([]any) {
		rounds = append(rounds, raw.(map[string]any))
	}
	return rounds
}

func evaluation(artifacts []string, groups ...ScenarioChecks) map[string]any {
	return map[string]any{"artifact_ids": artifacts, "scenario_checks": groups}
}

func verdicts(t *testing.T, execution map[string]any) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, raw := range execution["checks"].([]any) {
		check := raw.(map[string]any)
		out[check["check_id"].(string)] = fmt.Sprintf("v%d:%s", int(check["version"].(float64)), check["status"])
	}
	return out
}

func count(summary map[string]any, key string) int {
	value, _ := summary[key].(float64)
	return int(value)
}

func ownVerdicts(task map[string]any) []byte {
	rest := make(map[string]any, len(task))
	for key, value := range task {
		if key != "generation" && key != "evaluation" {
			rest[key] = value
		}
	}
	return mustJSON(rest)
}

func TestHTTP_EvaluationReusesSavedArtifactsWithNewCheckVersions(t *testing.T) {
	h := openHarness(t)
	h.svc.cfg.EvaluatorVersion = "2026.12.7"
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "复评场景", 2, RuleRef{ID: PresetRuleID, Version: 2}, RuleRef{ID: "no_run_days", Version: 1})
	task := h.createTaskFor(t, "", scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	original := validArtifact(t)
	artifacts := []string{}
	for _, executionID := range executionIDs(task) {
		artifacts = append(artifacts, h.generate(t, executionID, original)["artifact_id"].(string))
	}
	h.svc.EvaluatePending(ctx)

	firstDetail := h.admin(http.MethodGet, path, nil, nil)
	firstReport := h.admin(http.MethodGet, path+"/report", nil, nil)
	if firstDetail.status != http.StatusOK || firstReport.status != http.StatusOK || h.json(firstDetail)["status"] != storage.PlanEvalTaskDone {
		t.Fatalf("first evaluation did not finish: %s %s", firstDetail.body, firstReport.body)
	}
	rawArtifact := h.admin(http.MethodGet, adminPrefix+"/artifacts/"+artifacts[0], nil, nil)
	initial := h.json(h.admin(http.MethodGet, path+"/evaluations/initial", nil, nil))
	if initial["kind"] != EvaluationInitial || initial["number"].(float64) != 1 || initial["status"] != storage.PlanEvalEvaluationDone {
		t.Fatalf("first evaluation: %s", mustJSON(initial))
	}
	if first := h.rounds(t, taskID); len(first) != 0 {
		t.Fatalf("history before re-evaluation: %s", mustJSON(first))
	}
	next := h.publishNextWeeklyRule(t)
	messages, ensured, declared := len(h.broker.queues[QueueName(h.version)]), len(h.deployer.ensured), len(h.broker.declared)
	body := evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: next}}})
	key := map[string]string{"Idempotency-Key": uuid.NewString()}
	created := h.admin(http.MethodPost, path+"/evaluations", body, key)
	if created.status != http.StatusCreated {
		t.Fatalf("create evaluation: %d %s", created.status, created.body)
	}
	second := h.json(created)
	runID := second["run_id"].(string)
	if second["kind"] != EvaluationStandalone || second["number"].(float64) != 2 || second["status"] != storage.PlanEvalEvaluationRunning ||
		second["selected"].(float64) != 2 || second["evaluated"].(float64) != 0 || second["service_version"] != "" {
		t.Fatalf("initial round: %s", created.body)
	}
	if rules := second["scenario_checks"].([]any); len(rules) != 1 ||
		rules[0].(map[string]any)["checks"].([]any)[0].(map[string]any)["version"].(float64) != float64(next) {
		t.Fatalf("frozen rules: %v", rules)
	}
	if res := h.admin(http.MethodGet, path+"/evaluations/"+runID+"/report", nil, nil); res.status != http.StatusConflict || h.json(res)["error"] != "evaluation_not_final" {
		t.Fatalf("running report: %d %s", res.status, res.body)
	}
	h.svc.EvaluatePending(ctx)

	third := h.json(h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{artifacts[1], artifacts[0]},
		ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}, RuleRef{ID: "race_goal", Version: 1}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()}))
	if third["number"].(float64) != 3 {
		t.Fatalf("third round: %s", mustJSON(third))
	}
	h.svc.EvaluatePending(ctx)

	rounds := h.rounds(t, taskID)
	if len(rounds) != 2 || rounds[0]["number"].(float64) != 2 || rounds[1]["number"].(float64) != 3 {
		t.Fatalf("history holds the stored rounds only: %s", mustJSON(rounds))
	}
	verdictsOf := func(round map[string]any) map[string]map[string]string {
		t.Helper()
		detail := h.json(h.admin(http.MethodGet, path+"/evaluations/"+round["run_id"].(string), nil, nil))
		if detail["run_id"] != round["run_id"] || detail["status"] != storage.PlanEvalEvaluationDone {
			t.Fatalf("round %v detail: %s", round["number"], mustJSON(detail))
		}
		out := map[string]map[string]string{}
		for _, raw := range detail["results"].([]any) {
			result := raw.(map[string]any)
			if result["result"] == "error" {
				t.Fatalf("round %v artifact %v: %v", round["number"], result["artifact_id"], mustJSON(result))
			}
			out[result["artifact_id"].(string)] = verdicts(t, result)
		}
		return out
	}
	for i, want := range []struct {
		number  float64
		service string
		rules   []string
	}{{2, "2026.12.7", []string{fmt.Sprintf("v%d", next)}}, {3, "2026.12.7", []string{"v1", "v2"}}} {
		round := rounds[i]
		if round["kind"] != EvaluationStandalone || round["status"] != storage.PlanEvalEvaluationDone || round["selected"].(float64) != 2 || round["evaluated"].(float64) != 2 {
			t.Fatalf("round %d: %s", i+2, mustJSON(round))
		}
		versions := []string{}
		for _, raw := range round["scenario_checks"].([]any) {
			for _, check := range raw.(map[string]any)["checks"].([]any) {
				versions = append(versions, fmt.Sprintf("v%d", int(check.(map[string]any)["version"].(float64))))
			}
		}
		if strings.Join(versions, ",") != strings.Join(want.rules, ",") || round["service_version"] != want.service || round["number"] != want.number {
			t.Fatalf("round %d rules %v (want %v), service %v, number %v", i+2, versions, want.rules, round["service_version"], round["number"])
		}
		for artifactID, got := range verdictsOf(round) {
			if got[SchemaCheckID] != "v0:pass" || (want.number == 3 && got[PresetRuleID] != "v2:pass") {
				t.Fatalf("round %v artifact %s: %v", want.number, artifactID, got)
			}
		}
	}
	for _, raw := range initial["results"].([]any) {
		if got := verdicts(t, raw.(map[string]any)); got[PresetRuleID] != "v2:pass" {
			t.Fatalf("first evaluation: %v", got)
		}
	}
	detail := h.json(h.admin(http.MethodGet, path+"/evaluations/"+runID, nil, nil))
	if detail["run_id"] != runID || detail["status"] != storage.PlanEvalEvaluationDone || len(detail["results"].([]any)) != 2 {
		t.Fatalf("round detail: %s", mustJSON(detail))
	}

	exports := [][]byte{}
	for _, round := range rounds {
		res := h.admin(http.MethodGet, path+"/evaluations/"+round["run_id"].(string)+"/report", nil, nil)
		if res.status != http.StatusOK || !strings.Contains(res.header.Get("Content-Disposition"), round["run_id"].(string)) {
			t.Fatalf("export round %v: %d %s", round["number"], res.status, res.body)
		}
		exports = append(exports, res.body)
		var report EvaluationReportView
		if err := json.Unmarshal(res.body, &report); err != nil {
			t.Fatal(err)
		}
		if len(report.ExecutionInputs) != 2 || len(report.ArtifactContents) != 2 || len(report.Executions) != 2 {
			t.Fatalf("round %v report inputs: %s", round["number"], res.body[:200])
		}
		for _, e := range report.Executions {
			input := report.ExecutionInputs[e.ID]
			if input.SnapshotSHA256 != documentSHA256(input.SnapshotJSON) || input.RequestSHA256 != documentSHA256(input.RequestJSON) || input.AsOf != e.AsOf {
				t.Fatalf("round %v input lineage of %s", round["number"], e.ID)
			}
			if e.Artifact.Sha256 != sha256Hex(original) || report.ArtifactContents[e.Artifact.ID] != original {
				t.Fatalf("round %v changed the original artifact bytes", round["number"])
			}
			if e.Generate.Status != storage.PlanEvalGenerateDone || e.SnapshotName == "" || e.AsOf == "" || e.Artifact.SizeBytes == 0 {
				t.Fatalf("round %v report lost its source: %+v", round["number"], e)
			}
		}
	}
	var secondReport EvaluationReportView
	if err := json.Unmarshal(exports[0], &secondReport); err != nil {
		t.Fatal(err)
	}
	if secondReport.Schema != "plan-eval-evaluation-report/v1" || secondReport.AgentVersion != h.version || secondReport.ServiceVersion != "2026.12.7" || secondReport.Number != 2 {
		t.Fatalf("report envelope: %+v", secondReport)
	}
	published := h.json(h.admin(http.MethodGet, adminPrefix+"/rules/"+PresetRuleID+"/2", nil, nil))["Source"].(string)
	if rule := secondReport.ScenarioChecks[0].Checks[0]; rule.Version != next || rule.Source != published {
		t.Fatalf("report rules: %+v", secondReport.ScenarioChecks)
	}
	if again := h.admin(http.MethodGet, path+"/evaluations/"+runID+"/report", nil, nil); !bytes.Equal(again.body, exports[0]) {
		t.Fatal("the same round exported twice differs")
	}

	if after := h.json(h.admin(http.MethodGet, path, nil, nil)); !bytes.Equal(ownVerdicts(after), ownVerdicts(h.json(firstDetail))) {
		t.Fatalf("task detail changed after re-evaluation:\n%s\n%s", firstDetail.body, mustJSON(after))
	}
	for _, suffix := range []string{"/report", "/evaluations/initial/report"} {
		if after := h.admin(http.MethodGet, path+suffix, nil, nil); after.status != http.StatusOK || !bytes.Equal(after.body, firstReport.body) {
			t.Fatalf("%s: the task report changed after re-evaluation", suffix)
		}
	}
	for _, id := range artifacts {
		after := h.admin(http.MethodGet, adminPrefix+"/artifacts/"+id, nil, nil)
		if after.status != http.StatusOK || !bytes.Equal(after.body, []byte(original)) || after.header.Get("X-Plan-Eval-Sha256") != sha256Hex(original) {
			t.Fatalf("artifact %s changed after re-evaluation", id)
		}
	}
	if rawArtifact.status != http.StatusOK || !bytes.Equal(rawArtifact.body, []byte(original)) {
		t.Fatalf("artifact before re-evaluation: %d", rawArtifact.status)
	}

	if len(h.broker.queues[QueueName(h.version)]) != messages || len(h.deployer.ensured) != ensured || len(h.broker.declared) != declared {
		t.Fatal("an independent evaluation touched the broker or the worker deployment")
	}

	row := h.taskRow(t, "", taskID)
	if row["mode"] != ModeGenerateAndEvaluate || row["progress"].(map[string]any)["total"].(float64) != 2 || row["status"] != storage.PlanEvalTaskDone {
		t.Fatalf("list row: %s", mustJSON(row))
	}
	generation := row["generation"].(map[string]any)
	if generation["status"] != storage.PlanEvalTaskDone || generation["total"].(float64) != 2 || generation["artifacts"].(float64) != 2 || generation["failed"].(float64) != 0 {
		t.Fatalf("generation stage: %v", generation)
	}
	latest := row["evaluation"].(map[string]any)
	if latest["status"] != storage.PlanEvalEvaluationDone || latest["round"].(float64) != 3 || latest["kind"] != EvaluationStandalone ||
		latest["selected"].(float64) != 2 || latest["evaluated"].(float64) != 2 || !bytes.Equal(mustJSON(latest["summary"]), mustJSON(rounds[1]["summary"])) ||
		latest["result"] != rounds[1]["result"] {
		t.Fatalf("evaluation stage: %s, round: %s", mustJSON(latest), mustJSON(rounds[1]))
	}
	if replay := h.admin(http.MethodPost, path+"/evaluations", body, key); replay.status != http.StatusOK || h.json(replay)["run_id"] != runID {
		t.Fatalf("replay: %d %s", replay.status, replay.body)
	}
}

func TestHTTP_EvaluationRejectsInvalidSelections(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	const path = adminPrefix + "/tasks/"
	scene := h.scenarioWith(t, "校验场景", 2, RuleRef{ID: PresetRuleID, Version: 2})
	other := h.scenarioWith(t, "另一个场景", 1, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, "", scene)
	taskID := task["id"].(string)
	artifacts := []string{}
	for _, executionID := range executionIDs(task) {
		artifacts = append(artifacts, h.generate(t, executionID, validArtifact(t))["artifact_id"].(string))
	}
	foreign := h.generate(t, executionIDs(h.createTaskFor(t, "", other))[0], validArtifact(t))["artifact_id"].(string)
	h.svc.EvaluatePending(ctx)
	post := func(body map[string]any, key map[string]string) response {
		return h.admin(http.MethodPost, path+taskID+"/evaluations", body, key)
	}
	weekly := ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}
	if res := h.admin(http.MethodPost, path+taskID+"/evaluations", evaluation(artifacts, weekly), nil); res.status != http.StatusBadRequest {
		t.Fatalf("missing idempotency key: %d %s", res.status, res.body)
	}
	if res := h.admin(http.MethodPost, path+uuid.NewString()+"/evaluations", evaluation(artifacts, weekly), map[string]string{"Idempotency-Key": uuid.NewString()}); res.status != http.StatusNotFound {
		t.Fatalf("unknown task: %d %s", res.status, res.body)
	}
	rolling := ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: "rolling_window", Version: 1}}}
	for name, body := range map[string]map[string]any{
		"no artifacts":        evaluation(nil, weekly),
		"duplicate artifacts": evaluation([]string{artifacts[0], artifacts[0]}, weekly),
		"blank artifact":      evaluation([]string{artifacts[0], " "}, weekly),
		"unknown artifact":    evaluation([]string{uuid.NewString()}, weekly),
		"foreign artifact":    evaluation([]string{foreign}, weekly),
		"no rule groups":      evaluation(artifacts),
		"empty group":         evaluation(artifacts, ScenarioChecks{ScenarioID: scene}),
		"unselected scenario": evaluation(artifacts, ScenarioChecks{ScenarioID: other, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		"missing rule id":     evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{Version: 2}}}),
		"unknown rule":        evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: "no_such_rule", Version: 1}}}),
		"unknown version":     evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 99}}}),
		"inapplicable rule":   evaluation(artifacts, rolling),
		"repeated check":      evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}, {ID: PresetRuleID, Version: 3}}}),
	} {
		if res := post(body, map[string]string{"Idempotency-Key": uuid.NewString()}); res.status != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", name, res.status, res.body)
		} else if name == "inapplicable rule" && (!bytes.Contains(res.body, []byte("weekly_plan_batch")) || !bytes.Contains(res.body, []byte("master_plan"))) {
			t.Errorf("inapplicable rule does not name both types: %s", res.body)
		}
	}
	both := h.createTaskFor(t, "", scene, other)
	bothArtifacts := []string{}
	for _, executionID := range executionIDs(both) {
		bothArtifacts = append(bothArtifacts, h.generate(t, executionID, validArtifact(t))["artifact_id"].(string))
	}
	res := h.admin(http.MethodPost, path+both["id"].(string)+"/evaluations", evaluation(bothArtifacts, weekly), map[string]string{"Idempotency-Key": uuid.NewString()})
	if res.status != http.StatusUnprocessableEntity || !bytes.Contains(res.body, []byte(other)) {
		t.Fatalf("a scenario without rules was accepted: %d %s", res.status, res.body)
	}
	if rounds := h.rounds(t, taskID); len(rounds) != 0 {
		t.Fatalf("a rejected selection left a round behind: %s", mustJSON(rounds))
	}

	key := map[string]string{"Idempotency-Key": uuid.NewString()}
	first := post(evaluation(artifacts, weekly), key)
	if first.status != http.StatusCreated {
		t.Fatalf("create: %d %s", first.status, first.body)
	}
	reordered := evaluation([]string{artifacts[1], artifacts[0]}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}})
	if replay := post(reordered, key); replay.status != http.StatusOK || h.json(replay)["run_id"] != h.json(first)["run_id"] {
		t.Fatalf("equivalent selection did not replay: %d %s", replay.status, replay.body)
	}
	changed := evaluation(artifacts, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 1}}})
	if conflict := post(changed, key); conflict.status != http.StatusConflict || h.json(conflict)["error"] != "idempotency_conflict" || h.json(conflict)["run_id"] != h.json(first)["run_id"] {
		t.Fatalf("changed selection: %d %s", conflict.status, conflict.body)
	}
	if conflict := h.admin(http.MethodPost, path+both["id"].(string)+"/evaluations", evaluation([]string{bothArtifacts[0]}, weekly), key); conflict.status != http.StatusConflict {
		t.Fatalf("another task replayed the round: %d %s", conflict.status, conflict.body)
	}
	if rounds := h.rounds(t, taskID); len(rounds) != 1 {
		t.Fatalf("replays created rounds: %s", mustJSON(rounds))
	}

	key = map[string]string{"Idempotency-Key": uuid.NewString()}
	responses := make(chan response, 6)
	for range 6 {
		go func() { responses <- post(reordered, key) }()
	}
	ids := map[string]bool{}
	for range 6 {
		res := <-responses
		if res.status != http.StatusCreated && res.status != http.StatusOK {
			t.Fatalf("concurrent: %d %s", res.status, res.body)
		}
		ids[h.json(res)["run_id"].(string)] = true
	}
	if len(ids) != 1 {
		t.Fatalf("concurrent requests created %d rounds", len(ids))
	}
}

func TestHTTP_EvaluationCoversPartialSchemaAndExtendedArtifacts(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "部分生成", 3, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, "", scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	ids := executionIDs(task)

	extendedBytes := mustJSON(loadRollingInputArtifact(t))
	kept := h.generate(t, ids[0], string(extendedBytes))["artifact_id"].(string)
	rejected := h.generate(t, ids[1], "not valid JSON <keep raw bytes>")["artifact_id"].(string)
	h.svc.EvaluatePending(ctx)

	row := h.taskRow(t, "", taskID)
	if generation := row["generation"].(map[string]any); generation["status"] != storage.PlanEvalGenerateQueued || generation["total"].(float64) != 3 || generation["artifacts"].(float64) != 2 || generation["failed"].(float64) != 0 {
		t.Fatalf("generation stage: %v", generation)
	}
	first := row["evaluation"].(map[string]any)
	if first["status"] != EvaluationWaiting || first["round"].(float64) != 1 || first["kind"] != EvaluationInitial ||
		first["selected"].(float64) != 3 || first["evaluated"].(float64) != 2 || first["waiting_for_artifacts"].(float64) != 1 ||
		count(first["summary"].(map[string]any), "pass") != 1 || count(first["summary"].(map[string]any), "fail") != 1 {
		t.Fatalf("first evaluation progress: %s", mustJSON(first))
	}
	if detail := h.json(h.admin(http.MethodGet, path, nil, nil)); !bytes.Equal(mustJSON(detail["evaluation"]), mustJSON(first)) {
		t.Fatalf("list and detail disagree on the first evaluation: %s", mustJSON(detail["evaluation"]))
	}
	if history := h.rounds(t, taskID); len(history) != 0 {
		t.Fatalf("the history repeated the first evaluation: %s", mustJSON(history))
	}

	h.svc.evaluateMu.Lock()
	created := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{kept, rejected}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()})
	h.svc.evaluateMu.Unlock()
	if created.status != http.StatusCreated {
		t.Fatalf("create: %d %s", created.status, created.body)
	}
	runID := h.json(created)["run_id"].(string)
	h.svc.EvaluatePending(ctx)
	round := h.json(h.admin(http.MethodGet, path+"/evaluations/"+runID, nil, nil))
	if round["status"] != storage.PlanEvalEvaluationDone || round["selected"].(float64) != 2 || round["evaluated"].(float64) != 2 || round["waiting_for_artifacts"] != nil {
		t.Fatalf("round: %s", mustJSON(round))
	}
	byArtifact := map[string]map[string]any{}
	for _, raw := range round["results"].([]any) {
		result := raw.(map[string]any)
		byArtifact[result["artifact_id"].(string)] = result
	}
	valid, invalid := byArtifact[kept], byArtifact[rejected]
	if valid["result"] != "pass" || len(verdicts(t, valid)) != 2 {
		t.Fatalf("extended artifact: %s", mustJSON(valid))
	}
	if invalid["result"] != "fail" || len(verdicts(t, invalid)) != 1 {
		t.Fatalf("schema-rejected artifact must only carry its archived Schema verdict: %s", mustJSON(invalid))
	}
	row = h.taskRow(t, "", taskID)
	if row["status"] != storage.PlanEvalTaskRunning || row["evaluation"].(map[string]any)["status"] != storage.PlanEvalEvaluationDone || row["evaluation"].(map[string]any)["waiting_for_artifacts"] != nil {
		t.Fatalf("list after the round: %s", mustJSON(row))
	}
	var report EvaluationReportView
	if res := h.admin(http.MethodGet, path+"/evaluations/"+runID+"/report", nil, nil); res.status != http.StatusOK || json.Unmarshal(res.body, &report) != nil {
		t.Fatalf("export: %d", res.status)
	}
	if report.ArtifactContents[kept] != string(extendedBytes) || report.ArtifactContents[rejected] != "not valid JSON <keep raw bytes>" {
		t.Fatalf("report lost original artifact bytes: %+v", report.ArtifactContents)
	}
	if len(report.Executions) != 2 {
		t.Fatalf("report executions: %+v", report.Executions)
	}
	for _, e := range report.Executions {
		if e.Artifact.ID == rejected && (e.Evaluate.Status != storage.PlanEvalEvaluateSkipped || e.Evaluate.Error == nil || e.Evaluate.Error.Code != "schema_invalid") {
			t.Fatalf("schema-rejected artifact must skip the business rules: %+v", e.Evaluate)
		}
	}

	failure := map[string]any{"agent_version": h.version, "worker_id": "worker-1", "submit_id": "submit-1", "lease_epoch": 1,
		"result": map[string]any{"kind": "failed", "error": map[string]string{"code": "model_timeout", "message": "生成模型调用超时。"}}}
	h.worker(http.MethodPost, internalPrefix+"/executions/claim", map[string]any{"snapshot_execution_id": ids[2], "agent_version": h.version, "worker_id": "worker-1", "claim_request_id": "claim-1"})
	if ack := h.json(h.worker(http.MethodPost, internalPrefix+"/executions/"+ids[2]+"/result", failure)); ack["generate_status"] != "failed" {
		t.Fatalf("failed generate ack: %v", ack)
	}
	detail := h.json(h.admin(http.MethodGet, path, nil, nil))
	if detail["status"] != storage.PlanEvalTaskDone || count(detail["summary"].(map[string]any), "error") != 1 {
		t.Fatalf("settled task: %s", mustJSON(detail))
	}
	initial := h.json(h.admin(http.MethodGet, path+"/evaluations/initial", nil, nil))
	for _, summary := range []map[string]any{initial["summary"].(map[string]any), detail["summary"].(map[string]any), detail["scenarios"].([]any)[0].(map[string]any)["summary"].(map[string]any)} {
		if count(summary, "pass") != 1 || count(summary, "fail") != 1 || count(summary, "error") != 1 || count(summary, "running") != 0 {
			t.Fatalf("history and detail disagree: %s", mustJSON(summary))
		}
	}
	row = h.taskRow(t, "", taskID)
	closed := row["evaluation"].(map[string]any)
	if row["status"] != storage.PlanEvalTaskDone || closed["status"] != storage.PlanEvalEvaluationDone || closed["round"].(float64) != 2 ||
		count(closed["summary"].(map[string]any), "pass") != 1 || count(closed["summary"].(map[string]any), "fail") != 1 || count(closed["summary"].(map[string]any), "error") != 0 {
		t.Fatalf("list after settlement: %s", mustJSON(row))
	}
	if progress := row["progress"].(map[string]any); progress["finished"].(float64) != 3 || progress["generate_failed"].(float64) != 1 || progress["rule_failed"].(float64) != 1 {
		t.Fatalf("progress: %v", progress)
	}
	if initial["status"] != storage.PlanEvalEvaluationDone || initial["evaluated"].(float64) != 3 || initial["waiting_for_artifacts"] != nil || len(h.rounds(t, taskID)) != 1 {
		t.Fatalf("closed first evaluation: %s", mustJSON(initial))
	}
	if rows := h.json(h.admin(http.MethodGet, adminPrefix+"/tasks?has_artifacts=true&limit=200", nil, nil))["tasks"].([]any); !listed(rows, taskID) {
		t.Fatalf("has_artifacts hid a task with artifacts")
	}
	empty := h.createTaskFor(t, ModeGenerateOnly, scene)
	withArtifacts := h.json(h.admin(http.MethodGet, adminPrefix+"/tasks?has_artifacts=true&limit=200", nil, nil))
	if listed(withArtifacts["tasks"].([]any), empty["id"].(string)) {
		t.Fatalf("has_artifacts listed a task without artifacts")
	}
	if withArtifacts["total"].(float64) >= h.json(h.admin(http.MethodGet, adminPrefix+"/tasks?limit=1", nil, nil))["total"].(float64) {
		t.Fatalf("has_artifacts total must count only tasks that saved artifacts: %v", withArtifacts["total"])
	}
	for _, raw := range h.json(h.admin(http.MethodGet, adminPrefix+"/tasks?has_artifacts=true&limit=2", nil, nil))["tasks"].([]any) {
		if row := raw.(map[string]any); row["generation"].(map[string]any)["artifacts"].(float64) == 0 {
			t.Fatalf("has_artifacts page lists a task without artifacts: %s", mustJSON(row))
		}
	}
	if res := h.admin(http.MethodGet, adminPrefix+"/tasks?has_artifacts=maybe", nil, nil); res.status != http.StatusBadRequest {
		t.Fatalf("invalid has_artifacts: %d %s", res.status, res.body)
	}
}

func listed(rows []any, taskID string) bool {
	for _, raw := range rows {
		if raw.(map[string]any)["id"] == taskID {
			return true
		}
	}
	return false
}

func TestHTTP_GenerateOnlyTaskIsJudgedByItsFirstStoredRound(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "仅生成", 1, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, ModeGenerateOnly, scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	artifact := h.generate(t, executionIDs(task)[0], validArtifact(t))["artifact_id"].(string)

	if rounds := h.rounds(t, taskID); len(rounds) != 0 {
		t.Fatalf("generate-only history: %s", mustJSON(rounds))
	}
	row := h.taskRow(t, "", taskID)
	if row["mode"] != ModeGenerateOnly || row["evaluation"].(map[string]any)["status"] != storage.PlanEvalEvaluatePending || row["evaluation"].(map[string]any)["round"].(float64) != 0 {
		t.Fatalf("generate-only list row: %s", mustJSON(row))
	}
	for _, suffix := range []string{"/evaluations/initial", "/evaluations/initial/report"} {
		if res := h.admin(http.MethodGet, path+suffix, nil, nil); res.status != http.StatusNotFound {
			t.Fatalf("%s: a generate-only task has no first evaluation of its own: %d", suffix, res.status)
		}
	}
	if res := h.admin(http.MethodGet, path+"/evaluations/"+uuid.NewString(), nil, nil); res.status != http.StatusNotFound {
		t.Fatalf("unknown round: %d", res.status)
	}
	created := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{artifact}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()})
	if created.status != http.StatusCreated || h.json(created)["number"].(float64) != 1 {
		t.Fatalf("first stored round of a generate-only task: %d %s", created.status, created.body)
	}
	h.svc.EvaluatePending(ctx)
	rounds := h.rounds(t, taskID)
	if len(rounds) != 1 || rounds[0]["kind"] != EvaluationStandalone || rounds[0]["number"].(float64) != 1 || rounds[0]["status"] != storage.PlanEvalEvaluationDone {
		t.Fatalf("generate-only history: %s", mustJSON(rounds))
	}
	row = h.taskRow(t, "", taskID)
	if row["status"] != storage.PlanEvalTaskDone || row["evaluation"].(map[string]any)["round"].(float64) != 1 || row["evaluation"].(map[string]any)["status"] != storage.PlanEvalEvaluationDone {
		t.Fatalf("list after the round: %s", mustJSON(row))
	}
	if detail := h.json(h.admin(http.MethodGet, path, nil, nil)); detail["result"] != "pending" {
		t.Fatalf("a stored round rewrote the task's own result: %s", mustJSON(detail))
	}
	other := h.createTaskFor(t, ModeGenerateOnly, scene)
	otherArtifact := h.generate(t, executionIDs(other)[0], validArtifact(t))["artifact_id"].(string)
	if res := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{otherArtifact}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()}); res.status != http.StatusUnprocessableEntity {
		t.Fatalf("another task's artifact was accepted: %d %s", res.status, res.body)
	}
	otherRun := h.json(h.admin(http.MethodPost, adminPrefix+"/tasks/"+other["id"].(string)+"/evaluations", evaluation([]string{otherArtifact}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()}))["run_id"].(string)
	for _, suffix := range []string{"", "/report"} {
		if res := h.admin(http.MethodGet, path+"/evaluations/"+otherRun+suffix, nil, nil); res.status != http.StatusNotFound {
			t.Fatalf("round of another task readable: %d %s", res.status, res.body)
		}
	}
}

func TestHTTP_LegacyTaskArtifactsCanBeReevaluated(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	const legacyScenario = "legacy-single-scene"
	taskID, executionID := uuid.NewString(), uuid.NewString()
	legacy, _, err := h.svc.store.CreatePlanEvalTask(ctx, &storage.PlanEvalTaskCreate{
		Task: &storage.PlanEvalTask{
			ID: taskID, AgentVersion: h.version, ScenarioID: legacyScenario,
			Submitter: "admin", IdempotencyKey: uuid.NewString(), ParamsFingerprint: "legacy",
		},
		LaunchConfig: &storage.PlanEvalLaunchConfig{ID: uuid.NewString(), AgentVersion: h.version, Replicas: 1, EnvNames: "[]"},
		Executions: []*storage.PlanEvalExecution{{
			ID: executionID, ScenarioID: legacyScenario, SnapshotID: "old-source-id", SnapshotName: "旧跑者",
			GenerateStatus: storage.PlanEvalGenerateQueued, EvaluateStatus: storage.PlanEvalEvaluatePending,
			AsOf: "2026-10-23T23:59:59+08:00", RequestJSON: `{"requested_mode":"new_season"}`, SnapshotJSON: string(mustJSON(testSnapshot(t))),
		}},
		FrozenRules: []*storage.PlanEvalFrozenRule{{CheckID: PresetRuleID, Version: 1, ArtifactType: "master_plan", Source: presetRuleSource}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.store.RecordPlanEvalLaunch(ctx, legacy.ID, ""); err != nil {
		t.Fatal(err)
	}
	artifact := h.generate(t, executionID, validArtifact(t))["artifact_id"].(string)
	h.svc.EvaluatePending(ctx)
	path := adminPrefix + "/tasks/" + taskID
	firstReport := h.admin(http.MethodGet, path+"/report", nil, nil)
	if firstReport.status != http.StatusOK {
		t.Fatalf("legacy report: %d %s", firstReport.status, firstReport.body)
	}
	first := h.json(h.admin(http.MethodGet, path+"/evaluations/initial", nil, nil))
	if len(first["results"].([]any)) != 1 || len(first["results"].([]any)[0].(map[string]any)["checks"].([]any)) != 2 {
		t.Fatalf("legacy first evaluation: %s", mustJSON(first))
	}
	for _, raw := range first["scenario_checks"].([]any) {
		if raw.(map[string]any)["scenario_id"] != legacyScenario {
			t.Fatalf("legacy rules lost their scenario: %v", raw)
		}
	}
	created := h.admin(http.MethodPost, path+"/evaluations", evaluation([]string{artifact}, ScenarioChecks{ScenarioID: legacyScenario, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}}}),
		map[string]string{"Idempotency-Key": uuid.NewString()})
	if created.status != http.StatusCreated || h.json(created)["number"].(float64) != 2 {
		t.Fatalf("legacy re-evaluation: %d %s", created.status, created.body)
	}
	h.svc.EvaluatePending(ctx)
	rounds := h.rounds(t, taskID)
	if len(rounds) != 1 || rounds[0]["status"] != storage.PlanEvalEvaluationDone {
		t.Fatalf("legacy re-evaluation: %s", mustJSON(rounds))
	}
	runPath := path + "/evaluations/" + rounds[0]["run_id"].(string)
	second := h.json(h.admin(http.MethodGet, runPath, nil, nil))["results"].([]any)[0].(map[string]any)
	var report EvaluationReportView
	if res := h.admin(http.MethodGet, runPath+"/report", nil, nil); res.status != http.StatusOK || json.Unmarshal(res.body, &report) != nil || len(report.Executions) != 1 {
		t.Fatalf("legacy re-evaluation report: %d", res.status)
	}
	if report.Executions[0].SnapshotName != "旧跑者" || verdicts(t, second)[PresetRuleID] != "v2:pass" {
		t.Fatalf("legacy re-evaluation: %s / %+v", mustJSON(second), report.Executions)
	}
	if after := h.admin(http.MethodGet, path+"/report", nil, nil); !bytes.Equal(after.body, firstReport.body) {
		t.Fatal("legacy task report changed after re-evaluation")
	}
}

func TestHTTP_EvaluationRoundKeepsItsEvaluatorVersion(t *testing.T) {
	h := openHarness(t)
	ctx := context.Background()
	if err := h.svc.SeedRules(ctx); err != nil {
		t.Fatal(err)
	}
	scene := h.scenarioWith(t, "版本固定", 2, RuleRef{ID: PresetRuleID, Version: 2})
	task := h.createTaskFor(t, ModeGenerateOnly, scene)
	taskID := task["id"].(string)
	path := adminPrefix + "/tasks/" + taskID
	artifacts := []string{}
	for _, executionID := range executionIDs(task) {
		artifacts = append(artifacts, h.generate(t, executionID, validArtifact(t))["artifact_id"].(string))
	}
	body := evaluation([]string{artifacts[0]}, ScenarioChecks{ScenarioID: scene, Checks: []RuleRef{{ID: PresetRuleID, Version: 2}, RuleRef{ID: "no_run_days", Version: 1}}})
	if _, err := h.svc.store.ClaimPlanEvalEvaluationRuns(ctx, time.Now(), time.Hour, "leftover-sweeper", 1000); err != nil {
		t.Fatal(err)
	}
	startRound := func() string {
		h.t.Helper()
		res := h.admin(http.MethodPost, path+"/evaluations", body, map[string]string{"Idempotency-Key": uuid.NewString()})
		if res.status != http.StatusCreated {
			h.svc.evaluateMu.Unlock()
			h.t.Fatalf("create: %d %s", res.status, res.body)
		}
		runID := h.json(res)["run_id"].(string)
		work, err := h.svc.store.ClaimPlanEvalEvaluationRuns(ctx, time.Now().Add(-time.Hour), time.Minute, "2026.12.1", 50)
		if err != nil {
			h.svc.evaluateMu.Unlock()
			h.t.Fatal(err)
		}
		for _, claimed := range work {
			if claimed.RunID != runID {
				continue
			}
			partial := evaluationResultRow(CheckResult{CheckID: PresetRuleID, Version: 2, Status: "pass", Reason: "saved by the lost evaluator"}, runID, artifacts[0])
			if err := h.svc.store.SavePlanEvalEvaluationResults(ctx, runID, claimed.LeaseUntil, []storage.PlanEvalEvaluationResult{*partial}, time.Now().Add(-time.Hour)); err != nil {
				h.svc.evaluateMu.Unlock()
				h.t.Fatal(err)
			}
			return runID
		}
		h.svc.evaluateMu.Unlock()
		h.t.Fatalf("round %s was not claimed", runID)
		return ""
	}
	h.svc.evaluateMu.Lock()
	abandoned := startRound()
	h.svc.cfg.EvaluatorVersion = "2026.12.2"
	h.svc.evaluateMu.Unlock()
	h.svc.EvaluatePending(ctx)
	round := h.json(h.admin(http.MethodGet, path+"/evaluations/"+abandoned, nil, nil))
	failure := round["error"].(map[string]any)
	if round["status"] != storage.PlanEvalEvaluationFailed || failure["code"] != storage.PlanEvalEvaluatorVersionUnavailable || failure["message"] == "" ||
		round["evaluated"].(float64) != 1 || round["result"] != "error" || count(round["summary"].(map[string]any), "error") != 1 {
		t.Fatalf("abandoned round: %s", mustJSON(round))
	}
	lost := round["results"].([]any)[0].(map[string]any)
	if len(verdicts(t, lost)) != 2 {
		t.Fatalf("abandoned artifact: %s", mustJSON(lost))
	}
	var report EvaluationReportView
	if res := h.admin(http.MethodGet, path+"/evaluations/"+abandoned+"/report", nil, nil); res.status != http.StatusOK || json.Unmarshal(res.body, &report) != nil {
		t.Fatalf("a failed round is final and exportable: %d %s", res.status, res.body)
	}
	if stage := report.Executions[0].Evaluate; stage.Status != storage.PlanEvalEvaluateFailed || stage.Error == nil || stage.Error.Code != storage.PlanEvalEvaluatorVersionUnavailable {
		t.Fatalf("abandoned artifact in the report: %+v", stage)
	}
	if stage := h.taskRow(t, "", taskID)["evaluation"].(map[string]any); stage["status"] != storage.PlanEvalEvaluationFailed ||
		!bytes.Equal(mustJSON(stage["error"]), mustJSON(failure)) {
		t.Fatalf("list after the abandoned round: %s", mustJSON(stage))
	}

	h.svc.evaluateMu.Lock()
	h.svc.cfg.EvaluatorVersion = "2026.12.1"
	resumed := startRound()
	h.svc.evaluateMu.Unlock()
	h.svc.EvaluatePending(ctx)
	round = h.json(h.admin(http.MethodGet, path+"/evaluations/"+resumed, nil, nil))
	if round["status"] != storage.PlanEvalEvaluationDone || round["service_version"] != "2026.12.1" || round["evaluated"].(float64) != 1 {
		t.Fatalf("resumed round: %s", mustJSON(round))
	}
	got := verdicts(t, round["results"].([]any)[0].(map[string]any))
	if len(got) != 3 || !strings.HasPrefix(got["no_run_days"], "v1:") || got[PresetRuleID] != "v2:pass" {
		t.Fatalf("resumed verdicts: %v", got)
	}
	results, err := h.svc.store.ListPlanEvalEvaluationResults(ctx, []string{resumed})
	if err != nil || len(results) != 3 {
		t.Fatalf("a check was recorded twice: %d (%v)", len(results), err)
	}
}

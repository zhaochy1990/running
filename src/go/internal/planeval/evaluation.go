package planeval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
	"go.uber.org/zap"
)

const InitialEvaluationID = "initial"

const (
	EvaluationInitial    = "initial"
	EvaluationStandalone = "standalone"

	EvaluationWaiting = "waiting"
)

type ScenarioChecks struct {
	ScenarioID string    `json:"scenario_id"`
	Checks     []RuleRef `json:"checks"`
}

type CreateEvaluationRequest struct {
	ArtifactIDs    []string         `json:"artifact_ids"`
	ScenarioChecks []ScenarioChecks `json:"scenario_checks"`
}

type evaluationSelection struct {
	TaskID         string           `json:"task_id"`
	ArtifactIDs    []string         `json:"artifact_ids"`
	ScenarioChecks []ScenarioChecks `json:"scenario_checks"`
}

func normalizeEvaluation(taskID string, req CreateEvaluationRequest) (evaluationSelection, *Error) {
	if len(req.ArtifactIDs) == 0 {
		return evaluationSelection{}, fail(422, "invalid_request", "artifact_ids: 至少选择一份产物")
	}
	if e := uniqueIDs("artifact_ids", req.ArtifactIDs); e != nil {
		return evaluationSelection{}, e
	}
	if len(req.ScenarioChecks) == 0 {
		return evaluationSelection{}, fail(422, "invalid_request", "scenario_checks: 至少为一个场景选择规则")
	}
	groups := append([]ScenarioChecks(nil), req.ScenarioChecks...)
	seen := make(map[string]bool, len(groups))
	for i, group := range groups {
		if group.ScenarioID == "" || strings.TrimSpace(group.ScenarioID) != group.ScenarioID || seen[group.ScenarioID] {
			return evaluationSelection{}, fail(422, "invalid_reference", fmt.Sprintf("scenario_checks[%d]: scenario_id 为空、含首尾空白或重复 %q", i, group.ScenarioID))
		}
		seen[group.ScenarioID] = true
		if len(group.Checks) == 0 {
			return evaluationSelection{}, fail(422, "invalid_request", fmt.Sprintf("scenario_checks[%d]: 场景 %s 至少选择一条规则", i, group.ScenarioID))
		}
		checks := make(map[string]bool, len(group.Checks))
		for j, ref := range group.Checks {
			if ref.ID == "" || strings.TrimSpace(ref.ID) != ref.ID || ref.Version < 1 || checks[ref.ID] {
				return evaluationSelection{}, fail(422, "invalid_reference", fmt.Sprintf("scenario_checks[%d].checks[%d]: 规则 ID 为空、版本须为正整数，同一场景内不重复 %q", i, j, ref.ID))
			}
			checks[ref.ID] = true
		}
		sort.Slice(group.Checks, func(a, b int) bool { return group.Checks[a].ID < group.Checks[b].ID })
		groups[i] = group
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a].ScenarioID < groups[b].ScenarioID })
	ids := append([]string(nil), req.ArtifactIDs...)
	sort.Strings(ids)
	return evaluationSelection{TaskID: taskID, ArtifactIDs: ids, ScenarioChecks: groups}, nil
}

func evaluationFingerprint(selection evaluationSelection) string {
	sum := sha256.Sum256(mustJSON(selection))
	return "v1:" + hex.EncodeToString(sum[:])
}

func (s *Service) CreateEvaluation(ctx context.Context, submitter, idempotencyKey, taskID string, req CreateEvaluationRequest) (view *EvaluationRunView, replayed bool, err *Error) {
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return nil, false, fail(400, "invalid_request", "Idempotency-Key 请求头必填，且不超过 128 字符")
	}
	task, terr := s.store.GetPlanEvalTask(ctx, taskID)
	if terr != nil {
		return nil, false, s.mapStorageError(terr)
	}
	selection, e := normalizeEvaluation(task.ID, req)
	if e != nil {
		return nil, false, e
	}
	fingerprint := evaluationFingerprint(selection)
	existing, lookupErr := s.store.FindPlanEvalEvaluationRunByKey(ctx, submitter, idempotencyKey)
	if lookupErr == nil {
		if existing.ParamsFingerprint != fingerprint {
			return nil, false, s.mapStorageError(&storage.PlanEvalEvaluationConflictError{ExistingRunID: existing.ID})
		}
		detail, e := s.EvaluationRun(ctx, task.ID, existing.ID)
		if e != nil {
			return nil, false, e
		}
		return &detail.EvaluationRunView, true, nil
	}
	if !errors.Is(lookupErr, storage.ErrPlanEvalNotFound) {
		return nil, false, s.internal(lookupErr)
	}
	create, e := s.resolveEvaluation(ctx, task, selection, storage.PlanEvalEvaluationRun{
		ID: uuid.NewString(), TaskID: task.ID, Submitter: submitter, IdempotencyKey: idempotencyKey, ParamsFingerprint: fingerprint,
	})
	if e != nil {
		return nil, false, e
	}
	run, replayed, derr := s.store.CreatePlanEvalEvaluationRun(ctx, create)
	if derr != nil {
		return nil, false, s.mapStorageError(derr)
	}
	detail, e := s.EvaluationRun(ctx, task.ID, run.ID)
	if e != nil {
		return nil, replayed, e
	}
	if !replayed {
		go s.EvaluatePending(context.Background())
	}
	return &detail.EvaluationRunView, replayed, nil
}

func (s *Service) resolveEvaluation(ctx context.Context, task *storage.PlanEvalTask, selection evaluationSelection, run storage.PlanEvalEvaluationRun) (*storage.PlanEvalEvaluationRunCreate, *Error) {
	artifacts, err := s.store.ListPlanEvalArtifactsByIDs(ctx, selection.ArtifactIDs)
	if err != nil {
		return nil, s.internal(err)
	}
	byID := make(map[string]*storage.PlanEvalArtifact, len(artifacts))
	for i := range artifacts {
		byID[artifacts[i].ID] = &artifacts[i]
	}
	executions, err := s.store.ListPlanEvalExecutionSummaries(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	executionByID := make(map[string]*storage.PlanEvalExecution, len(executions))
	for i := range executions {
		executionByID[executions[i].ID] = &executions[i]
	}
	frozen := make([]storage.PlanEvalEvaluationArtifact, 0, len(selection.ArtifactIDs))
	scenarioTypes := make(map[string]string)
	for _, id := range selection.ArtifactIDs {
		artifact := byID[id]
		if artifact == nil || artifact.TaskID != task.ID || executionByID[artifact.ExecutionID] == nil {
			return nil, fail(422, "invalid_request", "产物 "+id+" 不属于任务 "+task.ID)
		}
		execution := executionByID[artifact.ExecutionID]
		frozen = append(frozen, storage.PlanEvalEvaluationArtifact{
			ArtifactID: artifact.ID, ExecutionID: execution.ID, ScenarioID: execution.ScenarioID,
			ArtifactType: artifact.ArtifactType, Sha256: artifact.Sha256, SchemaValid: artifact.SchemaValid,
		})
		scenarioTypes[execution.ScenarioID] = artifact.ArtifactType
	}
	type ruleKey struct {
		id      string
		version int
	}
	resolved := make(map[ruleKey]*storage.PlanEvalRule)
	rules := make([]storage.PlanEvalFrozenRule, 0)
	judged := make(map[string]bool, len(selection.ScenarioChecks))
	for _, group := range selection.ScenarioChecks {
		artifactType, selected := scenarioTypes[group.ScenarioID]
		if !selected {
			return nil, fail(422, "invalid_request", "scenario_checks: 场景 "+group.ScenarioID+" 没有选中的产物")
		}
		judged[group.ScenarioID] = true
		for _, ref := range group.Checks {
			key := ruleKey{ref.ID, ref.Version}
			rule, looked := resolved[key]
			if !looked {
				stored, err := s.store.GetPlanEvalRule(ctx, ref.ID, ref.Version)
				if err != nil && !errors.Is(err, storage.ErrPlanEvalNotFound) {
					return nil, s.internal(err)
				}
				rule = stored
				resolved[key] = rule
			}
			if rule == nil || rule.ID != ref.ID {
				return nil, fail(422, "invalid_reference", fmt.Sprintf("场景 %s: 规则 %s v%d 不存在，须使用原始 ID", group.ScenarioID, ref.ID, ref.Version))
			}
			if !ruleAppliesTo(rule.ArtifactType, artifactType) {
				return nil, fail(422, "invalid_request", fmt.Sprintf("规则 %s v%d 适用于 %s，场景 %s 的产物是 %s", ref.ID, ref.Version, rule.ArtifactType, group.ScenarioID, artifactType))
			}
			rules = append(rules, storage.PlanEvalFrozenRule{ScenarioID: group.ScenarioID, CheckID: rule.ID, Version: rule.Version, ArtifactType: rule.ArtifactType, Source: rule.Source})
		}
	}
	for scenario := range scenarioTypes {
		if !judged[scenario] {
			return nil, fail(422, "invalid_request", "scenario_checks: 场景 "+scenario+" 缺少规则选择")
		}
	}
	for i := range frozen {
		for _, rule := range rules {
			if frozen[i].SchemaValid && rule.ScenarioID == frozen[i].ScenarioID && ruleAppliesTo(rule.ArtifactType, frozen[i].ArtifactType) {
				frozen[i].CheckIDs = append(frozen[i].CheckIDs, rule.CheckID)
			}
		}
	}
	archived, err := s.store.ListPlanEvalCheckResults(ctx, selection.ArtifactIDs)
	if err != nil {
		return nil, s.internal(err)
	}
	verdicts := make(map[string]*storage.PlanEvalCheckResult, len(archived))
	for i := range archived {
		if archived[i].CheckID == SchemaCheckID {
			verdicts[archived[i].ArtifactID] = &archived[i]
		}
	}
	schemaResults := make([]storage.PlanEvalEvaluationResult, 0, len(frozen))
	for _, artifact := range frozen {
		result := storage.PlanEvalEvaluationResult{RunID: run.ID, ArtifactID: artifact.ArtifactID, CheckID: SchemaCheckID, Status: storage.PlanEvalCheckPass}
		if verdict := verdicts[artifact.ArtifactID]; verdict != nil {
			result.RuleVersion, result.Status, result.Reason = verdict.RuleVersion, verdict.Status, verdict.Reason
			result.DetailJSON, result.ErrorJSON = verdict.DetailJSON, verdict.ErrorJSON
		} else if !artifact.SchemaValid {
			result.Status, result.Reason, result.DetailJSON = storage.PlanEvalCheckFail, "产物不符合现有契约。", byID[artifact.ArtifactID].SchemaErrors
		}
		schemaResults = append(schemaResults, result)
	}
	return &storage.PlanEvalEvaluationRunCreate{Run: &run, Artifacts: frozen, Rules: rules, SchemaResults: schemaResults}, nil
}

type EvaluationRuleView struct {
	ID           string `json:"id"`
	Version      int    `json:"version"`
	ArtifactType string `json:"artifact_type,omitempty"`
	Source       string `json:"source,omitempty"`
}

type EvaluationScenarioChecksView struct {
	ScenarioID string               `json:"scenario_id"`
	Checks     []EvaluationRuleView `json:"checks"`
}

type EvaluationResultView struct {
	ArtifactID  string            `json:"artifact_id"`
	ExecutionID string            `json:"execution_id"`
	Result      string            `json:"result"`
	Checks      []CheckResultView `json:"checks"`
}

type EvaluationRunView struct {
	RunID               string                         `json:"run_id"`
	TaskID              string                         `json:"task_id"`
	Kind                string                         `json:"kind"`
	Number              int                            `json:"number"`
	Status              string                         `json:"status"`
	ArtifactIDs         []string                       `json:"artifact_ids"`
	Selected            int                            `json:"selected"`
	Evaluated           int                            `json:"evaluated"`
	Summary             ResultSummary                  `json:"summary"`
	Result              string                         `json:"result"`
	ScenarioChecks      []EvaluationScenarioChecksView `json:"scenario_checks"`
	ServiceVersion      string                         `json:"service_version"`
	WaitingForArtifacts int                            `json:"waiting_for_artifacts,omitempty"`
	Error               *StageError                    `json:"error,omitempty"`
	CreatedAt           time.Time                      `json:"created_at"`
	UpdatedAt           time.Time                      `json:"updated_at"`
	CompletedAt         *time.Time                     `json:"completed_at"`
}

type EvaluationRunDetailView struct {
	EvaluationRunView
	Results []EvaluationResultView `json:"results"`
}

func statusForWorkbench(status string) string {
	switch status {
	case storage.PlanEvalEvaluationQueued, EvaluationWaiting:
		return storage.PlanEvalEvaluationRunning
	}
	return status
}

func scenarioChecksView(rules []storage.PlanEvalFrozenRule, legacyScenario string, withSource bool) []EvaluationScenarioChecksView {
	groups := make([]EvaluationScenarioChecksView, 0)
	index := make(map[string]int, len(rules))
	for _, rule := range rules {
		scenario := rule.ScenarioID
		if scenario == "" {
			scenario = legacyScenario
		}
		i, found := index[scenario]
		if !found {
			i = len(groups)
			index[scenario] = i
			groups = append(groups, EvaluationScenarioChecksView{ScenarioID: scenario, Checks: []EvaluationRuleView{}})
		}
		view := EvaluationRuleView{ID: rule.CheckID, Version: rule.Version}
		if withSource {
			view.ArtifactType, view.Source = rule.ArtifactType, rule.Source
		}
		groups[i].Checks = append(groups[i].Checks, view)
	}
	return groups
}

func evaluationResults(executions []ExecutionView) []EvaluationResultView {
	results := make([]EvaluationResultView, 0, len(executions))
	for _, execution := range executions {
		if execution.Artifact != nil {
			results = append(results, EvaluationResultView{ArtifactID: execution.Artifact.ID, ExecutionID: execution.ID, Result: execution.Result, Checks: execution.Checks})
		}
	}
	return results
}

func runError(run storage.PlanEvalEvaluationRun) *StageError {
	if run.ErrorCode == "" {
		return nil
	}
	message := run.ErrorMessage
	if message == "" && run.ErrorCode == storage.PlanEvalEvaluatorVersionUnavailable {
		message = "开始本轮评估的测评服务版本已不在运行，本轮未跑完。请用同一份产物重新发起评估。"
	}
	return &StageError{Code: run.ErrorCode, Message: message}
}

func tallyRound(executions []ExecutionView) (selected, evaluated, waiting int, summary ResultSummary) {
	for _, e := range executions {
		if !storage.PlanEvalGenerateTerminal(e.Generate.Status) {
			waiting++
		}
		switch e.Result {
		case "pass", "fail", "error":
			evaluated++
		}
		summary.add(e.Result)
	}
	return len(executions), evaluated, waiting, summary
}

func evaluationResultsByRound(results []storage.PlanEvalEvaluationResult) map[string]map[string][]storage.PlanEvalEvaluationResult {
	grouped := make(map[string]map[string][]storage.PlanEvalEvaluationResult)
	for _, result := range results {
		byArtifact := grouped[result.RunID]
		if byArtifact == nil {
			byArtifact = make(map[string][]storage.PlanEvalEvaluationResult)
			grouped[result.RunID] = byArtifact
		}
		byArtifact[result.ArtifactID] = append(byArtifact[result.ArtifactID], result)
	}
	return grouped
}

func runExecutions(run storage.PlanEvalEvaluationRun, artifacts []storage.PlanEvalEvaluationArtifact, results map[string][]storage.PlanEvalEvaluationResult,
	executions map[string]*storage.PlanEvalExecution, metas map[string]*storage.PlanEvalArtifact,
) []ExecutionView {
	views := make([]ExecutionView, 0, len(artifacts))
	for _, artifact := range artifacts {
		done := results[artifact.ArtifactID]
		checks := make([]CheckResultView, 0, len(done))
		for _, result := range done {
			checks = append(checks, checkResultFields(result.CheckID, result.RuleVersion, result.Status, result.Reason, result.DetailJSON, result.ErrorJSON))
		}
		var execution storage.PlanEvalExecution
		if source := executions[artifact.ExecutionID]; source != nil {
			execution = *source
		}
		execution.GenerateStatus = storage.PlanEvalGenerateDone
		switch {
		case !artifact.SchemaValid:
			execution.EvaluateStatus = storage.PlanEvalEvaluateSkipped
		case len(done) == 1+len(artifact.CheckIDs):
			execution.EvaluateStatus = storage.PlanEvalEvaluateDone
		case run.Status == storage.PlanEvalEvaluationFailed:
			execution.EvaluateStatus = storage.PlanEvalEvaluateFailed
		case run.Status == storage.PlanEvalEvaluationRunning:
			execution.EvaluateStatus = storage.PlanEvalEvaluateRunning
		default:
			execution.EvaluateStatus = storage.PlanEvalEvaluatePending
		}
		meta := &storage.PlanEvalArtifact{ID: artifact.ArtifactID, ArtifactType: artifact.ArtifactType, Sha256: artifact.Sha256, SchemaValid: artifact.SchemaValid}
		if stored := metas[artifact.ArtifactID]; stored != nil {
			meta.SizeBytes = stored.SizeBytes
		}
		view := assembleExecution(execution, meta, checks)
		if execution.EvaluateStatus == storage.PlanEvalEvaluateFailed {
			view.Evaluate.Error = runError(run)
		}
		views = append(views, view)
	}
	return views
}

func (s *Service) roundView(task *storage.PlanEvalTask, run storage.PlanEvalEvaluationRun, results map[string][]storage.PlanEvalEvaluationResult,
	executions map[string]*storage.PlanEvalExecution, metas map[string]*storage.PlanEvalArtifact, withSource bool,
) (*EvaluationRunView, []ExecutionView, *Error) {
	artifacts, err := run.Selection()
	if err != nil {
		return nil, nil, s.internal(err)
	}
	rules, err := run.RuleSet()
	if err != nil {
		return nil, nil, s.internal(err)
	}
	views := runExecutions(run, artifacts, results, executions, metas)
	_, evaluated, _, summary := tallyRound(views)
	ids := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		ids = append(ids, artifact.ArtifactID)
	}
	return &EvaluationRunView{
		RunID: run.ID, TaskID: task.ID, Kind: EvaluationStandalone, Number: run.Round, Status: statusForWorkbench(run.Status),
		ArtifactIDs: ids, Selected: len(artifacts), Evaluated: evaluated, Summary: summary, Result: summary.result(),
		ScenarioChecks: scenarioChecksView(rules, task.ScenarioID, withSource), ServiceVersion: run.EvaluatorVersion, Error: runError(run),
		CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt, CompletedAt: run.CompletedAt,
	}, views, nil
}

func (s *Service) roundContext(ctx context.Context, taskID string) (map[string]*storage.PlanEvalExecution, map[string]*storage.PlanEvalArtifact, *Error) {
	executions, err := s.store.ListPlanEvalExecutionSummaries(ctx, taskID)
	if err != nil {
		return nil, nil, s.internal(err)
	}
	metas, err := s.store.ListPlanEvalArtifactMetas(ctx, taskID)
	if err != nil {
		return nil, nil, s.internal(err)
	}
	executionByID := make(map[string]*storage.PlanEvalExecution, len(executions))
	for i := range executions {
		executionByID[executions[i].ID] = &executions[i]
	}
	metaByID := make(map[string]*storage.PlanEvalArtifact, len(metas))
	for i := range metas {
		metaByID[metas[i].ID] = &metas[i]
	}
	return executionByID, metaByID, nil
}

func hasArtifacts(executions []ExecutionView) bool {
	for _, e := range executions {
		if e.Artifact != nil {
			return true
		}
	}
	return false
}

func (s *Service) initialEvaluation(ctx context.Context, task *storage.PlanEvalTask) (*EvaluationRunDetailView, *Error) {
	detail, err := s.taskDetail(ctx, task.ID, false)
	if err != nil {
		return nil, err
	}
	_, progress, perr := taskStages(task.Status, task.GenerateOnly(), detail.Executions, nil, nil)
	if perr != nil {
		return nil, s.internal(perr)
	}
	results := evaluationResults(detail.Executions)
	ids := make([]string, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.ArtifactID)
	}
	first := EvaluationRunView{
		RunID: InitialEvaluationID, TaskID: task.ID, Kind: EvaluationInitial, Number: 1, Status: statusForWorkbench(progress.Status),
		ArtifactIDs: ids, Selected: progress.Selected, Evaluated: progress.Evaluated, WaitingForArtifacts: progress.WaitingForArtifacts,
		Summary: progress.Summary, Result: detail.Result, ScenarioChecks: scenarioChecksView(detail.FrozenRules, task.ScenarioID, false),
		CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt, CompletedAt: task.CompletedAt,
	}
	return &EvaluationRunDetailView{EvaluationRunView: first, Results: results}, nil
}

func (s *Service) EvaluationHistory(ctx context.Context, taskID string) ([]EvaluationRunView, *Error) {
	task, err := s.store.GetPlanEvalTask(ctx, taskID)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	runs, err := s.store.ListPlanEvalEvaluationRuns(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	views := []EvaluationRunView{}
	if len(runs) == 0 {
		return views, nil
	}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	results, err := s.store.ListPlanEvalEvaluationResults(ctx, ids)
	if err != nil {
		return nil, s.internal(err)
	}
	grouped := evaluationResultsByRound(results)
	executions, metas, e := s.roundContext(ctx, task.ID)
	if e != nil {
		return nil, e
	}
	for _, run := range runs {
		view, _, e := s.roundView(task, run, grouped[run.ID], executions, metas, false)
		if e != nil {
			return nil, e
		}
		views = append(views, *view)
	}
	return views, nil
}

func (s *Service) storedRound(ctx context.Context, task *storage.PlanEvalTask, run storage.PlanEvalEvaluationRun, withSource bool) (*EvaluationRunView, []ExecutionView, *Error) {
	results, err := s.store.ListPlanEvalEvaluationResults(ctx, []string{run.ID})
	if err != nil {
		return nil, nil, s.internal(err)
	}
	executions, metas, e := s.roundContext(ctx, task.ID)
	if e != nil {
		return nil, nil, e
	}
	return s.roundView(task, run, evaluationResultsByRound(results)[run.ID], executions, metas, withSource)
}

func (s *Service) EvaluationRun(ctx context.Context, taskID, runID string) (*EvaluationRunDetailView, *Error) {
	task, err := s.store.GetPlanEvalTask(ctx, taskID)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	if runID == InitialEvaluationID {
		if task.GenerateOnly() {
			return nil, s.mapStorageError(storage.ErrPlanEvalNotFound)
		}
		return s.initialEvaluation(ctx, task)
	}
	run, err := s.store.GetPlanEvalEvaluationRun(ctx, runID)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	if run.TaskID != task.ID {
		return nil, s.mapStorageError(storage.ErrPlanEvalNotFound)
	}
	view, executions, e := s.storedRound(ctx, task, *run, false)
	if e != nil {
		return nil, e
	}
	return &EvaluationRunDetailView{EvaluationRunView: *view, Results: evaluationResults(executions)}, nil
}

func (s *Service) evaluateRound(ctx context.Context, work storage.PlanEvalEvaluationRoundWork) {
	ctx, cancel := context.WithDeadline(ctx, work.LeaseUntil)
	defer cancel()
	saved := true
	for _, unit := range work.Units {
		input := CheckInput{
			Artifact: json.RawMessage(unit.Content), Snapshot: json.RawMessage(unit.SnapshotJSON),
			Scenario: ScenarioInput{ScenarioID: unit.ScenarioID, Request: json.RawMessage(unit.RequestJSON)},
			AsOf:     unit.AsOf,
		}
		save := func(ctx context.Context, verdict CheckResult) error {
			result := evaluationResultRow(verdict, work.RunID, unit.ArtifactID)
			return s.store.SavePlanEvalEvaluationResults(ctx, work.RunID, work.LeaseUntil, []storage.PlanEvalEvaluationResult{*result}, time.Now().UTC())
		}
		if err := s.runRules(ctx, input, unit.ArtifactType, unit.Rules, save); err != nil {
			saved = false
			s.log.Error("plan-eval: save check result", zap.String("evaluation", work.RunID), zap.Error(err))
		}
	}
	if saved && ctx.Err() == nil {
		s.log.Info("plan-eval evaluation round finished", zap.String("evaluation", work.RunID), zap.Int("units", len(work.Units)))
	}
}

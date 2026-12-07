package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PlanEvalEvaluationConflictError struct{ ExistingRunID string }

func (e *PlanEvalEvaluationConflictError) Error() string {
	return fmt.Sprintf("storage: idempotency key already used by evaluation %s with a different selection", e.ExistingRunID)
}

type PlanEvalEvaluationRunCreate struct {
	Run           *PlanEvalEvaluationRun
	Artifacts     []PlanEvalEvaluationArtifact
	Rules         []PlanEvalFrozenRule
	SchemaResults []PlanEvalEvaluationResult
}

func nextEvaluationRound(task PlanEvalTask, latest int) int {
	if latest == 0 && !task.GenerateOnly() {
		return 2
	}
	return latest + 1
}

func (s *Store) CreatePlanEvalEvaluationRun(ctx context.Context, in *PlanEvalEvaluationRunCreate) (run *PlanEvalEvaluationRun, replayed bool, err error) {
	artifacts, err := json.Marshal(in.Artifacts)
	if err != nil {
		return nil, false, err
	}
	rules, err := json.Marshal(in.Rules)
	if err != nil {
		return nil, false, err
	}
	in.Run.ArtifactsJSON, in.Run.RulesJSON = string(artifacts), string(rules)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var task PlanEvalTask
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "mode").First(&task, "id = ?", in.Run.TaskID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrPlanEvalNotFound
			}
			return fmt.Errorf("storage: lock plan_eval_tasks for evaluation: %w", err)
		}
		existing, found, err := findPlanEvalEvaluationRunByKey(tx, in.Run.Submitter, in.Run.IdempotencyKey)
		if err != nil {
			return err
		}
		if found {
			if existing.ParamsFingerprint != in.Run.ParamsFingerprint {
				return &PlanEvalEvaluationConflictError{ExistingRunID: existing.ID}
			}
			run, replayed = existing, true
			return nil
		}
		var latest int
		if err := tx.Model(&PlanEvalEvaluationRun{}).Where("task_id = ?", task.ID).Select("COALESCE(MAX(round), 0)").Scan(&latest).Error; err != nil {
			return fmt.Errorf("storage: number plan_eval_evaluation_runs: %w", err)
		}
		now := time.Now().UTC()
		in.Run.Round = nextEvaluationRound(task, latest)
		in.Run.Status, in.Run.LeaseUntil, in.Run.CompletedAt = PlanEvalEvaluationQueued, nil, nil
		in.Run.EvaluatorVersion, in.Run.ErrorCode, in.Run.ErrorMessage = "", "", ""
		in.Run.CreatedAt, in.Run.UpdatedAt = now, now
		if err := tx.Create(in.Run).Error; err != nil {
			return fmt.Errorf("storage: create plan_eval_evaluation_runs: %w", err)
		}
		for i := range in.SchemaResults {
			in.SchemaResults[i].ID, in.SchemaResults[i].RunID, in.SchemaResults[i].CreatedAt = uuid.NewString(), in.Run.ID, now
			if err := tx.Create(&in.SchemaResults[i]).Error; err != nil {
				return fmt.Errorf("storage: create plan_eval_evaluation_results (schema): %w", err)
			}
		}
		run = in.Run
		return nil
	})
	if err != nil {
		persisted, found, lookupErr := findPlanEvalEvaluationRunByKey(s.db.WithContext(ctx), in.Run.Submitter, in.Run.IdempotencyKey)
		if lookupErr == nil && found {
			if persisted.ParamsFingerprint != in.Run.ParamsFingerprint {
				return nil, false, &PlanEvalEvaluationConflictError{ExistingRunID: persisted.ID}
			}
			return persisted, true, nil
		}
		return nil, false, err
	}
	return run, replayed, nil
}

func expectedEvaluationResults(artifacts []PlanEvalEvaluationArtifact) int {
	total := 0
	for _, artifact := range artifacts {
		total += 1 + len(artifact.CheckIDs)
	}
	return total
}

func (r PlanEvalEvaluationRun) Selection() ([]PlanEvalEvaluationArtifact, error) {
	var artifacts []PlanEvalEvaluationArtifact
	if err := json.Unmarshal([]byte(r.ArtifactsJSON), &artifacts); err != nil {
		return nil, fmt.Errorf("storage: decode evaluation selection: %w", err)
	}
	return artifacts, nil
}

func (r PlanEvalEvaluationRun) RuleSet() ([]PlanEvalFrozenRule, error) {
	var rules []PlanEvalFrozenRule
	if err := json.Unmarshal([]byte(r.RulesJSON), &rules); err != nil {
		return nil, fmt.Errorf("storage: decode evaluation rules: %w", err)
	}
	return rules, nil
}

type PlanEvalEvaluationUnit struct {
	ArtifactID   string
	ArtifactType string
	ScenarioID   string
	Content      string
	AsOf         string
	RequestJSON  string
	SnapshotJSON string
	Rules        []PlanEvalFrozenRule
}

type PlanEvalEvaluationRoundWork struct {
	RunID      string
	LeaseUntil time.Time
	Units      []PlanEvalEvaluationUnit
}

func (s *Store) ClaimPlanEvalEvaluationRuns(ctx context.Context, now time.Time, leaseFor time.Duration, evaluatorVersion string, limit int) ([]PlanEvalEvaluationRoundWork, error) {
	if limit <= 0 {
		return nil, nil
	}
	claimable := "status IN ? AND (lease_until IS NULL OR lease_until <= ?) AND evaluator_version IN ('', ?)"
	if evaluatorVersion != "" {
		abandoned := s.db.WithContext(ctx).Model(&PlanEvalEvaluationRun{}).
			Where("status = ? AND lease_until <= ? AND evaluator_version <> '' AND evaluator_version <> ?", PlanEvalEvaluationRunning, now, evaluatorVersion).
			Updates(map[string]any{
				"status": PlanEvalEvaluationFailed, "lease_until": nil,
				"error_code": PlanEvalEvaluatorVersionUnavailable, "completed_at": now, "updated_at": now,
			})
		if abandoned.Error != nil {
			return nil, fmt.Errorf("storage: fail abandoned evaluation runs: %w", abandoned.Error)
		}
	}
	var ids []string
	if err := s.db.WithContext(ctx).Model(&PlanEvalEvaluationRun{}).
		Where(claimable, []string{PlanEvalEvaluationQueued, PlanEvalEvaluationRunning}, now, evaluatorVersion).
		Order("created_at ASC, id ASC").Limit(limit).Pluck("id", &ids).Error; err != nil {
		return nil, fmt.Errorf("storage: list claimable evaluation runs: %w", err)
	}
	work := make([]PlanEvalEvaluationRoundWork, 0, len(ids))
	for _, id := range ids {
		leaseUntil := now.Add(leaseFor).Truncate(time.Millisecond)
		claimed := s.db.WithContext(ctx).Model(&PlanEvalEvaluationRun{}).
			Where("id = ? AND "+claimable, id, []string{PlanEvalEvaluationQueued, PlanEvalEvaluationRunning}, now, evaluatorVersion).
			Updates(map[string]any{"status": PlanEvalEvaluationRunning, "lease_until": leaseUntil, "evaluator_version": evaluatorVersion, "updated_at": now})
		if claimed.Error != nil {
			return nil, fmt.Errorf("storage: claim plan_eval_evaluation_runs: %w", claimed.Error)
		}
		if claimed.RowsAffected == 0 {
			continue
		}
		one, err := s.loadPlanEvalEvaluationRoundWork(ctx, id)
		if err != nil {
			return nil, err
		}
		one.LeaseUntil = leaseUntil
		if len(one.Units) == 0 {
			if err := s.SavePlanEvalEvaluationResults(ctx, id, leaseUntil, nil, now); err != nil {
				return nil, err
			}
			continue
		}
		work = append(work, *one)
	}
	return work, nil
}

func (s *Store) loadPlanEvalEvaluationRoundWork(ctx context.Context, runID string) (*PlanEvalEvaluationRoundWork, error) {
	var run PlanEvalEvaluationRun
	if err := s.db.WithContext(ctx).First(&run, "id = ?", runID).Error; err != nil {
		return nil, fmt.Errorf("storage: get plan_eval_evaluation_runs for evaluation: %w", err)
	}
	artifacts, err := run.Selection()
	if err != nil {
		return nil, err
	}
	rules, err := run.RuleSet()
	if err != nil {
		return nil, err
	}
	var done []struct{ ArtifactID, CheckID string }
	if err := s.db.WithContext(ctx).Model(&PlanEvalEvaluationResult{}).Select("artifact_id", "check_id").Where("run_id = ?", runID).Find(&done).Error; err != nil {
		return nil, fmt.Errorf("storage: list finished evaluation checks: %w", err)
	}
	finished := make(map[string]bool, len(done))
	for _, check := range done {
		finished[check.ArtifactID+"/"+check.CheckID] = true
	}
	work := &PlanEvalEvaluationRoundWork{RunID: runID}
	for _, artifact := range artifacts {
		if !artifact.SchemaValid {
			continue
		}
		expected := make(map[string]bool, len(artifact.CheckIDs))
		for _, checkID := range artifact.CheckIDs {
			expected[checkID] = true
		}
		pending := make([]PlanEvalFrozenRule, 0, len(rules))
		for _, rule := range rules {
			if rule.ScenarioID == artifact.ScenarioID && expected[rule.CheckID] && !finished[artifact.ArtifactID+"/"+rule.CheckID] {
				pending = append(pending, rule)
			}
		}
		if len(pending) == 0 {
			continue
		}
		var stored PlanEvalArtifact
		if err := s.db.WithContext(ctx).Select("id", "content").First(&stored, "id = ?", artifact.ArtifactID).Error; err != nil {
			return nil, fmt.Errorf("storage: get plan_eval_artifacts for evaluation: %w", err)
		}
		execution, err := s.PlanEvalExecutionInput(ctx, artifact.ExecutionID)
		if err != nil {
			return nil, err
		}
		work.Units = append(work.Units, PlanEvalEvaluationUnit{
			ArtifactID: artifact.ArtifactID, ArtifactType: artifact.ArtifactType, ScenarioID: artifact.ScenarioID,
			Content: stored.Content, AsOf: execution.AsOf, RequestJSON: execution.RequestJSON, SnapshotJSON: execution.SnapshotJSON,
			Rules: pending,
		})
	}
	return work, nil
}

func (s *Store) SavePlanEvalEvaluationResults(ctx context.Context, runID string, leaseUntil time.Time, results []PlanEvalEvaluationResult, now time.Time) error {
	started := time.Now()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var run PlanEvalEvaluationRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&run, "id = ?", runID).Error; err != nil {
			return fmt.Errorf("storage: lock plan_eval_evaluation_runs for evaluation: %w", err)
		}
		now = now.Add(time.Since(started))
		if run.Status != PlanEvalEvaluationRunning || run.LeaseUntil == nil || !run.LeaseUntil.Equal(leaseUntil) || !run.LeaseUntil.After(now) {
			return ErrPlanEvalStaleLease
		}
		for i := range results {
			if results[i].RunID != runID {
				return errors.New("storage: evaluation result belongs to another run")
			}
			results[i].ID, results[i].CreatedAt = uuid.NewString(), now
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&results[i]).Error; err != nil {
				return fmt.Errorf("storage: create plan_eval_evaluation_results: %w", err)
			}
		}
		var stored int64
		if err := tx.Model(&PlanEvalEvaluationResult{}).Where("run_id = ?", runID).Count(&stored).Error; err != nil {
			return fmt.Errorf("storage: count plan_eval_evaluation_results: %w", err)
		}
		artifacts, err := run.Selection()
		if err != nil {
			return err
		}
		changes := map[string]any{"updated_at": now}
		if stored >= int64(expectedEvaluationResults(artifacts)) {
			changes["status"], changes["lease_until"], changes["completed_at"] = PlanEvalEvaluationDone, nil, now
		}
		if err := tx.Model(&PlanEvalEvaluationRun{}).Where("id = ?", runID).Updates(changes).Error; err != nil {
			return fmt.Errorf("storage: finish plan_eval_evaluation_runs: %w", err)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (s *Store) GetPlanEvalEvaluationRun(ctx context.Context, id string) (*PlanEvalEvaluationRun, error) {
	var row PlanEvalEvaluationRun
	if err := s.db.WithContext(ctx).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrPlanEvalNotFound
		}
		return nil, fmt.Errorf("storage: get plan_eval_evaluation_runs: %w", err)
	}
	return &row, nil
}

func findPlanEvalEvaluationRunByKey(db *gorm.DB, submitter, key string) (*PlanEvalEvaluationRun, bool, error) {
	var row PlanEvalEvaluationRun
	err := db.Where("submitter = ? AND idempotency_key = ?", submitter, key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("storage: find plan_eval_evaluation_runs by idempotency key: %w", err)
	}
	return &row, true, nil
}

func (s *Store) FindPlanEvalEvaluationRunByKey(ctx context.Context, submitter, key string) (*PlanEvalEvaluationRun, error) {
	row, found, err := findPlanEvalEvaluationRunByKey(s.db.WithContext(ctx), submitter, key)
	if err == nil && !found {
		return nil, ErrPlanEvalNotFound
	}
	return row, err
}

func (s *Store) ListPlanEvalEvaluationRuns(ctx context.Context, taskID string) ([]PlanEvalEvaluationRun, error) {
	rows := []PlanEvalEvaluationRun{}
	if err := s.db.WithContext(ctx).Where("task_id = ?", taskID).Order("round ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_evaluation_runs: %w", err)
	}
	return rows, nil
}

func (s *Store) LatestPlanEvalEvaluationRuns(ctx context.Context, taskIDs []string) ([]PlanEvalEvaluationRun, error) {
	rows := []PlanEvalEvaluationRun{}
	if len(taskIDs) == 0 {
		return rows, nil
	}
	err := s.db.WithContext(ctx).Omit("rules_json").
		Where("task_id IN ? AND round = (SELECT MAX(newest.round) FROM plan_eval_evaluation_runs newest WHERE newest.task_id = plan_eval_evaluation_runs.task_id)", taskIDs).
		Order("task_id ASC").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("storage: list latest plan_eval_evaluation_runs: %w", err)
	}
	return rows, nil
}

func (s *Store) ListPlanEvalEvaluationResults(ctx context.Context, runIDs []string) ([]PlanEvalEvaluationResult, error) {
	rows := []PlanEvalEvaluationResult{}
	if len(runIDs) == 0 {
		return rows, nil
	}
	if err := s.db.WithContext(ctx).Where("run_id IN ?", runIDs).Order("created_at ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_evaluation_results: %w", err)
	}
	return rows, nil
}

func (s *Store) ListPlanEvalArtifactsByIDs(ctx context.Context, ids []string) ([]PlanEvalArtifact, error) {
	rows := []PlanEvalArtifact{}
	if len(ids) == 0 {
		return rows, nil
	}
	if err := s.db.WithContext(ctx).Select("id, execution_id, task_id, artifact_type, sha256, schema_valid, schema_errors, created_at").
		Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_artifacts by id: %w", err)
	}
	return rows, nil
}

type PlanEvalStageRows struct {
	Executions []PlanEvalExecution
	Artifacts  []PlanEvalArtifact
	Checks     []PlanEvalCheckResult
}

func (s *Store) ListPlanEvalStageRows(ctx context.Context, taskIDs []string) (*PlanEvalStageRows, error) {
	rows := &PlanEvalStageRows{Executions: []PlanEvalExecution{}, Artifacts: []PlanEvalArtifact{}, Checks: []PlanEvalCheckResult{}}
	if len(taskIDs) == 0 {
		return rows, nil
	}
	db := s.db.WithContext(ctx)
	if err := db.Select("id", "task_id", "generate_status", "evaluate_status", "artifact_id").
		Where("task_id IN ?", taskIDs).Order("created_at ASC, id ASC").Find(&rows.Executions).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_executions stages: %w", err)
	}
	if err := db.Select("id", "execution_id", "task_id", "schema_valid").
		Where("task_id IN ?", taskIDs).Find(&rows.Artifacts).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_artifacts stages: %w", err)
	}
	if err := db.Table("plan_eval_check_results AS r").Select("r.artifact_id", "r.check_id", "r.rule_version", "r.status").
		Joins("JOIN plan_eval_artifacts AS a ON a.id = r.artifact_id").Where("a.task_id IN ?", taskIDs).
		Order("r.created_at ASC, r.id ASC").Find(&rows.Checks).Error; err != nil {
		return nil, fmt.Errorf("storage: list plan_eval_check_results stages: %w", err)
	}
	return rows, nil
}

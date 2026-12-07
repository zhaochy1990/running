package planeval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
	"go.uber.org/zap"
)

// Config is what the service needs beyond its dependencies.
type Config struct {
	RequiredEnv map[string][]string
	// MinimumAgentVersion is an exclusive CalVer threshold for new tasks.
	MinimumAgentVersion string
	// MaxReplicas bounds the worker replicas one task may ask for.
	MaxReplicas        int
	EvaluatorVersion   string
	LeaseTTL           time.Duration
	RuleTimeout        time.Duration
	RuleMemoryLimit    int64
	EvaluateSweepEvery time.Duration
}

// queueBroker is the slice of the broker the service uses; *Broker is the
// real one, tests substitute an in-memory queue.
type queueBroker interface {
	EnsureQueue(ctx context.Context, name string) error
	Publish(ctx context.Context, queue string, message ExecuteMessage) error
	QueueDepth(ctx context.Context, queue string) (QueueDepth, error)
}

// Service is the plan-evaluation API: the single place that decides what gets
// frozen, when a worker may take over, and when a Deployment may be removed.
type Service struct {
	store    *storage.Store
	broker   queueBroker
	deployer Deployer
	secrets  *SecretKey
	cfg      Config
	log      *zap.Logger
	// evaluateMu keeps this replica's sweeps from overlapping; cross-replica
	// safety comes from the compare-and-set claim in storage.
	evaluateMu sync.Mutex
	reportSlot chan struct{}
}

func NewService(store *storage.Store, broker queueBroker, deployer Deployer, secrets *SecretKey, cfg Config, log *zap.Logger) *Service {
	if cfg.MaxReplicas <= 0 {
		cfg.MaxReplicas = 8
	}
	return &Service{store: store, broker: broker, deployer: deployer, secrets: secrets, cfg: cfg, log: log, reportSlot: make(chan struct{}, 1)}
}

var calVerPattern = regexp.MustCompile(`^[0-9]{4}\.(1[0-2]|[1-9])\.([1-9][0-9]{0,9})$`)

// ValidCalVer accepts the release tag format used by the deployment pipeline.
func ValidCalVer(version string) bool { return calVerPattern.MatchString(version) }

func newerCalVer(version, minimum string) bool {
	if !ValidCalVer(version) || !ValidCalVer(minimum) {
		return false
	}
	left, right := strings.Split(version, "."), strings.Split(minimum, ".")
	for i := range left {
		a, _ := strconv.ParseUint(left[i], 10, 64)
		b, _ := strconv.ParseUint(right[i], 10, 64)
		if a != b {
			return a > b
		}
	}
	return false
}

// Error is a request-level failure carrying the HTTP status and a stable code.
type Error struct {
	Status int
	Code   string
	Detail string
	// Extra fields merged into the error body (never secrets).
	Extra map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Detail }

func fail(status int, code, detail string) *Error {
	return &Error{Status: status, Code: code, Detail: detail}
}

// ---- views ----

// LaunchConfigView is what the workbench may echo: replicas and variable
// names, never values.
type LaunchConfigView struct {
	Replicas int      `json:"replicas"`
	EnvNames []string `json:"env_names"`
}

type DeploymentView struct {
	Replicas      int32 `json:"replicas"`
	ReadyReplicas int32 `json:"ready_replicas"`
}

type AgentVersionView struct {
	AgentVersion   string            `json:"agent_version"`
	LaunchConfig   *LaunchConfigView `json:"launch_config"`
	Deployment     *DeploymentView   `json:"deployment"`
	CleanupPending bool              `json:"cleanup_pending,omitempty"`
}

type TaskProgress struct {
	Total          int `json:"total"`
	Finished       int `json:"finished"`
	GenerateFailed int `json:"generate_failed"`
	RuleFailed     int `json:"rule_failed"`
}

type TaskView struct {
	ID            string       `json:"id"`
	AgentVersion  string       `json:"agent_version"`
	Status        string       `json:"status"`
	ScenarioID    string       `json:"scenario_id"`
	Progress      TaskProgress `json:"progress"`
	Replicas      int          `json:"replicas"`
	EnvNames      []string     `json:"env_names"`
	LaunchError   string       `json:"launch_error"`
	LaunchPending bool         `json:"launch_pending"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	CompletedAt   *time.Time   `json:"completed_at"`
}

type ScenarioView struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	ArtifactType string          `json:"artifact_type"`
	AsOf         string          `json:"as_of"`
	Request      json.RawMessage `json:"request"`
	SnapshotIDs  []string        `json:"snapshot_ids"`
	Rules        []RuleRef       `json:"rules"`
}

type StageError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type StageView struct {
	Status   string      `json:"status"`
	Attempts int         `json:"attempts"`
	Error    *StageError `json:"error"`
}

type ArtifactView struct {
	ID           string `json:"id"`
	ArtifactType string `json:"artifact_type"`
	Sha256       string `json:"sha256"`
	SizeBytes    int    `json:"size_bytes"`
	SchemaValid  bool   `json:"schema_valid"`
}

type ExecutionView struct {
	Result       string            `json:"result"`
	ID           string            `json:"id"`
	ScenarioID   string            `json:"scenario_id"`
	AsOf         string            `json:"as_of"`
	SnapshotID   string            `json:"snapshot_id"`
	SnapshotName string            `json:"snapshot_name"`
	Generate     StageView         `json:"generate"`
	Artifact     *ArtifactView     `json:"artifact"`
	Evaluate     StageView         `json:"evaluate"`
	Checks       []CheckResultView `json:"checks"`
}

type ExecutionInputView struct {
	AsOf           string          `json:"as_of"`
	Request        json.RawMessage `json:"request"`
	Snapshot       json.RawMessage `json:"snapshot"`
	RequestSHA256  string          `json:"request_sha256"`
	SnapshotSHA256 string          `json:"snapshot_sha256"`
}

type CheckResultView struct {
	CheckID string          `json:"check_id"`
	Version int             `json:"version"`
	Status  string          `json:"status"`
	Reason  string          `json:"reason"`
	Detail  json.RawMessage `json:"detail,omitempty"`
	Error   *CheckError     `json:"error,omitempty"`
}

type TaskDetailView struct {
	TaskView
	Mode               string                       `json:"mode,omitempty"`
	WorkerStartupError string                       `json:"worker_startup_error,omitempty"`
	Result             string                       `json:"result"`
	Summary            ResultSummary                `json:"summary"`
	Scenario           ScenarioView                 `json:"scenario"`
	Scenarios          []ScenarioResultView         `json:"scenarios"`
	FrozenRules        []storage.PlanEvalFrozenRule `json:"frozen_rules"`
	Executions         []ExecutionView              `json:"executions"`
	Generation         *GenerationProgress          `json:"generation,omitempty"`
	Evaluation         *EvaluationProgress          `json:"evaluation,omitempty"`
}

// ---- agent versions ----

// AgentVersions lists every registered agent version with its effective launch
// configuration (names only) and Deployment state.
func (s *Service) AgentVersions(ctx context.Context) ([]AgentVersionView, error) {
	configs, err := s.store.ListPlanEvalLaunchConfigs(ctx)
	if err != nil {
		return nil, err
	}
	byVersion := make(map[string]*storage.PlanEvalLaunchConfig, len(configs))
	for i := range configs {
		byVersion[configs[i].AgentVersion] = &configs[i]
	}
	versions := make([]string, 0, len(configs))
	for _, config := range configs {
		versions = append(versions, config.AgentVersion)
	}
	sort.Strings(versions)
	views := make([]AgentVersionView, 0, len(versions))
	for _, version := range versions {
		view := AgentVersionView{AgentVersion: version}
		if config := byVersion[version]; config != nil {
			view.CleanupPending = config.CleanupPending
			if config.Replicas > 0 {
				var names []string
				if err := json.Unmarshal([]byte(config.EnvNames), &names); err != nil {
					return nil, err
				}
				view.LaunchConfig = &LaunchConfigView{Replicas: config.Replicas, EnvNames: names}
			}
		}
		status, err := s.deployer.Status(ctx, version)
		if err != nil {
			return nil, err
		}
		if status.Present {
			view.Deployment = &DeploymentView{Replicas: status.Replicas, ReadyReplicas: status.ReadyReplicas}
		}
		views = append(views, view)
	}
	return views, nil
}

// ---- task creation ----

type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

const (
	ModeGenerateAndEvaluate = "generate_and_evaluate"
	ModeGenerateOnly        = storage.PlanEvalTaskGenerateOnly
)

type CreateTaskRequest struct {
	ScenarioIDs  []string `json:"scenario_ids"`
	AgentVersion string   `json:"agent_version"`
	Replicas     int      `json:"replicas"`
	Env          []EnvVar `json:"env"`
	Mode         string   `json:"mode"`
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnvPrefixes stop a launch form from re-pointing a worker at another
// queue or back into production mode.
var reservedEnvPrefixes = []string{"PLAN_WORKER_", "STRIDE_COACH_ENV"}

func (s *Service) validateEnv(vars []EnvVar) (map[string]string, []string, *Error) {
	env := make(map[string]string, len(vars))
	for _, variable := range vars {
		if !envNamePattern.MatchString(variable.Name) {
			return nil, nil, fail(422, "invalid_request", fmt.Sprintf("环境变量名 %q 不合法", variable.Name))
		}
		for _, reserved := range reservedEnvPrefixes {
			if variable.Name == reserved || strings.HasPrefix(variable.Name, reserved) {
				return nil, nil, fail(422, "invalid_request", fmt.Sprintf("环境变量 %q 由测评平台管理，不能在表单里设置", variable.Name))
			}
		}
		if _, duplicate := env[variable.Name]; duplicate {
			return nil, nil, fail(422, "invalid_request", fmt.Sprintf("环境变量 %q 重复", variable.Name))
		}
		env[variable.Name] = variable.Value
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	return env, names, nil
}

// taskParams is the fingerprinted parameter set: same submitter, same
// idempotency key and same parameters replay the original task; any
// difference is a conflict.
type taskParams struct {
	AgentVersion string            `json:"agent_version"`
	ScenarioIDs  []string          `json:"scenario_ids"`
	Replicas     int               `json:"replicas"`
	Env          map[string]string `json:"env"` // name → sha256(value)
	Mode         string            `json:"mode,omitempty"`
}

// taskFingerprints distinguishes omitted replicas on current requests and v2
// replays. Older submissions normalized the omitted count to one.
func taskFingerprints(params taskParams) (string, []string) {
	current := sha256.Sum256(mustJSON(params))
	legacy := params
	if legacy.Replicas == 0 {
		legacy.Replicas = 1
	}
	previousBatch := sha256.Sum256(mustJSON(legacy))
	compatible := []string{hex.EncodeToString(previousBatch[:])}
	if len(params.ScenarioIDs) == 1 && params.Mode == "" {
		single := struct {
			AgentVersion string            `json:"agent_version"`
			ScenarioID   string            `json:"scenario_id"`
			Replicas     int               `json:"replicas"`
			Env          map[string]string `json:"env"`
		}{params.AgentVersion, params.ScenarioIDs[0], params.Replicas, params.Env}
		v2 := sha256.Sum256(mustJSON(single))
		single.Replicas = legacy.Replicas
		v1 := sha256.Sum256(mustJSON(single))
		compatible = append(compatible, "v2:"+hex.EncodeToString(v2[:]), hex.EncodeToString(v1[:]))
	}
	return "v3:" + hex.EncodeToString(current[:]), compatible
}

// CreateTask freezes the inputs and starts the evaluation. replayed reports
// that the idempotency key matched an existing task, which is then returned
// without publishing again.
func (s *Service) CreateTask(ctx context.Context, submitter, idempotencyKey string, req CreateTaskRequest) (view *TaskDetailView, replayed bool, err *Error) {
	if !validAgentVersion(req.AgentVersion) {
		return nil, false, fail(422, "invalid_request", "Agent 版本须为完整的 CalVer 标签，例如 2026.11.40")
	}
	lockErr := s.withVersion(ctx, req.AgentVersion, func(ctx context.Context) *Error {
		view, replayed, err = s.createTask(ctx, submitter, idempotencyKey, req)
		return err
	})
	return view, replayed, lockErr
}

func (s *Service) withVersion(ctx context.Context, version string, run func(context.Context) *Error) *Error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	err := s.store.WithPlanEvalVersionLock(ctx, version, func(ctx context.Context) error {
		if err := run(ctx); err != nil {
			return err
		}
		return nil
	})
	return s.mapStorageError(err)
}

func (s *Service) createTask(ctx context.Context, submitter, idempotencyKey string, req CreateTaskRequest) (*TaskDetailView, bool, *Error) {
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return nil, false, fail(400, "invalid_request", "Idempotency-Key 请求头必填，且不超过 128 字符")
	}
	replicas := req.Replicas
	if replicas < 0 || replicas > s.cfg.MaxReplicas {
		return nil, false, fail(422, "invalid_request", fmt.Sprintf("副本数须在 1–%d 之间", s.cfg.MaxReplicas))
	}
	env, names, err := s.validateEnv(req.Env)
	if err != nil {
		return nil, false, err
	}

	scenarioIDs := req.ScenarioIDs
	// Omitted selection preserves the original single-sample client; [] is invalid.
	if scenarioIDs == nil {
		scenarioIDs = []string{PresetScenarioID}
	}
	if len(scenarioIDs) == 0 {
		return nil, false, fail(422, "invalid_request", "scenario_ids: 至少选择一个场景")
	}
	if e := uniqueIDs("scenario_ids", scenarioIDs); e != nil {
		return nil, false, e
	}
	switch req.Mode {
	case "", ModeGenerateAndEvaluate:
	case ModeGenerateOnly:
	default:
		return nil, false, fail(422, "invalid_request", "mode: 仅支持 generate_and_evaluate 或 generate_only")
	}
	scenarioIDs = append([]string(nil), scenarioIDs...)
	sort.Strings(scenarioIDs)
	mode := ""
	if req.Mode == ModeGenerateOnly {
		mode = req.Mode
	}
	envDigests := digestEnv(env)
	params := taskParams{AgentVersion: req.AgentVersion, ScenarioIDs: scenarioIDs, Replicas: replicas, Env: envDigests, Mode: mode}
	fingerprint, compatible := taskFingerprints(params)
	create := &storage.PlanEvalTaskCreate{
		Task: &storage.PlanEvalTask{
			AgentVersion: req.AgentVersion, ScenarioID: scenarioIDs[0], Mode: mode,
			Submitter: submitter, IdempotencyKey: idempotencyKey, ParamsFingerprint: fingerprint,
		},
		CompatibleParamsFingerprints: compatible,
	}
	// Replay before resolving live references: source edits cannot invalidate retries.
	existing, lookupErr := s.store.FindPlanEvalTaskByKey(ctx, submitter, idempotencyKey)
	if lookupErr == nil {
		if !create.MatchesParamsFingerprint(existing.ParamsFingerprint) {
			return nil, false, s.mapStorageError(&storage.PlanEvalIdempotencyConflictError{ExistingTaskID: existing.ID})
		}
		if e := s.launchAndRecord(ctx, existing); e != nil {
			return nil, true, e
		}
		detail, e := s.TaskDetail(ctx, existing.ID)
		return detail, true, e
	}
	if !errors.Is(lookupErr, storage.ErrPlanEvalNotFound) {
		return nil, false, s.internal(lookupErr)
	}
	if !ValidCalVer(req.AgentVersion) {
		return nil, false, fail(422, "invalid_request", "Agent 版本须为完整的 CalVer 标签，例如 2026.11.40")
	}
	if !newerCalVer(req.AgentVersion, s.cfg.MinimumAgentVersion) {
		return nil, false, fail(422, "invalid_request", "Agent 版本必须严格高于 "+s.cfg.MinimumAgentVersion)
	}
	if e := s.validateRequiredEnv(ctx, req.AgentVersion, env); e != nil {
		return nil, false, e
	}
	var executions []*storage.PlanEvalExecution
	var frozenRules []*storage.PlanEvalFrozenRule
	snapshots := make(map[string]*storage.PlanEvalRunnerSnapshot)
	scenarios := make([]ScenarioView, 0, len(scenarioIDs))
	for _, id := range scenarioIDs {
		scenario, e := s.loadScenario(ctx, id)
		if e != nil {
			if e.Status == 404 {
				e = fail(422, "invalid_request", "场景 "+id+" 不存在")
			}
			return nil, false, e
		}
		items, rules, e := s.freeze(ctx, scenario, snapshots)
		if e != nil {
			return nil, false, e
		}
		executions = append(executions, items...)
		frozenRules = append(frozenRules, rules...)
		scenarios = append(scenarios, scenarioView(scenario))
	}
	cipher, cerr := s.secrets.Seal(env)
	if cerr != nil {
		return nil, false, s.internal(cerr)
	}
	launch := &storage.PlanEvalLaunchConfig{ID: uuid.NewString(), AgentVersion: req.AgentVersion, Replicas: replicas}
	launch.EnvNames = string(mustJSON(names))
	envFingerprint := sha256.Sum256(mustJSON(envDigests))
	launch.EnvFingerprint = hex.EncodeToString(envFingerprint[:])
	create.Task.ID = uuid.NewString()
	create.Task.ScenariosJSON = string(mustJSON(scenarios))
	create.LaunchConfig, create.EnvCipher = launch, cipher
	create.ValidateLaunchEnv = func(active *storage.PlanEvalLaunchConfig) error {
		values := env
		if active != nil {
			var err error
			values, err = s.secrets.Open(active.EnvCipher)
			if err != nil {
				return s.internal(err)
			}
		}
		if e := s.checkRequiredValues(req.AgentVersion, values, active != nil); e != nil {
			return e
		}
		return nil
	}
	create.Executions, create.FrozenRules = executions, frozenRules
	created, replayed, derr := s.store.CreatePlanEvalTask(ctx, create)
	if derr != nil {
		return nil, false, s.mapStorageError(derr)
	}
	if launchErr := s.launchAndRecord(ctx, created); launchErr != nil {
		return nil, replayed, launchErr
	}
	view, viewErr := s.TaskDetail(ctx, created.ID)
	return view, replayed, viewErr
}

// RetryLaunch restarts a frozen task without requiring the original browser to
// retain the idempotency key or the model credentials.
func (s *Service) RetryLaunch(ctx context.Context, id string) (*TaskDetailView, *Error) {
	task, err := s.store.GetPlanEvalTask(ctx, id)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	var view *TaskDetailView
	lockErr := s.withVersion(ctx, task.AgentVersion, func(ctx context.Context) *Error {
		task, err := s.store.GetPlanEvalTask(ctx, id)
		if err != nil {
			return s.mapStorageError(err)
		}
		if launchErr := s.launchAndRecord(ctx, task); launchErr != nil {
			return launchErr
		}
		var viewErr *Error
		view, viewErr = s.TaskDetail(ctx, task.ID)
		return viewErr
	})
	return view, lockErr
}

func (s *Service) launchAndRecord(ctx context.Context, task *storage.PlanEvalTask) *Error {
	if task.LaunchedAt != nil || task.CompletedAt != nil {
		return nil
	}
	if e := s.validateRequiredEnv(ctx, task.AgentVersion, nil); e != nil {
		return e
	}
	// Once frozen, finish the launch attempt even if the browser disconnects.
	// Any unconfirmed publish can be retried with the original task key.
	launchCtx, cancelLaunch := context.WithTimeout(ctx, 30*time.Second)
	lerr := s.launch(launchCtx, task)
	cancelLaunch()
	resultCtx, cancelResult := context.WithTimeout(ctx, 5*time.Second)
	defer cancelResult()
	if lerr != nil {
		if uerr := s.store.RecordPlanEvalLaunch(resultCtx, task.ID, lerr.Error()); uerr != nil {
			s.log.Error("plan-eval: record launch error", zap.Error(uerr))
		}
		return &Error{Status: 502, Code: "launch_failed", Detail: lerr.Error(), Extra: map[string]any{"task_id": task.ID}}
	}
	if uerr := s.store.RecordPlanEvalLaunch(resultCtx, task.ID, ""); uerr != nil {
		return s.internal(uerr)
	}
	return nil
}

func (s *Service) internal(err error) *Error {
	s.log.Error("plan-eval: internal error", zap.Error(err))
	return fail(500, "internal_error", "服务内部错误")
}

func (s *Service) mapStorageError(err error) *Error {
	switch e := err.(type) {
	case *Error:
		return e
	case *storage.PlanEvalIdempotencyConflictError:
		return &Error{Status: 409, Code: "idempotency_conflict", Detail: "同一幂等键已用于参数不同的任务。", Extra: map[string]any{"task_id": e.ExistingTaskID}}
	case *storage.PlanEvalLaunchConfigConflictError:
		if e.RequestedReplicas != 0 {
			return fail(409, "launch_config_conflict", fmt.Sprintf("该 Agent 版本的有效副本数为 %d，与请求的 %d 冲突。副本数留空则沿用；要调整请使用独立扩缩容入口。", e.ExistingReplicas, e.RequestedReplicas))
		}
		return &Error{Status: 409, Code: "launch_config_conflict", Detail: "该 Agent 版本已有一份启动配置。环境变量留空则沿用；要更换请先清理该版本的 Deployment。"}
	case *storage.PlanEvalEvaluationConflictError:
		return &Error{Status: 409, Code: "idempotency_conflict", Detail: "同一幂等键已用于选择不同的评估。", Extra: map[string]any{"run_id": e.ExistingRunID}}
	case *storage.PlanEvalScenarioInUseError:
		return fail(409, "scenario_in_use", fmt.Sprintf("该场景已被 %d 个任务引用，不能删除。", e.TaskCount))
	case nil:
		return nil
	}
	if errors.Is(err, storage.ErrPlanEvalVersionBusy) {
		return fail(409, "version_busy", "该版本正在启动、扩缩容或清理，请稍后重试。")
	}
	if errors.Is(err, storage.ErrPlanEvalNotFound) {
		return fail(404, "not_found", "对象不存在")
	}
	return s.internal(err)
}

// scenarioDocument is a scenario with its references decoded.
type scenarioDocument struct {
	storage.PlanEvalScenario
	SnapshotIDs []string
	Rules       []RuleRef
}

func (s *Service) loadScenario(ctx context.Context, id string) (*scenarioDocument, *Error) {
	row, err := s.store.GetPlanEvalScenario(ctx, id)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	doc, decodeErr := decodeScenario(row)
	if decodeErr != nil {
		return nil, s.internal(decodeErr)
	}
	return doc, nil
}

// freeze copies the scenario's inputs into per-execution rows: the request
// (stamped with the execution's own id and the frozen instant), the snapshot
// document and the rule implementations. An invalid reference refuses the
// whole batch before anything is written.
func (s *Service) freeze(ctx context.Context, scenario *scenarioDocument, snapshots map[string]*storage.PlanEvalRunnerSnapshot) ([]*storage.PlanEvalExecution, []*storage.PlanEvalFrozenRule, *Error) {
	if e := validateScenario(scenario); e != nil {
		return nil, nil, e
	}

	rules := make([]*storage.PlanEvalFrozenRule, 0, len(scenario.Rules))
	for i, ref := range scenario.Rules {
		rule, err := s.store.GetPlanEvalRule(ctx, ref.ID, ref.Version)
		if err != nil && !errors.Is(err, storage.ErrPlanEvalNotFound) {
			return nil, nil, s.internal(err)
		}
		if rule == nil || rule.ID != ref.ID {
			return nil, nil, fail(422, "invalid_reference", fmt.Sprintf("场景 %s rules[%d]: 规则 %s v%d 不存在，须使用原始 ID", scenario.ID, i, ref.ID, ref.Version))
		}
		if !ruleAppliesTo(rule.ArtifactType, scenario.ArtifactType) {
			return nil, nil, fail(422, "invalid_request", fmt.Sprintf("规则 %s v%d 适用于 %s，场景 %s 需要 %s", ref.ID, ref.Version, rule.ArtifactType, scenario.ID, scenario.ArtifactType))
		}
		rules = append(rules, &storage.PlanEvalFrozenRule{ScenarioID: scenario.ID, CheckID: rule.ID, Version: rule.Version, ArtifactType: rule.ArtifactType, Source: rule.Source})
	}
	executions := make([]*storage.PlanEvalExecution, 0, len(scenario.SnapshotIDs))
	for i, snapshotID := range scenario.SnapshotIDs {
		snapshot := snapshots[snapshotID]
		if snapshot == nil {
			var err error
			snapshot, err = s.store.GetPlanEvalRunnerSnapshot(ctx, snapshotID)
			if err != nil {
				if errors.Is(err, storage.ErrPlanEvalNotFound) {
					return nil, nil, fail(422, "invalid_reference", fmt.Sprintf("场景 %s snapshot_ids[%d]: 测试数据 %q 不存在，须使用原始 ID", scenario.ID, i, snapshotID))
				}
				return nil, nil, s.internal(err)
			}
			// Lookup requires the canonical stored ID. Reuse the same snapshot
			// even if someone edits it while another scenario is being frozen.
			snapshots[snapshot.ID] = snapshot
		}
		executionID := uuid.NewString()
		template, asOf, e := generationRequest(scenario.ArtifactType, snapshot.SnapshotJSON, scenario.RequestJSON)
		if e != nil {
			e.Detail = "场景 " + scenario.ID + " 数据 " + snapshotID + ": " + e.Detail
			return nil, nil, e
		}

		request, rerr := stampRequest(template, executionID, asOf, scenario.ArtifactType)
		if rerr != nil {
			return nil, nil, s.internal(rerr)
		}
		executions = append(executions, &storage.PlanEvalExecution{
			ID: executionID, ScenarioID: scenario.ID, SnapshotID: snapshot.ID, SnapshotName: snapshot.Username,
			GenerateStatus: storage.PlanEvalGenerateQueued, EvaluateStatus: storage.PlanEvalEvaluatePending,
			AsOf: asOf, RequestJSON: request, SnapshotJSON: snapshot.SnapshotJSON,
		})
	}
	return executions, rules, nil
}

// stampRequest writes the two fields that are per-execution into the request
// template: its id and the frozen instant the kernel reads the clock from.
func stampRequest(template string, executionID, asOf, artifactType string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(template), &fields); err != nil {
		return "", fmt.Errorf("scenario request template: %w", err)
	}
	if fields == nil {
		return "", fmt.Errorf("scenario request template must be an object")
	}
	id, _ := json.Marshal("plan-eval-" + executionID)
	instant, _ := json.Marshal(asOf)
	timeField := "requested_as_of"
	if artifactType == "weekly_plan_batch" {
		timeField = "as_of"
		delete(fields, "requested_as_of")
	} else {
		delete(fields, "as_of")
	}
	fields["request_id"], fields[timeField] = id, instant
	return string(mustJSON(fields)), nil
}

func mustJSON(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}

func digestEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for name, value := range env {
		sum := sha256.Sum256([]byte(value))
		out[name] = hex.EncodeToString(sum[:])
	}
	return out
}

// launch makes the version runnable: queue, pointer messages, Deployment.
func (s *Service) launch(ctx context.Context, task *storage.PlanEvalTask) error {
	executions, err := s.store.ListPlanEvalExecutions(ctx, task.ID)
	if err != nil {
		return err
	}
	hasActive := false
	for _, execution := range executions {
		if !storage.PlanEvalGenerateTerminal(execution.GenerateStatus) {
			hasActive = true
			break
		}
	}
	if !hasActive {
		return nil
	}
	config, err := s.store.GetPlanEvalLaunchConfig(ctx, task.LaunchConfigID)
	if err != nil {
		return err
	}
	if config.CleanupPending {
		return storage.ErrPlanEvalVersionBusy
	}
	queue := QueueName(task.AgentVersion)
	if err := s.broker.EnsureQueue(ctx, queue); err != nil {
		return err
	}
	for _, execution := range executions {
		if storage.PlanEvalGenerateTerminal(execution.GenerateStatus) || execution.DispatchedAt != nil {
			continue
		}
		if err := s.broker.Publish(ctx, queue, ExecuteMessage{SchemaVersion: ExecuteMessageSchemaVersion, SnapshotExecutionID: execution.ID}); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		if err := s.store.RecordPlanEvalDispatch(ctx, execution.ID); err != nil {
			return err
		}
	}
	return s.applyLaunchConfig(ctx, config)
}

// ---- reads ----

type GenerationProgress struct {
	Status    string `json:"status"`
	Total     int    `json:"total"`
	Artifacts int    `json:"artifacts"`
	Failed    int    `json:"failed"`
}

type EvaluationProgress struct {
	Status              string        `json:"status"`
	Round               int           `json:"round"`
	Kind                string        `json:"kind,omitempty"`
	Selected            int           `json:"selected"`
	Evaluated           int           `json:"evaluated"`
	WaitingForArtifacts int           `json:"waiting_for_artifacts,omitempty"`
	Summary             ResultSummary `json:"summary"`
	Result              string        `json:"result"`
	Error               *StageError   `json:"error,omitempty"`
}

type TaskListItem struct {
	TaskView
	Mode       string             `json:"mode"`
	Generation GenerationProgress `json:"generation"`
	Evaluation EvaluationProgress `json:"evaluation"`
}

func (s *Service) ListTasks(ctx context.Context, limit, offset int, hasArtifacts bool) ([]TaskListItem, int64, *Error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	tasks, total, err := s.store.ListPlanEvalTasks(ctx, limit, offset, hasArtifacts)
	if err != nil {
		return nil, 0, s.internal(err)
	}
	views, verr := s.taskViews(ctx, tasks)
	if verr != nil {
		return nil, 0, verr
	}
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].ID
	}
	rows, err := s.store.ListPlanEvalStageRows(ctx, ids)
	if err != nil {
		return nil, 0, s.internal(err)
	}
	latest, grouped, err := s.latestRounds(ctx, ids)
	if err != nil {
		return nil, 0, s.internal(err)
	}
	executionsByTask, artifactByID, checksByArtifact := groupStageRows(rows)
	items := make([]TaskListItem, len(tasks))
	for i := range tasks {
		task := tasks[i]
		generation, evaluation, serr := taskStages(task.Status, task.GenerateOnly(), stageViews(executionsByTask[task.ID], artifactByID, checksByArtifact), latest[task.ID], grouped)
		if serr != nil {
			return nil, 0, s.internal(serr)
		}
		mode := ModeGenerateAndEvaluate
		if task.GenerateOnly() {
			mode = ModeGenerateOnly
		}
		items[i] = TaskListItem{TaskView: views[i], Mode: mode, Generation: generation, Evaluation: evaluation}
	}
	return items, total, nil
}

func groupStageRows(rows *storage.PlanEvalStageRows) (map[string][]storage.PlanEvalExecution, map[string]*storage.PlanEvalArtifact, map[string][]storage.PlanEvalCheckResult) {
	executionsByTask := make(map[string][]storage.PlanEvalExecution)
	artifactByID := make(map[string]*storage.PlanEvalArtifact, len(rows.Artifacts))
	checksByArtifact := make(map[string][]storage.PlanEvalCheckResult, len(rows.Checks))
	for i := range rows.Executions {
		executionsByTask[rows.Executions[i].TaskID] = append(executionsByTask[rows.Executions[i].TaskID], rows.Executions[i])
	}
	for i := range rows.Artifacts {
		artifactByID[rows.Artifacts[i].ID] = &rows.Artifacts[i]
	}
	for i := range rows.Checks {
		checksByArtifact[rows.Checks[i].ArtifactID] = append(checksByArtifact[rows.Checks[i].ArtifactID], rows.Checks[i])
	}
	return executionsByTask, artifactByID, checksByArtifact
}

func (s *Service) latestRounds(ctx context.Context, taskIDs []string) (map[string]*storage.PlanEvalEvaluationRun, map[string]map[string][]storage.PlanEvalEvaluationResult, error) {
	runs, err := s.store.LatestPlanEvalEvaluationRuns(ctx, taskIDs)
	if err != nil {
		return nil, nil, err
	}
	latest := make(map[string]*storage.PlanEvalEvaluationRun, len(runs))
	ids := make([]string, 0, len(runs))
	for i := range runs {
		latest[runs[i].TaskID] = &runs[i]
		ids = append(ids, runs[i].ID)
	}
	results, err := s.store.ListPlanEvalEvaluationResults(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	return latest, evaluationResultsByRound(results), nil
}

func stageViews(executions []storage.PlanEvalExecution, artifactByID map[string]*storage.PlanEvalArtifact, checksByArtifact map[string][]storage.PlanEvalCheckResult) []ExecutionView {
	views := make([]ExecutionView, 0, len(executions))
	for _, execution := range executions {
		artifact, checks := artifactByID[execution.ArtifactID], []CheckResultView(nil)
		if artifact != nil {
			for _, check := range checksByArtifact[artifact.ID] {
				checks = append(checks, CheckResultView{Status: check.Status})
			}
		}
		views = append(views, assembleExecution(execution, artifact, checks))
	}
	return views
}

func taskStages(taskStatus string, generateOnly bool, executions []ExecutionView, run *storage.PlanEvalEvaluationRun,
	results map[string]map[string][]storage.PlanEvalEvaluationResult,
) (GenerationProgress, EvaluationProgress, error) {
	generation := GenerationProgress{Status: storage.PlanEvalTaskDone, Total: len(executions)}
	for _, execution := range executions {
		switch execution.Generate.Status {
		case storage.PlanEvalGenerateLeased:
			generation.Status = storage.PlanEvalTaskRunning
		case storage.PlanEvalGenerateQueued:
			if generation.Status != storage.PlanEvalTaskRunning {
				generation.Status = storage.PlanEvalGenerateQueued
			}
		case storage.PlanEvalGenerateFailed:
			generation.Failed++
		}
		if execution.Artifact != nil {
			generation.Artifacts++
		}
	}
	evaluation := EvaluationProgress{}
	switch {
	case run != nil:
		artifacts, err := run.Selection()
		if err != nil {
			return generation, evaluation, err
		}
		_, evaluation.Evaluated, _, evaluation.Summary = tallyRound(runExecutions(*run, artifacts, results[run.ID], nil, nil))
		evaluation.Status, evaluation.Round, evaluation.Kind = statusForWorkbench(run.Status), run.Round, EvaluationStandalone
		evaluation.Selected, evaluation.Result, evaluation.Error = len(artifacts), evaluation.Summary.result(), runError(*run)
	case generateOnly:
		evaluation.Status, evaluation.Result = storage.PlanEvalEvaluatePending, "pending"
	default:
		selected, evaluated, waiting, summary := tallyRound(executions)
		evaluation = EvaluationProgress{
			Status: storage.PlanEvalEvaluationRunning, Round: 1, Kind: EvaluationInitial, WaitingForArtifacts: waiting,
			Selected: selected, Evaluated: evaluated, Summary: summary, Result: summary.result(),
		}
		switch {
		case waiting > 0:
			evaluation.Status = EvaluationWaiting
		case taskStatus == storage.PlanEvalTaskDone && hasArtifacts(executions):
			evaluation.Status = storage.PlanEvalEvaluationDone
		case taskStatus == storage.PlanEvalTaskDone:
			evaluation.Status = storage.PlanEvalEvaluateSkipped
		}
	}
	return generation, evaluation, nil
}

// taskViews attaches each task's progress and its launch configuration's
// replicas and variable names (never the values).
func (s *Service) taskViews(ctx context.Context, tasks []storage.PlanEvalTask) ([]TaskView, *Error) {
	return s.taskViewsWithLaunch(ctx, tasks, true)
}

func (s *Service) taskViewsWithLaunch(ctx context.Context, tasks []storage.PlanEvalTask, liveFallback bool) ([]TaskView, *Error) {
	ids := make([]string, len(tasks))
	for i := range tasks {
		ids[i] = tasks[i].ID
	}
	counts, err := s.store.PlanEvalTaskCounts(ctx, ids)
	if err != nil {
		return nil, s.internal(err)
	}
	var configs []storage.PlanEvalLaunchConfig
	if liveFallback {
		configs, err = s.store.ListPlanEvalLaunchConfigs(ctx)
		if err != nil {
			return nil, s.internal(err)
		}
	}
	launchByID := make(map[string]*storage.PlanEvalLaunchConfig, len(configs))
	for i := range configs {
		if configs[i].Replicas > 0 {
			launchByID[configs[i].ID] = &configs[i]
		}
	}
	views := make([]TaskView, len(tasks))
	for i := range tasks {
		task := tasks[i]
		count := counts[task.ID]
		view := TaskView{
			ID: task.ID, AgentVersion: task.AgentVersion, Status: task.Status, ScenarioID: task.ScenarioID,
			Progress: TaskProgress{Total: int(count.Total), Finished: int(count.Finished), GenerateFailed: int(count.GenerateFailed), RuleFailed: int(count.RuleFailed)},
			EnvNames: []string{}, LaunchError: task.LaunchError,
			LaunchPending: task.LaunchedAt == nil && task.CompletedAt == nil,
			CreatedAt:     task.CreatedAt, UpdatedAt: task.UpdatedAt, CompletedAt: task.CompletedAt,
		}
		if task.LaunchEnvNames != "" {
			view.Replicas = task.LaunchReplicas
			if err := json.Unmarshal([]byte(task.LaunchEnvNames), &view.EnvNames); err != nil {
				return nil, s.internal(err)
			}
		} else if launch := launchByID[task.LaunchConfigID]; launch != nil {
			view.Replicas = launch.Replicas
			if err := json.Unmarshal([]byte(launch.EnvNames), &view.EnvNames); err != nil {
				return nil, s.internal(err)
			}
		}
		views[i] = view
	}
	return views, nil
}

// TaskDetail assembles Generate, Artifact and Evaluate per snapshot execution.
func (s *Service) TaskDetail(ctx context.Context, id string) (*TaskDetailView, *Error) {
	view, err := s.taskDetail(ctx, id, true)
	if err != nil {
		return nil, err
	}
	latest, grouped, lerr := s.latestRounds(ctx, []string{view.ID})
	if lerr != nil {
		return nil, s.internal(lerr)
	}
	generation, evaluation, serr := taskStages(view.Status, view.Mode == storage.PlanEvalTaskGenerateOnly, view.Executions, latest[view.ID], grouped)
	if serr != nil {
		return nil, s.internal(serr)
	}
	view.Generation, view.Evaluation = &generation, &evaluation
	return view, nil
}

func (s *Service) taskDetail(ctx context.Context, id string, liveLaunchFallback bool) (*TaskDetailView, *Error) {
	task, err := s.store.GetPlanEvalTask(ctx, id)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	scenarios, serr := s.taskScenarios(ctx, task)
	if serr != nil {
		return nil, serr
	}
	executions, err := s.store.ListPlanEvalExecutionSummaries(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	artifacts, err := s.store.ListPlanEvalArtifactMetas(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	artifactByExecution := make(map[string]*storage.PlanEvalArtifact, len(artifacts))
	artifactIDs := make([]string, 0, len(artifacts))
	for i := range artifacts {
		artifactByExecution[artifacts[i].ExecutionID] = &artifacts[i]
		artifactIDs = append(artifactIDs, artifacts[i].ID)
	}
	results, err := s.store.ListPlanEvalCheckResults(ctx, artifactIDs)
	if err != nil {
		return nil, s.internal(err)
	}
	checksByArtifact := make(map[string][]CheckResultView, len(results))
	for _, result := range results {
		checksByArtifact[result.ArtifactID] = append(checksByArtifact[result.ArtifactID], checkResultView(result))
	}
	summary, verr := s.taskViewsWithLaunch(ctx, []storage.PlanEvalTask{*task}, liveLaunchFallback)
	if verr != nil {
		return nil, verr
	}
	rules, err := s.store.ListPlanEvalFrozenRules(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	detail := &TaskDetailView{TaskView: summary[0], Mode: task.Mode, Scenario: scenarios[0], FrozenRules: rules, Executions: make([]ExecutionView, 0, len(executions))}
	if liveLaunchFallback && task.CompletedAt == nil {
		if inspector, ok := s.deployer.(interface {
			StartupError(context.Context, string) (string, error)
		}); ok {
			reason, err := inspector.StartupError(ctx, task.AgentVersion)
			if err != nil {
				s.log.Warn("plan-eval: inspect worker startup", zap.Error(err))
			} else {
				detail.WorkerStartupError = reason
			}
		}
	}
	for _, execution := range executions {
		artifact, checks := artifactByExecution[execution.ID], []CheckResultView(nil)
		if artifact != nil {
			checks = checksByArtifact[artifact.ID]
			if checks == nil {
				checks = []CheckResultView{}
			}
		}
		detail.Executions = append(detail.Executions, assembleExecution(execution, artifact, checks))
	}
	detail.summarize(scenarios)
	return detail, nil
}

func assembleExecution(execution storage.PlanEvalExecution, artifact *storage.PlanEvalArtifact, checks []CheckResultView) ExecutionView {
	view := ExecutionView{
		ID: execution.ID, ScenarioID: execution.ScenarioID, SnapshotID: execution.SnapshotID,
		AsOf: execution.AsOf, SnapshotName: execution.SnapshotName,
		Generate: StageView{Status: execution.GenerateStatus, Attempts: execution.Attempts},
		Evaluate: StageView{Status: execution.EvaluateStatus},
		Checks:   checks,
	}
	if view.Checks == nil {
		view.Checks = []CheckResultView{}
	}
	if execution.GenerateErrorCode != "" || execution.GenerateErrorMessage != "" {
		view.Generate.Error = &StageError{Code: execution.GenerateErrorCode, Message: execution.GenerateErrorMessage}
	}
	if artifact != nil {
		view.Artifact = &ArtifactView{ID: artifact.ID, ArtifactType: artifact.ArtifactType, Sha256: artifact.Sha256, SizeBytes: artifact.SizeBytes, SchemaValid: artifact.SchemaValid}
	}
	if view.Evaluate.Status == storage.PlanEvalEvaluateSkipped {
		if view.Generate.Error != nil {
			view.Evaluate.Error = view.Generate.Error
		} else {
			view.Evaluate.Error = &StageError{Code: "schema_invalid", Message: "Artifact 未通过 Schema，跳过业务规则。"}
		}
	}
	view.Result = executionResult(view)
	return view
}

// ExecutionInput reads one execution's immutable input for the admin report.
func (s *Service) ExecutionInput(ctx context.Context, taskID, executionID string) (*ExecutionInputView, *Error) {
	execution, err := s.store.PlanEvalExecutionInput(ctx, executionID)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	if execution.TaskID != taskID || execution.ID != executionID {
		return nil, s.mapStorageError(storage.ErrPlanEvalNotFound)
	}
	return &ExecutionInputView{
		AsOf: execution.AsOf, Request: json.RawMessage(execution.RequestJSON), Snapshot: json.RawMessage(execution.SnapshotJSON),
		RequestSHA256: documentSHA256(execution.RequestJSON), SnapshotSHA256: documentSHA256(execution.SnapshotJSON),
	}, nil
}

func checkResultView(result storage.PlanEvalCheckResult) CheckResultView {
	return checkResultFields(result.CheckID, result.RuleVersion, result.Status, result.Reason, result.DetailJSON, result.ErrorJSON)
}

// Artifact returns one artifact's raw content and metadata.
func (s *Service) Artifact(ctx context.Context, id string) (*storage.PlanEvalArtifact, *Error) {
	artifact, err := s.store.GetPlanEvalArtifact(ctx, id)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	return artifact, nil
}

// Scale changes the shared concurrency of exactly one version.
func (s *Service) Scale(ctx context.Context, version string, replicas int) *Error {
	if !validAgentVersion(version) || replicas < 1 || replicas > s.cfg.MaxReplicas {
		return fail(422, "invalid_request", fmt.Sprintf("已登记版本的副本数须在 1–%d 之间", s.cfg.MaxReplicas))
	}
	return s.withVersion(ctx, version, func(ctx context.Context) *Error {
		// Persist the desired count first: retry-launch restores it after a cluster fault.
		revision, err := s.store.SetPlanEvalReplicas(ctx, version, replicas)
		if err != nil {
			return s.mapStorageError(err)
		}
		if err := s.deployer.Scale(ctx, version, replicas, revision); err != nil {
			s.log.Error("plan-eval: scale", zap.Error(err))
			return fail(502, "scale_failed", "调整 Deployment 副本失败，请重试。")
		}
		return nil
	})
}

func (s *Service) applyLaunchConfig(ctx context.Context, config *storage.PlanEvalLaunchConfig) error {
	env, err := s.secrets.Open(config.EnvCipher)
	if err != nil {
		return err
	}
	if err := s.deployer.Ensure(ctx, WorkerSpec{
		AgentVersion: config.AgentVersion, Replicas: config.Replicas, RuntimeRevision: config.RuntimeRevision, Env: env,
		checkCreate: func(ctx context.Context) error {
			current, err := s.store.GetPlanEvalLaunchConfig(ctx, config.ID)
			if err != nil {
				return err
			}
			if current.CleanupPending || current.RuntimeRevision != config.RuntimeRevision {
				return storage.ErrPlanEvalVersionBusy
			}
			return nil
		},
	}); err != nil {
		return fmt.Errorf("deployment: %w", err)
	}
	return nil
}

func scenarioView(scenario *scenarioDocument) ScenarioView {
	return ScenarioView{ID: scenario.ID, Name: scenario.Name, ArtifactType: scenario.ArtifactType, AsOf: scenario.AsOf, Request: json.RawMessage(scenario.RequestJSON), SnapshotIDs: scenario.SnapshotIDs, Rules: scenario.Rules}
}

func (s *Service) taskScenarios(ctx context.Context, task *storage.PlanEvalTask) ([]ScenarioView, *Error) {
	if task.ScenariosJSON != "" {
		var scenarios []ScenarioView
		if err := json.Unmarshal([]byte(task.ScenariosJSON), &scenarios); err != nil || len(scenarios) == 0 {
			return nil, s.internal(fmt.Errorf("invalid frozen scenarios"))
		}
		return scenarios, nil
	}
	// Legacy tasks have no frozen scene metadata, but their request/input already
	// fixes the generation path; never infer it from an editable source scene.
	executions, err := s.store.ListPlanEvalExecutionRequests(ctx, task.ID)
	if err != nil {
		return nil, s.internal(err)
	}
	if len(executions) == 0 {
		return nil, s.internal(fmt.Errorf("task has no frozen executions"))
	}
	first := executions[0]
	var request map[string]any
	if err := json.Unmarshal([]byte(first.RequestJSON), &request); err != nil {
		return nil, s.internal(err)
	}
	artifactType := "weekly_plan_batch"
	if _, master := request["requested_mode"]; master {
		artifactType = "master_plan"
	}
	name := task.ScenarioID
	if task.ScenarioID == PresetScenarioID {
		var preset presetScenarioFile
		_ = json.Unmarshal(presetScenarioDocument, &preset)
		name = preset.Name
	}
	ids := make([]string, 0, len(executions))
	for _, execution := range executions {
		ids = append(ids, execution.SnapshotID)
	}
	return []ScenarioView{{ID: task.ScenarioID, Name: name, ArtifactType: artifactType, AsOf: first.AsOf, Request: json.RawMessage(first.RequestJSON), SnapshotIDs: ids, Rules: []RuleRef{}}}, nil

}

func (s *Service) executionScenario(ctx context.Context, execution *storage.PlanEvalExecution) (*scenarioDocument, *Error) {
	task, err := s.store.GetPlanEvalTask(ctx, execution.TaskID)
	if err != nil {
		return nil, s.mapStorageError(err)
	}
	scenarios, e := s.taskScenarios(ctx, task)
	if e != nil {
		return nil, e
	}
	for _, scenario := range scenarios {
		if scenario.ID == execution.ScenarioID {
			return &scenarioDocument{PlanEvalScenario: storage.PlanEvalScenario{ID: scenario.ID, Name: scenario.Name, ArtifactType: scenario.ArtifactType}}, nil
		}
	}
	return nil, s.internal(fmt.Errorf("execution scenario not frozen"))
}

func decodeScenario(row *storage.PlanEvalScenario) (*scenarioDocument, error) {
	doc := &scenarioDocument{PlanEvalScenario: *row}
	if err := json.Unmarshal([]byte(row.SnapshotIDs), &doc.SnapshotIDs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(row.RuleRefs), &doc.Rules); err != nil {
		return nil, err
	}
	return doc, nil
}

package planeval

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"

	"github.com/zhaochy1990/stride/internal/storage"
)

// ResultSummary counts executions, not individual checks. In-flight items are
// explicit so totals remain meaningful when exporting an unfinished task.
type ResultSummary struct {
	Pass    int `json:"pass"`
	Fail    int `json:"fail"`
	Error   int `json:"error"`
	Running int `json:"running"`
	Pending int `json:"pending,omitempty"`
}

type ScenarioResultView struct {
	ScenarioView
	Result  string        `json:"result"`
	Summary ResultSummary `json:"summary"`
}

// TaskReportView extends the detail response with immutable, self-contained
// inputs and raw output bytes. No deployment lookup or current catalog reads.
type ReportInputView struct {
	AsOf           string `json:"as_of"`
	RequestJSON    string `json:"request_json"`
	SnapshotJSON   string `json:"snapshot_json"`
	RequestSHA256  string `json:"request_sha256"`
	SnapshotSHA256 string `json:"snapshot_sha256"`
}

type TaskReportView struct {
	TaskDetailView
	Schema           string                     `json:"schema"`
	TaskID           string                     `json:"task_id"`
	ExecutionInputs  map[string]ReportInputView `json:"execution_inputs"`
	ArtifactContents map[string]string          `json:"artifact_contents"`
}

func executionResult(e ExecutionView) string {
	if e.Generate.Status == storage.PlanEvalGenerateFailed {
		return "error"
	}
	if !storage.PlanEvalGenerateTerminal(e.Generate.Status) {
		return "running"
	}
	if e.Artifact != nil && !e.Artifact.SchemaValid {
		return "fail"
	}
	if e.Evaluate.Status == storage.PlanEvalEvaluateNotEvaluated {
		return "pending"
	}
	if !storage.PlanEvalEvaluateTerminal(e.Evaluate.Status) {
		return "running"
	}
	if e.Artifact == nil || e.Evaluate.Status != storage.PlanEvalEvaluateDone {
		return "error"
	}
	result := "pass"
	for _, check := range e.Checks {
		if check.Status == storage.PlanEvalCheckError {
			return "error"
		}
		if check.Status == storage.PlanEvalCheckFail {
			result = "fail"
		}
	}
	return result
}

func (s *ResultSummary) add(result string) {
	switch result {
	case "pass":
		s.Pass++
	case "fail":
		s.Fail++
	case "error":
		s.Error++
	case "pending":
		s.Pending++
	default:
		s.Running++
	}
}

func (s ResultSummary) result() string {
	switch {
	case s.Running > 0:
		return "running"
	case s.Pending > 0:
		return "pending"
	case s.Error > 0:
		return "error"
	case s.Fail > 0:
		return "fail"
	default:
		return "pass"
	}
}

func (d *TaskDetailView) summarize(scenarios []ScenarioView) {
	byScenario := make(map[string]ResultSummary, len(scenarios))
	d.Progress = TaskProgress{Total: len(d.Executions)}
	for _, e := range d.Executions {
		d.Summary.add(e.Result)
		summary := byScenario[e.ScenarioID]
		summary.add(e.Result)
		byScenario[e.ScenarioID] = summary
		if storage.PlanEvalGenerateTerminal(e.Generate.Status) && storage.PlanEvalEvaluateTerminal(e.Evaluate.Status) {
			d.Progress.Finished++
		}
		if e.Generate.Status == storage.PlanEvalGenerateFailed {
			d.Progress.GenerateFailed++
		}
		ruleFailed := e.Artifact != nil && !e.Artifact.SchemaValid
		for _, check := range e.Checks {
			ruleFailed = ruleFailed || check.Status == storage.PlanEvalCheckFail
		}
		if e.Generate.Status == storage.PlanEvalGenerateDone && ruleFailed {
			d.Progress.RuleFailed++
		}
	}
	d.Result = d.Summary.result()
	d.Scenarios = make([]ScenarioResultView, 0, len(scenarios))
	for _, scene := range scenarios {
		summary := byScenario[scene.ID]
		d.Scenarios = append(d.Scenarios, ScenarioResultView{ScenarioView: scene, Result: summary.result(), Summary: summary})
	}
}

func documentSHA256(document string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(document)))
}

const maxReportBytes int64 = 4 << 30
const maxReportMetadataBytes int64 = 64 << 20

var errReportTooLarge = errors.New("report exceeds 4 GiB")

type reportWriter struct {
	io.Writer
	remaining int64
}

func (w *reportWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errReportTooLarge
	}
	n, err := w.Writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (s *Service) takeReportSlot(ctx context.Context) (release func(), err *Error) {
	select {
	case s.reportSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, s.internal(ctx.Err())
	}
	return sync.OnceFunc(func() { <-s.reportSlot }), nil
}

func spoolReport(ctx context.Context, write func(io.Writer) error) (*os.File, error) {
	file, err := os.CreateTemp("", "plan-eval-report-*.json")
	if err != nil {
		return nil, err
	}
	if err = os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, err
	}
	if err = write(&reportWriter{Writer: file, remaining: maxReportBytes}); err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func (s *Service) reportFailure(err error) *Error {
	if errors.Is(err, errReportTooLarge) {
		return fail(413, "report_too_large", "报告超过 4 GiB，请拆分任务后重试。")
	}
	return s.internal(err)
}

// TaskReport retains its slot until cleanup after HTTP copying. Read/encoding
// errors occur before headers; temporary files contain private original bytes.
func (s *Service) TaskReport(ctx context.Context, id string) (*os.File, func(), *Error) {
	release, slotErr := s.takeReportSlot(ctx)
	if slotErr != nil {
		return nil, nil, slotErr
	}
	abort := func(err *Error) (*os.File, func(), *Error) {
		release()
		return nil, nil, err
	}
	task, readErr := s.store.PlanEvalReportMetadata(ctx, id)
	if readErr != nil {
		return abort(s.mapStorageError(readErr))
	}
	// Settlement commits the terminal task and all results atomically; afterwards
	// neither worker leases nor cleanup can change these frozen records.
	if task.Status != storage.PlanEvalTaskDone {
		return abort(&Error{Status: 409, Code: "task_not_final", Detail: "任务尚未终结，请等待全部执行项完成后导出。", Extra: map[string]any{"task_id": task.ID, "status": task.Status}})
	}
	if task.SizeBytes > maxReportMetadataBytes {
		return abort(fail(413, "report_too_large", "报告元数据超过 64 MiB 保守预算，请拆分任务后重试。"))
	}
	detail, err := s.taskDetail(ctx, task.ID, false)
	if err != nil {
		return abort(err)
	}
	file, e := spoolReport(ctx, func(w io.Writer) error {
		return writeTaskReport(ctx, w, detail, s.store.PlanEvalExecutionInput, s.store.GetPlanEvalArtifact)
	})
	if e != nil {
		return abort(s.reportFailure(e))
	}
	return file, sync.OnceFunc(func() { file.Close(); release() }), nil
}

const evaluationReportSchema = "plan-eval-evaluation-report/v1"

type EvaluationReportView struct {
	EvaluationRunView
	Schema           string                     `json:"schema"`
	AgentVersion     string                     `json:"agent_version"`
	Executions       []ExecutionView            `json:"executions"`
	ExecutionInputs  map[string]ReportInputView `json:"execution_inputs"`
	ArtifactContents map[string]string          `json:"artifact_contents"`
}

func (s *Service) EvaluationReport(ctx context.Context, taskID, runID string) (*os.File, func(), *Error) {
	if runID == InitialEvaluationID {
		task, terr := s.store.GetPlanEvalTask(ctx, taskID)
		if terr != nil {
			return nil, nil, s.mapStorageError(terr)
		}
		if task.GenerateOnly() {
			return nil, nil, s.mapStorageError(storage.ErrPlanEvalNotFound)
		}
		return s.TaskReport(ctx, taskID)
	}
	release, slotErr := s.takeReportSlot(ctx)
	if slotErr != nil {
		return nil, nil, slotErr
	}
	abort := func(err *Error) (*os.File, func(), *Error) {
		release()
		return nil, nil, err
	}
	task, terr := s.store.GetPlanEvalTask(ctx, taskID)
	if terr != nil {
		return abort(s.mapStorageError(terr))
	}
	run, rerr := s.store.GetPlanEvalEvaluationRun(ctx, runID)
	if rerr != nil {
		return abort(s.mapStorageError(rerr))
	}
	if run.TaskID != task.ID {
		return abort(s.mapStorageError(storage.ErrPlanEvalNotFound))
	}
	if run.Status != storage.PlanEvalEvaluationDone && run.Status != storage.PlanEvalEvaluationFailed {
		return abort(&Error{Status: 409, Code: "evaluation_not_final", Detail: "本轮评估尚未终结，请等待评估完成后导出。", Extra: map[string]any{"run_id": run.ID, "status": run.Status}})
	}
	view, executions, verr := s.storedRound(ctx, task, *run, true)
	if verr != nil {
		return abort(verr)
	}
	file, e := spoolReport(ctx, func(w io.Writer) error {
		return writeEvaluationReport(ctx, w, view, executions, task.AgentVersion, s.store.PlanEvalExecutionInput, s.store.GetPlanEvalArtifact)
	})
	if e != nil {
		return abort(s.reportFailure(e))
	}
	return file, sync.OnceFunc(func() { file.Close(); release() }), nil
}

func writeTaskReport(ctx context.Context, w io.Writer, detail *TaskDetailView,
	readInput func(context.Context, string) (*storage.PlanEvalExecution, error),
	readArtifact func(context.Context, string) (*storage.PlanEvalArtifact, error),
) error {
	header, err := json.Marshal(struct {
		TaskDetailView
		Schema string `json:"schema"`
		TaskID string `json:"task_id"`
	}{*detail, "plan-eval-report/v1", detail.ID})
	if err != nil {
		return err
	}
	return writeReport(ctx, w, header, detail.ID, detail.Executions, readInput, readArtifact)
}

func writeEvaluationReport(ctx context.Context, w io.Writer, view *EvaluationRunView, executions []ExecutionView, agentVersion string,
	readInput func(context.Context, string) (*storage.PlanEvalExecution, error),
	readArtifact func(context.Context, string) (*storage.PlanEvalArtifact, error),
) error {
	header, err := json.Marshal(struct {
		EvaluationRunView
		Schema       string          `json:"schema"`
		AgentVersion string          `json:"agent_version"`
		Executions   []ExecutionView `json:"executions"`
	}{*view, evaluationReportSchema, agentVersion, executions})
	if err != nil {
		return err
	}
	return writeReport(ctx, w, header, view.TaskID, executions, readInput, readArtifact)
}

func writeReport(ctx context.Context, w io.Writer, header []byte, taskID string, executions []ExecutionView,
	readInput func(context.Context, string) (*storage.PlanEvalExecution, error),
	readArtifact func(context.Context, string) (*storage.PlanEvalArtifact, error),
) error {
	write := func(raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := w.Write(raw)
		return err
	}
	value := func(v any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return write(raw)
	}
	if err := write(header[:len(header)-1]); err != nil {
		return err
	}
	if err := write([]byte(`,"execution_inputs":{`)); err != nil {
		return err
	}
	// Match encoding/json's map-key order regardless of database row order.
	sorted := append([]ExecutionView(nil), executions...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	for i, execution := range sorted {
		if err := ctx.Err(); err != nil {
			return err
		}
		input, err := readInput(ctx, execution.ID)
		if err != nil {
			return err
		}
		if input.TaskID != taskID || input.ID != execution.ID {
			return storage.ErrPlanEvalNotFound
		}
		if i > 0 {
			if err := write([]byte(",")); err != nil {
				return err
			}
		}
		if err := value(execution.ID); err != nil {
			return err
		}
		if err := write([]byte(":")); err != nil {
			return err
		}
		if err := value(ReportInputView{
			AsOf: input.AsOf, RequestJSON: input.RequestJSON, SnapshotJSON: input.SnapshotJSON,
			RequestSHA256: documentSHA256(input.RequestJSON), SnapshotSHA256: documentSHA256(input.SnapshotJSON),
		}); err != nil {
			return err
		}
	}
	if err := write([]byte(`},"artifact_contents":{`)); err != nil {
		return err
	}
	artifactIDs := []string{}
	for _, execution := range sorted {
		if execution.Artifact != nil {
			artifactIDs = append(artifactIDs, execution.Artifact.ID)
		}
	}
	sort.Strings(artifactIDs)
	for i, id := range artifactIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		artifact, err := readArtifact(ctx, id)
		if err != nil {
			return err
		}
		if artifact.TaskID != taskID || artifact.ID != id {
			return storage.ErrPlanEvalNotFound
		}
		if i > 0 {
			if err := write([]byte(",")); err != nil {
				return err
			}
		}
		if err := value(id); err != nil {
			return err
		}
		if err := write([]byte(":")); err != nil {
			return err
		}
		// Even invalid JSON is a string, preserving its original bytes and digest.
		if err := value(artifact.Content); err != nil {
			return err
		}
	}
	return write([]byte("}}"))
}

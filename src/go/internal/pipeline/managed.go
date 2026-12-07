package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
)

const managedRecoveryBatch = 100
const maxStepChunks = 5000
const maxManagedRewinds = 4

var ErrNoFailedStep = errors.New("pipeline has no failed step to retry")

func (o *Orchestrator) managedStore() (job.ManagedPipelineStore, error) {
	store, ok := o.store.(job.ManagedPipelineStore)
	if !ok {
		return nil, errors.New("pipeline store does not support managed runs")
	}
	return store, nil
}

func (o *Orchestrator) PrepareManaged(name, userID, createdBy, key, inputJSON string) (*job.PipelineRun, *job.Job, error) {
	return o.PrepareManagedWithID(o.newRun(), name, userID, createdBy, key, inputJSON)
}

func (o *Orchestrator) PrepareManagedWithID(runID, name, userID, createdBy, key, inputJSON string) (*job.PipelineRun, *job.Job, error) {
	def, ok := o.reg.Get(name)
	if !ok || !def.Managed {
		return nil, nil, fmt.Errorf("pipeline %q is not registered for managed execution", name)
	}
	now := o.now()
	run := &job.PipelineRun{
		RunID: runID, Name: name, UserID: userID, CreatedBy: createdBy, InputJSON: inputJSON,
		Managed: true, Status: job.StatusRunning, IdempotencyKey: key, CreatedAt: now, UpdatedAt: now,
		Steps: make([]job.PipelineStep, len(def.Steps)),
	}
	for i, step := range def.Steps {
		run.Steps[i] = job.PipelineStep{
			Name: step.Name, JobType: step.JobType, Status: job.StatusQueued, ContinueOnFailure: step.ContinueOnFailure,
		}
	}
	return run, o.managedStepJob(run, def.Steps[0], 0, managedStepInput(run, def.Steps[0], ""), now), nil
}

func (o *Orchestrator) StartManaged(ctx context.Context, name, userID, createdBy, key, inputJSON string) (*job.PipelineRun, error) {
	store, err := o.managedStore()
	if err != nil {
		return nil, err
	}
	run, first, err := o.PrepareManaged(name, userID, createdBy, key, inputJSON)
	if err != nil {
		return nil, err
	}
	if err := store.CreateManaged(ctx, run, first); err != nil {
		if errors.Is(err, job.ErrConflict) && key != "" {
			return store.FindByIdempotencyKey(ctx, userID, key)
		}
		return nil, err
	}
	o.publishManaged(ctx, first.ID)
	return run, nil
}

func (o *Orchestrator) PublishManaged(ctx context.Context, jobID string) error {
	publisher, ok := o.enq.(interface {
		PublishManaged(context.Context, string) error
	})
	if !ok {
		return errors.New("pipeline enqueuer does not support managed publication")
	}
	return publisher.PublishManaged(ctx, jobID)
}

func (o *Orchestrator) publishManaged(ctx context.Context, jobID string) {
	if err := o.PublishManaged(ctx, jobID); err != nil {
		o.log.Warn("pipeline job awaits publication", zap.String("job_id", jobID), zap.Error(err))
	}
}

func (o *Orchestrator) RetryManaged(ctx context.Context, runID string) error {
	store, err := o.managedStore()
	if err != nil {
		return err
	}
	return o.RetryManagedWithReservation(ctx, runID, store.MutateManaged)
}

func (o *Orchestrator) RetryManagedWithReservation(ctx context.Context, runID string, reserve func(context.Context, string, func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error) error {
	var next *job.Job
	err := reserve(ctx, runID, func(run *job.PipelineRun, tx job.ManagedPipelineTx) (bool, error) {
		def, ok := o.reg.Get(run.Name)
		if !run.Managed || !ok || !def.Managed || run.Outcome == "superseded" {
			return false, ErrNoFailedStep
		}
		i := failedManagedStep(run)
		if i < 0 {
			return false, ErrNoFailedStep
		}
		def, err := managedDefinitionForRun(def, run)
		if err != nil {
			return false, err
		}
		step := &run.Steps[i]
		input, err := managedRetryInput(ctx, tx, run, def.Steps[i], i)
		if err != nil {
			return false, err
		}
		now := o.now()
		step.RetryGeneration++
		step.Status = job.StatusQueued
		step.ErrorCode, step.ErrorMessage, step.Outcome, step.Reason = "", "", "", ""
		if run.Status == job.StatusFailed {
			if run.Reason == "rewind_limit" {
				run.RewindsSinceRetry = 0
			}
			run.Status = job.StatusRunning
			run.Outcome, run.Reason, run.ErrorMessage, run.CompletedAt = "", "", "", nil
		}
		run.UpdatedAt = now
		next = o.managedStepJob(run, def.Steps[i], i, input, now)
		return true, tx.CreateJob(ctx, next)
	})
	if err == nil && next != nil {
		o.publishManaged(ctx, next.ID)
	}
	return err
}

func managedRetryInput(ctx context.Context, tx job.ManagedPipelineTx, run *job.PipelineRun, def StepDef, i int) (string, error) {
	if current := run.Steps[i].JobID; current != "" {
		prior, err := tx.ReadJob(ctx, current)
		if err == nil {
			return prior.InputJSON, nil
		}
		if !job.IsNotFound(err) {
			return "", err
		}
	}
	var result string
	if i > 0 && run.Steps[i-1].JobID != "" {
		prior, err := tx.ReadJob(ctx, run.Steps[i-1].JobID)
		if err != nil && !job.IsNotFound(err) {
			return "", err
		}
		if prior != nil {
			result = prior.ResultJSON
		}
	}
	return managedStepInput(run, def, result), nil
}

func managedStepInput(run *job.PipelineRun, def StepDef, upstream string) string {
	return mergeStepInput(run.InputJSON, mergeStepInput(def.InputJSON, upstream))
}

func managedDefinitionForRun(def Def, run *job.PipelineRun) (Def, error) {
	if slices.EqualFunc(def.Steps, run.Steps, func(registered StepDef, saved job.PipelineStep) bool {
		return registered.Name == saved.Name && registered.JobType == saved.JobType
	}) {
		return def, nil
	}
	byName := make(map[string]StepDef, len(def.Steps))
	for _, step := range def.Steps {
		if _, exists := byName[step.Name]; exists {
			return Def{}, fmt.Errorf("pipeline %q cannot restore step order with repeated step name %q", run.Name, step.Name)
		}
		byName[step.Name] = step
	}
	def.Steps = make([]StepDef, len(run.Steps))
	for i, step := range run.Steps {
		registered, ok := byName[step.Name]
		if !ok {
			return Def{}, fmt.Errorf("pipeline %q has no managed definition for step %q", run.Name, step.Name)
		}
		def.Steps[i] = registered
	}
	return def, nil
}

func failedManagedStep(run *job.PipelineRun) int {
	if run.Status == job.StatusFailed && run.CurrentStep >= 0 && run.CurrentStep < len(run.Steps) &&
		run.Steps[run.CurrentStep].Status == job.StatusFailed {
		return run.CurrentStep
	}
	for i, step := range run.Steps {
		if step.Status == job.StatusFailed && step.ContinueOnFailure {
			return i
		}
	}
	return -1
}

func (o *Orchestrator) ReconcileManaged(ctx context.Context) error {
	store, err := o.managedStore()
	if err != nil {
		return err
	}
	terminal, terminalErr := store.ManagedTerminal(ctx, managedRecoveryBatch)
	err = terminalErr
	for _, j := range terminal {
		err = errors.Join(err, o.applyManagedResult(ctx, j))
	}
	pending, pendingErr := store.ManagedPending(ctx, o.now(), managedRecoveryBatch)
	err = errors.Join(err, pendingErr)
	for _, j := range pending {
		err = errors.Join(err, o.PublishManaged(ctx, j.ID))
	}
	return err
}

func (o *Orchestrator) managedStepJob(run *job.PipelineRun, def StepDef, i int, input string, now time.Time) *job.Job {
	step := &run.Steps[i]
	step.JobID = o.newJob()
	key := fmt.Sprintf("pipeline:%s:%d:%d:%d", run.RunID, i, step.RetryGeneration, step.ChunkSeq)
	if run.RewindGeneration > 0 {
		key += fmt.Sprintf(":rewind:%d", run.RewindGeneration)
	}
	return &job.Job{
		ID: step.JobID, UserID: run.UserID, Type: step.JobType, Status: job.StatusQueued,
		InputJSON: input, PipelineRunID: run.RunID, Managed: true, Background: def.Background,
		StepName: step.Name, ChunkSeq: step.ChunkSeq, RetryGeneration: step.RetryGeneration,
		RewindGeneration: run.RewindGeneration, IdempotencyKey: key,
		CreatedAt: now, UpdatedAt: now,
	}
}

func (o *Orchestrator) applyManagedResult(ctx context.Context, delivered *job.Job) error {
	store, err := o.managedStore()
	if err != nil {
		return err
	}
	var next *job.Job
	err = store.MutateManaged(ctx, delivered.PipelineRunID, func(run *job.PipelineRun, tx job.ManagedPipelineTx) (bool, error) {
		j, err := tx.ReadJob(ctx, delivered.ID)
		if err != nil {
			if job.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if !j.Status.Terminal() || j.AppliedAt != nil {
			return false, nil
		}
		now := o.now()
		i := stepIndexByJobID(run, j.ID)
		if i < 0 || run.Outcome == "superseded" {
			return false, tx.MarkJobApplied(ctx, j.ID, now)
		}
		def, ok := o.reg.Get(run.Name)
		if !ok || !def.Managed {
			return false, fmt.Errorf("pipeline %q has no managed definition", run.Name)
		}
		def, err = managedDefinitionForRun(def, run)
		if err != nil {
			return false, err
		}
		next, err = o.advanceManaged(ctx, tx, run, def, i, j, now)
		if err != nil {
			return false, err
		}
		return true, tx.MarkJobApplied(ctx, j.ID, now)
	})
	if job.IsNotFound(err) {
		return store.MarkJobApplied(ctx, delivered.ID, o.now())
	}
	if err == nil && next != nil {
		o.log.Info("managed pipeline job reserved", zap.String("run_id", next.PipelineRunID),
			zap.String("predecessor_job_id", delivered.ID), zap.String("job_id", next.ID),
			zap.String("step", next.StepName), zap.Int("chunk_seq", next.ChunkSeq),
			zap.Int("rewind_generation", next.RewindGeneration))
		o.publishManaged(ctx, next.ID)
	}
	return err
}

func (o *Orchestrator) advanceManaged(ctx context.Context, tx job.ManagedPipelineTx, run *job.PipelineRun, def Def, i int, j *job.Job, now time.Time) (*job.Job, error) {
	step := &run.Steps[i]
	step.Status = j.Status
	step.ErrorCode, step.ErrorMessage = j.ErrorCode, j.ErrorMessage
	step.Outcome, step.Reason = managedOutcome(j)
	run.UpdatedAt = now
	stepDef := def.Steps[i]
	if i == run.CurrentStep && run.Status == job.StatusRunning && stepDef.Rewind != nil {
		target, input, delay := stepDef.Rewind(j)
		if target != "" {
			return o.rewindManaged(ctx, tx, run, def, i, target, input, delay, now)
		}
	}
	if step.Outcome == "superseded" {
		run.Status, run.Outcome, run.Reason, run.CompletedAt = job.StatusFailed, step.Outcome, step.Reason, &now
		step.Status = job.StatusFailed
		return nil, nil
	}
	if j.Status == job.StatusDone && stepDef.Continue != nil {
		continuation, more := stepDef.Continue(j)
		if more && step.ChunkSeq < maxStepChunks-1 {
			step.ChunkSeq++
			step.Status, step.Outcome, step.Reason = job.StatusRunning, "", ""
			next := o.managedStepJob(run, stepDef, i, mergeStepInput(run.InputJSON, mergeStepInput(continuation, j.InputJSON)), now)
			if stepDef.ContinuationDelay != nil {
				available := now.Add(stepDef.ContinuationDelay(j))
				next.AvailableAt = &available
			}
			return next, tx.CreateJob(ctx, next)
		}
		if more {
			step.Status = job.StatusFailed
			step.ErrorCode = "continuation_limit"
			step.ErrorMessage = "pipeline step exceeded continuation budget"
		}
	}
	if i != run.CurrentStep || run.Status == job.StatusDone {
		if run.Status == job.StatusDone {
			run.Outcome = managedSummary(run)
		}
		return nil, nil
	}
	if step.Status == job.StatusFailed && !step.ContinueOnFailure {
		run.Status, run.ErrorMessage, run.CompletedAt = job.StatusFailed, step.ErrorMessage, &now
		run.Reason = step.ErrorCode
		return nil, nil
	}
	if i+1 < len(run.Steps) {
		run.CurrentStep++
		nextDef := def.Steps[i+1]
		input := j.ResultJSON
		if step.Status == job.StatusFailed {
			input = j.InputJSON
		}
		next := o.managedStepJob(run, nextDef, i+1, managedStepInput(run, nextDef, input), now)
		return next, tx.CreateJob(ctx, next)
	}
	run.Status, run.Outcome, run.CompletedAt = job.StatusDone, managedSummary(run), &now
	if def.FollowOn == "" {
		return nil, nil
	}
	child, first, err := o.PrepareManaged(def.FollowOn, run.UserID, run.CreatedBy, "pipeline-child:"+run.RunID, run.InputJSON)
	if err != nil {
		return nil, err
	}
	child.ParentRunID = run.RunID
	return first, tx.CreateManaged(ctx, child, first)
}

func (o *Orchestrator) rewindManaged(ctx context.Context, tx job.ManagedPipelineTx, run *job.PipelineRun, def Def, current int, targetName, input string, delay time.Duration, now time.Time) (*job.Job, error) {
	target := -1
	for i := 0; i <= current; i++ {
		if run.Steps[i].Name == targetName {
			target = i
			break
		}
	}
	if target < 0 {
		failManagedRewind(run, current, "rewind_invalid_target", fmt.Sprintf("cannot rewind pipeline to step %q", targetName), now)
		return nil, nil
	}
	if run.RewindsSinceRetry >= maxManagedRewinds {
		failManagedRewind(run, current, "rewind_limit", "automatic rewind budget exhausted; retry the pipeline step to continue", now)
		return nil, nil
	}

	step := def.Steps[target]
	upstream := ""
	if target > 0 {
		prior := run.Steps[target-1]
		if prior.JobID != "" {
			j, err := tx.ReadJob(ctx, prior.JobID)
			if err != nil && !job.IsNotFound(err) {
				return nil, err
			}
			if j != nil {
				upstream = j.ResultJSON
				if prior.Status == job.StatusFailed {
					upstream = j.InputJSON
				}
			}
		}
	}
	input = mergeStepInput(run.InputJSON, mergeStepInput(input, mergeStepInput(step.InputJSON, upstream)))
	for i := target; i < len(run.Steps); i++ {
		reset := &run.Steps[i]
		reset.Status, reset.JobID, reset.ChunkSeq = job.StatusQueued, "", 0
		reset.Outcome, reset.Reason, reset.ErrorCode, reset.ErrorMessage = "", "", "", ""
	}
	run.CurrentStep = target
	run.RewindGeneration++
	run.RewindsSinceRetry++
	run.Outcome, run.Reason, run.ErrorMessage, run.CompletedAt = "", "", "", nil
	next := o.managedStepJob(run, step, target, input, now)
	if delay > 0 {
		available := now.Add(delay)
		next.AvailableAt = &available
	}
	return next, tx.CreateJob(ctx, next)
}

func failManagedRewind(run *job.PipelineRun, current int, code, message string, now time.Time) {
	step := &run.Steps[current]
	step.Status, step.Outcome, step.Reason = job.StatusFailed, "", code
	step.ErrorCode, step.ErrorMessage = code, message
	run.Status, run.Outcome, run.Reason = job.StatusFailed, "", code
	run.ErrorMessage, run.CompletedAt = message, &now
}

func managedOutcome(j *job.Job) (string, string) {
	var result struct {
		Status          string `json:"status"`
		Reason          string `json:"reason"`
		SupersedeReason string `json:"supersede_reason"`
	}
	if j.ErrorCode == "binding_revision_changed" || j.ErrorCode == "binding_superseded" {
		return "superseded", j.ErrorMessage
	}
	if json.Unmarshal([]byte(j.ResultJSON), &result) != nil {
		return "", ""
	}
	switch result.Status {
	case "superseded":
		if result.Reason == "" {
			result.Reason = result.SupersedeReason
		}
		return result.Status, result.Reason
	case "completed_with_gaps", "skipped":
		return result.Status, result.Reason
	default:
		return "", ""
	}
}

func managedSummary(run *job.PipelineRun) string {
	for _, step := range run.Steps {
		if step.Status == job.StatusFailed || step.Outcome == "completed_with_gaps" {
			return "completed_with_gaps"
		}
	}
	return "completed"
}

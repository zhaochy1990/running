package api

import (
	"encoding/json"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

// createJobRequest is the POST /jobs body. user_id is honored only for the
// internal tier (the subject the job operates on); for the user tier it is
// ignored and derived from the JWT sub.
type createJobRequest struct {
	Type   string          `json:"type" binding:"required" example:"watch_sync"`
	UserID string          `json:"user_id,omitempty"`
	Input  json.RawMessage `json:"input,omitempty" swaggertype:"object"`
}

// enqueueJobResponse is returned by POST /jobs. Deduplicated is true when an
// Idempotency-Key matched an existing job (HTTP 200) rather than creating one.
type enqueueJobResponse struct {
	JobID        string `json:"job_id"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
}

// startPipelineRequest is the POST /pipelines body. name selects the pipeline to
// start (required). user_id (the subject) is honored only for the internal tier.
type startPipelineRequest struct {
	Name   string          `json:"name" example:"onboarding"`
	UserID string          `json:"user_id,omitempty"`
	Input  json.RawMessage `json:"input,omitempty" swaggertype:"object"`
}

// startPipelineResponse is returned by POST /pipelines.
type startPipelineResponse struct {
	RunID        string `json:"run_id"`
	PipelineName string `json:"pipeline_name"`
	Deduplicated bool   `json:"deduplicated,omitempty"`
}

// syncRequest is the optional POST /api/{user}/sync body. All fields are
// optional; an omitted mode defaults to "incremental" for this endpoint. It
// mirrors provider.SyncOptionsInput (the shared watch_sync payload contract).
type syncRequest struct {
	Mode    string `json:"mode,omitempty" example:"incremental" enums:"full,incremental"`
	Content string `json:"content,omitempty" example:"all" enums:"all,activities,health,schedule"`
	Limit   int    `json:"limit,omitempty" example:"0"`
}

// jobStateResponse is the GET /jobs/{job_id} body.
type jobStateResponse struct {
	JobID          string     `json:"job_id"`
	UserID         string     `json:"user_id,omitempty"`
	CreatedBy      string     `json:"created_by,omitempty"`
	JobType        string     `json:"job_type"`
	Status         string     `json:"status"`
	ProgressPct    int        `json:"progress_pct"`
	Stage          string     `json:"stage,omitempty"`
	Attempts       int        `json:"attempts"`
	InputJSON      string     `json:"input_json,omitempty"`
	ResultJSON     string     `json:"result_json,omitempty"`
	ErrorCode      string     `json:"error_code,omitempty"`
	ErrorMessage   string     `json:"error_message,omitempty"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	HeartbeatAt    *time.Time `json:"heartbeat_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

// pipelineStepResponse is one step in a run's aggregate state.
type pipelineStepResponse struct {
	LegacyJobID  string                `json:"legacy_job_id,omitempty"`
	ChunkSeq     *int                  `json:"chunk_seq,omitempty"`
	Outcome      string                `json:"outcome,omitempty"`
	Reason       string                `json:"reason,omitempty"`
	ErrorMessage string                `json:"error_message,omitempty"`
	CheckpointAt *time.Time            `json:"checkpoint_at,omitempty"`
	TargetFrom   string                `json:"target_from,omitempty"`
	TargetTo     string                `json:"target_to,omitempty"`
	ScannedFrom  *string               `json:"scanned_from,omitempty"`
	ScannedTo    *string               `json:"scanned_to,omitempty"`
	ObservedFrom *string               `json:"observed_from,omitempty"`
	ObservedTo   *string               `json:"observed_to,omitempty"`
	Jobs         []pipelineJobResponse `json:"jobs,omitempty"`

	Name              string `json:"name"`
	JobType           string `json:"job_type"`
	Status            string `json:"status"`
	JobID             string `json:"job_id,omitempty"`
	ContinueOnFailure bool   `json:"continue_on_failure,omitempty"`
}

// runStateResponse is the GET /pipelines/{run_id} body.
type pipelineJobResponse struct {
	Attempt             int        `json:"attempt,omitempty"`
	JobID               string     `json:"job_id"`
	Status              job.Status `json:"status"`
	ChunkSeq            *int       `json:"chunk_seq,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	CompletedAt         *time.Time `json:"completed_at,omitempty"`
	ErrorMessage        string     `json:"error_message,omitempty"`
	RecomputeRunID      string     `json:"recompute_run_id,omitempty"`
	CalibrationRunID    string     `json:"calibration_run_id,omitempty"`
	AnalysisAsOfDay     string     `json:"analysis_as_of_day,omitempty"`
	recomputeCheckpoint bool
}

type runStateResponse struct {
	ParentRunID    string `json:"parent_run_id,omitempty"`
	SuccessorRunID string `json:"successor_run_id,omitempty"`
	Outcome        string `json:"outcome,omitempty"`
	Reason         string `json:"reason,omitempty"`

	RunID        string                 `json:"run_id"`
	UserID       string                 `json:"user_id,omitempty"`
	CreatedBy    string                 `json:"created_by,omitempty"`
	PipelineName string                 `json:"pipeline_name"`
	Status       string                 `json:"status"`
	CurrentStep  int                    `json:"current_step"`
	Steps        []pipelineStepResponse `json:"steps"`
	ErrorMessage string                 `json:"error_message,omitempty"`
	CreatedAt    time.Time              `json:"created_at"`
	UpdatedAt    time.Time              `json:"updated_at"`
	CompletedAt  *time.Time             `json:"completed_at,omitempty"`
}

// userPipelinesResponse is the GET /api/users/{uid}/pipelines body: a user's
// pipeline runs, most recent first.
type userPipelinesResponse struct {
	Pipelines []runStateResponse `json:"pipelines"`
}

// pipelineRunsAdminResponse is the GET /api/admin/pipeline-runs body: pipeline
// runs across all users, newest first, with the total matching the filters
// (before pagination) so the admin UI can page.
type pipelineRunsAdminResponse struct {
	Runs   []runStateResponse `json:"runs"`
	Total  int64              `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

// errorResponse is the uniform error envelope.
type errorResponse struct {
	Error string `json:"error"`
}

// JobCatalogEntry describes one supported job type for GET /jobs. Exported so
// cmd/api can populate it from internal/catalog without the api package
// depending on the catalog.
type JobCatalogEntry struct {
	Type          string          `json:"type" example:"watch_sync"`
	Description   string          `json:"description"`
	UserInitiable bool            `json:"user_initiable"`
	InputSchema   json.RawMessage `json:"input_schema" swaggertype:"object"`
	ExampleInput  json.RawMessage `json:"example_input" swaggertype:"object"`
}

// jobCatalogResponse is the GET /jobs body.
type jobCatalogResponse struct {
	Jobs []JobCatalogEntry `json:"jobs"`
}

// PipelineStepInfo names one step of a pipeline (its ordered job type).
type PipelineStepInfo struct {
	Name              string `json:"name"`
	JobType           string `json:"job_type"`
	ContinueOnFailure bool   `json:"continue_on_failure,omitempty"`
}

// PipelineCatalogEntry describes one supported pipeline for GET /pipelines.
type PipelineCatalogEntry struct {
	Name          string             `json:"name" example:"onboarding"`
	Description   string             `json:"description"`
	UserInitiable bool               `json:"user_initiable"`
	Steps         []PipelineStepInfo `json:"steps"`
	InputSchema   json.RawMessage    `json:"input_schema" swaggertype:"object"`
	ExampleInput  json.RawMessage    `json:"example_input" swaggertype:"object"`
}

// pipelineCatalogResponse is the GET /pipelines body.
type pipelineCatalogResponse struct {
	Pipelines []PipelineCatalogEntry `json:"pipelines"`
}

func toJobStateResponse(j *job.Job) jobStateResponse {
	return jobStateResponse{
		JobID:          j.ID,
		UserID:         j.UserID,
		CreatedBy:      j.CreatedBy,
		JobType:        j.Type,
		Status:         string(j.Status),
		ProgressPct:    j.ProgressPct,
		Stage:          j.Stage,
		Attempts:       j.Attempts,
		InputJSON:      j.InputJSON,
		ResultJSON:     j.ResultJSON,
		ErrorCode:      j.ErrorCode,
		ErrorMessage:   j.ErrorMessage,
		IdempotencyKey: j.IdempotencyKey,
		HeartbeatAt:    j.HeartbeatAt,
		CreatedAt:      j.CreatedAt,
		UpdatedAt:      j.UpdatedAt,
		CompletedAt:    j.CompletedAt,
	}
}

func toRunStateResponse(r *job.PipelineRun) runStateResponse {
	steps := make([]pipelineStepResponse, len(r.Steps))
	for i, s := range r.Steps {
		steps[i] = pipelineStepResponse{
			Name:              s.Name,
			JobType:           s.JobType,
			Status:            string(s.Status),
			JobID:             s.JobID,
			ContinueOnFailure: s.ContinueOnFailure,
			Outcome:           s.Outcome, Reason: s.Reason, ErrorMessage: s.ErrorMessage, LegacyJobID: s.LegacyJobID,
		}
		if r.Managed && s.JobID != "" {
			steps[i].ChunkSeq = &s.ChunkSeq
		}
	}
	return runStateResponse{
		RunID: r.RunID, ParentRunID: r.ParentRunID, Outcome: r.Outcome, Reason: r.Reason,
		UserID:       r.UserID,
		CreatedBy:    r.CreatedBy,
		PipelineName: r.Name,
		Status:       string(r.Status),
		CurrentStep:  r.CurrentStep,
		Steps:        steps,
		ErrorMessage: r.ErrorMessage,
		CreatedAt:    r.CreatedAt,
		UpdatedAt:    r.UpdatedAt,
		CompletedAt:  r.CompletedAt,
	}
}

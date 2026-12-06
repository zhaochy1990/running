// Package storage is the only place that talks to MySQL. It maps the job domain
// (internal/job) onto GORM models and implements job.Store / job.PipelineStore.
//
// Timestamps are DATETIME(6) holding UTC; the DSN is forced to loc=UTC &
// parseTime=true (see Open) and GORM's automatic timestamp management is
// disabled so the domain remains the single source of time truth (ADR 0003).
package storage

import (
	"encoding/json"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

// jobModel is the GORM row for a job. autoCreateTime/autoUpdateTime are disabled
// so GORM never overwrites the timestamps the domain sets.
type jobModel struct {
	ID string `gorm:"column:id;type:char(36);primaryKey"`
	// UserID is the athlete whose data the job operates on (subject). NULL for
	// system jobs (e.g. the deploy smoke handler). MySQL treats NULLs as
	// distinct, so many system rows coexist while a set (user_id, idempotency_key)
	// pair is unique (uq_jobs_user_idem).
	UserID *string `gorm:"column:user_id;type:varchar(191);index:idx_jobs_user;uniqueIndex:uq_jobs_user_idem,priority:1"`
	// CreatedBy is the actor that triggered creation (JWT sub, or NULL for
	// internal / orchestrator-created jobs). Provenance only.
	CreatedBy    *string `gorm:"column:created_by;type:varchar(191)"`
	Type         string  `gorm:"column:job_type;type:varchar(191);index;not null"`
	Status       string  `gorm:"column:status;type:varchar(32);index;not null;index:idx_jobs_managed_status,priority:2"`
	Attempts     int     `gorm:"column:attempts;not null;default:0"`
	Stage        string  `gorm:"column:stage;type:varchar(191)"`
	ProgressPct  int     `gorm:"column:progress_pct;not null;default:0"`
	InputJSON    string  `gorm:"column:input_json;type:longtext"`
	ResultJSON   string  `gorm:"column:result_json;type:longtext"`
	ErrorCode    string  `gorm:"column:error_code;type:varchar(191)"`
	ErrorMessage string  `gorm:"column:error_message;type:text"`
	// IdempotencyKey is NULL for keyless jobs (pipeline steps, retries). MySQL &
	// SQLite treat NULLs as distinct, so many keyless rows coexist while a set
	// key is unique for a user (uq_jobs_user_idem).
	IdempotencyKey   *string    `gorm:"column:idempotency_key;type:varchar(191);uniqueIndex:uq_jobs_user_idem,priority:2"`
	PipelineRunID    string     `gorm:"column:pipeline_run_id;type:char(36);index"`
	Managed          bool       `gorm:"column:managed;not null;default:false;index:idx_jobs_managed_status,priority:1"`
	Background       bool       `gorm:"column:background;not null;default:false"`
	StepName         string     `gorm:"column:step_name;type:varchar(191)"`
	ChunkSeq         int        `gorm:"column:chunk_seq;not null;default:0"`
	RetryGeneration  int        `gorm:"column:retry_generation;not null;default:0"`
	RewindGeneration int        `gorm:"column:rewind_generation;not null;default:0"`
	FailureRetries   int        `gorm:"column:failure_retries;not null;default:0"`
	AvailableAt      *time.Time `gorm:"column:available_at;type:datetime(6)"`
	PublishAfter     *time.Time `gorm:"column:publish_after;type:datetime(6)"`
	AppliedAt        *time.Time `gorm:"column:applied_at;type:datetime(6)"`
	// HeartbeatAt is the last progress heartbeat a handler stamped (ADR 0033).
	// NULL for pipeline step jobs and jobs that have never run.
	HeartbeatAt *time.Time `gorm:"column:heartbeat_at;type:datetime(6)"`
	CreatedAt   time.Time  `gorm:"column:created_at;type:datetime(6);autoCreateTime:false"`
	UpdatedAt   time.Time  `gorm:"column:updated_at;type:datetime(6);autoUpdateTime:false"`
	CompletedAt *time.Time `gorm:"column:completed_at;type:datetime(6)"`
}

func (jobModel) TableName() string { return "jobs" }

// nullIfEmpty maps "" -> NULL so keyless idempotency columns don't collide.
func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// derefString maps a NULL idempotency column back to "".
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func toJobModel(j *job.Job) *jobModel {
	return &jobModel{
		ID:               j.ID,
		UserID:           nullIfEmpty(j.UserID),
		CreatedBy:        nullIfEmpty(j.CreatedBy),
		Type:             j.Type,
		Status:           string(j.Status),
		Attempts:         j.Attempts,
		Stage:            j.Stage,
		ProgressPct:      j.ProgressPct,
		InputJSON:        j.InputJSON,
		ResultJSON:       j.ResultJSON,
		ErrorCode:        j.ErrorCode,
		ErrorMessage:     j.ErrorMessage,
		IdempotencyKey:   nullIfEmpty(j.IdempotencyKey),
		PipelineRunID:    j.PipelineRunID,
		Managed:          j.Managed,
		Background:       j.Background,
		StepName:         j.StepName,
		ChunkSeq:         j.ChunkSeq,
		RetryGeneration:  j.RetryGeneration,
		RewindGeneration: j.RewindGeneration,
		FailureRetries:   j.FailureRetries,
		AvailableAt:      j.AvailableAt,
		PublishAfter:     j.PublishAfter,
		AppliedAt:        j.AppliedAt,
		HeartbeatAt:      j.HeartbeatAt,
		CreatedAt:        j.CreatedAt,
		UpdatedAt:        j.UpdatedAt,
		CompletedAt:      j.CompletedAt,
	}
}

func (m *jobModel) toDomain() *job.Job {
	return &job.Job{
		ID:               m.ID,
		UserID:           derefString(m.UserID),
		CreatedBy:        derefString(m.CreatedBy),
		Type:             m.Type,
		Status:           job.Status(m.Status),
		Attempts:         m.Attempts,
		Stage:            m.Stage,
		ProgressPct:      m.ProgressPct,
		InputJSON:        m.InputJSON,
		ResultJSON:       m.ResultJSON,
		ErrorCode:        m.ErrorCode,
		ErrorMessage:     m.ErrorMessage,
		IdempotencyKey:   derefString(m.IdempotencyKey),
		PipelineRunID:    m.PipelineRunID,
		Managed:          m.Managed,
		Background:       m.Background,
		StepName:         m.StepName,
		ChunkSeq:         m.ChunkSeq,
		RetryGeneration:  m.RetryGeneration,
		RewindGeneration: m.RewindGeneration,
		FailureRetries:   m.FailureRetries,
		AvailableAt:      m.AvailableAt,
		PublishAfter:     m.PublishAfter,
		AppliedAt:        m.AppliedAt,
		HeartbeatAt:      m.HeartbeatAt,
		CreatedAt:        m.CreatedAt,
		UpdatedAt:        m.UpdatedAt,
		CompletedAt:      m.CompletedAt,
	}
}

// pipelineRunModel is the GORM row for a pipeline run. Steps are stored as a JSON
// blob (denormalized), matching the reference design.
type pipelineRunModel struct {
	RunID string `gorm:"column:run_id;type:char(36);primaryKey"`
	// UserID is the athlete whose data this run operates on (subject). NULL for a
	// system run. Unique with idempotency_key (uq_runs_user_idem) and indexed for
	// per-user listing (idx_runs_user).
	UserID *string `gorm:"column:user_id;type:varchar(191);index:idx_runs_user;uniqueIndex:uq_runs_user_idem,priority:1"`
	// CreatedBy is the actor that triggered the run (JWT sub, or NULL for an
	// internal caller). Provenance only.
	CreatedBy           *string    `gorm:"column:created_by;type:varchar(191)"`
	Name                string     `gorm:"column:name;type:varchar(191);not null"`
	ParentRunID         *string    `gorm:"column:parent_run_id;type:char(36);uniqueIndex"`
	Managed             bool       `gorm:"column:managed;not null;default:false"`
	Outcome             string     `gorm:"column:outcome;type:varchar(32)"`
	Reason              string     `gorm:"column:reason;type:text"`
	InputJSON           string     `gorm:"column:input_json;type:longtext"`
	Status              string     `gorm:"column:status;type:varchar(32);index;not null"`
	CurrentStep         int        `gorm:"column:current_step;not null;default:0"`
	RewindGeneration    int        `gorm:"column:rewind_generation;not null;default:0"`
	RewindsSinceRetry   int        `gorm:"column:rewinds_since_retry;not null;default:0"`
	StepsJSON           string     `gorm:"column:steps_json;type:longtext"`
	ErrorMessage        string     `gorm:"column:error_message;type:text"`
	CompletionApplied   bool       `gorm:"column:completion_applied;not null;default:false"`
	CompletionClaimID   string     `gorm:"column:completion_claim_id;type:char(36);index"`
	CompletionClaimedAt *time.Time `gorm:"column:completion_claimed_at;type:datetime(6)"`
	IdempotencyKey      *string    `gorm:"column:idempotency_key;type:varchar(191);uniqueIndex:uq_runs_user_idem,priority:2"`
	CreatedAt           time.Time  `gorm:"column:created_at;type:datetime(6);autoCreateTime:false"`
	UpdatedAt           time.Time  `gorm:"column:updated_at;type:datetime(6);autoUpdateTime:false"`
	CompletedAt         *time.Time `gorm:"column:completed_at;type:datetime(6)"`
}

func (pipelineRunModel) TableName() string { return "pipeline_runs" }

func toPipelineModel(r *job.PipelineRun) (*pipelineRunModel, error) {
	steps, err := json.Marshal(r.Steps)
	if err != nil {
		return nil, err
	}
	return &pipelineRunModel{
		RunID:               r.RunID,
		UserID:              nullIfEmpty(r.UserID),
		CreatedBy:           nullIfEmpty(r.CreatedBy),
		Name:                r.Name,
		ParentRunID:         nullIfEmpty(r.ParentRunID),
		Managed:             r.Managed,
		Outcome:             r.Outcome,
		Reason:              r.Reason,
		InputJSON:           r.InputJSON,
		Status:              string(r.Status),
		CurrentStep:         r.CurrentStep,
		RewindGeneration:    r.RewindGeneration,
		RewindsSinceRetry:   r.RewindsSinceRetry,
		StepsJSON:           string(steps),
		ErrorMessage:        r.ErrorMessage,
		CompletionApplied:   r.CompletionApplied,
		CompletionClaimID:   r.CompletionClaimID,
		CompletionClaimedAt: r.CompletionClaimedAt,
		IdempotencyKey:      nullIfEmpty(r.IdempotencyKey),
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
		CompletedAt:         r.CompletedAt,
	}, nil
}

func (m *pipelineRunModel) toDomain() (*job.PipelineRun, error) {
	var steps []job.PipelineStep
	if m.StepsJSON != "" {
		if err := json.Unmarshal([]byte(m.StepsJSON), &steps); err != nil {
			return nil, err
		}
	}
	return &job.PipelineRun{
		RunID:               m.RunID,
		UserID:              derefString(m.UserID),
		CreatedBy:           derefString(m.CreatedBy),
		Name:                m.Name,
		ParentRunID:         derefString(m.ParentRunID),
		Managed:             m.Managed,
		Outcome:             m.Outcome,
		Reason:              m.Reason,
		InputJSON:           m.InputJSON,
		Status:              job.Status(m.Status),
		CurrentStep:         m.CurrentStep,
		RewindGeneration:    m.RewindGeneration,
		RewindsSinceRetry:   m.RewindsSinceRetry,
		Steps:               steps,
		ErrorMessage:        m.ErrorMessage,
		CompletionApplied:   m.CompletionApplied,
		CompletionClaimID:   m.CompletionClaimID,
		CompletionClaimedAt: m.CompletionClaimedAt,
		IdempotencyKey:      derefString(m.IdempotencyKey),
		CreatedAt:           m.CreatedAt,
		UpdatedAt:           m.UpdatedAt,
		CompletedAt:         m.CompletedAt,
	}, nil
}

package api

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

type onboardingPipelineAdminFixture struct {
	*fakeRuns
	coverages map[string][]*storage.OnboardingSyncStageCoverage
	jobs      map[string][]*job.Job
}

func (f *onboardingPipelineAdminFixture) PipelineSuccessorIDs(_ context.Context, parents []string) (map[string]string, error) {
	successors := make(map[string]string)
	for _, run := range f.order {
		if slices.Contains(parents, run.ParentRunID) {
			successors[run.ParentRunID] = run.RunID
		}
	}
	return successors, nil
}

func (f *onboardingPipelineAdminFixture) PipelineRecentStepJobs(_ context.Context, runID string, limit int) ([]*job.Job, error) {
	var jobs []*job.Job
	perStep := make(map[string]int)
	for _, j := range f.jobs[runID] {
		if perStep[j.StepName] < limit {
			jobs = append(jobs, j)
			perStep[j.StepName]++
		}
	}
	return jobs, nil
}

func (f *onboardingPipelineAdminFixture) ListOnboardingSyncStageCoverage(_ context.Context, rootID string) ([]*storage.OnboardingSyncStageCoverage, error) {
	return f.coverages[rootID], nil
}

func TestAdminOnboardingPipelineContract(t *testing.T) {
	h := newPipelineAdminHarness(t)
	admin := h.bearerWithClaims(t, "operator", testAdminAudience, "admin")
	checkpoint := time.Date(2026, time.December, 6, 7, 22, 30, 0, time.UTC)
	available := time.Now().UTC().Add(-time.Minute)
	initial := &job.PipelineRun{
		RunID: "initial", UserID: "athlete", Managed: true, Name: storage.OnboardingInitialPipeline,
		Status: job.StatusDone, Outcome: "completed_with_gaps",
		Steps: []job.PipelineStep{{Name: storage.OnboardingSyncStageRecentRaw, JobID: "initial-job", Status: job.StatusDone}},
	}
	backfill := &job.PipelineRun{
		RunID: "backfill", UserID: initial.UserID, Managed: true, Name: storage.OnboardingBackfillPipeline,
		ParentRunID: initial.RunID, Status: job.StatusRunning,
		Steps: []job.PipelineStep{
			{Name: storage.OnboardingSyncStageHistoricalRaw, JobID: "continuation", Status: job.StatusRunning, ChunkSeq: 7},
			{Name: "route_shapes", Status: job.StatusFailed, ErrorMessage: "shape rejected"},
			{Name: "historical_calibration", Status: job.StatusDone},
		},
	}
	for _, run := range []*job.PipelineRun{
		initial,
		backfill,
		{RunID: "legacy", UserID: initial.UserID, Name: "data_sync", Status: job.StatusDone},
		{RunID: "other-backfill", UserID: "another-athlete", Managed: true, Name: storage.OnboardingBackfillPipeline, Status: job.StatusRunning},
	} {
		h.runs.seedRun(run)
	}
	h.svc.runsAdminList = &onboardingPipelineAdminFixture{
		fakeRuns: h.runs,
		coverages: map[string][]*storage.OnboardingSyncStageCoverage{
			initial.RunID: {
				{Stage: storage.OnboardingSyncStageRecentRaw, ObservedTo: strPtr("2026-12-05"), JobID: strPtr("initial-job"), UpdatedAt: checkpoint},
				{
					Stage: storage.OnboardingSyncStageHistoricalRaw, TargetFrom: "2000-01-01", TargetTo: "2026-06-09",
					ScannedFrom: strPtr("2025-10-13"), ScannedTo: strPtr("2026-06-09"),
					ObservedFrom: strPtr("2025-10-15"), ObservedTo: strPtr("2026-06-08"),
					JobID: strPtr("previous-chunk"), UpdatedAt: checkpoint,
				},
			},
		},
		jobs: map[string][]*job.Job{
			backfill.RunID: {
				{ID: "continuation", StepName: storage.OnboardingSyncStageHistoricalRaw, Managed: true, Status: job.StatusQueued, Attempts: 1, ChunkSeq: 7, AvailableAt: &available},
				{ID: "previous-chunk", StepName: storage.OnboardingSyncStageHistoricalRaw, Managed: true, Status: job.StatusDone, ChunkSeq: 6, CompletedAt: &checkpoint},
				{ID: "shape-job", StepName: "route_shapes", Status: job.StatusFailed, ErrorMessage: "shape rejected"},
				{ID: "calibration-job", StepName: "historical_calibration", Type: catalog.JobTypeHistoricalCalibrationRecompute, Status: job.StatusDone, CompletedAt: &checkpoint, ResultJSON: `{"status":"completed","run_id":"cal-run","as_of_day":"2026-12-05"}`},
			},
		},
	}

	t.Run("list relates and filters both pipelines", func(t *testing.T) {
		for _, want := range []*job.PipelineRun{initial, backfill} {
			path := "/api/admin/pipeline-runs?user_id=" + want.UserID + "&pipeline_name=" + want.Name + "&status=" + string(want.Status)
			w := h.do(http.MethodGet, path, "", admin)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s: code %d, body %s", path, w.Code, w.Body)
			}
			resp := decode[pipelineRunsAdminResponse](t, w.Body.String())
			if resp.Total != 1 || len(resp.Runs) != 1 || resp.Runs[0].RunID != want.RunID {
				t.Fatalf("GET %s: %+v", path, resp)
			}
			if got := resp.Runs[0]; got.ParentRunID != want.ParentRunID || got.Outcome != want.Outcome {
				t.Fatalf("run summary = %+v", got)
			}
			if got := resp.Runs[0].SuccessorRunID; want == initial && got != backfill.RunID {
				t.Fatalf("successor = %q, want %q", got, backfill.RunID)
			}
		}
	})

	t.Run("detail projects coverage and retained jobs", func(t *testing.T) {
		w := h.do(http.MethodGet, "/api/admin/pipeline-runs/initial", "", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("initial detail: code %d, body %s", w.Code, w.Body)
		}
		first := decode[runStateResponse](t, w.Body.String())
		if first.SuccessorRunID != backfill.RunID || first.Outcome != initial.Outcome || len(first.Steps) != 1 ||
			first.Steps[0].ObservedTo == nil || *first.Steps[0].ObservedTo != "2026-12-05" {
			t.Fatalf("initial detail = %+v", first)
		}

		w = h.do(http.MethodGet, "/api/admin/pipeline-runs/backfill", "", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("backfill detail: code %d, body %s", w.Code, w.Body)
		}
		history := decode[runStateResponse](t, w.Body.String())
		if history.ParentRunID != initial.RunID || len(history.Steps) != 3 {
			t.Fatalf("backfill detail = %+v", history)
		}
		raw := history.Steps[0]
		if raw.CheckpointAt == nil || !raw.CheckpointAt.Equal(checkpoint) || (raw.ChunkSeq == nil || *raw.ChunkSeq != 7) || raw.Outcome != "waiting_recovery" {
			t.Errorf("historical chunk = %+v", raw)
		}
		if raw.TargetFrom != "2000-01-01" || raw.TargetTo != "2026-06-09" ||
			raw.ScannedFrom == nil || *raw.ScannedFrom != "2025-10-13" || raw.ScannedTo == nil || *raw.ScannedTo != "2026-06-09" ||
			raw.ObservedFrom == nil || *raw.ObservedFrom != "2025-10-15" || raw.ObservedTo == nil || *raw.ObservedTo != "2026-06-08" {
			t.Errorf("historical coverage = %+v", raw)
		}
		if len(raw.Jobs) != 2 || raw.Jobs[0].JobID != "continuation" || raw.Jobs[0].Status != job.StatusQueued ||
			raw.Jobs[1].JobID != "previous-chunk" || (raw.Jobs[1].ChunkSeq == nil || *raw.Jobs[1].ChunkSeq != 6) || raw.Jobs[1].Status != job.StatusDone {
			t.Errorf("historical jobs = %+v", raw.Jobs)
		}
		if shapes := history.Steps[1]; shapes.ErrorMessage != "shape rejected" || len(shapes.Jobs) != 1 || shapes.Jobs[0].ErrorMessage != shapes.ErrorMessage {
			t.Errorf("shape diagnostics = %+v", shapes)
		}
		calibration := history.Steps[2]
		if calibration.CheckpointAt == nil || !calibration.CheckpointAt.Equal(checkpoint) ||
			len(calibration.Jobs) != 1 || calibration.Jobs[0].RecomputeRunID != "cal-run" || calibration.Jobs[0].AnalysisAsOfDay != "2026-12-05" {
			t.Errorf("calibration checkpoint = %+v", calibration)
		}
	})

	t.Run("admin and user routes preserve access boundaries", func(t *testing.T) {
		owner := h.bearerWithClaims(t, initial.UserID, testAudience, "")
		for _, path := range []string{"/api/admin/pipeline-runs", "/api/admin/pipeline-runs/initial", "/api/admin/pipeline-runs/backfill"} {
			w := h.do(http.MethodGet, path, "", owner)
			if w.Code != http.StatusForbidden {
				t.Errorf("owner GET %s: code %d, want %d", path, w.Code, http.StatusForbidden)
			}
		}
		other := h.bearerWithClaims(t, "another-athlete", testAudience, "")
		w := h.do(http.MethodGet, "/api/pipelines/backfill", "", other)
		if w.Code != http.StatusNotFound {
			t.Errorf("non-owner GET: code %d, want %d", w.Code, http.StatusNotFound)
		}
		w = h.do(http.MethodGet, "/api/admin/pipeline-runs/legacy", "", admin)
		if w.Code != http.StatusOK {
			t.Fatalf("legacy detail: code %d, body %s", w.Code, w.Body)
		}
		if legacy := decode[runStateResponse](t, w.Body.String()); legacy.ParentRunID != "" ||
			legacy.SuccessorRunID != "" || legacy.Outcome != "" || legacy.PipelineName != "data_sync" {
			t.Errorf("legacy detail = %+v", legacy)
		}
	})
}

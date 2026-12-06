package catalog

import (
	"testing"

	"github.com/zhaochy1990/stride/internal/pipeline"
)

func TestJobUserInitiable(t *testing.T) {
	m := JobUserInitiable()
	if ui, ok := m[JobTypeWatchSync]; !ok || !ui {
		t.Fatalf("watch_sync should be user-initiable, got ok=%v ui=%v", ok, ui)
	}
	if ui, ok := m[JobTypeHello]; !ok || ui {
		t.Fatalf("hello should be internal-only, got ok=%v ui=%v", ok, ui)
	}
	if _, ok := m["nonexistent"]; ok {
		t.Fatalf("unknown type must be absent from the catalog")
	}
}

func TestPipelineRegistryMatchesUserInitiable(t *testing.T) {
	reg := PipelineRegistry()
	for name := range PipelineUserInitiable() {
		if _, ok := reg.Get(name); !ok {
			t.Fatalf("pipeline %q is cataloged but not in the registry", name)
		}
	}
}

func TestOnboardingPipelineCataloged(t *testing.T) {
	// calibration, compute and the route-shape jobs are internal-only: users
	// start a pipeline, not a step. The deprecated route_thumbnails tombstone
	// must stay internal-only too (devops#829).
	for _, jt := range []string{JobTypeCalibration, JobTypeCompute, JobTypeRouteShapes, JobTypeRouteThumbnails} {
		if ui, ok := JobUserInitiable()[jt]; !ok || ui {
			t.Fatalf("%s should be internal-only, got ok=%v ui=%v", jt, ok, ui)
		}
	}
	// The onboarding pipeline is user-initiable and registered.
	if ui, ok := PipelineUserInitiable()[PipelineOnboarding]; !ok || !ui {
		t.Fatalf("onboarding pipeline should be user-initiable, got ok=%v ui=%v", ok, ui)
	}
	def, ok := PipelineRegistry().Get(PipelineOnboarding)
	if !ok {
		t.Fatalf("onboarding pipeline missing from registry")
	}
	want := []string{JobTypeWatchSync, JobTypeRaceDetection, JobTypeCalibration, JobTypeCompute, JobTypeRouteShapes, JobTypeAbility}
	if len(def.Steps) != len(want) {
		t.Fatalf("onboarding has %d steps, want %d", len(def.Steps), len(want))
	}
	for i, jt := range want {
		if def.Steps[i].JobType != jt {
			t.Fatalf("step %d job type = %q, want %q", i, def.Steps[i].JobType, jt)
		}
	}
	if !def.Steps[1].ContinueOnFailure {
		t.Fatal("onboarding race detection must continue on terminal failure")
	}
	if !def.Steps[4].ContinueOnFailure {
		t.Fatal("onboarding route shapes must continue on terminal failure")
	}
	if !def.Steps[5].ContinueOnFailure {
		t.Fatal("onboarding ability step must continue on terminal failure")
	}
}

// TestDataSyncPipelineCataloged checks the incremental path: sync -> race
// detection -> calibration (devops#921) -> compute -> route shapes.
func TestDataSyncPipelineCataloged(t *testing.T) {
	if ui, ok := PipelineUserInitiable()[PipelineDataSync]; !ok || !ui {
		t.Fatalf("data_sync pipeline should be user-initiable, got ok=%v ui=%v", ok, ui)
	}
	def, ok := PipelineRegistry().Get(PipelineDataSync)
	if !ok {
		t.Fatalf("data_sync pipeline missing from registry")
	}
	want := []string{JobTypeWatchSync, JobTypeRaceDetection, JobTypeCalibration, JobTypeCompute, JobTypeRouteShapes, JobTypeAbility}
	if len(def.Steps) != len(want) {
		t.Fatalf("data_sync has %d steps, want %d", len(def.Steps), len(want))
	}
	for i, jt := range want {
		if def.Steps[i].JobType != jt {
			t.Fatalf("step %d job type = %q, want %q", i, def.Steps[i].JobType, jt)
		}
	}
	if !def.Steps[1].ContinueOnFailure {
		t.Fatal("data_sync race detection must continue on terminal failure")
	}
	if !def.Steps[2].ContinueOnFailure {
		t.Fatal("data_sync calibration must continue on terminal failure (devops#921)")
	}
	if !def.Steps[4].ContinueOnFailure {
		t.Fatal("data_sync route shapes must continue on terminal failure")
	}
}

// TestRetiredThumbnailJobsAreGone guards the devops#829 retirement: the PNG
// backfill job type must not be cataloged (an unknown type is the API's 400,
// which is the retirement working), while the deprecated route_thumbnails
// tombstone stays cataloged one version so in-flight runs dispatch cleanly.
func TestRetiredThumbnailJobsAreGone(t *testing.T) {
	if _, ok := JobUserInitiable()["route_thumbnails_backfill"]; ok {
		t.Fatal("route_thumbnails_backfill must be removed from the catalog (devops#829)")
	}
	for _, p := range Pipelines() {
		for _, s := range p.Def.Steps {
			if s.JobType == JobTypeRouteThumbnails {
				t.Fatalf("pipeline %q still runs the retired route_thumbnails step", p.Def.Name)
			}
		}
	}
}

// TestPipelineStepsAreCatalogedJobs guards the catalog/registry drift the API
// cannot catch (ADR 0012): every pipeline step must name a cataloged job type,
// otherwise the API's 400 check passes yet the step poisons at dispatch.
func TestPipelineStepsAreCatalogedJobs(t *testing.T) {
	jobs := JobUserInitiable() // keyed by every cataloged job type
	for _, p := range Pipelines() {
		for _, s := range p.Def.Steps {
			if _, ok := jobs[s.JobType]; !ok {
				t.Fatalf("pipeline %q step %q references uncataloged job type %q",
					p.Def.Name, s.Name, s.JobType)
			}
		}
	}
}

// TestRaceCalendarPipelineCataloged checks the internal system pipeline:
// key discovery (optional, continue-on-failure) then the calendar fetch. Both
// job types are internal-only, not user-initiable.
func TestRaceCalendarPipelineCataloged(t *testing.T) {
	for _, jt := range []string{JobTypeRaceCalendar, JobTypeFetchWAAPIKey} {
		if ui, ok := JobUserInitiable()[jt]; !ok || ui {
			t.Fatalf("%s should be internal-only, got ok=%v ui=%v", jt, ok, ui)
		}
	}
	if ui, ok := PipelineUserInitiable()[PipelineRaceCalendar]; !ok || ui {
		t.Fatalf("race_calendar_sync pipeline should not be user-initiable, got ok=%v ui=%v", ok, ui)
	}
	def, ok := PipelineRegistry().Get(PipelineRaceCalendar)
	if !ok {
		t.Fatalf("race_calendar_sync pipeline missing from registry")
	}
	want := []pipeline.StepDef{
		{Name: "fetch_key", JobType: JobTypeFetchWAAPIKey, ContinueOnFailure: true},
		{Name: "fetch", JobType: JobTypeRaceCalendar},
	}
	if len(def.Steps) != len(want) {
		t.Fatalf("race_calendar_sync has %d steps, want %d", len(def.Steps), len(want))
	}
	for i, s := range want {
		got := def.Steps[i]
		if got.Name != s.Name || got.JobType != s.JobType || got.ContinueOnFailure != s.ContinueOnFailure ||
			got.InputJSON != "" || got.Continue != nil || got.ContinuationDelay != nil || got.Rewind != nil || got.Background {
			t.Fatalf("step %d = %+v, want %+v", i, got, s)
		}
	}
}

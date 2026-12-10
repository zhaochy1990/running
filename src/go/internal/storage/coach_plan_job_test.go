package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/job"
	"gorm.io/gorm"
)

func TestCoachPlanJobReleaseAtEnqueue(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	gen := "job-pin-" + uuid.NewString()
	makeJob := func(typ string) *job.Job {
		return &job.Job{ID: uuid.NewString(), UserID: "test-" + uuid.NewString(), Type: typ, Status: job.StatusQueued, InputJSON: `{"request_id":"original"}`, IdempotencyKey: "once", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	}
	legacy := makeJob(MasterPlanJobType)
	if err := st.Jobs().Create(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := st.AutoMigrateCoachSkills(ctx); err != nil {
		t.Fatal(err)
	}
	pin := func(id string) (coachPlanJobRelease, error) {
		var row coachPlanJobRelease
		err := st.db.First(&row, "job_id = ?", id).Error
		return row, err
	}
	read, err := st.Jobs().Get(ctx, legacy.ID)
	if err != nil || read.InputJSON != legacy.InputJSON {
		t.Fatalf("old job unreadable: %v", err)
	}
	if _, err := pin(legacy.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("old job was retroactively pinned: %v", err)
	}
	create := st.InternalJobCreator(gen)
	before := makeJob("generate_maintenance")
	if err := create.Create(ctx, before); err != nil {
		t.Fatal(err)
	}
	if row, err := pin(before.ID); err != nil || row.ReleaseID != nil || row.Generation != gen {
		t.Fatalf("expected explicit empty release: %+v %v", row, err)
	}
	id := "qa-" + uuid.NewString()
	p := CoachSkillSeed{CoachSkillPackage: CoachSkillPackage{ID: id, Version: "v1", Title: "问答", Files: map[string]string{"SKILL.md": "正文", "config.yaml": "entry: qa"}}, Entry: "qa", Tools: []string{}}
	if err := st.BootstrapCoachSkills(ctx, []CoachSkillSeed{p}, "admin"); err != nil {
		t.Fatal(err)
	}
	bindings := CoachBindings{"qa": []CoachSkillRef{{SkillID: id, Version: "v1"}}}
	active, err := st.ActivateCoachRelease(ctx, gen, nil, bindings, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	var original *job.Job
	for _, typ := range []string{MasterPlanJobType, "generate_rolling_block", "generate_adjustment", "generate_maintenance"} {
		j := makeJob(typ)
		if err := create.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
		if row, err := pin(j.ID); err != nil || row.ReleaseID == nil || *row.ReleaseID != active.ID {
			t.Fatalf("job %s pin %+v, error %v", typ, row, err)
		}
		if saved, err := st.Jobs().Get(ctx, j.ID); err != nil || saved.InputJSON != j.InputJSON {
			t.Fatalf("changed worker input")
		}
		original = j
	}
	if _, err := st.ActivateCoachRelease(ctx, gen, &active.ID, bindings, nil, "admin"); err != nil {
		t.Fatal(err)
	}
	retry := *original
	retry.ID = uuid.NewString()
	if err := create.Create(ctx, &retry); !errors.Is(err, job.ErrConflict) {
		t.Fatalf("idempotency changed: %v", err)
	}
	if old, err := st.JobByIdempotencyKey(ctx, retry.UserID, retry.IdempotencyKey); err != nil || old.ID != original.ID {
		t.Fatal("idempotency key changed")
	}
	if old, err := pin(original.ID); err != nil || *old.ReleaseID != active.ID {
		t.Fatal("retry repinned job")
	}
	if _, err := pin(retry.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal("replayed job acquired pin")
	}
	for _, input := range []struct {
		creator *internalJobCreator
		typ     string
	}{{create, "generate_weekly_plan"}, {create, "watch_sync"}, {st.InternalJobCreator(""), MasterPlanJobType}} {
		j := makeJob(input.typ)
		if err := input.creator.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
		if _, err := pin(j.ID); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("unexpected pin %s", input.typ)
		}
	}
	j := makeJob(MasterPlanJobType)
	if err := st.InternalJobCreator(strings.Repeat("x", 81)).Create(ctx, j); err == nil {
		t.Fatal("expected audit insertion failure")
	}
	if _, err := st.Jobs().Get(ctx, j.ID); !job.IsNotFound(err) {
		t.Fatalf("job persisted after audit failure: %v", err)
	}
}

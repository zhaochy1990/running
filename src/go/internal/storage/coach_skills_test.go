package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestCoachSkillsImmutablePublishAtomicActivationAndRollback(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	if err := st.AutoMigrateCoachSkills(ctx); err != nil {
		t.Fatal(err)
	}
	id := "skill-" + uuid.NewString()
	gen := "generation-" + uuid.NewString()
	p := CoachSkillPackage{ID: id, Title: "第一版", Description: "原说明", Files: map[string]string{"SKILL.md": "first", "config.yaml": "entry: qa"}}
	refs := func(v string) CoachBindings { return CoachBindings{"qa": []CoachSkillRef{{SkillID: id, Version: v}}} }
	if rev, err := st.SaveCoachSkillDraft(ctx, p, 0, "admin"); err != nil || rev != 1 {
		t.Fatalf("create: %d %v", rev, err)
	}
	if err := st.PublishCoachSkill(ctx, id, "v1", 1, "qa", []string{"read"}, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := st.PublishCoachSkill(ctx, id, "v1", 1, "qa", []string{"read"}, "admin"); !errors.Is(err, ErrCoachVersion) {
		t.Fatalf("overwrote version: %v", err)
	}
	seed := CoachSkillSeed{CoachSkillPackage: p, Entry: "qa", Tools: []string{"read"}}
	seed.Version = "v1"
	p.Title = "第二版"
	p.Files = map[string]string{"SKILL.md": "second", "config.yaml": "entry: qa"}
	if rev, err := st.SaveCoachSkillDraft(ctx, p, 1, "editor"); err != nil || rev != 2 {
		t.Fatalf("save: %d %v", rev, err)
	}
	if _, err := st.SaveCoachSkillDraft(ctx, p, 1, "other"); !errors.Is(err, ErrCoachRevision) {
		t.Fatalf("stale edit: %v", err)
	}
	if err := st.BootstrapCoachSkills(ctx, []CoachSkillSeed{seed}, "bootstrap"); err != nil {
		t.Fatal(err)
	}
	d, err := st.CoachSkillDraft(ctx, id)
	if err != nil || d.Revision != 2 || d.Files["SKILL.md"] != "second" {
		t.Fatalf("overwrote edited draft: %+v %v", d, err)
	}
	if err := st.PublishCoachSkill(ctx, id, "v2", 1, "qa", []string{}, "other"); !errors.Is(err, ErrCoachRevision) {
		t.Fatalf("published stale edit: %v", err)
	}
	if err := st.PublishCoachSkill(ctx, id, "v2", 2, "qa", []string{}, "admin"); err != nil {
		t.Fatal(err)
	}
	if rel, err := st.ActiveCoachRelease(ctx, gen); err != nil || rel != nil {
		t.Fatalf("unexpected activation: %+v %v", rel, err)
	}
	type attempt struct {
		r *CoachSkillRelease
		e error
	}
	results := make(chan attempt, 2)
	for range 2 {
		go func() {
			rel, err := st.ActivateCoachRelease(ctx, gen, nil, refs("v1"), nil, "actor")
			results <- attempt{rel, err}
		}()
	}
	var first *CoachSkillRelease
	var conflicts int
	for range 2 {
		result := <-results
		switch {
		case result.e == nil:
			first = result.r
		case errors.Is(result.e, ErrCoachRevision):
			conflicts++
		default:
			t.Fatal(result.e)
		}
	}
	if first == nil || conflicts != 1 {
		t.Fatalf("expected exactly one winner and one conflict")
	}
	second, err := st.ActivateCoachRelease(ctx, gen, &first.ID, refs("v2"), nil, "editor")
	if err != nil {
		t.Fatal(err)
	}
	if second.Skills[0].Files["SKILL.md"] != "second" {
		t.Fatalf("unexpected version: %+v", second.Skills)
	}
	rollback, err := st.ActivateCoachRelease(ctx, gen, &second.ID, nil, &first.ID, "rollback-admin")
	if err != nil {
		t.Fatal(err)
	}
	rel, err := st.ActiveCoachRelease(ctx, gen)
	if err != nil || rel.ID != rollback.ID || rel.Skills[0].Files["SKILL.md"] != "first" || *rel.RollbackOf != first.ID || rel.ActorID != "rollback-admin" {
		t.Fatalf("rollback: %+v, %v", rel, err)
	}
	if _, err := st.ActivateCoachRelease(ctx, gen+"-other", nil, nil, &first.ID, "other"); !errors.Is(err, ErrCoachNotFound) {
		t.Fatalf("cross-generation rollback: %v", err)
	}
	active, history, err := st.CoachReleases(ctx, gen)
	if err != nil || *active != rollback.ID || len(history) != 3 {
		t.Fatalf("history: %v, %d, %v", active, len(history), err)
	}
	immutable, err := st.CoachRelease(ctx, second.ID)
	if err != nil || immutable.Skills[0].Files["SKILL.md"] != "second" {
		t.Fatal("old turn could not replay its release")
	}
}

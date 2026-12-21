package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/google/uuid"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

func TestRollingInputRangeSerializesDailyWriter(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, _, _ := rollingGuardFixture(t, st)
	for _, migrate := range []func(context.Context) error{st.AutoMigrateWatch, st.AutoMigrateOnboardingSync, st.AutoMigrateScheduledWorkout} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, scope, ok := job.DecodeRollingRequest(unclaimedRollingInput)
	if !ok {
		t.Fatal("invalid scope")
	}
	write := func(date, status string) error {
		return st.ReplaceDailyTrainingLoad(ctx, uid, []DailyTrainingLoad{{Date: date, CoverageStatus: status, AlgorithmVersion: 1}})
	}
	if err := write("2030-01-11", "unknown"); err != nil {
		t.Fatal(err)
	}
	before, err := st.RollingInputs(ctx, uid, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err = write("2030-01-11", "rest_confirmed"); err != nil {
		t.Fatal(err)
	}
	after, err := st.RollingInputs(ctx, uid, scope)
	if err != nil || after == before {
		t.Fatal("missed coverage change", err)
	}
	assertBlocked := func(name string, change func() error) {
		t.Helper()
		tx := st.db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead})
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		digest, err := rollingInputs(tx, uid, scope, true)
		if err != nil || digest != after {
			tx.Rollback()
			t.Fatal("locked and unlocked reads differ", err)
		}
		done := make(chan error, 1)
		go func() { done <- change() }()
		select {
		case err := <-done:
			tx.Rollback()
			t.Fatalf("writer passed lock on %s: %v", name, err)
		case <-time.After(150 * time.Millisecond):
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		next, err := st.RollingInputs(ctx, uid, scope)
		if err != nil || next == after {
			t.Fatal("missed upsert", err)
		}
		after = next
	}

	for _, date := range []string{"2030-01-11", "2030-01-09", "2030-01-12"} {
		assertBlocked(date, func() error { return write(date, "complete") })
	}
	activity := Activity{UserID: uid, LabelID: "run-1", Date: time.Date(2030, 1, 11, 23, 0, 0, 0, time.UTC), SyncedAt: time.Now().UTC()}
	assertBlocked("new activity", func() error { return st.UpsertActivity(ctx, &activity, nil, nil, nil) })
	for _, class := range []string{"easy", "quality"} {
		assertBlocked("classification "+class, func() error {
			return st.ReplaceActivityTrainingLoad(ctx, uid, []ActivityTrainingLoad{{LabelID: activity.LabelID, SessionClass: &class, ActivityDate: "2030-01-12", CoverageStatus: "complete", AlgorithmVersion: 1}})
		})
	}
	push := RecordPushedWorkoutInput{WeekFolder: "2030-01-07", PlannedDate: "2030-01-11", PushDate: "2030-01-13", Kind: "run", Name: "test", SpecJSON: `{"date":"2030-01-13"}`, Provider: "coros", ProviderWorkoutID: "a"}
	var prior int64
	assertBlocked("Friday pushed Sunday", func() error { var err error; prior, err = st.RecordPushedScheduledWorkout(ctx, uid, push); return err })
	push.PriorID = &prior
	push.PushDate = "2030-01-14"
	push.SpecJSON = `{"date":"2030-01-14"}`
	assertBlocked("moved to next calendar", func() error { _, err := st.RecordPushedScheduledWorkout(ctx, uid, push); return err })
	var workout *Workout
	assertBlocked("new workout", func() error {
		var err error
		workout, err = st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: "2030-01-14", Kind: "run", Name: "test", SaveToken: "rolling-test"})
		return err
	})
	assertBlocked("move workout", func() error { return st.UpdateCustomWorkoutDate(ctx, uid, workout.WorkoutID, "2030-01-16") })
	assertBlocked("archive workout", func() error { _, err := st.ArchiveCustomWorkout(ctx, uid, workout.WorkoutID); return err })
}

func TestRollingOmissionRequiresMatchingReceipt(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, rev := rollingGuardFixture(t, st)
	scope := job.RollingScope{Protocol: 1, Kind: "target_only", Origin: "chat", Day: "2030-02-23", MasterRowID: master, MasterRevision: &rev, StartWeek: 9, EndWeek: 9, EarliestDate: "2030-02-25", WeekStarts: []string{"2030-02-25"}, Targets: []string{"2030-02-25"}, Omittable: []string{}}
	raw, err := json.Marshal(map[string]any{"master_plan_id": master, "scope": scope})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{"decision": "completed", "publish_verified": true, "master_plan_id": master, "master_revision": rev, "omitted_weeks": []string{"2030-02-18"}, "weekly_weeks": []map[string]any{{"plan_id": "next", "revision": 1, "week_start": "2030-02-25"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.db.Create(&jobModel{ID: uid, UserID: &uid, Type: job.RollingJobType, Status: "done", Attempts: 1, InputJSON: string(raw), ResultJSON: string(result), CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	for _, revision := range []int64{1, 2} {
		proof, _, err := st.VerifiedRollingGaps(ctx, uid, []WeeklyPlan{{PlanID: "next", MasterPlanID: &master, WeekStart: "2030-02-25", Revision: revision}})
		if err != nil || proof["next"] != (revision == 1) {
			t.Fatalf("revision %d proof %v err %v", revision, proof, err)
		}
	}
}

func TestRollingVerifiedGapsKeepMultipleProofsAndRealCatchUpSeparate(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, rev := rollingGuardFixture(t, st)
	var plans []WeeklyPlan
	for i, monday := range []string{"2030-02-25", "2030-03-11", "2030-04-01"} {
		id := uuid.NewString()
		day, _ := job.ParseRollingDay(monday)
		scope := job.RollingScope{Protocol: 1, Kind: "target_only", Origin: "chat", Day: day.AddDate(0, 0, -2).Format(time.DateOnly), MasterRowID: master, MasterRevision: &rev, StartWeek: 9 + i*2, EndWeek: 9 + i*2, EarliestDate: monday, WeekStarts: []string{monday}, Targets: []string{monday}, Omittable: []string{}}
		omitted := []string{day.AddDate(0, 0, -7).Format(time.DateOnly)}
		if i == 2 {
			scope.StartWeek = 14
			scope.EndWeek = 14
			scope.Kind = "block"
			scope.Day = monday
			scope.EarliestDate = day.AddDate(0, 0, 1).Format(time.DateOnly)
			omitted = nil
		}
		raw, _ := json.Marshal(map[string]any{"master_plan_id": master, "scope": scope})
		result, _ := json.Marshal(map[string]any{"decision": "completed", "publish_verified": true, "master_plan_id": master, "master_revision": rev, "window": map[string]any{"mode": "catch_up", "start_week": scope.StartWeek}, "omitted_weeks": omitted, "weekly_weeks": []map[string]any{{"plan_id": id, "revision": 1, "week_start": monday}}})
		jobID := uuid.NewString()
		if err := st.db.Create(&jobModel{ID: jobID, UserID: &uid, Type: job.RollingJobType, Status: "done", Attempts: 1, InputJSON: string(raw), ResultJSON: string(result), CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
			t.Fatal(err)
		}
		plans = append(plans, WeeklyPlan{PlanID: id, MasterPlanID: &master, Revision: 1, WeekStart: monday})
		if i == 2 {
			_, unbound, err := st.VerifiedRollingGaps(ctx, uid, plans)
			if err != nil || unbound[id] {
				t.Fatalf("unbound receipt should not bridge a deleted row: %v", err)
			}
			proof := catchUpProof(jobID, plans[1])
			plans[2].CatchUpProof = &proof
		}
	}
	for _, rev := range []int64{1, 2} {
		plans[2].Revision = rev
		omitted, catchup, err := st.VerifiedRollingGaps(ctx, uid, plans)
		if err != nil || len(omitted) != 2 || !omitted[plans[0].PlanID] || !omitted[plans[1].PlanID] || catchup[plans[2].PlanID] != (rev == 1) {
			t.Fatalf("rev %d omitted %v catchup %v err %v", rev, omitted, catchup, err)
		}
	}
}

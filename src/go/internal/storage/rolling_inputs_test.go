package storage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

func TestRollingInputRangeSerializesDailyWriter(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, _, _ := rollingGuardFixture(t, st)
	for _, migrate := range []func(context.Context) error{st.AutoMigrateWatch, st.AutoMigrateOnboardingSync} {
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
	var workout *Workout
	assertBlocked("new workout", func() error {
		var err error
		workout, err = st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: "2030-01-14", Kind: "run", Name: "test", SaveToken: "rolling-test"})
		return err
	})
	assertBlocked("move workout", func() error { return st.UpdateCustomWorkoutDate(ctx, uid, workout.WorkoutID, "2030-01-16") })
	assertBlocked("archive workout", func() error { _, err := st.ArchiveCustomWorkout(ctx, uid, workout.WorkoutID); return err })
}

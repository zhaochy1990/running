package storage

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCoachActivitySummariesExcludeStrengthWithJoinedLoad(t *testing.T) {
	st := openWatchTestStore(t)
	ctx := context.Background()
	uid := uuid.NewString()

	seedActivity(t, st, uid, &Activity{
		LabelID: "coach-run-1", SportType: 100, SportName: sptr("Run"), Sport: sptr("run_outdoor"),
		Date: time.Date(2026, 3, 3, 2, 0, 0, 0, time.UTC), DistanceM: f(8000), DurationS: f(2400),
	}, nil, nil, nil)
	seedActivity(t, st, uid, &Activity{
		LabelID: "coach-str-1", SportType: 402, SportName: sptr("Strength"), Sport: sptr("strength"),
		Date: time.Date(2026, 3, 4, 2, 0, 0, 0, time.UTC), DistanceM: f(0), DurationS: f(1800),
	}, nil, nil, nil)
	loadSport := "run"
	if err := st.ReplaceActivityTrainingLoad(ctx, uid, []ActivityTrainingLoad{{
		UserID: uid, LabelID: "coach-run-1", ActivityDate: "2026-03-03", Sport: &loadSport,
		AlgorithmVersion: 2, CoverageStatus: "complete", TrainingDose: fptr(42),
	}}); err != nil {
		t.Fatalf("seed activity_training_load: %v", err)
	}

	filter := CoachActivityPageFilter{
		From:            time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		Before:          time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC),
		ExcludeStrength: true,
	}
	rows, err := st.CoachActivitySummaries(ctx, uid, filter)
	if err != nil {
		t.Fatalf("CoachActivitySummaries exclude strength: %v", err)
	}
	if len(rows) != 1 || rows[0].LabelID != "coach-run-1" {
		t.Fatalf("expected only coach-run-1 with exclude strength, got %d rows", len(rows))
	}

	filter.ExcludeStrength = false
	rows, err = st.CoachActivitySummaries(ctx, uid, filter)
	if err != nil {
		t.Fatalf("CoachActivitySummaries include strength: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected both activities without exclude strength, got %d rows", len(rows))
	}
}

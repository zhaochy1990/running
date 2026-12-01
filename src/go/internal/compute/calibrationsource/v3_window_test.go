package calibrationsource

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/compute/calibration"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

type rollingFakeStore struct {
	acts     []storage.Activity
	ts       map[string][]storage.TimeseriesPoint
	laps     map[string][]storage.Lap
	health   []storage.DailyHealth
	payloads map[string][]byte
	builds   map[string]int
	loads    []string
}

func (s *rollingFakeStore) ActivitiesInWindow(_ context.Context, _, _ string, start, end time.Time) ([]storage.Activity, error) {
	return s.activitiesBetween(start, end), nil
}

func (s *rollingFakeStore) activitiesBetween(start, end time.Time) []storage.Activity {
	var out []storage.Activity
	for _, a := range s.acts {
		if day := timefmt.ShanghaiDay(a.Date); !day.Before(start) && !day.After(end) {
			out = append(out, a)
		}
	}
	slices.SortStableFunc(out, func(a, b storage.Activity) int {
		if c := a.Date.Compare(b.Date); c != 0 {
			return c
		}
		return strings.Compare(a.LabelID, b.LabelID)
	})
	return out
}

func (s *rollingFakeStore) ActivityTimeseries(_ context.Context, _, labelID string) ([]storage.TimeseriesPoint, error) {
	return s.ts[labelID], nil
}

func (s *rollingFakeStore) ActivityLaps(_ context.Context, _, labelID string) ([]storage.Lap, error) {
	return s.laps[labelID], nil
}

func (s *rollingFakeStore) DailyHealthWithRHR(_ context.Context, _ string) ([]storage.DailyHealth, error) {
	return s.health, nil
}

func (s *rollingFakeStore) VisitV3CalibrationEvidence(_ context.Context, _ string, start, end time.Time, _ int, visit storage.V3EvidenceVisitor) error {
	s.loads = append(s.loads, start.Format("2006-01-02")+".."+end.Format("2006-01-02"))
	for _, a := range s.activitiesBetween(start, end) {
		if !visit.Running(a) {
			continue
		}
		if payload, ok := s.payloads[a.LabelID]; ok && visit.Reuse(a, payload) {
			continue
		}
		payload, err := visit.Build(a, s.ts[a.LabelID], s.laps[a.LabelID])
		if err != nil {
			return err
		}
		s.payloads[a.LabelID] = payload
		s.builds[a.LabelID]++
	}
	return nil
}

func rollingHistory(seed uint64, days int, origin time.Time) *rollingFakeStore {
	rng := rand.New(rand.NewPCG(seed, 1103))
	store := &rollingFakeStore{ts: map[string][]storage.TimeseriesPoint{}, laps: map[string][]storage.Lap{}, payloads: map[string][]byte{}, builds: map[string]int{}}
	run, strength := "run", "strength"
	for offset := 0; offset < days; offset++ {
		day := origin.AddDate(0, 0, offset)
		switch roll := rng.Float64(); {
		case roll < 0.28:
			shape := rng.IntN(6)
			pace := 3.0 + rng.Float64()*1.9
			seconds := float64(20*60 + rng.IntN(7000))
			distance := pace * seconds
			a := storage.Activity{LabelID: fmt.Sprintf("lbl-%x", rng.Uint64()), Sport: &run, SportType: 100,
				Date:      day.Add(time.Duration(-8+rng.IntN(15)) * time.Hour),
				DistanceM: f(distance), DurationS: f(seconds), AvgHR: i(150 + rng.IntN(25))}
			if shape != 5 {
				a.MaxHR = i(172 + rng.IntN(20))
			}
			if shape != 4 {
				a.AvgPower = i(200 + rng.IntN(60))
			}
			store.acts = append(store.acts, a)
			if shape == 0 || shape == 3 {
				continue
			}
			baseHR := 135.0 + rng.Float64()*20
			for sec := 0; sec < int(seconds); sec += 15 {
				sample := storage.TimeseriesPoint{Timestamp: i64(int64(sec)), Distance: f(pace * float64(sec)), Speed: f(pace + rng.Float64()*0.1)}
				if shape != 1 {
					hr := int(baseHR + float64(sec)*0.004)
					if sec%600 == 300 {
						hr += 25
					}
					sample.HeartRate = i(hr)
				}
				if a.AvgPower != nil {
					sample.Power = i(*a.AvgPower + rng.IntN(30))
				}
				store.ts[a.LabelID] = append(store.ts[a.LabelID], sample)
			}
			if shape == 3 {
				store.laps[a.LabelID] = []storage.Lap{{LapIndex: 0, DurationS: f(seconds / 2), DistanceM: f(distance / 2), AvgHR: i(int(baseHR + 8))}, {LapIndex: 1, DurationS: f(seconds / 2), DistanceM: f(distance / 2), AvgHR: i(int(baseHR + 12))}}
			}
		case roll < 0.36:
			store.acts = append(store.acts, storage.Activity{LabelID: fmt.Sprintf("lbl-%x", rng.Uint64()), Sport: &strength, Date: day.Add(3 * time.Hour), DistanceM: f(500), DurationS: f(1800)})
		}
		if rng.Float64() < 0.92 {
			date := day.Format("2006-01-02")
			if offset%17 == 0 {
				date = day.Format("20060102")
			}
			store.health = append(store.health, storage.DailyHealth{Date: date, RHR: i(42 + rng.IntN(12))})
		}
	}
	return store
}

func evidenceLabels(rows []V3EvidenceRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.LabelID
	}
	return out
}

func maxBuilds(builds map[string]int) (string, int) {
	var label string
	n := 0
	for l, c := range builds {
		if c > n {
			label, n = l, c
		}
	}
	return label, n
}

func TestV3RollingEvidenceMatchesFullEstimatorEveryDay(t *testing.T) {
	const targetDays, lookback = 300, 180
	origin := time.Date(2025, 1, 6, 0, 0, 0, 0, time.UTC)
	first := origin.AddDate(0, 0, lookback)
	last := first.AddDate(0, 0, targetDays-1)
	store := rollingHistory(20261130, lookback+targetDays+40, origin)
	ctx := context.Background()
	window, err := NewV3RollingEvidence(ctx, store, "u", lookback, last)
	if err != nil {
		t.Fatal(err)
	}
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		rows, err := window.Day(ctx, day)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Day.Before(day.AddDate(0, 0, -lookback)) || r.Day.After(day) {
				t.Fatalf("%s: %s dated %s is outside the day's window", day.Format("2006-01-02"), r.LabelID, r.Day.Format("2006-01-02"))
			}
		}
		history, health, err := Load(ctx, store, "u", "", day, lookback)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]string, len(history))
		for i, a := range history {
			want[i] = a.LabelID
		}
		if !slices.Equal(evidenceLabels(rows), want) {
			t.Fatalf("%s: window order differs from Load\n got %v\nwant %v", day.Format("2006-01-02"), evidenceLabels(rows), want)
		}
		got := calibration.EstimateV3Evidence(EvidenceOf(rows), day, window.Health())
		expected, err := calibration.EstimateOffline(calibration.StrategyV3, history, day, health)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) || !reflect.DeepEqual(calibration.ComputeTrainingZones(got.Snapshot), calibration.ComputeTrainingZones(expected.Snapshot)) {
			t.Fatalf("%s: rolling estimate differs from the full estimator\n got %+v\nwant %+v", day.Format("2006-01-02"), got.Snapshot, expected.Snapshot)
		}
	}
	if !reflect.DeepEqual(window.Health(), mapHealth(store.health)) {
		t.Fatalf("window health differs from Load's")
	}
	if label, n := maxBuilds(store.builds); n > 1 {
		t.Fatalf("%s was built %d times across the run", label, n)
	}
	if len(store.loads) > 1+(targetDays+v3EvidencePrefetchDays)/v3EvidencePrefetchDays {
		t.Fatalf("evidence was loaded in %d ranges: %v", len(store.loads), store.loads)
	}
	if window.Built != len(store.builds) || window.Reused != 0 {
		t.Fatalf("cold run built=%d reused=%d, want built=%d", window.Built, window.Reused, len(store.builds))
	}
}

func TestV3RollingEvidenceResumesOnAnyDayFromPersistedEvidence(t *testing.T) {
	const lookback = 180
	origin := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	store := rollingHistory(7, lookback+120, origin)
	ctx := context.Background()
	last := origin.AddDate(0, 0, lookback+119)
	cold, err := NewV3RollingEvidence(ctx, store, "u", lookback, last)
	if err != nil {
		t.Fatal(err)
	}
	fromCold, err := cold.Day(ctx, last)
	if err != nil {
		t.Fatal(err)
	}
	if len(fromCold) == 0 || cold.Built != len(fromCold) {
		t.Fatalf("cold last-day window = %d rows, built %d", len(fromCold), cold.Built)
	}
	warm, err := NewV3RollingEvidence(ctx, store, "u", lookback, last)
	if err != nil {
		t.Fatal(err)
	}
	fromWarm, err := warm.Day(ctx, last)
	if err != nil {
		t.Fatal(err)
	}
	coldEstimate := calibration.EstimateV3Evidence(EvidenceOf(fromCold), last, cold.Health())
	warmEstimate := calibration.EstimateV3Evidence(EvidenceOf(fromWarm), last, warm.Health())
	if !slices.Equal(evidenceLabels(fromCold), evidenceLabels(fromWarm)) || !reflect.DeepEqual(coldEstimate, warmEstimate) {
		t.Fatalf("a roller resumed on the last day saw a different window:\n%v\n%v", evidenceLabels(fromCold), evidenceLabels(fromWarm))
	}
	if warm.Built != 0 || warm.Reused != len(fromWarm) || len(store.loads) != 2 {
		t.Fatalf("warm resume built=%d reused=%d loads=%v", warm.Built, warm.Reused, store.loads)
	}
	if again, err := cold.Day(ctx, last); err != nil || !slices.Equal(evidenceLabels(again), evidenceLabels(fromCold)) {
		t.Fatalf("re-reading the same day changed the window: %v (%v)", evidenceLabels(again), err)
	}
}

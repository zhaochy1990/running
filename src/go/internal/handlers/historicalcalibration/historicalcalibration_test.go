// historicalcalibration_test.go covers the executor's pure logic without a
// database: window derivation, fingerprint sensitivity, and the default-off
// gate.
package historicalcalibration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestPendingDaysWindow(t *testing.T) {
	run := &storage.HistoricalRecomputeRun{TargetFromDay: "2026-06-28", TargetToDay: "2026-06-30"}
	days, err := pendingDays(run)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-06-28", "2026-06-29", "2026-06-30"}
	if len(days) != 3 || days[0] != want[0] || days[2] != want[2] {
		t.Fatalf("days = %v, want %v", days, want)
	}
	if _, err := pendingDays(&storage.HistoricalRecomputeRun{TargetFromDay: "2026-06-30", TargetToDay: "2026-06-28"}); err == nil {
		t.Fatal("inverted window must be an error")
	}
	if _, err := pendingDays(&storage.HistoricalRecomputeRun{TargetFromDay: "junk", TargetToDay: "2026-06-28"}); err == nil {
		t.Fatal("invalid day must be an error")
	}
	days, err = pendingDays(&storage.HistoricalRecomputeRun{TargetFromDay: "2025-07-01", TargetToDay: "2026-06-30"})
	if err != nil || len(days) != TargetDays || days[0] != "2025-07-01" {
		t.Fatalf("a 365-day target lists %d days from %v, err=%v", len(days), days, err)
	}
}

func TestEvidenceWindowMatchesStorageRetentionReach(t *testing.T) {
	if EvidenceActivityDays != storage.HistoricalRecomputeEvidenceDays {
		t.Fatalf("the executor reads %d activity days but storage only retains %d", EvidenceActivityDays, storage.HistoricalRecomputeEvidenceDays)
	}
}

func TestHistoricalRecomputeFingerprintSensitivity(t *testing.T) {
	base := storage.HistoricalRecomputeFingerprint("2026-06-30", "2025-07-02", "2026-06-30",
		7, storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 2, FallbackVersion: 3},
		storage.OnboardingAnalysisDigest{ActivityCount: 4, HealthDayCount: 9})
	same := storage.HistoricalRecomputeFingerprint("2026-06-30", "2025-07-02", "2026-06-30",
		7, storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 2, FallbackVersion: 3},
		storage.OnboardingAnalysisDigest{ActivityCount: 4, HealthDayCount: 9})
	if base != same {
		t.Fatal("identical inputs must fingerprint identically")
	}
	variants := []struct {
		name string
		fp   string
	}{
		{"as_of", storage.HistoricalRecomputeFingerprint("2026-07-01", "2025-07-02", "2026-06-30", 7,
			storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 2}, storage.OnboardingAnalysisDigest{ActivityCount: 4})},
		{"binding", storage.HistoricalRecomputeFingerprint("2026-06-30", "2025-07-02", "2026-06-30", 8,
			storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 2}, storage.OnboardingAnalysisDigest{ActivityCount: 4})},
		{"policy", storage.HistoricalRecomputeFingerprint("2026-06-30", "2025-07-02", "2026-06-30", 7,
			storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 3}, storage.OnboardingAnalysisDigest{ActivityCount: 4})},
		{"data", storage.HistoricalRecomputeFingerprint("2026-06-30", "2025-07-02", "2026-06-30", 7,
			storage.RunningCalibrationPolicy{ActiveVersion: 3, Revision: 2}, storage.OnboardingAnalysisDigest{ActivityCount: 5})},
	}
	for _, v := range variants {
		if v.fp == base {
			t.Fatalf("fingerprint insensitive to %s change", v.name)
		}
	}
}

func TestBundleFingerprintFreezesLedger(t *testing.T) {
	days := []storage.HistoricalRecomputeDay{
		{Day: "2026-06-30", Status: storage.HistoricalRecomputeDayReady, Fingerprint: "aa"},
		{Day: "2026-06-29", Status: storage.HistoricalRecomputeDayUnavailable},
	}
	a := storage.HistoricalRecomputeBundleFingerprint(days)
	// Order-insensitive…
	shuffled := []storage.HistoricalRecomputeDay{days[1], days[0]}
	if storage.HistoricalRecomputeBundleFingerprint(shuffled) != a {
		t.Fatal("bundle fingerprint must not depend on row order")
	}
	// …but outcome-sensitive.
	days[0].Status = storage.HistoricalRecomputeDayPartial
	if storage.HistoricalRecomputeBundleFingerprint(days) == a {
		t.Fatal("bundle fingerprint must change when a day outcome changes")
	}
}

// The default-off gate: a stray job on a disabled worker fails PERMANENTLY —
// the capability must not silently execute (AC1/rollout).
func TestDisabledWorkerRefusesJob(t *testing.T) {
	h := New(Config{Enabled: false})
	_, err := h(context.Background(), &job.Job{UserID: uuid.NewString(), InputJSON: `{}`}, nil)
	perm, ok := job.AsPermanent(err)
	if !ok || perm.Code != "historical_recompute_disabled" {
		t.Fatalf("err = %v, want permanent historical_recompute_disabled", err)
	}
}

func TestResultJSONCarriesAuditFields(t *testing.T) {
	cp, fp, reason := "2026-06-30", "bundle", "input_revision_changed"
	e := &executor{job: &job.Job{CreatedAt: parseUTC(t, "2026-11-30T01:00:00Z")}, started: parseUTC(t, "2026-11-30T01:00:07Z"), daysProcessed: 12}
	run := &storage.HistoricalRecomputeRun{
		RunID: "r", UserID: "u", AnalysisAsOfDay: "2026-06-30",
		TargetFromDay: "2025-07-02", TargetToDay: "2026-06-30",
		BindingRevision: 3, PolicyVersion: 3, PolicyRevision: 5,
		InputFingerprint: "fp", State: storage.HistoricalRecomputeStateCompletedWithGaps,
		ChunkSeq: 7, DaysTotal: 365, DaysReady: 300, DaysUnavailable: 65,
	}
	run.CheckpointDay, run.BundleFingerprint, run.SupersedeReason = &cp, &fp, &reason
	raw := e.resultJSON(run, run.State)
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"run_id", "as_of_day", "target_from", "target_to",
		"binding_revision", "policy_version", "policy_revision", "input_fingerprint",
		"bundle_fingerprint", "checkpoint_day", "counts", "days_processed", "stats"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("result JSON missing %s: %s", k, raw)
		}
	}
	if out["days_processed"] != 12.0 {
		t.Fatalf("days_processed = %v, want 12", out["days_processed"])
	}
	stats := out["stats"].(map[string]any)
	for _, k := range []string{"queue_wait_ms", "evidence_prep_ms", "day_compute_ms", "batch_write_ms", "final_freeze_ms",
		"batches", "curve_reads", "unique_curves", "evidence_reused", "evidence_built"} {
		if _, ok := stats[k]; !ok {
			t.Fatalf("stats missing %s: %s", k, raw)
		}
	}
	if stats["queue_wait_ms"] != 7000.0 {
		t.Fatalf("queue_wait_ms = %v, want 7000", stats["queue_wait_ms"])
	}
}

func TestProgressBounded(t *testing.T) {
	if progress(0, 365) != 0 || progress(365, 365) != 100 || progress(400, 365) != 100 || progress(1, 0) != 100 {
		t.Fatal("progress bounds broken")
	}
}

func parseUTC(t *testing.T, s string) time.Time {
	t.Helper()
	out, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

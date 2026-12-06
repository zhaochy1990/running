package onboardingsync

// onboarding_coach_fixture_test.go is the Go-owned bridge of devops#1013
// (Coach 理解同步覆盖): it seeds one realistic session through the REAL
// storage methods in an isolated MySQL and exports the REAL View projection,
// so the TS MySqlDataProvider.getSyncCoverage test can read the very rows Go
// wrote and assert the coach-side derivation agrees with the API view
// (近期可问、长期结论明确受限的跨语言集成验证 seam).
//
// It only runs when STRIDE_1013_FIXTURE_OUTPUT is set (the CI/dev flow
// attaches the database selectively; plain `go test ./...` stays green).

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestOnboardingCoachSharedFixture(t *testing.T) {
	out := os.Getenv("STRIDE_1013_FIXTURE_OUTPUT")
	if out == "" {
		t.Skip("explicit shared fixture output required")
	}
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	uid := sess.UserID
	initial := h.run(t, sess.InitialRunID)
	h.dispatch(t, initial.Steps[0].JobID, uid)

	recentRaw, err := h.store.GetOnboardingSyncStageCoverage(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	if err != nil || recentRaw == nil {
		t.Fatalf("recent_raw coverage: %+v %v", recentRaw, err)
	}
	recentRaw.Status = storage.OnboardingSyncCoverageCompleted
	recentRaw.ScannedFrom, recentRaw.ScannedTo = &recentRaw.TargetFrom, &recentRaw.TargetTo
	targetFrom, err := time.Parse(time.DateOnly, recentRaw.TargetFrom)
	if err != nil {
		t.Fatal(err)
	}
	observedFrom := targetFrom.AddDate(0, 0, 1).Format(time.DateOnly)
	recentRaw.ObservedFrom, recentRaw.ObservedTo = &observedFrom, &recentRaw.TargetTo
	gapData, err := json.Marshal([]StageGap{{
		From: recentRaw.TargetFrom, To: recentRaw.TargetFrom, Kind: provider.RangeGapEmpty,
		Channel: storage.OnboardingSyncItemKindActivities, Reason: "no activities at provider in range",
	}})
	if err != nil {
		t.Fatal(err)
	}
	gaps := string(gapData)
	recentRaw.GapsJSON = &gaps
	if err := h.store.UpdateOnboardingSyncStageCoverage(ctx, recentRaw); err != nil {
		t.Fatalf("update recent_raw: %v", err)
	}

	domains := `{"calibration":{"status":"ready"},"load":{"status":"unavailable","reason":"missing historical calibration"}}`
	asOfDay := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	if err := h.store.PrepareOnboardingPipelineStage(ctx, sess.SessionID, storage.OnboardingSyncStageRecentAnalysis, nil, recentRaw.TargetFrom, recentRaw.TargetTo); err != nil {
		t.Fatalf("ensure recent_analysis: %v", err)
	}
	analysisCov, err := h.store.GetOnboardingSyncStageCoverage(ctx, sess.SessionID, storage.OnboardingSyncStageRecentAnalysis)
	if err != nil || analysisCov == nil {
		t.Fatalf("recent_analysis coverage: %+v %v", analysisCov, err)
	}
	analysisCov.Status = storage.OnboardingSyncCoverageCompletedWithGaps
	if err := h.store.UpdateOnboardingSyncStageCoverage(ctx, analysisCov); err != nil {
		t.Fatalf("update recent_analysis: %v", err)
	}
	if err := h.store.UpsertOnboardingRecentAnalysis(ctx, &storage.OnboardingRecentAnalysis{
		SessionID: sess.SessionID, UserID: uid,
		AsOfDay: asOfDay, AnchorDay: sess.AnchorDay,
		InputFingerprint: "fixture-fingerprint", PolicyVersion: 1, PolicyRevision: 1,
		Status:       storage.OnboardingAnalysisStatusPartial,
		DomainsJSON:  &domains,
		CoverageFrom: &recentRaw.TargetFrom, CoverageTo: &recentRaw.TargetTo,
		Stale:      true,
		ComputedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("upsert analysis: %v", err)
	}

	for _, stage := range []string{storage.OnboardingSyncStageExtendedRaw, storage.OnboardingSyncStageHistoricalRaw} {
		if err := h.store.PrepareOnboardingPipelineStage(ctx, sess.SessionID, stage, nil, "2000-01-01", "2026-08-11"); err != nil {
			t.Fatalf("ensure %s: %v", stage, err)
		}
		cov, err := h.store.GetOnboardingSyncStageCoverage(ctx, sess.SessionID, stage)
		if err != nil || cov == nil {
			t.Fatalf("%s coverage: %+v %v", stage, cov, err)
		}
		cov.Status = storage.OnboardingSyncCoverageRunning
		obsFrom, obsTo := "2026-06-01", "2026-08-11"
		cov.ObservedFrom, cov.ObservedTo = &obsFrom, &obsTo
		if err := h.store.UpdateOnboardingSyncStageCoverage(ctx, cov); err != nil {
			t.Fatalf("update %s: %v", stage, err)
		}
	}

	// The projection the coach must reproduce — derived by the real View.
	view, err := h.service.View(ctx, uid)
	if err != nil {
		t.Fatalf("view: %v", err)
	}
	stageReadiness := map[string]string{}
	var recentGaps []StageGap
	for _, sv := range view.Stages {
		stageReadiness[sv.Stage] = string(sv.Readiness)
		if sv.Stage == storage.OnboardingSyncStageRecentRaw {
			recentGaps = sv.Gaps
		}
	}
	fixture := map[string]any{
		"user_id":             uid,
		"session_id":          view.SessionID,
		"recent_data":         string(view.Readiness.RecentData),
		"recent_gaps":         recentGaps,
		"recent_analysis":     string(view.Readiness.RecentAnalysis),
		"extended_data":       string(view.Readiness.ExtendedData),
		"historical_data":     string(view.Readiness.HistoricalData),
		"historical_analysis": string(view.Readiness.HistoricalAnalysis),
		"as_of_day":           "",
		"stage_readiness":     stageReadiness,
	}
	if view.RecentAnalysis != nil {
		fixture["as_of_day"] = view.RecentAnalysis.AsOfDay
		fixture["analysis_stale"] = view.RecentAnalysis.Stale
		fixture["analysis_status"] = view.RecentAnalysis.Status
	}
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(out, raw, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	t.Logf("shared fixture written to %s (session %s)", out, view.SessionID)
}

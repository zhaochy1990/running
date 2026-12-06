package onboardingsync

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

func TestOnboardingAnalysisRefreshCadenceMySQL(t *testing.T) {
	managed := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	legacy := newHarness(t)
	old := completeThroughAnalysis(t, legacy, uuid.NewString(), storage.OnboardingAnalysisStatusReady)
	legacy.svc.store = cadenceLegacyStore{Store: legacy.store, sessionID: old.SessionID}
	current := managed.claim(t)
	initial := managed.run(t, current.InitialRunID)
	managed.dispatch(t, initial.Steps[0].JobID, current.UserID)
	backfill := managed.child(t, initial.RunID)
	managed.dispatch(t, backfill.Steps[0].JobID, current.UserID)

	base := time.Now().UTC().Truncate(analysisRefreshWindow)
	activityTime := timefmt.ShanghaiToday().AddDate(0, 0, -2).Add(12 * time.Hour).UTC()
	legacyDispatch := hasAnalysisDispatch(t, legacy.store, old.SessionID)
	legacyInitialID := *legacyDispatch.JobID
	latestLegacyID := legacyInitialID
	var legacyAttempts, managedAttempts int

	cadence := 30 * time.Second
	revisions := 10
	for i := range revisions {
		at := base.Add(time.Duration(i) * cadence)
		for _, pair := range []struct {
			store *storage.Store
			sess  *storage.OnboardingSyncSession
		}{{legacy.store, old}, {managed.store, current}} {
			if err := pair.store.UpsertActivity(ctx, &storage.Activity{
				UserID: pair.sess.UserID, LabelID: fmt.Sprintf("backfill-revision-%02d", i),
				SportType: 1, Date: activityTime, SyncedAt: at, Provider: pair.sess.Provider,
			}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		legacy.svc.sweepAnalysisRefresh(ctx)
		dispatch := hasAnalysisDispatch(t, legacy.store, old.SessionID)
		if dispatch == nil || dispatch.JobID == nil || *dispatch.JobID == latestLegacyID {
			t.Fatalf("legacy sweep did not reserve a new Job at evidence revision %d: %+v", i, dispatch)
		}
		latestLegacyID = *dispatch.JobID
		legacyAttempts++
		if err := publishOnboardingAnalysisFixture(ctx, legacy.store, old); err != nil {
			t.Fatal(err)
		}
		completeStage(t, legacy, old.SessionID, storage.OnboardingSyncStageRecentAnalysis)
		if claimManagedCadenceRefresh(t, managed, current, backfill.RunID, at, false) {
			managedAttempts++
		}
	}
	if h := hasAnalysisDispatch(t, legacy.store, old.SessionID); h == nil || h.JobID == nil || *h.JobID == legacyInitialID {
		t.Fatalf("legacy refresh never replaced its initial analysis: %+v", h)
	}
	row, err := managed.store.GetOnboardingRecentAnalysis(ctx, current.SessionID)
	if err != nil || row == nil || !row.Stale {
		t.Fatalf("coalesced revisions should remain stale until the final flush: %+v, %v", row, err)
	}
	finalAt := base.Add(time.Duration(revisions-1)*cadence + 15*time.Second)
	if !claimManagedCadenceRefresh(t, managed, current, backfill.RunID, finalAt, true) {
		t.Fatal("the final milestone should publish the coalesced input revision")
	}
	managedAttempts++
	row, err = managed.store.GetOnboardingRecentAnalysis(ctx, current.SessionID)
	io := &harness{store: managed.store}
	if err != nil || row == nil || row.Stale || row.InputFingerprint != currentFingerprint(t, io, current) {
		t.Fatalf("final analysis did not publish latest fingerprint: %+v, %v", row, err)
	}

	_, storedLegacy, err := legacy.store.ListAllJobs(ctx, job.PipelineListOptions{
		UserID: old.UserID, PipelineName: catalog.JobTypeOnboardingRecentAnalysis,
	})
	if err != nil || storedLegacy != int64(legacyAttempts+1) {
		t.Fatalf("legacy durable jobs = %d, %v, want %d including initial", storedLegacy, err, legacyAttempts+1)
	}
	managedJobs, err := managed.store.PipelineJobs(ctx, backfill.RunID, 30)
	if err != nil {
		t.Fatal(err)
	}
	var storedManaged int
	for _, j := range managedJobs {
		if j.Type == catalog.JobTypeOnboardingRecentAnalysis {
			storedManaged++
		}
	}
	if storedManaged != managedAttempts+1 {
		t.Fatalf("managed durable analysis jobs = %d, want %d including initial", storedManaged, managedAttempts+1)
	}
	if legacyAttempts != 10 || managedAttempts != 2 {
		t.Fatalf("refresh attempts after initial publication = legacy %d, managed %d, want 10 and 2", legacyAttempts, managedAttempts)
	}

	t.Logf("%d identical in-window evidence changes every %s, final flush after %s: durable recent-analysis refresh Jobs legacy=%d managed=%d (initial Jobs excluded, wall time simulated)",
		revisions, cadence, finalAt.Sub(base), legacyAttempts, managedAttempts)
}

func claimManagedCadenceRefresh(t *testing.T, h *onboardingPipelineHarness, sess *storage.OnboardingSyncSession, runID string, at time.Time, milestone bool) bool {
	t.Helper()
	ctx := t.Context()
	published, err := h.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || published == nil {
		t.Fatalf("published analysis = %+v, %v", published, err)
	}
	if published.InputFingerprint == currentFingerprint(t, &harness{store: h.store}, sess) {
		return false
	}
	input, err := json.Marshal(stageInput{SessionID: sess.SessionID, Stage: storage.OnboardingSyncStageRecentAnalysis})
	if err != nil {
		t.Fatal(err)
	}
	candidate := &job.Job{
		ID: uuid.NewString(), UserID: sess.UserID, PipelineRunID: runID,
		StepName: "recent_analysis_coalesced", Type: catalog.JobTypeOnboardingRecentAnalysis,
		IdempotencyKey: fmt.Sprintf("cadence-%s-%d-%t", runID, at.Unix(), milestone),
		Managed:        true, Background: true, Status: job.StatusQueued, InputJSON: string(input),
		CreatedAt: at, UpdatedAt: at,
	}
	reserved, err := h.store.ClaimOnboardingAnalysisRefresh(ctx, sess.SessionID, candidate, published.InputFingerprint, milestone, analysisRefreshWindow)
	if err != nil {
		t.Fatal(err)
	}
	if reserved == nil {
		return false
	}
	h.dispatch(t, reserved.ID, sess.UserID)
	return true
}

type cadenceLegacyStore struct {
	Store
	sessionID string
}

func (s cadenceLegacyStore) ListOnboardingSyncSessionsInStates(ctx context.Context, states []string, _ int) ([]*storage.OnboardingSyncSession, error) {
	sess, err := s.GetOnboardingSyncSessionByID(ctx, s.sessionID)
	if err != nil || sess == nil || !slices.Contains(states, sess.State) {
		return nil, err
	}
	return []*storage.OnboardingSyncSession{sess}, nil
}

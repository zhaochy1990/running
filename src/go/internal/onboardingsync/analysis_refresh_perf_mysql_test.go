package onboardingsync

import (
	"encoding/json"
	"fmt"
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
	current := managed.claim(t)
	initial := managed.run(t, current.InitialRunID)
	managed.dispatch(t, initial.Steps[0].JobID, current.UserID)
	backfill := managed.child(t, initial.RunID)
	managed.dispatch(t, backfill.Steps[0].JobID, current.UserID)

	base := time.Now().UTC().Truncate(analysisRefreshWindow)
	activityTime := timefmt.ShanghaiToday().AddDate(0, 0, -2).Add(12 * time.Hour).UTC()
	var managedAttempts int
	cadence := 30 * time.Second
	revisions := 10
	for i := range revisions {
		at := base.Add(time.Duration(i) * cadence)
		if err := managed.store.UpsertActivity(ctx, &storage.Activity{
			UserID: current.UserID, LabelID: fmt.Sprintf("backfill-revision-%02d", i),
			SportType: 1, Date: activityTime, SyncedAt: at, Provider: current.Provider,
		}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if claimManagedCadenceRefresh(t, managed, current, backfill.RunID, at, false) {
			managedAttempts++
		}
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
	if err != nil || row == nil || row.Stale || row.InputFingerprint != currentFingerprint(t, managed.store, current) {
		t.Fatalf("final analysis did not publish latest inputs: %+v, %v", row, err)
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
	if managedAttempts != 2 {
		t.Fatalf("refresh attempts after initial publication = %d, want 2", managedAttempts)
	}

	t.Logf("%d in-window evidence changes every %s, final flush after %s: %d durable refresh jobs",
		revisions, cadence, finalAt.Sub(base), managedAttempts)
}

func claimManagedCadenceRefresh(t *testing.T, h *onboardingPipelineHarness, sess *storage.OnboardingSyncSession, runID string, at time.Time, milestone bool) bool {
	t.Helper()
	ctx := t.Context()
	published, err := h.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || published == nil {
		t.Fatalf("published analysis = %+v, %v", published, err)
	}
	if published.InputFingerprint == currentFingerprint(t, h.store, sess) {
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

func currentFingerprint(t *testing.T, store *storage.Store, sess *storage.OnboardingSyncSession) string {
	t.Helper()
	today := timefmt.ShanghaiToday()
	to := today.Format(time.DateOnly)
	from := today.AddDate(0, 0, -AnalysisDigestLookbackDays).Format(time.DateOnly)
	policy, err := store.CalibrationPolicy(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	digest, err := store.OnboardingAnalysisDigest(t.Context(), sess.UserID, from, to)
	if err != nil {
		t.Fatal(err)
	}
	return storage.AnalysisFingerprint(sess.AnchorDay, to, sess.BindingRevision, policy, digest)
}

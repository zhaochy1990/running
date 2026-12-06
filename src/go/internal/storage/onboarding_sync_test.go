package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
)

func openOnboardingSyncStore(t *testing.T) *Store {
	t.Helper()
	st := openTestStore(t) // skips without STRIDE_WORKER_TEST_MYSQL_DSN
	ctx := context.Background()
	if err := st.AutoMigrateWatch(ctx); err != nil {
		t.Fatalf("automigrate watch: %v", err)
	}
	if err := st.AutoMigrateOnboardingSync(ctx); err != nil {
		t.Fatalf("automigrate onboarding sync: %v", err)
	}
	return st
}

func onboardingRunFixture(uid, provider string) func(string, int64) (*job.PipelineRun, *job.Job, error) {
	return func(key string, revision int64) (*job.PipelineRun, *job.Job, error) {
		runID := uuid.NewString()
		input, err := json.Marshal(OnboardingPipelineInput{
			SessionID: runID, Provider: provider, BindingRevision: revision,
			AnchorDay: "2026-11-16", AnchorAtUTC: time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC),
		})
		if err != nil {
			return nil, nil, err
		}
		now := time.Now().UTC()
		first := &job.Job{
			ID: uuid.NewString(), PipelineRunID: runID, UserID: uid, Type: "onboarding_recent_sync",
			StepName: OnboardingSyncStageRecentRaw, Managed: true, Status: job.StatusQueued,
			CreatedAt: now, UpdatedAt: now,
		}
		run := &job.PipelineRun{
			RunID: runID, UserID: uid, Name: OnboardingInitialPipeline, Managed: true, InputJSON: string(input),
			IdempotencyKey: key, Status: job.StatusRunning, CreatedAt: now, UpdatedAt: now,
			Steps: []job.PipelineStep{{Name: first.StepName, JobID: first.ID, JobType: first.Type, Status: job.StatusQueued}},
		}
		return run, first, nil
	}
}

func seedOnboardingCoverage(t *testing.T, st *Store, uid string) *OnboardingSyncSession {
	t.Helper()
	ctx := t.Context()
	if _, err := st.EnsureWatchBinding(ctx, uid, "coros"); err != nil {
		t.Fatal(err)
	}
	run, firstID, err := st.ClaimOnboardingPipeline(ctx, uid, "coros", onboardingRunFixture(uid, "coros"))
	if err != nil || run == nil || firstID == "" {
		t.Fatalf("claim pipeline = %+v, %q, %v", run, firstID, err)
	}
	items := []OnboardingSyncWorkItemSpec{
		{Kind: OnboardingSyncItemKindActivities, RangeFrom: "2026-08-18", RangeTo: "2026-11-16"},
		{Kind: OnboardingSyncItemKindHealth, RangeFrom: "2026-10-19", RangeTo: "2026-11-16"},
	}
	if err := st.PrepareOnboardingPipelineStage(ctx, run.InitialRunID, OnboardingSyncStageRecentRaw, items, "", ""); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestOnboardingSyncClaim_CreatesRunWithJobForPreexistingCredential(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := t.Context()
	uid := uuid.NewString()
	providerID := "existing-account"
	if err := st.db.WithContext(ctx).Create(&ProviderCredential{UserID: uid, Provider: "coros", ProviderUserID: &providerID, UpdatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}

	run, firstID, err := st.ClaimOnboardingPipeline(ctx, uid, "coros", onboardingRunFixture(uid, "coros"))
	if err != nil || run == nil || !run.ShellReady || run.InitialRunID != run.SessionID || firstID == "" || run.BindingRevision != 1 {
		t.Fatalf("claim pipeline = %+v, %q, %v", run, firstID, err)
	}
	first, err := st.Jobs().Get(ctx, firstID)
	if err != nil || first == nil || first.PipelineRunID != run.InitialRunID || !first.Managed || first.Status != job.StatusQueued {
		t.Fatalf("first job = %+v, %v", first, err)
	}
	binding, err := st.GetWatchBinding(ctx, uid)
	if err != nil || binding == nil || binding.ProviderAccountID == nil || *binding.ProviderAccountID != providerID {
		t.Fatalf("binding = %+v, %v", binding, err)
	}
	again, nextID, err := st.ClaimOnboardingPipeline(ctx, uid, "coros", onboardingRunFixture(uid, "coros"))
	if err != nil || again == nil || again.InitialRunID != run.InitialRunID || nextID != "" {
		t.Fatalf("repeat claim pipeline = %+v, %q, %v", again, nextID, err)
	}
}

func TestOnboardingSyncClaim_ConcurrentClaimsSameRun(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := t.Context()
	uid := uuid.NewString()
	if _, err := st.EnsureWatchBinding(ctx, uid, "coros"); err != nil {
		t.Fatal(err)
	}

	const n = 8
	type claim struct{ runID, firstJobID string }
	claims := make(chan claim, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, firstID, err := st.ClaimOnboardingPipeline(ctx, uid, "coros", onboardingRunFixture(uid, "coros"))
			if err != nil || run == nil {
				t.Errorf("concurrent claim: %+v, %v", run, err)
				return
			}
			claims <- claim{run.InitialRunID, firstID}
		}()
	}
	wg.Wait()
	close(claims)
	first, jobs, results := "", 0, 0
	for claim := range claims {
		results++
		if first == "" {
			first = claim.runID
		}
		if claim.runID != first {
			t.Errorf("concurrent claim run = %s, want %s", claim.runID, first)
		}
		if claim.firstJobID != "" {
			jobs++
		}
	}
	if results != n || jobs != 1 {
		t.Errorf("claims=%d first jobs=%d, want %d claims and one job", results, jobs, n)
	}
}

func TestOnboardingSyncClaim_RebindIsolatesOldRun(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := t.Context()
	uid := uuid.NewString()
	if err := st.SaveCredential(ctx, &ProviderCredential{UserID: uid, Provider: "coros", UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	old, firstID, err := st.ClaimOnboardingPipeline(ctx, uid, "coros", onboardingRunFixture(uid, "coros"))
	if err != nil || old == nil || firstID == "" {
		t.Fatalf("claim old run = %+v, %q, %v", old, firstID, err)
	}
	if err := st.DeleteCredential(ctx, uid, "coros"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCredential(ctx, &ProviderCredential{UserID: uid, Provider: "garmin", UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	next, nextID, err := st.ClaimOnboardingPipeline(ctx, uid, "garmin", onboardingRunFixture(uid, "garmin"))
	if err != nil || next == nil || nextID == "" || next.BindingRevision <= old.BindingRevision {
		t.Fatalf("replacement run = %+v, %q, %v", next, nextID, err)
	}
	got, err := st.GetOnboardingSyncSession(ctx, uid)
	if err != nil || got == nil || got.InitialRunID != next.InitialRunID {
		t.Fatalf("current run = %+v, %v", got, err)
	}
	stale, err := st.GetOnboardingSyncSessionByID(ctx, old.InitialRunID)
	if err != nil || stale == nil || stale.State != OnboardingSyncStateSuperseded || !stale.Terminal() {
		t.Fatalf("old run = %+v, %v", stale, err)
	}
}

func TestOnboardingSyncClaim_RejectsProviderMismatch(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := t.Context()
	uid := uuid.NewString()
	if _, err := st.EnsureWatchBinding(ctx, uid, "coros"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ClaimOnboardingPipeline(ctx, uid, "garmin", onboardingRunFixture(uid, "garmin")); !errors.Is(err, ErrOnboardingSyncStaleBinding) {
		t.Fatalf("mismatched provider error = %v, want ErrOnboardingSyncStaleBinding", err)
	}
}

func TestOnboardingSyncWorkItemTransitions(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	run := seedOnboardingCoverage(t, st, uid)
	items, _ := st.ListOnboardingSyncWorkItems(ctx, run.InitialRunID, "")
	cred := "complete-fetch:abc123"
	if err := st.MarkOnboardingSyncWorkItem(ctx, items[0].ID, OnboardingSyncItemDone, cred, nil); err != nil {
		t.Fatalf("mark done: %v", err)
	}
	// A done item never re-transitions (the credential is the reuse proof).
	if err := st.MarkOnboardingSyncWorkItem(ctx, items[0].ID, OnboardingSyncItemFailed, "", strptrTest("boom")); err != nil {
		t.Fatalf("re-mark done should be a no-op error-free: %v", err)
	}
	rows, _ := st.ListOnboardingSyncWorkItems(ctx, run.InitialRunID, "")
	if rows[0].Status != OnboardingSyncItemDone || rows[0].FetchCredential == nil || *rows[0].FetchCredential != cred {
		t.Errorf("item = %+v, want done with credential", rows[0])
	}

	// failed → retry reset arms it again; gap items are never reset.
	msg := "429"
	_ = st.MarkOnboardingSyncWorkItem(ctx, items[1].ID, OnboardingSyncItemFailed, "", &msg)
	n, err := st.ResetFailedOnboardingSyncWorkItems(ctx, run.InitialRunID, OnboardingSyncStageRecentRaw)
	if err != nil || n != 1 {
		t.Fatalf("reset failed items n=%d err=%v, want 1", n, err)
	}
	rows, _ = st.ListOnboardingSyncWorkItems(ctx, run.InitialRunID, "")
	if rows[1].Status != OnboardingSyncItemPending {
		t.Errorf("failed item after reset = %s, want pending", rows[1].Status)
	}
	// A gap item keeps its derived credential (devops#1010): the executor
	// derives a storage-backed observed window even for gap outcomes, and the
	// stage aggregation reads that window back out of the persisted row.
	gapCred := "coros:v1:range:health:2026-10-19..2026-11-16:obs=2026-10-26..2026-11-16:n=22"
	_ = st.MarkOnboardingSyncWorkItem(ctx, items[1].ID, OnboardingSyncItemGap, gapCred, strptrTest("vendor lacks hr"))
	if _, err := st.ResetFailedOnboardingSyncWorkItems(ctx, run.InitialRunID, OnboardingSyncStageRecentRaw); err != nil {
		t.Fatalf("reset again: %v", err)
	}
	rows, _ = st.ListOnboardingSyncWorkItems(ctx, run.InitialRunID, "")
	if rows[1].Status != OnboardingSyncItemGap {
		t.Errorf("gap item after reset = %s, want gap (permanent)", rows[1].Status)
	}
	if rows[1].FetchCredential == nil || *rows[1].FetchCredential != gapCred {
		t.Errorf("gap item credential = %v, want the derived credential persisted", rows[1].FetchCredential)
	}
}

func TestOnboardingSyncLargeGapDetailsKeepLegacyColumnsCompatible(t *testing.T) {
	st := openOnboardingSyncStore(t)
	ctx := context.Background()
	sessionID := seedOnboardingCoverage(t, st, uuid.NewString()).InitialRunID
	items, err := st.ListOnboardingSyncWorkItems(ctx, sessionID, OnboardingSyncStageRecentRaw)
	if err != nil || len(items) == 0 {
		t.Fatalf("work items: %v, %v", items, err)
	}
	large := `[{"from":"2026-11-01","to":"2026-11-01","reason":"` + strings.Repeat("vendor detail ", 6_000) + `"}]`
	if err := st.SaveOnboardingSyncWorkItemCheckpoint(ctx, items[0].ID, large); err != nil {
		t.Fatal(err)
	}
	reason := "provider refused one record"
	if err := st.MarkOnboardingSyncWorkItemWithGaps(ctx, items[0].ID, OnboardingSyncItemGap, "", &reason, &large); err != nil {
		t.Fatal(err)
	}
	items, err = st.ListOnboardingSyncWorkItems(ctx, sessionID, OnboardingSyncStageRecentRaw)
	if err != nil {
		t.Fatal(err)
	}
	if item := items[0]; item.Error == nil || *item.Error != reason || item.Checkpoint == nil || *item.Checkpoint != large || item.RecordedRangeGaps() == nil || *item.RecordedRangeGaps() != large {
		t.Fatal("large checkpoint/gaps should round-trip while error stays readable to legacy workers")
	}
	cov, err := st.GetOnboardingSyncStageCoverage(ctx, sessionID, OnboardingSyncStageRecentRaw)
	if err != nil || cov == nil {
		t.Fatalf("coverage: %+v, %v", cov, err)
	}
	cov.GapsJSON = &large
	if err := st.UpdateOnboardingSyncStageCoverage(ctx, cov); err != nil {
		t.Fatal(err)
	}
	// An old writer's normal JSON replaces the overflow marker. The new
	// reader must ignore the previous long payload after that write.
	var legacyValue []string
	if err := st.db.Model(&OnboardingSyncStageCoverage{}).Where("id = ?", cov.ID).Pluck("gaps_json", &legacyValue).Error; err != nil || len(legacyValue) != 1 || legacyValue[0] != "null" {
		t.Fatalf("legacy coverage = %q, err = %v", legacyValue, err)
	}
	legacyGap := `[{"from":"2026-11-02","to":"2026-11-02"}]`
	if err := st.db.Model(&OnboardingSyncStageCoverage{}).Where("id = ?", cov.ID).Update("gaps_json", legacyGap).Error; err != nil {
		t.Fatal(err)
	}
	cov, err = st.GetOnboardingSyncStageCoverage(ctx, sessionID, OnboardingSyncStageRecentRaw)
	if err != nil || cov == nil || cov.GapsJSON == nil || *cov.GapsJSON != legacyGap {
		t.Fatal("legacy write should supersede the old overflow snapshot")
	}
}

func strptrTest(s string) *string { return &s }

package onboardingsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/catalog"
	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

type onboardingPipelineHarness struct {
	store        *storage.Store
	pub          *memPublisher
	service      *Service
	runner       *pipeline.Orchestrator
	dispatcher   *job.Dispatcher
	routeFailure bool
}

func newOnboardingPipelineHarness(t *testing.T) *onboardingPipelineHarness {
	t.Helper()
	store := openOnboardingStore(t)
	pub := &memPublisher{}
	log := zap.NewNop()
	enq := job.NewStoreEnqueuer(store.Jobs(), pub)
	defs := catalog.PipelineRegistry()
	RegisterPipelines(defs)
	runner := pipeline.New(store.Pipelines(), enq, defs, pipeline.WithLogger(log))
	svc, err := New(Config{Pipelines: runner, Store: store, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	h := &onboardingPipelineHarness{store: store, pub: pub, service: svc, runner: runner}
	reg := job.NewRegistry()
	handler := func(ctx context.Context, j *job.Job, _ job.Heartbeat) (string, error) {
		var in stageInput
		if err := json.Unmarshal([]byte(j.InputJSON), &in); err != nil {
			return "", err
		}
		if h.routeFailure && in.Stage == routeShapesStep {
			return "", job.NewPermanentError("route_fixture_failure", errors.New("route failure"))
		}
		result := StageResult{Stage: in.Stage, Status: storage.OnboardingSyncCoverageCompleted}
		if in.Stage == storage.OnboardingSyncStageExtendedRaw && j.ChunkSeq == 0 {
			items, err := store.ListOnboardingSyncWorkItems(ctx, in.SessionID, in.Stage)
			if err != nil {
				return "", err
			}
			for _, item := range items {
				if item.Kind == storage.OnboardingSyncItemKindActivities {
					if err := store.SaveOnboardingSyncWorkItemCheckpoint(ctx, item.ID, "extended-checkpoint"); err != nil {
						return "", err
					}
				}
			}
			result.Status = StageStatusInProgress
		}
		if in.Stage == storage.OnboardingSyncStageRecentAnalysis {
			sess, err := store.GetOnboardingSyncSessionByID(ctx, in.SessionID)
			if err != nil {
				return "", err
			}
			if err := publishOnboardingAnalysisFixture(ctx, store, sess); err != nil {
				return "", err
			}
		}
		stage, err := store.GetOnboardingSyncStageCoverage(ctx, in.SessionID, in.Stage)
		if err != nil {
			return "", err
		}
		if stage == nil {
			return "", fmt.Errorf("coverage was not prepared for %s", in.Stage)
		}
		result.ScannedFrom, result.ScannedTo = &stage.TargetFrom, &stage.TargetTo
		result.ObservedFrom, result.ObservedTo = &stage.TargetFrom, &stage.TargetTo
		data, err := json.Marshal(result)
		return string(data), err
	}
	reg.MustRegister(catalog.JobTypeOnboardingRecentSync, ManagedStageHandler(store, runner, handler, log))
	reg.MustRegister(catalog.JobTypeOnboardingRecentAnalysis, ManagedStageHandler(store, runner, handler, log))
	skipped := ManagedHistoricalHandler(store, func(context.Context, *job.Job, job.Heartbeat) (string, error) {
		return "", fmt.Errorf("disabled historical handler executed")
	}, false, HistoricalInputsValidator{})
	reg.MustRegister(catalog.JobTypeHistoricalCalibrationRecompute, skipped)
	reg.MustRegister(catalog.JobTypeHistoricalMetricsRecompute, skipped)
	h.dispatcher = job.NewDispatcher(store.Jobs(), reg, pub, runner, job.RetryPolicy{MaxAttempts: 1}, job.WithLogger(log))
	return h
}

func publishOnboardingAnalysisFixture(ctx context.Context, store *storage.Store, sess *storage.OnboardingSyncSession) error {
	asOf := timefmt.ShanghaiToday()
	asOfDay := asOf.Format(time.DateOnly)
	from := asOf.AddDate(0, 0, -AnalysisDigestLookbackDays).Format(time.DateOnly)
	d, err := store.OnboardingAnalysisDigest(ctx, sess.UserID, from, asOfDay)
	if err != nil {
		return err
	}
	policy, err := store.CalibrationPolicy(ctx)
	if err != nil {
		return err
	}
	pub := time.Now().UTC()
	domains := `{"calibration":{"status":"ready"}}`
	return store.UpsertOnboardingRecentAnalysis(ctx, &storage.OnboardingRecentAnalysis{
		SessionID: sess.SessionID, UserID: sess.UserID, AsOfDay: asOfDay, AnchorDay: sess.AnchorDay,
		InputFingerprint: storage.AnalysisFingerprint(sess.AnchorDay, asOfDay, sess.BindingRevision, policy, d),
		PolicyVersion:    policy.ActiveVersion, PolicyRevision: policy.Revision, DomainsJSON: &domains,
		Status: "ready", ComputedAt: pub, CreatedAt: pub, UpdatedAt: pub,
	})
}

func (h *onboardingPipelineHarness) createBinding(t *testing.T) string {
	t.Helper()
	uid := uuid.NewString()
	if err := h.store.SaveCredential(t.Context(), &storage.ProviderCredential{
		UserID: uid, Provider: "coros", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return uid
}

func (h *onboardingPipelineHarness) claim(t *testing.T) *storage.OnboardingSyncSession {
	t.Helper()
	sess, err := h.service.CreateOrClaim(t.Context(), h.createBinding(t), "coros")
	if err != nil || sess == nil || !sess.ShellReady || sess.SessionID != sess.InitialRunID || sess.BackfillRunID != "" {
		t.Fatalf("new claim = %+v, %v", sess, err)
	}
	return sess
}

func (h *onboardingPipelineHarness) run(t *testing.T, id string) *job.PipelineRun {
	t.Helper()
	run, err := h.store.PipelineRunByID(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (h *onboardingPipelineHarness) child(t *testing.T, parentID string) *job.PipelineRun {
	t.Helper()
	run, err := h.store.PipelineChild(t.Context(), parentID)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (h *onboardingPipelineHarness) dispatch(t *testing.T, id, userID string) {
	t.Helper()
	if err := h.dispatcher.Dispatch(t.Context(), job.Message{JobID: id, UserID: userID}); err != nil {
		t.Fatal(err)
	}
	got, err := h.store.Jobs().Get(t.Context(), id)
	if err != nil || got.Status != job.StatusDone {
		t.Fatalf("dispatch %s = %+v, %v", id, got, err)
	}
}

func TestOnboardingPipelineMySQL_BindingPersistsInitialRunWithoutClientPost(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	for _, migrate := range []func(context.Context) error{h.store.AutoMigrateUsers, h.store.AutoMigratePoints} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}

	uid := uuid.NewString()
	cred := storage.ProviderCredential{UserID: uid, Provider: "coros", UpdatedAt: time.Now().UTC()}
	if err := h.store.WatchLoginCredentials(h.service).SaveCredential(ctx, &cred); err != nil {
		t.Fatal(err)
	}
	view, err := h.service.View(ctx, uid)
	if err != nil || view.InitialRunID == "" || !view.ShellReady || view.BackfillRunID != "" {
		t.Fatalf("first sync after watch login alone = %+v, %v", view, err)
	}
	run := h.run(t, view.InitialRunID)
	first, err := h.store.Jobs().Get(ctx, run.Steps[0].JobID)
	if err != nil || first.PipelineRunID != run.RunID || first.Status != job.StatusQueued {
		t.Fatalf("first job = %+v, %v", first, err)
	}
	if err := h.store.WatchLoginCredentials(h.service).SaveCredential(ctx, &cred); err != nil {
		t.Fatal(err)
	}
	again, err := h.service.CreateOrClaim(ctx, uid, "coros")
	if err != nil || again.InitialRunID != view.InitialRunID || h.pub.count() != 1 {
		t.Fatalf("repeat login and client POST = %+v, %v, deliveries=%d", again, err, h.pub.count())
	}

	newAccount := "other-watch-account"
	cred.ProviderUserID = &newAccount
	if err := h.store.WatchLoginCredentials(h.service).SaveCredential(ctx, &cred); err != nil {
		t.Fatal(err)
	}
	rebound, err := h.service.View(ctx, uid)
	if err != nil || rebound.InitialRunID == view.InitialRunID || rebound.BindingRevision <= view.BindingRevision || h.pub.count() != 2 {
		t.Fatalf("watch account change = %+v, %v, deliveries=%d", rebound, err, h.pub.count())
	}
	if old := h.run(t, view.InitialRunID); old.Outcome != "superseded" {
		t.Fatalf("previous binding remains active: %+v", old)
	}
}

type failingInitialRunPreparation struct {
	*Service
	err error
}

func (f failingInitialRunPreparation) PrepareInitialRun(string, string, string, int64, time.Time) (*job.PipelineRun, *job.Job, error) {
	return nil, nil, f.err
}

func TestOnboardingPipelineMySQL_BindingRollsBackIfInitialRunCannotBeReserved(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	for _, migrate := range []func(context.Context) error{h.store.AutoMigrateUsers, h.store.AutoMigratePoints} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	unavailable := errors.New("cannot reserve initial job")
	uid := uuid.NewString()
	cred := storage.ProviderCredential{UserID: uid, Provider: "garmin", UpdatedAt: time.Now().UTC()}
	err := h.store.WatchLoginCredentials(failingInitialRunPreparation{h.service, unavailable}).SaveCredential(ctx, &cred)
	if !errors.Is(err, storage.ErrWatchBindingPersistence) || !errors.Is(err, unavailable) {
		t.Fatalf("watch login error = %v", err)
	}
	if binding, err := h.store.GetWatchBinding(ctx, uid); err != nil || binding != nil {
		t.Fatalf("binding survived failed reservation: %+v, %v", binding, err)
	}
	if credential, err := h.store.GetCredential(ctx, uid, "garmin"); err != nil || credential != nil {
		t.Fatalf("credential survived failed reservation: %v, %v", credential != nil, err)
	}
	if h.pub.count() != 0 {
		t.Fatalf("published before commit: %d", h.pub.count())
	}
}

func TestOnboardingPipelineMySQL_InitialBackfillCompatibility(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	uid := h.createBinding(t)

	type claimResult struct {
		sess *storage.OnboardingSyncSession
		err  error
	}
	claims := make(chan claimResult, 4)
	for range cap(claims) {
		go func() {
			got, err := h.service.CreateOrClaim(ctx, uid, "coros")
			claims <- claimResult{got, err}
		}()
	}
	var sess *storage.OnboardingSyncSession
	for range cap(claims) {
		got := <-claims
		if got.err != nil || got.sess == nil || !got.sess.ShellReady ||
			got.sess.InitialRunID == "" || got.sess.InitialRunID != got.sess.SessionID || got.sess.BackfillRunID != "" {
			t.Fatalf("concurrent claim = %+v, %v", got.sess, got.err)
		}
		if sess == nil {
			sess = got.sess
		} else if got.sess.InitialRunID != sess.InitialRunID {
			t.Fatalf("concurrent initial run = %s; first was %s", got.sess.InitialRunID, sess.InitialRunID)
		}
	}
	again, err := h.service.CreateOrClaim(ctx, uid, "coros")
	if err != nil || again == nil || again.InitialRunID != sess.InitialRunID {
		t.Fatalf("repeat claim = %+v, %v", again, err)
	}

	parent := h.run(t, sess.InitialRunID)
	if parent.Name != storage.OnboardingInitialPipeline || len(parent.Steps) != 1 || h.pub.count() != 1 {
		t.Fatalf("initial run = %+v, publications = %d", parent, h.pub.count())
	}
	view, err := h.service.View(ctx, sess.UserID)
	if err != nil || view.InitialRunID != parent.RunID || !view.ShellReady || view.Readiness.RecentData == ReadinessReady {
		t.Fatalf("pre-sync view = %+v, %v", view, err)
	}
	h.dispatch(t, parent.Steps[0].JobID, sess.UserID)
	h.dispatch(t, parent.Steps[0].JobID, sess.UserID)

	if _, ok := h.service.UnfinishedRecentActivityWindow(ctx, sess.UserID, "garmin"); ok {
		t.Fatal("a different provider must not see the active window")
	}
	window, ok := h.service.UnfinishedRecentActivityWindow(ctx, sess.UserID, "coros")
	anchorDay, err := time.Parse(time.DateOnly, sess.AnchorDay)
	if err != nil || !ok || window.From != anchorDay.AddDate(0, 0, -89).Format(time.DateOnly) || window.To != sess.AnchorDay {
		t.Fatalf("active recent window = %+v, %v, %v", window, ok, err)
	}
	initialItems, err := h.store.ListOnboardingSyncWorkItems(ctx, parent.RunID, storage.OnboardingSyncStageRecentRaw)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := time.Parse(time.DateOnly, sess.AnchorDay)
	if err != nil {
		t.Fatal(err)
	}
	activities := findItem(initialItems, storage.OnboardingSyncItemKindActivities)
	health := findItem(initialItems, storage.OnboardingSyncItemKindHealth)
	if activities == nil || health == nil || activities.RangeTo != sess.AnchorDay || health.RangeTo != sess.AnchorDay ||
		activities.RangeFrom != anchor.AddDate(0, 0, -89).Format(time.DateOnly) ||
		health.RangeFrom != anchor.AddDate(0, 0, -27).Format(time.DateOnly) {
		t.Fatalf("initial work windows = %+v, %+v", activities, health)
	}
	parent = h.run(t, parent.RunID)
	backfill := h.child(t, parent.RunID)
	if parent.Status != job.StatusDone || backfill.Name != storage.OnboardingBackfillPipeline || backfill.ParentRunID != parent.RunID || h.pub.count() != 2 {
		t.Fatalf("handoff = %+v -> %+v, publications=%d", parent, backfill, h.pub.count())
	}
	firstAnalysis := backfill.Steps[0].JobID
	h.dispatch(t, firstAnalysis, sess.UserID)
	backfill = h.run(t, backfill.RunID)
	extended := backfill.Steps[backfill.CurrentStep]
	h.dispatch(t, extended.JobID, sess.UserID)
	backfill = h.run(t, backfill.RunID)
	continuation := backfill.Steps[backfill.CurrentStep]
	if continuation.Name != storage.OnboardingSyncStageExtendedRaw || continuation.ChunkSeq != 1 ||
		continuation.JobID == extended.JobID || h.pub.count() != 4 {
		t.Fatalf("immediate continuation = %+v, previous %+v, publications=%d", continuation, extended, h.pub.count())
	}
	items, err := h.store.ListOnboardingSyncWorkItems(ctx, parent.RunID, extended.Name)
	if it := findItem(items, storage.OnboardingSyncItemKindActivities); err != nil || it == nil || it.Checkpoint == nil || *it.Checkpoint != "extended-checkpoint" {
		t.Fatalf("persisted work = %+v, %v", it, err)
	}
	for _, ptr := range []struct{ id, runID string }{
		{parent.Steps[0].JobID, parent.RunID}, {firstAnalysis, backfill.RunID}, {extended.JobID, backfill.RunID}, {continuation.JobID, backfill.RunID},
	} {
		j, err := h.store.Jobs().Get(ctx, ptr.id)
		if err != nil || j.PipelineRunID != ptr.runID || !j.Managed {
			t.Fatalf("durable Job %s = %+v, %v", ptr.id, j, err)
		}
	}
	view, err = h.service.View(ctx, sess.UserID)
	if err != nil || view.InitialRunID != parent.RunID || view.SessionID != parent.RunID ||
		view.BackfillRunID != backfill.RunID || view.Readiness.RecentData != ReadinessReady || view.State != storage.OnboardingSyncStateRunning {
		t.Fatalf("in-flight backfill view = %+v, %v", view, err)
	}
	b, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(b), `"session_id":"`+parent.RunID+`"`) ||
		!strings.Contains(string(b), `"initial_run_id":"`+parent.RunID+`"`) ||
		!strings.Contains(string(b), `"backfill_run_id":"`+backfill.RunID+`"`) {
		t.Fatalf("compatibility JSON = %s, %v", b, err)
	}

	for range 10 {
		backfill = h.run(t, backfill.RunID)
		if backfill.Status.Terminal() {
			break
		}
		h.dispatch(t, backfill.Steps[backfill.CurrentStep].JobID, sess.UserID)
	}
	if backfill.Status != job.StatusDone {
		t.Fatalf("completed backfill = %+v", backfill)
	}
	if _, ok := h.service.UnfinishedRecentActivityWindow(ctx, sess.UserID, "coros"); ok {
		t.Fatal("finished onboarding must not keep the recent-window override")
	}
	tail := backfill.Steps[len(backfill.Steps)-3:]
	for i, name := range []string{calibrationStep, metricsStep} {
		if step := tail[i]; step.Name != name || step.Outcome != "skipped" || step.Reason == "" {
			t.Fatalf("disabled historical step %s = %+v", name, step)
		}
	}
	if step := tail[2]; step.Name != routeShapesStep || step.Status != job.StatusDone {
		t.Fatalf("final route shapes step = %+v", step)
	}
	h.service.Sweep(ctx)
	runs, err := h.store.PipelineRunsByUser(ctx, sess.UserID)
	if err != nil || len(runs) != 2 {
		t.Fatalf("pipeline runs = %+v, %v", runs, err)
	}
	view, err = h.service.View(ctx, sess.UserID)
	if err != nil || view.Readiness.HistoricalData != ReadinessReady || view.Readiness.HistoricalAnalysis != ReadinessNotStarted || view.HistoricalAnalysisReason != nil {
		t.Fatalf("settled backfill view = %+v, %v", view, err)
	}
}

func TestOnboardingPipelineMySQL_RetrySettledBackfillRouteFailure(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	h.routeFailure = true
	ctx := t.Context()
	sess := h.claim(t)
	parent := h.run(t, sess.InitialRunID)
	h.dispatch(t, parent.Steps[0].JobID, sess.UserID)
	backfill := h.child(t, parent.RunID)
	var routeIndex int
	for range 12 {
		step := backfill.Steps[backfill.CurrentStep]
		if step.Name == routeShapesStep {
			routeIndex = backfill.CurrentStep
			if err := h.dispatcher.Dispatch(ctx, job.Message{JobID: step.JobID, UserID: sess.UserID}); err != nil {
				t.Fatal(err)
			}
			failed, err := h.store.Jobs().Get(ctx, step.JobID)
			if err != nil || failed.Status != job.StatusFailed {
				t.Fatalf("route failure = %+v, %v", failed, err)
			}
		} else {
			h.dispatch(t, step.JobID, sess.UserID)
		}
		backfill = h.run(t, backfill.RunID)
		if backfill.Status.Terminal() {
			break
		}
	}
	view, err := h.service.View(ctx, sess.UserID)
	if err != nil || view.State != storage.OnboardingSyncStateCompletedWithGaps ||
		view.Readiness.Auxiliary != ReadinessFailed || view.Readiness.RecentData != ReadinessReady {
		t.Fatalf("completed view with route failure = %+v, %v", view, err)
	}
	h.routeFailure = false
	if _, err := h.service.Retry(ctx, sess.UserID); err != nil {
		t.Fatal(err)
	}
	retrying := h.run(t, backfill.RunID)
	retryJob := retrying.Steps[routeIndex]
	if retryJob.Status != job.StatusQueued || retryJob.JobID == backfill.Steps[routeIndex].JobID {
		t.Fatalf("route retry = %+v", retryJob)
	}
	view, err = h.service.View(ctx, sess.UserID)
	if err != nil || view.State != storage.OnboardingSyncStateRunning {
		t.Fatalf("queued optional retry view = %+v, %v", view, err)
	}
	h.dispatch(t, retryJob.JobID, sess.UserID)
	view, err = h.service.View(ctx, sess.UserID)
	if err != nil || view.State != storage.OnboardingSyncStateCompleted || view.Readiness.Auxiliary != ReadinessReady {
		t.Fatalf("completed optional retry view = %+v, %v", view, err)
	}
}

func TestOnboardingPipelineMySQL_RecentRefreshCoalescesChangedEvidence(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	parent := h.run(t, sess.InitialRunID)
	h.dispatch(t, parent.Steps[0].JobID, sess.UserID)
	backfill := h.child(t, parent.RunID)
	h.dispatch(t, backfill.Steps[0].JobID, sess.UserID)
	backfill = h.run(t, backfill.RunID)
	rawJob, err := h.store.Jobs().Get(ctx, backfill.Steps[backfill.CurrentStep].JobID)
	if err != nil {
		t.Fatal(err)
	}

	upsert := func(label string, offset int) {
		t.Helper()
		at := timefmt.ShanghaiToday().AddDate(0, 0, offset).Add(12 * time.Hour).UTC()
		act := &storage.Activity{
			UserID: sess.UserID, LabelID: label, SportType: 1,
			Date: at, SyncedAt: time.Now().UTC(), Provider: sess.Provider,
		}
		if err := h.store.UpsertActivity(ctx, act, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	before := h.pub.count()
	upsert("older-than-analysis-lookback", -AnalysisDigestLookbackDays-2)
	if err := refreshRecentAnalysis(ctx, h.store, h.runner, sess, rawJob, false); err != nil {
		t.Fatal(err)
	}
	published, err := h.store.GetOnboardingRecentAnalysis(ctx, parent.RunID)
	if err != nil || published == nil || published.Stale || h.pub.count() != before {
		t.Fatalf("out-of-window evidence changed published analysis: row=%+v err=%v messages=%d, before=%d", published, err, h.pub.count(), before)
	}

	upsert("inside-analysis-lookback", -1)
	refreshes := make(chan error, 6)
	for range cap(refreshes) {
		go func() { refreshes <- refreshRecentAnalysis(ctx, h.store, h.runner, sess, rawJob, false) }()
	}
	for range cap(refreshes) {
		if err := <-refreshes; err != nil {
			t.Fatal(err)
		}
	}
	view, err := h.service.View(ctx, sess.UserID)
	if err != nil || view.RecentAnalysis == nil || !view.RecentAnalysis.Stale || !view.RecentAnalysis.Refreshing || h.pub.count() != before+1 {
		t.Fatalf("coalesced refresh = %+v, %v, publications=%d want %d", view, err, h.pub.count(), before+1)
	}
	h.pub.mu.Lock()
	refreshID := h.pub.sent[len(h.pub.sent)-1]
	h.pub.mu.Unlock()
	refreshJob, err := h.store.Jobs().Get(ctx, refreshID)
	if err != nil || refreshJob.PipelineRunID != backfill.RunID || refreshJob.Type != catalog.JobTypeOnboardingRecentAnalysis || !refreshJob.Background {
		t.Fatalf("refresh Job = %+v, %v", refreshJob, err)
	}
	h.dispatch(t, refreshID, sess.UserID)
	upsert("another-activity-within-the-refresh-window", -2)
	if err := refreshRecentAnalysis(ctx, h.store, h.runner, sess, rawJob, false); err != nil {
		t.Fatal(err)
	}
	after, err := h.store.GetOnboardingRecentAnalysis(ctx, parent.RunID)
	if err != nil || !after.Stale || h.pub.count() != before+1 {
		t.Fatalf("second in-window input did not coalesce: row=%+v err=%v publications=%d want %d", after, err, h.pub.count(), before+1)
	}
}

func TestOnboardingPipelineMySQL_FinalAnalysisOwnsRefresh(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	parent := h.run(t, sess.InitialRunID)
	h.dispatch(t, parent.Steps[0].JobID, sess.UserID)
	backfill := h.child(t, parent.RunID)
	for range 4 {
		h.dispatch(t, backfill.Steps[backfill.CurrentStep].JobID, sess.UserID)
		backfill = h.run(t, backfill.RunID)
	}
	final := backfill.Steps[backfill.CurrentStep]
	if final.Name != analysisRefreshStep {
		t.Fatalf("expected active final refresh, got %+v", final)
	}
	at := timefmt.ShanghaiToday().AddDate(0, 0, -1).Add(time.Hour)
	if err := h.store.UpsertActivity(ctx, &storage.Activity{UserID: sess.UserID, LabelID: "new-at-boundary",
		SportType: 1, Date: at, SyncedAt: time.Now().UTC(), Provider: sess.Provider}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	before := h.pub.count()
	if err := refreshRecentAnalysis(ctx, h.store, h.runner, sess, &job.Job{PipelineRunID: backfill.RunID}, false); err != nil {
		t.Fatal(err)
	}
	if h.pub.count() != before {
		t.Fatal("background sweep published a duplicate of the active final analysis")
	}
	h.dispatch(t, final.JobID, sess.UserID)
	published, err := h.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || published == nil || published.Stale {
		t.Fatalf("final publication = %+v, %v", published, err)
	}
}

func TestOnboardingPipelineMySQL_RetryKeepsInitialRun(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	initial := h.run(t, sess.InitialRunID)
	failed, claimed, err := h.store.Jobs().Claim(ctx, initial.Steps[0].JobID, time.Now().UTC())
	if err != nil || !claimed {
		t.Fatalf("claim initial job = %+v, %v, %v", failed, claimed, err)
	}
	failed.Status = job.StatusFailed
	failed.ErrorCode = "fixture_failure"
	if err := h.store.Jobs().Update(ctx, failed); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.OnJobFailed(ctx, failed); err != nil {
		t.Fatal(err)
	}
	view, err := h.service.View(ctx, sess.UserID)
	if err != nil || view.State != storage.OnboardingSyncStateFailed {
		t.Fatalf("view of failed initial run = %+v, %v", view, err)
	}
	resumed, err := h.service.Retry(ctx, sess.UserID)
	if err != nil || resumed.InitialRunID != initial.RunID || resumed.BackfillRunID != "" {
		t.Fatalf("retry = %+v, %v", resumed, err)
	}
	again := h.run(t, resumed.InitialRunID)
	if again.Steps[0].JobID == failed.ID {
		t.Fatalf("retry did not create a new job within the initial run: %+v", again.Steps[0])
	}
	h.dispatch(t, again.Steps[0].JobID, sess.UserID)
	child := h.child(t, initial.RunID)
	if child.Name != storage.OnboardingBackfillPipeline || child.ParentRunID != initial.RunID {
		t.Fatalf("retry did not hand off to history = %+v", child)
	}
}

func TestOnboardingPipelineMySQL_FencesLateWrites(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	initial := h.run(t, sess.InitialRunID)
	h.dispatch(t, initial.Steps[0].JobID, sess.UserID)
	child := h.child(t, initial.RunID)
	jobs := h.store.Jobs()
	jobID := child.Steps[0].JobID
	claim, ok, err := jobs.Claim(ctx, jobID, time.Now().UTC())
	if err != nil || !ok {
		t.Fatalf("first claim = %+v, %v, %v", claim, ok, err)
	}
	if err := h.runner.OnJobStarted(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if err := publishOnboardingAnalysisFixture(ctx, h.store, sess); err != nil {
		t.Fatal(err)
	}
	published, err := h.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || published == nil {
		t.Fatalf("prior publication = %+v, %v", published, err)
	}
	candidate := *published
	candidate.ComputedAt = published.ComputedAt.Add(time.Minute)
	now := time.Now().UTC()
	asOf := timefmt.ShanghaiToday()
	from := asOf.AddDate(0, 0, -AnalysisDigestLookbackDays).Format(time.DateOnly)
	if err := h.store.UpsertActivity(ctx, &storage.Activity{UserID: sess.UserID, LabelID: "arrived-after-analysis",
		SportType: 1, Date: asOf.AddDate(0, 0, -1).Add(time.Hour), SyncedAt: now, Provider: sess.Provider}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	analysisCtx := storage.WithManagedOnboardingWrite(ctx, claim, sess.BindingRevision)
	analysisCtx = storage.WithManagedOnboardingAnalysisInputs(analysisCtx, from, candidate.AsOfDay, candidate.AnchorDay, candidate.InputFingerprint)
	if err := h.store.UpsertPersonalBests(analysisCtx, sess.UserID, []storage.PersonalBest{{Distance: "1km", PBTimeSec: 240}}); !errors.Is(err, storage.ErrOnboardingAnalysisInputsChanged) {
		t.Fatalf("outdated PB publication error = %v", err)
	}

	if err := h.store.PublishManagedRecentAnalysis(ctx, claim, sess.BindingRevision, from, &candidate); !errors.Is(err, storage.ErrOnboardingAnalysisInputsChanged) {
		t.Fatalf("outdated evidence publication error = %v", err)
	}
	got, err := h.store.GetOnboardingRecentAnalysis(ctx, sess.SessionID)
	if err != nil || got == nil || !got.ComputedAt.Equal(published.ComputedAt) {
		t.Fatalf("late publication changed existing result: %+v, %v", got, err)
	}

	items, err := h.store.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	if err != nil || len(items) == 0 {
		t.Fatalf("recent items = %+v, %v", items, err)
	}
	running := job.StatusRunning
	if _, err := jobs.TransitionJob(ctx, jobID, job.JobTransition{From: &running, To: job.StatusQueued, ClaimAttempt: &claim.Attempts}); err != nil {
		t.Fatal(err)
	}
	newClaim, ok, err := jobs.Claim(ctx, jobID, time.Now().UTC())
	if err != nil || !ok || newClaim.Attempts != claim.Attempts+1 {
		t.Fatalf("new claim = %+v, %v, %v", newClaim, ok, err)
	}
	stale := storage.WithManagedOnboardingWrite(ctx, claim, sess.BindingRevision)
	if err := h.store.SaveOnboardingSyncWorkItemCheckpoint(stale, items[0].ID, "stale-checkpoint"); !errors.Is(err, job.ErrStateChanged) {
		t.Fatalf("old attempt checkpoint error = %v", err)
	}
	pbs := []storage.PersonalBest{{Distance: "1km", PBTimeSec: 240}}
	if err := h.store.UpsertPersonalBests(stale, sess.UserID, pbs); !errors.Is(err, job.ErrStateChanged) {
		t.Fatalf("old attempt PB publication error = %v", err)
	}
	if err := h.store.UpsertDailyHealth(stale, &storage.DailyHealth{UserID: sess.UserID, Date: sess.AnchorDay}); !errors.Is(err, job.ErrStateChanged) {
		t.Fatalf("old attempt health publication error = %v", err)
	}

	if err := h.store.DeleteCredential(ctx, sess.UserID, sess.Provider); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.OnJobStarted(ctx, newClaim); err != nil {
		t.Fatal(err)
	}
	superseded := h.run(t, child.RunID)
	if superseded.Outcome != "superseded" || superseded.Steps[0].Outcome != "superseded" ||
		superseded.Steps[0].Status != job.StatusFailed || superseded.Steps[1].Outcome != "skipped" {
		t.Fatalf("superseded state = %+v", superseded)
	}
	current := storage.WithManagedOnboardingWrite(ctx, newClaim, sess.BindingRevision)
	if err := h.store.SaveOnboardingSyncWorkItemCheckpoint(current, items[0].ID, "rebound-checkpoint"); !errors.Is(err, storage.ErrOnboardingSyncStaleBinding) {
		t.Fatalf("rebound checkpoint error = %v", err)
	}
}

func TestOnboardingPipelineMySQL_KeepsJobHistoryForEveryStep(t *testing.T) {
	h := newOnboardingPipelineHarness(t)
	ctx := t.Context()
	sess := h.claim(t)
	initial := h.run(t, sess.InitialRunID)
	h.dispatch(t, initial.Steps[0].JobID, sess.UserID)
	child := h.child(t, initial.RunID)
	now := time.Now().UTC().Add(time.Second)
	for index := range 12 {
		created := now.Add(time.Duration(index) * time.Second)
		if err := h.store.Jobs().Create(ctx, &job.Job{ID: uuid.NewString(), PipelineRunID: child.RunID, StepName: storage.OnboardingSyncStageHistoricalRaw,
			UserID: sess.UserID, Type: catalog.JobTypeOnboardingRecentSync, Status: job.StatusDone, Managed: true, ChunkSeq: index, CreatedAt: created, UpdatedAt: created}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := h.store.PipelineRecentStepJobs(ctx, child.RunID, 2)
	if err != nil || len(got) != 3 || got[0].ChunkSeq != 11 || got[1].ChunkSeq != 10 || got[2].ID != child.Steps[0].JobID {
		t.Fatalf("per-step history = %+v, %v", got, err)
	}
}

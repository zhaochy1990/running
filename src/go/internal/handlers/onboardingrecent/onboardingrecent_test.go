package onboardingrecent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/onboardingsync"
	"github.com/zhaochy1990/stride/internal/pipeline"
	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/tsstore"
)

// openStore mirrors the storage suite's harness: real MySQL, full migrations,
// in-memory blob store for the fenced publish path.
func openStore(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN to run executor integration tests")
	}
	st, err := storage.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.SetTSBlobStore(tsstore.NewMemStore())
	ctx := context.Background()
	if err := st.AutoMigrate(ctx); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	if err := st.AutoMigrateWatch(ctx); err != nil {
		t.Fatalf("automigrate watch: %v", err)
	}
	if err := st.AutoMigrateOnboardingSync(ctx); err != nil {
		t.Fatalf("automigrate onboarding sync: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// fakeProvider drives the executor: it records which windows it was asked for
// and answers from a scripted per-channel behavior.
type fakeProvider struct {
	name         string
	loggedIn     bool
	calls        map[string]int
	actBehaviour chan behaviour // per-activities-call behaviour (nil = done)
	healthErr    error          // fails the health channel when set
	dashErr      error          // fails the dashboard channel when set

	sawPublishSession *storage.PublishSession
}

type behaviour struct {
	status  string // done | gap | fail
	failErr error
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{name: "coros", loggedIn: true, calls: map[string]int{}}
}

func (f *fakeProvider) Info() provider.ProviderInfo {
	return provider.ProviderInfo{Name: f.name}
}

func (f *fakeProvider) IsLoggedIn(string) (bool, error) { return f.loggedIn, nil }

func (f *fakeProvider) SyncRecentRange(ctx context.Context, user string, opts provider.RecentRangeOptions, _ provider.ProgressCallback) (provider.RecentRangeReport, error) {
	f.sawPublishSession = storage.PublishSessionFromContext(ctx)
	strPtr := func(s string) *string { return &s }
	rep := provider.RecentRangeReport{}
	var firstErr error
	if opts.Activities != nil {
		f.calls["activities"]++
		b := behaviour{status: provider.RangeChannelDone}
		if f.actBehaviour != nil {
			b = <-f.actBehaviour
		}
		if b.status == "fail" {
			if firstErr == nil {
				firstErr = b.failErr
			}
		} else {
			st := provider.RangeChannelDone
			var gaps []provider.RangeGap
			if b.status == provider.RangeChannelGap {
				st = provider.RangeChannelGap
				gaps = append(gaps, provider.RangeGap{From: opts.Activities.From, To: opts.Activities.From, Reason: "permanently unobtainable"})
			}
			from, to := opts.Activities.From, opts.Activities.To
			rep.Activities = &provider.RangeChannelReport{
				Status: st, ScannedFrom: from, ScannedTo: to,
				ObservedFrom: strPtr(from), ObservedTo: strPtr(to),
				Gaps: gaps, Count: 3,
				Credential: fmt.Sprintf("coros:v1:range:activities:%s..%s:obs=%s..%s:n=3", from, to, from, to),
			}
		}
	}
	if opts.Health != nil {
		f.calls["health"]++
		if f.healthErr != nil {
			if firstErr == nil {
				firstErr = f.healthErr
			}
		} else {
			from, to := opts.Health.From, opts.Health.To
			rep.Health = &provider.RangeChannelReport{
				Status: provider.RangeChannelDone, ScannedFrom: from, ScannedTo: to,
				ObservedFrom: strPtr(from), ObservedTo: strPtr(to), Count: 28,
				Credential: fmt.Sprintf("coros:v1:range:health:%s..%s:obs=%s..%s:n=28", from, to, from, to),
			}
		}
	}
	if opts.Dashboard != nil && firstErr == nil {
		f.calls["dashboard"]++
		if f.dashErr != nil {
			firstErr = f.dashErr
		} else {
			day := opts.Dashboard.To
			rep.Dashboard = &provider.RangeChannelReport{
				Status: provider.RangeChannelDone, ScannedFrom: day, ScannedTo: day,
				ObservedFrom: strPtr(day), ObservedTo: strPtr(day), Count: 1,
				Credential: fmt.Sprintf("coros:v1:range:dashboard:%s..%s:obs=%s..%s:n=1", day, day, day, day),
			}
		}
	}
	return rep, firstErr
}

type testPublisher struct{}

func (testPublisher) PublishWork(context.Context, job.Message) error                 { return nil }
func (testPublisher) PublishRetry(context.Context, job.Message, time.Duration) error { return nil }
func (testPublisher) PublishPoison(context.Context, job.Message) error               { return nil }

func newTestPipelineService(t *testing.T, st *storage.Store, next job.Handler) (*onboardingsync.Service, *pipeline.Orchestrator, *job.Dispatcher) {
	t.Helper()
	pub := testPublisher{}
	log := zap.NewNop()
	defs := pipeline.NewRegistry()
	onboardingsync.RegisterPipelines(defs)
	runner := pipeline.New(st.Pipelines(), job.NewStoreEnqueuer(st.Jobs(), pub), defs, pipeline.WithLogger(log))
	svc, err := onboardingsync.New(onboardingsync.Config{Pipelines: runner, Store: st, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	handlers := job.NewRegistry()
	if next != nil {
		handlers.MustRegister(JobType, onboardingsync.ManagedStageHandler(st, runner, next, log))
	}
	return svc, runner, job.NewDispatcher(st.Jobs(), handlers, pub, runner, job.RetryPolicy{MaxAttempts: 1}, job.WithLogger(log))
}

func claimRecentFixture(t *testing.T, st *storage.Store, runner *pipeline.Orchestrator, uid, providerName string) *storage.OnboardingSyncSession {
	t.Helper()
	ctx := t.Context()
	binding, err := st.GetWatchBinding(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if binding == nil {
		if err := st.SaveCredential(ctx, &storage.ProviderCredential{UserID: uid, Provider: providerName, UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	anchor := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	sess, _, err := st.ClaimOnboardingPipeline(ctx, uid, providerName, func(key string, rev int64) (*job.PipelineRun, *job.Job, error) {
		id := uuid.NewString()
		input, err := json.Marshal(storage.OnboardingPipelineInput{
			SessionID: id, Provider: providerName, BindingRevision: rev, AnchorDay: anchor.Format(time.DateOnly), AnchorAtUTC: anchor,
		})
		if err != nil {
			return nil, nil, err
		}
		return runner.PrepareManagedWithID(id, storage.OnboardingInitialPipeline, uid, uid, key, string(input))
	})
	if err != nil || sess == nil {
		t.Fatalf("claim initial pipeline: %+v %v", sess, err)
	}
	return sess
}

func seedSession(t *testing.T, st *storage.Store, uid string) *storage.OnboardingSyncSession {
	t.Helper()
	_, runner, _ := newTestPipelineService(t, st, nil)
	sess := claimRecentFixture(t, st, runner, uid, "coros")
	items := []storage.OnboardingSyncWorkItemSpec{
		{Kind: "activities", RangeFrom: "2026-08-18", RangeTo: "2026-11-16"},
		{Kind: "health", RangeFrom: "2026-10-19", RangeTo: "2026-11-16"},
		{Kind: "dashboard", RangeFrom: "2026-11-16", RangeTo: "2026-11-16"},
	}
	if err := st.PrepareOnboardingPipelineStage(t.Context(), sess.InitialRunID, storage.OnboardingSyncStageRecentRaw, items, "", ""); err != nil {
		t.Fatal(err)
	}
	return sess
}

func dispatchInitialJob(t *testing.T, st *storage.Store, dispatcher *job.Dispatcher, sess *storage.OnboardingSyncSession) *job.Job {
	t.Helper()
	ctx := t.Context()
	run, err := st.PipelineRunByID(ctx, sess.InitialRunID)
	if err != nil || run == nil || len(run.Steps) != 1 || run.Steps[0].JobID == "" {
		t.Fatalf("initial pipeline = %+v, %v", run, err)
	}
	jobID := run.Steps[0].JobID
	if err := dispatcher.Dispatch(ctx, job.Message{JobID: jobID, UserID: sess.UserID}); err != nil {
		t.Fatal(err)
	}
	record, err := st.JobByID(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func stageJob(sess *storage.OnboardingSyncSession) *job.Job {
	return &job.Job{
		ID: "job-" + uuid.NewString()[:8], UserID: sess.UserID, Type: JobType,
		Status: job.StatusRunning, InputJSON: fmt.Sprintf(`{"session_id":%q,"stage":%q}`, sess.SessionID, storage.OnboardingSyncStageRecentRaw),
	}
}

func runHandler(t *testing.T, h job.Handler, j *job.Job) (string, error) {
	t.Helper()
	return h(context.Background(), j, func(string, int) error { return nil })
}

func handlerWith(t *testing.T, st *storage.Store, fp *fakeProvider) job.Handler {
	t.Helper()
	return New(Config{
		Resolve: func(context.Context, string) (Provider, error) { return fp, nil },
		Store:   st, Sessions: st, Jobs: 4,
	})
}

// The happy path executes every channel, records done items with credentials,
// threads the fenced publish session, and returns the StageResult contract.
func TestOnboardingRecent_ExecutesStageAndRecordsOutcomes(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()

	res, err := runHandler(t, handlerWith(t, st, fp), stageJob(sess))
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	var sr onboardingsync.StageResult
	if err := json.Unmarshal([]byte(res), &sr); err != nil {
		t.Fatalf("result parse: %v", err)
	}
	if sr.Stage != storage.OnboardingSyncStageRecentRaw || sr.Status != storage.OnboardingSyncCoverageCompleted {
		t.Errorf("stage result = %+v, want recent_raw completed", sr)
	}
	if sr.ScannedFrom == nil || *sr.ScannedFrom != "2026-08-18" || sr.ScannedTo == nil || *sr.ScannedTo != "2026-11-16" {
		t.Errorf("scanned = %v..%v, want 2026-08-18..2026-11-16", sr.ScannedFrom, sr.ScannedTo)
	}
	if sr.ObservedFrom == nil || *sr.ObservedFrom != "2026-08-18" || sr.ObservedTo == nil || *sr.ObservedTo != "2026-11-16" {
		t.Errorf("observed = %v..%v, want full window", sr.ObservedFrom, sr.ObservedTo)
	}
	items, _ := st.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	for _, it := range items {
		if it.Status != storage.OnboardingSyncItemDone {
			t.Errorf("item %s = %s, want done", it.Kind, it.Status)
		}
		if it.FetchCredential == nil || *it.FetchCredential == "" {
			t.Errorf("item %s has no complete-fetch credential", it.Kind)
		}
	}
	if fp.sawPublishSession == nil {
		t.Fatal("publish session not threaded into the sync context")
	}
	if fp.sawPublishSession.BindingRevision != sess.BindingRevision {
		t.Errorf("publish session revision = %d, want session's %d", fp.sawPublishSession.BindingRevision, sess.BindingRevision)
	}
	// The lease is released when the handler returns: a fenced write under the
	// same (now stale) session must be refused — the executor never leaves an
	// open writer behind (devops#1005 fence semantics).
	a := &storage.Activity{UserID: uid, LabelID: "FENCED", Date: time.Now().UTC(), Provider: "coros"}
	fenceCtx := storage.WithPublishSession(ctx, fp.sawPublishSession)
	err = st.UpsertActivity(fenceCtx, a, nil, nil, nil)
	if !storage.IsFenceViolation(err) {
		t.Errorf("post-release fenced write err = %v, want fence violation", err)
	}
}

// A transient failure mid-stage keeps the finished channel's credential; the
// job error is retryable; the retry re-runs ONLY the unfinished channel.
func TestOnboardingRecent_TransientFailureReusesDoneWork(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()
	fp.actBehaviour = make(chan behaviour, 4)
	fp.actBehaviour <- behaviour{status: provider.RangeChannelDone}
	h := handlerWith(t, st, fp)

	j := stageJob(sess)
	if _, err := runHandler(t, h, j); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if fp.calls["activities"] != 1 {
		t.Fatalf("activities calls = %d, want 1", fp.calls["activities"])
	}
	// Second run with the activities item already done: only health/dashboard.
	fp.actBehaviour = nil // no further activities calls expected
	if _, err := runHandler(t, h, stageJob(sess)); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if fp.calls["activities"] != 1 {
		t.Errorf("activities re-run on retry (calls=%d); done credentials must be reused", fp.calls["activities"])
	}
	if fp.calls["health"] != 1 || fp.calls["dashboard"] != 1 {
		t.Errorf("health/dashboard calls = %d/%d, want 1/1", fp.calls["health"], fp.calls["dashboard"])
	}
	items, _ := st.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	for _, it := range items {
		if it.Status != storage.OnboardingSyncItemDone {
			t.Errorf("item %s = %s, want done", it.Kind, it.Status)
		}
	}
}

// A mid-run transient failure (activities done, health network error) returns
// a retryable error, records the finished channel's credential, and the job
// auto-retry completes the stage without re-pulling activities.
func TestOnboardingRecent_MidRunTransientFailureMarksUnfinishedOnly(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()
	fp.actBehaviour = make(chan behaviour, 4)
	fp.actBehaviour <- behaviour{status: provider.RangeChannelDone}
	fp.healthErr = errors.New("coros: GET /analyse/query: connection reset")
	h := handlerWith(t, st, fp)

	if _, err := runHandler(t, h, stageJob(sess)); err == nil {
		t.Fatal("transient health failure must surface as a retryable error")
	} else if _, permanent := job.AsPermanent(err); permanent {
		t.Fatalf("transient failure classified permanent: %v", err)
	}
	items, _ := st.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	states := map[string]string{}
	for _, it := range items {
		states[it.Kind] = it.Status
	}
	if states["activities"] != storage.OnboardingSyncItemDone {
		t.Errorf("activities item = %s, want done (finished before the failure)", states["activities"])
	}
	if states["health"] != storage.OnboardingSyncItemFailed {
		t.Errorf("health item = %s, want failed (retryable)", states["health"])
	}
	if states["dashboard"] != storage.OnboardingSyncItemFailed {
		t.Errorf("dashboard item = %s, want failed (never reached)", states["dashboard"])
	}

	svc, _, _ := newTestPipelineService(t, st, nil)
	viewBeforeRetry, err := svc.View(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	var transient []onboardingsync.StageGap
	for _, stage := range viewBeforeRetry.Stages {
		if stage.Stage == storage.OnboardingSyncStageRecentRaw {
			transient = stage.Gaps
		}
	}
	if len(transient) != 1 || transient[0].Kind != provider.RangeGapTransient || transient[0].Channel != kindHealth {
		t.Fatalf("gaps before auto-retry = %+v, want the failed health range only", transient)
	}

	// The job-level auto-retry re-runs the handler: failed items re-armed, the
	// stage completes, and activities is NOT re-requested.
	ok := newFakeProvider()
	h3 := New(Config{
		Resolve: func(context.Context, string) (Provider, error) { return ok, nil },
		Store:   st, Sessions: st,
	})
	res, err := runHandler(t, h3, stageJob(sess))
	if err != nil {
		t.Fatalf("retry run: %v", err)
	}
	if ok.calls["activities"] != 0 {
		t.Errorf("activities re-run on auto-retry (calls=%d); done credentials must be reused", ok.calls["activities"])
	}
	if ok.calls["health"] != 1 || ok.calls["dashboard"] != 1 {
		t.Errorf("health/dashboard calls = %d/%d, want 1/1", ok.calls["health"], ok.calls["dashboard"])
	}
	var sr onboardingsync.StageResult
	_ = json.Unmarshal([]byte(res), &sr)
	if sr.Status != storage.OnboardingSyncCoverageCompleted || len(sr.Gaps) != 0 {
		t.Errorf("result = %+v, want completed with the transient failure resolved", sr)
	}
}

// Auth failures are permanent job errors; gap reports land as completed_with_gaps.
func TestOnboardingRecent_AuthFailureIsPermanent(t *testing.T) {
	st := openStore(t)
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()
	fp.actBehaviour = make(chan behaviour, 4)
	fp.actBehaviour <- behaviour{status: "fail", failErr: provider.ErrAuthRequired}

	_, err := runHandler(t, handlerWith(t, st, fp), stageJob(sess))
	if err == nil {
		t.Fatal("want auth error")
	}
	pe, ok := job.AsPermanent(err)
	if !ok {
		t.Fatalf("auth failure must be permanent, got %v", err)
	}
	if pe.Code != "auth_failed" {
		t.Errorf("code = %q, want auth_failed", pe.Code)
	}
}

func TestOnboardingRecent_GapReportIsCompletedWithGaps(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()
	fp.actBehaviour = make(chan behaviour, 4)
	fp.actBehaviour <- behaviour{status: provider.RangeChannelGap}

	res, err := runHandler(t, handlerWith(t, st, fp), stageJob(sess))
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	var sr onboardingsync.StageResult
	_ = json.Unmarshal([]byte(res), &sr)
	if sr.Status != storage.OnboardingSyncCoverageCompletedWithGaps {
		t.Errorf("status = %s, want completed_with_gaps", sr.Status)
	}
	if len(sr.Gaps) == 0 {
		t.Fatal("gaps missing from the stage result")
	}
	items, _ := st.ListOnboardingSyncWorkItems(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	for _, it := range items {
		if it.Kind == "activities" && it.Status != storage.OnboardingSyncItemGap {
			t.Errorf("activities item = %s, want gap", it.Status)
		}
	}
}

// A provider without the recent-range contract (Garmin until T03) is a
// permanent failure the moment the resolver reports it — no poisoning retries.
func TestOnboardingRecent_ViewRecoversPermanentGapFromLegacyFinalization(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	fp := newFakeProvider()
	fp.actBehaviour = make(chan behaviour, 1)
	fp.actBehaviour <- behaviour{status: provider.RangeChannelGap}
	if _, err := runHandler(t, handlerWith(t, st, fp), stageJob(sess)); err != nil {
		t.Fatal(err)
	}
	// Older workers inferred gaps from the two observed edges, omitting an
	// unavailable record inside that range even when its work item was saved.
	cov, err := st.GetOnboardingSyncStageCoverage(ctx, sess.SessionID, storage.OnboardingSyncStageRecentRaw)
	if err != nil || cov == nil {
		t.Fatalf("raw coverage: %+v, %v", cov, err)
	}
	legacy := fmt.Sprintf(`[{"from":%q,"to":%q,"reason":"permanently unobtainable"}]`, cov.TargetTo, cov.TargetTo)
	cov.Status, cov.GapsJSON = storage.OnboardingSyncCoverageCompletedWithGaps, &legacy
	if err := st.UpdateOnboardingSyncStageCoverage(ctx, cov); err != nil {
		t.Fatal(err)
	}
	svc, _, _ := newTestPipelineService(t, st, nil)
	view, err := svc.View(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range view.Stages {
		if stage.Stage != storage.OnboardingSyncStageRecentRaw {
			continue
		}
		if len(stage.Gaps) != 1 || stage.Gaps[0].Kind != provider.RangeGapUnavailable || stage.Gaps[0].Reason != "permanently unobtainable" || stage.Gaps[0].From != cov.TargetFrom {
			t.Fatalf("raw gaps = %+v, want the precise terminal reason", stage.Gaps)
		}
		return
	}
	t.Fatal("recent raw stage is missing")
}

func TestOnboardingRecent_ProviderNotCapableIsPermanent(t *testing.T) {
	st := openStore(t)
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	h := New(Config{
		Resolve: func(context.Context, string) (Provider, error) { return nil, ErrProviderNotRangeCapable },
		Store:   st, Sessions: st,
	})
	_, err := runHandler(t, h, stageJob(sess))
	pe, ok := job.AsPermanent(err)
	if !ok || pe.Code != "provider_not_capable" {
		t.Fatalf("err = %v, want permanent provider_not_capable", err)
	}
}

// A superseded session (rebind) is refused permanently before any provider call.
func TestOnboardingRecent_SupersededSessionRefused(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	uid := uuid.NewString()
	sess := seedSession(t, st, uid)
	if err := st.DeleteCredential(ctx, uid, "coros"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	fp := newFakeProvider()
	_, err := runHandler(t, handlerWith(t, st, fp), stageJob(sess))
	if pe, ok := job.AsPermanent(err); !ok || pe.Code != "session_superseded" {
		t.Fatalf("err = %v, want permanent session_superseded", err)
	}
	if len(fp.calls) != 0 {
		t.Errorf("provider called on a superseded session: %+v", fp.calls)
	}
}

func TestOnboardingRecent_EndToEndWithPipeline(t *testing.T) {
	st := openStore(t)
	ctx := t.Context()
	uid := uuid.NewString()
	fp := newFakeProvider()
	svc, runner, dispatcher := newTestPipelineService(t, st, handlerWith(t, st, fp))
	sess := claimRecentFixture(t, st, runner, uid, "coros")
	record := dispatchInitialJob(t, st, dispatcher, sess)
	if record.Status != job.StatusDone {
		t.Fatalf("initial job = %+v", record)
	}
	view, err := svc.View(ctx, uid)
	if err != nil || view.Readiness.RecentData != onboardingsync.ReadinessReady ||
		!view.ShellReady || view.InitialRunID != sess.InitialRunID || view.BackfillRunID == "" {
		t.Fatalf("view after recent sync = %+v, %v", view, err)
	}
}

func TestOnboardingRecent_PartialRetryKeepsFullStageCoverage(t *testing.T) {
	st := openStore(t)
	ctx := t.Context()
	fp := newFakeProvider()
	fp.dashErr = errors.New("coros: GET /dashboard/query: connection reset")
	svc, runner, dispatcher := newTestPipelineService(t, st, handlerWith(t, st, fp))
	sess := claimRecentFixture(t, st, runner, uuid.NewString(), "coros")
	first := dispatchInitialJob(t, st, dispatcher, sess)
	if first.Status != job.StatusFailed {
		t.Fatalf("first Job = %+v", first)
	}
	fp.dashErr = nil
	if _, err := svc.Retry(ctx, sess.UserID); err != nil {
		t.Fatal(err)
	}
	second := dispatchInitialJob(t, st, dispatcher, sess)
	if second.ID == first.ID || second.Status != job.StatusDone {
		t.Fatalf("retry = %+v", second)
	}
	if fp.calls["activities"] != 1 || fp.calls["health"] != 1 || fp.calls["dashboard"] != 2 {
		t.Fatalf("completed channels were fetched again: %+v", fp.calls)
	}
	cov, err := st.GetOnboardingSyncStageCoverage(ctx, sess.InitialRunID, storage.OnboardingSyncStageRecentRaw)
	if err != nil || cov == nil || cov.ScannedFrom == nil || *cov.ScannedFrom != "2026-08-19" || cov.ScannedTo == nil || *cov.ScannedTo != sess.AnchorDay {
		t.Fatalf("coverage after retry = %+v, %v", cov, err)
	}
	view, err := svc.View(ctx, sess.UserID)
	if err != nil || view.Readiness.RecentData != onboardingsync.ReadinessReady || view.BackfillRunID == "" {
		t.Fatalf("view after retry = %+v, %v", view, err)
	}
}

// devops#1010 defect regression (pure aggregation seam): a terminal gap item
// whose credential carries a storage-derived observed window must contribute
// that window AND only its complement as gaps — never a whole-window
// "no data at provider" gap over days the store actually holds. Items with no
// observed window keep the honest whole-window gap.
func TestStageResultFromItems_GapItemsKeepObservedWindowAndComplementGaps(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	cred := func(kind, from, to, obsFrom, obsTo string, n int) *string {
		s := fmt.Sprintf("coros:v1:range:%s:%s..%s:obs=%s..%s:n=%d", kind, from, to, obsFrom, obsTo, n)
		return &s
	}
	items := []*storage.OnboardingSyncWorkItem{
		{Kind: kindActivities, RangeFrom: "2026-05-22", RangeTo: "2026-08-19", Status: storage.OnboardingSyncItemGap,
			Error:           strPtr("no activities at provider in range"),
			FetchCredential: cred(kindActivities, "2026-05-22", "2026-08-19", "2026-06-10", "2026-08-16", 18)},
		{Kind: kindHealth, RangeFrom: "2026-08-20", RangeTo: "2026-10-20", Status: storage.OnboardingSyncItemGap,
			Error:           strPtr("provider returned no health rows for range"),
			FetchCredential: cred(kindHealth, "2026-08-20", "2026-10-20", "2026-08-26", "2026-10-01", 30)},
	}
	var res onboardingsync.StageResult
	if err := json.Unmarshal([]byte(stageResultFromItems(storage.OnboardingSyncStageExtendedRaw, items)), &res); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Status != storage.OnboardingSyncCoverageCompleted {
		t.Errorf("status = %s, want completed", res.Status)
	}
	if res.ScannedFrom == nil || *res.ScannedFrom != "2026-05-22" || res.ScannedTo == nil || *res.ScannedTo != "2026-10-20" {
		t.Errorf("scanned = %v..%v, want 2026-05-22..2026-10-20", res.ScannedFrom, res.ScannedTo)
	}
	if res.ObservedFrom == nil || *res.ObservedFrom != "2026-06-10" || res.ObservedTo == nil || *res.ObservedTo != "2026-10-01" {
		t.Errorf("observed = %v..%v, want the credential-derived union 2026-06-10..2026-10-01", res.ObservedFrom, res.ObservedTo)
	}
	wantGaps := []onboardingsync.StageGap{
		{From: "2026-05-22", To: "2026-06-09", Kind: provider.RangeGapEmpty, Channel: kindActivities, Reason: "no activities at provider in range"},
		{From: "2026-08-17", To: "2026-08-19", Kind: provider.RangeGapEmpty, Channel: kindActivities, Reason: "no activities at provider in range"},
		{From: "2026-08-20", To: "2026-08-25", Kind: provider.RangeGapEmpty, Channel: kindHealth, Reason: "provider returned no health rows for range"},
		{From: "2026-10-02", To: "2026-10-20", Kind: provider.RangeGapEmpty, Channel: kindHealth, Reason: "provider returned no health rows for range"},
	}
	if len(res.Gaps) != len(wantGaps) {
		t.Fatalf("gaps = %+v, want exactly the complements %+v", res.Gaps, wantGaps)
	}
	for i, g := range wantGaps {
		if res.Gaps[i] != g {
			t.Errorf("gap[%d] = %+v, want %+v", i, res.Gaps[i], g)
		}
	}

	// No observed window (nothing stored in the window) keeps the honest
	// whole-window gap — observed stays empty, never fabricated.
	empty := []*storage.OnboardingSyncWorkItem{
		{Kind: kindActivities, RangeFrom: "2026-05-22", RangeTo: "2026-08-19", Status: storage.OnboardingSyncItemGap,
			Error:           strPtr("no activities at provider in range"),
			FetchCredential: strPtr("coros:v1:range:activities:2026-05-22..2026-08-19:obs=-..-:n=0")},
	}
	res = onboardingsync.StageResult{}
	if err := json.Unmarshal([]byte(stageResultFromItems(storage.OnboardingSyncStageHistoricalRaw, empty)), &res); err != nil {
		t.Fatalf("parse empty: %v", err)
	}
	if res.ObservedFrom != nil || res.ObservedTo != nil {
		t.Errorf("observed = %v..%v, want none (nothing stored)", res.ObservedFrom, res.ObservedTo)
	}
	if len(res.Gaps) != 1 || res.Gaps[0].From != "2026-05-22" || res.Gaps[0].To != "2026-08-19" {
		t.Errorf("gaps = %+v, want the single whole-window gap", res.Gaps)
	}
}

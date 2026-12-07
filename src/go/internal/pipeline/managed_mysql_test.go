package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/mq"
	"github.com/zhaochy1990/stride/internal/storage"
)

type managedTestPublisher struct {
	mu     sync.Mutex
	reject bool
	work   []job.Message
}

func (p *managedTestPublisher) PublishWork(_ context.Context, msg job.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reject {
		return errors.New("broker did not confirm publication")
	}
	p.work = append(p.work, msg)
	return nil
}

func (p *managedTestPublisher) PublishRetry(context.Context, job.Message, time.Duration) error {
	return nil
}

func (p *managedTestPublisher) PublishPoison(context.Context, job.Message) error {
	return nil
}

func (p *managedTestPublisher) published(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	found := 0
	for _, m := range p.work {
		if m.JobID == id {
			found++
		}
	}
	return found
}

func managedMySQL(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN for the managed pipeline integration tests")
	}
	s, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.AutoMigrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestManagedPipelineKeepsSavedOrderAcrossDefinitionReorder(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	pub := &managedTestPublisher{}
	enq := job.NewStoreEnqueuer(s.Jobs(), pub)
	routes := StepDef{Name: "routes", JobType: "routes", ContinueOnFailure: true, InputJSON: `{"stage":"routes"}`,
		Continue: func(j *job.Job) (string, bool) { return "", j.ResultJSON == `{"status":"in_progress"}` }}
	calibration := StepDef{Name: "calibration", JobType: "calibration", Background: true, InputJSON: `{"request":true}`}
	metrics := StepDef{Name: "metrics", JobType: "metrics",
		Rewind: func(j *job.Job) (string, string, time.Duration) {
			if j.ResultJSON == `{"status":"stale_inputs"}` {
				return "calibration", "", 0
			}
			return "", "", 0
		},
	}
	original := NewRegistry()
	original.MustRegister(Def{Name: "backfill", Managed: true, Steps: []StepDef{routes, calibration, metrics}})
	run, err := New(s.Pipelines(), enq, original).StartManaged(ctx, "backfill", uuid.NewString(), "", "", "{}")
	if err != nil {
		t.Fatal(err)
	}
	updated := NewRegistry()
	updated.MustRegister(Def{Name: "backfill", Managed: true, Steps: []StepDef{calibration, metrics, routes}})
	o := New(s.Pipelines(), enq, updated)
	load := func() *job.PipelineRun {
		t.Helper()
		stored, err := s.Pipelines().Get(ctx, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	expect := func(stepName, jobType, input string) {
		t.Helper()
		stored := load()
		step := stored.Steps[stored.CurrentStep]
		j, err := s.Jobs().Get(ctx, step.JobID)
		if err != nil || step.Name != stepName || j.Type != jobType || j.InputJSON != input {
			t.Fatalf("expected %s (%s) with input %s, got step %+v and job %+v: %v", stepName, jobType, input, step, j, err)
		}
	}

	settleManagedForTest(t, s, o, run, job.StatusDone, `{"status":"in_progress"}`)
	expect("routes", "routes", `{"stage":"routes"}`)
	if step := load().Steps[0]; step.ChunkSeq != 1 {
		t.Fatalf("route continuation = %+v", step)
	}
	settleManagedForTest(t, s, o, load(), job.StatusFailed, `{}`)
	expect("calibration", "calibration", `{"request":true,"stage":"routes"}`)
	if err := o.RetryManaged(ctx, run.RunID); err != nil {
		t.Fatal(err)
	}
	retryRun := load()
	retry, err := s.Jobs().Get(ctx, retryRun.Steps[0].JobID)
	if err != nil || retry.StepName != "routes" || retry.Type != "routes" || retry.InputJSON != `{"stage":"routes"}` {
		t.Fatalf("route retry = %+v, %v", retry, err)
	}
	retryRun.CurrentStep = 0
	settleManagedForTest(t, s, o, retryRun, job.StatusDone, `{"stage":"routes"}`)
	settleManagedForTest(t, s, o, load(), job.StatusDone, `{}`)
	expect("metrics", "metrics", "")
	settleManagedForTest(t, s, o, load(), job.StatusDone, `{"status":"stale_inputs"}`)
	expect("calibration", "calibration", `{"request":true,"stage":"routes"}`)
	settleManagedForTest(t, s, o, load(), job.StatusDone, `{}`)
	settleManagedForTest(t, s, o, load(), job.StatusDone, `{}`)
	if stored := load(); stored.Status != job.StatusDone || stored.Outcome != "completed" {
		t.Fatalf("settled run = %+v", stored)
	}
}

func TestManagedPipelineRecoversPublishAndHandoff(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	pub := &managedTestPublisher{reject: true}
	registry := NewRegistry()
	registry.MustRegister(Def{
		Name: "initial", Managed: true, FollowOn: "history", Steps: []StepDef{
			{Name: "raw", JobType: "raw_sync", InputJSON: `{"stage":"raw","session_id":""}`},
		},
	})
	registry.MustRegister(Def{
		Name: "history", Managed: true, Steps: []StepDef{
			{Name: "activities", JobType: "raw_sync", InputJSON: `{"stage":"activities"}`, Continue: func(j *job.Job) (string, bool) {
				return `{"cursor":"saved"}`, j.ResultJSON == `{"status":"in_progress"}`
			}},
			{Name: "routes", JobType: "routes", ContinueOnFailure: true},
		},
	})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), pub, job.WithEnqueueClock(clock)), registry, WithClock(clock))
	uid := uuid.NewString()
	in, err := o.StartManaged(ctx, "initial", uid, uid, "first", `{"session_id":"fixed"}`)
	if err != nil {
		t.Fatal(err)
	}
	again, err := o.StartManaged(ctx, "initial", uid, uid, "first", "{}")
	if err != nil || again.RunID != in.RunID {
		t.Fatalf("idempotent start = %+v, %v", again, err)
	}
	first := in.Steps[0].JobID
	f, err := s.Jobs().Get(ctx, first)
	if err != nil || f.Status != job.StatusQueued || f.InputJSON != `{"session_id":"fixed","stage":"raw"}` {
		t.Fatalf("first durable job = %+v, %v", f, err)
	}
	pub.reject = false
	now = now.Add(16 * time.Second)
	if err := o.ReconcileManaged(ctx); err != nil || pub.published(first) != 1 {
		t.Fatalf("broker recovery error=%v publications=%d", err, pub.published(first))
	}
	finish := func(id string, state job.Status, result string) *job.Job {
		t.Helper()
		j, claimed, err := s.Jobs().Claim(ctx, id, now)
		if err != nil || !claimed {
			t.Fatalf("claim %s: %v, %v", id, claimed, err)
		}
		if err := o.OnJobStarted(ctx, j); err != nil {
			t.Fatal(err)
		}
		from, reason := job.StatusRunning, "failure"
		j, err = s.Jobs().TransitionJob(ctx, id, job.JobTransition{
			From: &from, To: state, ClaimAttempt: &j.Attempts, ResultJSON: &result, ErrorMessage: &reason,
		})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	f = finish(first, job.StatusDone, `{"status":"completed_with_gaps"}`)
	if _, err := s.PipelineChild(ctx, in.RunID); !job.IsNotFound(err) {
		t.Fatalf("child exists before completion is observed: %v", err)
	}
	if err := o.ReconcileManaged(ctx); err != nil {
		t.Fatal(err)
	}
	if err := o.OnJobCompleted(ctx, f); err != nil {
		t.Fatal(err)
	}
	parent, err := s.Pipelines().Get(ctx, in.RunID)
	if err != nil || parent.Status != job.StatusDone || parent.Outcome != "completed_with_gaps" {
		t.Fatalf("completed parent = %+v, %v", parent, err)
	}
	child, err := s.PipelineChild(ctx, in.RunID)
	if err != nil || child.ParentRunID != parent.RunID || child.InputJSON != parent.InputJSON {
		t.Fatalf("child = %+v, %v", child, err)
	}
	firstChunk := finish(child.Steps[0].JobID, job.StatusDone, `{"status":"in_progress"}`)
	if err := o.OnJobCompleted(ctx, firstChunk); err != nil {
		t.Fatal(err)
	}
	child, err = s.Pipelines().Get(ctx, child.RunID)
	if err != nil || child.CurrentStep != 0 || child.Steps[0].ChunkSeq != 1 || pub.published(child.Steps[0].JobID) != 1 {
		t.Fatalf("continuation = %+v, %v", child, err)
	}
	secondChunk := finish(child.Steps[0].JobID, job.StatusDone, "")
	if secondChunk.PipelineRunID != child.RunID || secondChunk.InputJSON != `{"cursor":"saved","session_id":"fixed","stage":"activities"}` {
		t.Fatalf("continuation payload = %+v", secondChunk)
	}
	if err := o.OnJobCompleted(ctx, secondChunk); err != nil {
		t.Fatal(err)
	}
	child, err = s.Pipelines().Get(ctx, child.RunID)
	if err != nil || child.CurrentStep != 1 {
		t.Fatalf("route step = %+v, %v", child, err)
	}
	route := finish(child.Steps[1].JobID, job.StatusFailed, "")
	if err := o.OnJobFailed(ctx, route); err != nil {
		t.Fatal(err)
	}
	child, err = s.Pipelines().Get(ctx, child.RunID)
	if err != nil || child.Status != job.StatusDone || child.Outcome != "completed_with_gaps" {
		t.Fatalf("optional failure = %+v, %v", child, err)
	}
	if err := o.RetryManaged(ctx, child.RunID); err != nil {
		t.Fatal(err)
	}
	child, err = s.Pipelines().Get(ctx, child.RunID)
	if err != nil || child.Steps[1].JobID == route.ID || child.Steps[1].RetryGeneration != 1 {
		t.Fatalf("retry attempt = %+v, %v", child, err)
	}
	retry := finish(child.Steps[1].JobID, job.StatusDone, "")
	if err := o.OnJobCompleted(ctx, retry); err != nil {
		t.Fatal(err)
	}
	child, err = s.Pipelines().Get(ctx, child.RunID)
	if err != nil || child.Outcome != "completed" || child.Steps[0].JobID != secondChunk.ID {
		t.Fatalf("retry completion = %+v, %v", child, err)
	}
}

func TestManagedJobEnforcesAvailabilityYieldAndAttempt(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	uid := uuid.NewString()
	newJob := func(background bool, available *time.Time) *job.Job {
		t.Helper()
		j := &job.Job{ID: uuid.NewString(), UserID: uid, Managed: true, Background: background,
			Type: "sync", Status: job.StatusQueued, AvailableAt: available, CreatedAt: now, UpdatedAt: now}
		if err := s.Jobs().Create(ctx, j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	claim := func(j *job.Job, at time.Time, want bool) *job.Job {
		t.Helper()
		out, ok, err := s.Jobs().Claim(ctx, j.ID, at)
		if err != nil || ok != want {
			t.Fatalf("claim %s got=%v want=%v err=%v", j.ID, ok, want, err)
		}
		return out
	}
	available := now.Add(3 * time.Second)
	delayed := newJob(true, &available)
	claim(delayed, now, false)
	urgent := newJob(false, nil)
	claim(delayed, available, false)
	claim(urgent, available, true)
	old := claim(delayed, available, true)
	from := job.StatusRunning
	if _, err := s.Jobs().TransitionJob(ctx, old.ID, job.JobTransition{
		From: &from, To: job.StatusQueued, ClaimAttempt: &old.Attempts,
	}); err != nil {
		t.Fatal(err)
	}
	newClaim := claim(delayed, available, true)
	if _, err := s.Jobs().TransitionJob(ctx, old.ID, job.JobTransition{
		From: &from, To: job.StatusDone, ClaimAttempt: &old.Attempts,
	}); !errors.Is(err, job.ErrStateChanged) {
		t.Fatalf("old worker settled a newer claim: %v", err)
	}
	if _, err := s.Jobs().TransitionJob(ctx, delayed.ID, job.JobTransition{
		From: &from, To: job.StatusDone, ClaimAttempt: &newClaim.Attempts,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestManagedContinuationBrokerLatency(t *testing.T) {
	url := os.Getenv("STRIDE_WORKER_TEST_AMQP_URL")
	if url == "" {
		t.Skip("set STRIDE_WORKER_TEST_AMQP_URL for the RabbitMQ timing test")
	}
	s := managedMySQL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	conn, err := mq.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	q := "managed-pipeline-test-" + uuid.NewString()
	topology := mq.Topology{Work: q, Retry: q + "-retry", Poison: q + "-poison"}
	if err := conn.DeclareTopology(topology); err != nil {
		t.Fatal(err)
	}
	defer deleteManagedTestQueues(t, url, topology)
	publisher, err := conn.NewPublisher(topology)
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()

	const chunks = 30
	var mu sync.Mutex
	var jobIDs [chunks]string
	delays := make(chan time.Duration, chunks)
	jobRegistry := job.NewRegistry()
	jobRegistry.MustRegister("chunk", func(ctx context.Context, j *job.Job, _ job.Heartbeat) (string, error) {
		arrived := time.Now().UTC()
		mu.Lock()
		jobIDs[j.ChunkSeq] = j.ID
		prevID := ""
		if j.ChunkSeq > 0 {
			prevID = jobIDs[j.ChunkSeq-1]
		}
		mu.Unlock()
		if prevID == "" && j.ChunkSeq > 0 {
			return "", errors.New("previous chunk not observed")
		}
		if prevID != "" {
			prev, err := s.Jobs().Get(ctx, prevID)
			if err != nil || prev.CompletedAt == nil {
				return "", errors.New("previous chunk result not durable before continuation")
			}
			delays <- arrived.Sub(*prev.CompletedAt)
		}
		return "{}", nil
	})
	r := NewRegistry()
	r.MustRegister(Def{Name: "chunks", Managed: true, Steps: []StepDef{
		{Name: "history", JobType: "chunk", Continue: func(j *job.Job) (string, bool) {
			return "", j.ChunkSeq+1 < chunks
		}},
	}})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), publisher), r, WithLogger(zap.NewNop()))
	dispatcher := job.NewDispatcher(s.Jobs(), jobRegistry, publisher, o, job.RetryPolicy{MaxAttempts: 1}, job.WithLogger(zap.NewNop()))
	var consumers sync.WaitGroup
	for range 2 {
		consumer, err := conn.NewConsumer(topology, 1, mq.WithConsumerLogger(zap.NewNop()))
		if err != nil {
			cancel()
			consumers.Wait()
			t.Fatal(err)
		}
		consumers.Add(1)
		go func() {
			defer consumers.Done()
			defer consumer.Close()
			_ = consumer.Run(ctx, dispatcher.Dispatch)
		}()
	}
	defer func() {
		cancel()
		consumers.Wait()
	}()
	run, err := o.StartManaged(ctx, "chunks", uuid.NewString(), "", "history", "{}")
	if err != nil {
		t.Fatal(err)
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := s.Pipelines().Get(ctx, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == job.StatusFailed {
			t.Fatal(current.ErrorMessage)
		}
		if current.Status == job.StatusDone {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	samples := make([]time.Duration, 0, chunks-1)
	for len(delays) > 0 {
		samples = append(samples, <-delays)
	}
	if len(samples) != chunks-1 {
		t.Fatalf("observed %d continuation delays, want %d", len(samples), chunks-1)
	}
	slices.Sort(samples)
	p90 := samples[(9*len(samples)+9)/10-1]
	t.Logf("MySQL terminal timestamp to RabbitMQ next handler: n=%d p50=%s p90=%s max=%s", len(samples), samples[len(samples)/2], p90, samples[len(samples)-1])
	if p90 > 5*time.Second {
		t.Fatalf("p90 %s exceeds the 5s normal continuation budget", p90)
	}
}

func deleteManagedTestQueues(t *testing.T, url string, topology mq.Topology) {
	t.Helper()
	admin, err := amqp.Dial(url)
	if err != nil {
		t.Log(err)
		return
	}
	defer admin.Close()
	channel, err := admin.Channel()
	if err != nil {
		t.Log(err)
		return
	}
	defer channel.Close()
	for _, queue := range []string{topology.Work, topology.Retry, topology.Poison} {
		if _, err := channel.QueueDelete(queue, false, false, false); err != nil {
			t.Log(err)
		}
	}
}

func TestManagedPipelineRetriesImportedFailureWithoutJob(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	r := NewRegistry()
	r.MustRegister(Def{Name: "retry-import", Managed: true, Steps: []StepDef{
		{Name: "calibration", JobType: "calibrate"},
		{Name: "metrics", JobType: "recompute", InputJSON: `{"stage":"metrics"}`},
	}})
	pub := &managedTestPublisher{}
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), pub), r)
	run, completed, err := o.PrepareManaged("retry-import", uuid.NewString(), "", "imported", `{"session_id":"imported-id"}`)
	if err != nil {
		t.Fatal(err)
	}
	completed.Status = job.StatusDone
	completed.ResultJSON = `{"calibration_run_id":"run-c","stage":"wrong"}`
	completed.AppliedAt = &completed.UpdatedAt
	run.Steps[0].Status = job.StatusDone
	run.Status, run.CurrentStep = job.StatusFailed, 1
	run.Steps[1].Status = job.StatusFailed
	if err := s.Pipelines().(job.ManagedPipelineStore).CreateManaged(ctx, run, completed); err != nil {
		t.Fatal(err)
	}
	if err := o.RetryManaged(ctx, run.RunID); err != nil {
		t.Fatal(err)
	}
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := s.Jobs().Get(ctx, run.Steps[1].JobID)
	if err != nil || retry.InputJSON != `{"calibration_run_id":"run-c","session_id":"imported-id","stage":"metrics"}` || pub.published(retry.ID) != 1 {
		t.Fatalf("imported retry = %+v, err = %v", retry, err)
	}
}

func TestManagedRecoveryPollAgesBackgroundJobs(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	now := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	uid := uuid.NewString()
	newJob := func(background bool, age time.Duration) *job.Job {
		t.Helper()
		at := now.Add(-age)
		j := &job.Job{ID: uuid.NewString(), UserID: uid, Managed: true, Background: background,
			Type: "sync", Status: job.StatusQueued, CreatedAt: at, UpdatedAt: at}
		if err := s.Jobs().Create(ctx, j); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			j.Status = job.StatusDone
			j.AppliedAt = &now
			if err := s.Jobs().Update(context.Background(), j); err != nil {
				t.Error(err)
			}
		})
		return j
	}
	aged := newJob(true, time.Minute)
	urgent := newJob(false, time.Second)
	newJob(true, 2*time.Second)
	pending, err := s.Pipelines().(job.ManagedPipelineStore).ManagedPending(ctx, now, 2)
	if err != nil || len(pending) != 2 || pending[0].ID != aged.ID || pending[1].ID != urgent.ID {
		t.Fatalf("limited polling should include aged background first, then ready foreground: %+v, %v", pending, err)
	}
}

func TestManagedPipelineRewindsCurrentAndEarlierStep(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	p := &managedTestPublisher{}
	r := NewRegistry()
	rewindCalibration := func(j *job.Job) (string, string, time.Duration) {
		if j.ResultJSON != `{"status":"superseded","reason":"data_changed"}` {
			return "", "", 0
		}
		return "calibration", `{"request":true,"binding":"ignore"}`, 6 * time.Second
	}
	r.MustRegister(Def{Name: "rewind-historical", Managed: true, Steps: []StepDef{
		{Name: "raw", JobType: "import"},
		{Name: "calibration", JobType: "calibrate", Rewind: rewindCalibration, InputJSON: `{"stage":"calibration"}`},
		{Name: "metrics", JobType: "compute", Rewind: rewindCalibration},
	}})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), p, job.WithEnqueueClock(clock)), r, WithClock(clock))
	run, err := o.StartManaged(ctx, "rewind-historical", uuid.NewString(), "", "rewind", `{"binding":"v1"}`)
	if err != nil {
		t.Fatal(err)
	}
	rawJob := run.Steps[0].JobID
	settleManagedForTest(t, s, o, run, job.StatusDone, `{"snapshot":"raw-data"}`)
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	settleManagedForTest(t, s, o, run, job.StatusFailed, "{}")
	if err := o.RetryManaged(ctx, run.RunID); err != nil {
		t.Fatal(err)
	}
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	staleCalibration := settleManagedForTest(t, s, o, run, job.StatusDone, `{"status":"superseded","reason":"data_changed"}`)
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	first := run.Steps[1].JobID
	rewound, err := s.Jobs().Get(ctx, first)
	if err != nil || run.Status != job.StatusRunning || run.CurrentStep != 1 || run.RewindGeneration != 1 ||
		run.RewindsSinceRetry != 1 || run.Steps[1].RetryGeneration != 1 || first == staleCalibration.ID ||
		rewound.IdempotencyKey == staleCalibration.IdempotencyKey || rewound.RewindGeneration != 1 ||
		rewound.InputJSON != `{"binding":"v1","request":true,"snapshot":"raw-data","stage":"calibration"}` {
		t.Fatalf("same-step rewind = %+v, job = %+v, err = %v", run, rewound, err)
	}
	if p.published(first) != 0 || rewound.AvailableAt == nil || !rewound.AvailableAt.Equal(now.Add(6*time.Second)) {
		t.Fatalf("same-step rewind ignored delay: %+v", rewound)
	}
	now = now.Add(6 * time.Second)
	if err := o.ReconcileManaged(ctx); err != nil || p.published(first) != 1 {
		t.Fatalf("delayed managed job not recovered: %v", err)
	}
	settleManagedForTest(t, s, o, run, job.StatusDone, `{"calibration_run_id":"stale-calibration"}`)
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	staleMetrics := settleManagedForTest(t, s, o, run, job.StatusDone, `{"status":"superseded","reason":"data_changed"}`)
	if err := o.OnJobCompleted(ctx, staleMetrics); err != nil {
		t.Fatal(err)
	}
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil || run.CurrentStep != 1 || run.RewindGeneration != 2 || run.RewindsSinceRetry != 2 ||
		run.Steps[0].JobID != rawJob || run.Steps[0].Status != job.StatusDone || run.Steps[1].JobID == first ||
		run.Steps[1].RetryGeneration != 1 || run.Steps[2].Status != job.StatusQueued || run.Steps[2].JobID != "" {
		t.Fatalf("earlier-step rewind or replay = %+v, %v", run, err)
	}
	second := run.Steps[1].JobID
	now = now.Add(6 * time.Second)
	settleManagedForTest(t, s, o, run, job.StatusDone, `{"calibration_run_id":"current-calibration"}`)
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := s.Jobs().Get(ctx, run.Steps[2].JobID)
	if err != nil || metrics.InputJSON != `{"binding":"v1","calibration_run_id":"current-calibration"}` {
		t.Fatalf("recomputed metrics input = %+v, %v", metrics, err)
	}
	settleManagedForTest(t, s, o, run, job.StatusDone, "{}")
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil || run.Status != job.StatusDone || run.Steps[0].JobID != rawJob || run.Steps[1].JobID != second {
		t.Fatalf("rewind completion = %+v, %v", run, err)
	}
	for _, id := range []string{staleCalibration.ID, first, staleMetrics.ID} {
		if _, err := s.Jobs().Get(ctx, id); err != nil {
			t.Fatalf("rewind removed previous job %s: %v", id, err)
		}
	}
}

func TestManagedPipelineExhaustsOnlyAutomaticRewindBudget(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	p := &managedTestPublisher{}
	r := NewRegistry()
	r.MustRegister(Def{Name: "rewind-budget", Managed: true, Steps: []StepDef{
		{Name: "calibration", JobType: "calibrate", Rewind: func(*job.Job) (string, string, time.Duration) {
			return "calibration", "", 0
		}},
	}})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), p), r)
	run, err := o.StartManaged(ctx, "rewind-budget", uuid.NewString(), "", "budget", "{}")
	if err != nil {
		t.Fatal(err)
	}
	for range maxManagedRewinds + 1 {
		settleManagedForTest(t, s, o, run, job.StatusDone, `{"status":"superseded"}`)
		run, err = s.Pipelines().Get(ctx, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if run.Status != job.StatusFailed || run.Reason != "rewind_limit" || run.Outcome == "superseded" ||
		run.Steps[0].RetryGeneration != 0 || run.RewindGeneration != maxManagedRewinds {
		t.Fatalf("exhausted rewind budget = %+v", run)
	}
	if err := o.RetryManaged(ctx, run.RunID); err != nil {
		t.Fatal(err)
	}
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil || run.Status != job.StatusRunning || run.RewindsSinceRetry != 0 || run.Steps[0].RetryGeneration != 1 {
		t.Fatalf("manual retry after rewind budget = %+v, %v", run, err)
	}
	settleManagedForTest(t, s, o, run, job.StatusDone, `{"status":"superseded"}`)
	run, err = s.Pipelines().Get(ctx, run.RunID)
	if err != nil || run.Status != job.StatusRunning || run.RewindsSinceRetry != 1 || run.RewindGeneration != maxManagedRewinds+1 {
		t.Fatalf("rewind after manual retry = %+v, %v", run, err)
	}
}

func TestManagedPipelineCountsActualHandlerRetries(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	p := &managedTestPublisher{}
	r := NewRegistry()
	r.MustRegister(Def{Name: "failure-counter", Managed: true, Steps: []StepDef{{Name: "load", JobType: "load"}}})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), p, job.WithEnqueueClock(clock)), r, WithClock(clock))
	run, err := o.StartManaged(ctx, "failure-counter", uuid.NewString(), "", "first", "{}")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	handlers := job.NewRegistry()
	handlers.MustRegister("load", func(context.Context, *job.Job, job.Heartbeat) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("provider rate limited")
		}
		return "{}", nil
	})
	d := job.NewDispatcher(s.Jobs(), handlers, p, o,
		job.RetryPolicy{MaxAttempts: 2, BaseBackoff: time.Minute, MaxBackoff: time.Minute}, job.WithClock(clock))
	message := job.Message{JobID: run.Steps[0].JobID}
	for range 2 {
		if err := d.Dispatch(ctx, message); err != nil {
			t.Fatal(err)
		}
	}
	count, err := s.ManagedPipelineFailureRetries(ctx, run.RunID)
	if err != nil || count != 1 || calls != 1 {
		t.Fatalf("actual failure count = %d, handler calls = %d, err = %v", count, calls, err)
	}
	now = now.Add(time.Minute)
	if err := d.Dispatch(ctx, message); err != nil {
		t.Fatal(err)
	}
	count, err = s.ManagedPipelineFailureRetries(ctx, run.RunID)
	if err != nil || count != 1 || calls != 2 {
		t.Fatalf("count after success = %d, handler calls = %d, err = %v", count, calls, err)
	}
}

func settleManagedForTest(t *testing.T, s *storage.Store, o *Orchestrator, run *job.PipelineRun, status job.Status, result string) *job.Job {
	t.Helper()
	ctx := t.Context()
	j, claimed, err := s.Jobs().Claim(ctx, run.Steps[run.CurrentStep].JobID, o.now())
	if err != nil || !claimed {
		t.Fatalf("claim current step: %v, %v", claimed, err)
	}
	from := job.StatusRunning
	j, err = s.Jobs().TransitionJob(ctx, j.ID, job.JobTransition{
		From: &from, To: status, ClaimAttempt: &j.Attempts, ResultJSON: &result,
	})
	if err != nil {
		t.Fatal(err)
	}
	if status == job.StatusDone {
		err = o.OnJobCompleted(ctx, j)
	} else {
		err = o.OnJobFailed(ctx, j)
	}
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestManagedOnboardingRetryChecksLockedBinding(t *testing.T) {
	s := managedMySQL(t)
	ctx := t.Context()
	if err := s.AutoMigrateWatch(ctx); err != nil {
		t.Fatal(err)
	}
	pub := &managedTestPublisher{}
	reg := NewRegistry()
	reg.MustRegister(Def{Name: storage.OnboardingInitialPipeline, Managed: true, Steps: []StepDef{
		{Name: "raw", JobType: "raw_sync"},
	}})
	o := New(s.Pipelines(), job.NewStoreEnqueuer(s.Jobs(), pub), reg)
	for _, rebind := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebind=%v", rebind), func(t *testing.T) {
			ctx := t.Context()
			uid := uuid.NewString()
			account := "watch-account-one"
			credential := &storage.ProviderCredential{
				UserID: uid, Provider: "coros", ProviderUserID: &account, UpdatedAt: time.Now().UTC(),
			}
			if err := s.SaveCredential(ctx, credential); err != nil {
				t.Fatal(err)
			}
			binding, err := s.GetWatchBinding(ctx, uid)
			if err != nil || binding == nil {
				t.Fatalf("watch binding = %+v, %v", binding, err)
			}
			input := fmt.Sprintf(`{"provider":"coros","binding_revision":%d}`, binding.Revision)
			run, err := o.StartManaged(ctx, storage.OnboardingInitialPipeline, uid, uid, "binding-retry", input)
			if err != nil {
				t.Fatal(err)
			}
			oldJob := settleManagedForTest(t, s, o, run, job.StatusFailed, "")
			retry := func(revision int64) error {
				return o.RetryManagedWithReservation(ctx, run.RunID, func(ctx context.Context, runID string, callback func(*job.PipelineRun, job.ManagedPipelineTx) (bool, error)) error {
					return s.MutateManagedOnboardingRetry(ctx, runID, uid, credential.Provider, revision, callback)
				})
			}
			if rebind {
				replacement := "watch-account-two"
				credential.ProviderUserID = &replacement
				if err := s.SaveCredential(ctx, credential); err != nil {
					t.Fatal(err)
				}
				if err := retry(binding.Revision); !errors.Is(err, storage.ErrOnboardingSyncStaleBinding) {
					t.Fatalf("stale request reserved retry: %v", err)
				}
				if err := retry(binding.Revision + 1); !errors.Is(err, storage.ErrOnboardingSyncStaleBinding) {
					t.Fatalf("current binding retried old run: %v", err)
				}
				current, err := s.Pipelines().Get(ctx, run.RunID)
				if err != nil || current.Status != job.StatusFailed || current.Steps[0].JobID != oldJob.ID ||
					current.Steps[0].RetryGeneration != 0 {
					t.Fatalf("stale retry mutated run: %+v, %v", current, err)
				}
				jobs, err := s.PipelineJobs(ctx, run.RunID, 0)
				if err != nil || len(jobs) != 1 {
					t.Fatalf("stale retry persisted a new job: %+v, %v", jobs, err)
				}
				return
			}
			if err := retry(binding.Revision); err != nil {
				t.Fatal(err)
			}
			current, err := s.Pipelines().Get(ctx, run.RunID)
			if err != nil || current.Status != job.StatusRunning || current.Steps[0].JobID == oldJob.ID ||
				current.Steps[0].RetryGeneration != 1 || pub.published(current.Steps[0].JobID) != 1 {
				t.Fatalf("valid retry did not reserve and publish: %+v, %v", current, err)
			}
		})
	}
}

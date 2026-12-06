package pipeline

import (
	"context"
	"errors"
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

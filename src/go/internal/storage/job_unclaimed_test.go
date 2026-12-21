package storage

import (
	"context"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
)

const unclaimedRollingInput = `{"request_id":"req-01","master_plan_id":"937f592a-9354-4ee4-8a5c-5b2593511001","as_of":"2030-01-12T12:00:00Z","scope":{"protocol":1,"kind":"block","origin":"chat","day":"2030-01-12","master_row_id":"row","master_revision":3,"start_week":2,"end_week":3,"earliest_date":"2030-01-13","week_starts":["2030-01-07","2030-01-14"],"targets":["2030-01-07","2030-01-14"],"omittable":["2030-01-07"]}}`

type unclaimedRow struct {
	id        string
	jobType   string
	status    job.Status
	attempts  int
	stage     string
	key       string
	input     string
	createdAt time.Time
	heartbeat *time.Time
}

func seedUnclaimedRows(t *testing.T, store *Store, userID string, rows []unclaimedRow) {
	t.Helper()
	for _, row := range rows {
		jobType := row.jobType
		if jobType == "" {
			jobType = job.RollingJobType
		}
		input := row.input
		if input == "" {
			input = unclaimedRollingInput
		}
		createdAt := row.createdAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC().Add(-time.Hour)
		}
		err := store.Jobs().Create(context.Background(), &job.Job{
			ID: row.id, UserID: userID, Type: jobType, Status: row.status, Attempts: row.attempts, Stage: row.stage,
			InputJSON: input, IdempotencyKey: row.key, HeartbeatAt: row.heartbeat, CreatedAt: createdAt, UpdatedAt: createdAt,
		})
		if err != nil {
			t.Fatalf("seed %s: %v", row.id, err)
		}
	}
}

func unclaimedJobState(t *testing.T, store *Store, id string) *job.Job {
	t.Helper()
	stored, err := store.Jobs().Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return stored
}

func TestFailUnclaimedQueuedJobsClosesOnlyUnpublishedScopedRequests(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	userID := "unclaimed-jobs-user"
	cleanupJobs(t, store, userID)
	defer cleanupJobs(t, store, userID)

	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.Add(-30 * time.Minute)
	legacy := `{"request_id":"req-01","master_plan_id":"937f592a-9354-4ee4-8a5c-5b2593511001"}`
	futureProtocol := `{"request_id":"req-01","scope":{"protocol":2,"kind":"block"}}`
	seedUnclaimedRows(t, store, userID, []unclaimedRow{
		{id: "ru-publishing", status: job.StatusQueued, stage: "publishing", key: "rolling:u:m:7:20300101", createdAt: old},
		{id: "ru-published", status: job.StatusQueued, stage: job.StagePublished, key: "rolling:u:m:7:20300112", createdAt: old},
		{id: "ru-unpublished", status: job.StatusQueued, key: "rolling:u:m:7:20300113", createdAt: old},
		{id: "ru-recent", status: job.StatusQueued, key: "rolling:u:m:7:20300114", createdAt: now.Add(-time.Minute)},
		{id: "ru-retry", status: job.StatusQueued, key: "rolling:u:m:7:20300115:retry", createdAt: old},
		{id: "ru-legacy", status: job.StatusQueued, key: "rolling:u:m:7:20300116", input: legacy, createdAt: old},
		{id: "ru-protocol", status: job.StatusQueued, key: "rolling:u:m:7:20300117", input: futureProtocol, createdAt: old},
		{id: "ru-running", status: job.StatusRunning, attempts: 1, key: "rolling:u:m:7:20300118", heartbeat: &old, createdAt: old},
		{id: "ru-backoff", status: job.StatusQueued, attempts: 1, stage: "planning_phases", key: "rolling:u:m:7:20300119", createdAt: old},
		{id: "ru-heartbeat", status: job.StatusQueued, key: "rolling:u:m:7:20300120", heartbeat: &old, createdAt: old},
		{id: "ru-other-type", jobType: "generate_master_plan", status: job.StatusQueued, key: "rolling:u:m:7:20300121", createdAt: old},
	})

	count, err := store.FailUnclaimedQueuedJobs(ctx, now.Add(-15*time.Minute), now, job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, job.IsClosableRollingRequest)
	if err != nil {
		t.Fatalf("fail unclaimed: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	closed := unclaimedJobState(t, store, "ru-unpublished")
	if closed.Status != job.StatusFailed || closed.ErrorCode != job.RollingQueueUnclaimedCode || closed.CompletedAt == nil {
		t.Fatalf("closed row = %+v", closed)
	}
	for _, id := range []string{"ru-publishing", "ru-published", "ru-recent", "ru-retry", "ru-legacy", "ru-protocol", "ru-backoff", "ru-heartbeat", "ru-other-type"} {
		if kept := unclaimedJobState(t, store, id); kept.Status != job.StatusQueued || kept.ErrorCode != "" {
			t.Fatalf("%s after = %+v, want still queued without error", id, kept)
		}
	}
	if running := unclaimedJobState(t, store, "ru-running"); running.Status != job.StatusRunning {
		t.Fatalf("running row after = %+v", running)
	}
	if again, err := store.FailUnclaimedQueuedJobs(ctx, now.Add(-15*time.Minute), now, job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, job.IsClosableRollingRequest); err != nil || again != 0 {
		t.Fatalf("second sweep closed %d rows err=%v", again, err)
	}
}

func TestFailUnclaimedQueuedJobsRespectsTypeScopeAndMissingPredicate(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	userID := "unclaimed-scope-user"
	cleanupJobs(t, store, userID)
	defer cleanupJobs(t, store, userID)

	now := time.Now().UTC().Truncate(time.Millisecond)
	olderThan := now.Add(-15 * time.Minute)
	seedUnclaimedRows(t, store, userID, []unclaimedRow{{id: "su-scoped", status: job.StatusQueued, key: "rolling:u:m:7:20300112"}})

	if count, err := store.FailUnclaimedQueuedJobs(ctx, olderThan, now, job.RollingQueueUnclaimedCode,
		[]string{"generate_master_plan"}, job.IsClosableRollingRequest); err != nil || count != 0 {
		t.Fatalf("out-of-scope types closed %d rows err=%v", count, err)
	}
	if count, err := store.FailUnclaimedQueuedJobs(ctx, olderThan, now, job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, nil); err != nil || count != 0 {
		t.Fatalf("missing predicate closed %d rows err=%v", count, err)
	}
	if kept := unclaimedJobState(t, store, "su-scoped"); kept.Status != job.StatusQueued {
		t.Fatalf("scoped row after = %+v", kept)
	}
	if count, err := store.FailUnclaimedQueuedJobs(ctx, olderThan, now, job.RollingQueueUnclaimedCode, nil, job.IsClosableRollingRequest); err != nil || count != 1 {
		t.Fatalf("unscoped type filter closed %d rows err=%v", count, err)
	}
}

func TestFailUnclaimedQueuedJobsKeepsRowClaimedDuringSweep(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	userID := "unclaimed-race-user"
	cleanupJobs(t, store, userID)
	defer cleanupJobs(t, store, userID)

	now := time.Now().UTC().Truncate(time.Millisecond)
	seedUnclaimedRows(t, store, userID, []unclaimedRow{{id: "rr-claim", status: job.StatusQueued, key: "rolling:u:m:7:20300112"}})
	claimed := false
	count, err := store.FailUnclaimedQueuedJobs(ctx, now.Add(-15*time.Minute), now, job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, func(candidate *job.Job) bool {
			if !job.IsClosableRollingRequest(candidate) {
				return false
			}
			won, ok, claimErr := store.Jobs().Claim(ctx, candidate.ID, now)
			if claimErr != nil || !ok || won == nil {
				t.Fatalf("racing claim failed: ok=%v err=%v", ok, claimErr)
			}
			claimed = true
			return true
		})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if !claimed || count != 0 {
		t.Fatalf("claimed=%v count=%d, want the claimed row kept", claimed, count)
	}
	if survivor := unclaimedJobState(t, store, "rr-claim"); survivor.Status != job.StatusRunning || survivor.Attempts != 1 || survivor.ErrorCode != "" {
		t.Fatalf("claimed row after = %+v, want still running", survivor)
	}
}

func TestFailUnclaimedQueuedJobsKeepsRowMarkedPublishedDuringSweep(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	userID := "unclaimed-marker-user"
	cleanupJobs(t, store, userID)
	defer cleanupJobs(t, store, userID)

	now := time.Now().UTC().Truncate(time.Millisecond)
	seedUnclaimedRows(t, store, userID, []unclaimedRow{{id: "rm-marker", status: job.StatusQueued, key: "rolling:u:m:7:20300114"}})
	published := job.StagePublished
	marked := false
	count, err := store.FailUnclaimedQueuedJobs(ctx, now.Add(-15*time.Minute), now, job.RollingQueueUnclaimedCode,
		[]string{job.RollingJobType}, func(candidate *job.Job) bool {
			if !job.IsClosableRollingRequest(candidate) {
				return false
			}
			if _, transitionErr := store.TransitionJob(ctx, candidate.ID, job.JobTransition{
				From: ptr(job.StatusQueued), To: job.StatusQueued, Stage: &published,
			}); transitionErr != nil {
				t.Fatalf("racing marker failed: %v", transitionErr)
			}
			marked = true
			return true
		})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if !marked || count != 0 {
		t.Fatalf("marked=%v count=%d, want the marked row kept", marked, count)
	}
	if survivor := unclaimedJobState(t, store, "rm-marker"); survivor.Status != job.StatusQueued || survivor.Stage != job.StagePublished {
		t.Fatalf("marked row after = %+v, want still queued and published", survivor)
	}
	won, ok, err := store.Jobs().Claim(ctx, "rm-marker", now)
	if err != nil || !ok || won == nil || won.Status != job.StatusRunning {
		t.Fatalf("a published row must stay claimable: ok=%v err=%v row=%+v", ok, err, won)
	}
}

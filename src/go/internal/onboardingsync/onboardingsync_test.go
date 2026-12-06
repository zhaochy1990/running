package onboardingsync

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

// memPublisher is the broker stand-in: it records published pointers so the
// suite can assert exactly-one dispatch per generation. The durable job row —
// the piece crash recovery actually depends on — stays real (MySQL).
type memPublisher struct {
	mu   sync.Mutex
	sent []string
}

func (p *memPublisher) PublishWork(_ context.Context, m job.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m.JobID)
	return nil
}
func (p *memPublisher) PublishRetry(_ context.Context, m job.Message, _ time.Duration) error {
	return p.PublishWork(context.Background(), m)
}
func (p *memPublisher) PublishPoison(_ context.Context, m job.Message) error { return nil }
func (p *memPublisher) count() int                                           { p.mu.Lock(); defer p.mu.Unlock(); return len(p.sent) }

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN to run onboarding sync integration tests")
	}
	return dsn
}

func findItem(items []*storage.OnboardingSyncWorkItem, kind string) *storage.OnboardingSyncWorkItem {
	for _, it := range items {
		if it.Kind == kind {
			return it
		}
	}
	return nil
}

func openOnboardingStore(t *testing.T) *storage.Store {
	t.Helper()
	st, err := storage.Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()
	for _, migrate := range []func(context.Context) error{
		st.AutoMigrate,
		st.AutoMigrateWatch,
		st.AutoMigrateOnboardingSync,
		st.AutoMigrateHistoricalRecompute,
		st.AutoMigrateHistoricalMetrics,
	} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

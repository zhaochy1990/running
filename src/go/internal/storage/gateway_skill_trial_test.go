package storage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestGatewaySkillTrialCapabilityLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	if err := store.AutoMigrateGateway(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	trial := GatewaySkillTrial{
		ID: uuid.NewString(), TokenDigest: strings.Repeat("a", 64), ToolVersions: json.RawMessage(`{"recovery":1}`),
		StartedAt: now, ExpiresAt: now.Add(time.Minute),
	}
	if err := store.StartGatewaySkillTrial(ctx, trial); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Where("id = ?", trial.ID).Delete(&GatewaySkillTrial{}) })
	if _, err := store.ActiveGatewaySkillTrial(ctx, trial.ID, strings.Repeat("b", 64)); !errors.Is(err, ErrGatewayNotFound) {
		t.Fatalf("wrong credential returned %v", err)
	}

	const limit = 4
	var claims atomic.Int32
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			claimed, err := store.ClaimGatewaySkillTrialCall(ctx, trial.ID, trial.TokenDigest, limit)
			if err != nil {
				t.Errorf("claim trial call: %v", err)
				return
			}
			if claimed {
				claims.Add(1)
			}
		})
	}
	group.Wait()
	if actual := claims.Load(); actual != limit {
		t.Fatalf("%d calls claimed, want %d", actual, limit)
	}
	if err := store.FinishGatewaySkillTrial(ctx, trial.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActiveGatewaySkillTrial(ctx, trial.ID, trial.TokenDigest); !errors.Is(err, ErrGatewayNotFound) {
		t.Fatalf("finished trial returned %v", err)
	}
	expired := trial
	expired.ID, expired.ExpiresAt = uuid.NewString(), now.Add(-time.Second)
	if err := store.StartGatewaySkillTrial(ctx, expired); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.db.Where("id = ?", expired.ID).Delete(&GatewaySkillTrial{}) })
	if claimed, err := store.ClaimGatewaySkillTrialCall(ctx, expired.ID, expired.TokenDigest, limit); claimed || err != nil {
		t.Fatalf("expired trial claim: %t, %v", claimed, err)
	}
}

package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
)

func TestManagedOnboardingCredentialRefreshKeepsCurrentIdentity(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	if err := s.AutoMigrateWatch(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	uid := uuid.NewString()
	account, email := "original-account", "original-email"
	original := ProviderCredential{
		UserID: uid, Provider: "coros", ProviderUserID: &account, Email: &email,
		Secret: []byte("initial"), UpdatedAt: now,
	}
	if err := s.SaveCredential(ctx, &original); err != nil {
		t.Fatal(err)
	}
	binding, err := s.GetWatchBinding(ctx, uid)
	if err != nil || binding == nil {
		t.Fatalf("binding = %+v, %v", binding, err)
	}
	j := &job.Job{ID: uuid.NewString(), UserID: uid, Type: "managed_raw", Managed: true,
		Status: job.StatusQueued, CreatedAt: now, UpdatedAt: now}
	if err := s.Jobs().Create(ctx, j); err != nil {
		t.Fatal(err)
	}
	old, claimed, err := s.Jobs().Claim(ctx, j.ID, now)
	if err != nil || !claimed {
		t.Fatalf("claim = %+v, %v, %v", old, claimed, err)
	}
	oldCtx := WithManagedOnboardingWrite(ctx, old, binding.Revision)
	region, otherEmail := "eu", "refresh-must-not-replace-email"
	replacement := ProviderCredential{
		UserID: uid, Provider: "coros", Email: &otherEmail, Region: &region,
		Secret: []byte("renewed"), UpdatedAt: now.Add(time.Second),
	}
	if err := s.SaveCredential(oldCtx, &replacement); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetCredential(ctx, uid, "coros")
	if err != nil || stored == nil || stored.ProviderUserID == nil || *stored.ProviderUserID != account ||
		stored.Email == nil || *stored.Email != email || stored.Region == nil || *stored.Region != region ||
		string(stored.Secret) != "renewed" {
		t.Fatalf("valid refresh changed identity or failed to replace token: %+v, %v", stored, err)
	}
	otherAccount := "other-account"
	replacement.ProviderUserID = &otherAccount
	if err := s.SaveCredential(oldCtx, &replacement); !errors.Is(err, ErrOnboardingSyncStaleBinding) {
		t.Fatalf("managed refresh can switch account: %v", err)
	}
	replacement.ProviderUserID = &account

	from := job.StatusRunning
	if _, err := s.Jobs().TransitionJob(ctx, old.ID, job.JobTransition{
		From: &from, To: job.StatusQueued, ClaimAttempt: &old.Attempts,
	}); err != nil {
		t.Fatal(err)
	}
	current, claimed, err := s.Jobs().Claim(ctx, j.ID, now.Add(time.Second))
	if err != nil || !claimed {
		t.Fatalf("takeover = %+v, %v, %v", current, claimed, err)
	}
	replacement.Secret = []byte("late")
	if err := s.SaveCredential(oldCtx, &replacement); !errors.Is(err, job.ErrStateChanged) {
		t.Fatalf("expired claim was allowed to refresh: %v", err)
	}
	currentCtx := WithManagedOnboardingWrite(ctx, current, binding.Revision)

	interactive := original
	interactive.ProviderUserID = &otherAccount
	interactive.Secret = []byte("new binding")
	if err := s.SaveCredential(ctx, &interactive); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCredential(currentCtx, &replacement); !errors.Is(err, ErrOnboardingSyncStaleBinding) {
		t.Fatalf("active claim was allowed to restore old binding: %v", err)
	}
	stored, err = s.GetCredential(ctx, uid, "coros")
	if err != nil || stored == nil || stored.ProviderUserID == nil || *stored.ProviderUserID != otherAccount ||
		string(stored.Secret) != "new binding" {
		t.Fatalf("stale refresh changed new credential: %+v, %v", stored, err)
	}
	if err := s.DeleteCredential(ctx, uid, "coros"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCredential(currentCtx, &replacement); !errors.Is(err, ErrOnboardingSyncStaleBinding) {
		t.Fatalf("active claim was allowed to resurrect removed credential: %v", err)
	}
	stored, err = s.GetCredential(ctx, uid, "coros")
	if err != nil || stored != nil {
		t.Fatalf("removed credential was resurrected: %+v, %v", stored, err)
	}
}

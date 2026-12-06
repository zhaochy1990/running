package storage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/job"
)

// migrateUsers ensures the user tables exist for the integration test (the
// shared openTestStore only migrates jobs/pipeline_runs).
func migrateUsers(t *testing.T, st *Store) {
	t.Helper()
	if err := st.AutoMigrateUsers(context.Background()); err != nil {
		t.Fatalf("automigrate users: %v", err)
	}
}

func migrateUserWatchTables(t *testing.T, st *Store) {
	t.Helper()
	migrateUsers(t, st)
	if err := st.AutoMigrateWatch(context.Background()); err != nil {
		t.Fatalf("automigrate watch: %v", err)
	}
}

func saveTestCredential(t *testing.T, st *Store, uid string) {
	t.Helper()
	if err := st.SaveCredential(context.Background(), &ProviderCredential{UserID: uid, Provider: "coros", Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("save credential: %v", err)
	}
}

func TestUserProfile_UpsertPreservesCreatedAt(t *testing.T) {
	st := openTestStore(t)
	migrateUsers(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if err := st.UpsertUserProfile(ctx, &UserProfile{
		UserID: uid, DisplayName: "Zhao", DOB: "1990-05-01", Sex: "male", HeightCm: 178, WeightKg: 70,
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	first, err := st.GetUserProfile(ctx, uid)
	if err != nil || first == nil {
		t.Fatalf("get after insert: %v (nil=%v)", err, first == nil)
	}
	created := first.CreatedAt

	// Update the value columns; created_at must survive.
	if err := st.UpsertUserProfile(ctx, &UserProfile{
		UserID: uid, DisplayName: "Zhao Updated", DOB: "1990-05-02", Sex: "male", HeightCm: 179, WeightKg: 71,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	second, err := st.GetUserProfile(ctx, uid)
	if err != nil || second == nil {
		t.Fatalf("get after update: %v", err)
	}
	if second.DisplayName != "Zhao Updated" || second.WeightKg != 71 {
		t.Errorf("values not updated: %+v", second)
	}
	if !second.CreatedAt.Equal(created) {
		t.Errorf("created_at not preserved: got %v want %v", second.CreatedAt, created)
	}
}

func TestUserProfile_PatchSelectiveUpdate(t *testing.T) {
	st := openTestStore(t)
	migrateUsers(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if err := st.UpsertUserProfile(ctx, &UserProfile{
		UserID: uid, DisplayName: "Zhao", DOB: "1990-05-01", Sex: "male", HeightCm: 178, WeightKg: 70,
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	first, err := st.GetUserProfile(ctx, uid)
	if err != nil || first == nil {
		t.Fatalf("get after insert: %v (nil=%v)", err, first == nil)
	}

	name := "New Name"
	weight := 69.5
	updated, err := st.PatchUserProfile(ctx, uid, UserProfilePatch{DisplayName: &name, WeightKg: &weight})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if updated == nil {
		t.Fatal("patch returned nil profile")
	}
	if updated.DisplayName != name || updated.WeightKg != weight {
		t.Errorf("patched values = %+v", updated)
	}
	if updated.DOB != first.DOB || updated.Sex != first.Sex || updated.HeightCm != first.HeightCm {
		t.Errorf("omitted values changed: before=%+v after=%+v", first, updated)
	}
	if !updated.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("created_at changed: got %v want %v", updated.CreatedAt, first.CreatedAt)
	}
}

func TestUserProfile_PatchEmptyReadsWithoutUpdating(t *testing.T) {
	st := openTestStore(t)
	migrateUsers(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if err := st.UpsertUserProfile(ctx, &UserProfile{
		UserID: uid, DisplayName: "Zhao", DOB: "1990-05-01", Sex: "male", HeightCm: 178, WeightKg: 70,
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	first, err := st.GetUserProfile(ctx, uid)
	if err != nil || first == nil {
		t.Fatalf("get after insert: %v (nil=%v)", err, first == nil)
	}

	got, err := st.PatchUserProfile(ctx, uid, UserProfilePatch{})
	if err != nil || got == nil {
		t.Fatalf("empty patch: %v (nil=%v)", err, got == nil)
	}
	if !got.UpdatedAt.Equal(first.UpdatedAt) {
		t.Errorf("empty patch changed updated_at: got %v want %v", got.UpdatedAt, first.UpdatedAt)
	}
}

func TestUserProfile_PatchMissingDoesNotInsert(t *testing.T) {
	st := openTestStore(t)
	migrateUsers(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	name := "First"

	got, err := st.PatchUserProfile(ctx, uid, UserProfilePatch{DisplayName: &name})
	if err != nil {
		t.Fatalf("patch absent profile: %v", err)
	}
	if got != nil {
		t.Fatalf("patch absent profile = %+v, want nil", got)
	}
	if profile, err := st.GetUserProfile(ctx, uid); err != nil || profile != nil {
		t.Errorf("absent patch inserted row: got %v, %v", profile, err)
	}
}

func TestUserOnboarding_FlagIsolation(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	saveTestCredential(t, st, uid)

	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil {
		t.Fatalf("get onboarding: %v", err)
	}
	// SetProfileReady must not have clobbered watch_ready.
	if !o.WatchReady || !o.ProfileReady {
		t.Errorf("flags = %+v, want both true", o)
	}
	if o.CompletedAt != nil {
		t.Errorf("completed_at = %v, want nil (sync port not implemented)", o.CompletedAt)
	}
}

func TestUser_AbsentReturnsNil(t *testing.T) {
	st := openTestStore(t)
	migrateUsers(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if p, err := st.GetUserProfile(ctx, uid); err != nil || p != nil {
		t.Errorf("absent profile: got %v, %v; want nil, nil", p, err)
	}
	if o, err := st.GetUserOnboarding(ctx, uid); err != nil || o != nil {
		t.Errorf("absent onboarding: got %v, %v; want nil, nil", o, err)
	}
}

func TestUserOnboarding_FinalizeRequiresProfileOnly(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	saveTestCredential(t, st, uid)

	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || wrote {
		t.Fatalf("finalize without profile: wrote=%v err=%v", wrote, err)
	}
	// A connected watch alone must not complete onboarding: readiness is
	// profile-derived (ADR 0013).
	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || wrote {
		t.Fatalf("finalize with a watch but no profile: wrote=%v err=%v", wrote, err)
	}
	// The profile alone does — no watch binding and no pipeline run required.
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || !wrote {
		t.Fatalf("finalize with profile: wrote=%v err=%v", wrote, err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || wrote {
		t.Fatalf("repeat finalization: wrote=%v err=%v", wrote, err)
	}
	// Disconnecting the watch must not undo an earned completion.
	if err := st.DisconnectWatch(ctx, uid, "coros"); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if o, err := st.GetUserOnboarding(ctx, uid); err != nil || o == nil || o.CompletedAt == nil {
		t.Fatalf("disconnect cleared completion: %+v, err=%v", o, err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || wrote {
		t.Fatalf("finalize after disconnect: wrote=%v err=%v", wrote, err)
	}
}

func TestUserOnboarding_SetWatchReadyRequiresCredential(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if err := st.SetWatchReady(ctx, uid); !errors.Is(err, ErrNoProviderCredential) {
		t.Fatalf("set watch_ready without credential = %v, want ErrNoProviderCredential", err)
	}
	// The rejected transition returns inside the transaction, so the default
	// row ensureLockedUserOnboarding just created is rolled back. Absent row
	// and watch_ready=false are the same all-false state (GetUserOnboarding
	// contract: nil row means the caller renders the default).
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || (o != nil && o.WatchReady) {
		t.Fatalf("missing credential must leave readiness false: %+v, err=%v", o, err)
	}

	if err := st.SaveCredential(ctx, &ProviderCredential{UserID: uid, Provider: "coros", Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("save credential: %v", err)
	}
	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready with credential: %v", err)
	}
	o, err = st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil || !o.WatchReady {
		t.Fatalf("credential must allow readiness: %+v, err=%v", o, err)
	}
}

func TestUserOnboarding_DisconnectWatchCreatesMissingOnboardingRow(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	if err := st.SaveCredential(ctx, &ProviderCredential{UserID: uid, Provider: "coros", Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("save credential: %v", err)
	}
	if err := st.DisconnectWatch(ctx, uid, "coros"); err != nil {
		t.Fatalf("disconnect credential without onboarding row: %v", err)
	}
	if cred, err := st.GetCredential(ctx, uid, "coros"); err != nil || cred != nil {
		t.Fatalf("credential = %+v, err=%v; want removed", cred, err)
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil || o.WatchReady || o.ProfileReady || o.OnboardingRunID != nil || o.CompletedAt != nil {
		t.Fatalf("created default onboarding state = %+v, err=%v", o, err)
	}
}

func TestUserOnboarding_ConcurrentReadyAndDisconnectPreserveCredentialInvariant(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()

	saveTestCredential(t, st, uid)
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- st.SetWatchReady(ctx, uid)
	}()
	go func() {
		<-start
		errs <- st.DisconnectWatch(ctx, uid, "coros")
	}()
	close(start)

	var sawMissingCredential bool
	for range 2 {
		err := <-errs
		if errors.Is(err, ErrNoProviderCredential) {
			sawMissingCredential = true
			continue
		}
		if err != nil {
			t.Fatalf("concurrent ready/disconnect: %v", err)
		}
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil {
		t.Fatalf("get onboarding: %+v, err=%v", o, err)
	}
	var credentialCount int64
	if err := st.db.WithContext(ctx).Model(&ProviderCredential{}).Where("user_id = ?", uid).Count(&credentialCount).Error; err != nil {
		t.Fatalf("count credentials: %v", err)
	}
	if o.WatchReady && credentialCount == 0 {
		t.Fatalf("watch_ready requires a credential: %+v", o)
	}
	if credentialCount == 0 && !sawMissingCredential && o.WatchReady {
		t.Fatal("disconnect must not leave false readiness after deleting final credential")
	}
}

func TestUserOnboarding_DisconnectWatchClearsWatchStateOnly(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	email := "runner@example.com"

	if err := st.db.WithContext(ctx).Create(&ProviderCredential{UserID: uid, Provider: "coros", Email: &email, Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create credential: %v", err)
	}
	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || !wrote {
		t.Fatalf("finalize: wrote=%v err=%v", wrote, err)
	}

	if err := st.DisconnectWatch(ctx, uid, "coros"); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	if cred, err := st.GetCredential(ctx, uid, "coros"); err != nil || cred != nil {
		t.Fatalf("credential = %+v, err=%v; want removed", cred, err)
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil {
		t.Fatalf("get onboarding: %v", err)
	}
	// Watch state clears; profile and completion are profile-derived and survive.
	if o.WatchReady || !o.ProfileReady || o.CompletedAt == nil || o.OnboardingRunID != nil {
		t.Fatalf("disconnect onboarding state = %+v", o)
	}
}

func TestUserOnboarding_DisconnectOneOfTwoProvidersPreservesState(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	email := "runner@example.com"

	for _, provider := range []string{"coros", "garmin"} {
		if err := st.db.WithContext(ctx).Create(&ProviderCredential{UserID: uid, Provider: provider, Email: &email, Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}).Error; err != nil {
			t.Fatalf("create %s credential: %v", provider, err)
		}
	}
	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || !wrote {
		t.Fatalf("finalize: wrote=%v err=%v", wrote, err)
	}

	if err := st.DisconnectWatch(ctx, uid, "coros"); err != nil {
		t.Fatalf("disconnect coros: %v", err)
	}
	if cred, err := st.GetCredential(ctx, uid, "coros"); err != nil || cred != nil {
		t.Fatalf("coros credential = %+v, err=%v; want removed", cred, err)
	}
	if cred, err := st.GetCredential(ctx, uid, "garmin"); err != nil || cred == nil {
		t.Fatalf("garmin credential = %+v, err=%v; want retained", cred, err)
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil || !o.WatchReady || o.CompletedAt == nil || o.OnboardingRunID != nil {
		t.Fatalf("remaining provider must preserve onboarding state: %+v, err=%v", o, err)
	}
}

func TestUserOnboarding_ConcurrentDisconnectsClearLastCredentialState(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	email := "runner@example.com"
	for _, provider := range []string{"coros", "garmin"} {
		if err := st.db.WithContext(ctx).Create(&ProviderCredential{UserID: uid, Provider: provider, Email: &email, Secret: []byte("secret"), UpdatedAt: time.Now().UTC()}).Error; err != nil {
			t.Fatalf("create %s credential: %v", provider, err)
		}
	}
	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	if wrote, err := st.FinalizeOnboardingRun(ctx, uid); err != nil || !wrote {
		t.Fatalf("finalize: wrote=%v err=%v", wrote, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, provider := range []string{"coros", "garmin"} {
		wg.Add(1)
		go func(provider string) {
			defer wg.Done()
			errs <- st.DisconnectWatch(ctx, uid, provider)
		}(provider)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent disconnect: %v", err)
		}
	}
	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil || o.WatchReady || o.OnboardingRunID != nil || o.CompletedAt == nil {
		t.Fatalf("onboarding state after last disconnect = %+v, err=%v; want watch state cleared, completion kept", o, err)
	}
	for _, provider := range []string{"coros", "garmin"} {
		if cred, err := st.GetCredential(ctx, uid, provider); err != nil || cred != nil {
			t.Fatalf("%s credential = %+v, err=%v; want removed", provider, cred, err)
		}
	}
}

func TestUserOnboarding_ClearWatchReady(t *testing.T) {
	st := openTestStore(t)
	migrateUserWatchTables(t, st)
	ctx := context.Background()
	uid := uuid.NewString()
	saveTestCredential(t, st, uid)

	if err := st.SetWatchReady(ctx, uid); err != nil {
		t.Fatalf("set watch_ready: %v", err)
	}
	if err := st.SetProfileReady(ctx, uid); err != nil {
		t.Fatalf("set profile_ready: %v", err)
	}
	// Stamp completed_at directly (there is no setter yet) to prove disconnect
	// leaves the onboarding gate untouched.
	now := time.Now().UTC()
	if err := st.db.WithContext(ctx).Model(&UserOnboarding{}).
		Where("user_id = ?", uid).Update("completed_at", now).Error; err != nil {
		t.Fatalf("stamp completed_at: %v", err)
	}

	if err := st.ClearWatchReady(ctx, uid); err != nil {
		t.Fatalf("clear watch_ready: %v", err)
	}

	o, err := st.GetUserOnboarding(ctx, uid)
	if err != nil || o == nil {
		t.Fatalf("get onboarding: %v", err)
	}
	if o.WatchReady {
		t.Errorf("watch_ready = true, want false after ClearWatchReady")
	}
	if !o.ProfileReady {
		t.Errorf("profile_ready must be preserved on disconnect")
	}
	if o.CompletedAt == nil {
		t.Errorf("completed_at must be left untouched on disconnect (ADR 0018)")
	}
}

func TestDeleteUserData_RemovesOwnedRowsAndPreservesOtherUsers(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	for _, migrate := range []func(context.Context) error{
		st.AutoMigrateWatch, // includes the onboarding-compute models
		st.AutoMigrateUsers,
		st.AutoMigrateGoals,
		st.AutoMigrateMasterPlan,
		st.AutoMigrateWeeklyPlan,
		st.AutoMigrateWeeklyFeedback,
		st.AutoMigrateBodyComposition,
		st.AutoMigrateTeamLikes,
		st.AutoMigrateScheduledWorkout,
		st.AutoMigrateRaceFavorites,
		st.AutoMigrateRacePlans,
		st.AutoMigrateRaceStrategies,
		st.AutoMigrateUserCustomRaces,
		st.AutoMigrateHomeCity,
		st.AutoMigratePlanAdjustment,
		st.AutoMigratePlanInjury,
	} {
		if err := migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}

	deletedUID, keptUID := uuid.NewString(), uuid.NewString()
	// keptUID's rows survive the sweep by design; remove them afterwards so a
	// run against the shared local database leaves nothing behind (devops#563).
	for _, table := range []string{"user_profile", "provider_credentials", "user_onboarding", "manual_strength_records"} {
		addUserTableCleanup(t, st, table, deletedUID, keptUID)
	}
	t.Cleanup(func() {
		if err := st.db.Exec("DELETE FROM jobs WHERE user_id IN ? OR created_by IN ?",
			[]string{deletedUID, keptUID}, []string{deletedUID, keptUID}).Error; err != nil {
			t.Errorf("cleanup jobs: %v", err)
		}
	})
	savedIDs := make(map[string]string)
	for _, uid := range []string{deletedUID, keptUID} {
		if err := st.UpsertUserProfile(ctx, &UserProfile{UserID: uid, DisplayName: uid}); err != nil {
			t.Fatalf("seed profile: %v", err)
		}
		if err := st.SaveCredential(ctx, &ProviderCredential{UserID: uid, Provider: "coros", Secret: []byte("secret")}); err != nil {
			t.Fatalf("seed credential: %v", err)
		}
		if err := st.SetWatchReady(ctx, uid); err != nil {
			t.Fatalf("seed onboarding: %v", err)
		}
		now := time.Now().UTC()
		savedIDs[uid] = uuid.NewString()
		log := ManualStrengthWrite{
			MutationID: uuid.NewString(), StartedAt: now.Add(-time.Minute), Name: "力量训练",
			Actions: []ManualStrengthAction{{Name: "深蹲", Sets: []ManualStrengthSet{{LoadUnit: "kg", Quantity: 10, QuantityUnit: "reps"}}}},
		}
		if _, err := st.SaveManualStrength(ctx, uid, savedIDs[uid], log, now); err != nil {
			t.Fatalf("seed manual strength record: %v", err)
		}
		if err := st.Jobs().Create(ctx, &job.Job{
			ID: uuid.NewString(), UserID: uid, CreatedBy: uid, Type: "watch_sync",
			Status: job.StatusQueued, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed job: %v", err)
		}
	}

	if err := st.DeleteUserData(ctx, deletedUID); err != nil {
		t.Fatalf("DeleteUserData: %v", err)
	}
	if record, err := st.ManualStrengthByID(ctx, deletedUID, savedIDs[deletedUID]); err != nil || record != nil {
		t.Fatalf("manual strength record retained after deletion: %+v, %v", record, err)
	}
	now := time.Now().UTC()
	replayed := ManualStrengthWrite{
		MutationID: uuid.NewString(), StartedAt: now.Add(-time.Minute), Name: "试图重建记录",
		Actions: []ManualStrengthAction{{Name: "深蹲", Sets: []ManualStrengthSet{{LoadUnit: "kg", Quantity: 10, QuantityUnit: "reps"}}}},
	}
	if _, err := st.SaveManualStrength(ctx, deletedUID, uuid.NewString(), replayed, now); !errors.Is(err, ErrManualStrengthNotFound) {
		t.Fatalf("deleted account can recreate manual strength data: %v", err)
	}
	if record, err := st.ManualStrengthByID(ctx, keptUID, savedIDs[keptUID]); err != nil || record == nil {
		t.Fatalf("other user's strength record was removed: %+v, %v", record, err)
	}
	if profile, err := st.GetUserProfile(ctx, deletedUID); err != nil || profile != nil {
		t.Fatalf("deleted profile = %v, %v; want nil, nil", profile, err)
	}
	if provider, found, err := st.ProviderForUser(ctx, deletedUID); err != nil || found {
		t.Fatalf("deleted provider = %q, %v, %v; want absent", provider, found, err)
	}
	var deletedCredentials int64
	if err := st.db.Model(&ProviderCredential{}).Where("user_id = ?", deletedUID).Count(&deletedCredentials).Error; err != nil {
		t.Fatalf("count deleted credentials: %v", err)
	}
	if deletedCredentials != 0 {
		t.Fatalf("deleted user still has %d provider credentials", deletedCredentials)
	}
	var deletedJobs int64
	if err := st.db.Model(&jobModel{}).Where("user_id = ? OR created_by = ?", deletedUID, deletedUID).Count(&deletedJobs).Error; err != nil {
		t.Fatalf("count deleted jobs: %v", err)
	}
	if deletedJobs != 0 {
		t.Fatalf("deleted user still has %d jobs", deletedJobs)
	}
	if profile, err := st.GetUserProfile(ctx, keptUID); err != nil || profile == nil {
		t.Fatalf("other user's profile was removed: %v, %v", profile, err)
	}
}

type legacyOnboardingSessionFixture struct {
	SessionID       string    `gorm:"type:char(36);primaryKey"`
	UserID          string    `gorm:"type:char(36);not null"`
	Provider        string    `gorm:"type:varchar(32);not null"`
	BindingRevision int64     `gorm:"not null"`
	AnchorDay       string    `gorm:"type:char(10);not null"`
	AnchorAtUTC     time.Time `gorm:"column:anchor_at_utc;type:datetime(6);not null"`
	State           string    `gorm:"type:varchar(32);not null"`
	ShellReady      bool
	CreatedAt       time.Time `gorm:"type:datetime(6);not null"`
	UpdatedAt       time.Time `gorm:"type:datetime(6);not null"`
}

func (legacyOnboardingSessionFixture) TableName() string { return "onboarding_sync_sessions" }

type legacyOnboardingDispatchFixture struct {
	ID             int64  `gorm:"primaryKey"`
	SessionID      string `gorm:"type:char(36);not null"`
	Stage          string `gorm:"type:varchar(32);not null"`
	IdempotencyKey string `gorm:"type:varchar(191);not null"`
	Status         string `gorm:"type:varchar(16);not null"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (legacyOnboardingDispatchFixture) TableName() string { return "onboarding_sync_dispatches" }

// TestDeleteUserData_CoversSensitiveTables guards the tables the model list
// used to miss, including the two without a user_id column: body-composition
// segments (deleted via scan_id) and team_likes (deleted by owner/liker). The
// "user data table list" regression this protects against is a new user-owned
// table silently surviving account deletion.
func TestDeleteUserData_CoversSensitiveTables(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	for _, migrate := range []func(context.Context) error{
		st.AutoMigrateUsers,
		st.AutoMigrateWatch, // includes the onboarding-compute models
		st.AutoMigrateGoals,
		st.AutoMigrateMasterPlan,
		st.AutoMigrateWeeklyPlan,
		st.AutoMigrateBodyComposition,
		st.AutoMigrateWeeklyFeedback,
		st.AutoMigrateTeamLikes,
		st.AutoMigrateScheduledWorkout,
		st.AutoMigrateRaceFavorites,
		st.AutoMigrateRacePlans,
		st.AutoMigrateRaceStrategies,
		st.AutoMigrateUserCustomRaces,
		st.AutoMigrateHomeCity,
		st.AutoMigratePlanAdjustment,
		st.AutoMigratePlanInjury,
		st.AutoMigratePoints,
		st.AutoMigrateOnboardingSync,
	} {
		if err := migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}

	if err := st.db.AutoMigrate(&legacyOnboardingSessionFixture{}, &legacyOnboardingDispatchFixture{}); err != nil {
		t.Fatal(err)
	}

	deletedUID, keptUID := uuid.NewString(), uuid.NewString()
	// The sweep keeps keptUID's rows by design; remove them afterwards so a run
	// against the shared local database leaves nothing behind (devops#563).
	for _, table := range []string{
		"ability_snapshot", "activity_ability", "vo2max_pb", "activity_zones",
		"scheduled_workout", "weekly_feedback", "race_favorite", "race_plan",
		"pace_favorite",
		"user_home_city", "user_home_city_history", "user_body_composition_scan",
	} {
		addUserTableCleanup(t, st, table, deletedUID, keptUID)
	}
	addUserTableCleanup(t, st, "onboarding_sync_sessions", deletedUID, keptUID)
	addUserTableCleanup(t, st, "onboarding_recent_analysis", deletedUID, keptUID)
	addUserTableCleanup(t, st, "pipeline_runs", deletedUID, keptUID)
	onbSessions := map[string]string{}
	onbRuns := map[string]string{}
	t.Cleanup(func() {
		ids := make([]string, 0, len(onbSessions)+len(onbRuns))
		for _, owners := range []map[string]string{onbSessions, onbRuns} {
			for _, id := range owners {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return
		}
		for _, table := range []string{"onboarding_sync_dispatches", "onboarding_sync_work_items", "onboarding_sync_stage_coverage"} {
			if err := st.db.Exec("DELETE FROM "+table+" WHERE session_id IN ?", ids).Error; err != nil {
				t.Errorf("cleanup %s: %v", table, err)
			}
		}
	})

	t.Cleanup(func() {
		if err := st.db.Exec("DELETE FROM team_likes WHERE owner_user_id IN ? OR liker_user_id IN ?",
			[]string{deletedUID, keptUID}, []string{deletedUID, keptUID}).Error; err != nil {
			t.Errorf("cleanup team_likes: %v", err)
		}
	})
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.UpsertUserProfile(ctx, &UserProfile{UserID: deletedUID, DisplayName: "doomed"}); err != nil {
		t.Fatalf("seed profile: %v", err)
	}

	// Direct user_id tables.
	for _, uid := range []string{deletedUID, keptUID} {
		if err := st.db.Create(&AbilitySnapshot{UserID: uid, Date: "2026-01-01", Level: "total", Dimension: "aerobic", ComputedAt: now}).Error; err != nil {
			t.Fatalf("seed ability snapshot: %v", err)
		}
		if err := st.db.Create(&ActivityAbility{UserID: uid, LabelID: "act-" + uid, ComputedAt: now}).Error; err != nil {
			t.Fatalf("seed activity ability: %v", err)
		}
		if err := st.db.Create(&Vo2MaxPB{UserID: uid, RaceType: "5K", LabelID: "pb-" + uid, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed vo2max: %v", err)
		}
		if err := st.db.Create(&ActivityZone{UserID: uid, LabelID: "zone-" + uid, ZoneType: "hr", ZoneIndex: 1}).Error; err != nil {
			t.Fatalf("seed activity zone: %v", err)
		}
		if err := st.db.Create(&ScheduledWorkout{UserID: uid, Date: "2026-01-01", Kind: "run", Name: "easy", SpecJSON: "{}", Status: "draft", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed scheduled workout: %v", err)
		}
		if err := st.db.Create(&WeeklyFeedback{UserID: uid, WeekStart: "2026-01-05", ContentMD: "ok", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed weekly feedback: %v", err)
		}
		if err := st.db.Create(&RaceFavorite{UserID: uid, RaceEventID: 1, CreatedAt: now}).Error; err != nil {
			t.Fatalf("seed race favorite: %v", err)
		}
		if _, created, err := st.CreatePaceFavorite(ctx, uid, "5K", []byte(`{"mode":"time","distance":"5","time":"","pace":"5:00"}`)); err != nil || !created {
			t.Fatalf("seed pace favorite: created=%v, err=%v", created, err)
		}
		if err := st.db.Create(&RacePlan{UserID: uid, RaceEventID: 1, ItemType: "Marathon", State: "registered", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed race plan: %v", err)
		}
		if err := st.db.Create(&UserHomeCity{UserID: uid, City: "上海市", Confidence: "high", SecondaryJSON: "[]", ComputedAt: now, UpdatedAt: now}).Error; err != nil {
			t.Fatalf("seed home city: %v", err)
		}
		if err := st.db.Create(&UserHomeCityHistory{UserID: uid, ToCity: "上海市", Reason: HomeCityChangeNew, ComputedAt: now}).Error; err != nil {
			t.Fatalf("seed home city history: %v", err)
		}
	}

	for _, uid := range []string{deletedUID, keptUID} {
		sessID, runID := uuid.NewString(), uuid.NewString()
		onbSessions[uid], onbRuns[uid] = sessID, runID
		if err := st.db.Create(&legacyOnboardingSessionFixture{
			SessionID: sessID, UserID: uid, Provider: "coros", BindingRevision: 1,
			AnchorDay: "2026-01-01", AnchorAtUTC: now, State: "completed",
			ShellReady: true, CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed onboarding session: %v", err)
		}
		if err := st.db.Create(&legacyOnboardingDispatchFixture{
			SessionID: sessID, Stage: OnboardingSyncStageRecentRaw,
			IdempotencyKey: "onb-del-" + sessID, Status: "done", CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed onboarding dispatch: %v", err)
		}
		if err := st.Pipelines().Create(ctx, &job.PipelineRun{
			RunID: runID, UserID: uid, Name: OnboardingInitialPipeline, Managed: true,
			Status: job.StatusDone, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("seed onboarding pipeline: %v", err)
		}
		for _, ownerID := range []string{sessID, runID} {
			if err := st.db.Create(&OnboardingSyncWorkItem{
				SessionID: ownerID, Stage: OnboardingSyncStageRecentRaw,
				Kind: OnboardingSyncItemKindActivities, RangeFrom: "2025-10-04", RangeTo: "2026-01-01",
				Status: OnboardingSyncItemDone, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed onboarding work item: %v", err)
			}
			if err := st.db.Create(&OnboardingSyncStageCoverage{
				SessionID: ownerID, Stage: OnboardingSyncStageRecentRaw, Status: OnboardingSyncCoverageCompleted,
				TargetFrom: "2025-10-04", TargetTo: "2026-01-01", CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed onboarding coverage: %v", err)
			}
			if err := st.db.Create(&OnboardingRecentAnalysis{
				SessionID: ownerID, UserID: uid, AsOfDay: "2026-01-02", AnchorDay: "2026-01-01",
				InputFingerprint: strings.Repeat("a", 64), PolicyVersion: 1, PolicyRevision: 1,
				Status: OnboardingAnalysisStatusReady, ComputedAt: now, CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatalf("seed onboarding recent analysis: %v", err)
			}
		}
	}

	// Body-composition scan + segment (segment has scan_id, not user_id).
	scanIDs := map[string]string{}
	t.Cleanup(func() {
		for _, scanID := range scanIDs {
			if err := st.db.Exec("DELETE FROM user_body_composition_segment WHERE scan_id = ?", scanID).Error; err != nil {
				t.Errorf("cleanup body composition segments: %v", err)
			}
		}
	})
	for _, uid := range []string{deletedUID, keptUID} {
		scanID := uuid.NewString()
		scanIDs[uid] = scanID
		if err := st.db.Create(&BodyCompositionScanRecord{
			ID: scanID, UserID: uid, ScanDate: "2026-01-01", WeightKg: 70, BodyFatPct: 15,
			SmmKg: 32, FatMassKg: 10, VisceralFatLevel: 5, IngestedAt: now,
		}).Error; err != nil {
			t.Fatalf("seed scan: %v", err)
		}
		if err := st.db.Create(&BodyCompositionSegmentRecord{
			ID: uuid.NewString(), ScanID: scanID, Segment: "trunk", LeanMassKg: 25, FatMassKg: 5,
		}).Error; err != nil {
			t.Fatalf("seed segment: %v", err)
		}
	}

	// team_likes: one received by the deleted user, one given by them, and an
	// unrelated like between two other identities that must survive.
	likes := []TeamLike{
		{TeamID: "t1", OwnerUserID: deletedUID, LabelID: "a1", LikerUserID: keptUID, LikerDisplayName: "keeper", CreatedAt: now},
		{TeamID: "t1", OwnerUserID: keptUID, LabelID: "a2", LikerUserID: deletedUID, LikerDisplayName: "doomed", CreatedAt: now},
		{TeamID: "t1", OwnerUserID: keptUID, LabelID: "a3", LikerUserID: keptUID, LikerDisplayName: "keeper", CreatedAt: now},
	}
	for i := range likes {
		if err := st.db.Create(&likes[i]).Error; err != nil {
			t.Fatalf("seed like: %v", err)
		}
	}

	issuedAt := time.Now().UTC()
	invitation := func(uid string) (string, string) {
		t.Helper()
		code, err := st.IssueFriendInvitationCode(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := st.AcceptFriendInvitation(ctx, code, issuedAt)
		if err != nil || token == "" {
			t.Fatalf("accept invitation: %v", err)
		}
		return code, token
	}
	_, keptToken := invitation(keptUID)
	deletedCode, deletedToken := invitation(deletedUID)
	receipt := RegistrationReceipt{
		UserID: deletedUID, EventID: uuid.NewString(), RegisteredAt: issuedAt, InvitationToken: keptToken,
	}
	invited := RegistrationReceipt{
		UserID: uuid.NewString(), EventID: uuid.NewString(), RegisteredAt: issuedAt.Add(time.Minute), InvitationToken: deletedToken,
	}
	for _, item := range []RegistrationReceipt{receipt, invited} {
		if err := st.SettleRegistrationReceipt(ctx, item); err != nil {
			t.Fatalf("settle registration receipt: %v", err)
		}
	}
	watchCredential := ProviderCredential{UserID: deletedUID, Provider: "coros", Secret: []byte("credential"), UpdatedAt: now}
	if err := st.WatchLoginCredentials(nil).SaveCredential(ctx, &watchCredential); err != nil {
		t.Fatalf("settle first watch binding: %v", err)
	}
	if err := st.StartUserDataErasure(ctx, deletedUID); err != nil {
		t.Fatalf("revoke writes after identity deletion: %v", err)
	}
	duringErasure := RegistrationReceipt{
		UserID: uuid.NewString(), EventID: uuid.NewString(), RegisteredAt: time.Now().UTC(), InvitationToken: deletedToken,
	}
	if err := st.SettleRegistrationReceipt(ctx, duringErasure); err != nil {
		t.Fatalf("receipt during erasure: %v", err)
	}
	duringSummary, err := st.FriendInvitationSummary(ctx, deletedUID)
	if err != nil || duringSummary.Code != "" || duringSummary.SuccessfulInvites != 1 || duringSummary.RewardPoints != 10 {
		t.Fatalf("the erased identity must have no active code or new award: %+v, %v", duringSummary, err)
	}
	if err := st.DeleteUserData(ctx, deletedUID); err != nil {
		t.Fatalf("DeleteUserData: %v", err)
	}

	if err := st.SettleRegistrationReceipt(ctx, receipt); err != nil {
		t.Fatalf("acknowledge delayed receipt for erased account: %v", err)
	}
	if err := st.WatchLoginCredentials(nil).SaveCredential(ctx, &watchCredential); !errors.Is(err, errWatchBindingAccountErased) {
		t.Fatalf("delayed watch login for erased account: %v", err)
	}
	page, err := st.ListPointTransactions(ctx, deletedUID, "", 10)
	if err != nil || page.Balance != 0 || len(page.Items) != 0 {
		t.Fatalf("delayed receipt recreated points for erased account: %+v, %v", page, err)
	}

	count := func(model any, query string, args ...any) int64 {
		t.Helper()
		var n int64
		if err := st.db.Model(model).Where(query, args...).Count(&n).Error; err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if got := count(&FirstWatchBinding{}, "user_id = ?", deletedUID); got != 0 {
		t.Fatalf("first watch binding survived erasure: %d rows", got)
	}
	if got := count(&RegistrationReceipt{}, "user_id = ?", deletedUID); got != 0 {
		t.Fatalf("registration receipt survived erasure: %d rows", got)
	}

	if got := count(&friendInvitationAttribution{}, "user_id = ? OR inviter_user_id = ?", deletedUID, deletedUID); got != 0 {
		t.Fatalf("friend invitation relationship survived erasure: %d rows", got)
	}
	if valid, err := st.ValidateFriendInvitation(ctx, deletedCode); err != nil || valid {
		t.Fatalf("erased inviter's code remained valid: %t, %v", valid, err)
	}
	if _, err := st.IssueFriendInvitationCode(ctx, deletedUID); !errors.Is(err, ErrInvitationAccountErased) {
		t.Fatalf("erased inviter could issue a fresh code: %v", err)
	}
	if summary, err := st.FriendInvitationSummary(ctx, keptUID); err != nil || summary.SuccessfulInvites != 1 || summary.RewardPoints != 10 {
		t.Fatalf("surviving inviter's anonymous rewards: %+v, %v", summary, err)
	}
	for _, registeredAt := range []time.Time{issuedAt, time.Now().UTC()} {
		late := RegistrationReceipt{
			UserID: uuid.NewString(), EventID: uuid.NewString(), RegisteredAt: registeredAt, InvitationToken: deletedToken,
		}
		for range 2 {
			if err := st.SettleRegistrationReceipt(ctx, late); err != nil {
				t.Fatalf("settle with erased inviter: %v", err)
			}
		}
		page, err := st.ListPointTransactions(ctx, late.UserID, "", 10)
		if err != nil || page.Balance != 5 || len(page.Items) != 1 || page.Items[0].Type != PointTypeEarnRegister {
			t.Fatalf("registration reward after inviter erasure: %+v, %v", page, err)
		}
	}
	if got := count(&UserPoint{}, "user_id = ?", deletedUID); got != 0 {
		t.Fatalf("delayed invitation recreated the erased inviter's account: %d rows", got)
	}

	if n := count(&AbilitySnapshot{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("ability_snapshot rows survived: %d", n)
	}
	if n := count(&ActivityAbility{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("activity_ability rows survived: %d", n)
	}
	if n := count(&Vo2MaxPB{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("vo2max_pb rows survived: %d", n)
	}
	if n := count(&ActivityZone{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("activity_zones rows survived: %d", n)
	}
	if n := count(&ScheduledWorkout{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("scheduled_workout rows survived: %d", n)
	}
	if n := count(&WeeklyFeedback{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("weekly_feedback rows survived: %d", n)
	}
	if n := count(&RaceFavorite{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("race_favorite rows survived: %d", n)
	}
	if favorites, err := st.ListPaceFavorites(ctx, deletedUID); err != nil || len(favorites) != 0 {
		t.Fatalf("deleted user's pace favorites: %+v, err=%v", favorites, err)
	}
	if favorites, err := st.ListPaceFavorites(ctx, keptUID); err != nil || len(favorites) != 1 {
		t.Fatalf("other user's pace favorites: %+v, err=%v", favorites, err)
	}
	if _, _, err := st.CreatePaceFavorite(ctx, deletedUID, "5K", []byte(`{"mode":"time","distance":"5","time":"","pace":"5:00"}`)); !errors.Is(err, ErrPaceFavoriteAccountErased) {
		t.Fatalf("write after account erasure: %v", err)
	}
	if n := count(&RacePlan{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("race_plan rows survived: %d", n)
	}
	if n := count(&UserHomeCity{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("user_home_city rows survived: %d", n)
	}
	if n := count(&UserHomeCityHistory{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("user_home_city_history rows survived: %d", n)
	}
	if n := count(&BodyCompositionScanRecord{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("body composition scans survived: %d", n)
	}
	if n := count(&BodyCompositionSegmentRecord{}, "scan_id = ?", scanIDs[deletedUID]); n != 0 {
		t.Errorf("body composition segments survived: %d", n)
	}
	if n := count(&TeamLike{}, "owner_user_id = ? OR liker_user_id = ?", deletedUID, deletedUID); n != 0 {
		t.Errorf("team_likes rows survived: %d", n)
	}
	// The deleted user's first-sync onboarding rows are gone, including the
	// session-scoped children swept through the session subquery.
	if n := count(&legacyOnboardingSessionFixture{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("onboarding_sync_sessions rows survived: %d", n)
	}
	if n := count(&OnboardingRecentAnalysis{}, "user_id = ?", deletedUID); n != 0 {
		t.Errorf("onboarding_recent_analysis rows survived: %d", n)
	}
	if n := count(&legacyOnboardingDispatchFixture{}, "session_id = ?", onbSessions[deletedUID]); n != 0 {
		t.Errorf("onboarding_sync_dispatches rows survived: %d", n)
	}
	for _, ownerID := range []string{onbSessions[deletedUID], onbRuns[deletedUID]} {
		if n := count(&OnboardingSyncWorkItem{}, "session_id = ?", ownerID); n != 0 {
			t.Errorf("onboarding work items for %s = %d, want 0", ownerID, n)
		}
		if n := count(&OnboardingSyncStageCoverage{}, "session_id = ?", ownerID); n != 0 {
			t.Errorf("onboarding coverage for %s = %d, want 0", ownerID, n)
		}
	}
	if n := count(&pipelineRunModel{}, "run_id = ?", onbRuns[deletedUID]); n != 0 {
		t.Errorf("onboarding pipeline for %s = %d, want 0", deletedUID, n)
	}

	// The other user's rows must be untouched.
	if n := count(&AbilitySnapshot{}, "user_id = ?", keptUID); n != 1 {
		t.Errorf("other user's ability snapshots = %d, want 1", n)
	}
	if n := count(&BodyCompositionSegmentRecord{}, "scan_id = ?", scanIDs[keptUID]); n != 1 {
		t.Errorf("other user's segments = %d, want 1", n)
	}
	if n := count(&TeamLike{}, "owner_user_id = ? OR liker_user_id = ?", keptUID, keptUID); n != 1 {
		t.Errorf("other user's likes = %d, want 1 (likes involving the deleted user are removed)", n)
	}
	if n := count(&UserHomeCity{}, "user_id = ?", keptUID); n != 1 {
		t.Errorf("other user's home city = %d, want 1", n)
	}
	if n := count(&UserHomeCityHistory{}, "user_id = ?", keptUID); n != 1 {
		t.Errorf("other user's home city history = %d, want 1", n)
	}
	// The other user's onboarding rows are untouched.
	if n := count(&legacyOnboardingSessionFixture{}, "user_id = ?", keptUID); n != 1 {
		t.Errorf("other user's onboarding sessions = %d, want 1", n)
	}
	if n := count(&OnboardingRecentAnalysis{}, "user_id = ?", keptUID); n != 2 {
		t.Errorf("other user's onboarding analyses = %d, want 2", n)
	}
	if n := count(&legacyOnboardingDispatchFixture{}, "session_id = ?", onbSessions[keptUID]); n != 1 {
		t.Errorf("other user's onboarding dispatches = %d, want 1", n)
	}
	for _, ownerID := range []string{onbSessions[keptUID], onbRuns[keptUID]} {
		if n := count(&OnboardingSyncWorkItem{}, "session_id = ?", ownerID); n != 1 {
			t.Errorf("onboarding work items for %s = %d, want 1", ownerID, n)
		}
		if n := count(&OnboardingSyncStageCoverage{}, "session_id = ?", ownerID); n != 1 {
			t.Errorf("onboarding coverage for %s = %d, want 1", ownerID, n)
		}
	}
	if n := count(&pipelineRunModel{}, "run_id = ?", onbRuns[keptUID]); n != 1 {
		t.Errorf("onboarding pipeline for %s = %d, want 1", keptUID, n)
	}
}

// TestDeleteUserData_ErrorNamesTable pins the per-table error wrap: when one
// of the swept deletes fails, the message must name the table. The wrap used
// tx.Statement.Table, which is empty at the failure site, so errors read
// "delete user data from : ..." and the failing table was only findable in
// the wrapped MySQL error—if present at all (deadlock errors carry none).
func TestDeleteUserData_ErrorNamesTable(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	for _, migrate := range []func(context.Context) error{
		st.AutoMigrateWatch, // includes the onboarding-compute models
		st.AutoMigrateUsers,
		st.AutoMigrateGoals,
		st.AutoMigrateMasterPlan,
		st.AutoMigrateWeeklyPlan,
		st.AutoMigrateWeeklyFeedback,
		st.AutoMigrateBodyComposition,
		st.AutoMigrateTeamLikes,
		st.AutoMigrateScheduledWorkout,
		st.AutoMigrateRaceFavorites,
		st.AutoMigrateRacePlans,
		st.AutoMigrateRaceStrategies,
		st.AutoMigrateUserCustomRaces,
		st.AutoMigrateHomeCity,
	} {
		if err := migrate(ctx); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}

	// Drop one swept table so the per-table delete fails on it; every earlier
	// table in the sweep exists, so the wrap must point at exactly this one.
	// stashTable renames the shared database's real table aside and restores it
	// (rows included) afterwards (devops#563).
	stashTable(t, st, "user_home_city")

	// No rows needed: the missing table fails the DELETE regardless of the
	// affected-row count.
	err := st.DeleteUserData(ctx, uuid.NewString())
	if err == nil {
		t.Fatal("DeleteUserData should fail when a swept table is missing")
	}
	if !strings.Contains(err.Error(), "delete user data from user_home_city") {
		t.Fatalf("error does not name the failing table: %v", err)
	}
}

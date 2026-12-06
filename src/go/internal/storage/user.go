package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/tsstore"
)

// AutoMigrateUsers creates/updates the user_profile and user_onboarding tables
// (ADR 0013). Called by cmd/api at boot; the worker does not need these tables.
func (s *Store) AutoMigrateUsers(ctx context.Context) error {
	if err := s.db.WithContext(ctx).AutoMigrate(&UserProfile{}, &UserOnboarding{}, &InjuryRecord{}, &accountWriteFence{}, &PaceFavorite{}); err != nil {
		return fmt.Errorf("storage: automigrate users: %w", err)
	}
	return nil
}

// GetUserProfile returns the profile for userID, or (nil, nil) when none exists.
func (s *Store) GetUserProfile(ctx context.Context, userID string) (*UserProfile, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	var p UserProfile
	err = s.db.WithContext(ctx).Where("user_id = ?", uid).First(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// UpsertUserProfile inserts or updates the five core fields for a user, keyed on
// user_id. created_at is preserved on update; only the value columns + updated_at
// are overwritten.
func (s *Store) UpsertUserProfile(ctx context.Context, p *UserProfile) error {
	uid, err := canonicalUserID(p.UserID)
	if err != nil {
		return err
	}
	if p.RunningAgeRange == "" {
		p.RunningAgeRange = RunningAgeUnknown
	}
	if !ValidRunningAgeRange(p.RunningAgeRange) {
		return fmt.Errorf("storage: invalid running_age_range %q", p.RunningAgeRange)
	}
	p.UserID = uid
	p.UpdatedAt = time.Now().UTC()
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"display_name", "dob", "sex", "height_cm", "weight_kg", "running_age_range", "updated_at",
		}),
	}).Create(p).Error
}

// PatchUserProfile selectively updates an existing core profile and returns the
// persisted row. It never inserts a sparse profile: a missing user returns
// (nil, nil). The update and read run in one transaction so callers receive the
// values produced by this patch without overwriting omitted columns.
func (s *Store) PatchUserProfile(ctx context.Context, userID string, patch UserProfilePatch) (*UserProfile, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}

	updates := map[string]interface{}{}
	if patch.DisplayName != nil {
		updates["display_name"] = *patch.DisplayName
	}
	if patch.DOB != nil {
		updates["dob"] = *patch.DOB
	}
	if patch.Sex != nil {
		updates["sex"] = *patch.Sex
	}
	if patch.HeightCm != nil {
		updates["height_cm"] = *patch.HeightCm
	}
	if patch.WeightKg != nil {
		updates["weight_kg"] = *patch.WeightKg
	}
	if patch.RunningAgeRange != nil {
		if !ValidRunningAgeRange(*patch.RunningAgeRange) {
			return nil, fmt.Errorf("storage: invalid running_age_range %q", *patch.RunningAgeRange)
		}
		updates["running_age_range"] = *patch.RunningAgeRange
	}

	var result *UserProfile
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if len(updates) > 0 {
			updates["updated_at"] = time.Now().UTC()
			if err := tx.Model(&UserProfile{}).Where("user_id = ?", uid).Updates(updates).Error; err != nil {
				return err
			}
		}

		var profile UserProfile
		queryErr := tx.Where("user_id = ?", uid).First(&profile).Error
		if errors.Is(queryErr, gorm.ErrRecordNotFound) {
			return nil
		}
		if queryErr != nil {
			return queryErr
		}
		result = &profile
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetUserOnboarding returns the onboarding row for userID, or (nil, nil) when
// none exists (the caller renders the all-false default).
func (s *Store) GetUserOnboarding(ctx context.Context, userID string) (*UserOnboarding, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	var o UserOnboarding
	err = s.db.WithContext(ctx).Where("user_id = ?", uid).First(&o).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &o, nil
}

// ErrNoProviderCredential reports a readiness transition after the credential
// persistence boundary did not leave any provider credential for the user.
var ErrNoProviderCredential = errors.New("storage: no provider credential")

// SetWatchReady marks a successful provider login as connected. It serializes
// with DisconnectWatch on the user's onboarding row and verifies the provider
// credential inside that lock, so a late readiness write cannot recreate a
// watch_ready=true state after disconnect removed the final credential.
func (s *Store) SetWatchReady(ctx context.Context, userID string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := ensureLockedUserOnboarding(tx, uid, now); err != nil {
			return err
		}
		var credentials int64
		if err := tx.Model(&ProviderCredential{}).Where("user_id = ?", uid).Count(&credentials).Error; err != nil {
			return err
		}
		if credentials == 0 {
			return ErrNoProviderCredential
		}
		return markWatchReady(tx, uid, now)
	})
}

func markWatchReady(tx *gorm.DB, uid string, now time.Time) error {
	return tx.Model(&UserOnboarding{}).Where("user_id = ?", uid).Updates(map[string]interface{}{
		"watch_ready": true,
		"updated_at":  now,
	}).Error
}

// ClearWatchReady is the compatibility flag mutation used by non-atomic stores.
// The production disconnect path uses DisconnectWatch so credentials and all
// watch-dependent onboarding state change atomically.
func (s *Store) ClearWatchReady(ctx context.Context, userID string) error {
	return s.setOnboardingFlag(ctx, userID, "watch_ready", false)
}

// FinalizeOnboardingRun marks a user's onboarding complete. Readiness is
// profile-derived (ADR 0013): the write requires profile_ready and nothing else
// — neither a watch binding nor a pipeline run — so a client that collects the
// profile and skips the optional watch step still completes.
//
// The write deliberately does not require onboarding_run_id to be linked:
// generic full sync runs must never mutate onboarding state. The profile
// predicate makes a concurrent profile change win safely, and the
// completed_at IS NULL guard makes an existing completion idempotent. The
// returned boolean reports whether this call wrote the marker.
func (s *Store) FinalizeOnboardingRun(ctx context.Context, userID string) (bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	result := s.db.WithContext(ctx).Model(&UserOnboarding{}).
		Where("user_id = ? AND profile_ready = ? AND completed_at IS NULL", uid, true).
		Updates(map[string]interface{}{"completed_at": now, "updated_at": now})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// ensureLockedUserOnboarding creates a default row without clobbering existing
// flags, then locks it as the cross-replica per-user onboarding mutex.
func ensureLockedUserOnboarding(tx *gorm.DB, userID string, now time.Time) (*UserOnboarding, error) {
	if err := tx.Exec("INSERT IGNORE INTO user_onboarding (user_id, watch_ready, profile_ready, created_at, updated_at) VALUES (?, false, false, ?, ?)", userID, now, now).Error; err != nil {
		return nil, err
	}
	var onboarding UserOnboarding
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", userID).First(&onboarding).Error; err != nil {
		return nil, err
	}
	return &onboarding, nil
}

// DisconnectWatch atomically removes one provider credential. It clears
// watch_ready only when the user has no other provider credentials; dual-watch
// users remain connected through their remaining source. Synced watch data is
// retained, and so is onboarding completion: completed_at is profile-derived
// (ADR 0013), so unbinding a watch must not send an already-onboarded user back
// through onboarding.
func (s *Store) DisconnectWatch(ctx context.Context, userID, providerName string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The locked onboarding row is the per-user mutex shared with
		// SetWatchReady. Create it first because a credential may predate any
		// onboarding state (for example after an older login path).
		if _, err := ensureLockedUserOnboarding(tx, uid, now); err != nil {
			return err
		}
		if err := tx.Where("user_id = ? AND provider = ?", uid, providerName).Delete(&ProviderCredential{}).Error; err != nil {
			return err
		}
		var remaining int64
		if err := tx.Model(&ProviderCredential{}).Where("user_id = ?", uid).Count(&remaining).Error; err != nil {
			return err
		}
		if remaining > 0 {
			return nil
		}
		return tx.Model(&UserOnboarding{}).Where("user_id = ?", uid).Updates(map[string]interface{}{
			"watch_ready":       false,
			"onboarding_run_id": nil,
			"updated_at":        now,
		}).Error
	})
}

// userOwnedDeletionModels is every table whose rows are removed by a plain
// `WHERE user_id = ?` delete. The list is package-level so the account-erasure
// guard test can enumerate it; tables needing special SQL (body-composition
// segments, team likes) and the created_by-provenance tables (jobs,
// pipeline_runs) are handled separately in DeleteUserData.
var userOwnedDeletionModels = []any{
	&RunningCalibrationPaceZone{}, &RunningCalibrationHRZone{},
	// The per-user selection override (#999) is user-owned policy data, erased
	// with the account like the snapshots it points at.
	&RunningCalibrationUserOverride{},
	&V3CalibrationEvidence{}, &RunningCalibrationSnapshot{}, &ActivityTrainingLoad{}, &DailyTrainingLoad{},
	// TimeseriesPoint is gone from this list with the Phase 4 table drop
	// (devops#788): its points live in the blob store, swept by the
	// deleteUserTSBlobs prefix cleanup below, not by a row delete.
	&PersonalBest{}, &Race{}, &ActivityWatchZone{}, &ActivityZone{}, &Lap{}, &Activity{}, &ManualStrengthRecord{},
	&DailyHealth{}, &Dashboard{}, &DailyHRV{}, &RacePrediction{}, &SyncMeta{},
	&ProviderCredential{}, &WeeklyPlan{}, &WeeklyFeedback{}, &MasterPlan{}, &RaceGoal{},
	// workout rows (devops#586) — all three sources, archived included.
	&Workout{},
	&AbilitySnapshot{}, &ActivityAbility{}, &Vo2MaxPB{},
	&RaceFavorite{}, &RacePlan{}, &RaceStrategy{}, &UserCustomRace{},
	&PaceFavorite{},
	// feedback_replies has no user_id column and is swept through the
	// feedbacks subquery in DeleteUserData (same shape as body-composition
	// segments).
	&Feedback{},
	// roadmap_votes only — roadmap_features is global content and stays; the
	// released votes_snapshot is a historical fact erasure never rolls back
	// (devops#551).
	&RoadmapVote{},
	&ScheduledWorkout{}, &WatchSchedule{}, &BodyCompositionScanRecord{},
	&UserOnboarding{}, &UserProfile{}, &InjuryRecord{},
	&UserHomeCity{}, &UserHomeCityHistory{},
	// provider_events rows resolved to the user carry their raw workout
	// payloads (devops#287) — erased with the account; unbound rows (NULL
	// user_id) are not user-attributable and stay as provider audit records.
	&ProviderEvent{},
	// Check-in + points ledger (devops#883): plain user-owned rows, the
	// append-only ledger included — account erasure removes the whole history.
	&CheckInRecord{}, &PointTransaction{}, &UserPoint{}, &RegistrationReceipt{}, &FirstWatchBinding{},
	// Redemption orders + address book (devops#884): plain user-owned rows.
	// point_products is deliberately absent — global content (same standing
	// as roadmap_features) that erasure never touches.
	&PointRedemption{}, &UserAddress{},
	// #858 plan consent-flow rows: adjustment proposals and the injury-mode
	// state + checkin history are plain user-owned rows (plan_adjustment was
	// missing from PR-C — the coverage guard caught it together with the
	// PR-D tables).
	&PlanAdjustment{}, &PlanInjuryState{}, &PlanInjuryCheckin{},
	// Activity write-isolation state (devops#1005): the binding revision row
	// (with its identity pointers), any execution lease, and stranded upload
	// intents are user-owned rows erased with the account.
	&WatchBindingState{}, &WatchExecLease{}, &TSUploadIntent{},
}

// deletionTableName resolves a deletion model's table name for error
// messages. tx.Statement.Table is empty at the failure site, so the DeleteUserData
// wrap would otherwise read "delete user data from : ...".
func deletionTableName(model any) string {
	if named, ok := model.(interface{ TableName() string }); ok {
		return named.TableName()
	}
	return fmt.Sprintf("%T", model)
}

func (s *Store) StartUserDataErasure(ctx context.Context, userID string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return startUserDataErasure(tx, uid)
	})
}

func startUserDataErasure(tx *gorm.DB, userID string) error {
	if err := revokeAccountWrites(tx, userID); err != nil {
		return fmt.Errorf("storage: revoke account writes: %w", err)
	}
	if err := tx.Where("user_id = ?", userID).Delete(&friendInvitationCode{}).Error; err != nil {
		return fmt.Errorf("storage: delete friend invitation code: %w", err)
	}
	return nil
}

// DeleteUserData removes every row owned by userID in one transaction. The
// explicit model list is intentional: this schema has no cross-table cascade,
// and keeping deletion in storage makes new user-owned tables visible in review.
func (s *Store) DeleteUserData(ctx context.Context, userID string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}

	models := userOwnedDeletionModels

	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := startUserDataErasure(tx, uid); err != nil {
			return err
		}

		// The body-composition segment table has no user_id column, so it must be
		// deleted through the scan it belongs to. Order matters: resolve the
		// user's scan ids first, then delete the child segments, then the scans
		// (in models above). A naive "delete scans first" leaves orphan segments
		// with an empty subquery and nothing to match.
		if err := tx.Exec(
			"DELETE FROM user_body_composition_segment WHERE scan_id IN (SELECT id FROM user_body_composition_scan WHERE user_id = ?)",
			uid,
		).Error; err != nil {
			return fmt.Errorf("storage: delete body composition segments: %w", err)
		}

		// feedback_replies has no user_id column: sweep it through the feedbacks
		// subquery BEFORE the feedbacks delete (the per-model loop below) empties
		// it. The legacy feedback_image_checks table (devops#608 removal) keeps
		// its frozen rows; nothing writes it any more.
		if err := tx.Exec(
			"DELETE FROM feedback_replies WHERE feedback_id IN (SELECT id FROM feedbacks WHERE user_id = ?)",
			uid,
		).Error; err != nil {
			return fmt.Errorf("storage: delete feedback replies: %w", err)
		}

		// Explicit historical-calibration recompute tables (devops#1011): run
		// rows are user-owned; the day ledger is run-scoped (no user_id) and
		// is swept through the run subquery BEFORE the run delete empties it.
		// Both are guarded on presence: `stride api` (this sweep's caller)
		// and `stride worker` migrate them, but partial test schemas and a
		// pre-migration deployment may not carry them — and erasure must not
		// fail on tables that cannot hold rows.
		if tx.Migrator().HasTable(&HistoricalRecomputeRun{}) {
			if err := tx.Exec(
				"DELETE FROM historical_recompute_days WHERE run_id IN (SELECT run_id FROM historical_recompute_runs WHERE user_id = ?)",
				uid,
			).Error; err != nil {
				return fmt.Errorf("storage: delete historical recompute day ledger: %w", err)
			}
			if err := tx.Where("user_id = ?", uid).Delete(&HistoricalRecomputeRun{}).Error; err != nil {
				return fmt.Errorf("storage: delete user data from historical_recompute_runs: %w", err)
			}
		}

		// Explicit historical-metrics recompute tables (devops#1012): run rows
		// are user-owned; the staged artifact ledger is run-scoped (no user_id)
		// and is swept through the run subquery BEFORE the run delete empties
		// it. Guarded on presence like the block above.
		if tx.Migrator().HasTable(&HistoricalMetricsRun{}) {
			if err := tx.Exec(
				"DELETE FROM historical_metrics_recompute_staged WHERE run_id IN (SELECT run_id FROM historical_metrics_recompute_runs WHERE user_id = ?)",
				uid,
			).Error; err != nil {
				return fmt.Errorf("storage: delete historical metrics staged ledger: %w", err)
			}
			if err := tx.Where("user_id = ?", uid).Delete(&HistoricalMetricsRun{}).Error; err != nil {
				return fmt.Errorf("storage: delete user data from historical_metrics_recompute_runs: %w", err)
			}
		}

		// First-sync onboarding tables (devops#1006 / devops#1009, epic devops#1004
		// erasure leftover): sessions and the published recent-analysis rows are
		// user-owned; the dispatch / work-item / coverage tables are session-scoped
		// (no user_id) and are swept through the session subquery BEFORE the session
		// delete empties it. Guarded on presence for the same reason as the
		// historical-recompute block above: `stride api` and `stride worker` migrate
		// them, but partial test schemas and a pre-migration deployment may not —
		// erasure must not fail on tables that cannot hold rows.
		if tx.Migrator().HasTable(&OnboardingSyncSession{}) {
			if err := tx.Exec(
				"DELETE FROM onboarding_sync_dispatches WHERE session_id IN (SELECT session_id FROM onboarding_sync_sessions WHERE user_id = ?)",
				uid,
			).Error; err != nil {
				return fmt.Errorf("storage: delete onboarding sync dispatch intents: %w", err)
			}
			if err := tx.Exec(
				"DELETE FROM onboarding_sync_work_items WHERE session_id IN (SELECT session_id FROM onboarding_sync_sessions WHERE user_id = ? UNION SELECT run_id FROM pipeline_runs WHERE user_id = ? AND name = ?)",
				uid, uid, OnboardingInitialPipeline,
			).Error; err != nil {
				return fmt.Errorf("storage: delete onboarding sync work items: %w", err)
			}
			if err := tx.Exec(
				"DELETE FROM onboarding_sync_stage_coverage WHERE session_id IN (SELECT session_id FROM onboarding_sync_sessions WHERE user_id = ? UNION SELECT run_id FROM pipeline_runs WHERE user_id = ? AND name = ?)",
				uid, uid, OnboardingInitialPipeline,
			).Error; err != nil {
				return fmt.Errorf("storage: delete onboarding sync stage coverage: %w", err)
			}
			if err := tx.Where("user_id = ?", uid).Delete(&OnboardingRecentAnalysis{}).Error; err != nil {
				return fmt.Errorf("storage: delete user data from onboarding_recent_analysis: %w", err)
			}
			if err := tx.Where("user_id = ?", uid).Delete(&OnboardingSyncSession{}).Error; err != nil {
				return fmt.Errorf("storage: delete user data from onboarding_sync_sessions: %w", err)
			}
		}

		// team_likes has no user_id column either. A user is referenced in two
		// directions: as the activity owner (likes received) and as the liker
		// (likes given). Delete both, otherwise the redundant liker_display_name
		// column keeps surfacing a deleted user's name to teammates.
		if err := tx.Where("owner_user_id = ? OR liker_user_id = ?", uid, uid).Delete(&TeamLike{}).Error; err != nil {
			return fmt.Errorf("storage: delete team likes: %w", err)
		}

		if err := tx.Where("user_id = ? OR inviter_user_id = ?", uid, uid).Delete(&friendInvitationAttribution{}).Error; err != nil {
			return fmt.Errorf("storage: delete friend invitation attributions: %w", err)
		}

		for _, model := range models {
			if err := tx.Where("user_id = ?", uid).Delete(model).Error; err != nil {
				return fmt.Errorf("storage: delete user data from %s: %w", deletionTableName(model), err)
			}
		}
		// Jobs and runs also carry created_by provenance. Delete either ownership
		// shape so account deletion leaves no actor identifier behind.
		if err := tx.Where("user_id = ? OR created_by = ?", uid, uid).Delete(&jobModel{}).Error; err != nil {
			return fmt.Errorf("storage: delete user jobs: %w", err)
		}
		if err := tx.Where("user_id = ? OR created_by = ?", uid, uid).Delete(&pipelineRunModel{}).Error; err != nil {
			return fmt.Errorf("storage: delete user pipeline runs: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	// The user's timeseries blobs live outside the transaction's reach — the
	// blob store is not part of the DB (devops#787). Sweep the user prefix
	// AFTER the row delete committed; the orphan GC is the documented backstop
	// (tsblob/gc.go), so a transient failure here leaves objects for GC's next
	// run rather than failing an erasure whose DB half already committed.
	return s.deleteUserTSBlobs(ctx, uid)
}

// deleteUserTSBlobs removes every object under the user's prefix in BOTH
// layouts — ts/v1/{uid}/ fixed keys and ts/v2/{uid}/ immutable keys
// (devops#1005). A user's blob count is their activity count (hundreds at
// most), so one collected Delete call per prefix is enough; the orphan GC is
// the backstop when even this sweep fails. Timeseries rows themselves stay in
// the userOwnedDeletionModels list: the table is a frozen baseline for live
// traffic, but a deleted account's rows are PII and erasure must clear them
// with everything else.
func (s *Store) deleteUserTSBlobs(ctx context.Context, uid string) error {
	if s.tsBlob == nil {
		return nil
	}
	var keys []string
	for _, prefix := range tsstore.AllKeyPrefixes() {
		p := prefix + uid + "/"
		if err := s.tsBlob.List(ctx, p, func(info tsstore.ObjectInfo) error {
			keys = append(keys, info.Key)
			return nil
		}); err != nil {
			return fmt.Errorf("storage: list user timeseries blobs for erasure: %w", err)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if err := s.tsBlob.Delete(ctx, keys...); err != nil {
		return fmt.Errorf("storage: delete user timeseries blobs: %w", err)
	}
	slog.Info("tsblob: account erasure deleted blobs",
		slog.String("event", "tsblob_erasure_delete"),
		slog.String("user_id", uid), slog.Int("deleted", len(keys)))
	return nil
}

// SetProfileReady marks the user's basic profile as saved (POST profile). It
// upserts the row, flipping only profile_ready.
func (s *Store) SetProfileReady(ctx context.Context, userID string) error {
	return s.setOnboardingFlag(ctx, userID, "profile_ready", true)
}

// setOnboardingFlag upserts a single onboarding boolean without disturbing the
// other flag: on insert the whole row lands with the named flag set to value; on
// conflict only the named column and updated_at are written.
func (s *Store) setOnboardingFlag(ctx context.Context, userID, column string, value bool) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	row := &UserOnboarding{UserID: uid, UpdatedAt: now}
	switch column {
	case "watch_ready":
		row.WatchReady = value
	case "profile_ready":
		row.ProfileReady = value
	default:
		return fmt.Errorf("storage: unknown onboarding flag %q", column)
	}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.Assignments(map[string]interface{}{
			column:       value,
			"updated_at": now,
		}),
	}).Create(row).Error
}

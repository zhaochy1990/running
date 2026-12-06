// watch.go adds the watch-sync data layer to Store: schema migration, the
// canonical-UUID guard, and idempotent upserts. coros.SyncUser writes through
// the Writer interface (dependency injection), so the sync core never imports a
// concrete DB.
package storage

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/tsstore"
)

// Writer is the watch-sync write surface. It is implemented by *Store and
// injected into the COROS adapter so the sync orchestration depends on an
// interface, not a concrete database.
type Writer interface {
	ActivityExists(ctx context.Context, userID, labelID string) (bool, error)
	UpsertActivity(ctx context.Context, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone) error
	UpsertActivityPreservingEmptyChildren(ctx context.Context, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone) error
	UpsertDailyHealth(ctx context.Context, h *DailyHealth) error
	UpsertDashboard(ctx context.Context, d *Dashboard) error
	UpsertDashboardPreservingNil(ctx context.Context, d *Dashboard) error
	UpsertDailyHRV(ctx context.Context, h *DailyHRV) error
	UpsertRacePrediction(ctx context.Context, p *RacePrediction) error
	UpsertWatchWorkouts(ctx context.Context, userID string, rows []WatchWorkoutInput, windowFrom, windowTo string) error
	SetMeta(ctx context.Context, userID, key, value string) error
	GetMeta(ctx context.Context, userID, key string) (value string, ok bool, err error)
}

var _ Writer = (*Store)(nil)

// AutoMigrateWatch creates/updates the watch-domain tables plus the
// onboarding-compute derived tables (Go owns both schemas, ADR 0006 / 0015).
func (s *Store) AutoMigrateWatch(ctx context.Context) error {
	models := append(watchModels(), computeModels()...)
	models = append(models, &Race{})
	if err := s.db.WithContext(ctx).AutoMigrate(models...); err != nil {
		return fmt.Errorf("storage: automigrate watch: %w", err)
	}
	// Drop the legacy mixed calibration-zone table now that pace and heart-rate
	// zones live in running_calibration_pace_zone / running_calibration_hr_zone.
	// AutoMigrate never drops orphaned tables, so retire it explicitly here.
	m := s.db.WithContext(ctx).Migrator()
	if m.HasTable("running_calibration_zone") {
		if err := m.DropTable("running_calibration_zone"); err != nil {
			return fmt.Errorf("storage: drop legacy running_calibration_zone: %w", err)
		}
	}
	// Widen uq_run_cal to include algorithm_revision (#995). GORM AutoMigrate
	// adds the column but never rewrites an existing unique index, so a
	// pre-existing database would keep colliding distinct v4 revisions onto
	// one row. Idempotent: fresh installs already have the 4-column index.
	if err := s.migrateRunningCalibrationRevisionIndex(ctx); err != nil {
		return fmt.Errorf("storage: widen uq_run_cal: %w", err)
	}
	return nil
}

// migrateRunningCalibrationRevisionIndex rebuilds uq_run_cal as
// (user_id, as_of_date, algorithm_version, algorithm_revision) when an older
// three-column variant is still present. Existing rows keep their identities:
// the historical v4 rows hold the empty-string column default.
func (s *Store) migrateRunningCalibrationRevisionIndex(ctx context.Context) error {
	db := s.db.WithContext(ctx)
	var columns []string
	if err := db.Raw(`
		SELECT column_name FROM information_schema.statistics
		WHERE table_schema = DATABASE()
		  AND table_name = 'running_calibration_snapshot'
		  AND index_name = 'uq_run_cal'
		ORDER BY seq_in_index`).Scan(&columns).Error; err != nil {
		return err
	}
	if len(columns) == 0 {
		return nil
	}
	for _, c := range columns {
		if c == "algorithm_revision" {
			return nil
		}
	}
	return db.Exec(`ALTER TABLE running_calibration_snapshot
		DROP INDEX uq_run_cal,
		ADD UNIQUE INDEX uq_run_cal (user_id, as_of_date, algorithm_version, algorithm_revision)`).Error
}

// canonicalUserID validates that id is a real UUID and returns its canonical
// lowercase hyphenated form. It rejects anything non-UUID — in particular the
// numeric COROS account id — so it can never leak into the user_id key.
func canonicalUserID(id string) (string, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return "", fmt.Errorf("storage: user_id must be a canonical UUID, got %q: %w", id, err)
	}
	return u.String(), nil
}

// ActivityExists reports whether (user_id, label_id) is already stored.
func (s *Store) ActivityExists(ctx context.Context, userID, labelID string) (bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return false, err
	}
	var n int64
	err = s.db.WithContext(ctx).Model(&Activity{}).
		Where("user_id = ? AND label_id = ?", uid, labelID).
		Count(&n).Error
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpsertActivity writes an activity and replaces its child rows (laps,
// timeseries, watch zones) in one transaction — matching the Python
// upsert_activity delete-then-insert semantics. a.UserID is canonicalised and
// stamped onto every child so callers cannot desync the tenant key.
func (s *Store) UpsertActivity(ctx context.Context, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone) error {
	return s.upsertActivity(ctx, a, laps, ts, zones, false)
}

// UpsertActivityPreservingEmptyChildren updates the activity but replaces only
// non-empty child collections. Garmin may legitimately return an empty detail
// payload; preserving existing children avoids turning an incomplete response
// into destructive data loss.
func (s *Store) UpsertActivityPreservingEmptyChildren(ctx context.Context, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone) error {
	return s.upsertActivity(ctx, a, laps, ts, zones, true)
}

func (s *Store) upsertActivity(ctx context.Context, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone, preserveEmpty bool) error {
	uid, err := canonicalUserID(a.UserID)
	if err != nil {
		return err
	}
	a.UserID = uid
	for i := range laps {
		laps[i].UserID, laps[i].LabelID = uid, a.LabelID
	}
	for i := range ts {
		ts[i].UserID, ts[i].LabelID = uid, a.LabelID
	}
	for i := range zones {
		zones[i].UserID, zones[i].LabelID = uid, a.LabelID
	}

	// Activity write isolation (devops#1005): when the caller carries a
	// publish session (the watch_sync worker acquires one per run when the
	// feature is enabled), every activity write — full, incremental, single
	// re-pull — publishes through the fenced immutable-key path. Without a
	// session the legacy v1 fixed-key behaviour is unchanged, which is what
	// keeps a mixed-version fleet and the flag-off default safe.
	if sess := PublishSessionFromContext(ctx); sess != nil {
		return s.publishActivity(ctx, sess, a, laps, ts, zones, preserveEmpty)
	}

	// --- Phase 3 (devops#787): the blob is the only timeseries write path ---
	//
	// Rows stopped being written when the migration's soak window closed; the
	// timeseries table is a frozen baseline that Phase 4 drops. An upsert that
	// owns a payload (points present, or the replace-children semantics of a
	// non-preserving upsert — a COROS empty-ts payload legitimately rewrites
	// the activity to zero points) writes the blob BEFORE the row transaction
	// and stamps the four pointer columns on `a` so UpdateAll persists them
	// with the rest. A Put failure fails the whole upsert so MQ retries it; the
	// deterministic key makes the retry an idempotent overwrite.
	//
	// With no injected blob backend there is nowhere for points to go — rows
	// no longer backstop a misconfigured deployment, so carrying points is an
	// error, not a silent drop. The one path that must not touch the blob is
	// the Garmin empty-details preserve-upsert (preserveEmpty && len(ts)==0):
	// it replaces nothing, so it must not overwrite the blob a fuller sync
	// wrote, and it must not clobber the row's pointer columns either — all
	// four are omitted below (the same mechanism the start-GPS preservation
	// uses).
	if s.tsBlob == nil && len(ts) > 0 {
		return fmt.Errorf("storage: upsert activity %s/%s: %d timeseries points and no blob backend injected — refusing to drop them (devops#787)", uid, a.LabelID, len(ts))
	}
	blobWritten := false
	if s.tsBlob != nil && (len(ts) > 0 || !preserveEmpty) {
		key, count, sum, hasGPS, err := s.WriteActivityBlob(ctx, uid, a.LabelID, ts)
		if err != nil {
			return err
		}
		a.TsBlobKey, a.TsPointCount, a.TsSHA256, a.HasGPS = &key, &count, &sum, &hasGPS
		blobWritten = true
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return writeActivityInTx(tx, a, laps, len(ts), zones, blobWritten, preserveEmpty)
	})
}

// publishActivity is the unified fenced publish path (devops#1005): the blob
// goes up FIRST at the immutable revision+hash key, then the row transaction
// validates the execution fence (binding revision + lease token, under row
// locks) and publishes the activity row, its children, and the blob pointer
// together. A stale worker — its lease taken over or its binding superseded
// — fails the fence inside the transaction, so the most it can leave behind
// is an unreferenced object; it can never overwrite the new binding's row or
// pointer. A retry of the SAME content under a still-valid session is
// idempotent: the content-addressed key makes the re-Put an identical-byte
// overwrite and the pointer stamp a no-op.
func (s *Store) publishActivity(ctx context.Context, sess *PublishSession, a *Activity, laps []Lap, ts []TimeseriesPoint, zones []ActivityWatchZone, preserveEmpty bool) error {
	uid := a.UserID // canonicalized by upsertActivity before dispatching here
	if s.tsBlob == nil && len(ts) > 0 {
		return fmt.Errorf("storage: publish activity %s/%s: %d timeseries points and no blob backend injected — refusing to drop them (devops#787)", uid, a.LabelID, len(ts))
	}
	blobWritten := false
	var intentKey string
	if s.tsBlob != nil && (len(ts) > 0 || !preserveEmpty) {
		payload, sum, err := tsstore.EncodePoints(uid, a.LabelID, TSBlobPoints(ts))
		if err != nil {
			return fmt.Errorf("storage: encode ts blob %s/%s: %w", uid, a.LabelID, err)
		}
		key := tsstore.V2BlobKey(uid, a.LabelID, sess.BindingRevision, sum)
		// Register the upload intent before the Put so the GC can tell this
		// soon-to-exist object from an orphan while the row transaction is
		// still pending (devops#1005: active-upload judgement).
		if err := s.recordTSUploadIntent(ctx, key, uid); err != nil {
			return fmt.Errorf("storage: record upload intent for %s: %w", key, err)
		}
		intentKey = key
		if err := s.tsBlob.Put(ctx, key, payload); err != nil {
			s.clearTSUploadIntent(ctx, intentKey)
			return fmt.Errorf("storage: put ts blob %s: %w", key, err)
		}
		count, hasGPS := len(ts), anyValidGPS(ts)
		a.TsBlobKey, a.TsPointCount, a.TsSHA256, a.HasGPS = &key, &count, &sum, &hasGPS
		blobWritten = true
	}
	txErr := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := validatePublishFence(tx, uid, sess); err != nil {
			return err
		}
		if claim, ok := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); ok {
			if claim.job.UserID != uid || claim.revision != sess.BindingRevision {
				return ErrOnboardingSyncStaleBinding
			}
			if err := validateManagedOnboardingAttempt(tx, claim.job); err != nil {
				return err
			}
		}
		return writeActivityInTx(tx, a, laps, len(ts), zones, blobWritten, preserveEmpty)
	})
	if intentKey != "" {
		// Clear on every outcome — success, fence refusal, SQL failure. A crash
		// between Put and here strands the row; the GC ignores intents older
		// than its grace window and sweeps them.
		s.clearTSUploadIntent(ctx, intentKey)
	}
	return txErr
}

// writeActivityInTx is the row half shared by the legacy upsert and the
// fenced publish: the activity upsert with its column omissions, then the
// child replacements. Runs inside the caller's transaction.
func writeActivityInTx(tx *gorm.DB, a *Activity, laps []Lap, tsLen int, zones []ActivityWatchZone, blobWritten, preserveEmpty bool) error {
	uid := a.UserID
	// The thumbnail columns are never written by a provider payload:
	// route_thumb_json is owned by the route_shapes step, and route_thumb_url
	// is frozen legacy from the retired PNG pipeline (devops#829). UpdateAll
	// would write the provider's zero value over them, so every resync of an
	// activity would wipe its shape (and once resurrected a URL). Omit them
	// so a sync can only ever add activities, not strip their shape.
	omits := []string{"RouteThumbJSON", "RouteThumbURL"}
	// feel_note is athlete-authored free text (coach-chat write path); a
	// provider payload never carries it, so it is unconditionally omitted:
	// without this every full resync would wipe the athlete's words (same
	// mechanism as the thumbnails above, but unconditional — there is no
	// vendor-side "newer statement" like the numeric feel has).
	omits = append(omits, "FeelNote")
	if !blobWritten {
		omits = append(omits, "TsBlobKey", "TsPointCount", "TsSHA256", "HasGPS")
	}
	// Garmin can return an empty details payload while still returning the
	// summary. In that incomplete-response path, preserve the previously
	// cached start alongside the preserved timeseries. Omit the two columns
	// from the upsert rather than adding a read query per activity. A
	// non-empty details response remains authoritative and may update or
	// clear the start.
	if preserveEmpty && tsLen == 0 && a.StartGPSLat == nil && a.StartGPSLon == nil {
		omits = append(omits, "StartGPSLat", "StartGPSLon")
	}
	// feel (normalized 1–10) is vendor-only data — the athlete's subjective
	// feel is free text in feel_note. A vendor payload without a feel (most
	// resyncs) must not erase the value a fuller sync wrote. Omitting the
	// column (same mechanism as the thumbnails above) keeps it out of the
	// INSERT and therefore out of the ON DUPLICATE KEY UPDATE list. A
	// non-NULL vendor feel still overwrites: rating the activity in the
	// vendor app is the newer statement of the same signal.
	if a.Feel == nil {
		omits = append(omits, "Feel")
	}
	if err := tx.Omit(omits...).Clauses(clause.OnConflict{UpdateAll: true}).Create(a).Error; err != nil {
		return fmt.Errorf("storage: upsert activity: %w", err)
	}
	if !preserveEmpty || len(laps) > 0 {
		if err := replaceActivityLaps(tx, uid, a.LabelID, laps); err != nil {
			return err
		}
	}
	// timeseries rows are deliberately NOT written here: Phase 3 (devops#787)
	// froze the row table as the migration's pre-drop baseline, and the blob
	// above is the only write path. Laps and watch zones remain row-backed
	// children (they are tiny and still relational).
	if !preserveEmpty || len(zones) > 0 {
		if err := replaceChildren(tx, uid, a.LabelID, &ActivityWatchZone{}, zones); err != nil {
			return err
		}
	}
	return nil
}

// Preserve the lap revision on an identical provider re-delivery. The parent
// upsert already locks this activity. Use a current read for the comparison:
// the fenced writer may have opened a repeatable-read view before that lock.
func replaceActivityLaps(tx *gorm.DB, userID, labelID string, laps []Lap) error {
	if len(laps) > 0 {
		var existing []Lap
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("user_id=? AND label_id=?", userID, labelID).Find(&existing).Error
		if err != nil {
			return fmt.Errorf("storage: compare activity laps: %w", err)
		}
		if matchStoredLaps(existing, laps) {
			return nil
		}
		// The PK belongs to storage. In particular, a caller can pass back
		// rows read by ActivityLaps (or a previously written slice).
		for i := range laps {
			laps[i].ID = 0
		}
	}
	return replaceChildren(tx, userID, labelID, &Lap{}, laps)
}

// Provider groups and ActivityLaps can enumerate the same set in different
// orders. Match the unique lap identity, consuming each stored row once.
func matchStoredLaps(stored, incoming []Lap) bool {
	if len(stored) != len(incoming) {
		return false
	}
	type lapKey struct {
		index int
		kind  string
	}
	rows := make(map[lapKey]Lap, len(stored))
	for _, lap := range stored {
		rows[lapKey{lap.LapIndex, lap.LapType}] = lap
	}
	for i, next := range incoming {
		key := lapKey{next.LapIndex, next.LapType}
		old, ok := rows[key]
		if !ok {
			return false
		}
		next.ID = old.ID
		if !reflect.DeepEqual(old, next) {
			return false
		}
		incoming[i].ID = old.ID
		delete(rows, key)
	}
	return true
}

// childInsertBatch caps rows per multi-value INSERT for an activity's child
// tables. MySQL allows at most 65535 bind placeholders per statement; the widest
// child (TimeseriesPoint binds 18 columns — 19 fields minus the auto-increment
// id) at this size uses 18*2000 = 36000, leaving generous headroom, while
// cutting the number of round-trips to the DB ~4x vs the previous 500 (a long
// run has thousands of timeseries points).
const childInsertBatch = 2000

// replaceChildren deletes all rows of model for (user_id, label_id) then inserts
// rows (if any). rows must be a slice; an empty slice just clears.
func replaceChildren[T any](tx *gorm.DB, userID, labelID string, model any, rows []T) error {
	if err := tx.Where("user_id = ? AND label_id = ?", userID, labelID).Delete(model).Error; err != nil {
		return fmt.Errorf("storage: clear children: %w", err)
	}
	if len(rows) > 0 {
		if err := tx.CreateInBatches(&rows, childInsertBatch).Error; err != nil {
			return fmt.Errorf("storage: insert children: %w", err)
		}
	}
	return nil
}

// UpsertDailyHealth upserts a daily_health row.
func (s *Store) UpsertDailyHealth(ctx context.Context, h *DailyHealth) error {
	uid, err := canonicalUserID(h.UserID)
	if err != nil {
		return err
	}
	h.UserID = uid
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(h).Error
	})
}

// UpsertDashboard upserts the per-user dashboard row.
func (s *Store) UpsertDashboard(ctx context.Context, d *Dashboard) error {
	uid, err := canonicalUserID(d.UserID)
	if err != nil {
		return err
	}
	d.UserID = uid
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(d).Error
	})
}

// UpsertDashboardPreservingNil updates only metrics present in the response.
func (s *Store) UpsertDashboardPreservingNil(ctx context.Context, d *Dashboard) error {
	uid, err := canonicalUserID(d.UserID)
	if err != nil {
		return err
	}
	d.UserID = uid
	updates := map[string]any{"provider": d.Provider, "updated_at": d.UpdatedAt}
	for key, value := range map[string]any{
		"running_level": d.RunningLevel, "aerobic_score": d.AerobicScore,
		"lactate_threshold_score":   d.LactateThresholdScore,
		"anaerobic_endurance_score": d.AnaerobicEnduranceScore,
		"anaerobic_capacity_score":  d.AnaerobicCapacityScore,
		"rhr":                       d.RHR, "threshold_hr": d.ThresholdHR,
		"threshold_pace_s_km": d.ThresholdPaceSKm, "recovery_pct": d.RecoveryPct,
		"avg_sleep_hrv": d.AvgSleepHRV, "hrv_normal_low": d.HRVNormalLow,
		"hrv_normal_high": d.HRVNormalHigh, "weekly_distance_m": d.WeeklyDistanceM,
		"weekly_duration_s": d.WeeklyDurationS,
	} {
		if !reflect.ValueOf(value).IsNil() {
			updates[key] = value
		}
	}
	return s.onboardingTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(d).Error; err != nil {
			return err
		}
		return tx.Model(&Dashboard{}).Where("user_id = ?", uid).Updates(updates).Error
	})
}

// UpsertDailyHRV upserts a daily_hrv row.
func (s *Store) UpsertDailyHRV(ctx context.Context, h *DailyHRV) error {
	uid, err := canonicalUserID(h.UserID)
	if err != nil {
		return err
	}
	h.UserID = uid
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(h).Error
	})
}

// UpsertRacePrediction upserts a race_predictions row.
func (s *Store) UpsertRacePrediction(ctx context.Context, p *RacePrediction) error {
	uid, err := canonicalUserID(p.UserID)
	if err != nil {
		return err
	}
	p.UserID = uid
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(p).Error
	})
}

// MetaKeyLastSyncTime is the sync_meta key holding the RFC3339 UTC timestamp of
// the user's most recent successful watch sync. It is written by the watch_sync
// handler and read by GET /watch (last_sync_at). Distinct from the last_label_id
// position cursor.
const MetaKeyLastSyncTime = "last_sync_time"

// SetMeta upserts a per-user sync cursor. When the caller carries a publish
// session (devops#1005) the write is fenced: a stale worker must not advance
// the cursor of a binding that moved on from under it. The fence check is a
// plain validated read (no row locks) — the cursor is a repairable hint, not
// the protected dataset; the activity publish path carries the hard,
// transaction-atomic fence.
func (s *Store) SetMeta(ctx context.Context, userID, key, value string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	if sess := PublishSessionFromContext(ctx); sess != nil {
		if err := s.validateFenceUnlocked(ctx, uid, sess); err != nil {
			return err
		}
	}
	v := value
	row := &SyncMeta{UserID: uid, Key: key, Value: &v}
	return s.onboardingWrite(ctx, func(db *gorm.DB) error {
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(row).Error
	})
}

// validateFenceUnlocked is the lock-free fence probe for hint-class writes:
// same rules as validatePublishFence, without FOR UPDATE (the caller's write
// is not the protected dataset; a racing takeover costs at most one stale
// cursor bump that the next legit sync overwrites).
func (s *Store) validateFenceUnlocked(ctx context.Context, uid string, sess *PublishSession) error {
	var lease WatchExecLease
	err := s.db.WithContext(ctx).Where("user_id = ?", uid).First(&lease).Error
	if err == gorm.ErrRecordNotFound {
		return &FenceViolationError{Reason: "lease_missing"}
	}
	if err != nil {
		return fmt.Errorf("storage: fence: read exec lease: %w", err)
	}
	if lease.Token != sess.LeaseToken {
		return &FenceViolationError{Reason: "lease_lost"}
	}
	var binding WatchBindingState
	err = s.db.WithContext(ctx).Where("user_id = ?", uid).First(&binding).Error
	if err == gorm.ErrRecordNotFound {
		return &FenceViolationError{Reason: "binding_missing"}
	}
	if err != nil {
		return fmt.Errorf("storage: fence: read binding state: %w", err)
	}
	if binding.Revision != sess.BindingRevision {
		return &FenceViolationError{Reason: "binding_changed"}
	}
	return nil
}

// GetMeta reads a per-user sync cursor. ok is false when the key is absent.
func (s *Store) GetMeta(ctx context.Context, userID, key string) (string, bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return "", false, err
	}
	var row SyncMeta
	err = s.db.WithContext(ctx).
		Where("user_id = ? AND meta_key = ?", uid, key).
		First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if row.Value == nil {
		return "", true, nil
	}
	return *row.Value, true, nil
}

type WatchLoginOnboarding interface {
	PrepareInitialRun(userID, provider, key string, revision int64, now time.Time) (*job.PipelineRun, *job.Job, error)
	PublishInitialJob(ctx context.Context, firstJob string)
}

type watchLoginCredentials struct {
	store      *Store
	onboarding WatchLoginOnboarding
}

func (s *Store) WatchLoginCredentials(onboarding WatchLoginOnboarding) watchLoginCredentials {
	return watchLoginCredentials{store: s, onboarding: onboarding}
}

func (s watchLoginCredentials) GetCredential(ctx context.Context, userID, provider string) (*ProviderCredential, error) {
	return s.store.GetCredential(ctx, userID, provider)
}

func (s watchLoginCredentials) SaveCredential(ctx context.Context, credential *ProviderCredential) error {
	if err := s.store.saveCredential(ctx, credential, true, s.onboarding); err != nil {
		return fmt.Errorf("%w: %w", ErrWatchBindingPersistence, err)
	}
	return nil
}

// SaveCredential upserts a per-user provider credential (ADR 0008) and
// maintains the binding revision (devops#1005): the revision moves exactly on
// the identity events — provider switch, or a different non-empty provider
// account id — and stays put on a token refresh (same identity, new secret)
// and on a NULL→value account-id backfill for credentials saved before the
// account id was captured.
func (s *Store) SaveCredential(ctx context.Context, c *ProviderCredential) error {
	return s.saveCredential(ctx, c, false, nil)
}

func (s *Store) saveCredential(ctx context.Context, c *ProviderCredential, verifiedLogin bool, onboarding WatchLoginOnboarding) error {
	uid, err := canonicalUserID(c.UserID)
	if err != nil {
		return err
	}
	c.UserID = uid
	if claim, ok := ctx.Value(managedOnboardingWriteKey{}).(managedOnboardingWrite); ok && !verifiedLogin {
		return s.refreshManagedOnboardingCredential(ctx, claim, c)
	}
	var initialJob string
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if verifiedLogin {
			fence, err := lockAccountWrites(tx, uid)
			if err != nil {
				return err
			}
			if fence.Erased {
				return errWatchBindingAccountErased
			}
			if _, err := ensureLockedUserOnboarding(tx, uid, time.Now().UTC()); err != nil {
				return err
			}
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(c).Error; err != nil {
			return err
		}
		now := time.Now().UTC()
		revision, err := maintainWatchBinding(tx, uid, c.Provider, c.ProviderUserID, now)
		if err != nil {
			return err
		}
		if verifiedLogin {
			if err := settleFirstWatchBinding(tx, uid, c.Provider, now); err != nil {
				return err
			}
			if err := markWatchReady(tx, uid, now); err != nil {
				return err
			}
			if onboarding != nil && revision != 0 {
				_, initialJob, err = claimOnboardingPipelineRun(ctx, tx, uid, revision, func(key string, revision int64) (*job.PipelineRun, *job.Job, error) {
					return onboarding.PrepareInitialRun(uid, c.Provider, key, revision, now)
				})
				return err
			}
		}
		return nil
	})
	if err == nil && initialJob != "" {
		onboarding.PublishInitialJob(ctx, initialJob)
	}
	return err
}

func (s *Store) refreshManagedOnboardingCredential(ctx context.Context, claim managedOnboardingWrite, c *ProviderCredential) error {
	staleBinding := job.NewPermanentError("binding_revision_changed", ErrOnboardingSyncStaleBinding)
	if claim.job.UserID != c.UserID {
		return staleBinding
	}
	return withDeadlockRetry(func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var stored ProviderCredential
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("user_id = ? AND provider = ?", c.UserID, c.Provider).First(&stored).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return staleBinding
			}
			if err != nil {
				return err
			}
			var binding WatchBindingState
			err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ?", c.UserID).First(&binding).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return staleBinding
			}
			if err != nil {
				return err
			}
			if binding.Provider == nil || *binding.Provider != c.Provider || binding.Revision != claim.revision {
				return staleBinding
			}
			if c.ProviderUserID != nil &&
				((stored.ProviderUserID != nil && *stored.ProviderUserID != *c.ProviderUserID) ||
					(binding.ProviderAccountID != nil && *binding.ProviderAccountID != *c.ProviderUserID)) {
				return staleBinding
			}
			if err := validateManagedOnboardingAttempt(tx, claim.job); err != nil {
				return err
			}
			return tx.Model(&stored).UpdateColumns(map[string]any{
				"secret": c.Secret, "region": c.Region, "updated_at": c.UpdatedAt,
			}).Error
		})
	})
}

// GetCredential reads a per-user provider credential. It returns
// (nil, nil) when none exists.
func (s *Store) GetCredential(ctx context.Context, userID, provider string) (*ProviderCredential, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return nil, err
	}
	var c ProviderCredential
	err = s.db.WithContext(ctx).
		Where("user_id = ? AND provider = ?", uid, provider).
		First(&c).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// DeleteCredential removes a user's stored credential for a provider (watch
// disconnect). Deleting a nonexistent row is not an error. Synced watch data is
// intentionally retained — only the login binding is cleared. The binding
// revision is bumped and the binding state tombstoned (devops#1005): an
// in-flight sync holding the old revision must not be able to publish after
// the unbind, and a later rebind continues from a higher revision instead of
// colliding with a stale writer's number.
func (s *Store) DeleteCredential(ctx context.Context, userID, providerName string) error {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.
			Where("user_id = ? AND provider = ?", uid, providerName).
			Delete(&ProviderCredential{}).Error; err != nil {
			return err
		}
		return tombstoneWatchBinding(tx, uid, time.Now().UTC())
	})
}

// ListSyncableUserIDs returns the distinct user_ids holding a provider
// credential, sorted — the canonical "who should the daily/weekly sync cover"
// set (devops#660/#661). Deliberately NOT unioned with sync_meta: a credential
// is the live binding, while sync_meta rows can outlive a user (the erasure
// race documented in devops#664), so only credentials make the list. IDs are
// canonical lowercase UUIDs by write-side invariant: SaveCredential is the only
// writer and it canonicalizes via canonicalUserID.
func (s *Store) ListSyncableUserIDs(ctx context.Context) ([]string, error) {
	var ids []string
	if err := s.db.WithContext(ctx).
		Model(&ProviderCredential{}).
		Distinct().
		Order("user_id").
		Pluck("user_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("storage: list syncable user ids: %w", err)
	}
	return ids, nil
}

// ListOrphanSyncUsers returns the credential user_ids that have no live
// identity row in the auth schema — the erasure-race / bypassed-erasure
// residue the weekly audit guard (devops#663) watches for. Empty is the
// steady state: the orchestrated erasure (devops#595) deletes credentials with
// the account, so any hit means a deletion path went around stride-api. The
// auth schema lives on the same MySQL instance; the COLLATE pins the join
// because the two schemas were created with different server defaults
// (stride=utf8mb4_unicode_ci, auth=utf8mb4_0900_ai_ci) and a bare equality
// fails with MySQL 1267.
func (s *Store) ListOrphanSyncUsers(ctx context.Context) ([]string, error) {
	var ids []string
	err := s.db.WithContext(ctx).Raw(
		"SELECT DISTINCT pc.user_id FROM provider_credentials pc " +
			"LEFT JOIN auth.auth_users u ON u.id = pc.user_id COLLATE utf8mb4_unicode_ci " +
			"WHERE u.id IS NULL ORDER BY pc.user_id",
	).Scan(&ids).Error
	if err != nil {
		return nil, fmt.Errorf("storage: list orphan sync users: %w", err)
	}
	return ids, nil
}

// LatestActivityDevice returns the device model string of the user's most recent
// activity (by date) for the watch status card. ok is false when the user has no
// activity carrying a non-empty device.
func (s *Store) LatestActivityDevice(ctx context.Context, userID string) (string, bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return "", false, err
	}
	var a Activity
	err = s.db.WithContext(ctx).
		Select("device").
		Where("user_id = ? AND device IS NOT NULL AND device <> ''", uid).
		Order("date DESC").
		First(&a).Error
	if err == gorm.ErrRecordNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if a.Device == nil {
		return "", false, nil
	}
	return *a.Device, true, nil
}

// ProviderForUser returns the watch provider the user has a stored credential
// for, and whether any was found. Single-watch users have exactly one row, so
// this is unambiguous. If a user has credentials for several providers
// (dual-watch), the most recently *written* one wins (updated_at DESC) — note
// this bumps on token refresh too, not only login, so it tracks the most
// recently active provider rather than a fixed binding.
func (s *Store) ProviderForUser(ctx context.Context, userID string) (string, bool, error) {
	uid, err := canonicalUserID(userID)
	if err != nil {
		return "", false, err
	}
	var c ProviderCredential
	err = s.db.WithContext(ctx).
		Where("user_id = ?", uid).
		Order("updated_at DESC").
		First(&c).Error
	if err == gorm.ErrRecordNotFound {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return c.Provider, true, nil
}

package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	DefaultNewcomerBackfillLimit = 100
	MaxNewcomerBackfillLimit     = 500
)

type NewcomerBackfillOptions struct {
	Before      time.Time `json:"before"`
	FromUser    string    `json:"from_user,omitempty"`
	ThroughUser string    `json:"through_user,omitempty"`
	AfterUser   string    `json:"after_user,omitempty"`
	Limit       int       `json:"limit"`
	BatchID     string    `json:"batch_id,omitempty"`
}

type NewcomerBackfillTotals struct {
	Eligible    int `json:"eligible"`
	AlreadyPaid int `json:"already_paid"`
	Accounts    int `json:"increment_accounts"`
	Points      int `json:"increment_points"`
}

type NewcomerBackfillTier struct {
	Status   string `json:"status"`
	Evidence string `json:"evidence,omitempty"`
	Points   int    `json:"increment_points"`
	LedgerID string `json:"ledger_id,omitempty"`
	Ref      string `json:"ref,omitempty"`
}

type NewcomerBackfillRow struct {
	UserID   string               `json:"user_id"`
	Register NewcomerBackfillTier `json:"register"`
	Watch    NewcomerBackfillTier `json:"watch"`
}

type NewcomerBackfillReport struct {
	Options       NewcomerBackfillOptions `json:"scope"`
	Mode          string                  `json:"mode"`
	Register      NewcomerBackfillTotals  `json:"register"`
	Watch         NewcomerBackfillTotals  `json:"watch"`
	Review        int                     `json:"watch_needs_review"`
	WatchEvidence map[string]int          `json:"watch_evidence"`
	Rows          []NewcomerBackfillRow   `json:"rows"`
	ResumeAfter   string                  `json:"resume_after,omitempty"`
	HasMore       bool                    `json:"has_more"`
}

const backfillAuthAccounts = `SELECT u.id FROM auth.auth_users u
	WHERE u.is_active = TRUE AND u.user_type = 'regular' AND u.created_at < ?
	AND REGEXP_LIKE(u.id, '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$', 'c')
	AND u.id <> '00000000-0000-0000-0000-000000000000'
	AND (EXISTS (SELECT 1 FROM auth.auth_accounts a WHERE a.user_id = u.id)
		OR EXISTS (SELECT 1 FROM auth.auth_user_wechat_links w WHERE w.user_id = u.id))`

func (s *Store) BackfillNewcomerPoints(ctx context.Context, options NewcomerBackfillOptions) (*NewcomerBackfillReport, error) {
	options.Before = options.Before.UTC()
	if options.Limit == 0 {
		options.Limit = DefaultNewcomerBackfillLimit
	}
	if err := options.validate(); err != nil {
		return nil, err
	}
	report := &NewcomerBackfillReport{
		Options: options, Mode: "preview", Rows: []NewcomerBackfillRow{},
		WatchEvidence: map[string]int{}, ResumeAfter: options.AfterUser,
	}
	if options.BatchID != "" {
		report.Mode = "apply"
		return report, s.applyNewcomerBackfill(ctx, report)
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ids, err := report.candidates(tx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			row, err := previewNewcomerBackfillRow(tx, id)
			if err != nil {
				return fmt.Errorf("preview account %s: %w", id, err)
			}
			report.record(row)
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	return report, nil
}

func (o NewcomerBackfillOptions) validate() error {
	if o.Before.IsZero() || o.Before.After(time.Now()) {
		return fmt.Errorf("a historical registration cutoff is required")
	}
	if o.Limit < 1 || o.Limit > MaxNewcomerBackfillLimit {
		return fmt.Errorf("limit must be between 1 and %d", MaxNewcomerBackfillLimit)
	}
	for _, field := range []struct{ label, value string }{
		{"from-user", o.FromUser}, {"through-user", o.ThroughUser}, {"after-user", o.AfterUser}, {"batch-id", o.BatchID},
	} {
		if field.value == "" {
			continue
		}
		id, err := uuid.Parse(field.value)
		if err != nil || id == uuid.Nil || id.String() != field.value {
			return fmt.Errorf("%s must be a canonical UUID", field.label)
		}
	}
	if o.ThroughUser != "" && (o.ThroughUser < o.FromUser || o.ThroughUser < o.AfterUser) {
		return fmt.Errorf("through-user precedes the start of the range")
	}
	return nil
}

func (r *NewcomerBackfillReport) candidates(tx *gorm.DB) ([]string, error) {
	o := r.Options
	query := backfillAuthAccounts
	args := []any{o.Before}
	if o.FromUser != "" {
		query += " AND u.id >= ?"
		args = append(args, o.FromUser)
	}
	if o.ThroughUser != "" {
		query += " AND u.id <= ?"
		args = append(args, o.ThroughUser)
	}
	if o.AfterUser != "" {
		query += " AND u.id > ?"
		args = append(args, o.AfterUser)
	}
	var ids []string
	if err := tx.Raw(query+" ORDER BY u.id LIMIT ?", append(args, o.Limit+1)...).Scan(&ids).Error; err != nil {
		return nil, fmt.Errorf("read historical Auth accounts: %w", err)
	}
	r.HasMore = len(ids) > o.Limit
	if r.HasMore {
		ids = ids[:o.Limit]
	}
	return ids, nil
}

func previewNewcomerBackfillRow(tx *gorm.DB, userID string) (NewcomerBackfillRow, error) {
	var erased bool
	err := tx.Raw("SELECT EXISTS (SELECT 1 FROM manual_strength_write_fences WHERE subject_digest = ? AND erased)",
		accountWriteOwnerDigest(userID)).Scan(&erased).Error
	if err != nil || erased {
		return excludedNewcomerBackfillRow(userID), err
	}
	return readNewcomerBackfillRow(tx, userID)
}

func readNewcomerBackfillRow(tx *gorm.DB, userID string) (NewcomerBackfillRow, error) {
	row := NewcomerBackfillRow{
		UserID:   userID,
		Register: NewcomerBackfillTier{Status: "eligible", Evidence: "auth_account", Points: registrationRewardPoints},
		Watch:    NewcomerBackfillTier{Status: "eligible", Points: firstWatchBindingRewardPoints},
	}
	err := tx.Raw(`SELECT CASE
		WHEN EXISTS (SELECT 1 FROM provider_credentials WHERE user_id = ? AND provider IN ('coros', 'garmin') AND LENGTH(secret) > 0)
			THEN 'current_credential'
		WHEN EXISTS (SELECT 1 FROM first_watch_bindings WHERE user_id = ?)
			THEN 'first_binding'
		WHEN EXISTS (SELECT 1 FROM watch_binding_state WHERE user_id = ?
			AND provider IN ('coros', 'garmin') AND provider_account_id <> '')
			THEN 'stored_binding_identity'
		WHEN EXISTS (
			SELECT 1 FROM onboarding_sync_sessions s JOIN onboarding_sync_work_items i ON i.session_id = s.session_id
			WHERE s.user_id = ? AND s.provider IN ('coros', 'garmin') AND s.binding_revision > 0
			AND i.kind IN ('activities', 'health', 'dashboard') AND i.status = 'done'
			AND i.fetch_credential LIKE CONCAT(s.provider, ':v1:range:', i.kind, ':%')
		) THEN 'completed_provider_fetch'
		WHEN EXISTS (SELECT 1 FROM watch_binding_state WHERE user_id = ?)
			OR EXISTS (SELECT 1 FROM provider_credentials WHERE user_id = ?)
			OR EXISTS (SELECT 1 FROM onboarding_sync_sessions WHERE user_id = ?)
			OR EXISTS (SELECT 1 FROM user_onboarding WHERE user_id = ? AND watch_ready = TRUE)
			THEN 'unverified_hint'
		ELSE 'none' END`, userID, userID, userID, userID, userID, userID, userID, userID).Scan(&row.Watch.Evidence).Error
	if err != nil {
		return row, err
	}
	switch row.Watch.Evidence {
	case "unverified_hint":
		row.Watch.Status, row.Watch.Points = "review", 0
	case "none":
		row.Watch.Status, row.Watch.Points = "no_evidence", 0
	}
	for _, reward := range []struct {
		kind string
		tier *NewcomerBackfillTier
	}{
		{PointTypeEarnRegister, &row.Register}, {PointTypeEarnWatchBind, &row.Watch},
	} {
		ledger, err := newcomerRewardLedger(tx, userID, reward.kind)
		if err != nil {
			return row, err
		}
		if ledger != nil {
			reward.tier.Status, reward.tier.Points = "already_paid", 0
			reward.tier.LedgerID, reward.tier.Ref = ledger.ID, ledger.Ref
		}
	}
	return row, nil
}

func (r *NewcomerBackfillReport) record(row NewcomerBackfillRow) {
	r.ResumeAfter = row.UserID
	r.Rows = append(r.Rows, row)
	r.Register.add(row.Register)
	r.Watch.add(row.Watch)
	if row.Watch.Status == "review" {
		r.Review++
	}
	if row.Watch.Evidence != "" {
		r.WatchEvidence[row.Watch.Evidence]++
	}
}

func (t *NewcomerBackfillTotals) add(tier NewcomerBackfillTier) {
	switch tier.Status {
	case "already_paid":
		t.Eligible++
		t.AlreadyPaid++
	case "eligible", "awarded":
		t.Eligible++
		t.Accounts++
		t.Points += tier.Points
	}
}

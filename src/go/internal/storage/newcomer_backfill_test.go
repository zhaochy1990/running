package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestNewcomerBackfillPreview(t *testing.T) {
	st := openNewcomerBackfillStore(t)
	ctx := t.Context()
	ids := st.seedAccounts(t, 11)
	credential := ProviderCredential{UserID: ids[0], Provider: "coros", Secret: []byte(`{"access_token":"test-token"}`), UpdatedAt: time.Now().UTC()}
	if err := st.SaveCredential(ctx, &credential); err != nil {
		t.Fatal(err)
	}
	seedBackfillFetch(t, st.Store, ids[1], OnboardingSyncItemDone)
	providerAccount := "legacy-watch-id"
	credential = ProviderCredential{UserID: ids[5], Provider: "garmin", ProviderUserID: &providerAccount,
		Secret: []byte(`{"oauth1":{"oauth_token":"test-token","oauth_token_secret":"test-secret"}}`), UpdatedAt: time.Now().UTC()}
	if err := st.SaveCredential(ctx, &credential); err != nil {
		t.Fatal(err)
	}
	if err := st.DisconnectWatch(ctx, ids[5], "garmin"); err != nil {
		t.Fatal(err)
	}
	credential.UserID = ids[6]
	if err := st.WatchLoginCredentials().SaveCredential(ctx, &credential); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteCredential(ctx, ids[6], "garmin"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta(ctx, ids[7], MetaKeyLastSyncTime, "2026-02-03T12:30:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCredential(ctx, &ProviderCredential{
		UserID: ids[8], Provider: "coros", Secret: []byte(`{"pwd_hash":"test-hash","access_token":""}`),
	}); err != nil {
		t.Fatal(err)
	}

	if err := st.db.Create(&UserOnboarding{UserID: ids[3], WatchReady: true}).Error; err != nil {
		t.Fatal(err)
	}
	seedBackfillFetch(t, st.Store, ids[9], OnboardingSyncItemGap)
	if err := st.SaveCredential(ctx, &ProviderCredential{
		UserID: ids[10], Provider: "garmin", Secret: []byte(`[]`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SettleRegistrationReceipt(ctx, RegistrationReceipt{
		UserID: ids[4], EventID: uuid.NewString(), RegisteredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	report, err := st.BackfillNewcomerPoints(ctx, st.options(ids))
	if err != nil {
		t.Fatal(err)
	}
	if report.Register != (NewcomerBackfillTotals{Eligible: 11, AlreadyPaid: 1, Accounts: 10, Points: 50}) ||
		report.Watch != (NewcomerBackfillTotals{Eligible: 6, AlreadyPaid: 1, Accounts: 5, Points: 25}) || report.Review != 3 {
		t.Fatalf("preview totals: %+v", report)
	}
	for i, status := range []string{"eligible", "eligible", "no_evidence", "review", "no_evidence", "eligible", "already_paid", "eligible", "review", "eligible", "review"} {
		if report.Rows[i].UserID != ids[i] || report.Rows[i].Watch.Status != status {
			t.Fatalf("row %d: %+v", i, report.Rows[i])
		}
	}
	if report.WatchEvidence["current_credential"] != 1 || report.WatchEvidence["completed_provider_fetch"] != 2 ||
		report.WatchEvidence["unverified_hint"] != 3 || report.WatchEvidence["none"] != 2 ||
		report.WatchEvidence["stored_binding_identity"] != 1 || report.WatchEvidence["first_binding"] != 1 || report.WatchEvidence["last_successful_watch_sync"] != 1 {
		t.Fatalf("watch evidence: %+v", report.WatchEvidence)
	}
	for i, id := range ids {
		points, err := st.ListPointTransactions(ctx, id, "", 10)
		wantBalance, wantRows := 0, 0
		if i == 4 || i == 6 {
			wantBalance, wantRows = 5, 1
		}
		if err != nil || points.Balance != wantBalance || len(points.Items) != wantRows ||
			report.Rows[i].Balance == nil || *report.Rows[i].Balance != wantBalance {
			t.Fatalf("preview changed ledger for %s: %+v, %v", id, points, err)
		}
	}
}

type newcomerBackfillFixture struct {
	*Store
	authSchema string
}

func openNewcomerBackfillStore(t *testing.T) newcomerBackfillFixture {
	t.Helper()
	st := openTestStore(t)
	for _, migrate := range []func(context.Context) error{
		st.AutoMigrateWatch, st.AutoMigrateUsers, st.AutoMigratePoints, st.AutoMigrateOnboardingSync,
	} {
		if err := migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	fixture := newcomerBackfillFixture{Store: st, authSchema: "auth_backfill_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	if err := st.db.Exec("CREATE DATABASE " + fixture.authSchema + " CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci").Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.db.Exec("DROP DATABASE " + fixture.authSchema).Error; err != nil {
			t.Error(err)
		}
	})
	for _, statement := range []string{
		`CREATE TABLE %s.auth_users (
			id VARCHAR(64) PRIMARY KEY, is_active BOOLEAN NOT NULL DEFAULT TRUE,
			user_type VARCHAR(32) NOT NULL DEFAULT 'regular', custom_attributes TEXT NOT NULL,
			created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL)`,
		`CREATE TABLE %s.auth_accounts (
			id VARCHAR(64) PRIMARY KEY, user_id VARCHAR(64) NOT NULL, provider_id VARCHAR(96) NOT NULL,
			provider_metadata TEXT NOT NULL, created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL,
			KEY (user_id))`,
		`CREATE TABLE %s.auth_user_wechat_links (
			user_id VARCHAR(64) NOT NULL, wechat_app_id VARCHAR(128) NOT NULL, openid VARCHAR(128) NOT NULL,
			created_at DATETIME(6) NOT NULL, PRIMARY KEY (user_id, wechat_app_id))`,
	} {
		if err := st.db.Exec(fmt.Sprintf(statement, fixture.authSchema)).Error; err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func (st newcomerBackfillFixture) seedAccounts(t *testing.T, count int) []string {
	t.Helper()
	prefix := uuid.New()
	ids := make([]string, count)
	for i := range ids {
		prefix[15] = byte(i + 1)
		ids[i] = prefix.String()
		if err := st.db.Exec(fmt.Sprintf(`INSERT INTO %s.auth_users (id, custom_attributes, created_at, updated_at)
			VALUES (?, '{}', '2026-01-01', '2026-01-01')`, st.authSchema), ids[i]).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(fmt.Sprintf(`INSERT INTO %s.auth_accounts (id, user_id, provider_id, provider_metadata, created_at, updated_at)
			VALUES (?, ?, 'password', '{}', '2026-01-01', '2026-01-01')`, st.authSchema), uuid.NewString(), ids[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

func seedBackfillFetch(t *testing.T, st *Store, id, status string) {
	t.Helper()
	session := OnboardingSyncSession{SessionID: uuid.NewString(), UserID: id, Provider: "garmin", BindingRevision: 1,
		AnchorDay: "2026-05-01", AnchorAtUTC: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	fetch := "garmin:v1:range:activities:2026-04-01..2026-05-01:obs=2026-04-01..2026-05-01:n=10"
	if status == OnboardingSyncItemGap {
		fetch += ":missing=1:reused=2"
	}
	item := OnboardingSyncWorkItem{SessionID: session.SessionID, Stage: OnboardingSyncStageRecentRaw, Status: status,
		Kind: OnboardingSyncItemKindActivities, RangeFrom: "2026-04-01", RangeTo: "2026-05-01", FetchCredential: &fetch}
	if err := st.db.Create(&session).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
}

func (st newcomerBackfillFixture) options(ids []string) NewcomerBackfillOptions {
	return NewcomerBackfillOptions{
		AuthSchema: st.authSchema,
		Before:     time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		FromUser:   ids[0], ThroughUser: ids[len(ids)-1], Limit: 100,
	}
}

func TestNewcomerBackfillApplyResumesAndReconciles(t *testing.T) {
	st := openNewcomerBackfillStore(t)
	ctx := t.Context()
	ids := st.seedAccounts(t, 6)
	seedBackfillFetch(t, st.Store, ids[1], OnboardingSyncItemDone)
	for _, fixture := range []struct {
		query string
		id    string
	}{
		{"DELETE FROM %s.auth_accounts WHERE user_id = ?", ids[0]},
		{`INSERT INTO %s.auth_user_wechat_links (user_id, wechat_app_id, openid, created_at)
			VALUES (?, 'test-wechat-app', UUID(), '2026-01-01')`, ids[0]},
		{"UPDATE %s.auth_users SET user_type = 'testing' WHERE id = ?", ids[2]},
		{"UPDATE %s.auth_users SET created_at = '2026-10-01' WHERE id = ?", ids[3]},
		{"UPDATE %s.auth_users SET is_active = FALSE WHERE id = ?", ids[4]},
		{"DELETE FROM %s.auth_accounts WHERE user_id = ?", ids[5]},
	} {
		if err := st.db.Exec(fmt.Sprintf(fixture.query, st.authSchema), fixture.id).Error; err != nil {
			t.Fatal(err)
		}
	}
	options := st.options(ids)
	options.BatchID = uuid.NewString()
	options.Limit = 1
	first, err := st.BackfillNewcomerPoints(ctx, options)
	if err != nil || !first.HasMore || first.ResumeAfter != ids[0] || first.Register.Points != 5 || first.Watch.Points != 0 {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	options.AfterUser = first.ResumeAfter

	trigger := "reject_backfill_" + strings.ReplaceAll(ids[1], "-", "")
	statement := fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON point_transactions FOR EACH ROW
		BEGIN IF NEW.user_id = '%s' AND NEW.type = 'earn_watch_bind'
		THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'test write interrupted'; END IF; END`, trigger, ids[1])
	db, err := st.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, statement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TRIGGER IF EXISTS " + trigger) })
	interrupted, err := st.BackfillNewcomerPoints(ctx, options)
	if err == nil || interrupted == nil || !interrupted.HasMore || interrupted.ResumeAfter != ids[0] || len(interrupted.Rows) != 0 {
		t.Fatalf("interrupted page: %+v, %v", interrupted, err)
	}
	assertBackfillPoints(t, st.Store, ids[1], 0, 0)
	if _, err := db.ExecContext(ctx, "DROP TRIGGER "+trigger); err != nil {
		t.Fatal(err)
	}
	last, err := st.BackfillNewcomerPoints(ctx, options)
	if err != nil || last.HasMore || last.ResumeAfter != ids[1] || last.Register.Points != 5 || last.Watch.Points != 5 ||
		last.Rows[0].Balance == nil || *last.Rows[0].Balance != 10 {
		t.Fatalf("resumed page: %+v, %v", last, err)
	}
	ledger := assertBackfillPoints(t, st.Store, ids[1], 2, 10)
	for _, item := range ledger {
		if item.Ref != "historical_backfill:"+options.BatchID || item.Remark == nil || !strings.Contains(*item.Remark, "历史补发") {
			t.Fatalf("ledger missing backfill source: %+v", item)
		}
	}

	options.AfterUser, options.Limit = "", 100
	replay, err := st.BackfillNewcomerPoints(ctx, options)
	if err != nil || len(replay.Rows) != 2 || replay.Register.Points != 0 || replay.Watch.Points != 0 ||
		replay.Register.AlreadyPaid != 2 || replay.Watch.AlreadyPaid != 1 || replay.Rows[1].Watch.Ref != ledger[0].Ref {
		t.Fatalf("replayed page: %+v, %v", replay, err)
	}
	assertBackfillPoints(t, st.Store, ids[0], 1, 5)
	assertBackfillPoints(t, st.Store, ids[1], 2, 10)
	for _, excluded := range ids[2:] {
		assertBackfillPoints(t, st.Store, excluded, 0, 0)
	}
}

func TestNewcomerBackfillSharesRealtimeRewards(t *testing.T) {
	st := openNewcomerBackfillStore(t)
	ctx := t.Context()
	ids := st.seedAccounts(t, 4)
	uid, inviter, erased, neverBound := ids[0], ids[1], ids[2], ids[3]
	now := time.Now().UTC()
	seedBackfillFetch(t, st.Store, uid, OnboardingSyncItemDone)
	code, err := st.IssueFriendInvitationCode(ctx, inviter)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := st.AcceptFriendInvitation(ctx, code, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	options := st.options(ids[:1])
	options.BatchID = uuid.NewString()
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		_, err := st.BackfillNewcomerPoints(ctx, options)
		errs <- err
	}()
	go func() {
		<-start
		errs <- st.WatchLoginCredentials().SaveCredential(ctx, &ProviderCredential{
			UserID: uid, Provider: "garmin", Secret: []byte("verified"), UpdatedAt: now,
		})
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	assertBackfillPoints(t, st.Store, uid, 2, 10)
	if err := st.SettleRegistrationReceipt(ctx, RegistrationReceipt{
		UserID: uid, EventID: uuid.NewString(), RegisteredAt: now, InvitationToken: token,
	}); err != nil {
		t.Fatal(err)
	}
	assertBackfillPoints(t, st.Store, inviter, 1, 10)
	assertBackfillPoints(t, st.Store, uid, 2, 10)

	if err := revokeAccountWrites(st.db, erased); err != nil {
		t.Fatal(err)
	}
	options = st.options(ids[2:])
	options.BatchID = uuid.NewString()
	report, err := st.BackfillNewcomerPoints(ctx, options)
	if err != nil || len(report.Rows) != 2 || report.Rows[0].Register.Status != "excluded" || report.Register.Points != 5 {
		t.Fatalf("erased account in batch: %+v, %v", report, err)
	}
	assertBackfillPoints(t, st.Store, erased, 0, 0)
	assertBackfillPoints(t, st.Store, neverBound, 1, 5)
	if err := st.WatchLoginCredentials().SaveCredential(ctx, &ProviderCredential{
		UserID: neverBound, Provider: "coros", Secret: []byte("verified"), UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	assertBackfillPoints(t, st.Store, neverBound, 2, 10)
}

func assertBackfillPoints(t *testing.T, st *Store, id string, rows, balance int) []*PointTransaction {
	t.Helper()
	points, err := st.ListPointTransactions(t.Context(), id, "", 10)
	if err != nil || len(points.Items) != rows || points.Balance != balance {
		t.Fatalf("ledger for %s: %+v, %v", id, points, err)
	}
	total := 0
	types := make(map[string]bool)
	for _, item := range points.Items {
		if types[item.Type] {
			t.Fatalf("duplicate %s reward for %s", item.Type, id)
		}
		types[item.Type] = true
		total += item.Amount
	}
	if total != points.Balance {
		t.Fatalf("ledger total %d disagrees with balance %d", total, points.Balance)
	}
	return points.Items
}

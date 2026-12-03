package storage

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCheckInRegistrationReceiptRetriesAfterBalanceWriteFailure(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	if err := store.AutoMigratePoints(ctx); err != nil {
		t.Fatal(err)
	}
	receipt := RegistrationReceipt{EventID: uuid.NewString(), UserID: uuid.NewString(), RegisteredAt: time.Now().UTC()}
	restoreBalanceWrites := rejectPointBalanceWrites(t, store, receipt.UserID)

	if err := store.SettleRegistrationReceipt(ctx, receipt); err == nil {
		t.Fatal("expected balance write to fail")
	}
	page, err := store.ListPointTransactions(ctx, receipt.UserID, "", 10)
	if err != nil || page.Balance != 0 || len(page.Items) != 0 {
		t.Fatalf("partial settlement: %+v (%v)", page, err)
	}
	restoreBalanceWrites()
	if err := store.SettleRegistrationReceipt(ctx, receipt); err != nil {
		t.Fatalf("retry settlement: %v", err)
	}
	second := receipt
	second.EventID = uuid.NewString()
	if err := store.SettleRegistrationReceipt(ctx, second); err != nil {
		t.Fatalf("accept second event for same user: %v", err)
	}
	page, err = store.ListPointTransactions(ctx, receipt.UserID, "", 10)
	if err != nil || page.Balance != 5 || len(page.Items) != 1 || page.Items[0].Ref != receipt.EventID {
		t.Fatalf("retried settlement: %+v (%v)", page, err)
	}
}

func TestCheckInInvitationReceiptRetriesAfterInviterBalanceWriteFailure(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	if err := store.AutoMigratePoints(ctx); err != nil {
		t.Fatal(err)
	}
	inviter := uuid.NewString()
	code, err := store.IssueFriendInvitationCode(ctx, inviter)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token, expiresAt, err := store.AcceptFriendInvitation(ctx, code, now.Add(-8*24*time.Hour))
	if err != nil || token == "" || !expiresAt.Before(now) {
		t.Fatalf("historical invitation: expiry=%v, err=%v", expiresAt, err)
	}
	receipt := RegistrationReceipt{
		EventID: uuid.NewString(), UserID: uuid.NewString(), RegisteredAt: expiresAt.Add(-time.Minute), InvitationToken: token,
	}
	restoreBalanceWrites := rejectPointBalanceWrites(t, store, inviter)

	if err := store.SettleRegistrationReceipt(ctx, receipt); err == nil {
		t.Fatal("expected inviter balance write to fail")
	}
	for _, user := range []string{inviter, receipt.UserID} {
		page, err := store.ListPointTransactions(ctx, user, "", 10)
		if err != nil || page.Balance != 0 || len(page.Items) != 0 {
			t.Fatalf("partial settlement: %+v (%v)", page, err)
		}
	}

	restoreBalanceWrites()
	for range 2 {
		if err := store.SettleRegistrationReceipt(ctx, receipt); err != nil {
			t.Fatalf("retry settlement: %v", err)
		}
	}
	summary, err := store.FriendInvitationSummary(ctx, inviter)
	if err != nil || summary.SuccessfulInvites != 1 || summary.RewardPoints != 10 {
		t.Fatalf("delayed settlement: %+v (%v)", summary, err)
	}
	page, err := store.ListPointTransactions(ctx, receipt.UserID, "", 10)
	if err != nil || page.Balance != 5 || len(page.Items) != 1 {
		t.Fatalf("retried registration reward: %+v (%v)", page, err)
	}
}

func rejectPointBalanceWrites(t *testing.T, store *Store, userID string) func() {
	t.Helper()
	db, err := store.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	trigger := "reject_point_balance_" + strings.ReplaceAll(userID, "-", "")
	query := fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON user_points FOR EACH ROW
		BEGIN IF NEW.user_id = '%s' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'balance unavailable'; END IF; END`, trigger, userID)
	if _, err := db.ExecContext(t.Context(), query); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TRIGGER IF EXISTS " + trigger) })
	return func() {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), "DROP TRIGGER "+trigger); err != nil {
			t.Fatal(err)
		}
	}
}

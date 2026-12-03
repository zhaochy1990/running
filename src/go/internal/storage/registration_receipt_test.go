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
	db, err := store.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	receipt := RegistrationReceipt{EventID: uuid.NewString(), UserID: uuid.NewString(), RegisteredAt: time.Now().UTC()}
	trigger := "reject_registration_balance_" + strings.ReplaceAll(receipt.UserID, "-", "")
	query := fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON user_points FOR EACH ROW
		BEGIN IF NEW.user_id = '%s' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'balance unavailable'; END IF; END`, trigger, receipt.UserID)
	if _, err := db.ExecContext(ctx, query); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP TRIGGER IF EXISTS " + trigger) })

	if err := store.SettleRegistrationReceipt(ctx, receipt); err == nil {
		t.Fatal("expected balance write to fail")
	}
	page, err := store.ListPointTransactions(ctx, receipt.UserID, "", 10)
	if err != nil || page.Balance != 0 || len(page.Items) != 0 {
		t.Fatalf("partial settlement: %+v (%v)", page, err)
	}
	if _, err := db.ExecContext(ctx, "DROP TRIGGER "+trigger); err != nil {
		t.Fatal(err)
	}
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

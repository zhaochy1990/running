package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
)

const registrationReceiptPath = "/api/internal/registration-receipts"

func TestE2E_CheckIns_RegistrationReceiptSettlesOnce(t *testing.T) {
	e := newCheckInE2EServer(t)
	token := e.token(t)
	if status, body := e.send(t, http.MethodPost, "/api/users/me/check-ins", token); status != http.StatusOK {
		t.Fatalf("check-in: %d %v", status, body)
	}

	eventID := uuid.NewString()
	payload, err := json.Marshal(map[string]string{
		"event_id": eventID, "user_id": e.userID, "registered_at": "2026-11-29T01:30:00Z",
		"invitation_token": "optional-running-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := e.send(t, http.MethodPost, registrationReceiptPath, token); status != http.StatusForbidden {
		t.Fatalf("user JWT reached internal endpoint: %d", status)
	}

	const deliveries = 6
	var requests sync.WaitGroup
	for range deliveries {
		requests.Go(func() {
			if status := deliverRegistrationReceipt(t, e.base, payload); status != http.StatusNoContent {
				t.Errorf("delivery: status %d", status)
			}
		})
	}
	requests.Wait()

	status, points := e.send(t, http.MethodGet, "/api/users/me/points", token)
	rows, _ := points["transactions"].([]any)
	if status != http.StatusOK || points["balance"] != float64(6) || len(rows) != 2 {
		t.Fatalf("points: %d %v", status, points)
	}
	transactions := make(map[string]map[string]any)
	for _, row := range rows {
		tx := row.(map[string]any)
		transactions[tx["type"].(string)] = tx
	}
	registered := transactions["earn_register"]
	if registered["amount"] != float64(5) || registered["ref"] != eventID || registered["remark"] != "注册奖励" || registered["created_at"] != "2026-11-29T01:30:00Z" {
		t.Fatalf("registration ledger: %v", registered)
	}
	if transactions["earn_checkin"]["amount"] != float64(1) {
		t.Fatalf("check-in ledger: %v", transactions["earn_checkin"])
	}
	otherUser := uuid.NewString()
	otherReceipt := fmt.Appendf(nil, `{"event_id":%q,"user_id":%q,"registered_at":"2026-11-29T02:30:00Z"}`, uuid.NewString(), otherUser)
	if got := deliverRegistrationReceipt(t, e.base, otherReceipt); got != http.StatusNoContent {
		t.Fatalf("another user's receipt status: %d", got)
	}
	conflictingReceipt := fmt.Appendf(nil, `{"event_id":%q,"user_id":%q,"registered_at":"2026-11-29T02:30:00Z"}`, eventID, otherUser)
	if got := deliverRegistrationReceipt(t, e.base, conflictingReceipt); got != http.StatusConflict {
		t.Fatalf("reuse of another account's event ID: %d", got)
	}
}

func deliverRegistrationReceipt(t *testing.T, base string, payload []byte) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+registrationReceiptPath, bytes.NewReader(payload))
	if err != nil {
		t.Error(err)
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", testToken)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	_ = response.Body.Close()
	return response.StatusCode
}

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

const (
	invitationsPath        = "/api/users/me/invitations"
	validateInvitationPath = "/api/public/invitations/validate"
	acceptInvitationPath   = "/api/public/invitations/accept"
)

func TestE2E_CheckIns_FriendInvitationSettlesOnRegistration(t *testing.T) {
	e := newCheckInE2EServer(t)
	inviter := e.token(t)
	if status, _ := e.send(t, http.MethodPost, invitationsPath+"/code", ""); status != http.StatusUnauthorized {
		t.Fatalf("anonymous code issue: %d", status)
	}
	code := issueInvitationCode(t, e, inviter)
	if repeated := issueInvitationCode(t, e, inviter); repeated != code {
		t.Fatal("reissuing changed the share code")
	}

	input := map[string]string{"channel": "wechat_friend", "code": code}
	if status, validation := e.sendInvitation(t, validateInvitationPath, input); status != http.StatusOK || len(validation) != 1 || validation["valid"] != true {
		t.Fatalf("validation: %d %v", status, validation)
	}
	first, _ := acceptInvitation(t, e, code)
	forwarded, _ := acceptInvitation(t, e, code)
	assertInvitationRewards(t, e, inviter, 0, 0)

	newUser := *e
	newUser.userID = uuid.NewString()
	registeredAt := time.Now().UTC()
	eventID := uuid.NewString()
	for range 2 {
		if status := deliverFriendRegistration(t, e, eventID, newUser.userID, registeredAt, first); status != http.StatusNoContent {
			t.Fatalf("registration receipt: %d", status)
		}
	}

	assertInvitationRewards(t, e, inviter, 1, 10)
	assertSingleReward(t, e, inviter, "earn_invite", "邀请好友奖励", 10)
	assertSingleReward(t, e, newUser.token(t), "earn_register", "注册奖励", 5)
	if status := deliverFriendRegistration(t, e, uuid.NewString(), uuid.NewString(), time.Now(), forwarded); status != http.StatusNoContent {
		t.Fatalf("forwarded code registration: %d", status)
	}
	assertInvitationRewards(t, e, inviter, 2, 20)
}

func TestE2E_CheckIns_FriendInvitationConcurrentAttribution(t *testing.T) {
	e := newCheckInE2EServer(t)
	other := *e
	other.userID = uuid.NewString()
	firstBearer, secondBearer := e.token(t), other.token(t)
	first, _ := acceptInvitation(t, e, issueInvitationCode(t, e, firstBearer))
	second, _ := acceptInvitation(t, e, issueInvitationCode(t, e, secondBearer))
	newUser := *e
	newUser.userID = uuid.NewString()
	registeredAt := time.Now()
	var deliveries sync.WaitGroup
	for _, token := range []string{first, second} {
		deliveries.Go(func() {
			eventID := uuid.NewString()
			for range 2 {
				if status := deliverFriendRegistration(t, e, eventID, newUser.userID, registeredAt, token); status != http.StatusNoContent {
					t.Errorf("concurrent receipt: %d", status)
				}
			}
		})
	}
	deliveries.Wait()
	assertSingleReward(t, e, newUser.token(t), "earn_register", "注册奖励", 5)

	successful := 0
	for _, bearer := range []string{firstBearer, secondBearer} {
		status, summary := e.send(t, http.MethodGet, invitationsPath, bearer)
		if status != http.StatusOK {
			t.Fatalf("summary: %d %v", status, summary)
		}
		count, _ := summary["successful_invites"].(float64)
		successful += int(count)
		if count == 1 {
			assertSingleReward(t, e, bearer, "earn_invite", "邀请好友奖励", 10)
		} else {
			status, points := e.send(t, http.MethodGet, "/api/users/me/points", bearer)
			if status != http.StatusOK || points["balance"] != float64(0) {
				t.Fatalf("losing invitation: %d %v", status, points)
			}
		}
	}
	if successful != 1 {
		t.Fatalf("successful invitations across both inviters: %d", successful)
	}
}

func TestE2E_CheckIns_InvalidFriendInvitationsDoNotBlockRegistration(t *testing.T) {
	e := newCheckInE2EServer(t)
	inviter := e.token(t)
	code := issueInvitationCode(t, e, inviter)
	for _, channel := range []string{"wechat_timeline", "social_qr", ""} {
		for _, path := range []string{validateInvitationPath, acceptInvitationPath} {
			if status, body := e.sendInvitation(t, path, map[string]string{"channel": channel, "code": code}); status != http.StatusOK || body["valid"] != false || len(body) != 1 {
				t.Fatalf("public channel %q on %s: %d %v", channel, path, status, body)
			}
		}
	}

	token, expiresAt := acceptInvitation(t, e, code)
	sigStart := strings.LastIndex(token, ".") + 1
	tampered := token[:sigStart] + strings.Repeat("A", len(token)-sigStart)
	now := time.Now()
	for _, tc := range []struct {
		name    string
		token   string
		at      time.Time
		invitee string
	}{
		{name: "no credential", at: now, invitee: uuid.NewString()},
		{name: "expired", token: token, at: expiresAt, invitee: uuid.NewString()},
		{name: "registration before acceptance", token: token, at: expiresAt.Add(-7*24*time.Hour - time.Microsecond), invitee: uuid.NewString()},
		{name: "modified signature", token: tampered, at: now, invitee: uuid.NewString()},
		{name: "share code sent as credential", token: code, at: now, invitee: uuid.NewString()},
		{name: "self invitation", token: token, at: now, invitee: e.userID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := *e
			user.userID = tc.invitee
			if status := deliverFriendRegistration(t, e, uuid.NewString(), user.userID, tc.at, tc.token); status != http.StatusNoContent {
				t.Fatalf("registration receipt: %d", status)
			}
			assertSingleReward(t, e, user.token(t), "earn_register", "注册奖励", 5)
			if tc.name == "no credential" {
				if status := deliverFriendRegistration(t, e, uuid.NewString(), user.userID, now, token); status != http.StatusNoContent {
					t.Fatalf("repeat receipt: %d", status)
				}
				assertSingleReward(t, e, user.token(t), "earn_register", "注册奖励", 5)
			}
		})
	}
	assertInvitationRewards(t, e, inviter, 0, 0)
}

func (e *checkInE2EServer) sendInvitation(t *testing.T, path string, input map[string]string) (int, map[string]any) {
	t.Helper()
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.base+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil && response.StatusCode != http.StatusNotFound {
		t.Fatal(err)
	}
	return response.StatusCode, body
}

func issueInvitationCode(t *testing.T, e *checkInE2EServer, bearer string) string {
	t.Helper()
	status, body := e.send(t, http.MethodPost, invitationsPath+"/code", bearer)
	code, _ := body["code"].(string)
	if status != http.StatusOK || code == "" || len(body) != 1 {
		t.Fatalf("issue code: %d %v", status, body)
	}
	return code
}

func acceptInvitation(t *testing.T, e *checkInE2EServer, code string) (string, time.Time) {
	t.Helper()
	status, body := e.sendInvitation(t, acceptInvitationPath, map[string]string{"channel": "wechat_friend", "code": code})
	token, _ := body["invitation_token"].(string)
	expiry, _ := body["expires_at"].(string)
	expiresAt, err := time.Parse(time.RFC3339Nano, expiry)
	if status != http.StatusOK || body["valid"] != true || token == "" || len(body) != 3 || err != nil ||
		time.Until(expiresAt) < 7*24*time.Hour-time.Minute || time.Until(expiresAt) > 7*24*time.Hour {
		t.Fatalf("accept: %d %v", status, body)
	}
	return token, expiresAt
}

func deliverFriendRegistration(t *testing.T, e *checkInE2EServer, eventID, userID string, registeredAt time.Time, token string) int {
	t.Helper()
	payload := fmt.Appendf(nil, `{"event_id":%q,"user_id":%q,"registered_at":%q,"invitation_token":%q}`,
		eventID, userID, registeredAt.UTC().Format(time.RFC3339Nano), token)
	return deliverRegistrationReceipt(t, e.base, payload)
}

func assertInvitationRewards(t *testing.T, e *checkInE2EServer, bearer string, count, total int) {
	t.Helper()
	status, body := e.send(t, http.MethodGet, invitationsPath, bearer)
	if status != http.StatusOK || body["successful_invites"] != float64(count) || body["reward_points"] != float64(total) || len(body) > 3 {
		t.Fatalf("invitation summary: %d %v", status, body)
	}
}

func assertSingleReward(t *testing.T, e *checkInE2EServer, bearer, kind, remark string, amount int) {
	t.Helper()
	status, body := e.send(t, http.MethodGet, "/api/users/me/points", bearer)
	rows, _ := body["transactions"].([]any)
	if status != http.StatusOK || len(rows) != 1 || body["balance"] != float64(amount) {
		t.Fatalf("points: %d %v", status, body)
	}
	row := rows[0].(map[string]any)
	if row["type"] != kind || row["amount"] != float64(amount) || row["remark"] != remark {
		t.Fatalf("reward: %v", row)
	}
}

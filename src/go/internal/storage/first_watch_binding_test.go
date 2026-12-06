package storage_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/storage"
)

const watchRewardAudience = "watch-reward-test"

type verifiedWatchLogin struct{ store *storage.Store }

func (l verifiedWatchLogin) Login(ctx context.Context, provider, uid, _, _, _ string) (api.WatchLoginResult, error) {
	credential := storage.ProviderCredential{UserID: uid, Provider: provider, Secret: []byte("credential"), UpdatedAt: time.Now().UTC()}
	err := l.store.WatchLoginCredentials(nil).SaveCredential(ctx, &credential)
	return api.WatchLoginResult{Success: err == nil}, err
}

func TestCheckInWatchBindingRewardRetriesAfterMySQLFailure(t *testing.T) {
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN to run the watch binding E2E")
	}
	store, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	for _, migrate := range []func(context.Context) error{store.AutoMigrateWatch, store.AutoMigratePoints, store.AutoMigrateUsers} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	router := api.NewService(api.Config{
		Auth:          api.NewAuthenticator("internal-test-token", api.NewJWTVerifierFromKey(&key.PublicKey, "auth-service", watchRewardAudience)),
		UserStore:     store,
		CheckInStore:  store,
		ProviderLogin: verifiedWatchLogin{store: store},
	}).Router()

	for _, target := range []struct{ operation, table string }{
		{"INSERT", "user_points"},
		{"UPDATE", "user_onboarding"},
	} {
		t.Run(target.table, func(t *testing.T) {
			uid := uuid.NewString()
			token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"sub": uid, "iss": "auth-service", "aud": watchRewardAudience, "exp": time.Now().Add(time.Hour).Unix(),
			}).SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			trigger := "reject_watch_reward_" + strings.ReplaceAll(uid, "-", "")
			query := fmt.Sprintf(`CREATE TRIGGER %s BEFORE %s ON %s FOR EACH ROW
				BEGIN IF NEW.user_id = '%s' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'test write unavailable'; END IF; END`,
				trigger, target.operation, target.table, uid)
			if _, err := db.ExecContext(t.Context(), query); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = db.Exec("DROP TRIGGER IF EXISTS " + trigger) })

			if response := sendWatchRewardRequest(t, router, token, http.MethodPost, "/api/users/me/watch/login"); response.Code != http.StatusInternalServerError {
				t.Fatalf("expected database failure: %d %s", response.Code, response.Body)
			}
			if got, err := store.GetCredential(t.Context(), uid, "coros"); err != nil || got != nil {
				t.Fatalf("credential survived failed transaction: %v, %v", got != nil, err)
			}
			if binding, err := store.GetWatchBinding(t.Context(), uid); err != nil || binding != nil {
				t.Fatalf("binding survived failed transaction: %v, %v", binding, err)
			}
			assertWatchRewardPoints(t, router, token, 0)
			if _, err := db.ExecContext(t.Context(), "DROP TRIGGER "+trigger); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if response := sendWatchRewardRequest(t, router, token, http.MethodPost, "/api/users/me/watch/login"); response.Code != http.StatusOK {
					t.Fatalf("retry binding: %d %s", response.Code, response.Body)
				}
			}
			assertWatchRewardPoints(t, router, token, 5)
			onboarding, err := store.GetUserOnboarding(t.Context(), uid)
			if err != nil || onboarding == nil || !onboarding.WatchReady {
				t.Fatalf("retry did not mark the watch connected: %v, %v", onboarding, err)
			}
		})
	}

	refreshOnly := uuid.NewString()
	credential := storage.ProviderCredential{UserID: refreshOnly, Provider: "coros", Secret: []byte("credential"), UpdatedAt: time.Now().UTC()}
	if err := store.SaveCredential(ctx, &credential); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListPointTransactions(ctx, refreshOnly, "", 10)
	if err != nil || page.Balance != 0 || len(page.Items) != 0 {
		t.Fatalf("ordinary credential save produced a reward: %+v, %v", page, err)
	}
}

func sendWatchRewardRequest(t *testing.T, router http.Handler, token, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(`{"provider":"coros","email":"runner@example.test","password":"verified"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func assertWatchRewardPoints(t *testing.T, router http.Handler, token string, balance int) {
	t.Helper()
	response := sendWatchRewardRequest(t, router, token, http.MethodGet, "/api/users/me/points")
	var points struct {
		Balance      int
		Transactions []struct{ Type string }
	}
	if err := json.Unmarshal(response.Body.Bytes(), &points); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || points.Balance != balance || len(points.Transactions) != balance/5 {
		t.Fatalf("points: %d %s", response.Code, response.Body)
	}
	if balance > 0 && points.Transactions[0].Type != storage.PointTypeEarnWatchBind {
		t.Fatalf("unexpected reward: %s", response.Body)
	}
}

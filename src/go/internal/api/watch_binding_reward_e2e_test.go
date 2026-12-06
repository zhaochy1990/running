package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/provider"
	"github.com/zhaochy1990/stride/internal/provider/coros"
	"github.com/zhaochy1990/stride/internal/provider/garmin"
	"github.com/zhaochy1990/stride/internal/storage"
)

const watchLoginPath = "/api/users/me/watch/login"

type watchRewardProviders map[string]provider.Provider

func (p watchRewardProviders) Login(ctx context.Context, name, userID, email, password, region string) (WatchLoginResult, error) {
	watch, ok := p[name]
	if !ok {
		return WatchLoginResult{}, fmt.Errorf("unknown provider %q", name)
	}
	result, err := watch.Login(ctx, userID, provider.LoginCredentials{Email: email, Password: password, Region: region})
	return WatchLoginResult{Success: result.Success, UserID: result.UserID, Region: result.Region, Message: result.Message}, err
}

func newWatchRewardE2E(t *testing.T, garminProfileDenied *atomic.Bool) *checkInE2EServer {
	t.Helper()
	return newCheckInE2EServerWithConfig(t, func(cfg *Config, store *storage.Store) {
		for _, migrate := range []func(context.Context) error{store.AutoMigrateWatch, store.AutoMigrateUsers} {
			if err := migrate(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		credentials := store.WatchLoginCredentials(nil)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /account/login", func(w http.ResponseWriter, r *http.Request) {
			var payload struct{ Pwd string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "bad login payload", http.StatusBadRequest)
				return
			}
			switch payload.Pwd {
			case coros.HashPassword("valid-password"):
				_, _ = io.WriteString(w, `{"result":"0000","data":{"accessToken":"test-token","userId":"watch-user"}}`)
			case coros.HashPassword("missing-token"):
				_, _ = io.WriteString(w, `{"result":"0000","data":{"userId":"watch-user"}}`)
			default:
				_, _ = io.WriteString(w, `{"result":"denied","message":"invalid credential"}`)
			}
		})
		mux.HandleFunc("GET /account/query", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"result":"0000","data":{}}`)
		})
		corosUpstream := httptest.NewServer(mux)
		t.Cleanup(corosUpstream.Close)
		corosWatch := coros.New(store, coros.NewStorageCredentialStore(credentials), coros.WithClientFactory(func(c coros.Credentials, save coros.CredentialSaver) *coros.Client {
			return coros.NewClient(c, coros.WithBases(map[string]string{"global": corosUpstream.URL}),
				coros.WithHTTPClient(corosUpstream.Client()), coros.WithRequestDelay(0), coros.WithCredentialSaver(save))
		}))
		garminClient := newWatchRewardGarminClient(t, garminProfileDenied)
		garminWatch := garmin.New(store, garmin.NewStorageCredentialStore(credentials), garmin.WithClientFactory(func(c garmin.Credentials, save garmin.CredentialSaver) *garmin.Client {
			return garmin.NewClient(c, garmin.WithHTTPClient(garminClient), garmin.WithRequestDelay(0), garmin.WithCredentialSaver(save))
		}))
		cfg.ProviderLogin = watchRewardProviders{"coros": corosWatch, "garmin": garminWatch}
	})
}

func watchRewardLogin(ctx context.Context, base, token, providerName, password string) (int, error) {
	body := fmt.Sprintf(`{"provider":%q,"email":"runner@example.test","password":%q}`, providerName, password)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+watchLoginPath, strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(response.Body)
		return response.StatusCode, fmt.Errorf("watch login: %s", detail)
	}
	return response.StatusCode, nil
}

func TestE2E_CheckIns_FirstWatchBindingAward(t *testing.T) {
	var garminProfileDenied atomic.Bool
	e := newWatchRewardE2E(t, &garminProfileDenied)
	token := e.token(t)
	if status, body := e.sendBody(t, http.MethodPost, "/api/users/me/profile", token, validProfileBody); status != http.StatusOK {
		t.Fatalf("save profile: %d %v", status, body)
	}
	if status, body := e.send(t, http.MethodPost, "/api/users/me/onboarding/complete", token); status != http.StatusOK {
		t.Fatalf("complete onboarding: %d %v", status, body)
	}
	assertWatchRewardLedger(t, e, token, 0)
	for _, password := range []string{"invalid-password", "missing-token"} {
		if status, err := watchRewardLogin(t.Context(), e.base, token, "coros", password); status != http.StatusBadRequest {
			t.Fatalf("failed binding: %d %v", status, err)
		}
	}
	assertWatchRewardLedger(t, e, token, 0)

	garminProfileDenied.Store(true)
	if status, err := watchRewardLogin(t.Context(), e.base, token, "garmin", "valid-password"); status != http.StatusBadRequest {
		t.Fatalf("failed Garmin profile verification: %d %v", status, err)
	}
	garminProfileDenied.Store(false)
	assertWatchRewardLedger(t, e, token, 0)
	if status, watch := e.send(t, http.MethodGet, "/api/users/me/watch", token); status != http.StatusOK || watch["logged_in"] != false {
		t.Fatalf("failed verification left an active binding: %d %v", status, watch)
	}

	var requests sync.WaitGroup
	for range 5 {
		requests.Go(func() {
			if status, err := watchRewardLogin(t.Context(), e.base, token, "coros", "valid-password"); status != http.StatusOK || err != nil {
				t.Errorf("concurrent binding: %d %v", status, err)
			}
		})
	}
	requests.Wait()
	ref := assertWatchRewardLedger(t, e, token, 5)
	if status, body := e.send(t, http.MethodDelete, "/api/users/me/watch", token); status != http.StatusOK {
		t.Fatalf("disconnect: %d %v", status, body)
	}
	if status, err := watchRewardLogin(t.Context(), e.base, token, "coros", "valid-password"); status != http.StatusOK || err != nil {
		t.Fatalf("rebind: %d %v", status, err)
	}
	if status, err := watchRewardLogin(t.Context(), e.base, token, "garmin", "valid-password"); status != http.StatusOK || err != nil {
		t.Fatalf("bind second provider: %d %v", status, err)
	}
	if got := assertWatchRewardLedger(t, e, token, 5); got != ref {
		t.Fatalf("binding again changed the first reward ref: %q to %q", ref, got)
	}

	registration := fmt.Appendf(nil, `{"event_id":%q,"user_id":%q,"registered_at":"2026-11-23T01:00:00Z"}`, uuid.NewString(), e.userID)
	for range 2 {
		if status := deliverRegistrationReceipt(t, e.base, registration); status != http.StatusNoContent {
			t.Fatalf("delayed registration receipt: %d", status)
		}
	}
	if got := assertWatchRewardLedger(t, e, token, 10); got != ref {
		t.Fatalf("delayed registration changed the binding reward ref: %q to %q", ref, got)
	}
}

func assertWatchRewardLedger(t *testing.T, e *checkInE2EServer, token string, balance int) string {
	t.Helper()
	status, points := e.send(t, http.MethodGet, "/api/users/me/points", token)
	rows, _ := points["transactions"].([]any)
	if status != http.StatusOK || points["balance"] != float64(balance) || len(rows) != balance/5 {
		t.Fatalf("points ledger: %d %+v", status, points)
	}
	if balance == 0 {
		return ""
	}
	rewards := make(map[string]map[string]any)
	for _, row := range rows {
		tx := row.(map[string]any)
		rewards[tx["type"].(string)] = tx
	}
	watch := rewards["earn_watch_bind"]
	if watch["amount"] != float64(5) || watch["remark"] != "首次绑表奖励" {
		t.Fatalf("first binding ledger: %+v", watch)
	}
	if balance == 10 && rewards["earn_register"]["amount"] != float64(5) {
		t.Fatalf("registration ledger: %+v", rewards["earn_register"])
	}
	ref, _ := watch["ref"].(string)
	if _, err := uuid.Parse(ref); err != nil {
		t.Fatalf("invalid watch reward ref: %q", ref)
	}
	return ref
}

type watchRewardRoundTripper struct {
	upstream *url.URL
	base     http.RoundTripper
}

func (t watchRewardRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	rewritten := request.Clone(request.Context())
	rewritten.URL.Scheme = t.upstream.Scheme
	rewritten.URL.Host = t.upstream.Host
	rewritten.Host = t.upstream.Host
	return t.base.RoundTrip(rewritten)
}

func newWatchRewardGarminClient(t *testing.T, profileDenied *atomic.Bool) *http.Client {
	t.Helper()
	responses := map[string]string{
		"/oauth_consumer.json":                   `{"consumer_key":"test-key","consumer_secret":"test-secret"}`,
		"/mobile/sso/en/sign-in":                 `<html></html>`,
		"/mobile/api/login":                      `{"responseStatus":{"type":"SUCCESSFUL"},"serviceTicketId":"ST-123"}`,
		"/portal/sso/embed":                      `ok`,
		"/oauth-service/oauth/preauthorized":     `oauth_token=test-oauth&oauth_token_secret=test-oauth-secret`,
		"/oauth-service/oauth/exchange/user/2.0": `{"token_type":"Bearer","access_token":"test-bearer","expires_in":3600}`,
		"/userprofile-service/socialProfile":     `{"displayName":"test-display","userName":"garmin-runner"}`,
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/userprofile-service/socialProfile" && profileDenied.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: watchRewardRoundTripper{upstream: base, base: upstream.Client().Transport}}
}

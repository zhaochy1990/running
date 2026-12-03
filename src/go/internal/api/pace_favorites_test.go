package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

const paceFavoritesPath = "/api/users/me/pace-calculator/favorites"

func paceFavoriteRequest(router http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func TestPaceFavoritesAuthentication(t *testing.T) {
	h := newHarness(t)
	router := NewService(Config{Auth: h.svc.auth, PaceFavoriteStore: &storage.Store{}}).Router()
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		path := paceFavoritesPath
		if method == http.MethodDelete {
			path += "/42"
		}
		resp := paceFavoriteRequest(router, method, path, "", "")
		if resp.Code != http.StatusUnauthorized {
			t.Errorf("%s anonymous: got %d, want 401", method, resp.Code)
		}
	}
	token := h.userToken(t, uuid.NewString())
	resp := paceFavoriteRequest(router, http.MethodPost, paceFavoritesPath, token, `{"name":"快跑","calculation":{"mode":"time","distance":"10","time":"","pace":"5:60"}}`)
	var body map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || resp.Code != http.StatusUnprocessableEntity || body["code"] != "invalid_calculation" {
		t.Fatalf("invalid pace: got %d %s", resp.Code, resp.Body.String())
	}
}

type paceFavoriteTestItem struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	CreatedAt   time.Time       `json:"created_at"`
	Calculation json.RawMessage `json:"calculation"`
}

func TestPaceFavoritesMySQL(t *testing.T) {
	dsn := os.Getenv("STRIDE_WORKER_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set STRIDE_WORKER_TEST_MYSQL_DSN to run pace favorite API tests")
	}
	h := newHarness(t)
	open := func() http.Handler {
		store, err := storage.Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.AutoMigrateUsers(t.Context()); err != nil {
			t.Fatal(err)
		}
		return NewService(Config{Auth: h.svc.auth, PaceFavoriteStore: store}).Router()
	}
	deviceA, deviceB := open(), open()
	accountA, accountB := h.userToken(t, uuid.NewString()), h.userToken(t, uuid.NewString())
	create := func(device http.Handler, token, name, calculation string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"name":%q,"calculation":%s}`, name, calculation)
		return paceFavoriteRequest(device, http.MethodPost, paceFavoritesPath, token, body)
	}
	list := func(device http.Handler, token string) []paceFavoriteTestItem {
		t.Helper()
		resp := paceFavoriteRequest(device, http.MethodGet, paceFavoritesPath, token, "")
		var body struct{ Favorites []paceFavoriteTestItem }
		if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil || resp.Code != http.StatusOK || body.Favorites == nil {
			t.Fatalf("list: got %d %s", resp.Code, resp.Body.String())
		}
		return body.Favorites
	}
	decodeFavorite := func(resp *httptest.ResponseRecorder) paceFavoriteTestItem {
		t.Helper()
		var item paceFavoriteTestItem
		if err := json.Unmarshal(resp.Body.Bytes(), &item); err != nil || item.ID == "" || item.CreatedAt.IsZero() {
			t.Fatalf("favorite response: got %d %s", resp.Code, resp.Body.String())
		}
		return item
	}

	legacy := `{"mode":"segment","segments":[{"id":3,"end":"05.0","pace":"5:00","terrain":"上坡","note":"补水"},{"end":"10","pace":"4:50"}]}`
	expected := `{"mode":"segment","segments":[{"end":"05.0","pace":"5:00","terrain":"上坡","note":"补水"},{"end":"10","pace":"4:50"}]}`
	sameCalculation := func(raw json.RawMessage, want string) {
		t.Helper()
		var actual, expected any
		if json.Unmarshal(raw, &actual) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(actual, expected) {
			t.Fatalf("calculation got %s, want %s", raw, want)
		}
	}
	responses := make(chan *httptest.ResponseRecorder, 8)
	for i := range cap(responses) {
		go func() {
			device := deviceA
			if i%2 == 0 {
				device = deviceB
			}
			responses <- create(device, accountA, "山路 🏃 ", legacy)
		}()
	}
	createdCount := 0
	var favorite paceFavoriteTestItem
	for range cap(responses) {
		resp := <-responses
		switch resp.Code {
		case http.StatusCreated:
			createdCount++
		case http.StatusOK:
		default:
			t.Errorf("concurrent retry: got %d %s", resp.Code, resp.Body.String())
			continue
		}
		item := decodeFavorite(resp)
		if favorite.ID != "" && item.ID != favorite.ID {
			t.Errorf("retry returned %s after %s", item.ID, favorite.ID)
		}
		favorite = item
	}
	if createdCount != 1 {
		t.Fatalf("created %d copies after retries", createdCount)
	}
	if got := list(deviceB, accountA); len(got) != 1 || got[0].ID != favorite.ID || got[0].Name != "山路 🏃 " {
		t.Fatalf("other device list: %+v", got)
	} else {
		sameCalculation(got[0].Calculation, expected)
	}
	if got := list(deviceB, accountB); len(got) != 0 {
		t.Fatalf("other account list: %+v", got)
	}
	remove := func(device http.Handler, token string) int {
		return paceFavoriteRequest(device, http.MethodDelete, paceFavoritesPath+"/"+favorite.ID, token, "").Code
	}
	if code := remove(deviceB, accountB); code != http.StatusNotFound {
		t.Fatalf("cross-account delete: got %d, want 404", code)
	}

	quickModes := []string{
		`{"mode":"pace","distance":"42.195","time":"3:30","pace":""}`,
		`{"mode":"time","distance":"1.609344","time":"","pace":"5:00/ km"}`,
		`{"mode":"distance","distance":"","time":"0:59:59","pace":"5:59"}`,
	}
	for i := range 18 {
		calculation := quickModes[i%len(quickModes)]
		response := create(deviceA, accountA, fmt.Sprintf("quick %d", i), calculation)
		if response.Code != http.StatusCreated {
			t.Fatalf("quick mode: got %d %s", response.Code, response.Body.String())
		}
		sameCalculation(decodeFavorite(response).Calculation, calculation)
	}
	for i := range cap(responses) {
		go func() {
			device := deviceA
			if i%2 == 0 {
				device = deviceB
			}
			responses <- create(device, accountA, fmt.Sprintf("candidate %d", i), quickModes[0])
		}()
	}
	createdCount = 0
	for range cap(responses) {
		resp := <-responses
		switch resp.Code {
		case http.StatusCreated:
			createdCount++
		case http.StatusConflict:
			if !strings.Contains(resp.Body.String(), "pace_favorite_limit") {
				t.Errorf("unexpected conflict %s", resp.Body.String())
			}
		default:
			t.Errorf("concurrent add: got %d %s", resp.Code, resp.Body.String())
		}
	}
	if createdCount != 1 {
		t.Fatalf("created %d favorites with one slot left", createdCount)
	}
	if got := list(deviceB, accountA); len(got) != 20 || !strings.HasPrefix(got[0].Name, "candidate ") || got[19].ID != favorite.ID {
		t.Fatalf("favorites ordered newest first: %+v", got)
	}
	if resp := create(deviceB, accountA, "extra", quickModes[0]); resp.Code != http.StatusConflict {
		t.Fatalf("21st favorite: got %d %s", resp.Code, resp.Body.String())
	}
	if resp := create(deviceB, accountA, "山路 🏃 ", expected); resp.Code != http.StatusOK || decodeFavorite(resp).ID != favorite.ID {
		t.Fatalf("retry at capacity: got %d %s", resp.Code, resp.Body.String())
	}
	if code := remove(deviceB, accountA); code != http.StatusNoContent {
		t.Fatalf("owner delete: got %d, want 204", code)
	}
	if got := list(deviceA, accountA); len(got) != 19 || got[18].ID == favorite.ID {
		t.Fatalf("list after delete: %+v", got)
	}
	if resp := create(deviceA, accountA, "extra", quickModes[0]); resp.Code != http.StatusCreated {
		t.Fatalf("add after delete: got %d %s", resp.Code, resp.Body.String())
	}
}

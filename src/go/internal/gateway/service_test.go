package gateway

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestActivityTrialAndCoachExecution(t *testing.T) {
	ctx := context.Background()
	store := gatewayTestDatabase(t)
	must(t, store.AutoMigrateGateway(ctx))

	user := uuid.NewString()
	target := "/api/" + user + "/activities/shared-label"
	upstream := func(secret, note string) string {
		database := gatewayTestDatabase(t)
		must(t, database.AutoMigrateWatch(ctx))
		date := time.Date(2026, time.January, 1, 16, 1, 0, 0, time.UTC)
		must(t, database.UpsertActivity(ctx, &storage.Activity{
			UserID: user, LabelID: "shared-label", SportType: 100, Date: date,
			SyncedAt: date, Provider: "coros",
		}, nil, nil, nil))
		found, err := database.SetActivityFeelNote(ctx, user, "shared-label", note)
		must(t, err)
		equal(t, true, found)
		origin := api.NewService(api.Config{Auth: api.NewAuthenticator(secret, nil), ActivityStore: database})
		server := httptest.NewServer(origin.Router())
		t.Cleanup(server.Close)
		return server.URL
	}
	prod, testing := upstream("p", "prod original"), upstream("t", "testing original")
	t.Setenv("GATEWAY_TEST_PROD", "p")
	t.Setenv("GATEWAY_TEST_TESTING", "t")
	service, err := New(store, Config{
		Sources:     SourcePolicy{"prod": {prod: {"GATEWAY_TEST_PROD"}}, "testing": {testing: {"GATEWAY_TEST_TESTING"}}},
		CoachSource: "testing", CoachToken: "coach", CoachVersions: map[string]uint64{"get_activity_details": 1},
		AdminGrants: map[string]map[string]AdminGrant{"operator": {
			"prod":    {Access: []string{"read", "write"}, Athletes: []string{user}},
			"testing": {Access: []string{"read", "write"}, Athletes: []string{user}},
		}},
	})
	must(t, err)
	signer, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	publicPath := filepath.Join(t.TempDir(), "gateway-public.pem")
	public, err := x509.MarshalPKIXPublicKey(&signer.PublicKey)
	must(t, err)
	must(t, os.WriteFile(publicPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}), 0600))
	verifier, err := api.NewJWTVerifier(publicPath, "gateway-fixture", "gateway-athlete", "gateway-admin")
	must(t, err)
	auth := api.NewAuthenticator("", verifier)
	router := service.Router(auth.RequireAdmin(), api.AdminCallerID, func(c *gin.Context) { c.Status(200) })
	token := func(audience, role string) string {
		value, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": "gateway-fixture", "aud": audience, "sub": "operator",
			"role": role, "exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString(signer)
		must(t, err)
		return value
	}
	adminToken := token("gateway-admin", "admin")
	userToken := token("gateway-athlete", "user")

	request := func(method, path, auth string, payload any, status int) []byte {
		t.Helper()
		raw, err := json.Marshal(payload)
		must(t, err)
		req := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
		switch auth {
		case "admin":
			req.Header.Set("Authorization", "Bearer "+adminToken)
		case "user":
			req.Header.Set("Authorization", "Bearer "+userToken)
		default:
			req.Header.Set("X-Gateway-Token", auth)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		equal(t, status, rec.Code, rec.Body.String())
		return rec.Body.Bytes()
	}
	call := func(method, path, auth string, payload any, status int) map[string]any {
		t.Helper()
		var body map[string]any
		must(t, json.Unmarshal(request(method, path, auth, payload, status), &body))
		return body
	}

	prefix := "/api/admin/coach"
	for id, source := range map[string]DataSource{
		"prod":    {Name: "Production fixture", BaseURL: prod, CredentialRef: "GATEWAY_TEST_PROD"},
		"testing": {Name: "Testing fixture", BaseURL: testing, CredentialRef: "GATEWAY_TEST_TESTING"},
	} {
		path := prefix + "/data-sources/" + id
		call("PUT", path, "admin", map[string]any{"revision": 0, "config": source}, 200)
		call("POST", path+"/publish", "admin", map[string]int{"revision": 1}, 200)
	}
	activityTools := ActivityTools()
	for id, tool := range activityTools {
		path := prefix + "/tools/" + id
		call("PUT", path, "admin", map[string]any{"revision": 0, "config": tool}, 200)
		call("POST", path+"/publish", "admin", map[string]int{"revision": 1}, 200)
	}
	versionsPath := prefix + "/tools/versions"
	versions := []storage.GatewayToolVersion{{ToolID: "set_activity_feel", Version: 1}, {ToolID: "get_activity_details", Version: 1}, {ToolID: "set_activity_feel", Version: 1}}
	var records []map[string]any
	must(t, json.Unmarshal(request("POST", versionsPath, "admin", versions, 200), &records))
	equal(t, len(versions), len(records))
	for i, pin := range versions {
		equal(t, pin.ToolID, records[i]["tool_id"])
		equal(t, float64(pin.Version), records[i]["version"])
		raw, err := json.Marshal(activityTools[pin.ToolID])
		must(t, err)
		var expected map[string]any
		must(t, json.Unmarshal(raw, &expected))
		equal(t, expected, records[i]["config"])
	}
	request("GET", prefix+"/tools/get_activity_details/versions/1", "admin", nil, 404)
	source := call("GET", prefix+"/data-sources/testing/versions/1", "admin", nil, 200)
	equal(t, "Testing fixture", source["config"].(map[string]any)["name"])
	equal(t, "[]", string(request("POST", versionsPath, "admin", []storage.GatewayToolVersion{}, 200)))
	call("POST", versionsPath, "user", versions, 403)
	call("POST", versionsPath, "admin", nil, 400)
	call("POST", versionsPath, "admin", []storage.GatewayToolVersion{{ToolID: "get_activity_details"}}, 400)

	trial := func(source, tool string, input map[string]any) TrialRequest {
		return TrialRequest{DataSourceID: source, ToolID: tool, ToolVersion: 1, Context: map[string]any{"user_id": user}, Input: input}
	}
	write := trial("prod", "set_activity_feel", map[string]any{"labelId": "shared-label", "feelNote": "new prod note"})
	confirmation := call("POST", prefix+"/tool-trials", "admin", write, 200)["confirmation"].(map[string]any)
	equal(t, target, confirmation["target"])
	equal(t, map[string]any{"feel_note": "new prod note"}, confirmation["body"])
	write.ConfirmationID = confirmation["id"].(string)
	equal(t, "ok", call("POST", prefix+"/tool-trials", "admin", write, 200)["outcome"])
	equal(t, "confirmation_invalid", call("POST", prefix+"/tool-trials", "admin", write, 409)["outcome"])
	read := trial("prod", "get_activity_details", map[string]any{"labelId": "shared-label"})
	result := call("POST", prefix+"/tool-trials", "admin", read, 200)
	equal(t, "new prod note", result["output"].(map[string]any)["activity"].(map[string]any)["feel_note"])
	coach := CoachRequest{ToolID: read.ToolID, ToolVersion: 1, ContextRef: CoachContext{UserID: user}, TurnID: "thread:turn", Input: read.Input}
	result = call("POST", "/internal/coach/tool-calls", "coach", coach, 200)
	equal(t, "testing", result["data_source_id"])
	equal(t, "testing original", result["output"].(map[string]any)["activity"].(map[string]any)["feel_note"])
	equal(t, "2026-01-02T00:01:00+08:00", result["output"].(map[string]any)["coach"].(map[string]any)["date"])
	audit := call("GET", prefix+"/tool-calls/"+result["call_id"].(string), "admin", nil, 200)
	equal(t, float64(1), audit["data_source_version"])
	equal(t, "coach", audit["entry_point"])
	equal(t, "thread:turn", audit["turn_id"])
	equal(t, nil, audit["output"])

	readTool := ActivityTools()["get_activity_details"]
	readTool.OutputSchema = json.RawMessage(`{"type":"object","required":["missing"]}`)
	readTool.NotFoundAsEmpty = false
	call("PUT", prefix+"/tools/get_activity_details", "admin", map[string]any{"revision": 1, "config": readTool}, 200)
	call("PUT", prefix+"/tools/get_activity_details", "admin", map[string]any{"revision": 1, "config": readTool}, 409)
	call("POST", versionsPath, "admin", []storage.GatewayToolVersion{{ToolID: "get_activity_details", Version: 1}, {ToolID: "get_activity_details", Version: 2}}, 404)
	draft := read
	draft.ToolVersion, draft.DraftRevision = 0, 2
	equal(t, "invalid_output", call("POST", prefix+"/tool-trials", "admin", draft, 502)["outcome"])
	equal(t, "ok", call("POST", "/internal/coach/tool-calls", "coach", coach, 200)["outcome"])
	coach.ToolVersion = 2
	equal(t, "forbidden", call("POST", "/internal/coach/tool-calls", "coach", coach, 403)["outcome"])
	call("POST", "/internal/coach/tool-calls", "wrong-token", coach, 401)
	call("GET", prefix+"/tools", "coach", nil, 401)
	call("POST", prefix+"/tool-trials", "user", read, 403)

	empty := trial("testing", "get_activity_details", map[string]any{"labelId": "absent"})
	equal(t, "empty", call("POST", prefix+"/tool-trials", "admin", empty, 200)["outcome"])
	denied := empty
	denied.Context = map[string]any{"user_id": uuid.NewString()}
	equal(t, "forbidden", call("POST", prefix+"/tool-trials", "admin", denied, 403)["outcome"])
	empty.Input["labelId"] = 52
	equal(t, "invalid_input", call("POST", prefix+"/tool-trials", "admin", empty, 400)["outcome"])
	empty.Input = map[string]any{"labelId": "shared-label", "user_id": uuid.NewString()}
	equal(t, "invalid_input", call("POST", prefix+"/tool-trials", "admin", empty, 400)["outcome"])

	writeTesting := trial("testing", "set_activity_feel", map[string]any{"labelId": "shared-label", "feelNote": "new testing note"})
	equal(t, "ok", call("POST", prefix+"/tool-trials", "admin", writeTesting, 200)["outcome"])
	read.DataSourceID = "testing"
	result = call("POST", prefix+"/tool-trials", "admin", read, 200)
	equal(t, "new testing note", result["output"].(map[string]any)["activity"].(map[string]any)["feel_note"])
	read.DataSourceID = "prod"
	result = call("POST", prefix+"/tool-trials", "admin", read, 200)
	equal(t, "new prod note", result["output"].(map[string]any)["activity"].(map[string]any)["feel_note"])

}

func gatewayTestDatabase(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv("GATEWAY_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set GATEWAY_TEST_MYSQL_DSN to an isolated MySQL database")
	}
	cfg, err := mysql.ParseDSN(dsn)
	must(t, err)
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	must(t, err)
	t.Cleanup(func() { must(t, admin.Close()) })
	cfg.DBName = "gateway_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE DATABASE " + cfg.DBName)
	must(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec("DROP DATABASE " + cfg.DBName)
		must(t, err)
	})
	store, err := storage.Open(cfg.FormatDSN())
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	return store
}

func TestGatewayTemplatesPublishable(t *testing.T) {
	for id, tool := range ToolTemplates() {
		t.Run(id, func(t *testing.T) {
			_, err := compileTool(tool)
			must(t, err)
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal(t *testing.T, want, got any, detail ...string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("got %#v, want %#v %s", got, want, strings.Join(detail, " "))
	}
}

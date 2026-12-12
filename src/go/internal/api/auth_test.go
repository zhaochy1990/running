package api

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/zhaochy1990/stride/internal/httplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestNewJWTVerifierFromKeyWithAdminRejectsSharedAudience(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	if _, err := NewJWTVerifierFromKeyWithAdmin(&key.PublicKey, testIssuer, testAudience, testAudience); err == nil {
		t.Fatal("expected shared user/admin audience to be rejected")
	}
}

// The auth-service stamps `aud = client_id`, so the data plane accepts every
// legitimate first-party client. A comma-separated user-audience list must
// accept any one of them and reject unknown audiences.
func TestJWTVerifierAcceptsAnyUserAudience(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	verifier, err := NewJWTVerifierFromKeyWithAdmin(&key.PublicKey, testIssuer, "stride,mini-program-client", "")
	if err != nil {
		t.Fatalf("verifier: %v", err)
	}

	sign := func(aud string) string {
		t.Helper()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"sub": "user-1",
			"iss": testIssuer,
			"aud": aud,
			"exp": time.Now().Add(time.Hour).Unix(),
			"iat": time.Now().Unix(),
		})
		s, err := tok.SignedString(key)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		return s
	}

	for _, aud := range []string{"stride", "mini-program-client"} {
		caller, err := verifier.Verify(sign(aud))
		if err != nil {
			t.Fatalf("expected aud %q accepted, got %v", aud, err)
		}
		if caller.UserID != "user-1" {
			t.Fatalf("sub = %q", caller.UserID)
		}
	}

	if _, err := verifier.Verify(sign("other-client")); err == nil {
		t.Fatal("expected unknown audience rejected")
	}
}

func TestGatewayCallLoggingRequiresInternalAuthentication(t *testing.T) {
	core, records := observer.New(zap.InfoLevel)
	router := gin.New()
	router.Use(httplog.Middleware(zap.New(core)))
	health := func(c *gin.Context) { c.Status(http.StatusOK) }
	router.GET("/health", health)
	router.GET("/internal", NewAuthenticator("fixture-internal", nil).middleware(), health)

	const callID = "fcb9df58-9670-4c42-8c0e-7d4eff1e7608"
	for _, test := range []struct {
		path, token, header string
		want                any
	}{
		{"/internal", "fixture-internal", callID, callID},
		{"/internal", "fixture-internal", "invalid", nil},
		{"/internal", "bad-token", callID, nil},
		{"/health", "", callID, nil},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		request.Header.Set("X-Stride-Gateway-Call-Id", test.header)
		request.Header.Set("X-Internal-Token", test.token)
		router.ServeHTTP(httptest.NewRecorder(), request)
		logs := records.TakeAll()
		if len(logs) != 1 {
			t.Fatalf("expected an access log, got %d", len(logs))
		}
		if actual := logs[0].ContextMap()["gateway_call_id"]; actual != test.want {
			t.Errorf("gateway call ID = %v, want %v", actual, test.want)
		}
	}
}

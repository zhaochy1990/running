package httplog

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestGatewayCallIDInAccessLog(t *testing.T) {
	core, records := observer.New(zap.InfoLevel)
	router := gin.New()
	router.Use(Middleware(zap.New(core)))
	router.GET("/health", func(c *gin.Context) { c.Status(http.StatusOK) })

	const callID = "fcb9df58-9670-4c42-8c0e-7d4eff1e7608"
	for _, header := range []string{callID, "arbitrary-input", ""} {
		request := httptest.NewRequest(http.MethodGet, "/health", nil)
		request.Header.Set("X-Stride-Gateway-Call-Id", header)
		router.ServeHTTP(httptest.NewRecorder(), request)
	}

	logs := records.All()
	if len(logs) != 3 {
		t.Fatalf("expected 3 access logs, got %d", len(logs))
	}
	if actual := logs[0].ContextMap()["gateway_call_id"]; actual != callID {
		t.Errorf("gateway call ID = %v, want %s", actual, callID)
	}
	for _, entry := range logs[1:] {
		if _, exists := entry.ContextMap()["gateway_call_id"]; exists {
			t.Error("access log includes an invalid or missing gateway call ID")
		}
	}
}

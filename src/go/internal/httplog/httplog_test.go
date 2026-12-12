package httplog

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRouteMiddlewareRedactsRequestDetails(t *testing.T) {
	core, records := observer.New(zap.InfoLevel)
	router := gin.New()
	router.Use(RouteMiddleware(zap.New(core)))
	router.GET("/tools/:id", func(c *gin.Context) { c.Status(http.StatusOK) })
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/tools/private-id?private=parameter", nil))

	logs := records.All()
	if len(logs) != 1 {
		t.Fatalf("expected an access log, got %d", len(logs))
	}
	fields := logs[0].ContextMap()
	if fields["path"] != "/tools/:id" || fields["query"] != nil {
		t.Errorf("unexpected route or query: %v", fields)
	}
}

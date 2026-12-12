package gateway

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhaochy1990/stride/internal/api"
	"github.com/zhaochy1990/stride/internal/storage"
)

func TestCheckUpstreamsAuthenticatesBothStrideAPIs(t *testing.T) {
	startAPI := func(token string) string {
		api := api.NewService(api.Config{
			Auth:           api.NewAuthenticator(token, nil),
			CoachToolStore: &storage.Store{},
		})
		server := httptest.NewServer(api.Router())
		t.Cleanup(server.Close)
		return server.URL
	}
	sources := SourcePolicy{
		"prod":    {startAPI("prod-fixture"): {"GATEWAY_CHECK_PROD_TOKEN"}},
		"testing": {startAPI("testing-fixture"): {"GATEWAY_CHECK_TESTING_TOKEN"}},
	}
	t.Setenv("GATEWAY_CHECK_PROD_TOKEN", "prod-fixture")
	t.Setenv("GATEWAY_CHECK_TESTING_TOKEN", "testing-fixture")
	if err := CheckUpstreams(context.Background(), sources); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GATEWAY_CHECK_TESTING_TOKEN", "invalid-fixture-token")
	err := CheckUpstreams(context.Background(), sources)
	if err == nil || !strings.Contains(err.Error(), "testing Stride API credential") ||
		!strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), "invalid-fixture-token") {
		t.Fatalf("expected a redacted testing credential error, got %v", err)
	}
}

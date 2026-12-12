package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
)

func CheckUpstreams(ctx context.Context, sources SourcePolicy) error {
	if err := validatePolicy(Config{Sources: sources}); err != nil {
		return err
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, source := range []string{"prod", "testing"} {
		if len(sources[source]) == 0 {
			return fmt.Errorf("Gateway has no Stride API origin for %s", source)
		}
		for origin, refs := range sources[source] {
			if len(refs) == 0 {
				return fmt.Errorf("Gateway has no Stride API credential reference for %s", source)
			}
			if err := checkUpstream(ctx, client, origin+"/health", "", http.StatusOK); err != nil {
				return fmt.Errorf("%s Stride API health: %w", source, err)
			}
			for _, ref := range refs {
				token := os.Getenv(ref)
				if token == "" {
					return fmt.Errorf("Gateway credential %s for %s is empty", ref, source)
				}
				profile := origin + "/api/internal/coach/users/" + uuid.Nil.String() + "/profile"
				if err := checkUpstream(ctx, client, profile, token, http.StatusBadRequest); err != nil {
					return fmt.Errorf("%s Stride API credential %s: %w", source, ref, err)
				}
			}
		}
	}
	return nil
}

func checkUpstream(ctx context.Context, client *http.Client, url, token string, wantStatus int) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("could not construct the request")
	}
	if token != "" {
		request.Header.Set("X-Internal-Token", token)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != wantStatus {
		return fmt.Errorf("HTTP %d, expected %d", response.StatusCode, wantStatus)
	}
	if token != "" {
		var body struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(io.LimitReader(response.Body, 1024)).Decode(&body); err != nil || body.Error != "invalid user" {
			return fmt.Errorf("unexpected Coach tool endpoint response")
		}
	}
	return nil
}

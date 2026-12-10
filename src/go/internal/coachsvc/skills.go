package coachsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type TrialFailure struct {
	HTTPStatus int    `json:"-"`
	Code       string `json:"error"`
	Status     string `json:"status"`
	TraceID    string `json:"trace_id"`
	DurationMS int64  `json:"duration_ms"`
}

func (e *TrialFailure) Error() string { return e.Code }

type SkillsClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewSkillsClient(baseURL, token string) *SkillsClient {
	return &SkillsClient{strings.TrimRight(baseURL, "/"), token, &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s *SkillsClient) Request(ctx context.Context, method, operation, generation string, body any, output any) error {
	if s.baseURL == "" || s.token == "" {
		return &Unavailable{Err: errors.New("skills runtime is not configured")}
	}
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+"/api/internal/coach/"+operation, payload)
	if err != nil {
		return err
	}
	req.Header.Set("X-Internal-Token", s.token)
	req.Header.Set("X-Coach-Skills-Generation", generation)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return &Unavailable{Err: err}
	}
	defer resp.Body.Close()
	const maxBytes = 12 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return &Unavailable{Err: errors.New("invalid skills runtime response")}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if operation == "skill-trials" || operation == "tool-trials" {
			var failure TrialFailure
			if json.Unmarshal(data, &failure) == nil && failure.TraceID != "" && failure.Status != "" && failure.Status == failure.Code {
				failure.HTTPStatus = resp.StatusCode
				return &failure
			}
		}
		if resp.StatusCode >= 500 || resp.StatusCode < 400 {
			return &Unavailable{Err: fmt.Errorf("skills runtime returned %d", resp.StatusCode)}
		}
		return &ResponseError{StatusCode: resp.StatusCode, Method: method, Path: operation, Detail: detailText(data)}
	}
	if err := json.Unmarshal(data, output); err != nil {
		return &Unavailable{Err: errors.New("invalid skills runtime response")}
	}
	return nil
}

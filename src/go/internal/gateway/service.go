package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/logging"
	"github.com/zhaochy1990/stride/internal/storage"
	"go.uber.org/zap"
)

const bodyLimit = 1 << 20
const outputLimit = 4 << 20

type Service struct {
	store            *storage.Store
	config           Config
	client           *http.Client
	skillTrialClient *http.Client
}

func New(store *storage.Store, config Config) (*Service, error) {
	if err := validatePolicy(config); err != nil {
		return nil, err
	}
	client := newUpstreamClient(8 * time.Second)
	trialClient := &http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect, Timeout: 70 * time.Second}
	return &Service{store: store, config: config, client: client, skillTrialClient: trialClient}, nil
}

func newUpstreamClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type TrialRequest struct {
	DataSourceID   string         `json:"data_source_id"`
	ToolID         string         `json:"tool_id"`
	ToolVersion    uint64         `json:"tool_version,omitempty"`
	DraftRevision  uint64         `json:"draft_revision,omitempty"`
	Context        map[string]any `json:"context"`
	Input          map[string]any `json:"input"`
	ConfirmationID string         `json:"confirmation_id,omitempty"`
}

type CoachContext struct {
	UserID string `json:"user_id"`
	AsOf   string `json:"asof,omitempty"`
}

type CoachRequest struct {
	ToolID       string         `json:"tool_id"`
	ToolVersion  uint64         `json:"tool_version"`
	Input        map[string]any `json:"input"`
	ContextRef   CoachContext   `json:"context_ref"`
	TurnID       string         `json:"turn_id"`
	SkillID      string         `json:"skill_id,omitempty"`
	SkillVersion uint64         `json:"skill_version,omitempty"`
}

type Confirmation struct {
	ID         string          `json:"id"`
	SourceName string          `json:"data_source_name"`
	Origin     string          `json:"origin"`
	Method     string          `json:"method"`
	Target     string          `json:"target"`
	Body       json.RawMessage `json:"body"`
	ExpiresAt  time.Time       `json:"expires_at"`
}

type result struct {
	storage.GatewayCall
	Output       json.RawMessage `json:"output,omitempty"`
	Error        string          `json:"error,omitempty"`
	Detail       string          `json:"detail,omitempty"`
	Confirmation *Confirmation   `json:"confirmation,omitempty"`
}

type execution struct {
	TrialRequest
	actor, turnID, entryPoint, asof string
	sourceVersion                   uint64
	skillID                         string
	skillVersion                    uint64
}

func (s *Service) execute(ctx context.Context, request execution) (result, int) {
	call := storage.GatewayCall{
		ID: uuid.NewString(), ToolID: request.ToolID, ToolVersion: request.ToolVersion,
		DraftRevision: request.DraftRevision, DataSourceID: request.DataSourceID,
		EntryPoint: request.entryPoint, ActorID: request.actor, TurnID: request.turnID,
		SkillID: request.skillID, SkillVersion: request.skillVersion,
		StartedAt: time.Now().UTC(), Outcome: "started", Validation: "not_checked",
	}
	if err := s.store.StartGatewayCall(ctx, call); err != nil {
		slog.Error("gateway could not start audit record", "call_id", call.ID, "error", err)
		return rejected(call, 503, "audit_unavailable", "")
	}

	res, status := s.run(ctx, request, call)
	res.DurationMS = time.Since(call.StartedAt).Milliseconds()
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := s.store.FinishGatewayCall(auditCtx, res.GatewayCall); err != nil {
		slog.Error("gateway could not finalize audit record", "call_id", call.ID, "outcome", res.Outcome, "error", err)
	}
	logging.Default().Info("gateway tool call",
		zap.String("call_id", call.ID), zap.String("turn_id", call.TurnID),
		zap.String("entry_point", call.EntryPoint), zap.String("tool_id", call.ToolID),
		zap.Uint64("tool_version", call.ToolVersion), zap.Uint64("draft_revision", call.DraftRevision),
		zap.String("data_source", call.DataSourceID), zap.Uint64("source_version", res.SourceVersion),
		zap.Int("status", status), zap.Int("upstream_status", res.UpstreamCode),
		zap.String("outcome", res.Outcome), zap.Int64("duration_ms", res.DurationMS))
	return res, status
}

func (s *Service) run(ctx context.Context, req execution, call storage.GatewayCall) (result, int) {
	if req.entryPoint == "coach" && (req.ToolVersion == 0 || s.config.CoachVersions[req.ToolID] != req.ToolVersion) {
		return rejected(call, 403, "forbidden", "tool version is not granted to Coach")
	}
	if req.entryPoint == "coach" && req.skillID != "" {
		skill, err := s.readPublishedSkill(ctx, req.skillID, req.skillVersion)
		if err != nil {
			return rejectedLookup(call, err, "skill_version_not_found")
		}
		if !slices.ContainsFunc(skill.Dependencies, func(dependency skillDependency) bool {
			return dependency.ToolID == req.ToolID && dependency.Version == req.ToolVersion && dependency.Available
		}) {
			return rejected(call, 403, "forbidden", "tool is not declared by the skill")
		}
	}
	userID, ok := req.Context["user_id"].(string)
	parsedUser, err := uuid.Parse(userID)
	if !ok || err != nil || parsedUser.String() != userID || parsedUser == uuid.Nil {
		return rejected(call, 400, "invalid_context", "user_id must be a canonical athlete UUID")
	}
	if req.actor == "" || (req.entryPoint == "coach" && req.actor != userID) {
		return rejected(call, 403, "forbidden", "actor cannot operate on the target")
	}

	version := req.ToolVersion
	if req.DraftRevision != 0 {
		version = req.DraftRevision
	}
	record, err := s.store.GatewayConfig(ctx, toolKind, req.ToolID, version, req.DraftRevision == 0)
	if err != nil {
		return rejectedLookup(call, err, "tool_version_not_found")
	}
	sourceRecord, err := s.store.GatewayConfig(ctx, sourceKind, req.DataSourceID, req.sourceVersion, true)
	if err != nil {
		return rejectedLookup(call, err, "data_source_not_published")
	}
	call.SourceVersion = sourceRecord.Revision
	var source DataSource
	var contract Tool
	if decodeJSON(bytes.NewReader(record.Config), &contract) != nil || decodeJSON(bytes.NewReader(sourceRecord.Config), &source) != nil {
		return rejected(call, 500, "invalid_configuration", "")
	}
	credential, err := s.config.credential(req.DataSourceID, source)
	if err != nil {
		return rejected(call, 503, "data_source_unavailable", err.Error())
	}
	tool, err := compileTool(contract)
	if err != nil {
		return rejected(call, 422, "invalid_configuration", err.Error())
	}
	if req.Input == nil || tool.input.Validate(req.Input) != nil {
		return rejected(call, 400, "invalid_input", "input failed schema validation")
	}
	if req.entryPoint != "coach" && !s.config.adminAllows(req.actor, req.DataSourceID, tool.Access, userID) {
		return rejected(call, 403, "forbidden", "administrator cannot use this operation for the selected source and athlete")
	}
	if req.entryPoint != "admin" && tool.contextHasAsOf && req.asof != "" {
		req.Context["asof"] = req.asof
	}
	if tool.context.Validate(req.Context) != nil {
		return rejected(call, 400, "invalid_context", "context failed schema validation")
	}

	target, body, err := tool.request(req.Input, req.Context)
	if err != nil {
		return rejected(call, 400, "invalid_input", err.Error())
	}
	if req.entryPoint == "admin" && req.DataSourceID == "prod" && tool.Access == "write" {
		digest, err := confirmationDigest(call, source.BaseURL, tool.Method, target, body, credential)
		if err != nil {
			return rejected(call, 500, "invalid_configuration", "")
		}
		if req.ConfirmationID == "" {
			confirmation := Confirmation{
				ID: uuid.NewString(), SourceName: source.Name, Origin: source.BaseURL,
				Method: tool.Method, Target: target, Body: body, ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
			}
			if err := s.store.CreateGatewayConfirmation(ctx, confirmation.ID, digest, confirmation.ExpiresAt); err != nil {
				return rejected(call, 503, "confirmation_unavailable", "")
			}
			call.Outcome = "confirmation_required"
			return result{GatewayCall: call, Confirmation: &confirmation}, 200
		}
		used, err := s.store.UseGatewayConfirmation(ctx, req.ConfirmationID, digest)
		if err != nil {
			return rejected(call, 503, "confirmation_unavailable", "")
		}
		if !used {
			return rejected(call, 409, "confirmation_invalid", "request a new confirmation for this exact write")
		}
	} else if req.ConfirmationID != "" {
		return rejected(call, 409, "confirmation_invalid", "this request does not accept a confirmation")
	}
	return s.send(ctx, call, tool, source.BaseURL+target, credential, body)
}

func (t compiledTool) request(input, context map[string]any) (string, json.RawMessage, error) {
	path := t.Path
	for name, binding := range t.PathParams {
		var value string
		switch raw := binding.value(input, context).(type) {
		case string:
			value = raw
		case json.Number:
			if _, err := raw.Int64(); err == nil {
				value = raw.String()
			}
		}
		if !segmentPattern.MatchString(value) || value == "." || value == ".." {
			return "", nil, fmt.Errorf("invalid path parameter %s", name)
		}
		path = strings.ReplaceAll(path, "{"+name+"}", url.PathEscape(value))
	}
	query := url.Values{}
	for name, binding := range t.QueryParams {
		switch value := binding.value(input, context).(type) {
		case nil:
		case string, json.Number, bool, float64:
			query.Set(name, fmt.Sprint(value))
		default:
			return "", nil, fmt.Errorf("query parameter %s must be a scalar", name)
		}
	}
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	if len(t.BodyFields) == 0 {
		return path, nil, nil
	}
	object := make(map[string]any, len(t.BodyFields))
	for name, binding := range t.BodyFields {
		value := binding.value(input, context)
		if name == "feel_note" {
			note, ok := value.(string)
			note = strings.TrimSpace(note)
			if !ok || note == "" || utf8.RuneCountInString(note) > 500 {
				return "", nil, fmt.Errorf("feel_note must be 1–500 characters (non-blank)")
			}
			value = note
		}
		object[name] = value
	}
	body, err := json.Marshal(object)
	return path, body, err
}

func (p Parameter) value(input, context map[string]any) any {
	switch p.From {
	case "input":
		return input[p.Key]
	case "context":
		return context[p.Key]
	default:
		return p.Key
	}
}

func confirmationDigest(call storage.GatewayCall, origin, method, target string, body json.RawMessage, credential string) (string, error) {
	data, err := json.Marshal([]any{
		call.ActorID, call.DataSourceID, call.SourceVersion, call.ToolID, call.ToolVersion, call.DraftRevision,
		origin, method, target, body, fmt.Sprintf("%x", sha256.Sum256([]byte(credential))),
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func (s *Service) send(ctx context.Context, call storage.GatewayCall, tool compiledTool, target, token string, body json.RawMessage) (result, int) {
	request, err := http.NewRequestWithContext(ctx, tool.Method, target, bytes.NewReader(body))
	if err != nil {
		return rejected(call, 500, "invalid_configuration", "")
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("X-Internal-Token", token)
	request.Header.Set("X-Stride-Gateway-Call-Id", call.ID)
	response, err := s.client.Do(request)
	if err != nil {
		return rejected(call, 502, "upstream_unavailable", "")
	}
	defer response.Body.Close()

	call.UpstreamCode = response.StatusCode
	var data json.RawMessage
	switch {
	case response.StatusCode == http.StatusNoContent || (response.StatusCode == http.StatusNotFound && tool.NotFoundAsEmpty):
		data = json.RawMessage("null")
	case response.StatusCode == http.StatusNotFound:
		return rejected(call, 404, "record_not_found", "")
	case response.StatusCode == http.StatusForbidden:
		return rejected(call, 403, "forbidden", "")
	case response.StatusCode == http.StatusBadRequest:
		return rejected(call, 400, "upstream_rejected_input", "")
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return rejected(call, 502, "upstream_error", "")
	default:
		data, err = io.ReadAll(io.LimitReader(response.Body, outputLimit+1))
		if err != nil {
			return rejected(call, 502, "upstream_unavailable", "")
		}
	}
	var output any
	call.Validation = "invalid"
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var trailing any
	if len(data) > outputLimit || decoder.Decode(&output) != nil || decoder.Decode(&trailing) != io.EOF || tool.output.Validate(output) != nil {
		return rejected(call, 502, "invalid_output", "Stride API response failed output schema validation")
	}
	call.Validation = "valid"
	call.Outcome = "ok"
	if tool.Access == "read" {
		rows, array := output.([]any)
		if output == nil || (array && len(rows) == 0) {
			call.Outcome = "empty"
		}
	}
	return result{GatewayCall: call, Output: data}, 200
}

func rejected(call storage.GatewayCall, status int, code, detail string) (result, int) {
	call.Outcome = code
	return result{GatewayCall: call, Error: code, Detail: detail}, status
}

func rejectedLookup(call storage.GatewayCall, err error, code string) (result, int) {
	if errors.Is(err, storage.ErrGatewayNotFound) {
		return rejected(call, 404, code, "")
	}
	slog.Error("gateway catalog lookup failed", "call_id", call.ID, "error", err)
	return rejected(call, 503, "catalog_unavailable", "")
}

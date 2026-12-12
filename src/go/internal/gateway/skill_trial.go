package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

const skillTrialSource = "testing"
const maxSkillTrialCalls = 24
const maxSkillTrialEnvelope = 2 << 20

type skillTrialContext struct {
	UserID string `json:"user_id"`
	AsOf   string `json:"as_of"`
}

type skillTrialRequest struct {
	SkillID       string            `json:"skill_id"`
	DraftRevision uint64            `json:"draft_revision,omitempty"`
	SkillVersion  uint64            `json:"skill_version,omitempty"`
	Question      string            `json:"question"`
	Context       skillTrialContext `json:"context"`
}

type skillTrialTool struct {
	ToolID      string          `json:"tool_id"`
	Version     uint64          `json:"version"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type skillTrialDelegate struct {
	TrialID   string            `json:"trial_id"`
	ToolToken string            `json:"tool_token"`
	Snapshot  skillSnapshot     `json:"snapshot"`
	Question  string            `json:"question"`
	Context   skillTrialContext `json:"context"`
	Tools     []skillTrialTool  `json:"tools"`
}

type skillEvidence struct {
	ToolID  string `json:"tool_id"`
	Version uint64 `json:"version"`
	Status  string `json:"status"`
	CallID  string `json:"call_id,omitempty"`
}

type skillTrialResult struct {
	TrialID       string                `json:"trial_id"`
	SkillID       string                `json:"skill_id"`
	SkillVersion  uint64                `json:"skill_version,omitempty"`
	DraftRevision uint64                `json:"draft_revision,omitempty"`
	Digest        string                `json:"digest"`
	DataSourceID  string                `json:"data_source_id"`
	SourceVersion uint64                `json:"data_source_version"`
	Reply         string                `json:"reply,omitempty"`
	Outcome       string                `json:"outcome"`
	Error         string                `json:"error,omitempty"`
	DurationMS    int64                 `json:"duration_ms"`
	Evidence      []skillEvidence       `json:"evidence"`
	Trace         []storage.GatewayCall `json:"trace"`
	Issues        []skillIssue          `json:"issues"`
}

func (s *Service) startSkillTrial(c *gin.Context, actor string) {
	var request skillTrialRequest
	if !readJSON(c, &request) {
		return
	}
	athlete, uuidErr := uuid.Parse(request.Context.UserID)
	_, dateErr := time.Parse(time.DateOnly, request.Context.AsOf)
	question := strings.TrimSpace(request.Question)
	if !idPattern.MatchString(request.SkillID) || (request.SkillVersion == 0) == (request.DraftRevision == 0) ||
		uuidErr != nil || athlete == uuid.Nil || athlete.String() != request.Context.UserID || dateErr != nil || question == "" || len(question) > 8000 {
		c.JSON(400, gin.H{"error": "invalid_skill_trial", "detail": "请选择唯一版本，填写问题、测试运动员 UUID 和 YYYY-MM-DD 日期"})
		return
	}
	if actor == "" || (!s.config.adminAllows(actor, skillTrialSource, "read", athlete.String()) &&
		!s.config.adminAllows(actor, skillTrialSource, "write", athlete.String())) {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	if s.config.SkillTrialCoachURL == "" {
		c.JSON(503, gin.H{"error": "skill_trial_unavailable", "detail": "Coach 试跑服务未配置"})
		return
	}

	ctx := c.Request.Context()
	var snapshot skillSnapshot
	issues := []skillIssue{}
	if request.DraftRevision > 0 {
		v, err := s.validateSkill(ctx, request.SkillID, request.DraftRevision)
		if err != nil {
			writeStorageError(c, err)
			return
		}
		if !v.valid() {
			response := v.response()
			response["error"] = "invalid_skill"
			c.JSON(422, response)
			return
		}
		snapshot, issues = v.Snapshot, v.Issues
	} else {
		var err error
		snapshot, err = s.readPublishedSkill(ctx, request.SkillID, request.SkillVersion)
		if err != nil {
			writeStorageError(c, err)
			return
		}
	}
	tools, pins, scopeIssues, err := s.skillTrialTools(ctx, snapshot, actor, athlete.String())
	if err != nil {
		writeStorageError(c, err)
		return
	}
	issues = append(issues, scopeIssues...)
	for _, item := range issues {
		if item.Severity == "error" {
			c.JSON(422, gin.H{"error": "invalid_skill_trial", "issues": issues})
			return
		}
	}
	sourceRecord, err := s.store.GatewayConfig(ctx, sourceKind, skillTrialSource, 0, true)
	if errors.Is(err, storage.ErrGatewayNotFound) {
		c.JSON(422, gin.H{"error": "data_source_not_published", "detail": "请先发布 testing 数据源"})
		return
	}
	if err != nil {
		writeStorageError(c, err)
		return
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		c.JSON(503, gin.H{"error": "skill_trial_unavailable"})
		return
	}
	token := hex.EncodeToString(tokenBytes)
	delegate := skillTrialDelegate{uuid.NewString(), token, snapshot, question, request.Context, tools}
	raw, err := json.Marshal(delegate)
	if err != nil || len(raw) > maxSkillTrialEnvelope {
		c.JSON(422, gin.H{"error": "skill_trial_too_large", "detail": "试跑包与工具定义合计不能超过 2 MiB"})
		return
	}
	now := time.Now().UTC()
	trial := storage.GatewaySkillTrial{
		ID: delegate.TrialID, TokenDigest: skillTrialTokenDigest(token), ActorID: actor, AthleteID: athlete.String(),
		AsOf: request.Context.AsOf, SkillID: snapshot.SkillID, SkillVersion: snapshot.Version,
		DraftRevision: snapshot.DraftRevision, Digest: snapshot.Digest, SourceVersion: sourceRecord.Revision,
		ToolVersions: pins, StartedAt: now, ExpiresAt: now.Add(75 * time.Second),
	}
	if err := s.store.StartGatewaySkillTrial(ctx, trial); err != nil {
		writeStorageError(c, err)
		return
	}
	reply, outcome := s.delegateSkillTrial(ctx, trial.ID, raw)
	closed, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	if err := s.store.FinishGatewaySkillTrial(closed, trial.ID); err != nil {
		slog.Error("could not close skill trial", "trial_id", trial.ID, "error", err)
	}
	trace, err := s.store.GatewaySkillTrialCalls(closed, trial.ID)
	if err != nil {
		slog.Error("could not read skill trial trace", "trial_id", trial.ID, "error", err)
		reply, outcome = "", "audit_unavailable"
	}
	evidence, satisfied := skillTrialEvidence(snapshot, trace)
	if (outcome == "ok" || outcome == "evidence_incomplete") && !satisfied {
		reply, outcome = "本轮缺少必需证据，无法完成此回答。请查看证据状态和工具调用记录。", "evidence_incomplete"
	}
	res := skillTrialResult{
		TrialID: trial.ID, SkillID: trial.SkillID, SkillVersion: trial.SkillVersion, DraftRevision: trial.DraftRevision,
		Digest: trial.Digest, DataSourceID: skillTrialSource, SourceVersion: trial.SourceVersion,
		Reply: reply, Outcome: outcome, DurationMS: time.Since(now).Milliseconds(), Evidence: evidence, Trace: trace, Issues: issues,
	}
	if outcome != "ok" && outcome != "evidence_incomplete" {
		res.Error = outcome
		c.JSON(502, res)
		return
	}
	c.JSON(200, res)
}

func (s *Service) skillTrialTools(ctx context.Context, snapshot skillSnapshot, actor, athlete string) ([]skillTrialTool, json.RawMessage, []skillIssue, error) {
	tools := []skillTrialTool{}
	pins := make(map[string]uint64)
	issues := []skillIssue{}
	for _, dep := range snapshot.Dependencies {
		if !dep.Available {
			continue
		}
		if !s.config.adminAllows(actor, skillTrialSource, dep.Access, athlete) {
			severity := "warning"
			if dep.Required {
				severity = "error"
			}
			issues = append(issues, skillIssue{
				"config.yaml", "trial_access_forbidden", "当前管理员没有测试工具权限: " + dep.ToolID, severity,
			})
			continue
		}
		record, err := s.store.GatewayConfig(ctx, toolKind, dep.ToolID, dep.Version, true)
		if err != nil {
			return nil, nil, nil, err
		}
		var contract Tool
		if err := decodeJSON(bytes.NewReader(record.Config), &contract); err != nil {
			return nil, nil, nil, err
		}
		if contract.Access != dep.Access {
			return nil, nil, nil, fmt.Errorf("skill trial dependency access does not match published contract")
		}
		tools = append(tools, skillTrialTool{dep.ToolID, dep.Version, contract.Description, contract.InputSchema})
		pins[dep.ToolID] = dep.Version
	}
	raw, err := json.Marshal(pins)
	return tools, raw, issues, err
}

func skillTrialEvidence(snapshot skillSnapshot, trace []storage.GatewayCall) ([]skillEvidence, bool) {
	pins := make(map[string]uint64)
	for _, dep := range snapshot.Dependencies {
		pins[dep.ToolID] = dep.Version
	}
	items := make([]skillEvidence, 0, len(snapshot.RequiredEvidence))
	satisfied := true
	for _, id := range snapshot.RequiredEvidence {
		item := skillEvidence{ToolID: id, Version: pins[id], Status: "missing"}
		for _, call := range trace {
			if call.ToolID != item.ToolID || call.ToolVersion != item.Version {
				continue
			}
			if call.Validation == "valid" && (call.Outcome == "ok" || call.Outcome == "empty") {
				item.Status, item.CallID = "satisfied", call.ID
				break
			}
			item.Status, item.CallID = "failed", call.ID
		}
		if item.Status != "satisfied" {
			satisfied = false
		}
		items = append(items, item)
	}
	return items, satisfied
}

func (s *Service) delegateSkillTrial(ctx context.Context, trialID string, raw []byte) (string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.config.SkillTrialCoachURL+"/api/internal/coach/skill-trials", bytes.NewReader(raw))
	if err != nil {
		return "", "invalid_configuration"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", s.config.SkillTrialToken)
	res, err := s.skillTrialClient.Do(req)
	if err != nil {
		return "", "coach_unavailable"
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "coach_trial_failed"
	}
	raw, err = io.ReadAll(io.LimitReader(res.Body, bodyLimit+1))
	if err != nil || len(raw) > bodyLimit {
		return "", "invalid_coach_response"
	}
	var reply struct {
		TrialID string `json:"trial_id"`
		Reply   string `json:"reply"`
		Outcome string `json:"outcome"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.TrialID != trialID || strings.TrimSpace(reply.Reply) == "" ||
		(reply.Outcome != "ok" && reply.Outcome != "evidence_incomplete") {
		return "", "invalid_coach_response"
	}
	return reply.Reply, reply.Outcome
}

func skillTrialTokenDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (s *Service) callFromSkillTrial(c *gin.Context) {
	id, err := uuid.Parse(c.Param("id"))
	token := c.GetHeader("X-Skill-Trial-Token")
	if err != nil || id.String() != c.Param("id") || len(token) != 64 {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	ctx := c.Request.Context()
	digest := skillTrialTokenDigest(token)
	trial, err := s.store.ActiveGatewaySkillTrial(ctx, id.String(), digest)
	if errors.Is(err, storage.ErrGatewayNotFound) {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if err != nil {
		writeStorageError(c, err)
		return
	}
	var request struct {
		ToolID  string         `json:"tool_id"`
		Version uint64         `json:"tool_version"`
		Input   map[string]any `json:"input"`
	}
	if !readJSON(c, &request) {
		return
	}
	var pins map[string]uint64
	if err := json.Unmarshal(trial.ToolVersions, &pins); err != nil {
		writeStorageError(c, err)
		return
	}
	if request.Version == 0 || pins[request.ToolID] != request.Version {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	claimed, err := s.store.ClaimGatewaySkillTrialCall(ctx, trial.ID, digest, maxSkillTrialCalls)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	if !claimed {
		c.JSON(429, gin.H{"error": "trial_call_limit"})
		return
	}
	out, status := s.execute(ctx, execution{
		TrialRequest: TrialRequest{
			DataSourceID: skillTrialSource, ToolID: request.ToolID, ToolVersion: request.Version,
			Context: map[string]any{"user_id": trial.AthleteID}, Input: request.Input,
		},
		actor: trial.ActorID, turnID: trial.ID, entryPoint: storage.GatewaySkillTrialEntryPoint,
		asof: trial.AsOf, sourceVersion: trial.SourceVersion,
	})
	c.JSON(status, out)
}

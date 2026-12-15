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
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

const skillTrialSource = "testing"
const maxSkillTrialCalls = 48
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

type skillSubSkillDelegate struct {
	Snapshot skillSnapshot    `json:"snapshot"`
	Tools    []skillTrialTool `json:"tools"`
}

type skillTrialDelegate struct {
	TrialID   string                  `json:"trial_id"`
	ToolToken string                  `json:"tool_token"`
	Snapshot  skillSnapshot           `json:"snapshot"`
	Question  string                  `json:"question"`
	Context   skillTrialContext       `json:"context"`
	Tools     []skillTrialTool        `json:"tools"`
	SubSkills []skillSubSkillDelegate `json:"sub_skills"`
}

type skillToolPin struct {
	ToolID  string `json:"tool_id"`
	Version uint64 `json:"version"`
}

type skillPackTools struct {
	SkillID       string         `json:"skill_id"`
	Version       uint64         `json:"version,omitempty"`
	DraftRevision uint64         `json:"draft_revision,omitempty"`
	Tools         []skillToolPin `json:"tools"`
}

type skillRefPin struct {
	SkillID       string `json:"skill_id"`
	Version       uint64 `json:"version,omitempty"`
	DraftRevision uint64 `json:"draft_revision,omitempty"`
}

func (pin skillRefPin) key() string {
	if pin.Version > 0 {
		return fmt.Sprintf("%s@%d", pin.SkillID, pin.Version)
	}
	return fmt.Sprintf("%s@draft-%d", pin.SkillID, pin.DraftRevision)
}

func skillSnapshotRefKey(snapshot skillSnapshot) string {
	return skillRefPin{SkillID: snapshot.SkillID, Version: snapshot.Version, DraftRevision: snapshot.DraftRevision}.key()
}

type skillEvidence struct {
	ToolID  string `json:"tool_id"`
	Version uint64 `json:"version"`
	Status  string `json:"status"`
	CallID  string `json:"call_id,omitempty"`
}

type skillPackReport struct {
	SkillID       string          `json:"skill_id"`
	Version       uint64          `json:"version,omitempty"`
	DraftRevision uint64          `json:"draft_revision,omitempty"`
	Evidence      []skillEvidence `json:"evidence"`
}

type skillPackRun struct {
	SkillID       string          `json:"skill_id"`
	Version       uint64          `json:"version,omitempty"`
	DraftRevision uint64          `json:"draft_revision,omitempty"`
	Digest        string          `json:"digest"`
	Evidence      []skillEvidence `json:"evidence"`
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
	Card          json.RawMessage       `json:"card,omitempty"`
	Outcome       string                `json:"outcome"`
	Error         string                `json:"error,omitempty"`
	DurationMS    int64                 `json:"duration_ms"`
	Evidence      []skillEvidence       `json:"evidence"`
	Packs         []skillPackRun        `json:"packs"`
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
	chain, err := s.resolveSkillTrialChain(ctx, snapshot)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	tools, subSkills, toolPins, scopeIssues, err := s.skillTrialPackTools(ctx, chain, actor, athlete.String())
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
	refPins := make([]skillRefPin, 0, len(chain))
	for _, pack := range chain {
		refPins = append(refPins, skillRefPin{SkillID: pack.SkillID, Version: pack.Version, DraftRevision: pack.DraftRevision})
	}
	delegate := skillTrialDelegate{uuid.NewString(), token, snapshot, question, request.Context, tools, subSkills}
	raw, err := json.Marshal(delegate)
	if err != nil || len(raw) > maxSkillTrialEnvelope {
		c.JSON(422, gin.H{"error": "skill_trial_too_large", "detail": "试跑包与工具定义合计不能超过 2 MiB"})
		return
	}
	pins, err := json.Marshal(toolPins)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	packTools := []skillPackTools{{SkillID: snapshot.SkillID, Version: snapshot.Version, DraftRevision: snapshot.DraftRevision, Tools: packToolPins(tools)}}
	for _, sub := range subSkills {
		packTools = append(packTools, skillPackTools{SkillID: sub.Snapshot.SkillID, Version: sub.Snapshot.Version, Tools: packToolPins(sub.Tools)})
	}
	packToolsRaw, err := json.Marshal(packTools)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	refs, err := json.Marshal(refPins)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	now := time.Now().UTC()
	trial := storage.GatewaySkillTrial{
		ID: delegate.TrialID, TokenDigest: skillTrialTokenDigest(token), ActorID: actor, AthleteID: athlete.String(),
		AsOf: request.Context.AsOf, SkillID: snapshot.SkillID, SkillVersion: snapshot.Version,
		DraftRevision: snapshot.DraftRevision, Digest: snapshot.Digest, SourceVersion: sourceRecord.Revision,
		ToolVersions: pins, PackTools: packToolsRaw, SkillRefs: refs, StartedAt: now, ExpiresAt: now.Add(75 * time.Second),
	}
	if err := s.store.StartGatewaySkillTrial(ctx, trial); err != nil {
		writeStorageError(c, err)
		return
	}
	reply, outcome, packs, card := s.delegateSkillTrial(ctx, trial.ID, raw, snapshot)
	closed, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	if err := s.store.FinishGatewaySkillTrial(closed, trial.ID); err != nil {
		slog.Error("could not close skill trial", "trial_id", trial.ID, "error", err)
	}
	trace, err := s.store.GatewaySkillTrialCalls(closed, trial.ID)
	if err != nil {
		slog.Error("could not read skill trial trace", "trial_id", trial.ID, "error", err)
		reply, outcome, packs, card = "", "audit_unavailable", nil, nil
	}
	if outcome == "ok" || outcome == "evidence_incomplete" {
		if !validSkillPackReports(chain, packs) || !reportsCoverCalledPacks(packs, trace) {
			reply, outcome, packs, card = "", "invalid_coach_response", nil, nil
		}
	}
	runs, satisfied := []skillPackRun{}, false
	if outcome == "ok" || outcome == "evidence_incomplete" {
		runs, satisfied = skillTrialPackEvidence(chain, packs, trace)
		if !satisfied {
			reply, outcome, card = "本轮缺少必需证据，无法完成此回答。请查看证据状态和工具调用记录。", "evidence_incomplete", nil
		}
	}
	if outcome != "ok" {
		card = nil
	}
	rootEvidence := []skillEvidence{}
	if len(runs) > 0 {
		rootEvidence = runs[0].Evidence
	}
	res := skillTrialResult{
		Evidence: rootEvidence,
		TrialID:  trial.ID, SkillID: trial.SkillID, SkillVersion: trial.SkillVersion, DraftRevision: trial.DraftRevision,
		Digest: trial.Digest, DataSourceID: skillTrialSource, SourceVersion: trial.SourceVersion,
		Reply: reply, Card: card, Outcome: outcome, DurationMS: time.Since(now).Milliseconds(), Packs: runs, Trace: trace, Issues: issues,
	}
	if outcome != "ok" && outcome != "evidence_incomplete" {
		res.Error = outcome
		c.JSON(502, res)
		return
	}
	c.JSON(200, res)
}

func (s *Service) resolveSkillTrialChain(ctx context.Context, parent skillSnapshot) ([]skillSnapshot, error) {
	chain := []skillSnapshot{parent}
	seen := map[skillPackRef]bool{}
	var resolve func(snapshot skillSnapshot) error
	resolve = func(snapshot skillSnapshot) error {
		for _, ref := range snapshot.SkillDependencies {
			if seen[ref] {
				continue
			}
			seen[ref] = true
			sub, err := s.readPublishedSkill(ctx, ref.SkillID, ref.Version)
			if err != nil {
				return err
			}
			if sub.Digest != ref.Digest {
				return fmt.Errorf("published skill dependency digest mismatch: %s v%d", ref.SkillID, ref.Version)
			}
			chain = append(chain, sub)
			if err := resolve(sub); err != nil {
				return err
			}
		}
		return nil
	}
	if err := resolve(parent); err != nil {
		return nil, err
	}
	return chain, nil
}

func (s *Service) skillTrialPackTools(ctx context.Context, chain []skillSnapshot, actor, athlete string) ([]skillTrialTool, []skillSubSkillDelegate, []skillToolPin, []skillIssue, error) {
	parentTools := []skillTrialTool{}
	subSkills := []skillSubSkillDelegate{}
	pins := []skillToolPin{}
	issues := []skillIssue{}
	pinned := map[skillToolPin]bool{}
	for index, snapshot := range chain {
		location := "config.yaml"
		packTools := []skillTrialTool{}
		if index > 0 {
			location = fmt.Sprintf("%s v%d: config.yaml", snapshot.SkillID, snapshot.Version)
		}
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
					location, "trial_access_forbidden", "当前管理员没有测试工具权限: " + dep.ToolID, severity,
				})
				continue
			}
			record, err := s.store.GatewayConfig(ctx, toolKind, dep.ToolID, dep.Version, true)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			var contract Tool
			if err := decodeJSON(bytes.NewReader(record.Config), &contract); err != nil {
				return nil, nil, nil, nil, err
			}
			if contract.Access != dep.Access {
				return nil, nil, nil, nil, fmt.Errorf("skill trial dependency access does not match published contract")
			}
			packTools = append(packTools, skillTrialTool{dep.ToolID, dep.Version, contract.Description, contract.InputSchema})
			if pin := (skillToolPin{dep.ToolID, dep.Version}); !pinned[pin] {
				pinned[pin] = true
				pins = append(pins, pin)
			}
		}
		if index > 0 {
			subSkills = append(subSkills, skillSubSkillDelegate{snapshot, packTools})
		} else {
			parentTools = packTools
		}
	}
	return parentTools, subSkills, pins, issues, nil
}

func packToolPins(tools []skillTrialTool) []skillToolPin {
	pins := make([]skillToolPin, 0, len(tools))
	for _, tool := range tools {
		pins = append(pins, skillToolPin{ToolID: tool.ToolID, Version: tool.Version})
	}
	return pins
}

func reportsCoverCalledPacks(reports []skillPackReport, trace []storage.GatewayCall) bool {
	reported := make(map[string]bool, len(reports))
	for _, report := range reports {
		reported[fmt.Sprintf("%s@%d", report.SkillID, report.Version)] = true
	}
	for _, call := range trace {
		if call.SkillID != "" && !reported[fmt.Sprintf("%s@%d", call.SkillID, call.SkillVersion)] {
			return false
		}
	}
	return true
}

func packDeclaresTool(packs []skillPackTools, skillID string, skillVersion, toolVersion uint64, toolID string) bool {
	for _, pack := range packs {
		if pack.SkillID != skillID || pack.Version != skillVersion {
			continue
		}
		for _, pin := range pack.Tools {
			if pin.ToolID == toolID && pin.Version == toolVersion {
				return true
			}
		}
	}
	return false
}

func validSkillPackReports(chain []skillSnapshot, reports []skillPackReport) bool {
	if len(reports) == 0 || len(reports) > maxSkillChainPacks+1 {
		return false
	}
	known := skillSnapshotIndex(chain)
	root := chain[0]
	first := skillRefPin{SkillID: reports[0].SkillID, Version: reports[0].Version, DraftRevision: reports[0].DraftRevision}.key()
	if first != skillSnapshotRefKey(root) {
		return false
	}
	seen := map[string]bool{}
	for _, report := range reports {
		key := skillRefPin{SkillID: report.SkillID, Version: report.Version, DraftRevision: report.DraftRevision}.key()
		if _, ok := known[key]; !ok || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func skillSnapshotIndex(chain []skillSnapshot) map[string]skillSnapshot {
	known := make(map[string]skillSnapshot, len(chain))
	for _, snapshot := range chain {
		known[skillSnapshotRefKey(snapshot)] = snapshot
	}
	return known
}

func skillTrialPackEvidence(chain []skillSnapshot, reports []skillPackReport, trace []storage.GatewayCall) ([]skillPackRun, bool) {
	known := skillSnapshotIndex(chain)
	runs := make([]skillPackRun, 0, len(reports))
	satisfied := true
	for _, report := range reports {
		snapshot := known[skillRefPin{SkillID: report.SkillID, Version: report.Version, DraftRevision: report.DraftRevision}.key()]
		run := skillPackRun{
			SkillID: snapshot.SkillID, Version: snapshot.Version, DraftRevision: snapshot.DraftRevision,
			Digest: snapshot.Digest, Evidence: make([]skillEvidence, 0, len(snapshot.RequiredEvidence)),
		}
		pins := make(map[string]uint64, len(snapshot.Dependencies))
		for _, dep := range snapshot.Dependencies {
			pins[dep.ToolID] = dep.Version
		}
		for _, id := range snapshot.RequiredEvidence {
			item := skillEvidence{ToolID: id, Version: pins[id], Status: "missing"}
			for _, call := range trace {
				if call.ToolID != item.ToolID || call.ToolVersion != item.Version || call.SkillID != snapshot.SkillID || call.SkillVersion != snapshot.Version {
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
			run.Evidence = append(run.Evidence, item)
		}
		runs = append(runs, run)
	}
	return runs, satisfied
}

func (s *Service) delegateSkillTrial(ctx context.Context, trialID string, raw []byte, snapshot skillSnapshot) (string, string, []skillPackReport, json.RawMessage) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.config.SkillTrialCoachURL+"/api/internal/coach/skill-trials", bytes.NewReader(raw))
	if err != nil {
		return "", "invalid_configuration", nil, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", s.config.SkillTrialToken)
	res, err := s.skillTrialClient.Do(req)
	if err != nil {
		return "", "coach_unavailable", nil, nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "coach_trial_failed", nil, nil
	}
	raw, err = io.ReadAll(io.LimitReader(res.Body, bodyLimit+1))
	if err != nil || len(raw) > bodyLimit {
		return "", "invalid_coach_response", nil, nil
	}
	var reply struct {
		TrialID string            `json:"trial_id"`
		Reply   string            `json:"reply"`
		Outcome string            `json:"outcome"`
		Packs   []skillPackReport `json:"packs"`
		Card    json.RawMessage   `json:"card,omitempty"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.TrialID != trialID || strings.TrimSpace(reply.Reply) == "" ||
		(reply.Outcome != "ok" && reply.Outcome != "evidence_incomplete") || len(reply.Packs) == 0 {
		return "", "invalid_coach_response", nil, nil
	}
	return reply.Reply, reply.Outcome, reply.Packs, validTrialCard(reply.Card, snapshot)
}

func validTrialCard(raw json.RawMessage, snapshot skillSnapshot) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var envelope struct {
		Type string          `json:"$type"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(trimmed, &envelope) != nil || !registeredOutputCards[envelope.Type] || len(bytes.TrimSpace(envelope.Data)) == 0 {
		return nil
	}
	allowed := slices.Contains(snapshot.OutputCards, envelope.Type) ||
		(len(snapshot.OutputCards) == 0 && len(snapshot.SkillDependencies) > 0 && envelope.Type == "skill-pack-results")
	if !allowed {
		return nil
	}
	return trimmed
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
		ToolID       string         `json:"tool_id"`
		Version      uint64         `json:"tool_version"`
		SkillID      string         `json:"skill_id"`
		SkillVersion uint64         `json:"skill_version"`
		Input        map[string]any `json:"input"`
	}
	if !readJSON(c, &request) {
		return
	}
	var packs []skillPackTools
	if err := json.Unmarshal(trial.PackTools, &packs); err != nil {
		writeStorageError(c, err)
		return
	}
	if request.Version == 0 || !packDeclaresTool(packs, request.SkillID, request.SkillVersion, request.Version, request.ToolID) {
		c.JSON(403, gin.H{"error": "forbidden"})
		return
	}
	if !idPattern.MatchString(request.SkillID) || !trialSkillRefAllowed(trial.SkillRefs, request.SkillID, request.SkillVersion) {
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
		skillID: request.SkillID, skillVersion: request.SkillVersion,
	})
	c.JSON(status, out)
}

func trialSkillRefAllowed(raw json.RawMessage, skillID string, skillVersion uint64) bool {
	var refs []skillRefPin
	if json.Unmarshal(raw, &refs) != nil {
		return false
	}
	for _, ref := range refs {
		if ref.SkillID == skillID && ref.Version == skillVersion {
			return true
		}
		if ref.DraftRevision > 0 && ref.SkillID == skillID && skillVersion == 0 {
			return true
		}
	}
	return false
}

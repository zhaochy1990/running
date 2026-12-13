package gateway

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/zhaochy1990/stride/internal/storage"
)

type revisionRequest struct {
	Revision uint64          `json:"revision"`
	Config   json.RawMessage `json:"config,omitempty"`
}

func (s *Service) Router(admin gin.HandlerFunc, adminID func(*gin.Context) string, health gin.HandlerFunc, middleware ...gin.HandlerFunc) *gin.Engine {
	router := gin.New()
	router.Use(middleware...)
	router.Use(gin.Recovery())
	router.GET("/health", health)
	group := router.Group("/api/admin/coach", admin)
	for path, kind := range map[string]string{"/tools": toolKind, "/data-sources": sourceKind} {
		group.GET(path, func(c *gin.Context) {
			items, err := s.store.GatewayCatalog(c.Request.Context(), kind)
			if err != nil {
				writeStorageError(c, err)
				return
			}
			c.JSON(200, gin.H{"items": items})
		})
		group.GET(path+"/:id", func(c *gin.Context) { s.history(c, kind) })
		group.PUT(path+"/:id", func(c *gin.Context) { s.save(c, kind, adminID(c)) })
		group.POST(path+"/:id/publish", func(c *gin.Context) { s.publish(c, kind, adminID(c)) })
	}
	group.GET("/data-sources/:id/versions/:version", s.dataSourceVersion)
	group.POST("/tools/versions", s.toolVersions)
	group.GET("/tool-templates", func(c *gin.Context) { c.JSON(200, ToolTemplates()) })
	group.POST("/tool-trials", func(c *gin.Context) {
		var req TrialRequest
		if !readJSON(c, &req) {
			return
		}
		if !idPattern.MatchString(req.ToolID) || !idPattern.MatchString(req.DataSourceID) ||
			(req.ToolVersion == 0) == (req.DraftRevision == 0) || !validConfirmationID(req.ConfirmationID) {
			c.JSON(400, gin.H{"error": "invalid_trial_request"})
			return
		}
		out, status := s.execute(c.Request.Context(), execution{TrialRequest: req, actor: adminID(c), entryPoint: "admin"})
		c.JSON(status, out)
	})
	group.GET("/tool-calls", func(c *gin.Context) {
		calls, err := s.store.GatewayCalls(c.Request.Context(), c.Query("tool_id"))
		if err != nil {
			writeStorageError(c, err)
			return
		}
		c.JSON(200, gin.H{"items": calls})
	})
	group.GET("/tool-calls/:id", func(c *gin.Context) {
		call, err := s.store.GatewayCall(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeStorageError(c, err)
			return
		}
		c.JSON(200, call)
	})
	s.registerSkillRoutes(group, router, adminID)
	router.POST("/internal/coach/tool-calls", s.callFromCoach)
	router.POST("/internal/coach/tool-versions", s.coachToolVersions)
	return router
}

func (s *Service) callFromCoach(c *gin.Context) {
	if !s.authorizeCoach(c) {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	var req CoachRequest
	if !readJSON(c, &req) {
		return
	}
	if !idPattern.MatchString(req.ToolID) || req.ToolVersion == 0 || !segmentPattern.MatchString(req.TurnID) || len(req.ContextRef.UserID) > 191 {
		c.JSON(400, gin.H{"error": "invalid_coach_request"})
		return
	}
	if req.ContextRef.AsOf != "" {
		if _, err := time.Parse(time.DateOnly, req.ContextRef.AsOf); err != nil {
			c.JSON(400, gin.H{"error": "invalid_coach_asof"})
			return
		}
	}
	if (req.SkillID == "") != (req.SkillVersion == 0) || (req.SkillID != "" && !idPattern.MatchString(req.SkillID)) {
		c.JSON(400, gin.H{"error": "invalid_coach_request"})
		return
	}
	trial := TrialRequest{
		DataSourceID: s.config.CoachSource, ToolID: req.ToolID, ToolVersion: req.ToolVersion,
		Context: map[string]any{"user_id": req.ContextRef.UserID}, Input: req.Input,
	}
	out, status := s.execute(c.Request.Context(), execution{
		TrialRequest: trial, actor: req.ContextRef.UserID, turnID: req.TurnID, entryPoint: "coach", asof: req.ContextRef.AsOf,
		skillID: req.SkillID, skillVersion: req.SkillVersion,
	})
	c.JSON(status, out)
}

func (s *Service) authorizeCoach(c *gin.Context) bool {
	token := c.GetHeader("X-Gateway-Token")
	return s.config.CoachToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.config.CoachToken)) == 1
}

func validConfirmationID(id string) bool {
	if id == "" {
		return true
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func (s *Service) history(c *gin.Context, kind string) {
	entry, revisions, err := s.store.GatewayHistory(c.Request.Context(), kind, c.Param("id"))
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, gin.H{"entry": entry, "revisions": revisions})
}

func (s *Service) dataSourceVersion(c *gin.Context) {
	version, err := strconv.ParseUint(c.Param("version"), 10, 64)
	if err != nil || version == 0 {
		c.JSON(400, gin.H{"error": "invalid_version"})
		return
	}
	record, err := s.store.GatewayConfig(c.Request.Context(), sourceKind, c.Param("id"), version, true)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, record)
}

func (s *Service) requestedToolVersions(c *gin.Context) ([]storage.GatewayToolVersion, bool) {
	var versions []storage.GatewayToolVersion
	if !readJSON(c, &versions) {
		return nil, false
	}
	if versions == nil || len(versions) > maxSkillToolDependencies {
		c.JSON(400, gin.H{"error": "invalid_tool_versions"})
		return nil, false
	}
	for _, version := range versions {
		if !idPattern.MatchString(version.ToolID) || version.Version == 0 || version.Version >= 1<<53 {
			c.JSON(400, gin.H{"error": "invalid_tool_version"})
			return nil, false
		}
	}
	return versions, true
}

func (s *Service) coachToolVersions(c *gin.Context) {
	if !s.authorizeCoach(c) {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	versions, ok := s.requestedToolVersions(c)
	if !ok {
		return
	}
	rows, err := s.store.GatewayPublishedToolVersions(c.Request.Context(), versions)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	type contract struct {
		ToolID      string          `json:"tool_id"`
		Version     uint64          `json:"version"`
		Description string          `json:"description"`
		Access      string          `json:"access"`
		InputSchema json.RawMessage `json:"input_schema"`
	}
	contracts := make([]contract, 0, len(rows))
	for i, row := range rows {
		var tool Tool
		if decodeJSON(bytes.NewReader(row.Config), &tool) != nil {
			writeStorageError(c, errors.New("published tool contract is unreadable"))
			return
		}
		contracts = append(contracts, contract{
			ToolID: versions[i].ToolID, Version: versions[i].Version, Description: tool.Description, Access: tool.Access, InputSchema: tool.InputSchema,
		})
	}
	c.JSON(200, contracts)
}

func (s *Service) toolVersions(c *gin.Context) {
	versions, ok := s.requestedToolVersions(c)
	if !ok {
		return
	}
	rows, err := s.store.GatewayPublishedToolVersions(c.Request.Context(), versions)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	type item struct {
		storage.GatewayToolVersion
		Config json.RawMessage `json:"config"`
	}
	items := make([]item, len(rows))
	for i, row := range rows {
		items[i] = item{GatewayToolVersion: versions[i], Config: row.Config}
	}
	c.JSON(200, items)
}

func (s *Service) save(c *gin.Context, kind, actor string) {
	id := c.Param("id")
	if !idPattern.MatchString(id) || (kind == sourceKind && id != "prod" && id != "testing") {
		c.JSON(400, gin.H{"error": "invalid_id"})
		return
	}
	var req revisionRequest
	if !readJSON(c, &req) {
		return
	}
	var object map[string]any
	if req.Revision >= 1<<53-1 || json.Unmarshal(req.Config, &object) != nil || object == nil {
		c.JSON(400, gin.H{"error": "invalid_draft"})
		return
	}
	var draft any = &Tool{}
	if kind == sourceKind {
		draft = &DataSource{}
	}
	if err := decodeJSON(bytes.NewReader(req.Config), draft); err != nil {
		c.JSON(400, gin.H{"error": "invalid_draft", "detail": err.Error()})
		return
	}
	record, err := s.store.SaveGatewayDraft(c.Request.Context(), kind, id, actor, req.Revision, req.Config)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, record)
}

func (s *Service) publish(c *gin.Context, kind, actor string) {
	var req revisionRequest
	if !readJSON(c, &req) {
		return
	}
	if req.Revision == 0 || len(req.Config) != 0 {
		c.JSON(400, gin.H{"error": "invalid_publish_request"})
		return
	}
	id := c.Param("id")
	ctx := c.Request.Context()
	record, err := s.store.GatewayConfig(ctx, kind, id, req.Revision, false)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	if kind == toolKind {
		var tool Tool
		err = decodeJSON(bytes.NewReader(record.Config), &tool)
		if err == nil {
			_, err = compileTool(tool)
		}
	} else {
		var source DataSource
		err = decodeJSON(bytes.NewReader(record.Config), &source)
		if err == nil {
			_, err = s.config.credential(id, source)
		}
	}
	if err != nil {
		c.JSON(422, gin.H{"error": "invalid_configuration", "detail": err.Error()})
		return
	}
	if err := s.store.PublishGatewayDraft(ctx, kind, id, actor, req.Revision); err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, gin.H{"version": req.Revision})
}

func readJSON(c *gin.Context, target any) bool {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, bodyLimit)
	if err := decodeJSON(body, target); err != nil {
		c.JSON(400, gin.H{"error": "invalid_json", "detail": err.Error()})
		return false
	}
	return true
}

func decodeJSON(reader io.Reader, target any) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

func writeStorageError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, storage.ErrGatewayNotFound):
		c.JSON(404, gin.H{"error": "not_found"})
	case errors.Is(err, storage.ErrGatewayConflict):
		c.JSON(409, gin.H{"error": "revision_conflict"})
	default:
		slog.Error("gateway storage error", "error", err)
		c.JSON(503, gin.H{"error": "catalog_unavailable"})
	}
}

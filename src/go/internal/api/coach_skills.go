package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gin-gonic/gin"
	"github.com/zhaochy1990/stride/internal/coachsvc"
	"github.com/zhaochy1990/stride/internal/storage"
)

type CoachSkillRuntime interface {
	Request(ctx context.Context, method, operation, generation string, body, output any) error
}

type CoachSkillsConfig struct {
	Store            *storage.Store
	Runtime          CoachSkillRuntime
	Generation       string
	TrialEnvironment string
	TrialUsers       map[string]bool
}

type coachEntry struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}
type coachCatalog struct {
	Generation string                      `json:"generation"`
	Tools      []json.RawMessage           `json:"tools"`
	Entries    []coachEntry                `json:"entries"`
	Seeds      []storage.CoachSkillPackage `json:"seeds"`
}
type coachValidation struct {
	Tools []string `json:"tools"`
	Entry string   `json:"entry"`
}
type coachAPIError struct {
	status  int
	code    string
	message string
}

func (e coachAPIError) Error() string { return e.code }
func badCoachRequest(message string) error {
	return coachAPIError{422, "invalid_coach_request", message}
}

var coachSlug = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
var coachVersion = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)

func (r CoachSkillsConfig) register(parent *gin.RouterGroup) {
	admin := parent.Group("/api/admin/coach", rejectNonAdminCaller)
	admin.GET("/tools", r.handler(r.tools))
	admin.POST("/tool-trials", r.handler(r.trial(false)))
	admin.POST("/skill-trials", r.handler(r.trial(true)))
	admin.GET("/skills", r.handler(r.skills))
	admin.GET("/skills/:id", r.handler(r.skill))
	admin.PUT("/skills/:id/draft", r.handler(r.saveDraft))
	admin.POST("/skills/:id/publish", r.handler(r.publish))
	admin.POST("/bootstrap", r.handler(r.bootstrap))
	admin.GET("/releases", r.handler(r.releases))
	admin.POST("/releases", r.handler(r.activate(false)))
	admin.POST("/releases/:id/rollback", r.handler(r.activate(true)))
	internal := parent.Group("/api/internal/coach", func(c *gin.Context) {
		if callerFrom(c).Tier != TierInternal {
			c.AbortWithStatusJSON(403, errorResponse{Error: "forbidden"})
			return
		}
		c.Next()
	})
	internal.GET("/releases/active", r.handler(r.activeRelease))
	internal.GET("/releases/:id", r.handler(r.release))
}

type coachHandler func(*gin.Context) (any, error)

func (r CoachSkillsConfig) handler(handle coachHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		result, err := handle(c)
		if err == nil {
			c.JSON(http.StatusOK, result)
			return
		}
		problem := coachAPIError{500, "coach_storage_error", ""}
		var input coachAPIError
		var trial *coachsvc.TrialFailure
		var upstream *coachsvc.ResponseError
		var unavailable *coachsvc.Unavailable
		switch {
		case errors.As(err, &trial):
			c.JSON(trial.HTTPStatus, trial)
			return
		case errors.As(err, &input):
			problem = input
		case errors.Is(err, storage.ErrCoachNotFound):
			problem = coachAPIError{404, "coach_not_found", ""}
		case errors.Is(err, storage.ErrCoachRevision):
			problem = coachAPIError{409, "coach_revision_conflict", ""}
		case errors.Is(err, storage.ErrCoachVersion):
			problem = coachAPIError{409, "coach_version_exists", ""}
		case errors.Is(err, storage.ErrCoachBinding):
			problem = coachAPIError{422, "invalid_skill_binding", ""}
		case errors.As(err, &unavailable):
			problem = coachAPIError{503, "coach_runtime_unavailable", ""}
		case errors.As(err, &upstream):
			if upstream.StatusCode == 401 || upstream.StatusCode == 403 {
				problem = coachAPIError{503, "coach_runtime_refused", ""}
			} else {
				problem = coachAPIError{upstream.StatusCode, "coach_runtime_rejected", upstream.Detail}
			}
		}
		body := gin.H{"error": problem.code}
		if problem.message != "" {
			body["message"] = problem.message
		}
		c.JSON(problem.status, body)
	}
}

func decodeCoach(c *gin.Context, target any) error {
	d := json.NewDecoder(c.Request.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return badCoachRequest("请求体格式错误")
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		return badCoachRequest("请求体只能包含一个 JSON 对象")
	}
	return nil
}

func (r CoachSkillsConfig) readyStore() error {
	if r.Store == nil {
		return coachAPIError{503, "coach_store_unavailable", ""}
	}
	return nil
}

func (r CoachSkillsConfig) catalog(ctx context.Context, requireGeneration bool) (coachCatalog, error) {
	var data coachCatalog
	if requireGeneration && !coachVersion.MatchString(r.Generation) {
		return data, coachAPIError{503, "coach_generation_disabled", ""}
	}
	if r.Runtime == nil {
		return data, coachAPIError{503, "coach_runtime_unavailable", ""}
	}
	if err := r.Runtime.Request(ctx, "GET", "catalog", r.Generation, nil, &data); err != nil {
		return data, err
	}
	if requireGeneration && (data.Generation != r.Generation || len(data.Entries) == 0) {
		return data, coachAPIError{409, "coach_generation_mismatch", "服务版本未就绪"}
	}
	if data.Tools == nil || data.Entries == nil {
		return data, coachAPIError{503, "invalid_coach_catalog", ""}
	}
	return data, nil
}

func (r CoachSkillsConfig) tools(c *gin.Context) (any, error) {
	catalog, err := r.catalog(c.Request.Context(), false)
	if err != nil {
		return nil, err
	}
	trialEnvironment := ""
	if r.TrialEnvironment == "isolated" && len(r.TrialUsers) > 0 {
		trialEnvironment = r.TrialEnvironment
	}
	return gin.H{"tools": catalog.Tools, "entries": catalog.Entries, "generation": catalog.Generation, "trial_enabled": trialEnvironment != "", "trial_environment": trialEnvironment}, nil
}

func (r CoachSkillsConfig) skills(c *gin.Context) (any, error) {
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	items, err := r.Store.CoachSkills(c.Request.Context())
	return gin.H{"skills": items}, err
}

func (r CoachSkillsConfig) skill(c *gin.Context) (any, error) {
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	id := c.Param("id")
	d, err := r.Store.CoachSkillDraft(c.Request.Context(), id)
	if err != nil {
		return nil, err
	}
	versions, err := r.Store.CoachSkillVersions(c.Request.Context(), id)
	return gin.H{"id": id, "title": d.Title, "description": d.Description, "has_draft": true, "draft_revision": d.Revision, "draft": gin.H{"files": d.Files}, "versions": versions}, err
}

func validateCoachPackage(p storage.CoachSkillPackage) error {
	if !coachSlug.MatchString(p.ID) || len(utf16.Encode([]rune(p.Title))) > 200 || strings.TrimSpace(p.Title) == "" || len(utf16.Encode([]rune(p.Description))) > 4000 {
		return badCoachRequest("技能编号、名称或简介无效")
	}
	if len(p.Files) > 64 || strings.TrimSpace(p.Files["SKILL.md"]) == "" || strings.TrimSpace(p.Files["config.yaml"]) == "" {
		return badCoachRequest("必须包含 SKILL.md 和 config.yaml")
	}
	count := 0
	for name, content := range p.Files {
		count += len(content)
		if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00\r\n") || len(name) > 180 || len(content) > 128<<10 || strings.ContainsRune(content, 0) {
			return badCoachRequest("技能文件路径或大小无效")
		}
	}
	if count > 256<<10 {
		return badCoachRequest("技能文件总大小超过限制")
	}
	return nil
}

func (r CoachSkillsConfig) saveDraft(c *gin.Context) (any, error) {
	var in struct {
		Title       string            `json:"title"`
		Description string            `json:"description"`
		Revision    *int64            `json:"revision"`
		Files       map[string]string `json:"files"`
	}
	if err := decodeCoach(c, &in); err != nil {
		return nil, err
	}
	if in.Revision == nil || *in.Revision < 0 {
		return nil, badCoachRequest("请提供草稿版本")
	}
	p := storage.CoachSkillPackage{ID: c.Param("id"), Title: in.Title, Description: in.Description, Files: in.Files}
	if err := validateCoachPackage(p); err != nil {
		return nil, err
	}
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	rev, err := r.Store.SaveCoachSkillDraft(c.Request.Context(), p, *in.Revision, AdminCallerID(c))
	return gin.H{"id": p.ID, "draft_revision": rev}, err
}

func (r CoachSkillsConfig) validate(ctx context.Context, p storage.CoachSkillPackage, cat coachCatalog) (coachValidation, error) {
	var out coachValidation
	if err := validateCoachPackage(p); err != nil {
		return out, err
	}
	if !coachVersion.MatchString(p.Version) {
		return out, badCoachRequest("技能版本号无效")
	}
	if err := r.Runtime.Request(ctx, "POST", "validate-skill", r.Generation, p, &out); err != nil {
		return out, err
	}
	if out.Tools == nil || !slices.ContainsFunc(cat.Entries, func(e coachEntry) bool { return e.ID == out.Entry }) {
		return out, coachAPIError{422, "invalid_skill_entry", "技能入口或依赖列表无效"}
	}
	return out, nil
}

func (r CoachSkillsConfig) publish(c *gin.Context) (any, error) {
	var in struct {
		Revision *int64 `json:"revision"`
		Version  string `json:"version"`
	}
	if err := decodeCoach(c, &in); err != nil {
		return nil, err
	}
	if in.Revision == nil || *in.Revision <= 0 || !coachVersion.MatchString(in.Version) {
		return nil, badCoachRequest("请提供有效的草稿修订号和发布版本")
	}
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	d, err := r.Store.CoachSkillDraft(ctx, c.Param("id"))
	if err != nil {
		return nil, err
	}
	if d.Revision != *in.Revision {
		return nil, storage.ErrCoachRevision
	}
	catalog, err := r.catalog(ctx, true)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(catalog.Seeds, func(p storage.CoachSkillPackage) bool { return p.ID == d.ID && p.Version == in.Version }) {
		return nil, coachAPIError{409, "coach_builtin_version", "该版本保留给内置技能初始化，请选择其他版本"}
	}
	validated, err := r.validate(ctx, d.Package(in.Version), catalog)
	if err != nil {
		return nil, err
	}
	err = r.Store.PublishCoachSkill(ctx, d.ID, in.Version, d.Revision, validated.Entry, validated.Tools, AdminCallerID(c))
	return gin.H{"id": d.ID, "version": in.Version}, err
}

func (r CoachSkillsConfig) bootstrap(c *gin.Context) (any, error) {
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	cat, err := r.catalog(ctx, true)
	if err != nil {
		return nil, err
	}
	if len(cat.Seeds) == 0 {
		return nil, coachAPIError{503, "coach_seeds_unavailable", ""}
	}
	seeds := make([]storage.CoachSkillSeed, 0, len(cat.Seeds))
	for _, p := range cat.Seeds {
		v, err := r.validate(ctx, p, cat)
		if err != nil {
			return nil, err
		}
		seeds = append(seeds, storage.CoachSkillSeed{CoachSkillPackage: p, Entry: v.Entry, Tools: v.Tools})
	}
	err = r.Store.BootstrapCoachSkills(ctx, seeds, AdminCallerID(c))
	return gin.H{"seeded": len(seeds)}, err
}

func (r CoachSkillsConfig) releases(c *gin.Context) (any, error) {
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	id, releases, err := r.Store.CoachReleases(c.Request.Context(), r.Generation)
	return gin.H{"generation": r.Generation, "active_release_id": id, "releases": releases}, err
}

func (r CoachSkillsConfig) checkBindings(ctx context.Context, bindings storage.CoachBindings, cat coachCatalog) error {
	if len(bindings) != len(cat.Entries) {
		return badCoachRequest("请为每个入口分配技能")
	}
	for _, e := range cat.Entries {
		refs := bindings[e.ID]
		if len(refs) == 0 || len(refs) > 16 || (e.ID != "qa" && len(refs) != 1) {
			return badCoachRequest("入口的技能数量无效：" + e.ID)
		}
		seen := map[string]bool{}
		for _, ref := range refs {
			if !coachSlug.MatchString(ref.SkillID) || !coachVersion.MatchString(ref.Version) || seen[ref.SkillID] {
				return badCoachRequest("技能绑定无效或重复")
			}
			seen[ref.SkillID] = true
			v, err := r.Store.CoachSkillVersion(ctx, ref)
			if errors.Is(err, storage.ErrCoachNotFound) {
				return badCoachRequest("找不到已发布技能：" + ref.SkillID)
			}
			if err != nil {
				return err
			}
			if v.Entry != e.ID {
				return storage.ErrCoachBinding
			}
			verified, err := r.validate(ctx, v.Package(), cat)
			if err != nil {
				return err
			}
			if verified.Entry != e.ID {
				return storage.ErrCoachBinding
			}
		}
	}
	return nil
}

func (r CoachSkillsConfig) activate(rollback bool) coachHandler {
	return func(c *gin.Context) (any, error) {
		var in struct {
			Expected           json.RawMessage       `json:"expected_active_release_id"`
			ExpectedGeneration string                `json:"expected_generation"`
			Bindings           storage.CoachBindings `json:"bindings"`
		}
		if err := decodeCoach(c, &in); err != nil {
			return nil, err
		}
		var expected *string
		if len(in.Expected) == 0 || json.Unmarshal(in.Expected, &expected) != nil || (expected != nil && *expected == "") {
			return nil, badCoachRequest("请提供当前生效的发布编号，首次发布时传 null")
		}
		if err := r.readyStore(); err != nil {
			return nil, err
		}
		if in.ExpectedGeneration != r.Generation {
			return nil, coachAPIError{409, "coach_generation_mismatch", "部署版本已更新，请刷新后重试"}
		}
		ctx := c.Request.Context()
		cat, err := r.catalog(ctx, true)
		if err != nil {
			return nil, err
		}
		var source *string
		if rollback {
			if in.Bindings != nil {
				return nil, badCoachRequest("回滚只需指定历史发布编号")
			}
			id := c.Param("id")
			source = &id
			old, err := r.Store.CoachRelease(ctx, id)
			if err != nil {
				return nil, err
			}
			if old.Generation != r.Generation {
				return nil, coachAPIError{409, "coach_generation_mismatch", ""}
			}
			in.Bindings = old.Bindings
		}
		if err := r.checkBindings(ctx, in.Bindings, cat); err != nil {
			return nil, err
		}
		rel, err := r.Store.ActivateCoachRelease(ctx, r.Generation, expected, in.Bindings, source, AdminCallerID(c))
		if err != nil {
			return nil, err
		}
		return gin.H{"active_release_id": rel.ID, "release": rel}, nil
	}
}

func coachSnapshot(rel *storage.CoachSkillRelease) any {
	if rel == nil {
		return nil
	}
	return gin.H{"id": rel.ID, "generation": rel.Generation, "bindings": rel.Bindings, "skills": rel.Skills}
}

func (r CoachSkillsConfig) activeRelease(c *gin.Context) (any, error) {
	gen := c.Query("generation")
	if !coachVersion.MatchString(gen) {
		return nil, badCoachRequest("请提供有效的部署版本")
	}
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	rel, err := r.Store.ActiveCoachRelease(c.Request.Context(), gen)
	return gin.H{"release": coachSnapshot(rel)}, err
}

func (r CoachSkillsConfig) release(c *gin.Context) (any, error) {
	if err := r.readyStore(); err != nil {
		return nil, err
	}
	item, err := r.Store.CoachRelease(c.Request.Context(), c.Param("id"))
	if errors.Is(err, storage.ErrCoachNotFound) {
		return gin.H{"release": nil}, nil
	}
	return gin.H{"release": coachSnapshot(item)}, err
}

type coachTrialContext struct {
	UserID string `json:"user_id"`
	AsOf   string `json:"as_of"`
}

func (r CoachSkillsConfig) trial(isSkill bool) coachHandler {
	return func(c *gin.Context) (any, error) {
		if r.TrialEnvironment != "isolated" {
			return nil, coachAPIError{403, "coach_trials_disabled", ""}
		}
		var in struct {
			ToolID      string            `json:"tool_id"`
			ToolVersion string            `json:"tool_version"`
			Input       json.RawMessage   `json:"input"`
			SkillID     string            `json:"skill_id"`
			Version     string            `json:"version"`
			Question    string            `json:"question"`
			Context     coachTrialContext `json:"context"`
			Files       map[string]string `json:"files"`
		}
		if err := decodeCoach(c, &in); err != nil {
			return nil, err
		}
		if !r.TrialUsers[in.Context.UserID] || in.Context.UserID == "" {
			return nil, coachAPIError{403, "coach_trial_user_forbidden", ""}
		}
		if _, err := time.Parse(time.DateOnly, in.Context.AsOf); err != nil {
			return nil, badCoachRequest("统计截至日无效")
		}
		ctx := c.Request.Context()
		outbound := gin.H{"context": in.Context, "actor_id": AdminCallerID(c)}
		op := "tool-trials"
		if isSkill {
			if (in.Files != nil && in.Version != "") || !coachSlug.MatchString(in.SkillID) || strings.TrimSpace(in.Question) == "" || len(utf16.Encode([]rune(in.Question))) > 8000 || in.Input != nil || in.ToolID != "" || in.ToolVersion != "" {
				return nil, badCoachRequest("技能试调参数无效")
			}
			if err := r.readyStore(); err != nil {
				return nil, err
			}
			var p storage.CoachSkillPackage
			if in.Version == "" {
				d, err := r.Store.CoachSkillDraft(ctx, in.SkillID)
				if err != nil {
					return nil, err
				}
				p = d.Package(fmt.Sprintf("draft-%d", d.Revision))
				if in.Files != nil {
					p.Files = in.Files
					if err := validateCoachPackage(p); err != nil {
						return nil, err
					}
				}
			} else {
				v, err := r.Store.CoachSkillVersion(ctx, storage.CoachSkillRef{SkillID: in.SkillID, Version: in.Version})
				if err != nil {
					return nil, err
				}
				p = v.Package()
			}
			outbound["skill_id"], outbound["version"], outbound["question"], outbound["package"] = in.SkillID, p.Version, in.Question, p
			op = "skill-trials"
		} else {
			if in.Files != nil || in.ToolID == "" || !coachVersion.MatchString(in.ToolVersion) || in.SkillID != "" || in.Question != "" || in.Version != "" || len(in.Input) == 0 || in.Input[0] != '{' {
				return nil, badCoachRequest("工具试调参数无效")
			}
			outbound["tool_id"], outbound["tool_version"], outbound["input"] = in.ToolID, in.ToolVersion, in.Input
		}
		if r.Runtime == nil {
			return nil, coachAPIError{503, "coach_runtime_unavailable", ""}
		}
		var result json.RawMessage
		err := r.Runtime.Request(ctx, "POST", op, r.Generation, outbound, &result)
		return result, err
	}
}

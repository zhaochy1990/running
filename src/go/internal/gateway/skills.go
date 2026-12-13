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
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/zhaochy1990/stride/internal/storage"
	"go.yaml.in/yaml/v3"
)

const skillKind = "skill"
const maxSkillFiles = 32
const maxSkillToolDependencies = 32
const maxSkillSkillDependencies = 16
const maxSkillChainPacks = 16
const maxSkillChainDepth = 4
const maxSkillFileBytes = 64 << 10
const maxSkillManifestBytes = 16 << 10
const maxSkillOutputCards = 8

var registeredOutputCards = map[string]bool{
	"run-review":         true,
	"training-status":    true,
	"skill-pack-results": true,
}

var skillFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,190}$`)

type skillDraft struct {
	Files map[string]string `json:"files"`
}

type saveSkillRequest struct {
	skillDraft
	Revision *uint64 `json:"revision"`
}

type skillDependencyConfig struct {
	ID      string `yaml:"id"`
	Version uint64 `yaml:"version"`
}

type skillManifest struct {
	Name              string                  `yaml:"name"`
	Summary           string                  `yaml:"summary"`
	Scenarios         []string                `yaml:"scenarios"`
	RequiredTools     []skillDependencyConfig `yaml:"required_tools"`
	OptionalTools     []skillDependencyConfig `yaml:"optional_tools"`
	RequiredEvidence  []string                `yaml:"required_evidence"`
	References        []string                `yaml:"references"`
	Scripts           []string                `yaml:"scripts"`
	Schemas           []string                `yaml:"schemas"`
	SkillDependencies []skillDependencyConfig `yaml:"skill_dependencies"`
	OutputCards       []string                `yaml:"output_cards"`
}

type skillDependency struct {
	ToolID    string `json:"tool_id"`
	Version   uint64 `json:"version"`
	Required  bool   `json:"required"`
	Available bool   `json:"available"`
	Access    string `json:"access,omitempty"`
}

type skillPackRef struct {
	SkillID string `json:"skill_id"`
	Version uint64 `json:"version"`
	Digest  string `json:"digest"`
}

type skillIssue struct {
	Path     string `json:"path"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

type skillSnapshotContent struct {
	SkillID           string            `json:"skill_id"`
	Name              string            `json:"name"`
	Summary           string            `json:"summary"`
	Scenarios         []string          `json:"scenarios,omitempty"`
	Files             map[string]string `json:"files"`
	References        []string          `json:"references"`
	RequiredEvidence  []string          `json:"required_evidence"`
	Dependencies      []skillDependency `json:"dependencies"`
	SkillDependencies []skillPackRef    `json:"skill_dependencies,omitempty"`
	OutputCards       []string          `json:"output_cards,omitempty"`
}

type skillSnapshot struct {
	skillSnapshotContent
	Version       uint64 `json:"version,omitempty"`
	DraftRevision uint64 `json:"draft_revision,omitempty"`
	Digest        string `json:"digest"`
}

type skillValidation struct {
	Snapshot skillSnapshot
	Issues   []skillIssue
}

func (v *skillValidation) issue(path, code, message, severity string) {
	v.Issues = append(v.Issues, skillIssue{path, code, message, severity})
}

func (v skillValidation) valid() bool {
	for _, item := range v.Issues {
		if item.Severity == "error" {
			return false
		}
	}
	return true
}

func (v skillValidation) response() gin.H {
	return gin.H{"valid": v.valid(), "issues": v.Issues, "dependencies": v.Snapshot.Dependencies, "skill_dependencies": v.Snapshot.SkillDependencies}
}

func (s *Service) registerSkillRoutes(admin *gin.RouterGroup, router *gin.Engine, adminID func(*gin.Context) string) {
	admin.GET("/skills", s.listSkills)
	admin.GET("/skills/:id", func(c *gin.Context) { s.history(c, skillKind) })
	admin.GET("/skills/:id/versions/:version", s.publishedSkill)
	admin.PUT("/skills/:id/draft", func(c *gin.Context) { s.saveSkill(c, adminID(c)) })
	admin.POST("/skills/:id/validate", func(c *gin.Context) { s.checkSkill(c, adminID(c), false) })
	admin.POST("/skills/:id/publish", func(c *gin.Context) { s.checkSkill(c, adminID(c), true) })
	admin.POST("/skill-trials", func(c *gin.Context) { s.startSkillTrial(c, adminID(c)) })
	router.POST("/internal/coach/skill-trials/:id/tool-calls", s.callFromSkillTrial)
	router.GET("/internal/coach/skills/:id/versions/:version", func(c *gin.Context) {
		if !s.authorizeCoach(c) {
			c.JSON(401, gin.H{"error": "unauthorized"})
			return
		}
		s.publishedSkill(c)
	})
}

func (s *Service) listSkills(c *gin.Context) {
	rows, err := s.store.GatewayCatalog(c.Request.Context(), skillKind)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	type item struct {
		storage.GatewayCatalogEntry
		Name    string `json:"name"`
		Summary string `json:"summary"`
	}
	items := make([]item, 0, len(rows))
	for _, row := range rows {
		var draft skillDraft
		var manifest skillManifest
		if json.Unmarshal(row.Config, &draft) == nil {
			manifest, _ = parseSkillManifest(draft.Files["config.yaml"])
		}
		items = append(items, item{row.GatewayCatalogEntry, manifest.Name, manifest.Summary})
	}
	c.JSON(200, gin.H{"items": items})
}

func (s *Service) saveSkill(c *gin.Context, actor string) {
	id := c.Param("id")
	var request saveSkillRequest
	if !readJSON(c, &request) {
		return
	}
	if !idPattern.MatchString(id) || request.Revision == nil || *request.Revision >= 1<<53-1 || request.Files == nil {
		c.JSON(400, gin.H{"error": "invalid_draft"})
		return
	}
	v := skillValidation{Issues: []skillIssue{}}
	v.validateFiles(request.Files)
	if !v.valid() {
		response := v.response()
		response["error"] = "invalid_skill"
		c.JSON(422, response)
		return
	}
	raw, err := json.Marshal(request.skillDraft)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid_draft"})
		return
	}
	row, err := s.store.SaveGatewayDraft(c.Request.Context(), skillKind, id, actor, *request.Revision, raw)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, row)
}

func (s *Service) checkSkill(c *gin.Context, actor string, publish bool) {
	var request struct {
		Revision uint64 `json:"revision"`
	}
	if !readJSON(c, &request) {
		return
	}
	if request.Revision == 0 || !idPattern.MatchString(c.Param("id")) {
		c.JSON(400, gin.H{"error": "invalid_skill_revision"})
		return
	}
	ctx, id := c.Request.Context(), c.Param("id")
	v, err := s.validateSkill(ctx, id, request.Revision)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	response := v.response()
	if !publish {
		c.JSON(200, response)
		return
	}
	if !v.valid() {
		response["error"] = "invalid_skill"
		c.JSON(422, response)
		return
	}
	v.Snapshot.Version, v.Snapshot.DraftRevision = request.Revision, 0
	raw, err := json.Marshal(v.Snapshot)
	if err == nil {
		err = s.store.PublishGatewaySkill(ctx, skillKind, id, actor, request.Revision, raw)
	}
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, gin.H{"skill_id": id, "version": request.Revision, "digest": v.Snapshot.Digest, "dependencies": v.Snapshot.Dependencies, "skill_dependencies": v.Snapshot.SkillDependencies, "issues": v.Issues})
}

func (s *Service) publishedSkill(c *gin.Context) {
	version, err := strconv.ParseUint(c.Param("version"), 10, 64)
	if err != nil || version == 0 || !idPattern.MatchString(c.Param("id")) {
		c.JSON(400, gin.H{"error": "invalid_skill_version"})
		return
	}
	snapshot, err := s.readPublishedSkill(c.Request.Context(), c.Param("id"), version)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.JSON(200, snapshot)
}

func (s *Service) readPublishedSkill(ctx context.Context, id string, version uint64) (skillSnapshot, error) {
	var snapshot skillSnapshot
	row, err := s.store.GatewayConfig(ctx, skillKind, id, version, true)
	if err != nil {
		return snapshot, err
	}
	if err := json.Unmarshal(row.Snapshot, &snapshot); err != nil {
		return snapshot, err
	}
	digest, err := skillDigest(snapshot.skillSnapshotContent)
	if err != nil || digest != snapshot.Digest || snapshot.Version != version || snapshot.SkillID != id {
		return skillSnapshot{}, fmt.Errorf("published skill snapshot identity mismatch")
	}
	return snapshot, nil
}

func (s *Service) validateSkill(ctx context.Context, id string, revision uint64) (skillValidation, error) {
	var v skillValidation
	record, err := s.store.GatewayConfig(ctx, skillKind, id, revision, false)
	if err != nil {
		return v, err
	}
	var draft skillDraft
	if err := json.Unmarshal(record.Config, &draft); err != nil {
		return v, err
	}

	v.Issues = []skillIssue{}
	v.Snapshot = skillSnapshot{
		skillSnapshotContent: skillSnapshotContent{
			SkillID: id, Files: draft.Files, References: []string{}, Dependencies: []skillDependency{}, RequiredEvidence: []string{},
		},
		DraftRevision: revision,
	}
	v.validateFiles(draft.Files)
	if strings.TrimSpace(draft.Files["SKILL.md"]) == "" {
		v.issue("SKILL.md", "required_file", "请添加技能正文", "error")
	}
	manifest, err := parseSkillManifest(draft.Files["config.yaml"])
	if err != nil {
		v.issue("config.yaml", "invalid_manifest", err.Error(), "error")
		return v, nil
	}
	if strings.TrimSpace(manifest.Name) == "" || len(manifest.Name) > 160 {
		v.issue("config.yaml.name", "invalid_name", "名称不能为空且不能超过 160 字节", "error")
	}
	if strings.TrimSpace(manifest.Summary) == "" || len(manifest.Summary) > 1000 {
		v.issue("config.yaml.summary", "invalid_summary", "摘要不能为空且不能超过 1000 字节", "error")
	}
	v.Snapshot.Name, v.Snapshot.Summary = manifest.Name, manifest.Summary
	if len(manifest.Scenarios) > 16 {
		v.issue("config.yaml.scenarios", "too_many_scenarios", "一个包最多声明 16 种适用场景", "error")
	}
	for i, scenario := range manifest.Scenarios {
		if strings.TrimSpace(scenario) == "" || len(scenario) > 300 {
			v.issue(fmt.Sprintf("config.yaml.scenarios[%d]", i), "invalid_scenario", "适用场景不能为空且不能超过 300 字节", "error")
		}
	}
	v.Snapshot.Scenarios = manifest.Scenarios
	v.Snapshot.References = append(v.Snapshot.References, manifest.References...)
	v.Snapshot.RequiredEvidence = append(v.Snapshot.RequiredEvidence, manifest.RequiredEvidence...)
	v.checkOutputCards(manifest.OutputCards)
	v.checkResources(manifest)
	if err := s.resolveSkillDependencies(ctx, &v, manifest); err != nil {
		return v, err
	}
	if err := s.resolveSkillReferences(ctx, &v, id, manifest); err != nil {
		return v, err
	}
	v.Snapshot.Digest, err = skillDigest(v.Snapshot.skillSnapshotContent)
	return v, err
}

func skillDigest(content skillSnapshotContent) (string, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func validSkillPath(name string) bool {
	if name == "SKILL.md" || name == "config.yaml" {
		return true
	}
	if !skillFilePattern.MatchString(name) || path.Clean(name) != name || strings.HasSuffix(name, "/") {
		return false
	}
	prefix, _, ok := strings.Cut(name, "/")
	return ok && (prefix == "references" || prefix == "scripts" || (prefix == "schemas" && path.Ext(name) == ".json"))
}

func (v *skillValidation) validateFiles(files map[string]string) {
	if len(files) > maxSkillFiles {
		v.issue("files", "too_many_files", "一个包最多包含 32 个文件", "error")
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !validSkillPath(name) {
			v.issue(name, "invalid_path", "路径必须在包内，使用 references/、scripts/ 或 schemas/ 子目录", "error")
			continue
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, exists := files[parent]; exists {
				v.issue(name, "path_conflict", "上级路径同时被用作文件: "+parent, "error")
				break
			}
		}
		if len(files[name]) > maxSkillFileBytes {
			v.issue(name, "file_too_large", "单个文件不能超过 64 KiB", "error")
		}
	}
}

func parseSkillManifest(raw string) (skillManifest, error) {
	var manifest skillManifest
	if strings.TrimSpace(raw) == "" || len(raw) > maxSkillManifestBytes {
		return manifest, fmt.Errorf("config.yaml 不能为空且不能超过 16 KiB")
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &root); err != nil {
		return manifest, err
	}
	if len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode || !safeManifestNode(root.Content[0], 0) {
		return manifest, fmt.Errorf("配置必须是单个 YAML 对象，且不能包含别名、锚点或深层嵌套")
	}
	decoder := yaml.NewDecoder(strings.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&manifest); err != nil {
		return manifest, err
	}
	if decoder.Decode(new(yaml.Node)) != io.EOF {
		return manifest, fmt.Errorf("配置只接受一个 YAML 文档")
	}
	return manifest, nil
}

func safeManifestNode(node *yaml.Node, depth int) bool {
	if depth > 12 || node.Kind == yaml.AliasNode || node.Anchor != "" {
		return false
	}
	for _, child := range node.Content {
		if !safeManifestNode(child, depth+1) {
			return false
		}
	}
	return true
}

func (v *skillValidation) checkOutputCards(cards []string) {
	if len(cards) == 0 {
		return
	}
	if len(cards) > maxSkillOutputCards {
		v.issue("config.yaml.output_cards", "too_many_output_cards", "一个包最多声明 8 种输出卡片", "error")
		return
	}
	seen := make(map[string]bool, len(cards))
	for i, cardType := range cards {
		location := fmt.Sprintf("config.yaml.output_cards[%d]", i)
		if !registeredOutputCards[cardType] || seen[cardType] {
			v.issue(location, "invalid_output_card", "未注册或重复的输出卡片类型: "+cardType, "error")
			continue
		}
		seen[cardType] = true
		v.Snapshot.OutputCards = append(v.Snapshot.OutputCards, cardType)
	}
}

func (v *skillValidation) checkResources(manifest skillManifest) {
	files := v.Snapshot.Files
	declared := map[string]bool{"SKILL.md": true, "config.yaml": true}
	for _, group := range []struct {
		prefix string
		paths  []string
	}{{"references", manifest.References}, {"scripts", manifest.Scripts}, {"schemas", manifest.Schemas}} {
		for i, name := range group.paths {
			location := fmt.Sprintf("config.yaml.%s[%d]", group.prefix, i)
			if !validSkillPath(name) || !strings.HasPrefix(name, group.prefix+"/") || declared[name] {
				v.issue(location, "invalid_path", "资源路径不合法或重复: "+name, "error")
				continue
			}
			declared[name] = true
			if _, ok := files[name]; !ok {
				v.issue(location, "missing_file", "包内缺少 "+name, "error")
			}
		}
	}
	var extras []string
	for name := range files {
		if !declared[name] {
			extras = append(extras, name)
		}
	}
	sort.Strings(extras)
	for _, name := range extras {
		v.issue(name, "undeclared_file", "请在 config.yaml 中声明此资源", "error")
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(localSchemasOnly{})
	var schemaNames []string
	for _, name := range manifest.Schemas {
		raw, present := files[name]
		if !present || !validSkillPath(name) || !strings.HasPrefix(name, "schemas/") {
			continue
		}
		var document any
		if err := json.Unmarshal([]byte(raw), &document); err != nil {
			v.issue(name, "invalid_schema", err.Error(), "error")
			continue
		}
		if err := compiler.AddResource("https://stride.invalid/skill/"+name, document); err != nil {
			v.issue(name, "invalid_schema", err.Error(), "error")
			continue
		}
		schemaNames = append(schemaNames, name)
	}
	for _, name := range schemaNames {
		if _, err := compiler.Compile("https://stride.invalid/skill/" + name); err != nil {
			v.issue(name, "invalid_schema", err.Error(), "error")
		}
	}
}

func (s *Service) resolveSkillDependencies(ctx context.Context, v *skillValidation, manifest skillManifest) error {
	declared := make(map[string]bool)
	if len(manifest.RequiredTools)+len(manifest.OptionalTools) > maxSkillToolDependencies {
		v.issue("config.yaml.required_tools", "too_many_dependencies", "一个包最多包含 32 项工具依赖", "error")
		return nil
	}
	for _, group := range []struct {
		location string
		tools    []skillDependencyConfig
		required bool
	}{{"required_tools", manifest.RequiredTools, true}, {"optional_tools", manifest.OptionalTools, false}} {
		for i, pin := range group.tools {
			location := fmt.Sprintf("config.yaml.%s[%d]", group.location, i)
			_, duplicate := declared[pin.ID]
			if !idPattern.MatchString(pin.ID) || pin.ID == "read_reference" || pin.Version == 0 || pin.Version >= 1<<53 || duplicate {
				v.issue(location, "invalid_dependency", "工具 ID 和版本必须明确，且依赖不能重复", "error")
				continue
			}
			declared[pin.ID] = group.required
			dep := skillDependency{ToolID: pin.ID, Version: pin.Version, Required: group.required}
			row, err := s.store.GatewayConfig(ctx, toolKind, pin.ID, pin.Version, true)
			switch {
			case errors.Is(err, storage.ErrGatewayNotFound):
				severity := "error"
				if !group.required {
					severity = "warning"
				}
				v.issue(location, "tool_version_unavailable", fmt.Sprintf("工具 %s v%d 未发布", pin.ID, pin.Version), severity)
			case err != nil:
				return err
			default:
				var contract Tool
				if err := decodeJSON(bytes.NewReader(row.Config), &contract); err != nil {
					return err
				}
				dep.Available, dep.Access = true, contract.Access
			}
			v.Snapshot.Dependencies = append(v.Snapshot.Dependencies, dep)
		}
	}
	seen := make(map[string]bool)
	for i, id := range manifest.RequiredEvidence {
		if !declared[id] || seen[id] {
			v.issue(fmt.Sprintf("config.yaml.required_evidence[%d]", i), "invalid_evidence", "必需证据必须引用已声明且唯一的必需工具: "+id, "error")
		}
		seen[id] = true
	}
	return nil
}

func (s *Service) resolveSkillReferences(ctx context.Context, v *skillValidation, id string, manifest skillManifest) error {
	if len(manifest.SkillDependencies) == 0 {
		return nil
	}
	if len(manifest.SkillDependencies) > maxSkillSkillDependencies {
		v.issue("config.yaml.skill_dependencies", "too_many_skill_dependencies", "一个包最多引用 16 个子包", "error")
		return nil
	}
	toolIDs := make(map[string]bool)
	for _, dep := range v.Snapshot.Dependencies {
		toolIDs[dep.ToolID] = true
	}
	declared := make(map[string]bool)
	for i, pin := range manifest.SkillDependencies {
		location := fmt.Sprintf("config.yaml.skill_dependencies[%d]", i)
		if !idPattern.MatchString(pin.ID) || pin.ID == "read_reference" || pin.Version == 0 || pin.Version >= 1<<53 || toolIDs[pin.ID] {
			v.issue(location, "invalid_skill_dependency", "子包 ID 和版本必须明确，且不能与包内工具重名", "error")
			continue
		}
		if pin.ID == id {
			v.issue(location, "skill_self_reference", "不能引用自身: "+pin.ID, "error")
			continue
		}
		if declared[pin.ID] {
			v.issue(location, "invalid_skill_dependency", "同一子包只能引用一个版本: "+pin.ID, "error")
			continue
		}
		declared[pin.ID] = true
		sub, err := s.readPublishedSkill(ctx, pin.ID, pin.Version)
		if errors.Is(err, storage.ErrGatewayNotFound) {
			v.issue(location, "skill_version_unavailable", fmt.Sprintf("子包 %s v%d 未发布（引用路径 %s → %s v%d）", pin.ID, pin.Version, id, pin.ID, pin.Version), "error")
			continue
		}
		if err != nil {
			return err
		}
		v.Snapshot.SkillDependencies = append(v.Snapshot.SkillDependencies, skillPackRef{SkillID: pin.ID, Version: pin.Version, Digest: sub.Digest})
	}
	if !v.valid() {
		return nil
	}
	return s.checkSkillChain(ctx, v, id)
}

func (s *Service) checkSkillChain(ctx context.Context, v *skillValidation, root string) error {
	seen := make(map[skillPackRef]bool)
	var walk func(ref skillPackRef, path []string) error
	walk = func(ref skillPackRef, path []string) error {
		sub, err := s.readPublishedSkill(ctx, ref.SkillID, ref.Version)
		if err != nil {
			return err
		}
		for _, next := range sub.SkillDependencies {
			if next.SkillID == root {
				cycle := strings.Join(append(append(slices.Clone(path), ref.SkillID), next.SkillID), " → ")
				v.issue("config.yaml.skill_dependencies", "skill_reference_cycle", "引用路径 "+cycle+" 存在循环引用", "error")
				return nil
			}
			if seen[next] {
				continue
			}
			if len(seen) >= maxSkillChainPacks {
				v.issue("config.yaml.skill_dependencies", "too_many_skill_dependencies", "整条引用链最多包含 16 个子包", "error")
				return nil
			}
			if len(path) >= maxSkillChainDepth-1 {
				tooDeep := strings.Join(append(append(slices.Clone(path), ref.SkillID, next.SkillID), "…"), " → ")
				v.issue("config.yaml.skill_dependencies", "skill_nesting_too_deep", "引用路径 "+tooDeep+" 超过 4 层", "error")
				return nil
			}
			seen[next] = true
			if err := walk(next, append(slices.Clone(path), ref.SkillID)); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range v.Snapshot.SkillDependencies {
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if err := walk(ref, []string{root}); err != nil {
			return err
		}
	}
	return nil
}

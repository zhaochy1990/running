package gateway

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	coachPath    = "/api/internal/coach/users/{user}"
	toolKind     = "tool"
	sourceKind   = "source"
	activityPath = "/api/{user}/activities/{labelId}"
)

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	segmentPattern = regexp.MustCompile(`^[A-Za-z0-9_~.:-]{1,191}$`)
	fieldPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	envPattern     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	pathParameter  = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9_]*)\}`)
)

type SourcePolicy map[string]map[string][]string

type Config struct {
	Sources            SourcePolicy
	CoachSource        string
	CoachToken         string
	CoachVersions      map[string]uint64
	AdminGrants        map[string]map[string]AdminGrant
	SkillTrialCoachURL string
	SkillTrialToken    string
}

type AdminGrant struct {
	Access   []string `json:"access"`
	Athletes []string `json:"athletes"`
}

type DataSource struct {
	Name          string `json:"name"`
	BaseURL       string `json:"base_url"`
	CredentialRef string `json:"credential_ref"`
}

type Parameter struct {
	From string `json:"from"`
	Key  string `json:"key"`
}

type Tool struct {
	Name            string               `json:"name"`
	Description     string               `json:"description"`
	Owner           string               `json:"owner"`
	Purpose         string               `json:"purpose"`
	SkillReferences []string             `json:"skill_references"`
	Examples        []json.RawMessage    `json:"examples"`
	ErrorTypes      []string             `json:"error_types"`
	Method          string               `json:"method"`
	Path            string               `json:"path"`
	Access          string               `json:"access"`
	PathParams      map[string]Parameter `json:"path_params"`
	QueryParams     map[string]Parameter `json:"query_params"`
	BodyFields      map[string]Parameter `json:"body_fields"`
	InputSchema     json.RawMessage      `json:"input_schema"`
	ContextSchema   json.RawMessage      `json:"context_schema"`
	OutputSchema    json.RawMessage      `json:"output_schema"`
	NotFoundAsEmpty bool                 `json:"not_found_as_empty"`
}

type operation struct {
	query []string
	body  []string
}

var allowedOperations = map[string]operation{
	"GET " + activityPath:                              {query: []string{"include"}},
	"PATCH " + activityPath:                            {body: []string{"feel_note"}},
	"GET /api/{user}/activities":                       {query: []string{"date_from", "date_to", "limit", "offset", "sport", "sport_category", "min_distance_km", "include"}},
	"GET /api/{user}/health":                           {query: []string{"days"}},
	"GET /api/{user}/hrv":                              {query: []string{"days"}},
	"GET /api/{user}/pmc":                              {query: []string{"days"}},
	"GET /api/{user}/plan/weeks/{weekName}":            {},
	"GET /api/{user}/weeks/{weekName}":                 {},
	"GET /api/users/{user}/master-plan/current":        {},
	"GET /api/{user}/race-predictions":                 {},
	"GET /api/{user}/race-predictions/history":         {},
	"GET /api/{user}/ability/current":                  {},
	"GET " + coachPath + "/daily-recovery":             {query: []string{"date_from", "date_to"}},
	"GET " + coachPath + "/hrv-baseline":               {query: []string{"asof"}},
	"GET " + coachPath + "/running-calibration":        {query: []string{"asof"}},
	"GET " + coachPath + "/race-history":               {query: []string{"asof", "limit", "min_distance_km"}},
	"GET " + coachPath + "/training-load":              {query: []string{"date_from", "date_to"}},
	"GET " + coachPath + "/plan-sessions":              {query: []string{"date_from", "date_to"}},
	"GET " + coachPath + "/master-plan":                {query: []string{"asof"}},
	"GET " + coachPath + "/weekly-plans/{weekName}":    {},
	"GET " + coachPath + "/personal-bests":             {query: []string{"asof"}},
	"GET " + coachPath + "/race-calendar":              {query: []string{"date_from", "date_to", "keyword", "city", "item_type", "limit"}},
	"GET " + coachPath + "/race-calendar/{raceId}":     {},
	"GET " + coachPath + "/activities":                 {query: []string{"date_from", "date_to", "exclude_strength", "after_date", "after_label_id"}},
	"GET " + coachPath + "/manual-strength":            {query: []string{"date_from", "date_to"}},
	"GET " + coachPath + "/manual-strength/{recordId}": {},
	"GET " + coachPath + "/sync-coverage":              {},
	"GET " + coachPath + "/profile":                    {},
	"GET " + coachPath + "/injuries":                   {},
	"GET " + coachPath + "/race-target":                {},
}

type compiledTool struct {
	Tool
	input, context, output *jsonschema.Schema
	contextHasAsOf         bool
}

func validatePolicy(config Config) error {
	if (config.SkillTrialCoachURL == "") != (config.SkillTrialToken == "") {
		return fmt.Errorf("skill trials require a Coach origin and token")
	}
	if config.SkillTrialCoachURL != "" {
		origin, err := url.Parse(config.SkillTrialCoachURL)
		if err != nil || origin.Hostname() == "" || origin.User != nil ||
			(origin.Scheme != "http" && origin.Scheme != "https") || config.SkillTrialCoachURL != origin.Scheme+"://"+origin.Host {
			return fmt.Errorf("skill trial Coach URL must be an HTTP(S) origin")
		}
	}
	origins := map[string]string{}
	for source, hosts := range config.Sources {
		if source != "prod" && source != "testing" {
			return fmt.Errorf("unsupported source policy %q", source)
		}
		for origin, refs := range hosts {
			parsed, err := url.Parse(origin)
			if err != nil || parsed.Hostname() == "" ||
				(parsed.Scheme != "https" && parsed.Scheme != "http") ||
				origin != parsed.Scheme+"://"+parsed.Host || parsed.User != nil {
				return fmt.Errorf("source policy requires an HTTP(S) origin")
			}
			host := strings.ToLower(parsed.Host)
			if other := origins[host]; other != "" && other != source {
				return fmt.Errorf("prod and testing must use different endpoints")
			}
			origins[host] = source
			for _, ref := range refs {
				if !envPattern.MatchString(ref) {
					return fmt.Errorf("invalid credential reference")
				}
			}
		}
	}
	if config.CoachToken != "" && (len(config.Sources[config.CoachSource]) == 0 || len(config.CoachVersions) == 0) {
		return fmt.Errorf("Coach requires a configured data source and allowed tool versions")
	}
	for actor, sources := range config.AdminGrants {
		if strings.TrimSpace(actor) == "" {
			return fmt.Errorf("operator grant requires an administrator subject")
		}
		for source, grant := range sources {
			if len(config.Sources[source]) == 0 || len(grant.Access) == 0 || len(grant.Athletes) == 0 {
				return fmt.Errorf("operator grant requires a configured data source, access and athletes")
			}
			for _, access := range grant.Access {
				if access != "read" && access != "write" {
					return fmt.Errorf("operator grant has invalid access")
				}
			}
			for _, user := range grant.Athletes {
				parsed, err := uuid.Parse(user)
				if user != "*" && (err != nil || parsed.String() != user || parsed == uuid.Nil) {
					return fmt.Errorf("operator grant athlete must be a UUID or wildcard")
				}
			}
		}
	}
	for id, version := range config.CoachVersions {
		if !idPattern.MatchString(id) || version == 0 {
			return fmt.Errorf("invalid Coach tool grant")
		}
	}
	return nil
}

func (config Config) credential(id string, source DataSource) (string, error) {
	if strings.TrimSpace(source.Name) == "" || len(source.Name) > 191 {
		return "", fmt.Errorf("data source name is required")
	}
	if !slices.Contains(config.Sources[id][source.BaseURL], source.CredentialRef) {
		return "", fmt.Errorf("origin and credential reference are not configured for this source")
	}
	secret := os.Getenv(source.CredentialRef)
	if secret == "" {
		return "", fmt.Errorf("configured data source credential is unavailable")
	}
	return secret, nil
}

func compileTool(tool Tool) (compiledTool, error) {
	var out compiledTool
	if strings.TrimSpace(tool.Name) == "" || strings.TrimSpace(tool.Owner) == "" ||
		strings.TrimSpace(tool.Description) == "" || strings.TrimSpace(tool.Purpose) == "" {
		return out, fmt.Errorf("tool name, owner, description and purpose are required")
	}
	op, allowed := allowedOperations[tool.Method+" "+tool.Path]
	if !allowed {
		return out, fmt.Errorf("unregistered Stride API operation")
	}
	switch {
	case tool.Method == "GET" && tool.Access == "read":
	case tool.Method == "PATCH" && tool.Access == "write" && !tool.NotFoundAsEmpty:
	default:
		return out, fmt.Errorf("operation does not permit this access or empty-result policy")
	}
	expectedPath := pathParameter.FindAllStringSubmatch(tool.Path, -1)
	if len(expectedPath) != len(tool.PathParams) || tool.PathParams["user"] != (Parameter{From: "context", Key: "user_id"}) {
		return out, fmt.Errorf("path must bind user to trusted context and map all path parameters")
	}
	for _, match := range expectedPath {
		if match[1] != "user" && tool.PathParams[match[1]].From != "input" {
			return out, fmt.Errorf("record paths must be mapped from input")
		}
	}
	if len(tool.BodyFields) != len(op.body) {
		return out, fmt.Errorf("operation requires its registered body fields")
	}
	for key, parameter := range tool.BodyFields {
		if !slices.Contains(op.body, key) || parameter.From != "input" {
			return out, fmt.Errorf("unsupported body field mapping %q", key)
		}
	}
	for key := range tool.QueryParams {
		if !slices.Contains(op.query, key) {
			return out, fmt.Errorf("unsupported query parameter %q", key)
		}
	}

	input, inputKeys, err := compileSchema("input", tool.InputSchema)
	if err != nil {
		return out, err
	}
	context, contextKeys, err := compileSchema("context", tool.ContextSchema)
	if err != nil {
		return out, err
	}
	output, _, err := compileSchema("output", tool.OutputSchema)
	if err != nil {
		return out, err
	}
	for _, bindings := range []map[string]Parameter{tool.PathParams, tool.QueryParams, tool.BodyFields} {
		for _, parameter := range bindings {
			switch parameter.From {
			case "input":
				if !fieldPattern.MatchString(parameter.Key) || inputKeys[parameter.Key] == nil {
					return out, fmt.Errorf("input mapping references undeclared property %q", parameter.Key)
				}
			case "context":
				if !fieldPattern.MatchString(parameter.Key) || contextKeys[parameter.Key] == nil {
					return out, fmt.Errorf("context mapping references an undeclared property")
				}
			case "literal":
				if parameter.Key == "" || len(parameter.Key) > 191 {
					return out, fmt.Errorf("invalid query literal")
				}
			default:
				return out, fmt.Errorf("unknown parameter source")
			}
		}
	}
	for _, raw := range tool.Examples {
		var example any
		if json.Unmarshal(raw, &example) != nil || input.Validate(example) != nil {
			return out, fmt.Errorf("example does not satisfy input schema")
		}
	}
	if (tool.NotFoundAsEmpty || tool.Access == "write") && output.Validate(nil) != nil {
		return out, fmt.Errorf("output schema must accept null for this operation")
	}
	return compiledTool{Tool: tool, input: input, context: context, output: output, contextHasAsOf: contextKeys["asof"] != nil}, nil
}

type localSchemasOnly struct{}

func (localSchemasOnly) Load(string) (any, error) {
	return nil, fmt.Errorf("external schema references are disabled")
}

func compileSchema(name string, raw json.RawMessage) (*jsonschema.Schema, map[string]any, error) {
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, nil, fmt.Errorf("%s schema must be a JSON Schema object", name)
	}
	if name != "output" && schema["type"] != "object" {
		return nil, nil, fmt.Errorf("%s schema must describe an object", name)
	}
	keys, _ := schema["properties"].(map[string]any)
	address := "https://stride.invalid/tool/" + name
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(localSchemasOnly{})
	compiler.AssertFormat()
	if err := compiler.AddResource(address, schema); err != nil {
		return nil, nil, fmt.Errorf("%s schema: %w", name, err)
	}
	result, err := compiler.Compile(address)
	if err != nil {
		return nil, nil, fmt.Errorf("%s schema: %w", name, err)
	}
	return result, keys, nil
}

func ActivityTools() map[string]Tool {
	context := json.RawMessage(`{"type":"object","properties":{"user_id":{"type":"string","format":"uuid"}},"required":["user_id"],"additionalProperties":false}`)
	path := map[string]Parameter{"user": {From: "context", Key: "user_id"}, "labelId": {From: "input", Key: "labelId"}}
	return map[string]Tool{
		"get_activity_details": {
			Name: "活动详情", Description: "按活动 ID 查询运动员的活动详情", Owner: "Stride", Purpose: "活动复盘",
			Method: "GET", Path: activityPath, Access: "read", PathParams: path,
			QueryParams:     map[string]Parameter{"include": {From: "literal", Key: "coach"}},
			InputSchema:     json.RawMessage(`{"type":"object","properties":{"labelId":{"type":"string","minLength":1,"maxLength":191}},"required":["labelId"],"additionalProperties":false}`),
			ContextSchema:   context,
			OutputSchema:    json.RawMessage(`{"oneOf":[{"type":"null"},{"type":"object","required":["activity","coach"],"properties":{"activity":{"type":"object","required":["label_id"],"properties":{"label_id":{"type":"string"}}},"coach":{"type":"object","required":["userId","labelId","date","laps","kilometerSplits"],"properties":{"userId":{"type":"string","format":"uuid"},"labelId":{"type":"string"},"date":{"type":"string","format":"date-time"},"laps":{"type":"array"},"kilometerSplits":{"type":"array"}}},"segments":{"type":"array"},"kilometer_splits":{"type":"array"}}}]}`),
			NotFoundAsEmpty: true, Examples: []json.RawMessage{json.RawMessage(`{"labelId":"example-activity"}`)},
			ErrorTypes: []string{"invalid_input", "invalid_output", "forbidden", "upstream_error"},
		},
		"set_activity_feel": {
			Name: "记录活动体感", Description: "保存运动员的体感原话", Owner: "Stride", Purpose: "活动复盘",
			Method: "PATCH", Path: activityPath, Access: "write", PathParams: path,
			BodyFields:    map[string]Parameter{"feel_note": {From: "input", Key: "feelNote"}},
			InputSchema:   json.RawMessage(`{"type":"object","properties":{"labelId":{"type":"string","minLength":1,"maxLength":191},"feelNote":{"type":"string","minLength":1,"maxLength":500,"pattern":"\\S"}},"required":["labelId","feelNote"],"additionalProperties":false}`),
			ContextSchema: context, OutputSchema: json.RawMessage(`{"type":"null"}`),
			Examples:   []json.RawMessage{json.RawMessage(`{"labelId":"example-activity","feelNote":"最后两组比预期吃力"}`)},
			ErrorTypes: []string{"invalid_input", "forbidden", "record_not_found", "upstream_error"},
		},
	}
}

func (config Config) adminAllows(actor, source, access, athlete string) bool {
	if config.AdminGrants == nil {
		return true
	}
	grant := config.AdminGrants[actor][source]
	return slices.Contains(grant.Access, access) && (slices.Contains(grant.Athletes, "*") || slices.Contains(grant.Athletes, athlete))
}

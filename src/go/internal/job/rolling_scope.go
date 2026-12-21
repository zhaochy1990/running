package job

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

const (
	RollingJobType             = "generate_rolling_block"
	RollingScopeProtocol       = 1
	RollingScopeKindBlock      = "block"
	RollingScopeKindTargetOnly = "target_only"
	StagePublished             = "published"
	RollingQueueUnclaimedCode  = "rolling_queue_unclaimed"
	rollingRetryKeyMarker      = ":retry"
	rollingScopeOriginChat     = "chat"
	rollingScopeOriginScan     = "scan"
)

type RollingScope struct {
	Protocol       int      `json:"protocol"`
	Kind           string   `json:"kind"`
	Origin         string   `json:"origin"`
	Day            string   `json:"day"`
	MasterRowID    string   `json:"master_row_id"`
	MasterRevision *int64   `json:"master_revision"`
	StartWeek      int      `json:"start_week"`
	EndWeek        int      `json:"end_week"`
	EarliestDate   string   `json:"earliest_date"`
	WeekStarts     []string `json:"week_starts"`
	Targets        []string `json:"targets"`
	Omittable      []string `json:"omittable"`
}

type rollingRequestEnvelope struct {
	MasterPlanID string          `json:"master_plan_id"`
	Scope        json.RawMessage `json:"scope"`
}

func ParseRollingDay(value string) (time.Time, bool) {
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil || parsed.Format("2006-01-02") != value {
		return time.Time{}, false
	}
	return parsed, true
}

func rollingUniqueSubset(part []string, whole []string) bool {
	seen := make(map[string]bool, len(part))
	for _, item := range part {
		if seen[item] || !slices.Contains(whole, item) {
			return false
		}
		seen[item] = true
	}
	return true
}

func (scope *RollingScope) Valid() bool {
	if scope.MasterRowID == "" || scope.Protocol != RollingScopeProtocol || scope.MasterRevision == nil || *scope.MasterRevision < 0 || scope.StartWeek < 1 {
		return false
	}
	if scope.EndWeek < scope.StartWeek || len(scope.WeekStarts) != scope.EndWeek-scope.StartWeek+1 {
		return false
	}
	day, dayOK := ParseRollingDay(scope.Day)
	earliest, earliestOK := ParseRollingDay(scope.EarliestDate)
	if !dayOK || !earliestOK {
		return false
	}
	for index, weekStart := range scope.WeekStarts {
		monday, ok := ParseRollingDay(weekStart)
		if !ok || monday.Weekday() != time.Monday {
			return false
		}
		if index == 0 {
			continue
		}
		previous, _ := ParseRollingDay(scope.WeekStarts[index-1])
		if !monday.Equal(previous.AddDate(0, 0, 7)) {
			return false
		}
	}
	if len(scope.Targets) == 0 || !rollingUniqueSubset(scope.Targets, scope.WeekStarts) || !rollingUniqueSubset(scope.Omittable, scope.Targets) {
		return false
	}
	first, _ := ParseRollingDay(scope.WeekStarts[0])
	last, _ := ParseRollingDay(scope.WeekStarts[len(scope.WeekStarts)-1])
	lastSunday := last.AddDate(0, 0, 6)
	if earliest.Before(day) || earliest.After(lastSunday) {
		return false
	}
	switch scope.Kind {
	case RollingScopeKindBlock:
		if scope.Origin != rollingScopeOriginChat && scope.Origin != rollingScopeOriginScan {
			return false
		}
		return !day.Before(first.AddDate(0, 0, -7)) && !day.After(lastSunday)
	case RollingScopeKindTargetOnly:
		serviceMondayOffset := (int(day.Weekday()) - int(time.Monday) + 7) % 7
		serviceMonday := day.AddDate(0, 0, -serviceMondayOffset)
		return len(scope.WeekStarts) == 1 && scope.Targets[0] == scope.WeekStarts[0] && len(scope.Omittable) == 0 &&
			scope.Origin == rollingScopeOriginChat && earliest.Equal(first) && serviceMonday.Equal(first.AddDate(0, 0, -7))
	}
	return false
}

func (scope *RollingScope) Covers(weekStarts []string) bool {
	for _, weekStart := range weekStarts {
		if !slices.Contains(scope.Targets, weekStart) {
			return false
		}
	}
	if scope.Kind == RollingScopeKindTargetOnly {
		return len(weekStarts) == 1 && weekStarts[0] == scope.Targets[0]
	}
	return true
}

func DecodeRollingRequest(inputJSON string) (string, *RollingScope, bool) {
	var envelope rollingRequestEnvelope
	if err := json.Unmarshal([]byte(inputJSON), &envelope); err != nil {
		return "", nil, false
	}
	trimmed := bytes.TrimSpace(envelope.Scope)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return envelope.MasterPlanID, nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var scope RollingScope
	if err := decoder.Decode(&scope); err != nil || !scope.Valid() {
		return envelope.MasterPlanID, nil, false
	}
	return envelope.MasterPlanID, &scope, true
}

func IsRetryRequest(key string) bool {
	return strings.Contains(key, rollingRetryKeyMarker)
}

func IsClosableRollingRequest(j *Job) bool {
	if j.Type != RollingJobType || IsRetryRequest(j.IdempotencyKey) {
		return false
	}
	_, _, scoped := DecodeRollingRequest(j.InputJSON)
	return scoped
}

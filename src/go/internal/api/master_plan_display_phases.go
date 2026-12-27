package api

import (
	"errors"
	"fmt"
	"sort"
)

type displayPhaseLabel struct {
	name  string
	order int
	focus string
}

func applyDisplayPhases(doc map[string]any, totalWeeks int, weeks []map[string]any) {
	phases := parseDisplayPhases(doc["display_phases"], totalWeeks)
	if len(phases) == 0 {
		var principles []string
		phases, principles = historicalDisplayPhases(doc, totalWeeks)
		if len(phases) == 0 {
			delete(doc, "display_phases")
			return
		}
		doc["display_phases"] = phases
		doc["training_principles"] = principles
	}
	for _, week := range weeks {
		index := asInt(week["week_index"])
		if id := displayPhaseIDForWeek(phases, index); id != "" {
			week["display_phase_id"] = id
		}
	}
}

func historicalDisplayPhases(doc map[string]any, totalWeeks int) ([]map[string]any, []string) {
	policy, _ := doc["policy"].(map[string]any)
	policyPhases := toMapSlice(policy["phases"])
	skeleton, _ := doc["skeleton"].(map[string]any)
	skeletonWeeks := toMapSlice(skeleton["weeks"])
	if len(policyPhases) == 0 || totalWeeks < 1 || len(skeletonWeeks) != totalWeeks {
		return nil, nil
	}
	weeksByIndex := make(map[int]map[string]any, totalWeeks)
	for _, week := range skeletonWeeks {
		weeksByIndex[asInt(week["week"])] = week
	}
	modern := asString(policy["periodization_version"]) == "daniels_10_2_v1"
	sort.Slice(policyPhases, func(i, j int) bool {
		return asInt(policyPhases[i]["start_week"]) < asInt(policyPhases[j]["start_week"])
	})
	var phases []map[string]any
	var principles []string
	addPhase := func(id string, start, end int, focus string) {
		name := displayPhaseLabels[id].name
		if modern && id == "early_quality" {
			name = "第二阶段·初级质量期"
		}
		phases = append(phases, map[string]any{"id": id, "name": name, "start_week": start, "end_week": end, "focus": focus})
		principles = append(principles, displayPhasePrinciple(name, start, end, focus))
	}
	oldPhasePrinciples := make(map[string]bool, len(policyPhases))
	nextWeek := 1
	for _, phase := range policyPhases {
		id := asString(phase["canonical"])
		start, end := asInt(phase["start_week"]), asInt(phase["end_week"])
		label, validID := displayPhaseLabels[id]
		goal := asString(phase["training_goal"])
		if !validID || id == "taper" || start != nextWeek || end < start || end > totalWeeks || goal == "" {
			return nil, nil
		}
		taperStart := 0
		for index := start; index <= end; index++ {
			week := weeksByIndex[index]
			if asString(week["canonical"]) != id {
				return nil, nil
			}
			taperRole, validRole := displayTaperRoles[asString(week["role"])]
			if !validRole || (modern && (asString(week["role"]) == "taper" || (asString(week["role"]) == "race") != (index == totalWeeks))) {
				return nil, nil
			}
			if !modern && taperStart == 0 && id == "final_quality" && taperRole {
				taperStart = index
			}
		}
		oldPhasePrinciples[fmt.Sprintf("%s（W%d-W%d）：%s", asString(phase["name"]), start, end, goal)] = true
		focus := goal
		if !modern && label.focus != "" {
			focus = label.focus
		}
		if taperStart == 0 {
			addPhase(id, start, end, focus)
		} else {
			if start < taperStart {
				addPhase(id, start, taperStart-1, focus)
			}
			addPhase("taper", taperStart, end, displayPhaseLabels["taper"].focus)
		}
		nextWeek = end + 1
	}
	if !validDisplayPhasePartition(phases, totalWeeks) {
		return nil, nil
	}
	for _, principle := range principles {
		oldPhasePrinciples[principle] = true
	}
	for _, phase := range toMapSlice(doc["display_phases"]) {
		principle := displayPhasePrinciple(asString(phase["name"]), asInt(phase["start_week"]), asInt(phase["end_week"]), asString(phase["focus"]))
		oldPhasePrinciples[principle] = true
	}
	stored, _ := doc["training_principles"].([]any)
	for _, principle := range stored {
		if text, ok := principle.(string); ok && !oldPhasePrinciples[text] {
			principles = append(principles, text)
		}
	}
	return phases, principles
}

func parseDisplayPhases(raw any, totalWeeks int) []map[string]any {
	if phases, ok := raw.([]map[string]any); ok && validDisplayPhasePartition(phases, totalWeeks) {
		return phases
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil
	}
	phases := toMapSlice(entries)
	if len(phases) != len(entries) || !validDisplayPhasePartition(phases, totalWeeks) {
		return nil
	}
	return phases
}

func validDisplayPhasePartition(phases []map[string]any, totalWeeks int) bool {
	if len(phases) == 0 {
		return false
	}
	nextWeek := 1
	previousOrder := -1
	for _, phase := range phases {
		id := asString(phase["id"])
		label, known := displayPhaseLabels[id]
		start, _ := asFloat(phase["start_week"])
		end, _ := asFloat(phase["end_week"])
		if !known || label.order <= previousOrder || (asString(phase["name"]) != label.name && !(id == "early_quality" && asString(phase["name"]) == "第二阶段·初级质量期")) || asString(phase["focus"]) == "" ||
			start != float64(nextWeek) || end < start || end > float64(totalWeeks) || end != float64(int(end)) {
			return false
		}
		previousOrder = label.order
		nextWeek = int(end) + 1
	}
	return nextWeek == totalWeeks+1
}

func displayPhasePrinciple(name string, start, end int, focus string) string {
	weekRange := fmt.Sprintf("W%d", start)
	if start != end {
		weekRange = fmt.Sprintf("W%d-W%d", start, end)
	}
	return fmt.Sprintf("%s（%s）：%s", name, weekRange, focus)
}

func displayPhaseIDForWeek(phases []map[string]any, week int) string {
	for _, phase := range phases {
		if week >= asInt(phase["start_week"]) && week <= asInt(phase["end_week"]) {
			return asString(phase["id"])
		}
	}
	return ""
}

func validateDisplayPhaseReferences(content map[string]any, totalWeeks int) error {
	policy, _ := content["policy"].(map[string]any)
	version, modern := policy["periodization_version"]
	_, hasLimit := policy["limit_to_easy"]
	if (modern && version != "daniels_10_2_v1") || (!modern && hasLimit) {
		return errors.New("invalid periodization version")
	}
	raw, present := content["display_phases"]
	if !present && !modern {
		return nil
	}
	phases := parseDisplayPhases(raw, totalWeeks)
	if len(phases) == 0 {
		return errors.New("display phases must cover all plan weeks in order")
	}
	if modern {
		_, hasTaper := policy["taper_weeks"]
		if _, ok := policy["limit_to_easy"].(bool); !ok || hasTaper {
			return errors.New("Daniels policy requires limit_to_easy and excludes taper_weeks")
		}
		intervals, _ := policy["phases"].([]any)
		if len(intervals) != len(phases) {
			return errors.New("display phases must match Daniels policy")
		}
		for i, p := range phases {
			interval, _ := intervals[i].(map[string]any)
			start, _ := asFloat(interval["start_week"])
			end, _ := asFloat(interval["end_week"])
			if p["id"] == "taper" || p["id"] != interval["canonical"] || start != float64(asInt(p["start_week"])) || end != float64(asInt(p["end_week"])) || asString(interval["training_goal"]) == "" {
				return errors.New("display phases must match Daniels policy")
			}
		}
		skeleton, _ := content["skeleton"].(map[string]any)
		weeks, _ := skeleton["weeks"].([]any)
		if len(weeks) != totalWeeks {
			return errors.New("Daniels skeleton must cover all weeks")
		}
		for i, raw := range weeks {
			week, _ := raw.(map[string]any)
			index, _ := asFloat(week["week"])
			role := asString(week["role"])
			_, valid := displayTaperRoles[role]
			if index != float64(i+1) || asString(week["canonical"]) != displayPhaseIDForWeek(phases, i+1) || !valid || role == "taper" || (role == "race") != (i+1 == totalWeeks) {
				return fmt.Errorf("invalid Daniels skeleton week %d", i+1)
			}
		}
	}
	for _, key := range []string{"weeks", "weekly_docs"} {
		for _, week := range toMapSlice(content[key]) {
			index := asInt(week["week_index"])
			if id := displayPhaseIDForWeek(phases, index); id == "" || asString(week["display_phase_id"]) != id {
				return fmt.Errorf("display phase does not match week %d in %s", index, key)
			}
		}
	}
	return nil
}

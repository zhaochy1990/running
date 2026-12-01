package api

import (
	"fmt"
	"sort"
)

type displayPhaseLabel struct {
	name  string
	focus string
}

func applyDisplayPhases(doc map[string]any, plan mpContent, weeks []map[string]any) {
	phases := toMapSlice(doc["display_phases"])
	if len(phases) == 0 {
		var principles []string
		phases, principles = historicalDisplayPhases(doc, plan.TotalWeeks)
		if len(phases) == 0 {
			return
		}
		doc["display_phases"] = phases
		doc["training_principles"] = principles
	}
	for _, week := range weeks {
		index := derivedWeekIndex(plan.StartDate, asString(week["week_start"]))
		for _, phase := range phases {
			if index >= asInt(phase["start_week"]) && index <= asInt(phase["end_week"]) {
				week["display_phase_id"] = phase["id"]
				break
			}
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
	sort.Slice(policyPhases, func(i, j int) bool {
		return asInt(policyPhases[i]["start_week"]) < asInt(policyPhases[j]["start_week"])
	})
	var phases []map[string]any
	var principles []string
	addPhase := func(id string, start, end int, focus string) {
		name := displayPhaseLabels[id].name
		phases = append(phases, map[string]any{"id": id, "name": name, "start_week": start, "end_week": end, "focus": focus})
		weekRange := fmt.Sprintf("W%d", start)
		if start != end {
			weekRange = fmt.Sprintf("W%d-W%d", start, end)
		}
		principles = append(principles, fmt.Sprintf("%s（%s）：%s", name, weekRange, focus))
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
			role := asString(week["role"])
			if taperStart == 0 && id == "final_quality" && (role == "taper" || role == "race") {
				taperStart = index
			}
		}
		oldPhasePrinciples[fmt.Sprintf("%s（W%d-W%d）：%s", asString(phase["name"]), start, end, goal)] = true
		focus := goal
		if label.focus != "" {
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
	if nextWeek != totalWeeks+1 {
		return nil, nil
	}
	stored, _ := doc["training_principles"].([]any)
	for _, principle := range stored {
		if text, ok := principle.(string); ok && !oldPhasePrinciples[text] {
			principles = append(principles, text)
		}
	}
	return phases, principles
}

package gateway

import (
	"encoding/json"
)

func ToolTemplates() map[string]Tool {
	tools := ActivityTools()
	context := tools["get_activity_details"].ContextSchema
	object := func(properties map[string]any, required []string) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{
			"type": "object", "properties": properties, "required": required, "additionalProperties": false,
		})
		return raw
	}
	date := map[string]string{"type": "string", "format": "date"}
	rangeProperties := map[string]any{"dateFrom": date, "dateTo": date}
	rangeSchema := object(rangeProperties, []string{"dateFrom", "dateTo"})
	dateSchema := object(map[string]any{"asof": date}, []string{"asof"})
	input := func(key string) Parameter { return Parameter{From: "input", Key: key} }
	rangeParams := map[string]Parameter{"date_from": input("dateFrom"), "date_to": input("dateTo")}
	items := func(fields string) json.RawMessage {
		return json.RawMessage(`{"type":"array","items":{"type":"object","required":[` + fields + `]}}`)
	}
	add := func(id, name, purpose, path string, fromPath, fromInput string, query map[string]Parameter, in, out json.RawMessage) {
		parameters := map[string]Parameter{"user": {From: "context", Key: "user_id"}}
		if fromPath != "" {
			parameters[fromPath] = input(fromInput)
		}
		tools[id] = Tool{
			Name: name, Description: name, Owner: "Stride", Purpose: purpose,
			Method: "GET", Access: "read", Path: coachPath + path, PathParams: parameters, QueryParams: query,
			InputSchema: in, ContextSchema: context, OutputSchema: out,
			ErrorTypes: []string{"invalid_input", "invalid_output", "forbidden", "upstream_error"},
		}
	}
	emptyInput := object(map[string]any{}, []string{})
	add("get_athlete_profile", "读取运动员档案", "训练计划", "/profile", "", "", nil, emptyInput,
		json.RawMessage(`{"type":["object","null"],"required":["userId","displayName","dob","sex","heightCm","weightKg","runningAgeRange"]}`))
	add("get_athlete_injuries", "读取运动员伤病记录", "训练计划", "/injuries", "", "", nil, emptyInput,
		items(`"description","recoveryStatus","runningRestriction"`))
	add("get_athlete_race_target", "读取运动员比赛目标", "训练计划", "/race-target", "", "", nil, emptyInput,
		json.RawMessage(`{"type":["object","null"],"required":["goal_id","user_id","race_date","race_distance","weekly_training_days"]}`))
	activityRange := object(map[string]any{
		"dateFrom": date, "dateTo": date, "excludeStrength": map[string]any{"type": "boolean"},
		"afterDate":    map[string]any{"type": "string", "format": "date-time"},
		"afterLabelId": map[string]any{"type": "string", "minLength": 1, "maxLength": 191},
	}, []string{"dateFrom", "dateTo"})
	add("get_activities_by_date_range", "按日期查询活动清单", "活动复盘", "/activities", "", "", map[string]Parameter{
		"date_from": input("dateFrom"), "date_to": input("dateTo"), "exclude_strength": input("excludeStrength"),
		"after_date": input("afterDate"), "after_label_id": input("afterLabelId"),
	}, activityRange, items(`"userId","labelId","date","laps"`))
	add("get_manual_strength_summaries", "按日期查询手录力量训练", "训练问答", "/manual-strength", "", "", rangeParams, rangeSchema,
		items(`"id","name","started_at"`))
	strengthID := object(map[string]any{"recordId": map[string]any{"type": "string", "format": "uuid"}}, []string{"recordId"})
	add("get_manual_strength_detail", "读取力量训练组", "训练问答", "/manual-strength/{recordId}", "recordId", "recordId", nil, strengthID,
		json.RawMessage(`{"type":["object","null"],"required":["id","name","actions","started_at","ended_at","note"]}`))
	add("get_sync_coverage", "查询同步覆盖与分析状态", "训练问答", "/sync-coverage", "", "", nil,
		object(map[string]any{}, []string{}),
		json.RawMessage(`{"type":["object","null"],"required":["pipeline","coverage","steps","analysis","historical"]}`))
	add("get_daily_training_load", "每日训练负荷", "训练问答", "/training-load", "", "", rangeParams, rangeSchema,
		items(`"date","trainingDose","acuteLoad","chronicLoad","form","loadRatio","coverageStatus"`))
	add("get_daily_recovery", "恢复日序列", "训练问答", "/daily-recovery", "", "", rangeParams, rangeSchema,
		items(`"date","rhr","hrv"`))
	asofParams := map[string]Parameter{"asof": input("asof")}
	add("get_vendor_hrv_baseline", "厂商 HRV 基线", "训练问答", "/hrv-baseline", "", "", asofParams, dateSchema,
		json.RawMessage(`{"type":["object","null"],"required":["date","provider","low","high"]}`))
	add("get_running_calibration", "按日期查询跑步校准", "训练问答", "/running-calibration", "", "", asofParams, dateSchema,
		json.RawMessage(`{"type":["object","null"],"required":["asOfDate","thresholdHr","thresholdSpeedMps","rhrBaseline","paceZones","heartRateZones"]}`))
	history := object(map[string]any{
		"asof": date, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
		"minDistanceKm": map[string]any{"type": "number", "minimum": 0, "maximum": 10000},
	}, []string{"asof"})
	add("get_race_history", "查询已完成比赛", "训练问答", "/race-history", "", "", map[string]Parameter{
		"asof": input("asof"), "limit": input("limit"), "min_distance_km": input("minDistanceKm"),
	}, history, items(`"date","labelId","name","sport","distanceKm","durationMin","durationS","avgPaceSKm","avgHr","maxHr","feel","source"`))
	add("get_day_plan_sessions", "训练课安排", "训练课", "/plan-sessions", "", "", rangeParams, rangeSchema,
		items(`"workout_id","date","source","kind","name","summary","spec_json","save_token","pushed"`))
	add("get_master_plan", "按日期查询赛季计划", "训练计划", "/master-plan", "", "", asofParams, dateSchema,
		json.RawMessage(`{"type":["object","null"],"required":["planId","revision","status","content"],"properties":{"content":{"type":"object"}}}`))
	week := object(map[string]any{"weekName": map[string]string{"type": "string", "pattern": `^\d{4}-\d{2}-\d{2}_\d{2}-\d{2}$`}}, []string{"weekName"})
	add("get_weekly_plan", "查询周计划", "训练计划", "/weekly-plans/{weekName}", "weekName", "weekName", nil, week,
		json.RawMessage(`{"type":["object","null"]}`))
	add("get_personal_bests", "查询个人最好成绩", "训练问答", "/personal-bests", "", "", map[string]Parameter{"asof": input("asof")}, dateSchema,
		items(`"distance","timeSec","achievedAt","activityLabelId"`))
	raceID := object(map[string]any{"raceId": map[string]any{"type": "integer", "minimum": 1}}, []string{"raceId"})
	add("get_race_calendar_detail", "查询已发布赛事详情", "比赛策略", "/race-calendar/{raceId}", "raceId", "raceId", nil, raceID,
		json.RawMessage(`{"type":["object","null"],"required":["race_event_id","name","race_date","items","city_content"]}`))
	searchFields := map[string]any{
		"dateFrom": date, "dateTo": date, "keyword": map[string]any{"type": "string", "maxLength": 191},
		"city": map[string]any{"type": "string", "maxLength": 64}, "itemType": map[string]any{"type": "string", "maxLength": 32},
		"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
	}
	searchParams := map[string]Parameter{
		"date_from": input("dateFrom"), "date_to": input("dateTo"), "keyword": input("keyword"),
		"city": input("city"), "item_type": input("itemType"), "limit": input("limit"),
	}
	add("search_race_calendar", "检索已发布赛事", "比赛策略", "/race-calendar", "", "", searchParams,
		object(searchFields, []string{"dateFrom", "dateTo"}), items(`"race_event_id","name","race_date","items"`))
	return tools
}

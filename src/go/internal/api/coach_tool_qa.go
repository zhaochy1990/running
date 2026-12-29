package api

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zhaochy1990/stride/internal/storage"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

func (r coachToolRoutes) dailyRecovery(c *gin.Context) {
	if from, to, ok := coachDateRange(c); ok {
		data, err := r.store.CoachDailyRecovery(c.Request.Context(), c.Param("user"), from, to)
		r.respond(c, data, err)
	}
}

func (r coachToolRoutes) vendorHRVBaseline(c *gin.Context) {
	day := c.Query("asof")
	if _, ok := parseCoachDay(c, "asof", day); ok {
		data, err := r.store.CoachHRVBaseline(c.Request.Context(), c.Param("user"), day)
		r.respond(c, data, err)
	}
}

func (r coachToolRoutes) raceHistory(c *gin.Context) {
	day, err := time.ParseInLocation(time.DateOnly, c.Query("asof"), timefmt.Shanghai)
	if err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid asof"})
		return
	}
	distance := 4.5
	if input := c.Query("min_distance_km"); input != "" {
		distance, err = strconv.ParseFloat(input, 64)
		if err != nil || math.IsNaN(distance) || distance < 0 || distance > 10000 {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid min_distance_km"})
			return
		}
	}
	limit := 15
	if input := c.Query("limit"); input != "" {
		limit, err = strconv.Atoi(input)
		if err != nil || limit < 1 || limit > 100 {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid limit"})
			return
		}
	}
	rows, err := r.store.CoachRaceHistory(c.Request.Context(), c.Param("user"), day.AddDate(0, 0, 1), int(math.Round(distance*1000)), limit)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, gin.H{
			"date": timefmt.ShanghaiDayStr(row.Date), "labelId": row.LabelID, "name": row.Name, "sport": row.Sport,
			"distanceKm": roundedRaceMetric(row.DistanceM, 100), "durationMin": roundedRaceMetric(row.DurationS, 6),
			"durationS": row.DurationS, "avgPaceSKm": row.AvgPaceSKm, "avgHr": row.AvgHR, "maxHr": row.MaxHR,
			"feel": row.Feel, "source": gin.H{"races": row.FromRaces, "sessionClass": row.FromClass},
		})
	}
	r.respond(c, data, nil)
}

func roundedRaceMetric(value *float64, divisor float64) *float64 {
	if value == nil {
		return nil
	}
	number := math.Floor(*value/divisor+0.5) / 10
	return &number
}

func (r coachToolRoutes) runningCalibration(c *gin.Context) {
	day := c.Query("asof")
	if _, ok := parseCoachDay(c, "asof", day); !ok {
		return
	}
	bundle, err := r.store.ReadEffectiveRunningCalibration(c.Request.Context(), c.Param("user"), day, storage.CalibrationActive)
	if err != nil || bundle.Snapshot == nil {
		r.respond(c, nil, err)
		return
	}
	snapshot := bundle.Snapshot
	pace := make([]gin.H, 0, len(bundle.PaceZones))
	for _, zone := range bundle.PaceZones {
		pace = append(pace, gin.H{"name": zone.Name, "minPaceSPerKm": zone.MinPaceSPerKm, "maxPaceSPerKm": zone.MaxPaceSPerKm})
	}
	heartRate := make([]gin.H, 0, len(bundle.HRZones))
	for _, zone := range bundle.HRZones {
		heartRate = append(heartRate, gin.H{"name": zone.Name, "minBpm": zone.MinBpm, "maxBpm": zone.MaxBpm})
	}
	response := gin.H{
		"calibrationId": snapshot.ID, "algorithmVersion": snapshot.AlgorithmVersion, "computedAt": snapshot.ComputedAt,
		"selection": bundle.Selection, "source": bundle.Source, "asOfDate": snapshot.AsOfDate,
		"thresholdHr": snapshot.ThresholdHR, "thresholdSpeedMps": snapshot.ThresholdSpeedMps, "rhrBaseline": snapshot.RHRBaseline,
		"thresholdHrConfidence": snapshot.ThresholdHRConfidence, "thresholdSpeedConfidence": snapshot.ThresholdSpeedConfidence,
		"paceZones": pace, "heartRateZones": heartRate,
	}
	if bundle.Source.Fingerprint != "" {
		response["fingerprint"] = bundle.Source.Fingerprint
	}
	r.respond(c, response, nil)
}

func coachDateBounds(c *gin.Context) (time.Time, time.Time, bool) {
	from, to, ok := coachDateRange(c)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	start, _ := time.ParseInLocation(time.DateOnly, from, timefmt.Shanghai)
	end, _ := time.ParseInLocation(time.DateOnly, to, timefmt.Shanghai)
	if from == "1000-01-01" {
		start = time.Date(1000, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return start, end.AddDate(0, 0, 1), true
}

func (r coachToolRoutes) activitySummaries(c *gin.Context) {
	from, before, ok := coachDateBounds(c)
	if !ok {
		return
	}
	excludeStrength := false
	if value := c.Query("exclude_strength"); value != "" {
		var err error
		excludeStrength, err = strconv.ParseBool(value)
		if err != nil {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid exclude_strength"})
			return
		}
	}
	filter := storage.CoachActivityPageFilter{From: from, Before: before, ExcludeStrength: excludeStrength}
	if date, label := c.Query("after_date"), c.Query("after_label_id"); date != "" || label != "" {
		after, err := time.Parse(time.RFC3339Nano, date)
		if err != nil || label == "" || len(label) > 191 || after.Before(from) || !after.Before(before) {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid activity cursor"})
			return
		}
		filter.After, filter.AfterLabelID = after, label
	}
	rows, err := r.store.CoachActivitySummaries(c.Request.Context(), c.Param("user"), filter)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	data := make([]coachActivityDTO, 0, len(rows))
	for _, row := range rows {
		data = append(data, toCoachActivitySummary(&row.Activity, &storage.ActivityTrainingLoad{
			TrainingDose: row.TrainingDose, SessionClass: row.SessionClass,
			SessionSubtype: row.SessionSubtype, HasRITWork: row.HasRITWork,
		}))
	}
	r.respond(c, data, nil)
}

func (r coachToolRoutes) manualStrengthSummaries(c *gin.Context) {
	from, before, ok := coachDateBounds(c)
	if !ok {
		return
	}
	rows, err := r.store.CoachManualStrengthSummaries(c.Request.Context(), c.Param("user"), from, before)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	data := make([]gin.H, 0, len(rows))
	for _, row := range rows {
		data = append(data, gin.H{"id": row.ID, "name": row.Name, "started_at": row.StartedAt.UTC()})
	}
	r.respond(c, data, nil)
}

func (r coachToolRoutes) manualStrengthDetail(c *gin.Context) {
	id := c.Param("recordId")
	if !isCanonicalUUID(id) {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid record ID"})
		return
	}
	row, err := r.store.ManualStrengthByID(c.Request.Context(), c.Param("user"), id)
	if err != nil || row == nil {
		r.respond(c, nil, err)
		return
	}
	r.respond(c, manualStrengthResponse(row), nil)
}

func (r coachToolRoutes) userProfile(c *gin.Context) {
	row, err := r.store.GetUserProfile(c.Request.Context(), c.Param("user"))
	if err != nil || row == nil {
		r.respond(c, nil, err)
		return
	}
	r.respond(c, gin.H{
		"userId": row.UserID, "displayName": nonEmptyText(row.DisplayName), "dob": nonEmptyText(row.DOB), "sex": nonEmptyText(row.Sex),
		"heightCm": row.HeightCm, "weightKg": row.WeightKg, "runningAgeRange": nonEmptyText(row.RunningAgeRange),
	}, nil)
}

func (r coachToolRoutes) userInjuries(c *gin.Context) {
	rows, err := r.store.CoachUserInjuries(c.Request.Context(), c.Param("user"))
	r.respond(c, rows, err)
}

func (r coachToolRoutes) raceTarget(c *gin.Context) {
	row, err := r.store.GetActiveRaceGoal(c.Request.Context(), c.Param("user"))
	if err != nil || row == nil {
		r.respond(c, nil, err)
		return
	}
	r.respond(c, gin.H{
		"goal_id": row.GoalID, "user_id": row.UserID, "status": row.Status, "race_date": row.RaceDate,
		"race_distance": row.RaceDistance, "race_name": row.RaceName, "target_finish_time": row.TargetFinishTime,
		"weekly_training_days": row.WeeklyTrainingDays,
	}, nil)
}

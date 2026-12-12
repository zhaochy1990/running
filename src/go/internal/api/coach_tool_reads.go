package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/storage"
)

type CoachToolStore interface {
	GetUserProfile(context.Context, string) (*storage.UserProfile, error)
	CoachUserInjuries(context.Context, string) ([]storage.CoachUserInjury, error)
	GetActiveRaceGoal(context.Context, string) (*storage.RaceGoal, error)
	GetOnboardingSyncSession(context.Context, string) (*storage.OnboardingSyncSession, error)
	PipelineRunByID(context.Context, string) (*job.PipelineRun, error)
	ListOnboardingSyncStageCoverage(context.Context, string) ([]*storage.OnboardingSyncStageCoverage, error)
	GetOnboardingRecentAnalysis(context.Context, string) (*storage.OnboardingRecentAnalysis, error)
	OnboardingHistoricalPublication(context.Context, *storage.OnboardingSyncSession) (*storage.HistoricalMetricsRun, error)
	ReadOnboardingHistoricalRecentEvidence(context.Context, *storage.HistoricalMetricsRun, string, string, string) (storage.OnboardingHistoricalRecentEvidence, error)
	CoachActivitySummaries(context.Context, string, storage.CoachActivityPageFilter) ([]storage.CoachActivitySummary, error)
	CoachManualStrengthSummaries(context.Context, string, time.Time, time.Time) ([]storage.ManualStrengthRecord, error)
	ManualStrengthByID(context.Context, string, string) (*storage.ManualStrengthRecord, error)
	CoachDailyRecovery(context.Context, string, string, string) ([]storage.CoachRecoveryDay, error)
	CoachHRVBaseline(context.Context, string, string) (*storage.CoachHRVBaseline, error)
	CoachRaceHistory(context.Context, string, time.Time, int, int) ([]storage.CoachRaceEffortRow, error)
	ReadEffectiveRunningCalibration(context.Context, string, string, storage.CalibrationMode) (storage.CalibrationBundle, error)
	CoachDailyTrainingLoad(context.Context, string, string, string) ([]storage.CoachLoadDay, error)
	CoachPlanSessions(context.Context, string, string, string) ([]storage.CoachPlanSession, error)
	CoachMasterPlans(context.Context, string) ([]storage.MasterPlan, error)
	CoachPersonalBests(context.Context, string, string) ([]storage.CoachPersonalBest, error)
	GetActiveWeeklyPlan(context.Context, string, string) (*storage.WeeklyPlan, error)
	CoachRaceCalendar(context.Context, storage.CoachRaceFilter) ([]storage.RaceCalendarEvent, error)
	ListRaceCalendarItemsByEventIDs(context.Context, []uint64) ([]storage.RaceCalendarItem, error)
	GetRaceCalendarEvent(context.Context, uint64) (*storage.RaceCalendarEvent, error)
	ListRaceCalendarItems(context.Context, uint64) ([]storage.RaceCalendarItem, error)
	GetRaceCityContent(context.Context, string) (*storage.RaceCityContent, error)
}

type coachToolRoutes struct {
	store CoachToolStore
	log   *zap.Logger
}

func (r coachToolRoutes) register(rg *gin.RouterGroup) {
	if r.store == nil {
		return
	}
	group := rg.Group("/api/internal/coach/users/:user", func(c *gin.Context) {
		user := c.Param("user")
		parsed, err := uuid.Parse(user)
		if callerFrom(c).Tier != TierInternal {
			c.AbortWithStatusJSON(http.StatusForbidden, errorResponse{Error: "forbidden"})
		} else if err != nil || parsed == uuid.Nil || parsed.String() != user {
			c.AbortWithStatusJSON(http.StatusBadRequest, errorResponse{Error: "invalid user"})
		} else {
			c.Next()
		}
	})
	group.GET("/profile", r.userProfile)
	group.GET("/injuries", r.userInjuries)
	group.GET("/race-target", r.raceTarget)
	group.GET("/activities", r.activitySummaries)
	group.GET("/manual-strength", r.manualStrengthSummaries)
	group.GET("/manual-strength/:recordId", r.manualStrengthDetail)
	group.GET("/sync-coverage", r.syncCoverage)
	group.GET("/training-load", r.dailyLoad)
	group.GET("/daily-recovery", r.dailyRecovery)
	group.GET("/hrv-baseline", r.vendorHRVBaseline)
	group.GET("/race-history", r.raceHistory)
	group.GET("/running-calibration", r.runningCalibration)
	group.GET("/plan-sessions", r.planSessions)
	group.GET("/master-plan", r.masterPlan)
	group.GET("/weekly-plans/:weekName", r.weeklyPlan)
	group.GET("/personal-bests", r.personalBests)
	group.GET("/race-calendar", r.raceSearch)
	group.GET("/race-calendar/:raceId", r.raceDetail)
}

func (r coachToolRoutes) respond(c *gin.Context, data any, err error) {
	if err != nil {
		r.log.Error("Coach tool read failed", zap.String("route", c.FullPath()), zap.Error(err))
		c.JSON(http.StatusInternalServerError, errorResponse{Error: "internal error"})
		return
	}
	c.JSON(http.StatusOK, data)
}

func parseCoachDay(c *gin.Context, name, value string) (time.Time, bool) {
	date, err := time.Parse(time.DateOnly, value)
	if err != nil {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid " + name})
	}
	return date, err == nil
}

func coachDateRange(c *gin.Context) (from, to string, ok bool) {
	from, to = c.Query("date_from"), c.Query("date_to")
	if _, valid := parseCoachDay(c, "date_from", from); !valid {
		return from, to, false
	}
	if _, valid := parseCoachDay(c, "date_to", to); !valid {
		return from, to, false
	}
	if from > to {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "date_from must precede or equal date_to"})
		return from, to, false
	}
	return from, to, true
}

func (r coachToolRoutes) dailyLoad(c *gin.Context) {
	if from, to, ok := coachDateRange(c); ok {
		data, err := r.store.CoachDailyTrainingLoad(c.Request.Context(), c.Param("user"), from, to)
		r.respond(c, data, err)
	}
}

func (r coachToolRoutes) planSessions(c *gin.Context) {
	if from, to, ok := coachDateRange(c); ok {
		data, err := r.store.CoachPlanSessions(c.Request.Context(), c.Param("user"), from, to)
		r.respond(c, data, err)
	}
}

func (r coachToolRoutes) personalBests(c *gin.Context) {
	day := c.Query("asof")
	if _, ok := parseCoachDay(c, "asof", day); ok {
		data, err := r.store.CoachPersonalBests(c.Request.Context(), c.Param("user"), day)
		r.respond(c, data, err)
	}
}

func (r coachToolRoutes) weeklyPlan(c *gin.Context) {
	weekStart, _, ok := weekIdentity(c.Param("weekName"))
	if !ok {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid_week_name"})
		return
	}
	row, err := r.store.GetActiveWeeklyPlan(c.Request.Context(), c.Param("user"), weekStart)
	if err != nil || row == nil || row.ContentVersion != storage.WeeklyPlanContentStructured {
		r.respond(c, nil, err)
		return
	}
	document, err := coachPlanDocument(row.Content)
	r.respond(c, document, err)
}

func (r coachToolRoutes) masterPlan(c *gin.Context) {
	day := c.Query("asof")
	if _, ok := parseCoachDay(c, "asof", day); !ok {
		return
	}
	rows, err := r.store.CoachMasterPlans(c.Request.Context(), c.Param("user"))
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	type planRecord struct {
		PlanID   string         `json:"planId"`
		Revision *int64         `json:"revision"`
		Status   string         `json:"status"`
		Content  map[string]any `json:"content"`
	}
	var active, latest *planRecord
	for _, row := range rows {
		document, err := coachPlanDocument(row.Content)
		if err != nil {
			r.respond(c, nil, err)
			return
		}
		if !coachPlanCovers(document, day) {
			continue
		}
		record := &planRecord{row.PlanID, row.Revision, row.Status, document}
		if latest == nil {
			latest = record
		}
		if row.Status == storage.MasterPlanStatusActive {
			if active != nil {
				r.respond(c, nil, fmt.Errorf("multiple active master plans cover %s", day))
				return
			}
			active = record
		}
	}
	if active != nil {
		latest = active
	}
	r.respond(c, latest, nil)
}

func coachPlanDocument(raw string) (map[string]any, error) {
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil || document == nil {
		return nil, errors.New("plan content must be a JSON object")
	}
	return document, nil
}

func coachPlanCovers(document map[string]any, day string) bool {
	dates := func(value map[string]any) (string, string, bool) {
		from, start := value["start_date"].(string)
		to, end := value["end_date"].(string)
		return from, to, start && end
	}
	if from, to, ok := dates(document); ok {
		return from <= day && day <= to
	}
	phases, _ := document["phases"].([]any)
	for _, phase := range phases {
		if object, ok := phase.(map[string]any); ok {
			if from, to, valid := dates(object); valid && from <= day && day <= to {
				return true
			}
		}
	}
	return false
}

type coachRace struct {
	ID       uint64  `json:"race_event_id"`
	Name     string  `json:"name"`
	NameCN   *string `json:"name_cn"`
	Date     string  `json:"race_date"`
	Province *string `json:"province"`
	City     *string `json:"city"`
}

type coachRaceItemSummary struct {
	Type       string   `json:"item_type"`
	DistanceKm *float64 `json:"distance_km"`
}

func coachRaceSummary(row storage.RaceCalendarEvent) coachRace {
	day := row.RaceDate
	if len(day) == 8 {
		day = day[:4] + "-" + day[4:6] + "-" + day[6:]
	}
	return coachRace{row.ID, row.Name, row.NameCN, day, row.Province, row.City}
}

func (r coachToolRoutes) raceSearch(c *gin.Context) {
	from, to, ok := coachDateRange(c)
	if !ok {
		return
	}
	limit := 10
	if value := c.Query("limit"); value != "" {
		number, err := strconv.Atoi(value)
		if err != nil {
			c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid limit"})
			return
		}
		limit = min(max(number, 1), 20)
	}
	ctx := c.Request.Context()
	rows, err := r.store.CoachRaceCalendar(ctx, storage.CoachRaceFilter{
		From: from, To: to, Keyword: c.Query("keyword"), City: c.Query("city"), ItemType: c.Query("item_type"), Limit: limit,
	})
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	items, err := r.store.ListRaceCalendarItemsByEventIDs(ctx, ids)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	itemsByID := make(map[uint64][]coachRaceItemSummary, len(rows))
	for _, item := range items {
		itemsByID[item.RaceEventID] = append(itemsByID[item.RaceEventID], coachRaceItemSummary{item.Type, item.DistanceKm})
	}
	type summary struct {
		coachRace
		Items []coachRaceItemSummary `json:"items"`
	}
	results := make([]summary, 0, len(rows))
	for _, row := range rows {
		results = append(results, summary{coachRaceSummary(row), nonNilSlice(itemsByID[row.ID])})
	}
	r.respond(c, results, nil)
}

type coachRaceItem struct {
	coachRaceItemSummary
	Name             string                        `json:"name"`
	StartPoint       *string                       `json:"start_point"`
	FinishPoint      *string                       `json:"finish_point"`
	RouteDescription *string                       `json:"route_description"`
	TotalAscentM     *int                          `json:"total_ascent_m"`
	ElevationPoints  []storage.RaceElevationPoint  `json:"elevation_points"`
	CourseChallenges []storage.RaceCourseChallenge `json:"course_challenges"`
	AidStations      []storage.RaceAidStation      `json:"aid_stations"`
	Cutoffs          []storage.RaceCutoff          `json:"cutoffs"`
	Reputation       *storage.RaceReputation       `json:"reputation"`
	ContentSource    *string                       `json:"content_source"`
}

type coachRaceCity struct {
	City     string  `json:"city"`
	Overview *string `json:"overview"`
	Food     *string `json:"food"`
}

func (r coachToolRoutes) raceDetail(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("raceId"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, errorResponse{Error: "invalid race ID"})
		return
	}
	ctx := c.Request.Context()
	event, err := r.store.GetRaceCalendarEvent(ctx, id)
	if errors.Is(err, storage.ErrRaceCalendarNotFound) || (err == nil && (event == nil || !event.Published)) {
		r.respond(c, nil, nil)
		return
	}
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	rows, err := r.store.ListRaceCalendarItems(ctx, id)
	if err != nil {
		r.respond(c, nil, err)
		return
	}
	items := make([]coachRaceItem, 0, len(rows))
	for _, row := range rows {
		reputation := row.Reputation
		if reputation != nil {
			reputation = &storage.RaceReputation{Summary: reputation.Summary, Pros: nonNilSlice(reputation.Pros), Cons: nonNilSlice(reputation.Cons)}
		}
		items = append(items, coachRaceItem{
			coachRaceItemSummary: coachRaceItemSummary{row.Type, row.DistanceKm}, Name: row.Name,
			StartPoint: coachPointName(row.StartPoint), FinishPoint: coachPointName(row.FinishPoint),
			RouteDescription: row.RouteDescription, TotalAscentM: row.TotalAscentM,
			ElevationPoints: nonNilSlice(row.ElevationPoints), CourseChallenges: nonNilSlice(row.CourseChallenges),
			AidStations: nonNilSlice(row.AidStations), Cutoffs: nonNilSlice(row.Cutoffs),
			Reputation: reputation, ContentSource: row.ContentSource,
		})
	}
	var city *coachRaceCity
	if event.City != nil && *event.City != "" {
		row, err := r.store.GetRaceCityContent(ctx, *event.City)
		if err != nil {
			r.respond(c, nil, err)
			return
		}
		if row != nil {
			city = &coachRaceCity{City: row.City}
			if row.Intro != nil {
				city.Overview, city.Food = nonEmptyText(row.Intro.Overview), nonEmptyText(row.Intro.Food)
			}
		}
	}
	r.respond(c, struct {
		coachRace
		Climate       *storage.RaceClimate `json:"climate"`
		ContentSource *string              `json:"content_source"`
		Items         []coachRaceItem      `json:"items"`
		City          *coachRaceCity       `json:"city_content"`
	}{coachRaceSummary(*event), event.Climate, event.ContentSource, items, city}, nil)
}

func coachPointName(point *storage.RacePoint) *string {
	if point == nil {
		return nil
	}
	return nonEmptyText(point.Name)
}

func nonEmptyText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func nonNilSlice[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

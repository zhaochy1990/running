package storage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

type CoachLoadDay struct {
	Date           string   `json:"date"`
	TrainingDose   float64  `json:"trainingDose"`
	AcuteLoad      *float64 `json:"acuteLoad"`
	ChronicLoad    *float64 `json:"chronicLoad"`
	Form           *float64 `json:"form"`
	LoadRatio      *float64 `json:"loadRatio"`
	CoverageStatus string   `json:"coverageStatus"`
}

func (s *Store) CoachDailyTrainingLoad(ctx context.Context, userID, from, to string) ([]CoachLoadDay, error) {
	rows := []CoachLoadDay{}
	err := s.db.WithContext(ctx).Model(&DailyTrainingLoad{}).
		Select("date", "training_dose", "acute_load", "chronic_load", "form", "load_ratio", "coverage_status").
		Where("user_id = ? AND date BETWEEN ? AND ?", userID, from, to).
		Order("date ASC").Scan(&rows).Error
	return rows, err
}

type CoachPlanSession struct {
	WorkoutID string  `json:"workout_id"`
	Date      string  `json:"date"`
	Source    string  `json:"source"`
	Kind      string  `json:"kind"`
	Name      string  `json:"name"`
	Summary   *string `json:"summary"`
	SpecJSON  *string `json:"spec_json"`
	SaveToken *string `json:"save_token"`
	Pushed    bool    `json:"pushed"`
}

func (s *Store) CoachPlanSessions(ctx context.Context, userID, from, to string) ([]CoachPlanSession, error) {
	rows := []CoachPlanSession{}
	err := s.db.WithContext(ctx).Table("workout AS w").
		Select(`w.workout_id, w.date, w.source, w.kind, w.name, w.summary, w.spec_json, w.save_token,
			EXISTS (SELECT 1 FROM scheduled_workout AS scheduled
				WHERE scheduled.user_id = w.user_id AND scheduled.status = ?
				AND (scheduled.workout_id = w.workout_id OR (scheduled.workout_id IS NULL
					AND scheduled.planned_date = w.date AND w.source = 'weekly'
					AND scheduled.session_index <=> w.session_index))) AS pushed`, "pushed").
		Where("w.user_id = ? AND w.status = ? AND w.date BETWEEN ? AND ?", userID, WorkoutStatusActive, from, to).
		Order("FIELD(w.source, 'weekly', 'custom', 'watch'), w.created_at, w.workout_id").Scan(&rows).Error
	return rows, err
}

func (s *Store) CoachMasterPlans(ctx context.Context, userID string) ([]MasterPlan, error) {
	var rows []MasterPlan
	err := s.db.WithContext(ctx).Select("plan_id", "revision", "status", "content").
		Where("user_id = ? AND content_version = ? AND status IN ?", userID, MasterPlanContentStructured, []string{MasterPlanStatusActive, MasterPlanStatusSuperseded, "archived"}).
		Order("created_at DESC, plan_id DESC").Find(&rows).Error
	return rows, err
}

type CoachRaceFilter struct {
	From, To, Keyword, City, ItemType string
	Limit                             int
}

var raceLikeEscaper = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func (s *Store) CoachRaceCalendar(ctx context.Context, filter CoachRaceFilter) ([]RaceCalendarEvent, error) {
	query := s.db.WithContext(ctx).
		Select("id", "name", "name_cn", "race_date", "province", "city").
		Where("published = ? AND race_date BETWEEN ? AND ?", true, filter.From, filter.To)
	if filter.Keyword != "" {
		pattern := "%" + raceLikeEscaper.Replace(filter.Keyword) + "%"
		query = query.Where("(name LIKE ? ESCAPE '!' OR name_cn LIKE ? ESCAPE '!')", pattern, pattern)
	}
	if filter.City != "" {
		query = query.Where("city = ?", filter.City)
	}
	if filter.ItemType != "" {
		query = query.Where("EXISTS (SELECT 1 FROM race_calendar_item i WHERE i.race_event_id = race_calendar.id AND i.type = ?)", filter.ItemType)
	}
	var rows []RaceCalendarEvent
	err := query.Order("race_date ASC, id ASC").Limit(filter.Limit).Find(&rows).Error
	return rows, err
}

type CoachPersonalBest struct {
	Distance        string  `json:"distance"`
	TimeSec         float64 `json:"timeSec"`
	AchievedAt      *string `json:"achievedAt"`
	ActivityLabelID string  `json:"activityLabelId"`
}

func (s *Store) CoachPersonalBests(ctx context.Context, userID, cutoff string) ([]CoachPersonalBest, error) {
	var rows []PersonalBest
	if err := s.db.WithContext(ctx).
		Where("user_id = ? AND achieved_at <= ?", userID, cutoff).
		Order("pb_time_sec ASC, distance ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]CoachPersonalBest, 0, len(rows))
	for _, row := range rows {
		var entry struct {
			LabelID string `json:"label_id"`
		}
		if json.Unmarshal([]byte(row.EntryJSON), &entry) != nil || entry.LabelID == "" {
			return nil, errors.New("personal best has no activity label ID")
		}
		result = append(result, CoachPersonalBest{row.Distance, math.Floor(row.PBTimeSec*10+0.5) / 10, row.AchievedAt, entry.LabelID})
	}
	return result, nil
}

type CoachRecoveryDay struct {
	Date string   `json:"date"`
	RHR  *float64 `json:"rhr"`
	HRV  *float64 `json:"hrv"`
}

func (s *Store) CoachDailyRecovery(ctx context.Context, user, from, to string) ([]CoachRecoveryDay, error) {
	rows := []CoachRecoveryDay{}
	err := s.db.WithContext(ctx).Table("daily_health AS h").
		Select("h.date, h.rhr, MAX(v.last_night_avg) AS hrv").
		Joins("LEFT JOIN daily_hrv v ON v.user_id = h.user_id AND REPLACE(v.date, '-', '') = REPLACE(h.date, '-', '')").
		Where("h.user_id = ? AND REPLACE(h.date, '-', '') BETWEEN ? AND ?", user, compactDay(from), compactDay(to)).
		Group("h.date, h.rhr").Order("h.date ASC").Scan(&rows).Error
	for i := range rows {
		rows[i].Date = coachDisplayDay(rows[i].Date)
	}
	return rows, err
}

type CoachHRVBaseline struct {
	Date     string   `json:"date"`
	Low      *float64 `json:"low"`
	High     *float64 `json:"high"`
	Provider string   `json:"provider"`
}

func (s *Store) CoachHRVBaseline(ctx context.Context, user, day string) (*CoachHRVBaseline, error) {
	var row CoachHRVBaseline
	result := s.db.WithContext(ctx).Table("daily_hrv h").
		Select("h.date, h.baseline_balanced_low AS low, h.baseline_balanced_upper AS high, h.provider").
		Joins("JOIN dashboard d ON d.user_id = h.user_id AND d.provider = h.provider").
		Where("h.user_id = ? AND REPLACE(h.date, '-', '') <= ?", user, compactDay(day)).
		Where("h.baseline_balanced_low IS NOT NULL AND h.baseline_balanced_upper IS NOT NULL").
		Order("REPLACE(h.date, '-', '') DESC").Limit(1).Scan(&row)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	row.Date = coachDisplayDay(row.Date)
	return &row, nil
}

func compactDay(day string) string { return strings.ReplaceAll(day, "-", "") }

func coachDisplayDay(day string) string {
	if len(day) == 8 {
		return day[:4] + "-" + day[4:6] + "-" + day[6:]
	}
	return day
}

type CoachRaceEffortRow struct {
	Date       time.Time
	LabelID    string
	Name       *string
	Sport      *string
	DistanceM  *float64
	DurationS  *float64
	AvgPaceSKm *float64
	AvgHR      *int
	MaxHR      *int
	Feel       *float64
	FromRaces  bool
	FromClass  bool
}

func (s *Store) CoachRaceHistory(ctx context.Context, user string, before time.Time, distanceM, limit int) ([]CoachRaceEffortRow, error) {
	rows := []CoachRaceEffortRow{}
	err := s.db.WithContext(ctx).Table("activities a").
		Select(`a.date, a.label_id, a.name, a.sport, a.distance_m, a.duration_s, a.avg_pace_s_km, a.avg_hr, a.max_hr, a.feel,
			(r.label_id IS NOT NULL) AS from_races, (COALESCE(t.session_class, '') = 'race') AS from_class`).
		Joins("LEFT JOIN races r ON r.user_id = a.user_id AND r.label_id = a.label_id").
		Joins("LEFT JOIN activity_training_load t ON t.user_id = a.user_id AND t.label_id = a.label_id").
		Where("a.user_id = ? AND a.date < ? AND a.sport LIKE 'run%' AND a.distance_m >= ?", user, before.UTC(), distanceM).
		Where("(r.label_id IS NOT NULL OR t.session_class = 'race')").
		Order("a.date DESC, a.label_id DESC").Limit(limit).Scan(&rows).Error
	return rows, err
}

type CoachActivitySummary struct {
	Activity       `gorm:"embedded"`
	TrainingDose   *float64
	SessionClass   *string
	SessionSubtype *string
	HasRITWork     *bool `gorm:"column:has_rit_work"`
}

const CoachActivityPageSize = 200

type CoachActivityPageFilter struct {
	From, Before, After time.Time
	AfterLabelID        string
	ExcludeStrength     bool
}

func (s *Store) CoachActivitySummaries(ctx context.Context, user string, filter CoachActivityPageFilter) ([]CoachActivitySummary, error) {
	var rows []CoachActivitySummary
	query := s.db.WithContext(ctx).Table("activities").
		Select("activities.*, training.training_dose, training.session_class, training.session_subtype, training.has_rit_work").
		Joins("LEFT JOIN activity_training_load AS training ON training.user_id = activities.user_id AND training.label_id = activities.label_id").
		Where("activities.user_id = ? AND activities.date >= ? AND activities.date < ?", user, filter.From.UTC(), filter.Before.UTC())
	if filter.ExcludeStrength {
		query = query.Where("NOT COALESCE(" + joinedStrengthActivityPredicate + ", FALSE)")
	}
	if !filter.After.IsZero() {
		query = query.Where("(activities.date > ? OR (activities.date = ? AND activities.label_id > ?))",
			filter.After.UTC(), filter.After.UTC(), filter.AfterLabelID)
	}
	err := query.Order("activities.date ASC, activities.label_id ASC").Limit(CoachActivityPageSize).Scan(&rows).Error
	return rows, err
}

func (s *Store) CoachManualStrengthSummaries(ctx context.Context, user string, from, before time.Time) ([]ManualStrengthRecord, error) {
	var rows []ManualStrengthRecord
	err := s.db.WithContext(ctx).Select("id", "name", "started_at").
		Where("user_id = ? AND started_at >= ? AND started_at < ?", user, from.UTC(), before.UTC()).
		Order("started_at ASC, id ASC").Find(&rows).Error
	return rows, err
}

type CoachUserInjury struct {
	Description        string `json:"description"`
	RecoveryStatus     string `json:"recoveryStatus"`
	RunningRestriction string `json:"runningRestriction"`
}

func (s *Store) CoachUserInjuries(ctx context.Context, user string) ([]CoachUserInjury, error) {
	rows := []CoachUserInjury{}
	err := s.db.WithContext(ctx).Model(&InjuryRecord{}).
		Select("description", "recovery_status", "running_restriction").
		Where("user_id = ?", user).Order("created_at ASC, id ASC").Scan(&rows).Error
	return rows, err
}

package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/zhaochy1990/stride/internal/job"
	"github.com/zhaochy1990/stride/internal/utils/timefmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) RollingInputs(ctx context.Context, uid string, scope *job.RollingScope) (string, error) {
	var digest string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		digest, err = rollingInputs(tx, uid, scope, false)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return digest, err
}

func rollingInputs(tx *gorm.DB, uid string, scope *job.RollingScope, lock bool) (string, error) {
	day, err := time.ParseInLocation(time.DateOnly, scope.Day, timefmt.Shanghai)
	if err != nil {
		return "", err
	}
	first := day.AddDate(0, 0, -28-(int(day.Weekday())+6)%7)
	last, _ := job.ParseRollingDay(scope.WeekStarts[len(scope.WeekStarts)-1])
	end := last.AddDate(0, 0, 7).Format(time.DateOnly)
	watchArgs := []any{uid, first.AddDate(0, 0, 28).Format(time.DateOnly), end, first.AddDate(0, 0, 28).Format(time.DateOnly), end}
	if lock {
		var ids []string
		for _, q := range []struct {
			query string
			args  []any
		}{
			{"SELECT plan_id FROM weekly_plan WHERE user_id=? AND week_start BETWEEN ? AND ? ORDER BY week_start FOR UPDATE", []any{uid, first.Format(time.DateOnly), end}},
			{"SELECT workout_id FROM workout FORCE INDEX(idx_workout_user_date) WHERE user_id=? AND date BETWEEN ? AND ? ORDER BY date FOR UPDATE", []any{uid, first.Format(time.DateOnly), end}},
			{"SELECT id FROM scheduled_workout WHERE user_id=? AND (planned_date BETWEEN ? AND ? OR date BETWEEN ? AND ?) ORDER BY id FOR UPDATE", watchArgs},
			{"SELECT label_id FROM activities FORCE INDEX(idx_rolling_activity_day) WHERE user_id=? AND date>=? AND date<? ORDER BY date FOR UPDATE", []any{uid, first.UTC(), day.AddDate(0, 0, 1).UTC()}},
		} {
			ids = nil
			if err := tx.Raw(q.query, q.args...).Scan(&ids).Error; err != nil {
				return "", err
			}
		}
		var keys []string
		if len(ids) > 0 {
			if err := tx.Raw("SELECT label_id FROM laps WHERE user_id=? AND label_id IN ? ORDER BY label_id,lap_index FOR UPDATE", uid, ids).Scan(&keys).Error; err != nil {
				return "", err
			}
			if err := tx.Raw("SELECT label_id FROM activity_training_load FORCE INDEX(PRIMARY) WHERE user_id=? AND label_id IN ? ORDER BY label_id FOR UPDATE", uid, ids).Scan(&keys).Error; err != nil {
				return "", err
			}
		}
		if err := tx.Raw("SELECT date FROM daily_training_load FORCE INDEX(PRIMARY) WHERE user_id=? AND date BETWEEN ? AND ? ORDER BY date FOR UPDATE", uid, first.Format(time.DateOnly), scope.Day).Scan(&keys).Error; err != nil {
			return "", err
		}
	}
	h := sha256.New()
	encoder := json.NewEncoder(h)
	if err := encoder.Encode(scope); err != nil {
		return "", err
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{"SELECT plan_id,status,revision,created_at,content FROM master_plan WHERE user_id=? ORDER BY plan_id", []any{uid}},
		{"SELECT plan_id,revision,status,master_plan_id,week_start,created_at,content FROM weekly_plan WHERE user_id=? ORDER BY week_start", []any{uid}},
		{"SELECT workout_id,date,source,kind,status,updated_at,plan_id,session_index,spec_json,total_distance_m,total_duration_s,estimated_dose FROM workout WHERE user_id=? AND date BETWEEN ? AND ? ORDER BY workout_id", []any{uid, first.Format(time.DateOnly), end}},
		{"SELECT id,week_folder,planned_date,date,kind,pushed_at,updated_at,session_index,workout_id,status,completed_label_id,spec_json FROM scheduled_workout WHERE user_id=? AND (planned_date BETWEEN ? AND ? OR date BETWEEN ? AND ?) ORDER BY id", watchArgs},
		{"SELECT l.label_id,l.lap_index,l.lap_type,l.exercise_type,l.distance_m,l.duration_s FROM laps l JOIN activities a ON l.user_id=a.user_id AND l.label_id=a.label_id WHERE a.user_id=? AND a.date>=? AND a.date<? ORDER BY l.label_id,l.lap_index,l.lap_type", []any{uid, first.UTC(), day.AddDate(0, 0, 1).UTC()}},
		{"SELECT a.label_id,a.date,a.sport,a.sport_name,a.name,a.distance_m,a.duration_s,a.synced_at,t.session_class,t.training_dose,t.excluded_from_pmc,t.coverage_status,t.computed_at,t.algorithm_version,t.calibration_id FROM activities a LEFT JOIN activity_training_load t ON a.user_id=t.user_id AND a.label_id=t.label_id WHERE a.user_id=? AND a.date>=? AND a.date<? ORDER BY a.label_id", []any{uid, day.AddDate(0, 0, -730).UTC(), day.AddDate(0, 0, 1).UTC()}},
		{"SELECT date,training_dose,acute_load,chronic_load,coverage_status,computed_at,algorithm_version,calibration_id,calibration_provenance_json FROM daily_training_load WHERE user_id=? AND date BETWEEN ? AND ? ORDER BY date", []any{uid, first.Format(time.DateOnly), scope.Day}},
		{"SELECT * FROM running_calibration_policy ORDER BY policy_key", nil},
		{"SELECT * FROM running_calibration_user_override WHERE user_id=?", []any{uid}},
		{"SELECT id,algorithm_version,algorithm_revision,computed_at,as_of_date,threshold_hr,threshold_speed_mps,rhr_baseline,source_json FROM running_calibration_snapshot WHERE user_id=? AND as_of_date<=? ORDER BY id", []any{uid, scope.Day}},
		{"SELECT * FROM races WHERE user_id=? ORDER BY label_id", []any{uid}},
		{"SELECT * FROM personal_bests WHERE user_id=? ORDER BY distance", []any{uid}},
		{"SELECT * FROM onboarding_recent_analysis WHERE user_id=? ORDER BY id", []any{uid}},
		{"SELECT c.* FROM onboarding_sync_stage_coverage c JOIN pipeline_runs p ON c.session_id=p.run_id WHERE p.user_id=? ORDER BY c.id", []any{uid}},
		{"SELECT revision,provider FROM watch_binding_state WHERE user_id=?", []any{uid}},
	} {
		var rows []map[string]any
		if err := tx.Raw(q.query, q.args...).Scan(&rows).Error; err != nil {
			return "", err
		}
		if err := encoder.Encode(rows); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("rolling/1:%x", h.Sum(nil)), nil
}

func checkRollingInputs(tx *gorm.DB, uid string, guard *RollingPublishGuard, master *MasterPlan, items []WeeklyPlanBatchItem) error {
	var running jobModel
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=? AND user_id=?", guard.JobID, uid).Take(&running).Error; err != nil {
		return err
	}
	lineage, scope, ok := job.DecodeRollingRequest(running.InputJSON)
	if !ok || scope.MasterRowID != master.PlanID || scope.Day != guard.ExpectedDay || *scope.MasterRevision != *guard.ExpectedMasterRevision || lineage == "" || running.Type != job.RollingJobType || running.Status != string(job.StatusRunning) || running.Attempts != guard.ClaimAttempt || running.InputJSON != guard.InputJSON {
		return ErrWeeklyPlanBoundaryChanged
	}
	guard.SlotDeadline = time.Time{}
	var season struct {
		Lineage      string `json:"master_plan_id"`
		Availability struct {
			Windows []struct {
				Day   string `json:"day"`
				Start string `json:"start_time"`
			} `json:"available_training_windows"`
			Unavailable []string `json:"unavailable_days"`
		} `json:"availability"`
		Start string `json:"start_date"`
		End   string `json:"end_date"`
	}
	if json.Unmarshal([]byte(master.Content), &season) != nil {
		return ErrWeeklyPlanBoundaryChanged
	}
	start, valid := job.ParseRollingDay(season.Start)
	if (season.Lineage != "" && season.Lineage != lineage) || (season.Lineage == "" && master.PlanID != lineage) || !valid || start.AddDate(0, 0, 7*(scope.StartWeek-1)).Format(time.DateOnly) != scope.WeekStarts[0] || scope.WeekStarts[len(scope.WeekStarts)-1] > season.End {
		return ErrWeeklyPlanBoundaryChanged
	}
	actual, err := rollingInputs(tx, uid, scope, true)
	if err != nil {
		return err
	}
	if guard.OmittedWeek != "" {
		day, _ := job.ParseRollingDay(scope.Day)
		monday := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
		next := monday.AddDate(0, 0, 7).Format(time.DateOnly)
		if guard.OmittedWeek != monday.Format(time.DateOnly) || !slices.Contains(scope.Targets, next) || (scope.Kind != job.RollingScopeKindTargetOnly && !slices.Contains(scope.Omittable, guard.OmittedWeek)) {
			return ErrWeeklyPlanBoundaryChanged
		}
		var count int64
		if err := tx.Model(&WeeklyPlan{}).Where("user_id=? AND week_start=?", uid, guard.OmittedWeek).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 || slices.ContainsFunc(items, func(item WeeklyPlanBatchItem) bool { return item.WeekStart == guard.OmittedWeek }) {
			return ErrWeeklyPlanBoundaryChanged
		}
		guard.proofWeek = next
	}
	if actual != guard.ExpectedInputs {
		return ErrWeeklyPlanBoundaryChanged
	}
	var other []Workout
	last, _ := job.ParseRollingDay(scope.WeekStarts[len(scope.WeekStarts)-1])
	if err := tx.Model(&Workout{}).Where("user_id=? AND status=? AND source<>? AND date BETWEEN ? AND ?", uid, WorkoutStatusActive, WorkoutSourceWeekly, scope.Day, last.AddDate(0, 0, 6).Format(time.DateOnly)).Order("workout_id").Find(&other).Error; err != nil {
		return err
	}
	if len(other) != len(guard.FixedWorkoutIDs) {
		return ErrWeeklyPlanBoundaryChanged
	}
	for i, r := range other {
		if r.WorkoutID != guard.FixedWorkoutIDs[i] || r.Kind != "run" || r.Date <= scope.Day || r.SpecJSON == nil || r.TotalDistanceM == nil || *r.TotalDistanceM <= 0 || r.EstimatedDose == nil || *r.EstimatedDose <= 0 || slices.ContainsFunc(items, func(item WeeklyPlanBatchItem) bool { return r.Date >= item.WeekStart }) {
			return ErrWeeklyPlanBoundaryChanged
		}
	}
	for _, item := range items {
		if !slices.Contains(scope.Targets, item.WeekStart) {
			return ErrWeeklyPlanBoundaryChanged
		}
		monday, _ := job.ParseRollingDay(item.WeekStart)
		if item.WeekStart == scope.Day {
			var doc weeklyPlanWorkoutContent
			if json.Unmarshal([]byte(item.Content), &doc) != nil {
				return ErrWeeklyPlanBoundaryChanged
			}
			for _, session := range doc.Sessions {
				if session.Date != scope.Day {
					continue
				}
				if scope.Origin != "scan" || scope.EarliestDate != scope.Day || monday.Weekday() != time.Monday || slices.Contains(season.Availability.Unavailable, "monday") {
					return ErrWeeklyPlanBoundaryChanged
				}
				for _, slot := range season.Availability.Windows {
					if slot.Day != "monday" {
						continue
					}
					start, err := time.ParseInLocation("2006-01-02 15:04", scope.Day+" "+slot.Start, timefmt.Shanghai)
					if err != nil {
						return ErrWeeklyPlanBoundaryChanged
					}
					if guard.SlotDeadline.IsZero() || start.Before(guard.SlotDeadline) {
						guard.SlotDeadline = start
					}
				}
				if guard.SlotDeadline.IsZero() || !time.Now().Before(guard.SlotDeadline) {
					return ErrWeeklyPlanBoundaryChanged
				}
				var rest int64
				if err := tx.Model(&DailyTrainingLoad{}).Where("user_id=? AND date=? AND coverage_status='rest_confirmed' AND training_dose=0", uid, scope.Day).Count(&rest).Error; err != nil {
					return err
				}
				if rest != 1 {
					return ErrWeeklyPlanBoundaryChanged
				}
				break
			}
		}
		var existing int64
		if err := tx.Model(&WeeklyPlan{}).Where("user_id=? AND week_start=? AND status='active'", uid, item.WeekStart).Count(&existing).Error; err != nil {
			return err
		}
		if existing > 0 {
			return ErrWeeklyPlanExists
		}
		var conflicts int64
		if err := tx.Model(&Workout{}).Where("user_id=? AND status=? AND (source=? OR date>=?) AND date BETWEEN ? AND ?", uid, WorkoutStatusActive, WorkoutSourceWeekly, scope.Day, item.WeekStart, monday.AddDate(0, 0, 6).Format(time.DateOnly)).Count(&conflicts).Error; err != nil {
			return err
		}
		if conflicts != 0 {
			return ErrWeeklyPlanBoundaryChanged
		}
	}
	return nil
}

func (s *Store) MaterializedRuns(ctx context.Context, uid string, plans []WeeklyPlan) (map[string]bool, error) {
	ids := make([]string, 0, len(plans))
	for _, p := range plans {
		ids = append(ids, p.PlanID)
	}
	valid := map[string]bool{}
	if len(ids) == 0 {
		return valid, nil
	}
	var rows []Workout
	if err := s.db.WithContext(ctx).Where("user_id=? AND source=? AND kind='run' AND status=? AND plan_id IN ?", uid, WorkoutSourceWeekly, WorkoutStatusActive, ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	byPlan := map[string][]Workout{}
	for _, r := range rows {
		byPlan[*r.PlanID] = append(byPlan[*r.PlanID], r)
	}
	for _, p := range plans {
		var parsed weeklyPlanWorkoutContent
		if json.Unmarshal([]byte(p.Content), &parsed) != nil {
			continue
		}
		runs := byPlan[p.PlanID]
		count := 0
		for _, session := range parsed.Sessions {
			if session.Kind != "run" {
				continue
			}
			count++
			found := false
			for _, r := range runs {
				if r.Date == session.Date && r.SessionIndex != nil && *r.SessionIndex == session.SessionIndex && r.SpecJSON != nil && *r.SpecJSON == string(session.Spec) && reflect.DeepEqual(r.EstimatedDose, session.EstimatedDose) && reflect.DeepEqual(r.TotalDistanceM, session.TotalDistanceM) {
					found = true
					break
				}
			}
			if !found {
				count = -1
				break
			}
		}
		valid[p.PlanID] = count > 0 && count == len(runs)
	}
	return valid, nil
}

func (s *Store) VerifiedRollingGaps(ctx context.Context, uid string, plans []WeeklyPlan) (map[string]bool, map[string]bool, error) {
	resumed := map[string]bool{}
	verified := map[string]bool{}
	active, err := s.GetCurrentMasterPlan(ctx, uid)
	if err != nil || active == nil || active.Revision == nil {
		return verified, resumed, err
	}
	var jobs []jobModel
	if err := s.db.WithContext(ctx).Select("id,status,input_json,result_json").Where("user_id=? AND job_type=?", uid, job.RollingJobType).Find(&jobs).Error; err != nil {
		return nil, nil, err
	}
	for _, j := range jobs {
		master, scope, ok := job.DecodeRollingRequest(j.InputJSON)
		if !ok || scope.MasterRowID != active.PlanID || *scope.MasterRevision != *active.Revision {
			continue
		}
		for _, p := range plans {
			if p.OmissionJobID != nil && *p.OmissionJobID == j.ID && p.MasterPlanID != nil && *p.MasterPlanID == master && p.Revision == 1 && len(p.WeekStart) >= 10 && slices.Contains(scope.Targets, p.WeekStart[:10]) {
				day, _ := job.ParseRollingDay(scope.Day)
				next := day.AddDate(0, 0, 7-(int(day.Weekday())+6)%7)
				if next.Format(time.DateOnly) == p.WeekStart[:10] {
					verified[p.PlanID] = true
				}
			}
		}
		if j.Status != "done" {
			continue
		}
		var result struct {
			Decision string `json:"decision"`
			Window   struct {
				Mode  string `json:"mode"`
				Start int    `json:"start_week"`
			} `json:"window"`
			Verified bool     `json:"publish_verified"`
			Master   string   `json:"master_plan_id"`
			Revision int64    `json:"master_revision"`
			Omitted  []string `json:"omitted_weeks"`
			Weeks    []struct {
				Start    string `json:"week_start"`
				ID       string `json:"plan_id"`
				Revision int64  `json:"revision"`
			} `json:"weekly_weeks"`
		}
		if json.Unmarshal([]byte(j.ResultJSON), &result) != nil || result.Decision != "completed" || !result.Verified || result.Master != master || result.Revision != *active.Revision {
			continue
		}
		day, _ := job.ParseRollingDay(scope.Day)
		monday := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
		next := monday.AddDate(0, 0, 7).Format(time.DateOnly)
		if len(result.Omitted) == 0 && scope.Kind == job.RollingScopeKindBlock && result.Window.Mode == "catch_up" && result.Window.Start == scope.StartWeek && scope.WeekStarts[0] == monday.Format(time.DateOnly) && slices.Contains(scope.Targets, scope.WeekStarts[0]) {
			for _, w := range result.Weeks {
				if w.Start != scope.WeekStarts[0] || w.Revision != 1 {
					continue
				}
				for _, p := range plans {
					if p.PlanID == w.ID && p.MasterPlanID != nil && *p.MasterPlanID == master && p.Revision == w.Revision && len(p.WeekStart) >= 10 && p.WeekStart[:10] == w.Start {
						resumed[p.PlanID] = true
					}
				}
			}
		}
		if len(result.Omitted) != 1 || result.Omitted[0] != monday.Format(time.DateOnly) || !slices.Contains(scope.Targets, next) || (scope.Kind != "target_only" && !slices.Contains(scope.Omittable, result.Omitted[0])) {
			continue
		}
		for _, w := range result.Weeks {
			if w.Start != next {
				continue
			}
			for _, p := range plans {
				if p.PlanID == w.ID && p.MasterPlanID != nil && *p.MasterPlanID == master && p.Revision == w.Revision && len(p.WeekStart) >= 10 && p.WeekStart[:10] == next {
					verified[p.PlanID] = true
				}
			}
		}
	}
	return verified, resumed, nil
}

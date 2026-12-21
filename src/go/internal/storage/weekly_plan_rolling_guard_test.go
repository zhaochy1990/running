package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/go-sql-driver/mysql"
	"github.com/zhaochy1990/stride/internal/job"
	"gorm.io/gorm"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zhaochy1990/stride/internal/utils/timefmt"
)

func rollingGuardFixture(t *testing.T, st *Store) (string, string, int64) {
	t.Helper()
	migrateBatchWeeklyPlans(t, st)
	migrateMasterPlan(t, st)
	if err := st.AutoMigratePlanInjury(context.Background()); err != nil {
		t.Fatalf("automigrate plan_injury: %v", err)
	}
	uid := uuid.NewString()
	master := uuid.NewString()
	seedRollingMaster(t, st, uid, master)
	active, err := st.GetCurrentMasterPlan(context.Background(), uid)
	if err != nil || active == nil || active.Revision == nil {
		t.Fatalf("active master: %+v err=%v", active, err)
	}
	return uid, master, *active.Revision
}

func rollingGuardFor(revision int64, day string) RollingPublishGuard {
	return RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: day}
}

func rollingDate(offset int) string {
	return timefmt.ShanghaiWeekStart(time.Now()).AddDate(0, 0, offset).Format(time.DateOnly)
}

func claimedGuard(t *testing.T, st *Store, uid, master string, guard RollingPublishGuard) RollingPublishGuard {
	t.Helper()
	ctx := context.Background()
	for _, migrate := range []func(context.Context) error{st.AutoMigrateWatch, st.AutoMigrateOnboardingSync, st.AutoMigrateScheduledWorkout} {
		if err := migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	active, err := st.GetCurrentMasterPlan(ctx, uid)
	if err != nil || active == nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`{"master_plan_id":%q,"start_date":%q,"end_date":%q}`, master, rollingDate(0), rollingDate(20))
	if err := st.db.Model(&MasterPlan{}).Where("plan_id=?", active.PlanID).Update("content", content).Error; err != nil {
		t.Fatal(err)
	}
	targets := []string{rollingDate(7), rollingDate(14)}
	scope := job.RollingScope{Protocol: 1, Kind: "block", Origin: "chat", Day: timefmt.ShanghaiDayStr(time.Now()), MasterRowID: active.PlanID, MasterRevision: active.Revision, StartWeek: 2, EndWeek: 3, EarliestDate: targets[0], WeekStarts: targets, Targets: targets, Omittable: []string{}}
	if !scope.Valid() {
		t.Fatal("invalid fixture scope")
	}
	raw, err := json.Marshal(map[string]any{"master_plan_id": master, "scope": scope})
	if err != nil {
		t.Fatal(err)
	}
	guard.JobID, guard.ClaimAttempt, guard.InputJSON = uuid.NewString(), 1, string(raw)
	if err := st.db.Create(&jobModel{ID: guard.JobID, UserID: &uid, Type: job.RollingJobType, Status: "running", Attempts: 1, InputJSON: string(raw), CreatedAt: time.Now(), UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	guard.ExpectedInputs, err = st.RollingInputs(ctx, uid, &scope)
	if err != nil {
		t.Fatal(err)
	}
	return guard
}

func rollingWeek(weekStart string) WeeklyPlanBatchItem {
	return WeeklyPlanBatchItem{WeekStart: weekStart, Content: batchWeeklyContent(weekStart, weekStart, "滚动周")}
}

func TestApplyRollingWeeklyPlansInsertsOnlyMissingWeeks(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))

	applied, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}, master, claimedGuard(t, st, uid, master, guard))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(applied) != 2 || applied[0].Revision != 1 || applied[1].Revision != 1 || applied[0].Replaced || applied[1].Replaced {
		t.Fatalf("applied=%+v", applied)
	}
	plan, err := st.GetActiveWeeklyPlan(ctx, uid, rollingDate(14))
	if err != nil || plan == nil || plan.PlanID != applied[1].PlanID || plan.MasterPlanID == nil || *plan.MasterPlanID != master {
		t.Fatalf("stored week=%+v err=%v", plan, err)
	}
}

func TestApplyRollingWeeklyPlansRejectsExistingWeekEvenWithReplacement(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	existing := seedBatchWeek(t, st, uid, master, rollingDate(7), rollingDate(7), "已发布周")
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))
	items := []WeeklyPlanBatchItem{
		{WeekStart: rollingDate(7), Content: batchWeeklyContent(rollingDate(7), rollingDate(8), "试图替换"), Replacement: &WeeklyPlanReplacement{PlanID: existing.PlanID, Revision: existing.Revision}},
		rollingWeek(rollingDate(14)),
	}

	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, claimedGuard(t, st, uid, master, guard)); !errors.Is(err, ErrWeeklyPlanExists) {
		t.Fatalf("err=%v want ErrWeeklyPlanExists", err)
	}
	after, err := st.GetActiveWeeklyPlan(ctx, uid, rollingDate(7))
	if err != nil || after == nil || after.PlanID != existing.PlanID || after.Revision != existing.Revision || after.Content != existing.Content {
		t.Fatalf("existing week changed: %+v err=%v", after, err)
	}
	leaked, err := st.GetActiveWeeklyPlan(ctx, uid, rollingDate(14))
	if err != nil || leaked != nil {
		t.Fatalf("later week leaked after rollback: %+v err=%v", leaked, err)
	}
}

func TestApplyRollingWeeklyPlansRejectsStaleGuardInputs(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	today := timefmt.ShanghaiDayStr(time.Now())
	cases := []struct {
		name  string
		guard func(revision int64) RollingPublishGuard
		want  error
	}{
		{"revision advanced", func(revision int64) RollingPublishGuard { return rollingGuardFor(revision+1, today) }, ErrMasterPlanRevisionChanged},
		{"day changed", func(revision int64) RollingPublishGuard { return rollingGuardFor(revision, "2000-01-01") }, ErrWeeklyPlanDayChanged},
		{"boundary absent but present", func(revision int64) RollingPublishGuard {
			return RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: rollingDate(0)}}}
		}, ErrWeeklyPlanBoundaryChanged},
	}
	for index, testCase := range cases {
		uid, master, revision := rollingGuardFixture(t, st)
		if index == 2 {
			seedBatchWeek(t, st, uid, master, rollingDate(0), rollingDate(0), "并发写入的边界周")
		}
		if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}, master, claimedGuard(t, st, uid, master, testCase.guard(revision))); !errors.Is(err, testCase.want) {
			t.Fatalf("%s: err=%v want %v", testCase.name, err, testCase.want)
		}
		if plan, err := st.GetActiveWeeklyPlan(ctx, uid, rollingDate(7)); err != nil || plan != nil {
			t.Fatalf("%s: week leaked: %+v err=%v", testCase.name, plan, err)
		}
	}
}

func TestApplyRollingWeeklyPlansVerifiesBoundaryIdentity(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	today := timefmt.ShanghaiDayStr(time.Now())
	uid, master, revision := rollingGuardFixture(t, st)
	boundary := seedBatchWeek(t, st, uid, master, rollingDate(0), rollingDate(0), "边界周")
	items := []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}

	matching := RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: rollingDate(0), PlanID: boundary.PlanID, Revision: boundary.Revision}}}
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, claimedGuard(t, st, uid, master, matching)); err != nil {
		t.Fatalf("matching boundary rejected: %v", err)
	}

	uid, master, revision = rollingGuardFixture(t, st)
	replaced := seedBatchWeek(t, st, uid, master, rollingDate(0), rollingDate(0), "第一版")
	stale := RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: rollingDate(0), PlanID: replaced.PlanID, Revision: replaced.Revision + 1}}}
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, claimedGuard(t, st, uid, master, stale)); !errors.Is(err, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("stale boundary err=%v want ErrWeeklyPlanBoundaryChanged", err)
	}
}

func TestApplyRollingWeeklyPlansRejectsActiveInjuryState(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	if _, err := st.EnterInjuryState(ctx, uid, master, "膝盖不适", "reduced"); err != nil {
		t.Fatalf("enter injury: %v", err)
	}
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}, master, claimedGuard(t, st, uid, master, guard)); !errors.Is(err, ErrRollingInjuryStateActive) {
		t.Fatalf("err=%v want ErrRollingInjuryStateActive", err)
	}
	if plan, err := st.GetActiveWeeklyPlan(ctx, uid, rollingDate(7)); err != nil || plan != nil {
		t.Fatalf("week leaked behind injury state: %+v err=%v", plan, err)
	}
}

func TestRollingRequiresFullGuard(t *testing.T) {
	st := openTestStore(t)
	uid, master, revision := rollingGuardFixture(t, st)
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))
	if _, err := st.ApplyRollingWeeklyPlans(context.Background(), uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}, master, guard); !errors.Is(err, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("empty job guard: %v", err)
	}
}

func TestApplyRollingWeeklyPlansClaimAndRetry(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	guard := claimedGuard(t, st, uid, master, rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now())))
	items := []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}
	for _, mutate := range []func(*RollingPublishGuard){func(g *RollingPublishGuard) { g.ClaimAttempt++ }, func(g *RollingPublishGuard) { g.ExpectedInputs += "stale" }} {
		bad := guard
		mutate(&bad)
		if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, bad); !errors.Is(err, ErrWeeklyPlanBoundaryChanged) {
			t.Fatalf("stale: %v", err)
		}
	}
	count := 0
	cb := st.db.Callback().Create()
	if err := cb.Before("gorm:create").Register("test:rolling", func(tx *gorm.DB) {
		if tx.Statement.Table == "weekly_plan" {
			count++
			if count == 2 {
				tx.AddError(&mysql.MySQLError{Number: 1213})
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer cb.Remove("test:rolling")
	result, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, guard)
	if err != nil || count != 4 || len(result) != 2 || result[0].Revision != 1 || result[1].Revision != 1 {
		t.Fatalf("count=%d result=%v err=%v", count, result, err)
	}
}

func TestRollingOmissionSurvivesLostReceipt(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	g := claimedGuard(t, st, uid, master, rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now())))
	_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
	sc.Kind = "target_only"
	sc.EndWeek = sc.StartWeek
	sc.WeekStarts = sc.WeekStarts[:1]
	sc.Targets = sc.WeekStarts
	raw, _ := json.Marshal(map[string]any{"master_plan_id": master, "scope": sc})
	g.InputJSON = string(raw)
	if err := st.db.Model(&jobModel{}).Where("id=?", g.JobID).Update("input_json", g.InputJSON).Error; err != nil {
		t.Fatal(err)
	}
	g.ExpectedInputs, _ = st.RollingInputs(ctx, uid, sc)
	g.OmittedWeek = rollingDate(0)
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}, master, g); err != nil {
		t.Fatal(err)
	}
	plans, err := st.ListActiveWeeklyPlans(ctx, uid)
	if err != nil || len(plans) != 1 {
		t.Fatal(err)
	}
	for _, status := range []string{"running", "failed", "done"} {
		if err := st.db.Model(&jobModel{}).Where("id=?", g.JobID).Updates(map[string]any{"status": status, "result_json": `{"decision":"no_op"}`}).Error; err != nil {
			t.Fatal(err)
		}
		proof, _, err := st.VerifiedRollingGaps(ctx, uid, plans)
		if err != nil || !proof[plans[0].PlanID] {
			t.Fatalf("status %s omission lost %v", status, err)
		}
	}
	plans[0].Revision++
	proof, _, err := st.VerifiedRollingGaps(ctx, uid, plans)
	if err != nil || proof[plans[0].PlanID] {
		t.Fatal("replaced receipt accepted")
	}
}

func TestRollingPriorCustomNeedsExactAcknowledgementAndSnapshot(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	d := timefmt.ShanghaiDayStr(time.Now())
	tomorrow, _ := job.ParseRollingDay(d)
	prior := tomorrow.AddDate(0, 0, 1).Format(time.DateOnly)
	if prior >= rollingDate(7) {
		t.Skip("no future date before next week")
	}
	dose, meters, spec := 40.0, 8000.0, `{"type":"E"}`
	row, err := st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: prior, Kind: "run", Name: "E", SpecJSON: &spec, TotalDistanceM: &meters, EstimatedDose: &dose, SaveToken: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	g := claimedGuard(t, st, uid, master, rollingGuardFor(revision, d))
	apply := func() error {
		_, e := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}, master, g)
		return e
	}
	for _, ids := range [][]string{nil, {"different"}} {
		g.FixedWorkoutIDs = ids
		if e := apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
			t.Fatalf("unexpected %v", e)
		}
	}
	g.FixedWorkoutIDs = []string{row.WorkoutID}
	if err := st.db.Model(&Workout{}).Where("workout_id=?", row.WorkoutID).Update("estimated_dose", 45).Error; err != nil {
		t.Fatal(err)
	}
	if e := apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("stale %v", e)
	}
	_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
	g.ExpectedInputs, err = st.RollingInputs(ctx, uid, sc)
	if err != nil {
		t.Fatal(err)
	}
	if e := apply(); e != nil {
		t.Fatal(e)
	}
	if got, e := st.GetCustomWorkout(ctx, uid, row.WorkoutID); e != nil || got == nil || got.Status != "active" || *got.EstimatedDose != 45 {
		t.Fatalf("prior changed %v", e)
	}
}

func TestRollingArchivedCustomStillPushed(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, rev := rollingGuardFixture(t, st)
	guard := claimedGuard(t, st, uid, master, rollingGuardFor(rev, timefmt.ShanghaiDayStr(time.Now())))
	_, scope, _ := job.DecodeRollingRequest(guard.InputJSON)
	row, e := st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: rollingDate(-1), Kind: "run", Name: "custom", SaveToken: uuid.NewString()})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = st.ArchiveCustomWorkout(ctx, uid, row.WorkoutID); e != nil {
		t.Fatal(e)
	}
	push := RecordPushedWorkoutInput{WorkoutID: row.WorkoutID, PushDate: rollingDate(8), Name: "moved", Kind: "run", SpecJSON: "{}", Provider: "coros", ProviderWorkoutID: "synthetic"}
	first, e := st.RecordPushedScheduledWorkout(ctx, uid, push)
	if e != nil {
		t.Fatal(e)
	}
	push.PriorID = &first
	push.PushDate = rollingDate(9)
	second, e := st.RecordPushedScheduledWorkout(ctx, uid, push)
	if e != nil {
		t.Fatal(e)
	}
	apply := func() error {
		_, e := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}, master, guard)
		return e
	}
	guard.ExpectedInputs, e = st.RollingInputs(ctx, uid, scope)
	if e != nil {
		t.Fatal(e)
	}
	if e = apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("unresolved push permitted: %v", e)
	}
	for _, bad := range []struct {
		user, workout string
		id            int64
	}{{uuid.NewString(), row.WorkoutID, second}, {uid, uuid.NewString(), second}, {uid, row.WorkoutID, first}} {
		if changed, err := st.ConfirmScheduledWorkoutRemoval(ctx, bad.user, bad.workout, bad.id); err != nil || changed {
			t.Fatal(err)
		}
	}
	if got, err := st.GetLatestScheduledWorkoutForWorkout(ctx, uid, row.WorkoutID); err != nil || got.Status != "pushed" {
		t.Fatal("wrong push removed")
	}
	if changed, err := st.ConfirmScheduledWorkoutRemoval(ctx, uid, row.WorkoutID, second); err != nil || !changed {
		t.Fatal(err)
	}
	if e = apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("stale snapshot permitted: %v", e)
	}
	guard.ExpectedInputs, e = st.RollingInputs(ctx, uid, scope)
	if e != nil {
		t.Fatal(e)
	}
	if e = apply(); e != nil {
		t.Fatal(e)
	}
}

func TestRollingCatchupProofWithLostResponse(t *testing.T) {
	for _, omit := range []bool{false, true} {
		st := openTestStore(t)
		ctx := context.Background()
		uid, master, rev := rollingGuardFixture(t, st)
		g := claimedGuard(t, st, uid, master, rollingGuardFor(rev, timefmt.ShanghaiDayStr(time.Now())))
		_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
		content := fmt.Sprintf(`{"master_plan_id":%q,"start_date":%q,"end_date":%q}`, master, rollingDate(-21), rollingDate(20))
		if e := st.db.Model(&MasterPlan{}).Where("plan_id=?", master).Update("content", content).Error; e != nil {
			t.Fatal(e)
		}
		seedBatchWeek(t, st, uid, master, rollingDate(-21), rollingDate(-21), "first")
		prior := seedBatchWeek(t, st, uid, master, rollingDate(-14), rollingDate(-14), "prior")
		sc.StartWeek = 4
		sc.EndWeek = 5
		sc.WeekStarts = []string{rollingDate(0), rollingDate(7)}
		sc.Targets = sc.WeekStarts
		sc.Omittable = sc.WeekStarts[:1]
		sc.EarliestDate = time.Now().In(timefmt.ShanghaiWeekStart(time.Now()).Location()).AddDate(0, 0, 1).Format(time.DateOnly)
		if !omit && sc.EarliestDate >= rollingDate(7) {
			continue
		}
		items := []WeeklyPlanBatchItem{{WeekStart: rollingDate(0), Content: batchWeeklyContent(rollingDate(0), rollingDate(6), "catch-up")}, rollingWeek(rollingDate(7))}
		if omit {
			items = items[1:]
			g.OmittedWeek = rollingDate(0)
		}
		if !sc.Valid() {
			t.Fatal("scope")
		}
		raw, _ := json.Marshal(map[string]any{"master_plan_id": master, "scope": sc})
		g.InputJSON = string(raw)
		if e := st.db.Model(&jobModel{}).Where("id=?", g.JobID).Update("input_json", g.InputJSON).Error; e != nil {
			t.Fatal(e)
		}
		var err error
		g.ExpectedInputs, err = st.RollingInputs(ctx, uid, sc)
		if err != nil {
			t.Fatal(err)
		}
		applied, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, g)
		if err != nil {
			t.Fatal(err)
		}
		if e := st.db.Model(&jobModel{}).Where("id=?", g.JobID).Updates(map[string]any{"status": "done", "result_json": `{"decision":"no_op"}`}).Error; e != nil {
			t.Fatal(e)
		}
		for _, removed := range []bool{false, true} {
			if removed {
				if e := st.db.Where("plan_id=?", prior.PlanID).Delete(&WeeklyPlan{}).Error; e != nil {
					t.Fatal(e)
				}
			}
			plans, e := st.ListActiveWeeklyPlans(ctx, uid)
			if e != nil {
				t.Fatal(e)
			}
			skipped, resumed, e := st.VerifiedRollingGaps(ctx, uid, plans)
			id := applied[0].PlanID
			if e != nil || resumed[id] == removed || skipped[id] != omit {
				t.Errorf("omit=%v removed=%v resumed=%v skipped=%v err=%v", omit, removed, resumed[id], skipped[id], e)
			}
		}
	}
}

func TestRollingTargetOnlyCatchUpAfterOmission(t *testing.T) {
	for _, week := range []int{8, 12} {
		st := openTestStore(t)
		ctx := context.Background()
		uid, master, rev := rollingGuardFixture(t, st)
		g := claimedGuard(t, st, uid, master, rollingGuardFor(rev, timefmt.ShanghaiDayStr(time.Now())))
		_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
		content := fmt.Sprintf(`{"master_plan_id":%q,"start_date":%q,"end_date":%q}`, master, rollingDate(-7*(week-1)), rollingDate(35))
		if err := st.db.Model(&MasterPlan{}).Where("plan_id=?", master).Update("content", content).Error; err != nil {
			t.Fatal(err)
		}
		prior := seedBatchWeek(t, st, uid, master, rollingDate(-14), rollingDate(-14), "prior")
		sc.Kind = "target_only"
		sc.StartWeek = week + 1
		sc.EndWeek = week + 1
		sc.WeekStarts = sc.WeekStarts[:1]
		sc.Targets = sc.WeekStarts
		raw, _ := json.Marshal(map[string]any{"master_plan_id": master, "scope": sc})
		g.InputJSON = string(raw)
		if !sc.Valid() {
			t.Fatal("invalid scope")
		}
		if err := st.db.Model(&jobModel{}).Where("id=?", g.JobID).Update("input_json", g.InputJSON).Error; err != nil {
			t.Fatal(err)
		}
		g.ExpectedInputs, _ = st.RollingInputs(ctx, uid, sc)
		g.OmittedWeek = rollingDate(0)
		results, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7))}, master, g)
		if err != nil || len(results) != 1 {
			t.Fatal(err)
		}
		if err = st.db.Model(&jobModel{}).Where("id=?", g.JobID).Updates(map[string]any{"status": "done", "result_json": `{"decision":"no_op"}`}).Error; err != nil {
			t.Fatal(err)
		}
		plans, err := st.ListActiveWeeklyPlans(ctx, uid)
		if err != nil || len(plans) != 2 {
			t.Fatalf("unexpected writes: %v", err)
		}
		for _, mode := range []string{"verified", "replaced", "removed"} {
			var live []WeeklyPlan
			for _, p := range plans {
				if p.PlanID == prior.PlanID {
					if mode == "removed" {
						continue
					}
					if mode == "replaced" {
						p.Revision++
					}
				}
				live = append(live, p)
			}
			omitted, resumed, e := st.VerifiedRollingGaps(ctx, uid, live)
			id := results[0].PlanID
			if e != nil || !omitted[id] || resumed[id] != (mode == "verified") {
				t.Errorf("week=%d %s omission=%v resumed=%v err=%v", week, mode, omitted[id], resumed[id], e)
			}
		}
	}
}

func TestRollingCustomPushNeedsOneExactMirror(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, rev := rollingGuardFixture(t, st)
	day := timefmt.ShanghaiDayStr(time.Now())
	d, _ := job.ParseRollingDay(day)
	date := d.AddDate(0, 0, 1).Format(time.DateOnly)
	if date >= rollingDate(7) {
		t.Skip("no future date before next week")
	}
	spec, meters := `{"date":"`+date+`"}`, 8000.0
	r, e := st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: date, Kind: "run", Name: "custom", SpecJSON: &spec, TotalDistanceM: &meters, SaveToken: uuid.NewString()})
	if e != nil {
		t.Fatal(e)
	}
	g := claimedGuard(t, st, uid, master, rollingGuardFor(rev, day))
	_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
	g.FixedWorkoutIDs = []string{r.WorkoutID}
	apply := func() error {
		_, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}, master, g)
		return err
	}
	push := RecordPushedWorkoutInput{WorkoutID: r.WorkoutID, PushDate: date, Name: "custom", Kind: "run", SpecJSON: spec, Provider: "coros", ProviderWorkoutID: "local"}
	id, e := st.RecordPushedScheduledWorkout(ctx, uid, push)
	if e != nil {
		t.Fatal(e)
	}
	if e = apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("stale %v", e)
	}
	if _, e = st.PublishRunningCalibration(ctx, &RunningCalibrationSnapshot{UserID: uid, AsOfDate: day, AlgorithmVersion: 3, ThresholdSpeedMps: fptr(4.25), ThresholdSpeedConfidence: "high"}, nil, nil); e != nil {
		t.Fatal(e)
	}
	g.ExpectedInputs, e = st.RollingInputs(ctx, uid, sc)
	if e != nil {
		t.Fatal(e)
	}
	if e = st.db.Model(&RunningCalibrationSnapshot{}).Where("user_id=?", uid).Update("threshold_speed_confidence", "none").Error; e != nil {
		t.Fatal(e)
	}
	if e = apply(); !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
		t.Fatalf("stale calibration accepted: %v", e)
	}
	if e = st.db.Model(&RunningCalibrationSnapshot{}).Where("user_id=?", uid).Update("threshold_speed_confidence", "high").Error; e != nil {
		t.Fatal(e)
	}
	for _, change := range []map[string]any{{"date": rollingDate(8)}, {"date": date, "spec_json": "{}"}, {"spec_json": spec, "provider_workout_id": ""}, {"provider_workout_id": "local"}} {
		if e = st.db.Model(&ScheduledWorkout{}).Where("id=?", id).Updates(change).Error; e != nil {
			t.Fatal(e)
		}
		g.ExpectedInputs, e = st.RollingInputs(ctx, uid, sc)
		if e != nil {
			t.Fatal(e)
		}
		e = apply()
		if change["provider_workout_id"] == "local" {
			if e != nil {
				t.Fatal(e)
			}
		} else if !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
			t.Fatalf("unsafe %v %v", change, e)
		}
	}
}

func TestRollingReservedShanghaiDay(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	d := timefmt.ShanghaiDayStr(time.Now())
	midnight, _ := time.ParseInLocation(time.DateOnly, d, timefmt.Shanghai)
	for _, offset := range []time.Duration{-time.Microsecond, 0, 6 * time.Hour, 24*time.Hour - time.Microsecond, 24 * time.Hour, 30 * time.Hour} {
		uid, master, rev := rollingGuardFixture(t, st)
		g := claimedGuard(t, st, uid, master, rollingGuardFor(rev, d))
		_, sc, _ := job.DecodeRollingRequest(g.InputJSON)
		spec, meters, dose := "{}", 8000.0, 36.0
		row, e := st.UpsertCustomWorkout(ctx, uid, UpsertCustomWorkoutInput{Date: d, Kind: "run", Name: "E", SpecJSON: &spec, TotalDistanceM: &meters, EstimatedDose: &dose, SaveToken: uuid.NewString()})
		if e != nil {
			t.Fatal(e)
		}
		g.FixedWorkoutIDs = []string{row.WorkoutID}
		if e = st.db.Create(&DailyTrainingLoad{UserID: uid, Date: d, AlgorithmVersion: 2, CoverageStatus: "rest_confirmed", ComputedAt: time.Now().UTC()}).Error; e != nil {
			t.Fatal(e)
		}
		if e = st.db.Create(&Activity{UserID: uid, LabelID: uuid.NewString(), Date: midnight.Add(offset).UTC(), SyncedAt: time.Now().UTC()}).Error; e != nil {
			t.Fatal(e)
		}
		g.ExpectedInputs, e = st.RollingInputs(ctx, uid, sc)
		if e != nil {
			t.Fatal(e)
		}
		_, e = st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek(rollingDate(7)), rollingWeek(rollingDate(14))}, master, g)
		if offset >= 0 && offset < 24*time.Hour {
			if !errors.Is(e, ErrWeeklyPlanBoundaryChanged) {
				t.Errorf("inside day %s: %v", offset, e)
			}
		} else if e != nil {
			t.Errorf("outside day %s: %v", offset, e)
		}
	}
}

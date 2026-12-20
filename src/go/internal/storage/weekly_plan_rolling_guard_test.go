package storage

import (
	"context"
	"errors"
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

func rollingWeek(weekStart string) WeeklyPlanBatchItem {
	return WeeklyPlanBatchItem{WeekStart: weekStart, Content: batchWeeklyContent(weekStart, weekStart, "滚动周")}
}

func TestApplyRollingWeeklyPlansInsertsOnlyMissingWeeks(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))

	applied, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek("2026-04-06"), rollingWeek("2026-04-13")}, master, guard)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(applied) != 2 || applied[0].Revision != 1 || applied[1].Revision != 1 || applied[0].Replaced || applied[1].Replaced {
		t.Fatalf("applied=%+v", applied)
	}
	plan, err := st.GetActiveWeeklyPlan(ctx, uid, "2026-04-13")
	if err != nil || plan == nil || plan.PlanID != applied[1].PlanID || plan.MasterPlanID == nil || *plan.MasterPlanID != master {
		t.Fatalf("stored week=%+v err=%v", plan, err)
	}
}

func TestApplyRollingWeeklyPlansRejectsExistingWeekEvenWithReplacement(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	uid, master, revision := rollingGuardFixture(t, st)
	existing := seedBatchWeek(t, st, uid, master, "2026-04-06", "2026-04-06", "已发布周")
	guard := rollingGuardFor(revision, timefmt.ShanghaiDayStr(time.Now()))
	items := []WeeklyPlanBatchItem{
		{WeekStart: "2026-04-06", Content: batchWeeklyContent("2026-04-06", "2026-04-07", "试图替换"), Replacement: &WeeklyPlanReplacement{PlanID: existing.PlanID, Revision: existing.Revision}},
		rollingWeek("2026-04-13"),
	}

	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, guard); !errors.Is(err, ErrWeeklyPlanExists) {
		t.Fatalf("err=%v want ErrWeeklyPlanExists", err)
	}
	after, err := st.GetActiveWeeklyPlan(ctx, uid, "2026-04-06")
	if err != nil || after == nil || after.PlanID != existing.PlanID || after.Revision != existing.Revision || after.Content != existing.Content {
		t.Fatalf("existing week changed: %+v err=%v", after, err)
	}
	leaked, err := st.GetActiveWeeklyPlan(ctx, uid, "2026-04-13")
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
			return RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: "2026-03-30"}}}
		}, ErrWeeklyPlanBoundaryChanged},
	}
	for index, testCase := range cases {
		uid, master, revision := rollingGuardFixture(t, st)
		if index == 2 {
			seedBatchWeek(t, st, uid, master, "2026-03-30", "2026-03-30", "并发写入的边界周")
		}
		if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek("2026-04-06")}, master, testCase.guard(revision)); !errors.Is(err, testCase.want) {
			t.Fatalf("%s: err=%v want %v", testCase.name, err, testCase.want)
		}
		if plan, err := st.GetActiveWeeklyPlan(ctx, uid, "2026-04-06"); err != nil || plan != nil {
			t.Fatalf("%s: week leaked: %+v err=%v", testCase.name, plan, err)
		}
	}
}

func TestApplyRollingWeeklyPlansVerifiesBoundaryIdentity(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	today := timefmt.ShanghaiDayStr(time.Now())
	uid, master, revision := rollingGuardFixture(t, st)
	boundary := seedBatchWeek(t, st, uid, master, "2026-03-30", "2026-03-30", "边界周")
	items := []WeeklyPlanBatchItem{rollingWeek("2026-04-06")}

	matching := RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: "2026-03-30", PlanID: boundary.PlanID, Revision: boundary.Revision}}}
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, matching); err != nil {
		t.Fatalf("matching boundary rejected: %v", err)
	}

	uid, master, revision = rollingGuardFixture(t, st)
	replaced := seedBatchWeek(t, st, uid, master, "2026-03-30", "2026-03-30", "第一版")
	stale := RollingPublishGuard{ExpectedMasterRevision: &revision, ExpectedDay: today, Boundary: []WeeklyPlanBoundaryExpectation{{WeekStart: "2026-03-30", PlanID: replaced.PlanID, Revision: replaced.Revision + 1}}}
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, items, master, stale); !errors.Is(err, ErrWeeklyPlanBoundaryChanged) {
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
	if _, err := st.ApplyRollingWeeklyPlans(ctx, uid, []WeeklyPlanBatchItem{rollingWeek("2026-04-06")}, master, guard); !errors.Is(err, ErrRollingInjuryStateActive) {
		t.Fatalf("err=%v want ErrRollingInjuryStateActive", err)
	}
	if plan, err := st.GetActiveWeeklyPlan(ctx, uid, "2026-04-06"); err != nil || plan != nil {
		t.Fatalf("week leaked behind injury state: %+v err=%v", plan, err)
	}
}

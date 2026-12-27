import assert from "node:assert/strict";
import test from "node:test";
import { MySqlDataProvider } from "../../src/data/mysqlDataProvider.js";

test("getVendorHrvBaseline reads the latest non-null daily vendor band", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      return [
        [
          {
            date: "20260819",
            baseline_balanced_low: 28,
            baseline_balanced_upper: 36,
            provider: "coros",
          },
        ],
      ];
    },
  } as never);

  assert.deepEqual(await provider.getVendorHrvBaseline("athlete-1", "2026-08-19"), { low: 28, high: 36, provider: "coros", date: "2026-08-19" });
  assert.deepEqual(calls[0]?.values, ["athlete-1", "2026-08-19"]);
  assert.match(calls[0]?.sql ?? "", /baseline_balanced_low IS NOT NULL/);
  assert.match(calls[0]?.sql ?? "", /JOIN dashboard/);
  assert.match(calls[0]?.sql ?? "", /REPLACE\(h.date, '-', ''\) <=/);
});

test("personal best loader preserves label ID and decimal precision contract", async () => {
  let sql = "";
  const provider = new MySqlDataProvider({
    async query(query: string) {
      sql = query;
      return [
        [
          {
            distance: "5K",
            pb_time_sec: "1170.34",
            achieved_at: "2026-05-27",
            activity_label_id: "activity-5k-pb",
          },
        ],
      ];
    },
  } as never);
  assert.deepEqual(await provider.getPersonalBests("athlete", "2026-08-14"), [
    {
      distance: "5K",
      timeSec: 1170.3,
      achievedAt: "2026-05-27",
      activityLabelId: "activity-5k-pb",
    },
  ]);
  assert.match(sql, /entry_json, '\$\.label_id'/);
});

test("plan sessions expose the custom row's save_token (coach reissue 复用，devops#697)", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      return [
        [
          {
            workout_id: "w-1",
            date: "2026-10-23",
            source: "custom",
            kind: "run",
            name: "4km×3组",
            summary: null,
            spec_json: null,
            save_token: "tok-1",
            pushed: 1,
          },
          {
            workout_id: "w-2",
            date: "2026-10-21",
            source: "weekly",
            kind: "run",
            name: "周三有氧",
            summary: null,
            spec_json: null,
            save_token: null,
            pushed: 0,
          },
        ],
      ];
    },
  } as never);

  const rows = await provider.getPlanSessions("athlete", "2026-10-15", "2026-11-05");
  assert.equal(rows[0]?.save_token, "tok-1");
  assert.equal(rows[1]?.save_token, null);
  assert.match(calls[0]?.sql ?? "", /w\.save_token/);
  assert.deepEqual(calls[0]?.values, ["athlete", "2026-10-15", "2026-11-05"]);
});

test("plan reads are scoped to user, active version, and week start", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      const content =
        calls.length === 1
          ? {
              id: 1,
              start_date: "2026-08-01",
              end_date: "2026-08-31",
            }
          : { id: 2 };
      return [[{ content: JSON.stringify(content) }]];
    },
  } as never);
  assert.deepEqual(await provider.getMasterPlan("athlete", "2026-08-14"), {
    id: 1,
    start_date: "2026-08-01",
    end_date: "2026-08-31",
  });
  assert.deepEqual(await provider.getWeeklyPlan("athlete", "2026-07-20_07-26"), { id: 2 });
  const [masterCall, weeklyCall] = calls;
  assert.ok(masterCall);
  assert.ok(weeklyCall);
  assert.match(masterCall.sql, /user_id = \?[\s\S]*content_version = 2[\s\S]*status IN \('active', 'archived'\)/);
  assert.deepEqual(masterCall.values, ["athlete"]);
  assert.deepEqual(weeklyCall.values, ["athlete", "2026-07-20"]);
});

test("running calibration omits zone confidence and speed details", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const connection = {
    async commit() {},
    async rollback() {},
    release() {},
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      if (sql.includes("running_calibration_policy")) return [[]];
      // #999: the override row is read before the snapshot chain; this user
      // has none, so the read must stay on the global selection.
      if (sql.includes("running_calibration_user_override")) return [[]];
      if (!sql.startsWith("SELECT")) return [[]];
      if (sql.includes("running_calibration_snapshot")) {
        return [
          [
            {
              id: 42,
              algorithm_version: 3,
              computed_at: "2026-08-08T12:00:00.000Z",
              source_json: JSON.stringify({
                schema_version: 1,
                state: "available",
                strategy: "v3",
                data_cutoff_day: "2026-08-08",
                fingerprint: "go-digest",
                notes: "must-not-leak",
                coordinates: [1, 2],
              }),
              as_of_date: "2026-08-08",
              threshold_hr: 168,
              threshold_speed_mps: 3.9,
              threshold_hr_confidence: "high",
              threshold_speed_confidence: "medium",
            },
          ],
        ];
      }
      if (sql.includes("pace_zone"))
        return [
          [
            {
              name: "threshold",
              min_pace_s_per_km: 270,
              max_pace_s_per_km: 250,
            },
          ],
        ];
      return [[{ name: "threshold", min_bpm: 160, max_bpm: 170 }]];
    },
  };
  const provider = new MySqlDataProvider({ getConnection: async () => connection, query: connection.query } as never);
  const calibration = await provider.getLatestRunningCalibration("athlete", "2026-08-14");
  assert.equal(calibration?.algorithmVersion, 3);
  assert.deepEqual(calibration?.source, { schema_version: 1, state: "available", strategy: "v3", data_cutoff_day: "2026-08-08", fingerprint: "go-digest" });
  assert.equal(calibration?.fingerprint, "go-digest");
  assert.deepEqual((await provider.getLatestRunningCalibration("athlete", "2026-08-14"))?.paceZones, [
    { name: "threshold", minPaceSPerKm: 270, maxPaceSPerKm: 250 },
  ]);
  for (const sql of calls.filter((call) => call.sql.includes("pace_zone") || call.sql.includes("hr_zone")).map((call) => call.sql)) {
    assert.doesNotMatch(sql, /confidence|min_speed_mps|max_speed_mps/);
  }
});

test("activity reads do not expose vendor-derived metrics to Coach", async () => {
  let sql = "";
  const provider = new MySqlDataProvider({
    async query(query: string) {
      if (query.includes("FROM laps")) {
        return [[], []];
      }
      sql = query;
      return [
        [
          {
            user_id: "athlete",
            label_id: "run-1",
            date: new Date("2026-08-01T00:00:00Z"),
            provider: "coros",
            training_load: 999,
            vo2max: 60,
            aerobic_effect: 4,
            anaerobic_effect: 3,
            train_kind: "threshold",
            stride_session_class: "tempo",
          },
        ],
      ];
    },
  } as never);
  const [activity] = await provider.getActivitiesByDateRange("athlete", "2026-08-01", "2026-08-01");
  assert.equal(activity?.strideSessionClass, "tempo");
  assert.equal(activity?.strideSessionSubtype, null);
  assert.equal(activity?.strideHasRitWork, undefined);
  assert.deepEqual(activity?.laps, []);
  assert.match(sql, /t.training_dose AS stride_dose/);
  assert.match(sql, /t.session_class AS stride_session_class/);
  for (const key of ["trainingLoad", "vo2max", "aerobicEffect", "anaerobicEffect", "trainKind"]) {
    assert.equal(Object.hasOwn(activity ?? {}, key), false);
  }
});

test("activity summaries and details preserve explicit mixed evidence", async () => {
  for (const value of [1, 0, null, "0"]) {
    const provider = new MySqlDataProvider({
      async query(sql: string) {
        if (sql.includes("FROM laps")) return [[], []];
        assert.match(sql, /t.session_subtype AS stride_session_subtype/);
        assert.match(sql, /t.has_rit_work AS stride_has_rit_work/);
        const row = {
          user_id: "athlete",
          label_id: "mixed",
          date: new Date("2026-08-01T00:00:00Z"),
          provider: "coros",
          stride_session_class: "quality",
          stride_session_subtype: "mixed",
          stride_has_rit_work: value,
        };
        return [[row]];
      },
    } as never);
    const [summary] = await provider.getActivitySummariesByDateRange("athlete", "2026-08-01", "2026-08-01");
    const detail = await provider.getActivityDetail("athlete", "mixed");
    for (const activity of [summary, detail]) {
      assert.equal(activity?.strideSessionSubtype, "mixed");
      assert.equal(activity?.strideHasRitWork, value == null ? undefined : value === 1);
    }
  }
});

test("activity reads carry the Shanghai calendar day of the UTC instant (#936)", async () => {
  const provider = new MySqlDataProvider({
    async query(query: string) {
      if (query.includes("FROM laps")) return [[], []];
      return [
        [
          {
            user_id: "athlete",
            label_id: "hm-morning",
            // 上海 2026-11-01 早 07:30 = UTC 10-31 深夜：#857 曾把这类课归错日期。
            date: new Date("2026-10-31T23:30:00Z"),
            provider: "coros",
          },
          {
            user_id: "athlete",
            label_id: "utc-noon",
            date: new Date("2026-11-01T12:00:00Z"),
            provider: "coros",
          },
        ],
      ];
    },
  } as never);
  const activities = await provider.getActivitiesByDateRange("athlete", "2026-10-31", "2026-11-01");
  const hm = activities.find((a) => a.labelId === "hm-morning");
  assert.equal(hm?.shanghaiDay, "2026-11-01");
  // date 保持 UTC instant 原样（换算只发生在 shanghaiDay 一处，防二次偏移）。
  assert.equal(hm?.date.toISOString(), "2026-10-31T23:30:00.000Z");
  assert.equal(activities.find((a) => a.labelId === "utc-noon")?.shanghaiDay, "2026-11-01");
});

test("activity reads attach laps grouped by label_id", async () => {
  const calls: Array<{ sql: string }> = [];
  const provider = new MySqlDataProvider({
    async query(query: string) {
      calls.push({ sql: query });
      if (query.includes("FROM laps")) {
        return [
          [
            {
              label_id: "run-1",
              lap_index: 1,
              lap_type: "autoKm",
              distance_m: 1000,
              duration_s: 300,
              avg_pace: 300,
              avg_hr: 160,
            },
            {
              label_id: "run-1",
              lap_index: 2,
              lap_type: "autoKm",
              distance_m: 1000,
              duration_s: 320,
              avg_pace: 320,
              avg_hr: 162,
            },
          ],
          [],
        ];
      }
      return [[{ user_id: "athlete", label_id: "run-1", date: new Date("2026-08-01T00:00:00Z"), provider: "coros" }], []];
    },
  } as never);
  const [activity] = await provider.getActivitiesByDateRange("athlete", "2026-08-01", "2026-08-01");
  assert.equal(activity?.laps?.length, 2);
  assert.equal(activity?.laps?.[1]?.lapIndex, 2);
  assert.match(calls[1]?.sql ?? "", /FROM laps[\s\S]*label_id IN \(\?\)/);
});

test("date-range reads reject a reversed start>end interval before querying", async () => {
  let queried = false;
  const provider = new MySqlDataProvider({
    async query() {
      queried = true;
      return [[], []];
    },
  } as never);
  await assert.rejects(
    provider.getDailyRecoveryByDateRange("athlete", "2026-08-10", "2026-08-01"),
    /startDay \(2026-08-10\) must not be after endDay \(2026-08-01\)/,
  );
  assert.equal(queried, false, "should reject without hitting the database");
});

/** Detail-row fake whose `type2` / `autoKm` families are supplied per test. */
function detailProvider(detail: Record<string, unknown>, families: Record<string, unknown[]>, goAPI?: { baseUrl: string; internalToken: string }) {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  return {
    calls,
    provider: new MySqlDataProvider(
      {
        async query(query: string, values: unknown[]) {
          calls.push({ sql: query, values });
          if (query.includes("FROM laps")) {
            const lapType = values[2] as string;
            return [families[lapType] ?? [], []];
          }
          return [[{ user_id: "athlete", label_id: "run-1", date: new Date("2026-08-01T00:00:00Z"), provider: "coros", ...detail }], []];
        },
      } as never,
      { ...(goAPI && { goAPI }) },
    ),
  };
}

const km = (lapIndex: number) => ({ label_id: "run-1", lap_index: lapIndex, lap_type: "type2", distance_m: 1000, duration_s: 300, avg_pace: 300, avg_hr: 160 });

test("activity detail reads a single activity with its laps, scoped by user and label", async () => {
  const { calls, provider } = detailProvider({}, { type2: [km(1), km(2)] });

  const activity = await provider.getActivityDetail("athlete", "run-1");
  assert.equal(activity?.labelId, "run-1");
  assert.equal(activity?.laps?.length, 2);
  assert.equal(activity?.laps?.[1]?.lapIndex, 2);
  assert.match(calls[0]?.sql ?? "", /WHERE a\.user_id = \? AND a\.label_id = \?/);
  assert.deepEqual(calls[0]?.values, ["athlete", "run-1"]);
  assert.deepEqual(calls[1]?.values, ["athlete", "run-1", "type2"]);
});

test("activity detail keeps interval laps and reads kilometer data from the Go API", async (t) => {
  const intervals = [km(1), km(2)].map((lap) => ({ ...lap, distance_m: 6000 }));
  const splits = Array.from({ length: 12 }, (_, i) => ({ ...km(i + 1), lap_type: "timeseriesKm" }));
  const fallback = t.mock.method(globalThis, "fetch", async (url: string, init?: RequestInit) => {
    assert.equal(url, "https://go.test/api/athlete/activities/interval%20run");
    assert.equal(new Headers(init?.headers).get("x-internal-token"), "test-token");
    return Response.json({ kilometer_splits: splits });
  });
  const { provider } = detailProvider(
    { distance_m: 12000 },
    { type2: intervals },
    {
      baseUrl: "https://go.test",
      internalToken: "test-token",
    },
  );

  const activity = await provider.getActivityDetail("athlete", "interval run");
  assert.equal(fallback.mock.callCount(), 1);
  assert.deepEqual(
    activity?.laps.map((lap) => lap.distanceM),
    [6000, 6000],
  );
  assert.equal(activity?.kilometerSplits?.length, 12);
  assert.equal(activity?.kilometerSplits?.[0]?.lapType, "timeseriesKm");

  const summary = await provider.getActivityDetail("athlete", "interval run", { includeKilometerSplits: false });
  assert.equal(fallback.mock.callCount(), 1);
  assert.deepEqual(summary?.kilometerSplits, []);
});

test("activity detail prefers type2 and falls back to autoKm only when it is a real split table", async () => {
  // type2 is a single lap (COROS with auto-lap off) → not a split table.
  const single = detailProvider({}, { type2: [km(1)], autoKm: [km(1), km(2)] });
  const fromAutoKm = await single.provider.getActivityDetail("athlete", "run-1");
  assert.equal(fromAutoKm?.laps?.length, 2);
  assert.deepEqual(
    single.calls.slice(1).map((call) => call.values[2]),
    ["type2", "autoKm"],
  );

  // Garmin writes no type2 at all, and no autoKm either → no segments.
  const none = detailProvider({}, {});
  assert.deepEqual((await none.provider.getActivityDetail("athlete", "run-1"))?.laps, []);

  // A strength session keeps its type2 exercise groups even with no distance.
  const strength = detailProvider({ is_strength: 1 }, { type2: [{ label_id: "run-1", lap_index: 1, lap_type: "type2", distance_m: 0 }] });
  const groups = await strength.provider.getActivityDetail("athlete", "run-1");
  assert.equal(groups?.laps?.length, 1);
  assert.deepEqual(
    strength.calls.slice(1).map((call) => call.values[2]),
    ["type2"],
    "a strength session must not fall through to autoKm",
  );
});

test("activity detail returns null for an unknown label within the user's scope", async () => {
  const provider = new MySqlDataProvider({
    async query() {
      return [[], []];
    },
  } as never);
  assert.equal(await provider.getActivityDetail("athlete", "missing"), null);
});

test("activity summaries never touch the laps table", async () => {
  const calls: string[] = [];
  const provider = new MySqlDataProvider({
    async query(query: string) {
      calls.push(query);
      return [[{ user_id: "athlete", label_id: "run-1", date: new Date("2026-08-01T00:00:00Z"), provider: "coros" }], []];
    },
  } as never);

  const [activity] = await provider.getActivitySummariesByDateRange("athlete", "2026-08-01", "2026-08-01");
  assert.equal(activity?.labelId, "run-1");
  assert.deepEqual(activity?.laps, []);
  assert.equal(calls.length, 1, "summaries should make exactly one query");
  assert.match(calls[0] ?? "", / FROM activities /);
  assert.doesNotMatch(calls[0] ?? "", / FROM laps /);
});

test("activity reads can exclude watch strength before fetching evidence", async () => {
  const calls: Array<{ query: string; args: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(query: string, args: unknown[]) {
      calls.push({ query, args });
      return [[], []];
    },
  } as never);
  const options = { excludeStrength: true };
  await provider.getActivitySummariesByDateRange("athlete", "2026-08-01", "2026-08-01", options);
  assert.equal(await provider.getActivityDetail("athlete", "watch-strength", options), null);
  assert.equal(calls.length, 2);
  assert.deepEqual(
    calls.map(({ args }) => args),
    [
      ["athlete", "2026-08-01", "2026-08-01"],
      ["athlete", "watch-strength"],
    ],
  );
  for (const { query } of calls) {
    assert.match(query, /WHERE a\.user_id = \?[^\n]*\n\s*AND NOT COALESCE\(\(a\.sport_type IN \(402, 800\)/);
  }
});

test("a replaced season plan resolves to the active row, not the archived overlap", async () => {
  const plan = (planId: string, status: string) => ({
    plan_id: planId,
    revision: 1,
    status,
    content: JSON.stringify({ start_date: "2026-04-27", end_date: "2026-11-15", phases: [], weeks: [], milestones: [] }),
  });
  const provider = new MySqlDataProvider({
    async query() {
      // created_at DESC: the replacement (active) is the newest row.
      return [[plan("plan-new", "active"), plan("plan-old", "archived")]];
    },
  } as never);

  assert.equal((await provider.getMasterPlanMetadataForDate("athlete-1", "2026-09-14"))?.planId, "plan-new");
});

test("two live season plans covering the same day stay undecidable", async () => {
  const provider = new MySqlDataProvider({
    async query() {
      const content = JSON.stringify({ start_date: "2026-04-27", end_date: "2026-11-15", phases: [], weeks: [], milestones: [] });
      return [
        [
          { plan_id: "plan-a", revision: 1, status: "active", content },
          { plan_id: "plan-b", revision: 1, status: "active", content },
        ],
      ];
    },
  } as never);

  await assert.rejects(() => provider.getMasterPlanMetadataForDate("athlete-1", "2026-09-14"), /multiple master plans cover 2026-09-14/);
});

test("getRaceHistory 走显式比赛信号并集：JOIN races ∪ session_class='race'，距离只做 4.5km 噪音地板、无距离判据兜底（devops#790）", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      return [[]];
    },
  } as never);

  await provider.getRaceHistory("athlete-1", { asOfDate: "2026-10-26" });
  await provider.getRaceHistory("athlete-1", { asOfDate: "2026-10-26", minDistanceKm: 10 });
  assert.match(calls[0]?.sql ?? "", /LEFT JOIN races r ON r\.user_id = a\.user_id AND r\.label_id = a\.label_id/);
  assert.match(calls[0]?.sql ?? "", /LEFT JOIN activity_training_load t ON t\.user_id = a\.user_id AND t\.label_id = a\.label_id/);
  assert.match(calls[0]?.sql ?? "", /\(r\.label_id IS NOT NULL OR t\.session_class = 'race'\)/);
  // 两信号皆空 = 真没比赛，不许悄悄退回距离判据（如 OR a.distance_m >= 20000）
  assert.doesNotMatch(calls[0]?.sql ?? "", /OR a\.distance_m/);
  assert.deepEqual(calls[0]?.values, ["athlete-1", 4500, "2026-10-26", 15]);
  assert.deepEqual(calls[1]?.values, ["athlete-1", 10000, "2026-10-26", 15]);
});

test("getRaceHistory source 映射：races 命中 / session_class 命中 / 双命中同一 label 一行三态", async () => {
  const row = (fromRaces: number | null, fromClass: number | null) => ({
    sh_day: new Date("2026-10-24T00:00:00Z"),
    label_id: "act-1",
    name: "上海马拉松",
    sport: "run",
    distance_m: 42195,
    duration_s: 10800,
    avg_pace_s_km: 256,
    avg_hr: 160,
    max_hr: 178,
    feel: 7,
    from_races: fromRaces,
    from_class: fromClass,
  });
  for (const [fromRaces, fromClass, expected] of [
    // from_class 未命中时 LEFT JOIN 投影是 NULL（NULL = 'race' → NULL），0/1 是命中侧的形态
    [1, 0, { races: true, sessionClass: false }],
    [1, null, { races: true, sessionClass: false }],
    [0, 1, { races: false, sessionClass: true }],
    [1, 1, { races: true, sessionClass: true }],
  ] as const) {
    const provider = new MySqlDataProvider({
      async query() {
        return [[row(fromRaces, fromClass)]];
      },
    } as never);
    const [effort] = await provider.getRaceHistory("athlete-1", { asOfDate: "2026-10-26" });
    assert.deepEqual(effort?.source, expected, `from_races=${fromRaces} from_class=${fromClass}`);
  }
});

test("searchRaceCalendar 缺省窗=asof 起 90 天、published=1、日期升序 LIMIT（devops#812）", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      return [[], []];
    },
  } as never);

  const rows = await provider.searchRaceCalendar({ asofDate: "2026-10-27" });
  assert.deepEqual(rows, []);
  const search = calls[0];
  assert.ok(search);
  assert.match(search.sql, /published = 1/);
  assert.match(search.sql, /race_date BETWEEN \? AND \?/);
  assert.match(search.sql, /ORDER BY race_date ASC, id ASC/);
  assert.match(search.sql, /LIMIT \?/);
  assert.deepEqual(search.values, ["2026-10-27", "2027-01-25", 10]);
  assert.equal(calls.length, 1, "no item query when the event list is empty");
});

test("searchRaceCalendar 显式过滤透传：keyword 双列 LIKE、city 等值、itemType 子查询、dateFrom 锚定 dateTo", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      if (sql.startsWith("SELECT race_event_id, type")) {
        return [
          [
            { race_event_id: 30, type: "Marathon", distance_km: 42.195 },
            { race_event_id: 30, type: "HalfMarathon", distance_km: 21.0975 },
            { race_event_id: 31, type: "Marathon", distance_km: null },
          ],
          [],
        ];
      }
      return [
        [
          { id: 30, name: "Hangzhou Marathon", name_cn: "杭州马拉松", race_date: "2026-11-01", province: "浙江省", city: "杭州市" },
          { id: 31, name: "X Marathon", name_cn: null, race_date: "2026-11-08", province: null, city: null },
        ],
        [],
      ];
    },
  } as never);

  const rows = await provider.searchRaceCalendar({
    asofDate: "2026-10-27",
    keyword: "马%",
    city: "杭州市",
    dateFrom: "2026-11-01",
    itemType: "Marathon",
    limit: 2,
  });
  const [eventSql, itemSql] = calls;
  assert.ok(eventSql);
  assert.ok(itemSql);
  // keyword 里的 % 被转义为字面量，再包 %…%；dateTo 缺省=显式 dateFrom+90 天。
  assert.deepEqual(eventSql.values, ["2026-11-01", "2027-01-30", "%马\\%%", "%马\\%%", "杭州市", "Marathon", 2]);
  assert.match(eventSql.sql, /name LIKE \? ESCAPE '\\\\' OR name_cn LIKE \? ESCAPE '\\\\'/);
  assert.match(eventSql.sql, /id IN \(SELECT race_event_id FROM race_calendar_item WHERE type = \?\)/);
  assert.match(itemSql.sql, /WHERE race_event_id IN \(\?, \?\)/);
  assert.deepEqual(itemSql.values, [30, 31]);
  assert.deepEqual(rows, [
    {
      race_event_id: 30,
      name: "Hangzhou Marathon",
      name_cn: "杭州马拉松",
      race_date: "2026-11-01",
      province: "浙江省",
      city: "杭州市",
      items: [
        { item_type: "Marathon", distance_km: 42.195 },
        { item_type: "HalfMarathon", distance_km: 21.0975 },
      ],
    },
    {
      race_event_id: 31,
      name: "X Marathon",
      name_cn: null,
      race_date: "2026-11-08",
      province: null,
      city: null,
      items: [{ item_type: "Marathon", distance_km: null }],
    },
  ]);
});

test("searchRaceCalendar 转义下划线与反斜杠，clamp limit 到 1..20", async () => {
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      return [[], []];
    },
  } as never);

  await provider.searchRaceCalendar({ asofDate: "2026-10-27", keyword: "a_b\\c", limit: 99 });
  await provider.searchRaceCalendar({ asofDate: "2026-10-27", limit: 0 });
  assert.deepEqual(calls[0]?.values, ["2026-10-27", "2027-01-25", "%a\\_b\\\\c%", "%a\\_b\\\\c%", 20]);
  assert.deepEqual(calls[1]?.values, ["2026-10-27", "2027-01-25", 1]);
});

test("searchRaceCalendar 拒绝倒置窗与畸形日期（不查库）", async () => {
  let queried = false;
  const provider = new MySqlDataProvider({
    async query() {
      queried = true;
      return [[], []];
    },
  } as never);

  await assert.rejects(
    provider.searchRaceCalendar({ asofDate: "2026-10-27", dateFrom: "2026-12-01", dateTo: "2026-11-01" }),
    /dateFrom \(2026-12-01\) must not be after dateTo \(2026-11-01\)/,
  );
  await assert.rejects(provider.searchRaceCalendar({ asofDate: "2026/11/01" }), /invalid day/);
  await assert.rejects(provider.searchRaceCalendar({ asofDate: "20261027" }), /invalid day/);
  assert.equal(queried, false, "validation failures must reject without hitting the database");
});

test("legacy sparse source summaries match Go zero values without inventing evidence", async () => {
  let source: Record<string, unknown> = {
    schema_version: 1,
    state: "available",
    strategy: "candidate",
    data_cutoff_day: "2026-08-08",
    speed: { method: "constraints_only", notes: "private" },
    hr: null,
  };
  const connection = {
    async commit() {},
    async rollback() {},
    release() {},
    async query(sql: string) {
      if (sql.includes("running_calibration_policy") || !sql.startsWith("SELECT")) return [[]];
      if (!sql.includes("running_calibration_snapshot")) return [[]];
      return [
        [
          {
            id: 41,
            algorithm_version: 3,
            as_of_date: "2026-08-08",
            computed_at: "2026-08-08T12:00:00Z",
            threshold_hr_confidence: "none",
            threshold_speed_confidence: "none",
            source_json: JSON.stringify(source),
          },
        ],
      ];
    },
  };
  const provider = new MySqlDataProvider({ getConnection: async () => connection } as never);
  const actual = await provider.getLatestRunningCalibration("athlete", "2026-08-14");
  assert.deepEqual(actual?.source, {
    schema_version: 1,
    state: "available",
    strategy: "candidate",
    data_cutoff_day: "2026-08-08",
    speed: {
      method: "constraints_only",
      target_type: "",
      measurement_quality: "",
      effort_support: "",
      support: "",
      range_meaning: "",
      independent_activities: 0,
      independent_days: 0,
      reasons: null,
      limitations: null,
      evidence_count: 0,
    },
  });
  source = {
    schema_version: 1,
    state: "available",
    strategy: "candidate",
    data_cutoff_day: "2026-08-08",
    implementation: "😀".repeat(300),
    speed: {
      method: "constraints_only",
      reasons: Array.from({ length: 20 }, () => "长".repeat(300)),
      limitations: Array(20).fill("limit"),
      evidence_count: 20,
      evidence: Array.from({ length: 20 }, () => ({
        activity_id: "😀".repeat(300),
        root_activity_id: "root",
        activity_day: "2026-08-08",
        source_version: "fixture",
        measurement_quality: "q",
        effort_support: "unknown",
        notes: "private",
      })),
    },
  };
  const bounded = await provider.getLatestRunningCalibration("athlete", "2026-08-14");
  assert.equal(Array.from(bounded?.source?.implementation ?? "").length, 256);
  assert.equal(bounded?.source?.speed?.evidence?.length, 16);
  assert.equal(bounded?.source?.speed?.evidence_count, 20);
  assert.equal(Array.from(bounded?.source?.speed?.evidence?.[0]?.activity_id ?? "").length, 256);
  assert.equal(Object.hasOwn(bounded?.source?.speed?.evidence?.[0] ?? {}, "notes"), false);
  assert.equal(bounded?.source?.speed?.reasons?.length, 16);
  assert.equal(bounded?.source?.speed?.limitations?.length, 16);
  assert.equal(bounded?.source?.speed?.reasons?.[0]?.length, 256);
});

test("strength review adapter scopes manual records and decodes Go's saved sets", async () => {
  const userId = "test-athlete";
  const startedAt = new Date("2026-11-30T15:59:59Z");
  const endedAt = new Date("2026-11-30T16:25:00Z");
  const actions = [{ name: "单腿蹲", sets: [{ load: "蓝色弹力带", load_unit: "kg", quantity: 8, quantity_unit: "reps" }] }];
  const calls: Array<{ sql: string; values: unknown[] }> = [];
  const provider = new MySqlDataProvider({
    async query(sql: string, values: unknown[]) {
      calls.push({ sql, values });
      if (sql.includes("AND id = ?") && values[0] !== userId) return [[]];
      return [[{ id: "manual-1", name: "月末力量", started_at: startedAt, ended_at: endedAt, note: "手录备注", actions }]];
    },
  } as never);
  assert.deepEqual(await provider.getManualStrengthSummaries(userId, "2026-11-30", "2026-11-30"), [{ id: "manual-1", name: "月末力量", startedAt }]);
  assert.deepEqual(await provider.getManualStrengthDetail(userId, "manual-1"), {
    id: "manual-1",
    name: "月末力量",
    startedAt,
    endedAt,
    note: "手录备注",
    actions,
  });
  assert.equal(await provider.getManualStrengthDetail("other-athlete", "manual-1"), null);
  const expectedBounds = [userId, new Date("2026-11-29T16:00:00.000Z"), new Date("2026-11-30T16:00:00.000Z")];
  assert.deepEqual(
    calls.map((call) => call.values),
    [expectedBounds, [userId, "manual-1"], ["other-athlete", "manual-1"]],
  );
  assert.match(calls[0]?.sql ?? "", /WHERE user_id = \? AND started_at >= \? AND started_at < \?/);
  assert.match(calls[1]?.sql ?? "", /WHERE user_id = \? AND id = \?/);
});

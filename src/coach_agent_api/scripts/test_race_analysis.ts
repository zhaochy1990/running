import assert from "node:assert/strict";
import test from "node:test";
import { ToolMessage } from "@langchain/core/messages";
import { createCoachAgent, loadConfig, type PersonalBest, type RaceEffort } from "@stride/coach-agent";
import { MySqlDataProvider } from "@stride/coach-agent-worker";
import { exportSPKI, generateKeyPair, SignJWT } from "jose";
import mysql, { type Pool } from "mysql2/promise";
import { createApp } from "../src/app.js";
import { createJwtVerifier } from "../src/auth.js";
import { coachAgentConfigFiles } from "../src/configPaths.js";

const athlete = "8adc4c5d-0a8c-4417-8f3c-7e5c4157c609";
const trainingOnlyAthlete = "0ee74014-51b6-499f-bef4-0a3564010153";
const issuer = "race-analysis-e2e";

function isolatedDatabase(): string {
  const raw = process.env.STRIDE_RACE_ANALYSIS_MYSQL_URL;
  assert.ok(raw, "Set STRIDE_RACE_ANALYSIS_MYSQL_URL to a local MySQL test database");
  const url = new URL(raw);
  assert.equal(url.protocol, "mysql:");
  assert.ok(["127.0.0.1", "localhost"].includes(url.hostname));
  assert.match(url.pathname, /^\/[A-Za-z0-9_]+_test$/);
  assert.equal(url.search, "");
  return raw;
}

async function seed(pool: Pool) {
  await pool.query(`CREATE TEMPORARY TABLE activities (
    user_id CHAR(36), label_id VARCHAR(64), name VARCHAR(96), sport VARCHAR(32), date DATETIME,
    distance_m INT, duration_s INT, avg_pace_s_km INT, avg_hr INT, max_hr INT, feel INT,
    sport_name VARCHAR(32), sport_type INT, best_km_pace INT, max_pace INT, avg_cadence INT, max_cadence INT,
    avg_power INT, max_power INT, avg_step_len_cm DOUBLE, ascent_m DOUBLE, descent_m DOUBLE, temperature DOUBLE,
    humidity DOUBLE, feels_like DOUBLE, wind_speed DOUBLE, sport_note TEXT, feel_note TEXT, vertical_oscillation_mm DOUBLE,
    ground_contact_time_ms DOUBLE, vertical_ratio_pct DOUBLE, pauses JSON, provider VARCHAR(32) DEFAULT 'coros'
  )`);
  await pool.query("CREATE TEMPORARY TABLE races (user_id CHAR(36), label_id VARCHAR(64))");
  await pool.query("CREATE TEMPORARY TABLE activity_training_load (user_id CHAR(36), label_id VARCHAR(64), session_class VARCHAR(32), session_subtype VARCHAR(8), has_rit_work BOOLEAN, training_dose DOUBLE)");
  await pool.query(`CREATE TEMPORARY TABLE laps (
    user_id CHAR(36), label_id VARCHAR(64), lap_index INT, lap_type VARCHAR(32), distance_m INT, duration_s INT,
    avg_pace INT, adjusted_pace INT, avg_hr INT, max_hr INT, avg_cadence INT, avg_power INT, ascent_m DOUBLE,
    descent_m DOUBLE, exercise_type INT, exercise_name_key VARCHAR(64), mode INT
  )`);
  await pool.query("CREATE TEMPORARY TABLE personal_bests (user_id CHAR(36), distance VARCHAR(8), pb_time_sec INT, achieved_at DATE, entry_json JSON)");
  await pool.query("INSERT INTO activities (user_id, label_id, name, sport, date, distance_m, duration_s, avg_pace_s_km, avg_hr, max_hr, feel) VALUES ?", [
    [
      [athlete, "same-race-pb", "秋季半马", "run_outdoor", "2026-10-03 22:30:00", 21098, 5681, 269, 169, 182, 8],
      [athlete, "class-race", "春季半马", "run_outdoor", "2026-04-11 23:00:00", 21150, 5850, 277, 167, 178, 7],
      [athlete, "distance-only", "例行周末长跑", "run_outdoor", "2026-10-03 01:00:00", 21100, 5220, 247, 145, 154, 4],
      [athlete, "future-race", "未来半马", "run_outdoor", "2099-10-04 00:00:00", 21100, 5100, 242, 165, 175, 7],
      [trainingOnlyAthlete, "only-training", "无比赛信号长跑", "run_outdoor", "2026-10-03 01:00:00", 21100, 5400, 256, 150, 160, 5],
    ],
  ]);
  await pool.query("INSERT INTO races VALUES ?", [[[athlete, "same-race-pb"], [athlete, "future-race"]]]);
  await pool.query("INSERT INTO activity_training_load (user_id, label_id, session_class) VALUES ?", [
    [[athlete, "class-race", "race"], [athlete, "distance-only", "easy"]],
  ]);
  await pool.query("INSERT INTO personal_bests VALUES (?, 'HM', 5681, '2026-10-04', JSON_OBJECT('label_id', 'same-race-pb'))", [athlete]);
}

class RaceAnalysisFixture extends MySqlDataProvider {
  override async getSyncCoverage() {
    return null;
  }

  override async getLatestRunningCalibration() {
    return null;
  }

  override async getMasterPlan() {
    return null;
  }
}

test("Coach chat uses recognized races and grounded comparisons, including an athlete with training only", { timeout: 180_000 }, async (t) => {
  const pool = mysql.createPool({ uri: isolatedDatabase(), timezone: "Z", dateStrings: true, connectionLimit: 1 });
  t.after(() => pool.end());
  await seed(pool);
  const config = loadConfig({ configFiles: coachAgentConfigFiles(import.meta.url) });
  const graph = await createCoachAgent(new RaceAnalysisFixture(pool), {
    ...config,
    observability: { langsmith_enabled: false, langsmith_project: "", langsmith_endpoint: "", langsmith_api_key_env: "" },
  });
  const { publicKey, privateKey } = await generateKeyPair("RS256");
  let state: Awaited<ReturnType<typeof graph.invoke>> | undefined;
  const app = createApp({
    jwtVerifier: createJwtVerifier({ issuer, publicKeyPem: await exportSPKI(publicKey) }),
    coachInvoker: {
      async invoke(input, config) {
        state = await graph.invoke(input as Parameters<typeof graph.invoke>[0], config);
        return state;
      },
      async streamEvents() {
        assert.fail("Expected the JSON chat response");
      },
    },
  });

  async function review(userId: string, message: string) {
    const token = await new SignJWT({}).setProtectedHeader({ alg: "RS256" }).setIssuer(issuer).setSubject(userId).setExpirationTime("5m").sign(privateKey);
    const response = await app.request("/api/users/me/coach/chat", {
      method: "POST",
      headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
      body: JSON.stringify({ message, session_id: "race-analysis", client_turn_id: "review" }),
    });
    const serialized = await response.text();
    assert.equal(response.status, 200, serialized);
    const body = JSON.parse(serialized) as { status: string; message: string; card?: unknown };
    assert.equal(body.status, "completed");
    assert.equal(body.card, undefined);
    assert.equal(state?.intent?.intent, "training_question");
    const tools = state.messages.filter((message): message is ToolMessage => message instanceof ToolMessage);
    assert.ok(tools.some((tool) => tool.name === "read_file" && JSON.stringify(tool.content).includes("source.sessionClass")), "analyze-race skill was not read");
    return { answer: body.message, tools };
  }

  function readTool<T>(tools: ToolMessage[], name: string): T {
    const tool = tools.find(({ name: toolName }) => toolName === name);
    assert.ok(tool, `Expected ${name} to run`);
    assert.equal(typeof tool.content, "string");
    return JSON.parse(tool.content as string) as T;
  }

  const { answer, tools } = await review(athlete, "请复盘我 2026 年 10 月 4 日的秋季半马。目标是 1 小时 35 分。请核实完赛时间、相对目标的秒数、现在的同距离 PB 来自哪场，以及和上一次同距离比赛相差多少。聚焦成绩即可。");
  const races = readTool<RaceEffort[]>(tools, "get_race_history");
  assert.deepEqual(races.map(({ labelId, date, source }) => [labelId, date, source]), [
    ["same-race-pb", "2026-10-04", { races: true, sessionClass: false }],
    ["class-race", "2026-04-12", { races: false, sessionClass: true }],
  ]);
  assert.equal(races[0]?.durationS, 5681);
  assert.equal(readTool<PersonalBest[]>(tools, "get_personal_bests")[0]?.activityLabelId, "same-race-pb");
  assert.match(answer, /1\s*[:：]\s*34\s*[:：]\s*41|1\s*(?:小时|时)\s*34\s*分\s*41\s*秒/);
  assert.match(answer, /19\s*秒/);
  assert.match(answer, /169\s*秒|2\s*分\s*49\s*秒/);
  assert.match(answer, /PB|个人最佳|个人最好/);
  assert.doesNotMatch(answer, /刷新\s*0\s*秒|例行周末长跑|未来半马/);

  const empty = await review(trainingOnlyAthlete, "请复盘我的历史半马比赛成绩。若比赛记录为空，请说明。");
  assert.deepEqual(readTool<RaceEffort[]>(empty.tools, "get_race_history"), []);
  assert.match(empty.answer, /(?:没有|未找到|查不到|未查到|暂无|尚无|空)[\s\S]{0,40}(?:半马|比赛|参赛|记录)|(?:半马|比赛|参赛)[\s\S]{0,30}(?:为空|没有记录|暂无)/);
  assert.doesNotMatch(empty.answer, /秋季半马|春季半马|(?:半马\s*PB|半马个人最佳|比赛成绩)\s*[:：是为]?\s*1[:：]30[:：]00/);
  if (/1[:：]30[:：]00/.test(empty.answer)) assert.match(empty.answer, /训练(?:跑|记录|活动)|无比赛信号|未识别为比赛/);
});

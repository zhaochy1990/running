import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { HumanMessage } from "@langchain/core/messages";
import { createCoachAgent } from "../dist/agents/coachAgent.js";
import { loadConfig } from "../dist/config/config.js";
import { buildRelease, publishRelease, rollbackRelease } from "./publish-skill-pilot.mjs";

const configDir = fileURLToPath(new URL("../../../config/", import.meta.url));
const catalog = await buildRelease(join(configDir, "coach-skill-pilot"));
const directory = await mkdtemp(join(tmpdir(), "stride-coach-skills-"));
const catalogPath = join(directory, "active.json");
const userId = "skill-pilot-synthetic";
const day = "2026-12-08";
const asof = "2026-12-09";
const activity = {
  labelId: "demo-run",
  shanghaiDay: day,
  date: `${day}T00:00:00Z`,
  sport: "running",
  name: "合成间歇跑",
  distanceM: 8000,
  durationS: 2400,
  avgHr: 148,
  laps: [],
};
const inRange = (date, from, to) => date >= from && date <= to;
const days = Array.from({ length: 28 }, (_, index) => new Date(Date.parse(`${asof}T00:00:00Z`) - (27 - index) * 86400000).toISOString().slice(0, 10));
const provider = {
  async getSyncCoverage() {
    return null;
  },
  async getActivitySummariesByDateRange(_, from, to) {
    return inRange(day, from, to) ? [activity] : [];
  },
  async getActivityDetail(_, id) {
    return id === activity.labelId
      ? { ...activity, laps: [241, 248, 256].map((durationS, i) => ({ lapIndex: i + 1, lapType: "work", distanceM: 1000, durationS, avgPace: durationS })) }
      : null;
  },
  async getVendorHrvBaseline() {
    return { low: 45, high: 65, provider: "garmin", date: asof };
  },
  async getDailyRecoveryByDateRange(_, from, to) {
    return days.filter((date) => inRange(date, from, to)).map((date) => ({ date, hrv: date === asof ? 41 : 52, rhr: date === asof ? 54 : 48 }));
  },
  async getDailyTrainingLoadByDateRange(_, from, to) {
    return days
      .filter((date) => inRange(date, from, to))
      .map((date) => ({ date, trainingDose: date === day ? 75 : 30, acuteLoad: 52, chronicLoad: 44, form: -8, loadRatio: 1.18, coverageStatus: "complete" }));
  },
};

try {
  await publishRelease(catalogPath, catalog);
  const coach = await createCoachAgent(provider, loadConfig({ configFiles: [join(configDir, "coach.local.yaml")] }), { skillCatalogPath: catalogPath });
  const config = { context: { userId, asof }, configurable: { thread_id: userId } };
  async function turn(question, expected, version, requiredCalls, duringStream) {
    const started = Date.now();
    const human = new HumanMessage(JSON.stringify({ message: question, timestamp: `${asof}T08:00:00+08:00` }));
    const input = { userId, messages: [human] };
    let result;
    const deltas = [];
    if (duringStream) {
      let published = false;
      let answerOpen = false;
      for await (const [mode, value] of await coach.stream(input, { ...config, streamMode: ["messages", "values", "custom"] })) {
        if (mode === "custom" && value.kind === "stride-coach-skill-reply") answerOpen = value.open === true;
        if (mode === "messages") {
          const [chunk, meta] = value;
          if (
            answerOpen &&
            meta.langgraph_node === "model_request" &&
            meta.langgraph_checkpoint_ns?.startsWith("qa:") &&
            chunk.getType() === "ai" &&
            chunk.text &&
            !chunk.tool_calls?.length
          )
            deltas.push(chunk.text);
        }
        if (mode !== "values") continue;
        result = value;
        if (!published && value.activeSkill?.version === version && value.messages.at(-1)?.getType() === "human") {
          await duringStream();
          published = true;
        }
      }
      assert.ok(published, "Expected publication before the streaming answer finished");
    } else {
      result = await coach.invoke(input, config);
    }
    const snapshot = result.activeSkill;
    assert.equal(snapshot?.id, expected);
    assert.equal(snapshot.version, version);
    const boundary = result.messages.findLastIndex((message) => message.getType() === "human");
    const messages = result.messages.slice(boundary + 1);
    const calls = messages.filter((message) => message.getType() === "tool");
    for (const call of calls) {
      assert.ok(snapshot.tools.includes(call.name) || (snapshot.references.length && call.name === "read_skill_reference"), call.name);
      assert.notEqual(call.status, "error", call.text);
    }
    const names = calls.map((call) => call.name);
    for (const name of requiredCalls) assert.ok(names.includes(name), `Missing ${name}`);
    const answer = messages.at(-1)?.text;
    assert.ok(answer);
    if (duringStream) assert.equal(deltas.join(""), answer, "streamed reply chunks must reproduce the final answer");
    console.log(
      JSON.stringify(
        { question, skill: snapshot.id, version, digest: snapshot.digest, available: snapshot.tools, calls: names, elapsedMs: Date.now() - started, answer },
        null,
        2,
      ),
    );
    return answer;
  }
  await turn("复盘昨天的间歇跑，各组有没有掉速？", "run-review", catalog.version, ["get_activity_details", "read_skill_reference"]);
  await turn("结合刚才那次跑和最近的负荷，我的恢复状态怎么样？", "recovery", catalog.version, ["get_recovery_status", "get_daily_training_load"]);
  const revised = structuredClone(catalog);
  revised.version = "pilot-2";
  const recovery = revised.skills.find((item) => item.id === "recovery");
  recovery.when += "本版本也支持在评估恢复时核对近期活动的日期和训练量。";
  recovery.tools.push("get_activities_by_date_range");
  recovery.requiredEvidence.push("get_activities_by_date_range");
  recovery.instructions += "先用 get_activities_by_date_range 核实跑步日期。用「恢复复核」作为回答标题。";
  await publishRelease(catalogPath, revised);
  const answer = await turn(
    "再核实一下昨天跑步的日期和我的恢复情况。",
    "recovery",
    revised.version,
    ["get_activities_by_date_range", "get_recovery_status", "get_daily_training_load"],
    () => rollbackRelease(catalogPath, catalog.version),
  );
  assert.ok(answer.includes("恢复复核"), "New instructions were not reflected in the answer");
  await turn("今天恢复情况还有什么值得关注的？", "recovery", catalog.version, ["get_recovery_status", "get_daily_training_load"]);
} finally {
  await rm(directory, { recursive: true, force: true });
}

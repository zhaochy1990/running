import assert from "node:assert/strict";
import test from "node:test";
import { replay } from "./gateway-skill-poc.mjs";

const digest = "a".repeat(64);

function fixture() {
  const questions = ["复盘刚才的跑步", "我恢复得怎么样？"];
  const snapshots = ["run-review", "recovery"].map((id, index) => ({
    skill_id: id,
    name: id,
    summary: id,
    version: index + 1,
    digest,
    dependencies: [{ tool_id: `query_${index}`, version: 2, available: true, access: "read" }],
  }));
  const submitted = [];
  const turns = [];
  const options = {
    pins: snapshots.map((skill) => [skill.skill_id, skill.version]),
    questions,
    context: { user_id: "fixture", as_of: "2026-12-09" },
    async gateway(path, request) {
      if (!request) return snapshots.find((skill) => path === `/skills/${skill.skill_id}/versions/${skill.version}`);
      assert.equal(path, "/skill-trials");
      submitted.push(request);
      const snapshot = snapshots.find((skill) => skill.skill_id === request.skill_id);
      const source = { data_source_id: "testing", data_source_version: 3 };
      const trial_id = `trial-${submitted.length}`;
      return {
        ...source,
        trial_id,
        digest,
        skill_id: snapshot.skill_id,
        skill_version: snapshot.version,
        outcome: "ok",
        reply: "本轮结论",
        trace: [{ ...source, turn_id: trial_id, tool_id: snapshot.dependencies[0].tool_id, tool_version: 2 }],
      };
    },
    async selectSkill(catalog, previous, question) {
      const index = questions.indexOf(question);
      assert.equal(catalog.length, 2);
      assert.deepEqual(previous, questions.slice(0, index));
      return catalog[index].skill_id;
    },
    onTurn: (turn) => turns.push(turn),
  };
  return { options, snapshots, submitted, turns };
}

test("selects each turn, carries visible conversation and verifies testing calls", async () => {
  const { options, submitted, turns } = fixture();
  await replay(options);
  assert.deepEqual(
    submitted.map((turn) => [turn.skill_id, turn.skill_version]),
    [
      ["run-review", 1],
      ["recovery", 2],
    ],
  );
  assert.match(submitted[1].question, /复盘刚才的跑步.*本轮结论/);
  assert.deepEqual(
    turns.map((turn) => turn.trace[0].tool_id),
    ["query_0", "query_1"],
  );
  assert.deepEqual(turns.map(({ reply }) => reply), ["本轮结论", "本轮结论"]);
});

test("rejects writable packages before submitting a trial", async () => {
  const { options, snapshots, submitted } = fixture();
  snapshots[0].dependencies[0].access = "write";
  await assert.rejects(replay(options), /not read-only/);
  assert.equal(submitted.length, 0);
});

test("keeps the latest question when a previous reply exceeds the Gateway byte limit", async () => {
  const { options, submitted } = fixture();
  const gateway = options.gateway;
  options.gateway = async (path, body) => {
    const result = await gateway(path, body);
    if (body) {
      assert.ok(Buffer.byteLength(body.question) <= 8000);
      result.reply = "长".repeat(2700);
    }
    return result;
  };
  await replay(options);
  assert.match(submitted[1].question, /复盘刚才的跑步/);
  assert.ok(submitted[1].question.endsWith("我恢复得怎么样？"));
});

test("rejects a trace with an unexpected source", async () => {
  const { options } = fixture();
  const gateway = options.gateway;
  options.gateway = async (path, body) => {
    const result = await gateway(path, body);
    if (body) result.trace[0].data_source_id = "prod";
    return result;
  };
  await assert.rejects(replay(options), /Unexpected Gateway tool trace/);
});

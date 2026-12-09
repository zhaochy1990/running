import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { HumanMessage, ToolMessage } from "@langchain/core/messages";
import { pendingEvidence } from "./qa/skillAgent.js";
import { openSkillCatalog, readSkillCatalog, skillSelectionPrompt } from "./qa/skillCatalog.js";

const runReview = {
  id: "run-review",
  references: [],
  when: "复盘昨天的间歇跑",
  instructions: "用圈数据复盘",
  tools: ["get_activity_details"],
  requiredEvidence: ["get_activity_details"],
};

test("sessions pin a coherent release and ignore incomplete publications", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "coach-skill-test-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = join(dir, "active.json");
  const publish = (version: string, skills: unknown[]) =>
    writeFile(path, JSON.stringify({ version, agents: { qa: skills.length ? ["run-review"] : [] }, skills }));
  await assert.rejects(openSkillCatalog(path));
  await publish("1", [runReview]);
  assert.deepEqual(await readSkillCatalog(path, "unassigned"), []);
  const read = await openSkillCatalog(path);
  const first = await read();
  assert.ok(first[0]);
  const selection = skillSelectionPrompt(first);
  assert.ok(selection.includes(runReview.when));
  assert.ok(!selection.includes(runReview.instructions));
  await publish("2", [{ ...runReview, instructions: "新提示", tools: [], requiredEvidence: [] }]);
  const next = await read();
  assert.ok(next[0]);
  assert.equal(next[0].instructions, "新提示");
  assert.deepEqual(next[0].tools, []);
  assert.equal(first[0].version, "1");
  assert.deepEqual(first[0].tools, ["get_activity_details"]);
  assert.notEqual(next[0].digest, first[0].digest);
  await writeFile(path, "{");
  assert.deepEqual(await read(), next);
  await publish("1", [runReview]);
  assert.deepEqual(await read(), first);
  await publish("3", []);
  assert.deepEqual(await read(), []);
});

test("rejects write tools, unknown tools, duplicate IDs and missing evidence dependencies", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "coach-skill-test-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const path = join(dir, "catalog");
  for (const skills of [
    [{ ...runReview, tools: ["set_activity_feel"], requiredEvidence: [] }],
    [{ ...runReview, tools: ["made_up"], requiredEvidence: [] }],
    [runReview, runReview],
    [{ ...runReview, tools: [] }],
    [{ ...runReview, tools: ["get_activity_details", "get_activity_details"] }],
  ]) {
    await writeFile(path, JSON.stringify({ version: "bad", agents: { qa: ["run-review"] }, skills }));
    await assert.rejects(readSkillCatalog(path));
  }
});

test("current-turn evidence excludes earlier turns and failed calls; a successful empty data response counts", () => {
  const required = ["get_recovery_status"];
  const result = (status: "error" | "success") =>
    new ToolMessage({ name: "get_recovery_status", tool_call_id: "call", content: '{"available":false}', status });
  const messages = [new HumanMessage("先看恢复"), result("success"), new HumanMessage("那今天呢"), result("error")];
  assert.deepEqual(pendingEvidence(required, messages), required);
  assert.deepEqual(pendingEvidence(required, [...messages, result("success")]), []);
});

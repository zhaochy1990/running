import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import YAML from "yaml";
import { publishSkillPack, readSkillPack, SkillPackFormatError } from "./publish-skill-pack.mjs";

const packsRoot = fileURLToPath(new URL("../../../config/coach-skills/", import.meta.url));
const firstBatchTools = new Set([
  "get_activity_details",
  "get_activities_by_date_range",
  "set_activity_feel",
  "get_race_history",
  "get_personal_bests",
  "get_daily_training_load",
  "get_daily_recovery",
  "get_vendor_hrv_baseline",
  "get_running_calibration",
  "get_sync_coverage",
  "search_race_calendar",
  "get_race_calendar_detail",
  "get_master_plan",
  "get_weekly_plan",
  "get_day_plan_sessions",
  "get_manual_strength_summaries",
  "get_manual_strength_detail",
  "get_athlete_profile",
  "get_athlete_injuries",
  "get_athlete_race_target",
]);

const pins = (manifest, group) => (manifest[group] ?? []).map((tool) => `${tool.id}@${tool.version}`);

test("the run review pack reuses analyze-activity and pins the accepted read tools", async () => {
  const pack = await readSkillPack(join(packsRoot, "run-review"));
  assert.equal(pack.id, "run-review");
  assert.deepEqual(Object.keys(pack.files), ["SKILL.md", "config.yaml", "references/work-segments.md"]);
  const manifest = YAML.parse(pack.files["config.yaml"]);
  assert.equal(manifest.name, "跑步复盘");
  assert.deepEqual(pins(manifest, "required_tools"), ["get_activity_details@1"]);
  assert.deepEqual(pins(manifest, "optional_tools"), ["get_activities_by_date_range@1", "get_sync_coverage@1"]);
  assert.deepEqual(manifest.required_evidence, ["get_activity_details"]);
  assert.equal(manifest.output_cards, undefined);
  for (const [tool, guidance] of [
    ["get_activity_details", "直接调用 `get_activity_details`"],
    ["get_activities_by_date_range", "`get_activities_by_date_range`"],
    ["ask_athlete", "`ask_athlete`"],
    ["set_activity_feel", "`set_activity_feel(labelId, feelNote=原话)`"],
  ]) {
    assert.ok(pack.files["SKILL.md"].includes(guidance), `SKILL.md covers ${tool}`);
  }
  for (const absent of ["get_daily_training_load", "get_strength_training_review", "analyze-activity"]) {
    assert.equal(pack.files["SKILL.md"].includes(absent), false, `${absent} is not part of this pack`);
  }
});

test("the training status pack reuses analyze-body-status, requires load every turn and reads recovery only when asked", async () => {
  const pack = await readSkillPack(join(packsRoot, "training-status"));
  const manifest = YAML.parse(pack.files["config.yaml"]);
  assert.deepEqual(pins(manifest, "required_tools"), ["get_daily_training_load@1", "get_daily_recovery@1", "get_vendor_hrv_baseline@1"]);
  assert.deepEqual(pins(manifest, "optional_tools"), ["get_sync_coverage@1"]);
  assert.deepEqual(manifest.required_evidence, ["get_daily_training_load"]);
  assert.deepEqual(manifest.output_cards, ["training-status"]);
  assert.ok(pack.files["SKILL.md"].includes("只问训练负荷时不查恢复"));
  for (const tool of [...pins(manifest, "required_tools"), ...pins(manifest, "optional_tools")]) {
    assert.ok(firstBatchTools.has(tool.split("@")[0]), `${tool} belongs to the first Gateway batch`);
    assert.notEqual(tool, "set_activity_feel@1", "the pack authorizes read tools only");
  }
  assert.ok(pack.files["SKILL.md"].includes("`get_recovery_status`"));
  assert.ok(pack.files["SKILL.md"].includes("`get_daily_training_load` 是作答前必须取得的证据，每轮都要重新执行"));
});

test("the training recap pack pins the two first-batch packs and delegates instead of reading data", async () => {
  const pack = await readSkillPack(join(packsRoot, "training-recap"));
  const manifest = YAML.parse(pack.files["config.yaml"]);
  assert.deepEqual(manifest.skill_dependencies, [
    { id: "run-review", version: 1 },
    { id: "training-status", version: 2 },
  ]);
  assert.deepEqual(manifest.output_cards, ["skill-pack-results"]);
  assert.equal(manifest.required_tools, undefined);
  assert.equal(manifest.required_evidence, undefined);
  for (const sub of ["run-review", "training-status"]) {
    assert.ok(pack.files["SKILL.md"].includes(`\`${sub}\``), `SKILL.md delegates to ${sub}`);
  }
});

test("a new pack is saved from revision 0 and published with its digest and dependencies", async () => {
  const calls = [];
  const fake = async (url, init) => {
    const path = new URL(url).pathname;
    const method = init.method ?? "GET";
    calls.push([method, path, init.body ? JSON.parse(init.body) : undefined]);
    assert.equal(init.headers.authorization, "Bearer admin-token");
    if (method === "GET") return Response.json({ error: "not_found" }, { status: 404 });
    if (method === "PUT") return Response.json({ revision: 1, config: { files: {} } });
    return Response.json({
      skill_id: "run-review",
      version: 1,
      digest: "a".repeat(64),
      dependencies: [{ tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" }],
    });
  };
  const pack = await readSkillPack(join(packsRoot, "run-review"));
  const result = await publishSkillPack({ origin: "https://admin.example.org", token: "admin-token", id: pack.id, files: pack.files, fetchImpl: fake });
  assert.deepEqual(result, {
    skill_id: "run-review",
    version: 1,
    digest: "a".repeat(64),
    dependencies: [{ tool_id: "get_activity_details", version: 1, required: true, available: true, access: "read" }],
    changed: true,
  });
  assert.deepEqual(
    calls.map(([method, path, body]) => [method, path, body?.revision]),
    [
      ["GET", "/api/admin/coach/skills/run-review", undefined],
      ["PUT", "/api/admin/coach/skills/run-review/draft", 0],
      ["POST", "/api/admin/coach/skills/run-review/publish", 1],
    ],
  );
  assert.deepEqual(calls[1]?.[2].files, pack.files);
});

test("an active version with identical files is reported without saving or publishing again", async () => {
  const pack = await readSkillPack(join(packsRoot, "training-status"));
  const calls = [];
  const fake = async (url, init) => {
    const path = new URL(url).pathname;
    calls.push([init.method ?? "GET", path]);
    if (path.endsWith("/training-status"))
      return Response.json({
        entry: { id: "training-status", draft_revision: 3, active_version: 3 },
        revisions: [{ revision: 3, config: { files: pack.files } }],
      });
    return Response.json({ skill_id: "training-status", version: 3, digest: "c".repeat(64), dependencies: [] });
  };
  const result = await publishSkillPack({
    origin: "https://admin.example.org",
    token: "admin-token",
    id: "training-status",
    files: pack.files,
    fetchImpl: fake,
  });
  assert.deepEqual(result, { skill_id: "training-status", version: 3, digest: "c".repeat(64), dependencies: [], changed: false });
  assert.deepEqual(calls, [
    ["GET", "/api/admin/coach/skills/training-status"],
    ["GET", "/api/admin/coach/skills/training-status/versions/3"],
  ]);
});

test("changed content is saved on top of the current draft revision and published as the next version", async () => {
  const pack = await readSkillPack(join(packsRoot, "run-review"));
  const publishedFiles = { ...pack.files, "SKILL.md": `${pack.files["SKILL.md"]}\n\n更新过的指导。` };
  const calls = [];
  const fake = async (url, init) => {
    const path = new URL(url).pathname;
    const method = init.method ?? "GET";
    calls.push([method, path]);
    if (method === "GET") {
      return Response.json({ entry: { id: "run-review", draft_revision: 1, active_version: 1 }, revisions: [{ revision: 1, config: { files: pack.files } }] });
    }
    if (method === "PUT") return Response.json({ revision: 2 });
    return Response.json({ skill_id: "run-review", version: 2, digest: "d".repeat(64), dependencies: [] });
  };
  const result = await publishSkillPack({
    origin: "https://admin.example.org",
    token: "admin-token",
    id: "run-review",
    files: publishedFiles,
    fetchImpl: fake,
  });
  assert.deepEqual([result.version, result.changed], [2, true]);
  assert.deepEqual(calls, [
    ["GET", "/api/admin/coach/skills/run-review"],
    ["PUT", "/api/admin/coach/skills/run-review/draft"],
    ["POST", "/api/admin/coach/skills/run-review/publish"],
  ]);
});

test("packs with undeclared or missing files are rejected before any request", async () => {
  const directory = await mkdtemp(join(tmpdir(), "skill-pack-"));
  try {
    await mkdir(join(directory, "references"));
    await writeFile(join(directory, "SKILL.md"), "指导");
    const manifest = {
      name: "样例",
      summary: "样例包",
      references: ["references/missing.md"],
      required_tools: [{ id: "get_activity_details", version: 1 }],
      required_evidence: ["get_activity_details"],
    };
    await writeFile(join(directory, "config.yaml"), YAML.stringify(manifest));
    await assert.rejects(readSkillPack(directory), /declares a missing file: references\/missing\.md/);
    await writeFile(join(directory, "references", "present.md"), "参考");
    await writeFile(join(directory, "config.yaml"), YAML.stringify({ ...manifest, references: ["references/present.md"] }));
    await writeFile(join(directory, "notes.txt"), "未声明");
    await assert.rejects(readSkillPack(directory), /notes\.txt is not declared/);
    await rm(join(directory, "notes.txt"));
    await writeFile(
      join(directory, "config.yaml"),
      YAML.stringify({ ...manifest, references: ["references/present.md"], optional_tools: [{ id: "get_sync_coverage" }] }),
    );
    await assert.rejects(readSkillPack(directory), SkillPackFormatError);
  } finally {
    await rm(directory, { recursive: true, force: true });
  }
});

test("Admin failures name the failing step", async () => {
  const pack = await readSkillPack(join(packsRoot, "run-review"));
  const fake = async () => Response.json({ error: "invalid_skill" }, { status: 422 });
  await assert.rejects(
    publishSkillPack({ origin: "https://admin.example.org", token: "admin-token", id: "run-review", files: pack.files, fetchImpl: fake }),
    /HTTP 422/,
  );
  await assert.rejects(
    publishSkillPack({ origin: "https://admin.example.org", token: "admin-token", id: "Run Review", files: pack.files, fetchImpl: fake }),
    /not a valid skill id/,
  );
});

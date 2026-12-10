import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { buildRelease, publishRelease } from "./publish-skill-pilot.mjs";

test("publish is immutable and a fresh process can restore the exact archived bundle", async (t) => {
  const root = await mkdtemp(join(tmpdir(), "coach-release-"));
  t.after(() => rm(root, { recursive: true, force: true }));
  const target = join(root, "active.json");
  const release = await buildRelease(fileURLToPath(new URL("../../../config/coach-skill-pilot/", import.meta.url)));
  await publishRelease(target, release);
  const first = await readFile(target, "utf8");
  const changed = structuredClone(release);
  changed.skills[0].instructions = "新说明";
  await assert.rejects(publishRelease(target, changed), /already published/);
  assert.equal(await readFile(target, "utf8"), first);
  await publishRelease(target, { ...changed, version: "next" });
  await writeFile(target, "partial edit");
  const command = fileURLToPath(new URL("./publish-skill-pilot.mjs", import.meta.url));
  await promisify(execFile)(process.execPath, [command, "--rollback", target, release.version]);
  assert.equal(await readFile(target, "utf8"), first);
  await assert.rejects(promisify(execFile)(process.execPath, [command, "--rollback", target, "missing"]));
  assert.equal(await readFile(target, "utf8"), first);
});

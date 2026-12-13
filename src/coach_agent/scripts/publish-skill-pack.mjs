import { existsSync, realpathSync } from "node:fs";
import { readdir, readFile } from "node:fs/promises";
import { basename, join } from "node:path";
import { pathToFileURL } from "node:url";
import YAML from "yaml";

const skillId = /^[a-z][a-z0-9_-]{0,63}$/;
const adminSkillPath = "/api/admin/coach/skills";
const requestTimeoutMs = 30_000;

export class SkillPackFormatError extends Error {}

function checkManifest(manifest) {
  if (!manifest || typeof manifest !== "object" || Array.isArray(manifest)) throw new SkillPackFormatError("config.yaml must be a YAML object");
  if (typeof manifest.name !== "string" || !manifest.name.trim() || typeof manifest.summary !== "string" || !manifest.summary.trim()) {
    throw new SkillPackFormatError("config.yaml needs a name and a summary");
  }
  const resources = [];
  for (const group of ["references", "scripts", "schemas"]) {
    const listed = manifest[group] ?? [];
    if (!Array.isArray(listed) || listed.some((path) => typeof path !== "string" || !path.startsWith(`${group}/`))) {
      throw new SkillPackFormatError(`config.yaml ${group} must list paths below ${group}/`);
    }
    resources.push(...listed);
  }
  for (const group of ["required_tools", "optional_tools"]) {
    for (const tool of manifest[group] ?? []) {
      if (!tool || typeof tool.id !== "string" || !skillId.test(tool.id) || !Number.isSafeInteger(tool.version) || tool.version < 1) {
        throw new SkillPackFormatError(`config.yaml ${group} must pin a tool id and a published version`);
      }
    }
  }
  if (
    manifest.required_evidence !== undefined &&
    (!Array.isArray(manifest.required_evidence) || manifest.required_evidence.some((id) => typeof id !== "string"))
  ) {
    throw new SkillPackFormatError("config.yaml required_evidence must be a list of tool ids");
  }
  return resources;
}

async function listFiles(directory, prefix = "") {
  const entries = await readdir(directory, { withFileTypes: true });
  const files = [];
  for (const entry of entries) {
    const path = prefix ? `${prefix}/${entry.name}` : entry.name;
    if (entry.isDirectory()) files.push(...(await listFiles(join(directory, entry.name), path)));
    else if (entry.isFile()) files.push(path);
  }
  return files.sort();
}

export async function readSkillPack(directory) {
  const present = await listFiles(directory);
  if (!present.includes("SKILL.md") || !present.includes("config.yaml")) {
    throw new SkillPackFormatError(`${directory} must contain SKILL.md and config.yaml`);
  }
  const files = {};
  for (const path of present) files[path] = await readFile(join(directory, path), "utf8");
  if (!files["SKILL.md"].trim()) throw new SkillPackFormatError("SKILL.md is empty");
  const declared = ["SKILL.md", "config.yaml", ...checkManifest(YAML.parse(files["config.yaml"]))];
  for (const path of declared) {
    if (!present.includes(path)) throw new SkillPackFormatError(`config.yaml declares a missing file: ${path}`);
  }
  for (const path of present) {
    if (!declared.includes(path)) throw new SkillPackFormatError(`${path} is not declared in config.yaml`);
  }
  return { id: basename(directory), files };
}

async function adminRequest(origin, token, path, { method = "GET", body, fetchImpl = fetch, allowNotFound = false } = {}) {
  const response = await fetchImpl(new URL(`${adminSkillPath}${path}`, origin), {
    method,
    headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
    ...(body === undefined ? {} : { body }),
    redirect: "error",
    signal: AbortSignal.timeout(requestTimeoutMs),
  });
  const payload = await response.json().catch(() => undefined);
  if (response.status === 404 && allowNotFound) return undefined;
  if (!response.ok) throw new Error(`Admin ${method} ${path} failed: HTTP ${response.status} ${payload?.error ?? "unknown error"}`);
  return payload;
}

function sameFiles(left, right) {
  const keys = Object.keys(right).sort();
  return keys.length === Object.keys(left).length && keys.every((key) => left[key] === right[key]);
}

export async function publishSkillPack({ origin, token, id, files, fetchImpl = fetch }) {
  if (!skillId.test(id)) throw new SkillPackFormatError(`"${id}" is not a valid skill id`);
  const history = await adminRequest(origin, token, `/${id}`, { fetchImpl, allowNotFound: true });
  const entry = history?.entry ?? { draft_revision: 0, active_version: 0 };
  const draftFiles = history?.revisions.find((revision) => revision.revision === entry.draft_revision)?.config?.files;
  if (entry.active_version === entry.draft_revision && draftFiles && sameFiles(files, draftFiles)) {
    const snapshot = await adminRequest(origin, token, `/${id}/versions/${entry.active_version}`, { fetchImpl });
    return { skill_id: id, version: snapshot.version, digest: snapshot.digest, dependencies: snapshot.dependencies, changed: false };
  }
  const saved = await adminRequest(origin, token, `/${id}/draft`, {
    method: "PUT",
    body: JSON.stringify({ revision: entry.draft_revision, files }),
    fetchImpl,
  });
  const published = await adminRequest(origin, token, `/${id}/publish`, {
    method: "POST",
    body: JSON.stringify({ revision: saved.revision }),
    fetchImpl,
  });
  return {
    skill_id: published.skill_id,
    version: published.version,
    digest: published.digest,
    dependencies: published.dependencies,
    changed: true,
  };
}

async function main(argv) {
  const [directory, ...flags] = argv;
  const idFlag = flags.indexOf("--id");
  if (!directory || (idFlag !== -1 && !flags[idFlag + 1])) {
    throw new Error("usage: publish-skill-pack.mjs <pack-directory> [--id <skill-id>]");
  }
  const pack = await readSkillPack(directory);
  if (!process.env.STRIDE_ADMIN_TOKEN) throw new Error("STRIDE_ADMIN_TOKEN is required");
  const result = await publishSkillPack({
    origin: process.env.STRIDE_ADMIN_ORIGIN ?? "https://admin.stride-running.cn",
    token: process.env.STRIDE_ADMIN_TOKEN,
    id: idFlag === -1 ? pack.id : flags[idFlag + 1],
    files: pack.files,
  });
  process.stdout.write(`${JSON.stringify(result)}\n`);
  return result;
}

const entry = process.argv[1];
if (entry && existsSync(entry) && import.meta.url === pathToFileURL(realpathSync(entry)).href) {
  main(process.argv.slice(2)).catch((error) => {
    process.stderr.write(`${error.message}\n`);
    process.exitCode = 1;
  });
}

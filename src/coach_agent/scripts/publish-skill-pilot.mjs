import { randomUUID } from "node:crypto";
import { link, mkdir, readdir, readFile, realpath, rename, rm, writeFile } from "node:fs/promises";
import { join, resolve, sep } from "node:path";
import { pathToFileURL } from "node:url";
import { parse } from "yaml";
import { catalogSchema } from "../dist/agents/qa/skillCatalog.js";

export async function buildRelease(source) {
  const root = await realpath(source);
  async function read(...parts) {
    const path = await realpath(join(root, ...parts));
    const scope = parts[0] === "skills" ? join(root, parts[0], parts[1]) : root;
    if (!path.startsWith(scope + sep)) throw new Error("Package file outside its source directory");
    return readFile(path, "utf8");
  }
  const release = parse(await read("release.yaml"));
  const folders = await readdir(join(root, "skills"), { withFileTypes: true });
  const skills = [];
  for (const folder of folders.sort((a, b) => a.name.localeCompare(b.name))) {
    if (!folder.isDirectory()) continue;
    const dir = ["skills", folder.name];
    const metadata = parse(await read(...dir, "config.yaml"));
    const references = [];
    for (const name of metadata.references ?? []) {
      if (typeof name !== "string" || !/^[a-zA-Z0-9_-]{1,64}\.md$/.test(name)) throw new Error("Invalid reference name");
      references.push({ name, text: await read(...dir, "references", name) });
    }
    skills.push({ ...metadata, id: folder.name, instructions: await read(...dir, "SKILL.md"), references });
  }
  return catalogSchema.parse({ ...release, skills });
}

export async function publishRelease(path, release) {
  const data = catalogSchema.parse(release);
  const bytes = JSON.stringify(data);
  const draft = `${path}.${randomUUID()}`;
  const archive = `${path}.releases`;
  const snapshot = join(archive, `${data.version}.json`);
  await mkdir(archive, { recursive: true });
  try {
    await writeFile(draft, bytes, { flag: "wx" });
    try {
      await link(draft, snapshot);
    } catch (error) {
      if (error.code !== "EEXIST") throw error;
      if ((await readFile(snapshot, "utf8")) !== bytes) throw new Error("Version already published with different content");
    }
    await rm(draft);
    await writeFile(draft, bytes, { flag: "wx" });
    await rename(draft, path);
  } finally {
    await rm(draft, { force: true });
  }
}

export async function rollbackRelease(path, version) {
  if (!/^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$/.test(version)) throw new Error("Invalid release version");
  const data = JSON.parse(await readFile(join(`${path}.releases`, `${version}.json`), "utf8"));
  if (data.version !== version) throw new Error("Archived version mismatch");
  await publishRelease(path, data);
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const [, , source, target, version] = process.argv;
  if (!source || !target) throw new Error("Usage: node scripts/publish-skill-pilot.mjs SOURCE_DIR ACTIVE_JSON");
  if (source === "--rollback") await rollbackRelease(target, version);
  else await publishRelease(target, await buildRelease(source));
}

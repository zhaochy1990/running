import { randomUUID } from "node:crypto";
import { readdir, readFile, realpath, rename, rm, writeFile } from "node:fs/promises";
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
  const draft = `${path}.${randomUUID()}`;
  try {
    await writeFile(draft, JSON.stringify(data), { flag: "wx" });
    await rename(draft, path);
  } finally {
    await rm(draft, { force: true });
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  const [, , source, target] = process.argv;
  if (!source || !target) throw new Error("Usage: node scripts/publish-skill-pilot.mjs SOURCE_DIR ACTIVE_JSON");
  await publishRelease(target, await buildRelease(source));
}

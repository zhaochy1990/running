import assert from "node:assert/strict";
import test from "node:test";
import type { CoachRelease } from "@stride/coach-agent";
import { CoachReleaseSource } from "../src/coach/releaseSource.js";
import { TurnConflictError } from "../src/turn/errors.js";

test("turn release pins survive runtime replacement and are unaffected by later publishing", async (t) => {
  const releases = ["one", "two"].map((id) => ({ id, generation: "current", bindings: {}, skills: [] }));
  let active = releases[0];
  const requests: string[] = [];
  t.mock.method(globalThis, "fetch", async (url: URL, options: RequestInit) => {
    assert.equal((options.headers as Record<string, string>)["x-internal-token"], "internal");
    requests.push(url.pathname + url.search);
    const id = url.pathname.split("/").at(-1);
    return Response.json({ release: id === "active" ? active ?? null : releases.find((release) => release.id === id) ?? null });
  });
  const rows = new Map<string, { fingerprint: string; releaseId: string | null }>();
  const pins = {
    async get(threadId: string, id: string, fingerprint: string) {
      const row = rows.get(threadId + "/" + id);
      if (row && row.fingerprint !== fingerprint) throw new TurnConflictError("conflict");
      return row;
    },
    async pin(threadId: string, id: string, fingerprint: string, releaseId: string | null) {
      rows.set(threadId + "/" + id, { fingerprint, releaseId });
    },
  };
  const connect = () => new CoachReleaseSource({ baseUrl: "http://go", internalToken: "internal" }, "current", pins);
  const prepare = async (release: CoachRelease) => release;
  const original = { threadId: "thread", clientTurnId: "1", fingerprint: "fingerprint" };
  assert.equal((await connect().forTurn(original, false, prepare))?.id, "one");
  active = releases[1];
  assert.equal((await connect().forTurn(original, true, prepare))?.id, "one");
  assert.equal((await connect().forTurn({ ...original, clientTurnId: "2" }, false, prepare))?.id, "two");
  assert.equal((await connect().forTurn({ ...original, clientTurnId: "resume" }, false, prepare, original))?.id, "one");
  assert.equal(await connect().forTurn({ ...original, clientTurnId: "resume-old" }, false, prepare, { clientTurnId: "pre-migration", fingerprint: "old" }), null);
  await assert.rejects(connect().forTurn({ ...original, fingerprint: "changed" }, false, prepare), TurnConflictError);
  assert.equal(await connect().forTurn({ ...original, clientTurnId: "legacy" }, true, prepare), null);
  assert.deepEqual(requests, ["/api/internal/coach/releases/active?generation=current", "/api/internal/coach/releases/one", "/api/internal/coach/releases/active?generation=current", "/api/internal/coach/releases/one"]);
});

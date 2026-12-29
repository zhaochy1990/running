import assert from "node:assert/strict";
import test from "node:test";
import { ActiveSkillPack, type DataProvider, runWithSkillPack, type SkillSnapshot } from "@stride/coach-agent";
import { CoachToolGateway } from "../src/coach/toolGateway.js";
import { gatewayActivityRow } from "./fixtures/gatewayActivity.js";

const athlete = "b94ccbc1-f3bd-4135-a9b4-5657674622ed";
const otherAthlete = "ddda710b-51b0-4d93-bc91-3090bf59c99f";

function turn(userId: string, clientTurnId: string) {
  return { context: { userId }, configurable: { thread_id: `${userId}:coach:thread`, client_turn_id: clientTurnId } };
}

test("Coach sends the granted version and keeps concurrent turns scoped to their authenticated athletes", async () => {
  const requests: Record<string, unknown>[] = [];
  const gateway = new CoachToolGateway({
    baseUrl: "http://stride-gateway:8080",
    token: "fixture",
    versions: { set_activity_feel: 4 },
  }, async (url, init) => {
    assert.equal(url, "http://stride-gateway:8080/internal/coach/tool-calls");
    assert.equal(new Headers(init?.headers).get("x-gateway-token"), "fixture");
    assert.equal(init?.redirect, "error");
    requests.push(JSON.parse(String(init?.body)));
    return Response.json({
      call_id: "fixture-call", tool_id: "set_activity_feel", tool_version: 4, outcome: "ok", output_validation: "valid", output: null,
    });
  });
  await Promise.all([
    gateway.runForTurn(turn(athlete, "first"), async () => {
      await Promise.resolve();
      await gateway.setActivityFeelNote(athlete, "label-a", "稍累");
    }),
    gateway.runForTurn(turn(otherAthlete, "second"), async () => {
      await gateway.setActivityFeelNote(otherAthlete, "label-b", "轻松");
    }),
  ]);
  assert.equal(requests.length, 2);
  const first = requests.find(({ turn_id }) => String(turn_id).endsWith(":first"));
  const second = requests.find(({ turn_id }) => String(turn_id).endsWith(":second"));
  assert.deepEqual(first?.context_ref, { user_id: athlete });
  assert.deepEqual(second?.context_ref, { user_id: otherAthlete });
  assert.equal(first?.tool_version, 4);
  assert.deepEqual(first?.input, { labelId: "label-a", feelNote: "稍累" });
  assert.equal(first?.data_source_id, undefined);
  await assert.rejects(
    gateway.runForTurn(turn(athlete, "third"), () => gateway.setActivityFeelNote(otherAthlete, "label-b", "禁止")),
    /trusted turn/,
  );
  assert.equal(requests.length, 2);
});

test("a migrated read surfaces upstream failure and preserves a successful empty result", async () => {
  let responseStatus = 503;
  const gateway = new CoachToolGateway({
    baseUrl: "http://stride-gateway:8080",
    token: "fixture",
    versions: { get_activity_details: 1 },
  }, async () => responseStatus === 503
    ? Response.json({ error: "data_source_unavailable", call_id: "failed-call" }, { status: 503 })
    : Response.json({
      call_id: "empty-call", tool_id: "get_activity_details", tool_version: 1, outcome: "empty", output_validation: "valid", output: null,
    }));
  const provider = gateway.bindDataProvider({
    getActivityDetail: async () => { throw new Error("legacy read must not run"); },
  } as unknown as DataProvider);
  await assert.rejects(
    gateway.runForTurn(turn(athlete, "first"), () => provider.getActivityDetail(athlete, "missing")),
    /data_source_unavailable/,
  );
  responseStatus = 200;
  assert.equal(await gateway.runForTurn(turn(athlete, "second"), () => provider.getActivityDetail(athlete, "missing")), null);
});

function packSnapshot(): SkillSnapshot {
  return {
    skill_id: "run-review",
    version: 2,
    digest: "a".repeat(64),
    name: "跑步复盘",
    summary: "复盘一次跑步",
    files: { "SKILL.md": "先定位活动。" },
    references: [],
    required_evidence: ["get_activity_details"],
    dependencies: [
      { tool_id: "get_activity_details", version: 3, required: true, available: true, access: "read" },
      { tool_id: "get_activities_by_date_range", version: 1, required: false, available: true, access: "read" },
      { tool_id: "get_daily_recovery", version: 1, required: false, available: true, access: "read" },
    ],
  };
}

const activityRow = gatewayActivityRow("label-a", athlete, { avgHr: 158, strideSessionSubtype: "mixed", strideHasRitWork: true });

test("a pack-declared read runs at the pack's pinned version, is tagged with the pack and lands in the turn's evidence", async () => {
  const requests: Record<string, unknown>[] = [];
  const gateway = new CoachToolGateway(
    { baseUrl: "http://stride-gateway:8080", token: "fixture", versions: { set_activity_feel: 1, get_activity_details: 9 } },
    async (_url, init) => {
      const request = JSON.parse(String(init?.body)) as Record<string, unknown>;
      requests.push(request);
      if (request.tool_id === "set_activity_feel") {
        return Response.json({ call_id: "feel-call", tool_id: "set_activity_feel", tool_version: request.tool_version, outcome: "ok", output_validation: "valid", output: null });
      }
      const labelId = (request.input as { labelId: string }).labelId;
      if (labelId === "broken") return Response.json({ error: "upstream_error", call_id: "failed-call" }, { status: 502 });
      return Response.json({
        call_id: `call-${labelId}`,
        tool_id: "get_activity_details",
        tool_version: request.tool_version,
        data_source_id: "testing",
        data_source_version: 1,
        outcome: "ok",
        output_validation: "valid",
        output: { coach: activityRow },
      });
    },
  );
  const provider = gateway.bindDataProvider({ getActivityDetail: async () => { throw new Error("legacy read must not run"); } } as unknown as DataProvider);
  const pack = new ActiveSkillPack(packSnapshot(), "b".repeat(64));
  const scopedTurn = { context: { userId: athlete, asof: "2026-12-12" }, configurable: { thread_id: `${athlete}:coach:thread`, client_turn_id: "pack-turn" } };
  await gateway.runForTurn(scopedTurn, () =>
    runWithSkillPack(pack, async () => {
      const detail = await provider.getActivityDetail(athlete, "label-a");
      assert.ok(detail);
      assert.equal(detail.shanghaiDay, "2026-12-06");
      assert.equal(detail.strideSessionSubtype, "mixed");
      assert.equal(detail.strideHasRitWork, true);
      await assert.rejects(provider.getActivityDetail(athlete, "broken"), /upstream_error/);
    }),
  );
  assert.deepEqual(
    requests.map(({ tool_id, tool_version, skill_id, skill_version, input, context_ref }) => ({ tool_id, tool_version, skill_id, skill_version, input, context_ref })),
    [
      { tool_id: "get_activity_details", tool_version: 3, skill_id: "run-review", skill_version: 2, input: { labelId: "label-a" }, context_ref: { user_id: athlete, asof: "2026-12-12" } },
      { tool_id: "get_activity_details", tool_version: 3, skill_id: "run-review", skill_version: 2, input: { labelId: "broken" }, context_ref: { user_id: athlete, asof: "2026-12-12" } },
    ],
  );
  assert.deepEqual(pack.calls, [
    { tool_id: "get_activity_details", tool_version: 3, call_id: "call-label-a", outcome: "ok", data_source_id: "testing", data_source_version: 1 },
    { tool_id: "get_activity_details", tool_version: 3, call_id: "failed-call", outcome: "failed" },
  ]);

  await gateway.runForTurn(turn(athlete, "plain-turn"), () => gateway.setActivityFeelNote(athlete, "label-a", "轻松"));
  assert.equal(requests[2]?.tool_version, 1);
  assert.equal(requests[2]?.skill_id, undefined);
});

test("the skill reader fetches each published pack version once and drops failures so a later turn can retry", async () => {
  let reads = 0;
  let failing = true;
  const published = { ...packSnapshot(), references: [] };
  const gateway = new CoachToolGateway({ baseUrl: "http://stride-gateway:8080", token: "fixture", versions: {} }, async (url) => {
    reads += 1;
    const version = Number(/versions\/(\d+)$/.exec(String(url))?.[1]);
    if (String(url).endsWith("/versions/4")) return Response.json({ ...published, version });
    return failing ? Response.json({ error: "catalog_unavailable" }, { status: 503 }) : Response.json({ ...published, version });
  });
  const reader = gateway.skillReader();
  const [first, second] = await Promise.all([reader.read("run-review", 4), reader.read("run-review", 4)]);
  assert.equal(first, second);
  assert.equal(first.digest, "a".repeat(64));
  await assert.rejects(reader.read("run-review", 5), /could not read skill run-review v5/);
  failing = false;
  assert.equal((await reader.read("run-review", 5)).skill_id, "run-review");
  assert.equal(reads, 3);
});

test("the pack tool reader fetches each published contract once and raw pack tools run at the pinned version with the skill tag", async () => {
  const requests: Array<{ url: string; body: Record<string, unknown> }> = [];
  const gateway = new CoachToolGateway({ baseUrl: "http://stride-gateway:8080", token: "fixture", versions: {} }, async (url, init) => {
    const body = JSON.parse(String(init?.body)) as Record<string, unknown>;
    requests.push({ url: String(url), body });
    if (String(url).endsWith("/internal/coach/tool-versions")) {
      return Response.json([{ tool_id: "get_daily_recovery", version: 1, description: "恢复日序列", access: "read", input_schema: { type: "object", properties: { dateFrom: { type: "string" } } } }]);
    }
    return Response.json({ call_id: "raw-call", tool_id: "get_daily_recovery", tool_version: 1, outcome: "empty", output_validation: "valid", output: [] });
  });
  const packGateway = gateway.packGateway();
  const pins = [{ tool_id: "get_daily_recovery", version: 1 }];
  const [first, second] = await Promise.all([packGateway.contracts(pins), packGateway.contracts(pins)]);
  assert.deepEqual(first, [
    { tool_id: "get_daily_recovery", version: 1, description: "恢复日序列", access: "read", input_schema: { type: "object", properties: { dateFrom: { type: "string" } } } },
  ]);
  assert.deepEqual(second, first);
  assert.equal(requests.filter((request) => request.url.endsWith("/internal/coach/tool-versions")).length, 1);

  const pack = new ActiveSkillPack(packSnapshot(), "b".repeat(64));
  await gateway.runForTurn(turn(athlete, "raw-turn"), () =>
    runWithSkillPack(pack, async () => {
      assert.deepEqual(await packGateway.call("get_daily_recovery", { dateFrom: "2026-11-29", dateTo: "2026-12-12" }), []);
    }),
  );
  const call = requests.find((request) => request.url.endsWith("/internal/coach/tool-calls"));
  assert.deepEqual(call?.body, {
    tool_id: "get_daily_recovery",
    tool_version: 1,
    skill_id: "run-review",
    skill_version: 2,
    context_ref: { user_id: athlete },
    turn_id: call?.body.turn_id,
    input: { dateFrom: "2026-11-29", dateTo: "2026-12-12" },
  });
  assert.deepEqual(pack.calls, [{ tool_id: "get_daily_recovery", tool_version: 1, call_id: "raw-call", outcome: "empty" }]);
});

test("a contract response that does not match the requested pins is refused", async () => {
  const gateway = new CoachToolGateway({ baseUrl: "http://stride-gateway:8080", token: "fixture", versions: {} }, async () =>
    Response.json([{ tool_id: "get_daily_recovery", version: 2, description: "其他版本", access: "read", input_schema: { type: "object" } }]),
  );
  await assert.rejects(
    gateway.packGateway().contracts([{ tool_id: "get_daily_recovery", version: 1 }]),
    /Gateway returned different tool contracts/,
  );
});

test("mismatched activity evidence is rejected before the skill can retain it or render a card", async () => {
  const gateway = new CoachToolGateway(
    { baseUrl: "http://stride-gateway:8080", token: "fixture", versions: {} },
    async (_url, init) => {
      const { tool_id, tool_version, input } = JSON.parse(String(init?.body));
      const row = gatewayActivityRow("label-a", input.labelId === "label-b" ? athlete : otherAthlete);
      const output = tool_id === "get_activity_details" ? { coach: row } : [row];
      return Response.json({ call_id: "wrong", tool_id, tool_version, outcome: "ok", output_validation: "valid", output });
    },
  );
  const pack = new ActiveSkillPack(packSnapshot(), "b".repeat(64));
  const provider = gateway.bindDataProvider({} as DataProvider);
  await gateway.runForTurn(turn(athlete, "mismatch"), () =>
    runWithSkillPack(pack, async () => {
      await assert.rejects(provider.getActivityDetail(athlete, "label-a"), /different activity/);
      await assert.rejects(provider.getActivityDetail(athlete, "label-b"), /different activity/);
      await assert.rejects(provider.getActivitySummariesByDateRange(athlete, "2026-12-06", "2026-12-06"), /another athlete/);
    }),
  );
  assert.equal(pack.calls.length, 3);
  assert.equal(pack.evidenceStatus("get_activity_details"), "failed");
  for (const call of pack.calls) {
    assert.equal(call.outcome, "failed");
    assert.equal(pack.outputOf(call), undefined);
    assert.equal(call.call_id, "wrong");
  }
});

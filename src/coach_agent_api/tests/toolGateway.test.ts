import assert from "node:assert/strict";
import test from "node:test";
import type { DataProvider } from "@stride/coach-agent";
import { CoachToolGateway } from "../src/coach/toolGateway.js";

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

import assert from "node:assert/strict";
import test from "node:test";
import type { Checkpoint, CheckpointMetadata } from "@stride/coach-agent";
import { MySqlSaver } from "../../src/persistence/checkpointer.js";

function checkpoint(messages: unknown[]): Checkpoint {
  return {
    v: 1,
    id: "0001",
    ts: "2026-08-19T00:00:00.000Z",
    channel_values: { messages },
    channel_versions: {},
    versions_seen: {},
  };
}

test("checkpoint metadata makes a completed turn receipt recoverable", async () => {
  let inserted: unknown[] = [];
  const pool = {
    async execute(_sql: string, values: unknown[]) {
      inserted = values;
      return [[], []];
    },
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) return [[]];
      return [
        [
          {
            checkpoint: inserted[5],
            metadata: inserted[6],
            type: inserted[4],
          },
        ],
      ];
    },
  } as never;
  const saver = new MySqlSaver(pool);
  const config = {
    configurable: { thread_id: "thread" },
    metadata: { client_turn_id: "turn", turn_fingerprint: "fingerprint" },
  };
  await saver.put(config, checkpoint([{ type: "ai", content: "done" }]), { source: "loop", step: 1, parents: {} } as CheckpointMetadata, {});
  assert.deepEqual(await saver.recoverTurn("thread", "turn"), {
    kind: "complete",
    receipt: {
      fingerprint: "fingerprint",
      response: { status: "completed", message: "done" },
    },
  });
  assert.deepEqual((inserted[6] as Buffer).toString("utf8").includes("turn_fingerprint"), true);
});

test("checkpoint metadata carries the turn's skill binding and hands it back on recovery", async () => {
  const binding = { version: "c".repeat(64), skills: [{ id: "run-review", version: 2 }] };
  let inserted: unknown[] = [];
  const pool = {
    async execute(_sql: string, values: unknown[]) {
      inserted = values;
      return [[], []];
    },
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) return [[]];
      return [[{ checkpoint: inserted[5], metadata: inserted[6], type: inserted[4] }]];
    },
  } as never;
  const saver = new MySqlSaver(pool);
  const config = {
    configurable: { thread_id: "thread" },
    metadata: { client_turn_id: "turn", turn_fingerprint: "fingerprint", skill_binding: binding },
  };
  await saver.put(config, checkpoint([{ type: "ai", content: "working", tool_calls: [{}] }]), { source: "loop", step: 1, parents: {} } as CheckpointMetadata, {});
  const stored = JSON.parse((inserted[6] as Buffer).toString("utf8"));
  assert.deepEqual(stored.skill_binding, binding);
  assert.deepEqual(await saver.recoverTurn("thread", "turn"), { kind: "incomplete", fingerprint: "fingerprint", binding });

  const unbound = new MySqlSaver({
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) return [[]];
      return [[{ checkpoint_id: "only", checkpoint: Buffer.from(JSON.stringify(checkpoint([]))), metadata: Buffer.from(JSON.stringify({ source: "loop", step: 1, parents: {}, client_turn_id: "turn", turn_fingerprint: "fingerprint", skill_binding: { version: "nope" } })), type: "json" }]];
    },
  } as never);
  assert.deepEqual(await unbound.recoverTurn("thread", "turn"), { kind: "incomplete", fingerprint: "fingerprint" });
});

test("an intermediate tagged checkpoint is recovered as incomplete", async () => {
  const pool = {
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) return [[]];
      return [
        [
          {
            checkpoint: Buffer.from(JSON.stringify(checkpoint([{ type: "ai", content: "thinking", tool_calls: [{}] }]))),
            metadata: Buffer.from(
              JSON.stringify({
                source: "loop",
                step: 1,
                parents: {},
                client_turn_id: "turn",
                turn_fingerprint: "fingerprint",
              }),
            ),
            type: "json",
          },
        ],
      ];
    },
  } as never;
  assert.deepEqual(await new MySqlSaver(pool).recoverTurn("thread", "turn"), {
    kind: "incomplete",
    fingerprint: "fingerprint",
  });
});

test("recovery does not mistake a prior turn assistant message for this turn", async () => {
  const prior = checkpoint([{ type: "ai", content: "old answer" }]);
  prior.id = "parent";
  const current = checkpoint([
    { type: "ai", content: "old answer" },
    { type: "human", content: "new question" },
  ]);
  current.id = "current";
  const taggedMetadata = Buffer.from(
    JSON.stringify({
      source: "input",
      step: 2,
      parents: {},
      client_turn_id: "new-turn",
      turn_fingerprint: "fingerprint",
    }),
  );
  const pool = {
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) return [[]];
      return [
        [
          {
            checkpoint_id: "current",
            parent_checkpoint_id: "parent",
            checkpoint: Buffer.from(JSON.stringify(current)),
            metadata: taggedMetadata,
            type: "json",
          },
          {
            checkpoint_id: "parent",
            parent_checkpoint_id: null,
            checkpoint: Buffer.from(JSON.stringify(prior)),
            metadata: Buffer.from(JSON.stringify({ source: "loop", step: 1, parents: {} })),
            type: "json",
          },
        ],
      ];
    },
  } as never;
  assert.deepEqual(await new MySqlSaver(pool).recoverTurn("thread", "new-turn"), { kind: "incomplete", fingerprint: "fingerprint" });
});

test("an interrupt checkpoint recovers the needs-input response", async () => {
  const current = checkpoint([{ type: "human", content: "question" }]);
  current.id = "current";
  const pool = {
    async query(sql: string) {
      if (sql.includes("checkpoint_writes")) {
        return [
          [
            {
              task_id: "task",
              channel: "__interrupt__",
              type: "json",
              blob_data: Buffer.from(JSON.stringify([{ value: { question: "Choose" } }])),
            },
          ],
        ];
      }
      return [
        [
          {
            checkpoint_id: "current",
            parent_checkpoint_id: null,
            checkpoint: Buffer.from(JSON.stringify(current)),
            metadata: Buffer.from(
              JSON.stringify({
                source: "loop",
                step: 1,
                parents: {},
                client_turn_id: "turn",
                turn_fingerprint: "fingerprint",
              }),
            ),
            type: "json",
          },
        ],
      ];
    },
  } as never;
  assert.deepEqual(await new MySqlSaver(pool).recoverTurn("thread", "turn"), {
    kind: "complete",
    receipt: {
      fingerprint: "fingerprint",
      response: { status: "needs_input", interrupt: { question: "Choose" } },
    },
  });
});

test("listThreadsForUser groups by thread prefix and returns first-user-message previews", async () => {
  const previewReads: string[] = [];
  const latest = checkpoint([
    { type: "human", content: '{"message":"最近状态怎么样？"}' },
    { type: "ai", content: "训练状态稳定。" },
  ]);
  const pool = {
    async query(sql: string, args: string[]) {
      // Group-by listing query (has GROUP BY / MAX(created_at)).
      if (sql.includes("GROUP BY thread_id")) {
        return [
          [
            { thread_id: "athlete-1:coach:session-2", updated_at: "2026-05-10T09:00:00+08:00" },
            { thread_id: "athlete-1:coach:Manual-strength-4bc80c96-0415-4bdc-bf17-83a919154594", updated_at: "2026-05-10T08:00:00+08:00" },
            { thread_id: "athlete-1:coach:session-1", updated_at: "2026-05-09T09:00:00+08:00" },
          ],
        ];
      }
      // Per-thread getTuple: return the latest checkpoint row.
      if (sql.includes("ORDER BY checkpoint_id DESC LIMIT 1")) {
        previewReads.push(args[0] ?? "");
        return [
          [
            {
              checkpoint_id: "latest",
              parent_checkpoint_id: null,
              checkpoint: Buffer.from(JSON.stringify(latest)),
              metadata: Buffer.from(JSON.stringify({ source: "loop", step: 1, parents: {} })),
              type: "json",
            },
          ],
        ];
      }
      return [[]];
    },
  } as never;
  const saver = new MySqlSaver(pool);
  assert.deepEqual(await saver.listThreadsForUser("athlete-1"), [
    { sessionId: "session-2", updatedAt: "2026-05-10T09:00:00+08:00", preview: "最近状态怎么样？" },
    { sessionId: "session-1", updatedAt: "2026-05-09T09:00:00+08:00", preview: "最近状态怎么样？" },
  ]);
  assert.deepEqual(previewReads, ["athlete-1:coach:session-2", "athlete-1:coach:session-1"]);
});

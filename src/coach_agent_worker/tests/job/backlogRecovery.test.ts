import assert from "node:assert/strict";
import test from "node:test";
import { reconcilePlanJobs } from "../../src/app/reconcile.js";
import { PlanJobDispatcher } from "../../src/job/dispatch.js";
import { PlanJobEnqueuer } from "../../src/job/enqueue.js";
import { ERROR_CODES, type Handler } from "../../src/job/errors.js";
import type { PlanJob, PlanJobMessage } from "../../src/job/model.js";
import { FakePlanJobStore, FakePublisher } from "./fakes.js";

const POLICY = { maxAttempts: 2, baseBackoffMs: 10_000, maxBackoffMs: 60_000 };
const WINDOW_MS = 900_000;
const JOB_MINUTES = 4;
const BACKLOG_SIZE = 6;
const NIGHT = new Date("2030-02-23T12:00:00.000Z");

const scopedInput = (week: number) =>
  JSON.stringify({
    request_id: `req-${week}`,
    master_plan_id: "937f592a-9354-4ee4-8a5c-5b2593511001",
    as_of: NIGHT.toISOString(),
    scope: {
      protocol: 1,
      kind: "block",
      origin: "scan",
      day: "2030-02-23",
      master_row_id: "row",
      master_revision: 3,
      start_week: week,
      end_week: week + 1,
      earliest_date: "2030-02-24",
      week_starts: ["2030-02-18", "2030-02-25"],
      targets: ["2030-02-18", "2030-02-25"],
      omittable: [],
    },
  });

function rowOf(store: FakePlanJobStore, jobId: string): PlanJob {
  const row = store.rows.get(jobId);
  assert.ok(row, `${jobId} must exist`);
  return row;
}

function messageOf(publisher: FakePublisher, index: number): PlanJobMessage {
  const message = publisher.work[index];
  assert.ok(message, `pointer ${index} must exist`);
  return message;
}

function queuedRolling(overrides: Partial<PlanJob> & { jobId: string; userId: string }): PlanJob {
  return FakePlanJobStore.fixture({
    jobType: "generate_rolling_block",
    inputJson: scopedInput(7),
    idempotencyKey: `rolling:${overrides.userId}:937f592a-9354-4ee4-8a5c-5b2593511001:7:20300223`,
    createdAt: NIGHT,
    updatedAt: NIGHT,
    ...overrides,
  });
}

function recordingDispatcher(store: FakePlanJobStore, publisher: FakePublisher, now: () => Date, executed: string[]) {
  const handler: Handler = async (job) => {
    executed.push(job.jobId);
    return { result: "ok" };
  };
  return new PlanJobDispatcher(store, new Map([["generate_rolling_block", handler]]), publisher, POLICY, { now });
}

async function serialBacklog(markerAvailable: boolean) {
  let clock = NIGHT;
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  if (!markerAvailable) store.markFailures = Number.POSITIVE_INFINITY;
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => clock,
    async () => {},
  );
  for (let index = 0; index < BACKLOG_SIZE; index += 1) {
    await enqueuer.enqueue(
      {
        jobType: "generate_rolling_block",
        userId: `user-${index}`,
        inputJson: scopedInput(7),
        idempotencyKey: `rolling:user-${index}:937f592a-9354-4ee4-8a5c-5b2593511001:7:20300223`,
      },
      300,
    );
  }
  const executed: string[] = [];
  const dispatcher = recordingDispatcher(store, publisher, () => clock, executed);
  const waitsBeforeStart: number[] = [];
  const closedPerSweep: number[] = [];
  for (const message of publisher.work) {
    clock = new Date(clock.getTime() + JOB_MINUTES * 60_000);
    waitsBeforeStart.push(clock.getTime() - NIGHT.getTime());
    const outcome = await reconcilePlanJobs({ store, staleRunningMs: WINDOW_MS }, clock);
    assert.equal(outcome.staleRunning, 0);
    closedPerSweep.push(outcome.unclaimed);
    await dispatcher.dispatch(message);
  }
  return { store, executed, waitsBeforeStart, closedPerSweep };
}

test("six-task serial backlog: requests waiting past the window all execute and none is closed", async () => {
  const { store, executed, waitsBeforeStart, closedPerSweep } = await serialBacklog(true);
  assert.ok(
    waitsBeforeStart.slice(-2).every((wait) => wait > WINDOW_MS),
    "the last two requests wait beyond the stale window",
  );
  assert.deepEqual(closedPerSweep, new Array(BACKLOG_SIZE).fill(0));
  assert.equal(executed.length, BACKLOG_SIZE);
  for (const row of store.rows.values()) {
    assert.equal(row.status, "done", `${row.jobId} must finish`);
    assert.equal(row.attempts, 1);
  }
});

test("even loss of all marker responses cannot close a backlog after publication began", async () => {
  const { store, executed, closedPerSweep } = await serialBacklog(false);
  assert.equal(executed.length, BACKLOG_SIZE);
  assert.deepEqual(closedPerSweep, new Array(BACKLOG_SIZE).fill(0));
  for (const row of store.rows.values()) assert.equal(row.status, "done");
});

test("outage recovery: published rows beyond the window execute, rows created without a pointer are closed", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  await store.create(queuedRolling({ jobId: "published", userId: "user-a" }));
  await store.create(queuedRolling({ jobId: "orphan", userId: "user-b" }));
  await store.create(queuedRolling({ jobId: "retry", userId: "user-c", idempotencyKey: "rolling:user-c:m:7:20300223:retry" }));
  await store.create(
    FakePlanJobStore.fixture({
      jobId: "legacy",
      userId: "user-d",
      jobType: "generate_rolling_block",
      inputJson: JSON.stringify({ request_id: "legacy" }),
      idempotencyKey: "rolling:user-d:m:7:20300223",
      createdAt: NIGHT,
      updatedAt: NIGHT,
    }),
  );
  await store.markPublished("published");

  const recovered = new Date(NIGHT.getTime() + 2 * 3_600_000);
  const outcome = await reconcilePlanJobs({ store, staleRunningMs: WINDOW_MS }, recovered);
  assert.deepEqual(outcome, { staleRunning: 0, unclaimed: 1 });
  const orphan = rowOf(store, "orphan");
  assert.equal(orphan.status, "failed");
  assert.equal(orphan.errorCode, ERROR_CODES.ROLLING_QUEUE_UNCLAIMED);
  for (const id of ["published", "retry", "legacy"]) {
    assert.equal(rowOf(store, id).status, "queued", `${id} must survive the sweep`);
  }

  const executed: string[] = [];
  const dispatcher = recordingDispatcher(store, publisher, () => recovered, executed);
  const pointer = (jobId: string, userId: string): PlanJobMessage => ({ jobId, userId });
  await dispatcher.dispatch(pointer("published", "user-a"));
  await dispatcher.dispatch(pointer("orphan", "user-b"));
  await dispatcher.dispatch(pointer("published", "user-a"));
  await dispatcher.dispatch(pointer("orphan", "user-b"));
  assert.deepEqual(executed, ["published"]);
  assert.equal(rowOf(store, "published").status, "done");
  assert.equal(rowOf(store, "orphan").status, "failed");
});

test("a pointer whose marker was lost still runs inside the window", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  store.markFailures = Number.POSITIVE_INFINITY;
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => NIGHT,
    async () => {},
  );
  const receipt = await enqueuer.enqueue(
    { jobType: "generate_rolling_block", userId: "user-a", inputJson: scopedInput(7), idempotencyKey: "rolling:user-a:m:7:20300223" },
    300,
  );
  assert.equal(receipt.published, true);
  assert.equal(rowOf(store, receipt.jobId).stage, "publishing");

  const executed: string[] = [];
  const dispatcher = recordingDispatcher(store, publisher, () => NIGHT, executed);
  const insideWindow = new Date(NIGHT.getTime() + WINDOW_MS - 60_000);
  assert.deepEqual(await reconcilePlanJobs({ store, staleRunningMs: WINDOW_MS }, insideWindow), { staleRunning: 0, unclaimed: 0 });
  await dispatcher.dispatch(messageOf(publisher, 0));
  assert.deepEqual(executed, [receipt.jobId]);
  assert.equal(rowOf(store, receipt.jobId).status, "done");
});

test("enqueue marks the row published only after the pointer is published", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  publisher.publishWork = async (message) => {
    assert.deepEqual(store.marks, [], "the marker is written after the publish");
    publisher.work.push(message);
  };
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => NIGHT,
    async () => {},
  );
  const request = {
    jobType: "generate_rolling_block" as const,
    userId: "user-a",
    inputJson: scopedInput(7),
    idempotencyKey: "rolling:user-a:m:7:20300223",
  };

  const receipt = await enqueuer.enqueue(request, 300);
  assert.deepEqual(store.marks, [receipt.jobId]);
  const marks = store.transitions.filter((entry) => entry.change.stage === "published");
  assert.equal(marks.length, 1);
  assert.equal(marks[0]?.change.from, "queued");
  assert.equal(marks[0]?.change.to, "queued");
  assert.equal(rowOf(store, receipt.jobId).status, "queued");

  const repeated = await enqueuer.enqueue(request, 300);
  assert.equal(repeated.published, false);
  assert.deepEqual(store.marks, [receipt.jobId]);
});

test("a failed marker write is retried and never fails the enqueue", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  store.markFailures = 2;
  const waits: number[] = [];
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => NIGHT,
    async (ms) => {
      waits.push(ms);
    },
  );
  const receipt = await enqueuer.enqueue(
    { jobType: "generate_rolling_block", userId: "user-a", inputJson: scopedInput(7), idempotencyKey: "rolling:user-a:m:7:20300223" },
    300,
  );
  assert.equal(receipt.published, true);
  assert.equal(rowOf(store, receipt.jobId).stage, "published");
  assert.equal(store.markAttempts, 3);
  assert.equal(waits.length, 2);
});

test("a marker that lost a claim race is left alone", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  store.markRace = true;
  const waits: number[] = [];
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => NIGHT,
    async (ms) => {
      waits.push(ms);
    },
  );
  const receipt = await enqueuer.enqueue(
    { jobType: "generate_rolling_block", userId: "user-a", inputJson: scopedInput(7), idempotencyKey: "rolling:user-a:m:7:20300223" },
    300,
  );
  assert.equal(receipt.published, true);
  assert.equal(store.markAttempts, 1);
  assert.equal(waits.length, 0);
  assert.equal(rowOf(store, receipt.jobId).status, "queued");
});

test("publish failure fail-closes the row without marking it", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  publisher.failPublish = true;
  const enqueuer = new PlanJobEnqueuer(
    store,
    publisher,
    () => NIGHT,
    async () => {},
  );
  await assert.rejects(
    enqueuer.enqueue({ jobType: "generate_rolling_block", userId: "user-a", inputJson: scopedInput(7), idempotencyKey: "rolling:user-a:m:7:20300223" }, 300),
    /publish failed/,
  );
  const failedJobId = [...store.rows.keys()][0];
  assert.ok(failedJobId);
  const row = rowOf(store, failedJobId);
  assert.equal(row.status, "failed");
  assert.equal(row.stage, "publishing");
  assert.equal(store.markAttempts, 0);
});

test("the unclaimed sweep keeps every row a claim, a retry, a backoff or a legacy request protects", async () => {
  const store = new FakePlanJobStore();
  await store.create(queuedRolling({ jobId: "closable", userId: "user-a" }));
  await store.create(queuedRolling({ jobId: "retry", userId: "user-b", idempotencyKey: "rolling:user-b:m:7:20300223:retry" }));
  await store.create(queuedRolling({ jobId: "backoff", userId: "user-c", attempts: 1, stage: "planning_phases" }));
  await store.create(queuedRolling({ jobId: "running", userId: "user-d", status: "running", attempts: 1 }));
  await store.create(
    FakePlanJobStore.fixture({
      jobId: "legacy",
      userId: "user-e",
      jobType: "generate_rolling_block",
      inputJson: JSON.stringify({ request_id: "legacy" }),
      createdAt: NIGHT,
      updatedAt: NIGHT,
    }),
  );
  await store.create(
    FakePlanJobStore.fixture({
      jobId: "foreign-type",
      userId: "user-f",
      jobType: "generate_master_plan",
      inputJson: scopedInput(7),
      createdAt: NIGHT,
      updatedAt: NIGHT,
    }),
  );
  await store.create(queuedRolling({ jobId: "recent", userId: "user-g", createdAt: new Date(NIGHT.getTime() + 3_600_000), updatedAt: NIGHT }));

  const outcome = await reconcilePlanJobs({ store, staleRunningMs: WINDOW_MS }, new Date(NIGHT.getTime() + WINDOW_MS + 60_000));
  assert.deepEqual(outcome, { staleRunning: 0, unclaimed: 1 });
  assert.equal(rowOf(store, "closable").errorCode, ERROR_CODES.ROLLING_QUEUE_UNCLAIMED);
  for (const id of ["retry", "backoff", "running", "legacy", "foreign-type", "recent"]) {
    assert.notEqual(rowOf(store, id).status, "failed", `${id} must survive`);
  }
});

test("the stale-running sweep and the unclaimed sweep share one window and keep their own error codes", async () => {
  const store = new FakePlanJobStore();
  await store.create(
    FakePlanJobStore.fixture({
      jobId: "stale",
      userId: "user-a",
      status: "running",
      attempts: 1,
      heartbeatAt: new Date(NIGHT.getTime() + 60_000),
      createdAt: NIGHT,
      updatedAt: NIGHT,
    }),
  );
  await store.create(queuedRolling({ jobId: "orphan", userId: "user-b" }));
  const now = new Date(NIGHT.getTime() + WINDOW_MS + 120_000);
  const outcome = await reconcilePlanJobs({ store, staleRunningMs: WINDOW_MS }, now);
  assert.deepEqual(outcome, { staleRunning: 1, unclaimed: 1 });
  assert.equal(rowOf(store, "stale").errorCode, ERROR_CODES.HEARTBEAT_TIMEOUT);
  assert.equal(rowOf(store, "orphan").errorCode, ERROR_CODES.ROLLING_QUEUE_UNCLAIMED);
});

test("S8 a lost broker confirmation neither fails a received pointer nor closes its backoff", async () => {
  for (const backoff of [false, true]) {
    const store = new FakePlanJobStore();
    const publisher = new FakePublisher();
    publisher.publishWork = async (message) => {
      publisher.work.push(message);
      if (backoff) {
        await store.transition(message.jobId, { from: "queued", to: "running", attemptsDelta: 1, heartbeatAt: NIGHT });
        await store.transition(message.jobId, { from: "running", to: "queued", errorCode: "retryable" });
      }
      throw new Error("channel closed");
    };
    const e = new PlanJobEnqueuer(
      store,
      publisher,
      () => NIGHT,
      async () => {},
    );
    const receipt = await e.enqueue(
      { jobType: "generate_rolling_block", userId: "user-a", inputJson: scopedInput(7), idempotencyKey: "rolling:user-a:m:7:20300223" },
      300,
    );
    const row = rowOf(store, receipt.jobId);
    assert.equal(row.status, "queued");
    assert.equal(row.attempts, backoff ? 1 : 0);
    assert.equal(row.errorCode, backoff ? "retryable" : null);
    assert.equal(publisher.work.length, 1);
  }
});

test("S8 re-request after a crash before send recovers the same job, once", async () => {
  const store = new FakePlanJobStore();
  const publisher = new FakePublisher();
  const job = queuedRolling({ jobId: "crashed", userId: "user-a", stage: "publishing", createdAt: NIGHT, updatedAt: NIGHT });
  await store.create(job);
  const e = new PlanJobEnqueuer(
    store,
    publisher,
    () => new Date(NIGHT.getTime() + WINDOW_MS + 1),
    async () => {},
  );
  const spec = { jobType: "generate_rolling_block" as const, userId: job.userId, inputJson: job.inputJson, idempotencyKey: job.idempotencyKey! };
  for (let i = 0; i < 2; i++) assert.equal((await e.enqueue(spec, 300)).jobId, job.jobId);
  assert.deepEqual(publisher.work, [{ jobId: job.jobId, userId: job.userId }]);
  assert.equal(store.rows.size, 1);
});

test("redelivered rolling duplicate cannot steal the active claim", async () => {
  const store = new FakePlanJobStore();
  const holder = queuedRolling({ jobId: "owner", userId: "user-a", status: "running", heartbeatAt: NIGHT, attempts: 1 });
  await store.create(holder);
  const calls: string[] = [];
  await recordingDispatcher(store, new FakePublisher(), () => NIGHT, calls).dispatch({ jobId: holder.jobId, userId: holder.userId }, true);
  assert.deepEqual(calls, []);
  assert.equal(rowOf(store, holder.jobId).attempts, 1);
});

test("scan interrupted before send recovers once across concurrent chat requests and never on a later day", async () => {
  for (const elapsed of [WINDOW_MS + 1, 86400000]) {
    const store = new FakePlanJobStore(),
      publisher = new FakePublisher();
    const original = queuedRolling({ jobId: "interrupted", userId: "user-a", stage: "publishing" });
    await store.create(original);
    const e = new PlanJobEnqueuer(
      store,
      publisher,
      () => new Date(NIGHT.getTime() + elapsed),
      async () => {},
    );
    const input = JSON.parse(original.inputJson);
    input.scope.origin = "chat";
    const request = { userId: original.userId, idempotencyKey: original.idempotencyKey!, inputJson: JSON.stringify(input), jobType: original.jobType };
    const receipts = await Promise.all([e.enqueue(request, 300), e.enqueue(request, 300)]);
    assert.ok(receipts.every((r) => r.jobId === original.jobId));
    assert.equal(publisher.work.length, elapsed > WINDOW_MS * 2 ? 0 : 1);
    assert.equal(rowOf(store, original.jobId).inputJson, original.inputJson);
  }
});

test("a late initial rejection cannot close a recovered publishing, published, claimed or backoff job", async () => {
  const { PublishRejectedError } = await import("../../src/job/ports.js");
  for (const stage of ["publishing", "published", "running", "backoff"]) {
    const store = new FakePlanJobStore(),
      publisher = new FakePublisher();
    const job = queuedRolling({ jobId: "initial", userId: "user-a" });
    const spec = { jobType: job.jobType, userId: job.userId, inputJson: job.inputJson, idempotencyKey: job.idempotencyKey! };
    let reject!: () => void;
    publisher.publishWork = () =>
      new Promise((_, fail) => {
        reject = () => fail(new PublishRejectedError("late"));
      });
    const old = new PlanJobEnqueuer(store, publisher, () => NIGHT).enqueue(spec, 300);
    await new Promise((r) => setImmediate(r));
    const jobId = [...store.rows.keys()][0]!;
    const next = new FakePublisher();
    let release!: () => void;
    if (stage === "publishing")
      next.publishWork = () =>
        new Promise<void>((r) => {
          release = r;
        });
    const resend = new PlanJobEnqueuer(store, next, () => new Date(+NIGHT + WINDOW_MS + 1)).enqueue(spec, 300);
    await new Promise((r) => setImmediate(r));
    const row = store.rows.get(jobId)!;
    if (stage === "running" || stage === "backoff") Object.assign(row, { status: stage === "running" ? "running" : "queued", attempts: 1, stage });
    assert.equal(row.stage, stage);
    reject();
    assert.equal((await old).jobId, row.jobId);
    assert.equal(store.rows.get(jobId)!.errorCode, null);
    assert.equal(store.rows.get(jobId)!.stage, stage);
    if (stage === "publishing") release();
    assert.equal((await resend).jobId, row.jobId);
  }
});

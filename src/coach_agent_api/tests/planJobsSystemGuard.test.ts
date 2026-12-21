import assert from "node:assert/strict";
import test from "node:test";
import type { PlanJob, PlanJobType } from "@stride/coach-agent-worker";
import { createApp } from "../src/app.js";
import type { PlanJobsService } from "../src/routes/planJobs.js";

interface EnqueueCall {
  userId: string;
  jobType: PlanJobType;
  inputJson: string;
  idempotencyKey?: string;
}

function recordingPlanJobs(): { service: PlanJobsService; enqueued: EnqueueCall[] } {
  const enqueued: EnqueueCall[] = [];
  return {
    enqueued,
    service: {
      async enqueue(input) {
        enqueued.push({ ...input });
        return { jobId: `job-${enqueued.length}`, estimatedDurationSeconds: 300 };
      },
      async get(userId) {
        const job: PlanJob = {
          jobId: "job-1",
          userId,
          jobType: "generate_adjustment",
          status: "queued",
          attempts: 0,
          stage: "",
          progressPct: 0,
          inputJson: "{}",
          resultJson: null,
          errorCode: null,
          errorMessage: null,
          idempotencyKey: null,
          heartbeatAt: null,
          createdAt: new Date(),
          updatedAt: new Date(),
          completedAt: null,
        };
        return job;
      },
    },
  };
}

function appFor(planJobs: PlanJobsService, isAdmin = false) {
  return createApp({
    jwtVerifier: { async verify() { return { userId: isAdmin ? "admin-1" : "athlete-1", isAdmin }; } },
    coachInvoker: {
      async invoke() {
        throw new Error("must not invoke coach");
      },
      async streamEvents() {
        throw new Error("must not stream");
      },
    },
    planJobs,
  });
}

const JSON_HEADERS = { authorization: "Bearer x", "content-type": "application/json" };
const ADJUST_REQUEST = { request_id: "adj-1", event_week_start: "2026-08-17", reason: "pace_unmet" };
const MASTER_REQUEST = {
  request_id: "req-1",
  requested_mode: "new_season",
  requested_modifiers: [],
  goals: [{ race_name: "西安马拉松", distance: "FM", race_date: "2026-10-18", target_time: "2:50:00", finish_only: false, priority: "A" }],
  availability: {
    weekly_run_days_max: 6,
    available_training_windows: [],
    unavailable_days: [],
    max_session_duration_min: 180,
    allows_double_sessions: true,
    preferred_long_run_day: "saturday",
    strength_sessions_per_week: 2,
    strength_available_days: ["monday", "thursday"],
  },
  injury_declarations: [],
  environment_constraints: [],
  travel_constraints: [],
  preferences: [],
  prohibited_arrangements: [],
  active_plan_action: "none",
  user_confirmations: {
    intake_complete: true,
    goals_confirmed: true,
    availability_confirmed: true,
    injury_history_confirmed: true,
    constraints_confirmed: true,
  },
};

const SYSTEM_REQUESTS: Array<[string, Record<string, unknown>]> = [
  ["generate_rolling_block", { request_id: "roll-1", master_plan_id: "11111111-2222-3333-4444-555555555555" }],
  ["generate_rolling_block", { request_id: "roll-1" }],
  ["generate_maintenance", { request_id: "keep-1", master_plan_id: "11111111-2222-3333-4444-555555555555" }],
];

const SURFACES: Array<[string, boolean]> = [
  ["/api/users/me/coach/plan-jobs", false],
  ["/api/admin/users/athlete-9/coach/plan-jobs", true],
];

test("system-originated job types are refused on both public enqueue surfaces", async () => {
  for (const [path, isAdmin] of SURFACES) {
    for (const [jobType, request] of SYSTEM_REQUESTS) {
      const { service, enqueued } = recordingPlanJobs();
      const response = await appFor(service, isAdmin).request(path, {
        method: "POST",
        headers: JSON_HEADERS,
        body: JSON.stringify({ job_type: jobType, request }),
      });
      assert.equal(response.status, 400, `${path} ${jobType}`);
      assert.deepEqual(await response.json(), { error: "invalid_job_type" });
      assert.equal(enqueued.length, 0);
    }
  }
});

test("a request that carries a frozen scope is refused before it reaches the queue", async () => {
  const scope = {
    protocol: 1,
    kind: "target_only",
    origin: "chat",
    day: "2030-02-23",
    master_row_id:"row",master_revision: 3,
    start_week: 9,
    end_week: 9,
    earliest_date: "2030-02-25",
    week_starts: ["2030-02-25"],
    targets: ["2030-02-25"],
    omittable: [],
  };
  for (const [path, isAdmin] of SURFACES) {
    for (const [jobType, request] of [
      ["generate_adjustment", { ...ADJUST_REQUEST, scope }],
      ["generate_master_plan", { ...MASTER_REQUEST, scope }],
    ] as Array<[string, Record<string, unknown>]>) {
      const { service, enqueued } = recordingPlanJobs();
      const response = await appFor(service, isAdmin).request(path, {
        method: "POST",
        headers: JSON_HEADERS,
        body: JSON.stringify({ job_type: jobType, request }),
      });
      assert.equal(response.status, 400, `${path} ${jobType} with scope`);
      assert.deepEqual(await response.json(), { error: "invalid_request" });
      assert.equal(enqueued.length, 0);
    }
  }
});

test("idempotency keys that squat a plan-system prefix are refused on both public enqueue surfaces", async () => {
  const squatted = [
    "pipeline:run:0:0:1",
    "PIPELINE-CHILD:run",
    "rolling:athlete-1:11111111-2222-3333-4444-555555555555:7:20300223",
    "rolling:target:athlete-1:11111111-2222-3333-4444-555555555555:3:20300302:20300223",
    "ＲＯＬＬＩＮＧ:athlete-1:7:20300223",
    "rolli\u0301ng:athlete-1",
    "adjust:athlete-1:2026-08-17:20260824",
    "maintenance:athlete-1:2026-08-17:20260824",
  ];
  for (const [path, isAdmin] of SURFACES) {
    for (const idempotencyKey of squatted) {
      const { service, enqueued } = recordingPlanJobs();
      const response = await appFor(service, isAdmin).request(path, {
        method: "POST",
        headers: JSON_HEADERS,
        body: JSON.stringify({ job_type: "generate_adjustment", request: ADJUST_REQUEST, idempotency_key: idempotencyKey }),
      });
      assert.equal(response.status, 400, `${path} key ${idempotencyKey}`);
      assert.deepEqual(await response.json(), { error: "invalid_idempotency_key" });
      assert.equal(enqueued.length, 0);
    }
  }
});

test("user-initiated job types with their own idempotency keys still enqueue", async () => {
  const { service, enqueued } = recordingPlanJobs();
  const app = appFor(service);
  const adjust = await app.request("/api/users/me/coach/plan-jobs", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify({ job_type: "generate_adjustment", request: ADJUST_REQUEST, idempotency_key: "adj-athlete-1-2026-08-24" }),
  });
  assert.equal(adjust.status, 201);
  const master = await app.request("/api/users/me/coach/plan-jobs", {
    method: "POST",
    headers: JSON_HEADERS,
    body: JSON.stringify({ job_type: "generate_master_plan", request: MASTER_REQUEST, idempotency_key: "master-athlete-1-season-2" }),
  });
  assert.equal(master.status, 201);
  assert.deepEqual(
    enqueued.map((call) => [call.userId, call.jobType, call.idempotencyKey]),
    [
      ["athlete-1", "generate_adjustment", "adj-athlete-1-2026-08-24"],
      ["athlete-1", "generate_master_plan", "master-athlete-1-season-2"],
    ],
  );
});

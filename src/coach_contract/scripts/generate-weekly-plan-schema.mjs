import { writeFileSync } from "node:fs";
import { z } from "zod/v4";
import { DISPLAY_PHASE_FOCUS, DisplayPhaseIdSchema, isTaperWeekRole, PHASE_DISPLAY_NAME } from "../dist/master_plan/displayPhases.js";
import { LoadRoleSchema, MasterPlanV3Schema } from "../dist/master_plan/policy.js";
import { MasterPlanSchema } from "../dist/master_plan/schemas.js";
import { WeeklyPlanSchema } from "../dist/weekly_plan/schema.js";
import { RunWorkoutLenientSchema, RunWorkoutSchema, StrengthWorkoutSchema } from "../dist/workout/schema.js";

// 全部对外契约 schema 的唯一生成入口：写入 Go api 包，由 verify 脚本防漂移。
// lenient 层供 Go 落库 seam 校验 LLM 直出的 workout_structure（master plan 深校验用）。
const outputs = [
  ["https://stride-running.cn/schemas/weekly-plan-v1.json", WeeklyPlanSchema, "weekly_plan_schema.json"],
  ["https://stride-running.cn/schemas/run-workout-v1.json", RunWorkoutSchema, "run-workout.schema.json"],
  ["https://stride-running.cn/schemas/run-workout-v1-lenient.json", RunWorkoutLenientSchema, "run-workout.lenient.schema.json", { io: "input" }],
  ["https://stride-running.cn/schemas/strength-workout-v1.json", StrengthWorkoutSchema, "strength-workout.schema.json"],
  // 政策包 v3（master_plan.content v3，#855）：落库格式对外可见面，防漂移。
  ["https://stride-running.cn/schemas/master-plan-v3.json", MasterPlanV3Schema, "master-plan-v3.schema.json"],
  // 内核直出的赛季计划快照（落库前的 v2 形状）：测评 SchemaCheck 校验 Artifact 用（devops#1055）。
  ["https://stride-running.cn/schemas/master-plan-snapshot.json", MasterPlanSchema, "master-plan-snapshot.schema.json"],
];

for (const [$id, schema, file, opts] of outputs) {
  const generated = z.toJSONSchema(schema, opts);
  const document = {
    $schema: generated.$schema,
    $id,
    ...Object.fromEntries(Object.entries(generated).filter(([key]) => key !== "$schema")),
  };
  writeFileSync(new URL(`../../go/internal/api/${file}`, import.meta.url), `${JSON.stringify(document, null, 2)}\n`);
}

const displayPhaseKeys = DisplayPhaseIdSchema.options;
const displayPhaseKeyWidth = Math.max(...displayPhaseKeys.map((id) => id.length)) + 4;
const displayPhaseLabels = displayPhaseKeys.map((id, order) => {
  const key = `${JSON.stringify(id)}:`.padEnd(displayPhaseKeyWidth);
  const name = JSON.stringify(PHASE_DISPLAY_NAME[id]);
  const focus = DISPLAY_PHASE_FOCUS[id];
  return `\t${key}{name: ${name}, order: ${order}${focus ? `, focus: ${JSON.stringify(focus)}` : ""}},`;
});
const loadRoleKeyWidth = Math.max(...LoadRoleSchema.options.map((role) => role.length)) + 4;
const displayTaperRoles = LoadRoleSchema.options.map((role) => `\t${`${JSON.stringify(role)}:`.padEnd(loadRoleKeyWidth)}${isTaperWeekRole(role)},`);
writeFileSync(
  new URL("../../go/internal/api/master_plan_display_phase_labels.go", import.meta.url),
  `package api\n\nvar displayPhaseLabels = map[string]displayPhaseLabel{\n${displayPhaseLabels.join("\n")}\n}\n\nvar displayTaperRoles = map[string]bool{\n${displayTaperRoles.join("\n")}\n}\n`,
);

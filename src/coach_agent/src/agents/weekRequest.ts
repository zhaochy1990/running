import type { BaseMessage } from "@langchain/core/messages";
import { mondayOnOrBefore } from "@stride/contract";

export type WeekTarget = "本周" | "下周";

export type WeekRequestMode = "generate" | "status" | "retry" | "carry_over";

export interface WeekRequestBinding {
  target: WeekTarget;
  day: string;
  weekStart: string;
  masterRowId?: string;
  masterId?: string;
  revision?: number;
  jobId?: string;
  ambiguous?: boolean;
}

export interface WeekRequestReply {
  message: string;
  job?: { job_id: string; week_start: string };
  binding?: WeekRequestBinding;
}

export type WeekRequestIntent = { kind: "generate"; target: WeekTarget } | { kind: "carry_over" } | { kind: "retry" } | { kind: "status"; target?: WeekTarget };

export type WeekJobCard = { $type: "weekly-plan-job"; data: { job_id: string; week_start: string } };

const WEEK_REQUEST_KEY = "weekRequest";
const WEEK_PREFIX = "(本|这|下一?)";
const WEEK_SUBJECT = `${WEEK_PREFIX}(?:周|星期)`;

const REFUSAL = /^(?:不要|别|不用|不需要|不建议)|如果|假如|要是|万一/;
const GENERATE = [
  new RegExp(`^(?:生成|安排|制定|排|出)(?:一下|一份|个)?${WEEK_SUBJECT}的?(?:训练)?(?:课表|计划|课程|安排|课)$`),
  new RegExp(`^(?:重新|再)生成${WEEK_SUBJECT}的?(?:训练)?(?:课表|计划|课程|安排|课)$`),
  new RegExp(`^${WEEK_SUBJECT}排(?:一下)?课$`),
];
const STATUS = [
  /^进度呢$/,
  new RegExp(`^${WEEK_SUBJECT}(?:的)?(?:课表|训练|排课)(?:生成了吗|排好了吗|好了吗|怎么样了)[？?]?$`),
  new RegExp(`^(?:我|那)?${WEEK_SUBJECT}(?:的)?(?:训练|课表|排课)?(?:怎么练|练什么)[？?]*$`),
];
const CARRY_OVER = [/^(?:嗯[，,])?目标没变[，,](?:你)?给我生成$/, /^按刚才那周生成$/];
const RETRY = [/^再试一次$/, /^同步好了[，,]?再生成$/];

function normalize(request: string): string {
  return request
    .replace(/\s/g, "")
    .replace(/^(?:教练[，,]?)?(?:请|麻烦)?(?:帮我|给我|为我|我想|我要)?/, "")
    .replace(/吧?[。！!]?$/, "");
}

function targetOf(prefix: string | undefined): WeekTarget {
  return prefix?.startsWith("下") === true ? "下周" : "本周";
}

export function weekRequestOf(request: string): WeekRequestIntent | undefined {
  const text = normalize(request);
  if (REFUSAL.test(text)) return undefined;
  for (const pattern of GENERATE) {
    const match = pattern.exec(text);
    if (match) return { kind: "generate", target: targetOf(match[1]) };
  }
  for (const pattern of STATUS) {
    const match = pattern.exec(text);
    if (match) return { kind: "status", ...(match[1] === undefined ? {} : { target: targetOf(match[1]) }) };
  }
  if (CARRY_OVER.some((pattern) => pattern.test(text))) return { kind: "carry_over" };
  if (RETRY.some((pattern) => pattern.test(text))) return { kind: "retry" };
  return undefined;
}

export function weekRequestOfMessage(message: BaseMessage): WeekRequestBinding | null {
  const kwargs = (message as { additional_kwargs?: Record<string, unknown> }).additional_kwargs;
  const binding = kwargs?.[WEEK_REQUEST_KEY];
  if (typeof binding !== "object" || binding === null) return null;
  const { target, day, weekStart, jobId, ambiguous, masterRowId, masterId, revision } = binding as Partial<WeekRequestBinding>;
  if ((target !== "本周" && target !== "下周") || typeof day !== "string" || typeof weekStart !== "string") return null;
  return {
    target,
    day,
    weekStart,
    ...(typeof masterRowId === "string" && typeof masterId === "string" && typeof revision === "number" ? { masterRowId, masterId, revision } : {}),
    ...(typeof jobId === "string" ? { jobId } : {}),
    ...(ambiguous === true ? { ambiguous: true } : {}),
  };
}

export function weekRequestKwargs(binding: WeekRequestBinding, card?: WeekJobCard): Record<string, unknown> {
  return { [WEEK_REQUEST_KEY]: binding, ...(card !== undefined ? { card } : {}) };
}

export function activeWeekRequestOf(messages: readonly BaseMessage[], today: string): WeekRequestBinding | null {
  const last = messages.length >= 2 ? messages[messages.length - 2] : undefined;
  if (last === undefined || last.getType() !== "ai") return null;
  const binding = weekRequestOfMessage(last);
  if (binding === null || binding.ambiguous === true) return null;
  return mondayOnOrBefore(binding.day) === mondayOnOrBefore(today) ? binding : null;
}

import assert from "node:assert/strict";
import test from "node:test";
import { AIMessage, type BaseMessage, HumanMessage, ToolMessage } from "@langchain/core/messages";
import { weekRouteOf } from "./orchestrator.js";
import { activeWeekRequestOf, weekRequestKwargs, weekRequestOf, weekRequestOfMessage } from "./weekRequest.js";

const DAY = "2030-01-12";
const NEXT_DAY = "2030-01-13";
const NEXT_WEEK = "2030-01-19";
const ASK = "请直接告诉我要生成哪一周的课表，例如「帮我生成下周的课表」。";
const BINDING = { target: "下周" as const, day: DAY, weekStart: "2030-01-14", jobId: "job-01" };
const CARD = { $type: "weekly-plan-job" as const, data: { job_id: "job-01", week_start: "2030-01-14" } };
const NEXT = { kind: "route", node: "next_week" } as const;
const CURRENT = { kind: "route", node: "current_week" } as const;

function turn(human: string, reply: string | Record<string, unknown>): BaseMessage[] {
  return [new HumanMessage(human), typeof reply === "string" ? new AIMessage(reply) : new AIMessage({ content: "reply", additional_kwargs: reply })];
}

function route(request: string, history: BaseMessage[], today = DAY) {
  return weekRouteOf(request, [...history, new HumanMessage(request)], today, (node) => node);
}

test("only explicit whole sentences request a schedule for a named week", () => {
  const generate: Array<[string, "本周" | "下周"]> = [
    ["帮我生成本周的课表", "本周"],
    ["本周排课", "本周"],
    ["请帮我安排这周训练计划", "本周"],
    ["帮我生成下周的课表", "下周"],
    ["重新生成下周的课表", "下周"],
    ["请帮我安排下周训练计划", "下周"],
    ["教练，帮我排一下下周的课吧。", "下周"],
    ["再 生成 下周 的 课表！", "下周"],
  ];
  for (const [text, target] of generate) assert.deepEqual(weekRequestOf(text), { kind: "generate", target }, text);

  const status: Array<[string, "本周" | "下周" | undefined]> = [
    ["下周课表生成了吗", "下周"],
    ["下周课表生成了吗？", "下周"],
    ["进度呢", undefined],
    ["我下周怎么练", "下周"],
    ["本周训练好了吗？", "本周"],
  ];
  for (const [text, target] of status) {
    assert.deepEqual(weekRequestOf(text), { kind: "status", ...(target === undefined ? {} : { target }) }, text);
  }

  for (const text of ["目标没变，给我生成", "嗯，目标没变，你给我生成", "按刚才那周生成"]) {
    assert.deepEqual(weekRequestOf(text), { kind: "carry_over" }, text);
  }
  for (const text of ["再试一次", "同步好了，再生成", "同步好了，再生成。"]) {
    assert.deepEqual(weekRequestOf(text), { kind: "retry" }, text);
  }
});

test("negations, hypotheses, adjustments, bare confirmations and other intents never request a schedule", () => {
  const silent = [
    "不要生成下周的课表",
    "别帮我生成本周的课表",
    "如果我让你生成呢",
    "假如让你生成下周的课表呢",
    "把下周三改休息",
    "下周三改成休息",
    "重新生成",
    "是",
    "好的",
    "帮我制定一份下赛季的全马训练计划",
    "明天跑什么？",
    "帮我看下这周的训练计划",
    "帮我把下周的课表删掉",
  ];
  for (const text of silent) assert.equal(weekRequestOf(text), undefined, text);
});

test("an explicit request always routes to its week; a status query routes only through a matching live binding", () => {
  const bound = turn("帮我生成下周的课表", weekRequestKwargs(BINDING, CARD));
  const answered = [...bound, ...turn("最近怎么样？", "还行")];
  assert.deepEqual(route("帮我生成本周的课表", bound), CURRENT);
  assert.deepEqual(route("重新生成下周的课表", []), NEXT);
  assert.deepEqual(route("进度呢", bound), NEXT);
  assert.deepEqual(route("下周课表生成了吗？", bound), NEXT);
  assert.equal(route("本周课表生成了吗？", bound), undefined, "another week falls back to the intent model");
  assert.equal(route("进度呢", answered), undefined, "a reply without a binding ends it");
  assert.equal(route("我下周怎么练", turn("最近怎么样？", "还行")), undefined);
  assert.equal(
    weekRouteOf("帮我生成下周的课表", [...bound, new HumanMessage("帮我生成下周的课表")], DAY, () => undefined),
    undefined,
  );
});

test("carry-over and retry need a live binding from the same Shanghai week and otherwise ask for an explicit week", () => {
  const live = turn("帮我生成下周的课表", weekRequestKwargs(BINDING));
  for (const text of ["目标没变，给我生成", "按刚才那周生成", "再试一次", "同步好了，再生成"]) {
    assert.deepEqual(route(text, live), NEXT, text);
    assert.deepEqual(route(text, []), { kind: "reply", message: ASK }, text);
    assert.deepEqual(route(text, live, NEXT_WEEK), { kind: "reply", message: `${ASK}上次排的是 2030-01-14 那一周。` }, text);
  }
  const switched = [...live, ...turn("最近恢复怎么样？", "恢复不错。")];
  assert.equal(route("再试一次", switched)?.kind, "reply", "a topic switch clears the binding");
  const tooLate = [...live, ...turn("进度呢", "还在排课"), ...turn("再试一次", "仍在进行")];
  assert.equal(route("再试一次", tooLate)?.kind, "reply", "only the latest reply may carry the binding");
});

test("the binding is read back from structured message metadata and kept by a bound status reply", () => {
  const kwargs = weekRequestKwargs(BINDING, CARD);
  assert.deepEqual(kwargs.card, CARD);
  const stored = new AIMessage({ content: "已提交", additional_kwargs: kwargs });
  assert.deepEqual(weekRequestOfMessage(stored), BINDING);
  assert.deepEqual(activeWeekRequestOf([stored, new HumanMessage("进度呢")], DAY), BINDING);
  assert.deepEqual(activeWeekRequestOf([stored, new HumanMessage("进度呢")], NEXT_DAY), BINDING);
  assert.equal(activeWeekRequestOf([stored, new HumanMessage("进度呢")], NEXT_WEEK), null, "a new week ends the carry-over");
  assert.equal(activeWeekRequestOf([new AIMessage("普通回复"), new HumanMessage("再试一次")], DAY), null);
  assert.equal(activeWeekRequestOf([stored], DAY), null, "a binding needs a following request");
  assert.equal(activeWeekRequestOf([stored, new ToolMessage({ content: "x", tool_call_id: "t" }), new HumanMessage("再试一次")], DAY), null);
  const malformed = new AIMessage({
    content: "x",
    additional_kwargs: { weekRequest: { target: "下个月", day: DAY, weekStart: "2030-01-14" } },
  });
  assert.equal(activeWeekRequestOf([malformed, new HumanMessage("再试一次")], DAY), null);
  const ambiguous = new AIMessage({ content: "x", additional_kwargs: weekRequestKwargs({ ...BINDING, ambiguous: true }) });
  assert.equal(activeWeekRequestOf([ambiguous, new HumanMessage("目标没变，给我生成")], DAY), null);
  assert.deepEqual(weekRequestOfMessage(ambiguous), { ...BINDING, ambiguous: true });
  assert.equal(weekRequestKwargs(BINDING).card, undefined, "a refused request stores its binding without a card");
  const restated = turn("进度呢", weekRequestKwargs(BINDING, CARD));
  assert.deepEqual(route("目标没变，给我生成", [...turn("帮我生成下周的课表", weekRequestKwargs(BINDING)), ...restated]), NEXT);
});

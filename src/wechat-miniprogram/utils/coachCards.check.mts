/**
 * coachCards.ts 自检：
 * `node --import ./utils/ts-resolve-hooks.mjs utils/coachCards.check.mts`。
 * 覆盖 信封→卡片视图（文案/路由/角标）、形状校验拒绝、历史自愈（信封/裸
 * JSON/普通文本）、流式 JSON 探测。
 */
import type { RaceStrategy } from '../services/race-strategy.ts';
import type { PlanJobPollResponse } from '../services/plan-jobs.ts';
import type { WeeklyPlanDetail } from '../types/plan.ts';
import { buildCoachCard, weeklyJobView, restoreCoachCard, looksLikeJsonText, parseLeakedRaceStrategyEnvelope } from './coachCards.ts';

function eq(actual: unknown, expected: unknown, what: string): void {
  const a = JSON.stringify(actual);
  const e = JSON.stringify(expected);
  if (a !== e) throw new Error(`${what}: got ${a}, want ${e}`);
}

// 与后端校验自洽的策略 fixture：42.195 km × 5:41/km ≈ 3:59:48。
const strategy: RaceStrategy = {
  race_name: '杭州马拉松',
  item_type: 'Marathon',
  target_finish_time: '3:59:59',
  summary: '前稳后渐进。',
  pace_segments: [
    { segment: '0–42.195 km', distance_km: 42.195, pace: '5:41/km', segment_time: '3:59:48', cumulative_time: '3:59:48', note: '全程匀速' },
  ],
  fueling_plan: [{ time_point: '赛前 30 分钟', content: '能量胶 1 支' }],
  course_tips: ['32km 爬坡提前降档'],
  weather_tips: ['穿背心+臂套'],
  basis_note: '近 90 天 L4 估计。',
};

const raceTarget = { kind: 'race', race_event_id: 30, item_type: 'Marathon' } as const;

// 信封 → 卡片视图：文案与路由由注册表产出
{
  const view = buildCoachCard({ $type: 'race-strategy', data: strategy }, raceTarget);
  if (!view) throw new Error('race-strategy card should build');
  eq(view.title, '比赛策略已生成', 'card title');
  eq(view.subtitle, '杭州马拉松 · 目标 3:59:59，含 1 段配速与补给计划', 'card subtitle');
  eq(view.badge, '初稿', 'card badge');
  eq(view.buttonText, '查看详情', 'card cta');
  eq(view.url, '/pages/race-center/strategy/strategy?id=30', 'card url');
  eq(view.data, strategy, 'card data');
  eq(view.icon, '/assets/icons/flag.svg', 'card icon');
}

// 普通会话使用产物所属赛事，即使当前会话目标开在另一场。
{
  const card = { $type: 'race-strategy', data: { ...strategy, race_event_id: 99 } };
  const view = buildCoachCard(card, undefined);
  eq(view?.url, '/pages/race-center/strategy/strategy?id=99', 'card url without target');
  eq(view?.raceId, 99, 'draft uses the same race id as the report');
  eq(buildCoachCard(card, raceTarget)?.raceId, 99, 'card event takes priority over session target');
  const legacy = buildCoachCard({ $type: 'race-strategy', data: strategy }, undefined);
  eq(legacy?.url, '', 'legacy strategy without race id does not jump to the calendar');
  eq(legacy?.inlineBody, true, 'legacy strategy without race id displays the full reply in chat');
}

{
  const content = '前稳后渐进。';
  for (const race_event_id of [undefined, 0, -1, 1.5, '99', Number.MAX_SAFE_INTEGER + 1]) {
    const restored = restoreCoachCard({ content, card: { $type: 'race-strategy', data: { ...strategy, race_event_id } } });
    eq(restored?.content, content, 'history keeps the strategy markdown');
    eq(restored?.card.inlineBody, true, 'history renders the strategy markdown inline');
    eq(restored?.card.buttonText, '', 'history without a valid event ID has no CTA');
    eq(restored?.card.url, '', 'history without a valid event ID cannot open a report');
    eq(restored?.card.raceId, undefined, 'history without a valid event ID cannot hand over a draft');
  }
  const identified = restoreCoachCard({ content, card: { $type: 'race-strategy', data: { ...strategy, race_event_id: 99 } } });
  eq(identified?.card.raceId, 99, 'history hands the draft to the card event');
  eq(identified?.card.url, '/pages/race-center/strategy/strategy?id=99', 'history opens the card event');
  eq(identified?.card.buttonText, '查看详情', 'history with an event ID has a CTA');
}

{
  const legacy = { ...strategy, race_event_id: 30, fueling_checklist: [{ item: '能量胶', count: 2, note: '配水' }] };
  const envelope = JSON.stringify({ disposition: 'return_direct', content: legacy });
  for (const content of [
    JSON.stringify(legacy),
    envelope,
    '```json\n' + envelope + '\n```',
    'Returning structured response: ' + envelope,
  ]) {
    const restored = restoreCoachCard({ content });
    eq(restored?.card.inlineBody, true, 'legacy JSON is rendered inline');
    eq(restored?.card.url, '', 'an ID in old raw JSON cannot open a report');
    eq(restored?.card.buttonText, '', 'recovered JSON has no CTA');
    for (const text of ['前稳后渐进', '分段配速', '5:41/km', '能量胶 1 支', '能量胶 ×2', '32km 爬坡提前降档', '穿背心+臂套', '近 90 天 L4 估计']) {
      eq(restored?.content.includes(text), true, 'legacy markdown contains ' + text);
    }
    eq(restored?.content.includes('race_event_id'), false, 'legacy markdown hides wire fields');
  }
  const invalid = { toString: null };
  const sparse = {
    race_name: '旧赛事',
    item_type: 'Marathon',
    target_finish_time: '3:59:59',
    pace_segments: [null, { pace: '5:41/km', segment_time: invalid, cumulative_time: invalid }],
    fueling_checklist: [{ item: invalid, count: 2, note: '配水' }],
  };
  const sparseBody = restoreCoachCard({ content: JSON.stringify(sparse) })?.content;
  eq(sparseBody?.includes('5:41/km'), true, 'legacy markdown keeps valid fields in a malformed row');
  eq(sparseBody?.includes('配水'), true, 'legacy markdown keeps checklist notes with malformed names');
  eq(sparseBody?.includes('本段'), false, 'legacy markdown omits malformed time fields');
  const withCard = restoreCoachCard({ content: envelope, card: { $type: 'race-strategy', data: strategy } });
  eq(withCard?.content.includes('分段配速'), true, 'a structured legacy card also formats leaked JSON');
  eq(restoreCoachCard({ content: '{"unrelated":true}' }), null, 'unrelated JSON falls back to the original message');
}

{
  const view = buildCoachCard({ $type: 'race-strategy-offer', data: {} }, undefined);
  eq(view?.buttonText, '生成比赛策略', 'offer starts generation');
  eq(view?.inlineBody, true, 'offer preserves the QA answer');
  eq(view?.url, '', 'offer stays in chat');
}

// 形状不对 / 未知类型 / 非 信封 → null（降级走 markdown 渲染器）
eq(buildCoachCard({ $type: 'race-strategy', data: { race_name: '缺字段' } }, raceTarget), null, 'invalid payload');
eq(buildCoachCard({ $type: 'weekly-plan', data: {} }, raceTarget), null, 'unregistered type');
eq(buildCoachCard(null, raceTarget), null, 'null card');
eq(buildCoachCard({}, raceTarget), null, 'missing $type');

// 自建课卡片（devops#587）：双 CTA（保存到X月X日 / 推送到手表），摘要即卡片
const customWorkoutCard = {
  save_token: '0d6b07d8-0b7e-4f6e-9f2a-2a6f0b3c9d11',
  date: '2026-10-20',
  name: '4km×3 组 + 400m×6 间歇',
  summary: '3 组 4km 巡航 + 6 个 400m 冲刺',
  total_distance_m: 14400,
  total_duration_s: null,
  estimated_dose: null,
  spec: {
    schema: 'run-workout/v1',
    name: '4km×3 组 + 400m×6 间歇',
    date: '2026-10-20',
    note: null,
    blocks: [
      { repeat: 3, steps: [{ step_kind: 'work', duration: { kind: 'distance_m', value: 4000 }, target: { kind: 'pace_s_km', low: 230, high: 240 }, note: null, hr_cap_bpm: null, rest: { kind: 'time_s', value: 180 } }] },
      { repeat: 6, steps: [{ step_kind: 'work', duration: { kind: 'distance_m', value: 400 }, target: { kind: 'pace_s_km', low: 205, high: 215 }, note: null, hr_cap_bpm: null, rest: { kind: 'time_s', value: 90 } }] },
    ],
  },
};
{
  const view = buildCoachCard({ $type: 'custom-workout', data: customWorkoutCard }, undefined);
  if (!view) throw new Error('custom-workout card should build');
  eq(view.type, 'custom-workout', 'custom-workout type');
  eq(view.title, '训练课已创建', 'custom-workout title');
  eq(view.subtitle, '10月20日 · 3 组 4km 巡航 + 6 个 400m 冲刺', 'custom-workout subtitle');
  eq(view.badge, '待保存', 'custom-workout badge');
  eq(view.buttonText, '保存到10月20日', 'custom-workout primary cta');
  eq(view.secondaryButtonText, '推送到手表', 'custom-workout secondary cta');
  eq(view.url, '', 'custom-workout action cta has no navigation');
  eq(view.inlineBody, false, 'custom-workout card replaces the duplicate body');
  eq(view.data, customWorkoutCard, 'custom-workout data');
  eq(view.metrics, undefined, 'custom-workout card omits redundant metric tiles');
  eq(
    view.notes,
    ['3组 × 4km @ 3\'50"–4\'00"/km（组休 3分钟）', '6组 × 400m @ 3\'25"–3\'35"/km（组休 1分30秒）'],
    'multi-segment workout displays segment breakdown',
  );
  const longWorkout = {
    ...customWorkoutCard,
    spec: {
      ...customWorkoutCard.spec,
      blocks: [
        ...customWorkoutCard.spec.blocks,
        ...customWorkoutCard.spec.blocks,
        ...customWorkoutCard.spec.blocks,
        { repeat: 2, steps: [
          { step_kind: 'rest', duration: { kind: 'time_s', value: 60 } },
          { step_kind: 'cooldown', duration: { kind: 'open' } },
        ] },
      ],
    },
  };
  for (const reissue of [false, true]) {
    const card = buildCoachCard({ $type: 'custom-workout', data: { ...longWorkout, reissue } }, undefined);
    eq(card?.notes?.length, 7, 'all blocks including duplicates');
    eq(card?.notes?.[6], '2组 × （休息：1分钟 + 放松：不定时长）', 'final block keeps step order');
  }
  const steadyWorkout = {
    ...customWorkoutCard,
    name: '14km 有氧跑',
    summary: '14 公里有氧跑',
    spec: {
      ...customWorkoutCard.spec,
      blocks: [
        {
          repeat: 1,
          steps: [{ step_kind: 'work', duration: { kind: 'distance_m', value: 14000 }, target: { kind: 'pace_s_km', low: 300, high: 310 }, note: null }],
        },
      ],
    },
  };
  const steadyView = buildCoachCard({ $type: 'custom-workout', data: steadyWorkout }, undefined);
  eq(steadyView?.notes, undefined, 'single-segment steady run omits segment notes');
  // 形状不对（缺 blocks / 坏日期 / 空 save_token）→ null 降级
  eq(buildCoachCard({ $type: 'custom-workout', data: { ...customWorkoutCard, spec: { ...customWorkoutCard.spec, blocks: [] } } }, undefined), null, 'custom-workout empty blocks rejected');
  eq(buildCoachCard({ $type: 'custom-workout', data: { ...customWorkoutCard, date: '10月20日' } }, undefined), null, 'custom-workout bad date rejected');
  eq(buildCoachCard({ $type: 'custom-workout', data: { ...customWorkoutCard, save_token: '' } }, undefined), null, 'custom-workout empty save_token rejected');
}

// reissue 卡（devops#698 D）：复用原 save_token 的改内容重发——标题/副标题
// 明示覆盖对象（原日期 · 原课名），CTA 仍是保存/推送双按钮，保存后角标走「已保存」
{
  const view = buildCoachCard({ $type: 'custom-workout', data: { ...customWorkoutCard, reissue: true } }, undefined);
  if (!view) throw new Error('reissue card should build');
  eq(view.title, '训练课已调整', 'reissue title');
  eq(view.subtitle, '将更新 10月20日 · 4km×3 组 + 400m×6 间歇', 'reissue subtitle names the overwritten row');
  eq(view.badge, '待保存', 'reissue badge');
  eq(view.buttonText, '保存到10月20日', 'reissue primary cta');
  eq(view.secondaryButtonText, '推送到手表', 'reissue keeps push cta');
  eq(view.data, { ...customWorkoutCard, reissue: true }, 'reissue keeps card data');
}

// workout-op 确认卡（devops#698 A）：删除/改期单 CTA、角标「待确认」、不可跳转
const workoutOpBase = {
  workout_id: 'c9f3a2e1-8b7d-4c5e-9a0f-1e2d3c4b5a69',
  date: '2026-10-23',
  name: '4km×3 组 + 400m×6 间歇',
  kind: 'run',
  summary: '3 组 4km 巡航',
};
{
  const del = buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'delete', pushed: false } }, undefined);
  if (!del) throw new Error('workout-op delete card should build');
  eq(del.type, 'workout-op', 'workout-op type');
  eq(del.icon, '/assets/icons/delete.svg', 'workout-op delete icon');
  eq(del.title, '删除训练课', 'workout-op delete title');
  eq(del.subtitle, '10月23日 · 4km×3 组 + 400m×6 间歇', 'workout-op delete subtitle');
  eq(del.badge, '待确认', 'workout-op delete badge');
  eq(del.buttonText, '确认删除', 'workout-op delete cta');
  eq(del.secondaryButtonText, '', 'workout-op has no secondary cta');
  eq(del.url, '', 'workout-op action cta has no navigation');
  // 卡片替代正文（10-23 用户拍板：确认卡信息自足，不再渲染教练文字确认）
  eq(del.inlineBody, false, 'workout-op replaces body text');
  eq(del.data, { ...workoutOpBase, op: 'delete', pushed: false }, 'workout-op keeps data for the handler');
  // pushed：删除副标题附「删除将同步移除手表副本」（软删 best-effort 清手表副本）
  const delPushed = buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'delete', pushed: true } }, undefined);
  eq(delPushed?.subtitle, '10月23日 · 4km×3 组 + 400m×6 间歇 · 删除将同步移除手表副本', 'workout-op delete pushed subtitle');
}
{
  const move = buildCoachCard(
    { $type: 'workout-op', data: { ...workoutOpBase, op: 'move', new_date: '2026-10-25', pushed: true } },
    undefined,
  );
  if (!move) throw new Error('workout-op move card should build');
  eq(move.icon, '/assets/icons/schedule.svg', 'workout-op move icon');
  eq(move.title, '训练课改期', 'workout-op move title');
  eq(move.subtitle, '10月23日 → 10月25日 · 4km×3 组 + 400m×6 间歇', 'workout-op move subtitle');
  eq(move.badge, '待确认', 'workout-op move badge');
  eq(move.buttonText, '确认改期', 'workout-op move cta');
  eq(move.inlineBody, false, 'workout-op move replaces body text');
}
// 形状不对：未知 op / 缺 workout_id / 坏 date / move 缺/坏 new_date / 缺 name → null 降级 markdown
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'rename' } }, undefined), null, 'workout-op unknown op rejected');
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'delete', workout_id: '' } }, undefined), null, 'workout-op empty workout_id rejected');
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'delete', date: '10月23日' } }, undefined), null, 'workout-op bad date rejected');
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'delete', name: '' } }, undefined), null, 'workout-op empty name rejected');
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'move' } }, undefined), null, 'workout-op move without new_date rejected');
eq(buildCoachCard({ $type: 'workout-op', data: { ...workoutOpBase, op: 'move', new_date: '10月25日' } }, undefined), null, 'workout-op move bad new_date rejected');

// 历史自愈：信封 JSON / 裸策略 JSON 捞回；普通文本与坏 JSON 不动
eq(parseLeakedRaceStrategyEnvelope(JSON.stringify({ disposition: 'return_direct', content: strategy })), { $type: 'race-strategy', data: strategy }, 'leaked envelope');
eq(parseLeakedRaceStrategyEnvelope(JSON.stringify(strategy)), { $type: 'race-strategy', data: strategy }, 'leaked bare strategy');
eq(parseLeakedRaceStrategyEnvelope('该赛事内容暂未调研，无法制定策略。'), null, 'plain prose untouched');
eq(parseLeakedRaceStrategyEnvelope('0–10 km 未完待续 {'), null, 'broken json untouched');
eq(parseLeakedRaceStrategyEnvelope(''), null, 'empty untouched');

// master-plan 卡片（#428）：摘要即卡片——正文摘要跟卡片同泡渲染，无跳转目标；
// data 只带渲染/定位需要的标量（时间轴与负荷投影走 markdown 正文）
const masterPlanCard = {
  goal: { race_name: '无锡马拉松', distance: 'FM', race_date: '2027-03-21', target_time: '3:30:00' },
  start_date: '2026-10-05',
  end_date: '2027-03-21',
  total_weeks: 24,
};
{
  const view = buildCoachCard({ $type: 'master-plan', data: masterPlanCard }, raceTarget);
  if (!view) throw new Error('master-plan card should build');
  eq(view.type, 'master-plan', 'master-plan type');
  eq(view.icon, '/assets/icons/calendar_month.svg', 'master-plan icon');
  eq(view.title, '赛季训练计划已生成', 'master-plan title');
  eq(view.subtitle, '无锡马拉松（全马） · 24 周备赛，目标 3:30:00', 'master-plan subtitle');
  eq(view.badge, '初稿', 'master-plan badge');
  eq(view.buttonText, '', 'master-plan cta empty without apply payload (#585 降级卡片)');
  eq(view.secondaryButtonText, '', 'master-plan secondary empty');
  eq(view.url, '', 'master-plan no navigation');
  eq(view.inlineBody, true, 'master-plan inline body');
  eq(view.data, masterPlanCard, 'master-plan data');
}
// #585：带 content+apply_token 的卡片出「应用」单 CTA（动作型，不走 url）
{
  const applicable = {
    ...masterPlanCard,
    apply_token: 'b34c6d7e-1111-4222-8333-444455556666',
    content: { goal: { goal_id: 'g1' }, phases: [], milestones: [], weeks: [] },
  };
  const withPayload = buildCoachCard({ $type: 'master-plan', data: applicable }, raceTarget);
  eq(withPayload?.buttonText, '应用', 'master-plan apply cta');
  eq(withPayload?.secondaryButtonText, '', 'master-plan no abandon cta (#585 draft 下线)');
  eq(withPayload?.url, '', 'master-plan action cta has no navigation');
  eq(withPayload?.data, applicable, 'master-plan keeps content+apply_token for the handler');
}
// #429 旧卡片（只带 plan_id）：draft 已下线，无 CTA
{
  const legacy = buildCoachCard({ $type: 'master-plan', data: { ...masterPlanCard, plan_id: 'plan-1' } }, raceTarget);
  eq(legacy?.buttonText, '', 'legacy card has no cta');
}
// 完赛为目标（无 target_time）：副标题不拼目标段
{
  const finishOnly = buildCoachCard(
    { $type: 'master-plan', data: { ...masterPlanCard, goal: { ...masterPlanCard.goal, target_time: '' } } },
    undefined,
  );
  eq(finishOnly?.subtitle, '无锡马拉松（全马） · 24 周备赛', 'master-plan subtitle without target');
}
// 形状不对 → null（降级 markdown）
eq(buildCoachCard({ $type: 'master-plan', data: { goal: { race_name: '缺字段' } } }, raceTarget), null, 'master-plan invalid payload');

// 训练计划创建表单卡（#1024 R2）：卡头文案由注册表产出，CTA 在组件内（空按钮）
{
  const form = {
    goal: { race_name: '无锡马拉松', distance: 'FM', race_date: '2027-03-22', target_time: '2:50:00' },
    availability: { weekly_days: ['tuesday', 'thursday', 'saturday'], preferred_long_run_day: 'saturday' },
    base: '',
    restriction: '',
  };
  const view = buildCoachCard({ $type: 'master-plan-form', data: form }, raceTarget);
  eq(view?.title, '你的下一程', 'master-plan-form title');
  eq(view?.subtitle, '无锡马拉松 · 全马 · 2027-03-22 · 目标 2:50:00 · 每周 3 练', 'master-plan-form subtitle');
  eq(view?.badge, '', 'master-plan-form badge（去待确认改为表单卡头内 badge）');
  eq(view?.buttonText, '', 'master-plan-form cta lives in the component');
  eq(view?.url, '', 'master-plan-form is not navigable');
  eq(view?.inlineBody, false, 'master-plan-form replaces body');
  eq(view?.data, form, 'master-plan-form data handed to the component');

  // 预填全空：给出确认提示而不是空摘要
  const blank = buildCoachCard(
    {
      $type: 'master-plan-form',
      data: {
        goal: { race_name: '', distance: 'HM', race_date: '', target_time: '' },
        availability: { weekly_days: [], preferred_long_run_day: null },
        base: '',
        restriction: '',
      },
    },
    undefined,
  );
  eq(blank?.subtitle, '按对话预填，请确认比赛与训练安排', 'master-plan-form blank subtitle');

  // 形状不对 → null（降级 markdown）
  eq(buildCoachCard({ $type: 'master-plan-form', data: { goal: { race_name: '缺项目' } } }, undefined), null, 'master-plan-form invalid payload');
}

// 流式 JSON 探测（呈现层占位）：裸 JSON / DeepSeek echo 前缀 / 正文含信封头
eq(looksLikeJsonText('{"disposition": "return_direct"'), true, 'json prefix detected');
eq(looksLikeJsonText('Returning structured response: {"disposition":"return_direct",…'), true, 'deepseek echo prefix detected');
eq(looksLikeJsonText('正'.repeat(130) + '"disposition"'), false, 'disposition beyond 120 chars not flagged');
eq(looksLikeJsonText('## 杭州马拉松 · 比赛策略'), false, 'markdown not flagged');
eq(looksLikeJsonText('  \n{"a": 1}'), true, 'leading whitespace json');

{
  const runReviewData = {
    schema_version: 1,
    activity: {
      label_id: '481762315784454443',
      name: '半马节奏测试',
      date: '2026-11-15',
      sport: '户外跑',
      distance_km: 21.46,
      duration_s: 6910,
      avg_pace_s_km: 321,
      avg_hr: 164,
      max_hr: 171,
      avg_cadence: 181,
      ascent_m: 23,
      stride_dose: 142,
    },
    segments: [
      { index: 1, label: '第1公里', distance_m: 1000, duration_s: 320, pace_s_km: 320, avg_hr: 155, kind: 'split' },
      { index: 2, label: '第2公里', distance_m: 1000, duration_s: 315, pace_s_km: 315, avg_hr: 162, kind: 'split' },
    ],
    segment_source: 'kilometer_splits',
    data_as_of: '2026-12-12',
    missing_notes: [],
    evidence: [{ tool_id: 'get_activity_details', version: 1, status: 'satisfied', call_id: 'call-1' }],
  };
  const view = buildCoachCard({ $type: 'run-review', data: runReviewData }, undefined);
  eq(view?.type, 'run-review', 'run-review type');
  eq(view?.url, '/pages/activity-detail/activity-detail?labelId=481762315784454443', 'run-review detail url');
  eq(view?.buttonText, '查看活动详情', 'run-review cta');
  eq(view?.inlineBody, true, 'run-review keeps inline markdown');
  eq(view?.charts?.length, 1, 'run-review includes segment chart');
  eq(buildCoachCard({ $type: 'run-review', data: { ...runReviewData, schema_version: 2 } }, undefined), null, 'unknown schema_version degrades');
  eq(buildCoachCard({ $type: 'run-review', data: { ...runReviewData, evidence: [] } }, undefined), null, 'empty evidence degrades');

  const statusData = {
    schema_version: 1,
    as_of: '2026-12-12',
    date_range: { from: '2026-11-04', to: '2026-11-17' },
    load: {
      available: true,
      data_through: '2026-11-16',
      unit: '分',
      latest: { date: '2026-11-16', acute_load: 68, chronic_load: 59, form: -9, load_ratio: 1.15, training_dose: 95 },
      series: [
        { date: '2026-11-15', training_dose: 142, acute_load: 72, chronic_load: 60, form: -12 },
        { date: '2026-11-16', training_dose: 0, acute_load: null, chronic_load: null, form: null },
        { date: '2026-11-17', training_dose: 45, acute_load: 68, chronic_load: 59, form: -9 },
      ],
    },
    recovery: {
      available: true,
      data_through: '2026-11-17',
      hrv_unit: 'ms',
      rhr_unit: 'bpm',
      hrv_baseline: { low: 45, high: 65, provider: 'coros', date: '2026-11-17' },
      latest: { date: '2026-11-17', hrv: 54, rhr: 48 },
      series: [
        { date: '2026-11-15', hrv: 52, rhr: 49 },
        { date: '2026-11-16', hrv: null, rhr: 49 },
        { date: '2026-11-17', hrv: 54, rhr: 48 },
      ],
    },
    coverage_note: '同步分析截止 2026-11-16',
    missing_notes: ['训练负荷序列中有 1 天缺测'],
    evidence: [{ tool_id: 'get_daily_training_load', version: 1, status: 'satisfied', call_id: 'call-load' }],
  };
  const statusView = buildCoachCard({ $type: 'training-status', data: statusData }, undefined);
  eq(statusView?.type, 'training-status', 'training-status type');
  eq(statusView?.url, '/pages/training-status/training-status', 'training-status url');
  eq(statusView?.charts?.length, 3, 'load + hrv + rhr charts');
  eq(statusView?.notes?.length, 2, 'coverage + missing notes');

  const composed = buildCoachCard(
    {
      $type: 'skill-pack-results',
      data: {
        packs: [
          { skill_id: 'training-recap', name: '训练小结', version: 2, digest: 'a'.repeat(64), path: ['training-recap'], outcome: 'ok', evidence: [] },
          {
            skill_id: 'run-review',
            name: '跑步复盘',
            version: 1,
            digest: 'b'.repeat(64),
            path: ['training-recap', 'run-review'],
            outcome: 'ok',
            card: { $type: 'run-review', data: runReviewData },
            evidence: [{ tool_id: 'get_activity_details', version: 1, status: 'satisfied', call_id: 'call-1' }],
          },
        ],
      },
    },
    undefined,
  );
  eq(composed?.type, 'skill-pack-results', 'composed card type');
  eq(composed?.subCards?.length, 1, 'composed card exposes verified child card');
}

console.log('coachCards.check passed');

const weeklyJob = { $type: 'weekly-plan-job', data: { job_id: 'job-42', week_start: '2026-12-14' } };
const weeklyCard = buildCoachCard(weeklyJob, undefined);
if (!weeklyCard) throw new Error('missing weekly card');
eq(weeklyCard.meta, '按当前训练计划整批排课', '明示整批排课');
eq(weeklyCard.subtitle, '12月14日 — 12月20日', '周课表日期');
eq(buildCoachCard({ ...weeklyJob, data: { ...weeklyJob.data, week_start: '2026-12-15' } }, undefined), null, '只接受周一');
eq(buildCoachCard({ ...weeklyJob, data: { ...weeklyJob.data, job_id: '../bad' } }, undefined), null, '拒绝异常任务标识');
const poll: PlanJobPollResponse = {
  job_id: 'job-42', job_type: 'generate_rolling_block', status: 'running', progress_pct: 75, stage: '', error_code: null, result_json: null,
};
eq(weeklyJobView(weeklyCard, poll).badge, '生成中 75%', '按实际进度刷新');
eq(weeklyJobView(weeklyCard, { ...poll, status: 'failed' }).badge, '未完成', '排课失败');
const done: PlanJobPollResponse = { ...poll, status: 'done', result_json: JSON.stringify({ master_plan_id: 'p' }) };
eq(weeklyJobView(weeklyCard, done).badge, '暂无课表', '完成但无课表');
const week = {
  status: 'active', week_name: '2026-12-14_12-20', master_plan_id: 'p', plan_id:'w', revision:2, content_version:2, date_from:'2026-12-14',date_to:'2026-12-20',
  content: { sessions: [{ date: '2026-12-15', kind: 'run', summary: '轻松跑 8 km',spec:{date:'2026-12-15',blocks:[{steps:[{}]}]} }, { date: '2026-12-14', kind: 'rest' }] },
} as WeeklyPlanDetail;
eq(weeklyJobView(weeklyCard, done, week).badge, '暂无课表', '旧回执不能认领课表');
eq(weeklyJobView(weeklyCard, done, { ...week, master_plan_id: 'new' }).badge, '暂无课表', '不串读新计划');
const rolling = (state: string, weekStart = '2026-12-14') => ({ ...poll, rolling: { master_plan_id: 'p', master_revision: 3, plan_id:'w',revision:2,scope_version:'rolling-scope/1', week_start: weekStart, state } });
eq(weeklyJobView(weeklyCard, rolling('pending')).badge, '生成中 75%', '待处理按进度刷新');
eq(weeklyJobView(weeklyCard, { ...rolling('pending'), status: 'queued', progress_pct: 0 }).badge, '排队中', '排队中');
eq(weeklyJobView(weeklyCard, { ...rolling('failed'), status: 'failed', error_code: 'rolling_evidence_missing' }).notes, ['训练负荷、分段或课程关联待核实，请向教练查询本次排课状态。'], '失败原因按稳定错误码提示');
eq(weeklyJobView(weeklyCard, { ...rolling('failed'), status: 'failed', error_code: 'rolling_fixed_session_conflict' }).notes, ['请在「训练」核对已有课程，调整冲突日期后再试。'], '固定课程冲突提示保留原课');
eq(weeklyJobView(weeklyCard, { ...rolling('failed'), status: 'failed', error_code: 'poison' }).notes, ['本次排课失败，请重新发送排课请求。'], '未知失败用通用提示');
eq(weeklyJobView(weeklyCard, { ...rolling('stale'), status: 'done' }).badge, '计划已更新', '计划变化不采用新季周');
eq(weeklyJobView(weeklyCard, { ...rolling('unverified'), status: 'done' }).badge, '待核实', '无法核实不报成功');
eq(weeklyJobView(weeklyCard, { ...rolling('available'), status: 'done' }, week).badge, '已有课表', '同季可用但非本任务生成');
eq(weeklyJobView(weeklyCard, { ...rolling('available'), status: 'done' }).badge, '暂无课表', '可用但周详情缺失');
eq(weeklyJobView(weeklyCard, { ...rolling('delivered'), status: 'done', result_json: null }, week).badge, '已排课', '已交付按原目标周与归链计划核对周详情');
eq(weeklyJobView(weeklyCard, { ...rolling('delivered'), status: 'done', result_json: null }, { ...week, master_plan_id: 'new' }).badge, '暂无课表', '绑定计划与周详情不一致不串读');
eq(weeklyJobView(weeklyCard, { ...rolling('delivered'), status: 'done', result_json: JSON.stringify({ master_plan_id: 'p' }) }, week).badge, '已排课', '已交付');
eq(weeklyJobView(weeklyCard, { ...rolling('delivered', '2026-12-21'), status: 'done', result_json: JSON.stringify({ master_plan_id: 'p' }) }, week).badge, '暂无课表', '不接受响应把目标换成其他周');
eq(weeklyJobView(weeklyCard, { ...done, result_json: JSON.stringify({ decision: 'no_op', delivery_unverified: true }) }, week).badge, '暂无课表', '未核实的完成不冒认');

eq(weeklyJobView(weeklyCard,{...rolling('delivered'),status:'done'},{...week,revision:3}).badge,'暂无课表','版本已变化');
eq(weeklyJobView(weeklyCard,{...rolling('available'),status:'failed'},week).badge,'已有课表','失败后独立核实已有课表');
eq(weeklyJobView(weeklyCard, rolling('stale')).badge, '计划已更新', '运行中换季');

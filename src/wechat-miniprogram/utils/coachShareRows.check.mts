/**
 * coachShareRows.ts 自检：
 * `node --import ./utils/ts-resolve-hooks.mjs utils/coachShareRows.check.mts`。
 * 覆盖 快照消息→阅读端视图模型：user 气泡 / assistant markdown / race-strategy
 * 静态摘要卡（替代正文）/ master-plan 卡头+inlineBody 正文 / 动作卡与未知信封
 * 降级 markdown / 原始 HTML inert。
 */
import { buildCoachShareMessages } from './coachShareRows.ts';
import type { CoachShareMessage } from '../services/coach.ts';

function eq(actual: unknown, expected: unknown, what: string): void {
  const a = JSON.stringify(actual);
  const e = JSON.stringify(expected);
  if (a !== e) throw new Error(`${what}: got ${a}, want ${e}`);
}

// 与 coachCards.check.mts 同口径的策略 fixture。
const strategy = {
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

const masterPlan = {
  goal: { race_name: '杭州马拉松', distance: 'FM', target_time: '3:59:59' },
  total_weeks: 8,
  content: { weeks: [] },
};

const messages: CoachShareMessage[] = [
  { role: 'user', content: '教练，我下月跑杭马。' },
  { role: 'assistant', content: '**目标** 3:59:59。' },
  { role: 'assistant', content: '## 杭州马拉松 · 比赛策略\n正文初稿', card: { $type: 'race-strategy', data: strategy } },
  { role: 'assistant', content: '# 赛季计划摘要', card: { $type: 'master-plan', data: masterPlan } },
  // 动作卡（待保存）：对只读者无意义 → 降级 markdown
  {
    role: 'assistant',
    content: '训练课已创建。',
    card: {
      $type: 'custom-workout',
      data: {
        save_token: 'tok',
        date: '2026-10-26',
        name: '轻松跑',
        summary: '6km',
        spec: { blocks: [{ kind: 'run', minutes: 36 }] },
      },
    },
  },
  // 未知信封 → 降级 markdown
  { role: 'assistant', content: '未知产物。', card: { $type: 'weekly-plan', data: {} } },
  // 原始 HTML 必须 inert
  { role: 'assistant', content: '<script>alert(1)</script>' },
];

const vms = buildCoachShareMessages(messages);

// user：纯文本气泡（wxml {{item.content}} 直渲原文），无 html 无卡片
eq(vms[0]?.role, 'user', 'msg0 role');
eq(vms[0]?.content, '教练，我下月跑杭马。', 'msg0 content');
eq(vms[0]?.html, '', 'msg0 html');
eq(vms[0]?.card, null, 'msg0 card');

// assistant markdown：html 渲染
eq(vms[1]?.html, '<p><strong>目标</strong> 3:59:59。</p>', 'msg1 html');

// race-strategy：静态摘要卡替代正文（html 清空），文案来自注册表
eq(vms[2]?.card?.title, '比赛策略已生成', 'msg2 card title');
eq(
  vms[2]?.card?.subtitle,
  '杭州马拉松 · 目标 3:59:59，含 1 段配速与补给计划',
  'msg2 card subtitle',
);
eq(vms[2]?.card?.inlineBody, false, 'msg2 inlineBody');
eq(vms[2]?.html, '', 'msg2 html suppressed');

// master-plan：卡头 + inlineBody 正文照常渲染
eq(vms[3]?.card?.title, '赛季训练计划已生成', 'msg3 card title');
eq(vms[3]?.card?.inlineBody, true, 'msg3 inlineBody');
eq(vms[3]?.html, '<h1>赛季计划摘要</h1>', 'msg3 html kept');

// custom-workout 动作卡 → 降级 markdown 气泡
eq(vms[4]?.card, null, 'msg4 card degraded');
eq(vms[4]?.html, '<p>训练课已创建。</p>', 'msg4 html');

// 未知信封 → 降级 markdown 气泡
eq(vms[5]?.card, null, 'msg5 card degraded');
eq(vms[5]?.html, '<p>未知产物。</p>', 'msg5 html');

// 原始 HTML inert
eq(vms[6]?.html, '<p>&lt;script&gt;alert(1)&lt;/script&gt;</p>', 'msg6 html escaped');

{
  const qaShare = buildCoachShareMessages([
    {
      role: 'assistant',
      content: '跑步复盘正文。',
      card: {
        $type: 'run-review',
        data: {
          schema_version: 1,
          activity: {
            label_id: 'A1',
            name: '轻松跑',
            date: '2026-11-15',
            sport: '户外跑',
            distance_km: 10,
            duration_s: 3600,
            avg_pace_s_km: 360,
            avg_hr: 145,
            max_hr: 155,
            avg_cadence: 180,
            ascent_m: 12,
            stride_dose: 60,
          },
          segments: [],
          segment_source: 'none',
          data_as_of: '2026-12-12',
          missing_notes: ['分段记录不足，仅展示整体活动指标'],
          evidence: [{ tool_id: 'get_activity_details', version: 1, status: 'satisfied', call_id: 'call-1' }],
        },
      },
    },
  ]);
  eq(qaShare[0]?.card?.type, 'run-review', 'share preserves readonly run-review card');
  eq(qaShare[0]?.card?.artifact.buttonText, '', 'share strips owner navigation CTA');
  eq(qaShare[0]?.card?.artifact.url, '', 'share strips owner url');
  eq(qaShare[0]?.html, '<p>跑步复盘正文。</p>', 'share keeps markdown conclusion');
}

console.log('coachShareRows.check: all assertions passed');

// 教练聊天分享阅读端视图模型（devops#718）—— 纯函数，配套 coachShareRows.check.mts
// 自检（`node --import ./utils/ts-resolve-hooks.mjs utils/coachShareRows.check.mts`）。
//
// 快照消息形态与 coach 页历史一致（user 纯文本 / assistant markdown / 卡片
// 信封），卡片按 utils/coachCards 注册表翻译成阅读端的静态摘要卡：
//   race-strategy → 静态摘要卡（icon/标题/摘要 + 引导文案）。#624 Q2 的
//     「查看详情」跳 #506 免登录页依赖快照三元组 user_id/race_id/version_id，
//     而 v1 服务端读取响应不投影三元组、version_id 生成期本就不存在（见
//     coach_agent_api routes/shares.ts extractStrategyRefs 注释「无版本则不
//     给 #506 跳转」），故阅读端按该口径降级为纯静态卡；
//   master-plan → 卡头 + inlineBody markdown 照常渲染（摘要即卡片）；
//   其余类型（custom-workout / workout-op 动作卡）/形状不符 → 降级为普通
//     markdown 气泡（注册表既有口径：动作型 CTA 对只读者无意义）。

import { buildCoachCard, type CoachCardView } from './coachCards';
import { markdownToHtml } from './markdown';
import type { CoachShareMessage } from '../services/coach';

export interface CoachShareCardVM {
  type: string;
  icon: string;
  title: string;
  subtitle: string;
  inlineBody: boolean;
  artifact: CoachCardView;
}

export interface CoachShareMessageVM {
  id: number;
  role: 'user' | 'assistant';
  content: string;
  html: string;
  card: CoachShareCardVM | null;
}

const SHARE_READONLY_TYPES = new Set(['race-strategy', 'master-plan', 'run-review', 'training-status', 'skill-pack-results']);

function stripCardActions(view: CoachCardView): CoachCardView {
  return {
    ...view,
    buttonText: '',
    secondaryButtonText: '',
    url: '',
    subCards: view.subCards ? view.subCards.map(stripCardActions) : undefined,
  };
}

export function buildCoachShareMessages(messages: CoachShareMessage[]): CoachShareMessageVM[] {
  return messages.map((message, index) => {
    if (message.role !== 'assistant') {
      return { id: index, role: 'user', content: message.content, html: '', card: null };
    }

    let card: CoachShareCardVM | null = null;
    if (message.card) {
      const view = buildCoachCard(message.card, undefined);
      if (view && SHARE_READONLY_TYPES.has(view.type)) {
        const inlineBody = view.type !== 'race-strategy' && view.inlineBody;
        card = {
          type: view.type,
          icon: view.icon,
          title: view.title,
          subtitle: view.subtitle,
          inlineBody,
          artifact: stripCardActions({ ...view, inlineBody }),
        };
      }
    }

    return {
      id: index,
      role: 'assistant',
      content: message.content,
      html: card && !card.inlineBody ? '' : markdownToHtml(message.content),
      card,
    };
  });
}

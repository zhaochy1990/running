# 教练结构化产物：`$type` 卡片契约与多渲染器架构

状态：已实现（race-strategy 首个接入，2026-10）。关联：#385 展示契约、#396 比赛策略 v2。

教练会话里有一类回复不是「文本」，而是**结构化产物**（比赛策略、赛季训练
计划、未来的 weekly-plan）。本文定义它们如何下发到客户端、渲染成卡片、
以及「草稿 → 查看 → 应用」的产品模式。

## 1. 双通道原则

SSE `done`（与同步响应）始终携带两条正交的通道：

```
done = { turn_id, status, message, card? }
```

| 通道 | 形态 | 职责 |
|---|---|---|
| `message` | string（markdown） | 永远存在：历史回看、旧版本客户端、无卡片时的降级渲染 |
| `card` | `{ $type, data }` 信封 | 可选：本轮产出的结构化产物（挂在回复消息上），客户端渲染通知卡片 |

任一端版本落后都不劣化：新后端 + 旧客户端 → 客户端读 `message`（完整
markdown 渲染）；旧后端 + 新客户端 → 没有 `card`，同样走 markdown 渲染器。

`card` 只出现在最终 `done` 事件，不参与逐 token 流式（`text_delta` 流的
始终是 `message` 文本）。

## 2. `$type` 与双端注册表

`$type` 是双端约定的渲染器 key（kebab-case），等于客户端注册表的入口：

| `$type` | 后端挂载（业务节点 `*Message` 工厂） | 前端注册表（小程序 `utils/coachCards.ts`） |
|---|---|---|
| `race-strategy` | `raceStrategyMessage` 挂 `additional_kwargs.card`，`data.race_event_id` 取自赛事页显式目标或聊天线程的最新赛事绑定 | 历史卡用消息信封中的赛事 ID 打开对应报告页。缺少有效 ID 时，在会话内保留可读策略并隐藏「查看详情」 |
| `race-strategy-offer` | 普通问答或策略节点处理策略查看问题时，按会话中的真实卡片和工具结果决定是否带入口卡 | 当前最新一条回复提供「生成比赛策略」，点击在原会话发送同名指令 |
| `master-plan` | `masterPlanCardMessage`（training 节点，#428/#429） | 图标/标题/角标「初稿」；摘要即卡片——markdown 摘要同泡渲染，无独立详情页；data 带 `plan_id` 时出「启用/放弃」双 CTA（#429） |
| `custom-workout`（devops#587） | `customWorkoutCardMessage`（custom_workout 节点） | 图标/「训练课已创建」/角标「待保存」；摘要即卡片（课表压缩文案 inlineBody）；双 CTA「保存到X月X日」（save_token 幂等 upsert）+「推送到手表」（未保存先保存再推）。时间制课 `total_distance_m` 由节点按契约⑨估算补齐（#838：easy 带中点、无校准 330s/km 兜底） |
| `master-plan-form`（#1024） | `training` 节点槽位补全（`agents/training/node.ts`）挂 `additional_kwargs.card` | 「你的下一程」**交互表单卡**（`components/master-plan-form-card`）预填比赛目标和训练安排。组件提交后，Coach 页组装请求并投递 plan-jobs。客户端生成进度、结果和失败卡，「修改目标」用已提交的请求回填表单。 |
| `run-review`（devops#1234） | QA 技能包声明 `output_cards: [run-review]`，由 `skills-runtime/artifacts.ts` 按本轮通过校验的 `get_activity_details` 证据组装（`schema_version: 1`），同时透出给 Admin 试跑 | `<coach-artifact>` + `<coach-card-shell>` + `<coach-chart>` 渲染活动指标、工作段/逐公里对比与缺测说明，CTA 打开活动详情；分享页只读无 CTA |
| `training-status`（devops#1234） | QA 技能包声明 `output_cards: [training-status]`，仅按本轮实际查询且通过校验的负荷/恢复/HRV 基线/同步覆盖组装（`schema_version: 1`），保留 `null` 缺测日，同时透出给 Admin 试跑 | `<coach-artifact>` + `<coach-card-shell>` + `<coach-chart>` 渲染负荷与恢复趋势图（离屏 canvas 快照避免 `<scroll-view>` 原生层穿透）、单位、截止日、缺测与空态，CTA 打开训练状态页；分享页只读无 CTA |
| `skill-pack-results`（devops#1231 / #1234） | QA 技能包节点：父包汇总多个子包时挂在最终回复的 `additional_kwargs.card`，同时附带子包已校验的 `run-review` / `training-status` 子卡 | `<coach-artifact>` 列出各执行包名称、版本、引用路径与证据数，并内嵌渲染子卡与子卡详情跳转；分享页只读无 CTA |
| `weekly-plan-job` | Coach 的 `current_week` 和 `next_week` 节点仅在核实滚动任务后返回 `data: { job_id, week_start }`，日期为上海时区目标周的周一 | 在原对话点击「查看排课进度」调用 `GET /api/users/me/coach/plan-jobs/{job_id}`。完成后按周一读取已保存的周课，校验归属计划、周次和激活状态，再展示每日摘要。分享页仅展示正文。 |

**信封随消息持久化**：业务节点把 `{$type, data}` 挂在产生它的回复消息自身
（`additional_kwargs.card`），随 checkpoint（MySQL）落库。coach_agent_api 的
done 投影（`toPublicResponse`）与历史投影（`toPublicHistory`）都经
`cardFromMessage` 按消息读取。按消息投影天然只属于产生它的那一轮——不需要
「state channel 每轮清零 + intent 命中」的双门槛；历史接口按行带出信封，
重开会话恢复全部卡片（多策略会话逐张保真）；崩溃恢复（`recoverTurn` 只回放
messages）也自动带出卡片。

## 3. 草稿 → 查看 → 应用（落库语义）

生成**不落库**；落库由用户显式「应用」触发：

1. 教练生成 → `done.card = { $type: "race-strategy", data }` → 聊天气泡出
   通知卡片（标题/副标题/角标「初稿」/CTA「查看详情」）。普通问答误接到明确的生成
   请求时可在同一轮转交策略节点。普通聊天可重新选赛，已明确组别时搜索候选按组别筛选。
   缺少赛事、组别或目标成绩时，在当前会话追问。
2. 卡片 tap → 产物经 storage 交接（`setPendingStrategyDraft`，navigateTo
   query 带不动大 JSON，沿用 `setPendingCoachContext` 模式）→ 目标页进
   **草稿模式**：本地渲染（编辑可用），底部「应用并保存」。
3. 应用 = 用户 PUT 端点落库（race-strategy 走 `PUT /api/users/me/race-strategies/:race_id`），
   转已保存态。不应用离开 = 放弃初稿（可重新生成）。

动机：重复生成不再静默覆盖用户在报告页的手动编辑；对齐 master-plan 既有的
draft → 审阅 → activate 产品模式。Go 内部写入端点（`POST /api/users/:user_id/race-strategies`，
X-Internal-Token）保留但当前无调用方。

race-strategy 的落库语义（v3 起多版本）：同一 (user, race) 按
`content.target_finish_time` 分版（2:55 一版、2:50 一版），应用/编辑只覆盖
该目标的版本，报告页 pills 切换、`DELETE ?target=` 删版；目标成绩只来自
用户本人的表达——race_strategy 子代理不查能力数据、不代选目标、内容不含
能力分析（详见 RACE_STRATEGY_PROMPT）。

## 4. 防御性信封解析（根因修复）

弱模型偶发不走 ToolStrategy 伪工具调用、把 `{ disposition: "return_direct",
content: {...} }` 信封 JSON 当正文文本输出（2026-09 在 deepseekv4flash 上
观察到原始 JSON 直接打进聊天气泡）。三层防御：

- **后端节点**（`coach_agent/src/agents/race_strategy/render.ts`
  `parseRaceStrategyFromText`）：透传分支对「形似 JSON」的正文（裸 `{`
  开头或 ```json 围栏）做 safeParse（信封/裸对象双口径），命中则捞回成
  正常路径——渲染 markdown 替换正文 + 填 channel，并 log warn（监控
  信号：模型没守格式）。
- **前端流式占位**（`pages/coach/coach.ts`）：旧后端流出 JSON 正文时，
  呈现层换成「正在整理比赛策略…」（原始累积与呈现分离）。
- **历史自愈**（`utils/coachCards.ts` `restoreCoachCard`）：重开会话时把历史 JSON
  渲染为可读策略，不提供报告页入口。历史卡的赛事绑定只取自消息信封，
  切换当前会话赛事后仍沿用原消息绑定（devops#1096）。

master-plan 卡片（#428）与此同标准：卡片轮正文由 training 节点确定性渲染
（kernel 结构化输出 → markdown，不经任何模型改写），信封不存在「模型把
JSON 当正文」的泄漏路径；客户端侧的形状校验降级（信封不认识/形状不对 →
markdown）与流式 JSON 探测同样覆盖它。

master-plan 的动作闭环（#429）：training 节点生成成功后经
`persistDraft`（coach_agent_api 注入的 Go internal draft sink，fail-soft）
把计划落成 Go 侧 draft——绑定当前激活 race goal、`masterPlanToDraftContent`
补确定性 id（与 plan-job worker 同一变换）；落库成功卡片 data 带
`plan_id`，小程序「启用」走用户端点
`POST /api/users/:uid/master-plan/drafts/:plan_id/activate`（底座事务内归档
旧 active、单人单 active；已有 active 时前端先弹替换确认），「放弃」走
`.../abandon`。落库失败/无 race goal 的卡片不带 `plan_id`，降级为纯展示
（旧历史卡片同理）；动作终态（已启用/已放弃/已失效）只回写本地消息角标，
不回改 checkpoint 历史。

## 5. 扩展指南：新增一种产物卡片

以 weekly-plan 为例。

**后端 3 步**（参考 race-strategy 全链路）：

1. 契约：`coach_contract/src/<domain>/schema.ts` 定义 `XxxSchema`（zod，
   含业务自洽性 superRefine）+ `XxxDirectResponseSchema` 信封；客户端在
   小程序 `services/` 手工镜像 interface（仓内惯例）。
2. 业务节点：仿 `agents/race_strategy/node.ts`——内层 agent 用
   `ToolStrategy.fromSchema` 结构化输出，节点把产物渲染 markdown 进
   `message`（历史/降级用），`*Message` 工厂同时把 `{$type, data}` 信封挂
   到消息 `additional_kwargs.card`（done 与历史投影都从消息读，见第 2 节）。
   **不要**用 `masterPlanPassthrough` 的 `JSON.stringify` 直出路线（那正是
   把原始 JSON 打进气泡的源头）。
3. 投影：无需注册——coach_agent_api 按消息上的信封统一投影（done +
   历史，`cardFromMessage`），openapi 复用 `CardEnvelope` 组件。落库端点
   按需（有专属页面编辑才需要，见第 3 节语义）。

**前端 2 步**：

1. 注册表：`utils/coachCards.ts` 的 `buildCoachCard` 加 `$type` 分支
   （形状校验 + 文案/路由），`coachCards.check.mts` 补用例；页面 wxml
   的卡片分支天然复用（组件是类型无关的壳）。
2. 目标页草稿态：storage 交接函数（仿 `setPendingStrategyDraft`）+
   页面 draft 分支（本地渲染 + 底部应用按钮）。

## 6. 已知限制

- 历史保真已落地（信封随消息落 checkpoint，2026-10）：卡片功能上线**前**的
  旧会话仍只有文本（markdown 渲染或 JSON 泄漏自愈），不追溯转换。
- 聊天页卡片是通知型轻卡；完整视图永远在专属页面（报告页/计划页）。
- Web 端（`frontend/`）未接入（其 chat 类型仍镜像废弃的 Python 契约）。

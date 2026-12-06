# Frontend (STRIDE Dashboard) + API 路由清单

**何时读**：改 `frontend/`、加 API 路由、或调 SPA / FastAPI 接合处时必读。

## 一句话

React + Vite + TypeScript SPA 在 `frontend/`。Light theme，monospace-heavy。共享 sidebar navigation 用 `AppLayout`。

> **当前部署**：前端是**静态容器 `stride-web`**（无 Node/Hono BFF）。Caddy 是唯一流量入口：
> `stride-running.cn` → 前端容器（静态 SPA），`api.stride-running.cn` → 各后端
> （Go/Python/auth）。页面仍 CSR，token 模型不变。SPA 的 API origin 由构建期
> `VITE_API_BASE_URL` 烘焙（`src/lib/apiRouting.ts`）；浏览器跨域直连 `api.stride-running.cn`，
> 网关需对 `https://stride-running.cn` 放行 CORS。`stride-app` 现在是 API-only，以下
> FastAPI+SPA 说明只保留为历史 fallback。

## Pages

| Route | Component | 说明 |
|-------|-----------|------|
| `/` | `WeekLayout` | 主视图 —— 侧栏列周，主区 plan/activities/feedback tabs |
| `/week/:folder` | `WeekLayout` | 指定周视图 |
| `/activity/:id` | `ActivityDetailPage` | 活动详情 —— metrics / HR/pace charts / zones / segment / sport_note |
| `/health` | `HealthPage` | Fatigue / HRV / RHR / 训练负荷 趋势（recharts） |
| `/plan` | `TrainingPlanPage` | 当前赛季训练计划；一次统一请求，支持 Markdown 与结构化展示 |
| `/coach` | `CoachChatPage` | 日常 Coach 问答；两栏布局，固定 `web-default` 长期会话 |
| `/coach/week/:folder/adjust` | `WeeklyPlanAdjustPage` | 本周课表调整与整单 Diff Review；三栏布局 |
| `/coach/master/:planId/adjust` | `MasterPlanAdjustPage` | 赛季训练计划调整与整单 Diff Review；三栏布局 |
| `/login` | `LoginPage` | Auth（Entra ID / MSAL） |

## 微信小程序配速计算器

计算成功后，「保存到训练日历」在「收藏」「分享」「生成配速卡」下方单独占一行。确认窗口可选择比赛日期，默认为上海时间的今天。分段计算按用户规划的距离逐段创建跑步步段，快速计算创建一个步段。确认窗口每段展示「距离 / 目标配速 / 分段配速」，目标配速沿用计算原值。分段配速默认围绕目标配速各偏差 3 秒/公里，仅可编辑偏差秒数。输入下方实时显示保存和推送使用的区间，最快配速最小为 1 秒/公里。

游客可先编辑。提交时登录，回到确认窗口后会保留已选日期和配速明细。

恢复旧草稿时，非对称区间按目标配速换算为覆盖原区间的对称范围，并提示用户核对。已保存的旧课继续显示原区间。

「确认保存」通过 `POST /api/users/me/custom-workouts` 把一节 `run-workout/v1` 自建跑步课写到所选日期。「推送到手表」先保存，再用该课的 ID 推送到同一天。绑表成功后回到原确认窗口并继续推送同一节课。推送请求失败且查到已有推送记录时，窗口提示在手表上核对日期。窗口保留已保存状态并允许重试。

新建课的名称带短标识，供手表端按日期和名称识别同一节课，避免覆盖当天的另一节配速计划跑。

## API Layer (`src/stride_server/`)

生产中的 `stride-app` 只服务 REST API；本地 Python backend 入口仍是 `stride_server.main:app`（跑 `uvicorn stride_server.main:app`）。以下是其三个包的组成；其旧 SPA 静态挂载不再是生产前端路径：

- **`stride_core/`** —— 共享数据层：DB schema、models、analyze/export helpers、`DataSource` protocol (`stride_core/source.py`)。source-agnostic —— 不 import `coros_sync`。
- **`coros_sync/`** —— COROS-specific adapter + CLI。`coros_sync/adapter.py::CorosDataSource` 实现 `DataSource`。
- **`stride_server/`** —— FastAPI 路由分在 `routes/{users,activities,weeks,sync,training_plan,health}.py`。路由通过 `Depends(get_source)` 访问 sync adapter —— 永远不直接 import `coros_sync`。组合发生在 `stride_server/main.py`（`create_app(CorosDataSource())`），一次。

## Key endpoints

- `GET /api/admin/points/redemptions`（Go / MySQL）默认返回后台可见的兑换订单，按待发货、待支付、已发货、已取消排列。同一状态按下单时间倒序，时间相同时按订单 ID 倒序。传 `deleted=true` 只查已删除订单，响应带 `"deleted": true`。传 `status` 可筛选单一状态。用相同的筛选条件将返回的 `next_cursor` 传入下一页的 `cursor`。翻页期间如有订单状态变化，刷新列表可以重新读取当前顺序。
- `DELETE /api/admin/points/redemptions/{id}` 将已发货或已取消订单移到后台「已删除」，`POST /api/admin/points/redemptions/{id}/restore` 将其恢复到常规列表。两个操作都要求管理员身份，成功或重复提交返回 `204`。待发货和待支付订单返回 `409 redemption_deletion_not_allowed`，订单不存在返回 `404 redemption_not_found`。订单状态、客户兑换记录、积分、库存、支付和运单数据均保留。
- `GET /api/users` —— list user profiles (`routes/users.py`)
- `GET /api/{user}/activities` —— 分页活动列表 + 过滤 (`routes/activities.py`)
- `GET /api/{user}/activities/{id}` —— 活动详情（`segments` 为设备圈、训练组或动作组，`kilometer_splits` 为整场逐公里数据，另含 zones 和可选 timeseries）
- `POST /api/{user}/activities/{id}/resync` —— 从 COROS 重拉单个活动（拿更新的 feedback）
- `GET /api/{user}/weeks` / `GET /api/{user}/weeks/{week_name}`（Go `cmd/api`）—— training-week summary/detail；详情使用规范化 `week_name`
- `GET /api/{user}/plan/weeks` / `GET /api/{user}/plan/weeks/{week_name}`（Go `cmd/api`）—— active 本周课表元数据列表与详情；新接口以规范化周名称替代 legacy folder
- `GET /api/users/{user_id}/master-plan/current` —— Go/MySQL 按用户统一返回当前赛季训练计划；Web 从登录 JWT 的 `sub` 构造 `user_id`。普通用户只能读取自己的 `user_id`，admin JWT 和 internal token 可跨用户读取；`/api/users/me/master-plan/current` 仅作为后端兼容别名保留。`content_version=1` 的 `plan` 是 Markdown 且 `revision=null`，`content_version=2` 的 `plan` 是结构化内容且 `revision>=1`。只有 404 表示尚无计划；其他失败由 Web 显示读取错误。
- `POST /api/users/{user_id}/master-plan`（Go `cmd/api`）—— 将校验通过的 structured Master Plan 应用到目标用户，仅 admin JWT（TierAdmin）可调用，TierUser / internal token 均 `403`。替换激活计划必须带 `replace_existing: true` 以及确认过的 `expected_active_plan_id` + `expected_active_revision`，服务端在同一事务内归档旧行、插入 revision 1 新行并物化首批周课；未带则 `409 master_plan_exists`，确认身份变化返回 `409 master_plan_changed`（含首批周无法安全合并的 `initial_week_conflict`）。请求 `content` 须满足结构化计划契约（`goal.goal_id` 为 UUID，且 phases/weeks/milestones 等结构合法，否则 `422 invalid_content`）。含 `weekly_docs` 的生成候选必须与 `candidate_job_id` 指向的本人已完成任务产物逐字段一致，否则 `422 invalid_candidate`；任务无法读取返回 `503 candidate_unavailable`。计划与候选请求体上限 8 MiB（其它路由 1 MiB），超限返回 `413`。响应带 `initial_weeks`（`applied` / `skipped` / `replayed`），明确告知哪些首批周实际生效。
- `PATCH /api/users/{user_id}/master-plan`（Go `cmd/api`）—— 原地更新激活中的 structured Master Plan：**plan_id 不变**，仅内容 / goal / revision 更新（revision + 1），不产生新行。仅 admin JWT（TierAdmin）可调用。必须携带确认过的 `expected_active_plan_id` + `expected_active_revision`（乐观并发），不匹配返回 `409 master_plan_changed`；无激活计划返回 `404 master_plan_not_found`；legacy markdown active 计划无法 PATCH（`409`），改用 POST apply 替换。`content` 校验规则同 POST；携带 `weekly_docs` / `candidate_job_id` 的候选内容必须走 POST 原子启用，PATCH 返回 `422 candidate_requires_apply`。
- `POST /api/users/me/master-plan/apply`（Go `cmd/api`）—— 用户端 apply-from-content（#585）：卡片携带完整 content + 一次性 `apply_token`（即任务 UUID），确认后才落库，重放同一 token 返回既有计划且不重复物化。与管理员 POST 共用同一校验和原子启用事务：候选必须对应该用户的 `generate_master_plan` 任务，`422 invalid_candidate` / `503 candidate_unavailable` / `409 master_plan_changed` / `409 initial_week_conflict` 语义相同。

- `GET /api/declarations` / `GET /api/declarations/{doc_type}`（Go `cmd/api`）—— 合规声明（用户协议 / 隐私政策 / 儿童个人信息保护规则 / 个人信息收集清单 / 第三方信息共享清单）的**当前生效版本**。**完全公开无鉴权**（登录前页面要展示协议）；列表返回 5 种类型的 `title/version/effective_at/updated_at` 元信息（未发布的 `current` 为 `null`），详情额外返回 `content_markdown` 正文。**永不返回草稿**：未发布类型与不存在的类型同样返回 `404`；非法 `doc_type` 返回 `400 invalid_doc_type`。管理端维护接口在 `/api/admin/declarations*`，仅 admin JWT（TierAdmin）。
- `GET /api/race-calendar` / `GET /api/race-calendar/{race_id}`（Go `cmd/api`，issue #390）—— 赛事中心用户侧只读面，仅 user JWT（admin 被 default-deny 拒绝，走 `/api/admin/races`）。列表只返回 `published` 赛事，按 `race_date` 升序；筛选 `year`（默认上海当年）、`type`（项目类型，经项目行 join）、`city`（`race_calendar.city` 拼写）；`scope=upcoming`（默认）只看 `race_date ≥ 今天（上海）` 的「即将开跑」，`scope=all` 为切年看全年的口径——**查历史年份必须显式 `scope=all`**；分页 `page`/`per_page`（非法值静默归一）。每行带当前用户 `favorited` 星标态（写入 toggle 在 #391）。详情返回 event 公开字段 + 报名时间线/渠道/领物 + 项目行（含 12 项内容列，`entry_fee` 单位为分）+ 城市介绍（可空）；未发布与不存在同样 `404`，不泄露存在性。
- `GET /api/users/me/pace-calculator/favorites`、`POST /api/users/me/pace-calculator/favorites` 和 `DELETE /api/users/me/pace-calculator/favorites/{id}` 为小程序配速收藏接口（Go / MySQL，devops#1180）。均需用户 JWT，账号取自令牌的 `sub`。列表返回 `{ favorites: [...] }`，按创建时间从新到旧排列。每条收藏包含 `id`（字符串）、`name`、`created_at`（UTC ISO 8601）和 `calculation`。新增接收 `{ name, calculation }`，名称为 1 至 24 个字符，计算输入最多 16 KiB。分段使用 `{ mode: "segment", segments: [{ end, pace, terrain?, note? }] }`，快速计算使用 `{ mode: "pace" | "time" | "distance", distance, time, pace }`，输入值保留字符串形式。新增返回收藏与 `201`，同账号提交相同名称和计算输入时返回已有收藏与 `200`。上限为每个账号 20 条，达到上限后新增返回 `409 pace_favorite_limit`，仍可重试已有收藏。删除成功返回 `204`，不存在和属于其他账号均返回 `404`。
- `GET /api/users/me/invitations` 和 `POST /api/users/me/invitations/code` 需用户 JWT，分别返回本人邀请汇总和可复用邀请码。公开的 `POST /api/public/invitations/validate` 和 `POST /api/public/invitations/accept` 按来源校验邀请。好友主动接受有效的微信好友邀请后获得 7 天注册凭证。 [好友邀请 OpenAPI](api/friend-invitations.openapi.yaml)
- `GET /api/users/me/race-strategies/{race_id}` / `PUT /api/users/me/race-strategies/{race_id}` / `DELETE /api/users/me/race-strategies/{race_id}?target=H:MM:SS`（Go `cmd/api`，issue #396）—— 教练比赛策略的用户侧读/编辑/删除面，仅 user JWT。内容为 coach_contract `RaceStrategySchema` 的 JSON 文档（目标成绩 + 分段配速五列表 + 逐行补给 + 赛道/天气提示）；**同一场比赛按目标成绩多版本**（`content.target_finish_time` 是版本键，如 2:55:00 一版、2:50:00 一版）：`GET` 返回 `{race_id, strategies: [{target_finish_time, item_type, content, updated_at}]}`（目标最快在前，未生成返回空列表 200），`PUT` 以 content 内的目标为键覆盖该版（其它版本不动），`DELETE` 按 `?target=` 删一版；赛事不存在/未发布 `404`，非法 item_type/目标时间/内容 `422`。目标成绩只来自用户本人的表达（教练不查能力数据、不代选目标）。教练侧写入走内部端点 `POST /api/users/{user_id}/race-strategies`（X-Internal-Token，按 content 目标同口径分版）。赛事详情 `GET /api/race-calendar/{race_id}` 增带 `strategy_available`（事件级 content_source 派生布尔）：小程序策略卡入口门槛。
- `GET /api/{user}/dashboard` / `/health` / `/pmc` / `/stats` —— fitness & health (`routes/health.py`)
- `GET /api/{user}/stride/zones`（Go）读取当前有效阈值和配速、心率区间。传 `history_days=1…365` 时另返回当前算法身份的阈值历史，见[校准读端解释契约](calibration/client-explanation-contract.md#阈值历史)。
- `POST /api/{user}/sync` —— 经配置的 `DataSource` 触发完整 sync (`routes/sync.py`)
- `POST /api/users/me/coach/chat` —— 固定 session 的 Coach 对话；请求带 `client_turn_id`，计划工作区额外带 typed `target`
- `GET /api/users/me/coach/sessions/{session_id}/messages` —— JWT 派生 thread 的对话历史；普通/debug 用户按 capability 过滤内部轨迹
- `POST /api/users/me/coach/plan/{folder}/apply` —— 整单启用本周课表创建/调整，校验 fingerprint 与赛季影响确认；`session_id` 绑定 trusted event 会话
- `POST /api/users/me/coach/master-plan/{plan_id}/apply` —— 整单启用赛季训练计划调整，校验 plan version；`session_id` 绑定 trusted event 会话
- `POST /api/users/me/coach/proposals/abandon` —— 记录用户放弃调整方案的 trusted event；`session_id` 决定写入的长期会话

当前赛季计划的无凭据浏览器回归用自包含 fixture（本地静态 SPA + 本地 fixture API，无需 BFF/上游）：`cd frontend && npm run smoke:plan:fixture`。它覆盖结构化、Markdown、404 创建页和读取错误四种状态。

## Phone binding (auth-backend surface)

Web 端手机号绑定走 auth-backend 的身份面（网关按精确路径把 `/api/users/me` 与
`/api/users/me/phone` 路由到 `auth-backend`，不带后缀）。

- `GET /api/users/me` —— 返回 `phone` 等身份字段；Web 用它判断是否已绑定手机
- `POST /api/users/me/phone` `{ phone, code }` —— 绑定 / 换绑：验证码校验后写入
  `users.phone` + `accounts`(sms) 行；手机号被其他账号占用返回 `409 phone_already_bound`
- `DELETE /api/users/me/phone` —— 解绑；是唯一登录方式时返回 `409 cannot_unlink_last_account`
- 发码复用 `POST /api/auth/sms/send`（`login_only: false`），前端 `sendSmsCode(phone, { loginOnly: false })`

前端入口：`PhoneBindPrompt`（登录后、onboarding 完成后、`phone` 为空时弹 `PhoneBindModal`，
可跳过、每次进入应用再提醒）；设置页 `PhoneBindingSection`（绑定 / 换绑 / 解绑）。

## Profile cutover target

- Go `GET`/`POST`/`PATCH /api/users/me/profile` owns the five core profile fields plus `running_age_range`.
- Injury history is a separate Go resource under `/api/users/me/injuries`; it is not embedded in profile PATCH.
- Weekly mileage and PBs are derived from watch data, not user-declared profile fields.
- Web plan setup no longer calls Python `running-profile`, `full-sync`, or `full-sync-status`. It saves the race goal, waits for a Go incremental `data_sync` Pipeline Run, then starts the existing season-plan generation flow.
- Python season-plan generation remains unchanged and is outside this Go cutover. Detailed route contract: [`spec/go-profile-sync-cutover.md`](../spec/go-profile-sync-cutover.md).

## Segment Display

活动 segment 用 `exercise_type` 映射展示名（热身/训练/放松/恢复）。已知 COROS exercise code（T-codes for strength，S-codes for rest）的名字来自 `_EXERCISE_NAMES` dict。未知 S-code（如 running workout plan 引用 S4208）fallback 到 `exercise_type` 映射。

## Weekly Feedback

rollout marker 前，"本周反馈" tab 仍兼容 Python/legacy 保存响应；marker 后
读取并整体保存 MySQL `weekly_feedback`。活动 `sport_note` 始终随活动展示，
不拼接进周反馈；marker 后 legacy `feedback.md` 只用于迁移。

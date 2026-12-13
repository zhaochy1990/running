# Tooling Gateway 首期

[设计与验收](https://github.com/zhaochy1990/stride-devops/issues/1210) · [实施工单](https://github.com/zhaochy1990/stride-devops/issues/1222) · [部署工单](https://github.com/zhaochy1990/stride-devops/issues/1224)

`stride-gateway` 由 `go build ./cmd/stride-gateway` 构建，并以独立 CalVer 发布至 ACR 的 `stride/stride-gateway`。Gateway 使用专用 MySQL 保存配置、版本、一次性生产写入确认和脱敏调用记录。业务数据由生产与测试的 Stride API 分别读写各自的数据库。

## 启动与切换

1. 建立专用 MySQL 数据库并配置 `STRIDE_GATEWAY_MYSQL_DSN`。Gateway 启动时迁移自己的表。进程默认监听 `:8080`，`GET /health` 检查 MySQL。
2. 设置 `STRIDE_GATEWAY_AUTH_ISSUER`、`STRIDE_GATEWAY_AUTH_ADMIN_AUDIENCE`、`STRIDE_GATEWAY_AUTH_PUBLIC_KEY_PATH`。Admin 使用现有 RS256 登录态。为数据源绑定准备 `STRIDE_GATEWAY_SOURCE_POLICY`，部署端以 `数据源 ID → API origin → 凭据环境变量名` 的形式给出可用绑定。凭据值只由 Gateway 进程读取。默认沿用现有全局管理员权限。部署可设置 `STRIDE_GATEWAY_ADMIN_GRANTS`，按管理员 JWT `sub`、数据源、读写权限和运动员 UUID 限定试调权限。设置后未授权的管理员、数据源、读写操作或运动员会收到 403。Stride API 按运动员和目标记录标识查询或写入。
3. 先更新两套 Stride API，再独立启动 Gateway。在 Admin 的「Coach 管理 → Tooling Gateway」创建并发布 `prod`、`testing` 数据源和所需工具。工具模板可直接保存为草稿，试调成功后再发布。生产写入确认显示实际绑定的名称、API origin、记录路径和将提交的内容。确认绑定当前管理员、工具修订、数据源版本和准确请求，有效期五分钟，只能使用一次。
4. Coach 切换配置由部署端持有。为两个服务设置相同的 Gateway token 和工具版本映射。Gateway 设置 `STRIDE_GATEWAY_COACH_DATA_SOURCE`、`STRIDE_GATEWAY_COACH_TOKEN`、`STRIDE_GATEWAY_COACH_VERSIONS`。Coach 设置 `STRIDE_COACH_TOOL_GATEWAY_URL`、`STRIDE_COACH_TOOL_GATEWAY_TOKEN`、`STRIDE_COACH_TOOL_GATEWAY_VERSIONS`。两个版本映射都接受 JSON 对象，例如 `{"get_activity_details":1,"set_activity_feel":1}`。省略映射时使用这两项。此处的版本号是 Admin 发布时返回的修订号。工具试调随配置发布即时生效。Coach 只执行已授权的发布版本。
5. 按调用记录核对 Admin 和 Coach 两个入口的工具版本、数据源版本、耗时、输出校验、调用 ID，以及 Coach 的 turn ID。调用记录保存状态和标识，业务输入与输出只在当次试调响应中提供。

生产和测试绑定示例，凭据通过部署端分别注入。

```json
{
  "prod": {"http://stride-api.stride.svc.cluster.local:8080": ["GATEWAY_PROD_API_TOKEN"]},
  "testing": {"https://stride-testing.example.org": ["GATEWAY_TESTING_API_TOKEN"]}
}
```

按管理员限定权限的可选配置。运动员范围可以是 UUID 列表，或使用 `["*"]` 授权该数据源的所有运动员。

```json
{
  "administrator-jwt-sub": {
    "prod": {"access": ["read"], "athletes": ["54883700-aec3-40e4-8d83-62d346fc354f"]},
    "testing": {"access": ["read", "write"], "athletes": ["*"]}
  }
}
```

Kubernetes 通过 `STRIDE_GATEWAY_IMAGE_TAG` 钉选 Gateway 专用镜像。部署由 `k8s/deploy.sh gateway` 单独执行。数据源策略由 ConfigMap 提供，MySQL DSN、API 凭据和 Coach 凭据由 Secret 提供。部署、验证、日志关联及回退顺序见 [Kubernetes 发布说明](https://github.com/zhaochy1990/stride-devops/blob/master/k8s/README.md#tooling-gateway)。

本地 Compose 通过 `tooling-gateway` profile 使用同一钉选镜像，配置见 [隔离 Compose 说明](https://github.com/zhaochy1990/stride-devops/blob/master/local/README.md#tooling-gateway)。Admin Vite 开发代理通过 `VITE_DEV_GATEWAY_PROXY` 指向 Gateway。工具详情支持直达，例如 `/tooling-gateway?view=tools&id=get_activity_details`。

## 现有 Coach 入口

| 调用入口 | Gateway 工具 | 语义 |
| --- | --- | --- |
| QA 活动查询、体感写入 | `get_activity_details`、`get_activities_by_date_range`、`set_activity_feel` | 上海自然日、原始圈段、逐公里数据、按运动员和活动 ID 隔离、原话写入 |
| QA 比赛与恢复 | `get_race_history`、`get_personal_bests`、`get_daily_training_load`、`get_daily_recovery`、`get_vendor_hrv_baseline`、`get_running_calibration`、`get_sync_coverage` | 既有比赛证据与历史截止日、恢复与训练负荷空结果、Go active 校准选择、现有 TS 同步覆盖解释 |
| QA、比赛策略 | `search_race_calendar`、`get_race_calendar_detail` | 日期窗、项目筛选、已发布内容与城市资料。会话内绑定、交接继续由 Coach 运行时处理 |
| QA、训练课、课表管理 | `get_master_plan`、`get_weekly_plan`、`get_day_plan_sessions` | 历史赛季计划匹配、周计划版本、三类训练课与推送状态 |
| 力量复盘、训练计划上下文 | `get_manual_strength_summaries`、`get_manual_strength_detail`、`get_athlete_profile`、`get_athlete_injuries`、`get_athlete_race_target` | 手录动作组和运动员上下文 |

按表中的工具 ID 在两个服务的版本映射加入经过验证的发布版本即可逐项切换。正式 Coach 请求的数据源由 Gateway 服务端配置确定。对已切换的工具，读取故障会上报为工具调用失败。计划生成 Worker、卡片应用和对话状态继续沿用各自入口。

### 在对话里生成下周课表

用户发送「帮我生成下周的课表」时，Coach 使用本轮登录身份与上海日期，经 Gateway 的 `get_weekly_plan` 和 `get_master_plan` 读取正式周课与赛季计划。两服务的工具版本映射必须包含这两个已发布版本，且 Gateway 与计划 Worker 应指向同一业务环境。缺少授权或查询失败时不提交任务。

Coach 只在下周缺课时检查计划、伤病状态和滚动窗口。满足条件时复用 `generate_rolling_block`，生成包含下周的一批课表，与夜检在同一天内去重。任务由 Coach API 提交，QA 技能包和 Admin 试跑不获得排课权限。同步响应、SSE 和历史共用 [周课表任务卡](coach_agent/structured-artifacts.md)。

## 验证

Gateway 集成测试要求一个可创建和删除隔离数据库的 MySQL 实例。

```sh
cd src/go
GATEWAY_TEST_MYSQL_DSN='<isolated-mysql-dsn>' go test ./internal/gateway
```

验收栈用独立的 prod 与 testing 副本，以同一运动员和活动 ID 验证写入只落选定数据源。部署后按现有生产验收约束执行。

## 技能包管理

Admin Dashboard 的「Coach 管理 → 技能包」用于保存草稿、校验依赖、试跑和发布。草稿保存携带上次读到的 `revision`，新包使用 0。发布版本使用已保存的草稿修订号，固定包文件、工具版本、必需证据和 SHA-256 摘要。Coach 可用 Gateway 服务凭据读取 `GET /internal/coach/skills/{id}/versions/{version}`。Agent 的技能分配由独立的配置发布管理。

包内必须有 `SKILL.md` 和 `config.yaml`。可选文件须在相应清单中列出。示例配置：

```yaml
name: 跑者恢复分析
summary: 依据测试运动员的每日恢复数据回答问题
scenarios: [训练后恢复]
required_tools:
  - id: get_daily_recovery
    version: 1
optional_tools:
  - id: get_vendor_hrv_baseline
    version: 1
required_evidence:
  - get_daily_recovery
references:
  - references/coverage.md
scripts: []
schemas: []
```

必需工具和证据声明影响发布校验。不可用的可选工具会产生警告。Schema 引用只在包内解析。Coach 按需读取清单内的参考文件。脚本作为快照文件保存。

试跑需要已发布的 `testing` 数据源、管理员对测试运动员及工具的现有权限，以及 Gateway 与 Coach API 间的专用共享凭据。每次试跑创建独立上下文，只装配快照固定且管理员有权使用的工具版本。写入工具的影响限于配置的 `testing` 数据源和指定的测试运动员。输出校验通过的空结果可以满足证据，调用错误会在证据和调用记录中单独显示。

| 服务 | 环境变量 | 用途 |
| --- | --- | --- |
| stride-gateway | `STRIDE_GATEWAY_SKILL_COACH_URL` | TS Coach API 内网 origin |
| stride-gateway | `STRIDE_GATEWAY_SKILL_TRIAL_TOKEN` | 专用试跑共享凭据 |
| stride-coach-api | `STRIDE_COACH_SKILL_GATEWAY_URL` | Gateway 内网 origin |
| stride-coach-api | `STRIDE_COACH_SKILL_TRIAL_TOKEN` | 同一个试跑共享凭据 |

Kubernetes 从 `stride-gateway-skill-trials` Secret 读取 `coach-url`、`gateway-url` 和 `token`。本地 Compose 使用相同 URL 变量及 `STRIDE_SKILL_TRIAL_TOKEN`。每个服务同时配置对应的 URL 和凭据。

## QA 技能包（正式对话入口）

正式对话入口沿用现有 QA Agent。意图分类为 `training_question` 的一轮会并行做一次选包：从已启用的发布版本里按本轮问题的主要目的选一个，没有匹配时走原有 QA 流程。选中的技能 ID、版本和摘要写入本轮的 checkpoint。命中技能包的轮次由 QA 节点内的只读技能包 Agent 处理：

- 模型只能调用包声明的只读工具，以及教练自身的会话工具：补录体感 `set_activity_feel`、比赛策略转交、读取包内参考资料、无法作答时向运动员说明或提问。体感补录和策略转交不属于包的授权，沿用原有流程。
- `config.yaml` 的 `required_tools` / `optional_tools` 限定可调用的工具，`required_evidence` 限定作答前必须取得的证据，两者分别声明。查询顺序由模型按问题和本轮可信的运动员、日期上下文决定。
- 作答前由代码检查必需证据。查询成功但没有数据是有效结论。包声明的必需工具在同一轮连续失败两次后，本轮回复「这次没有取到……，暂时无法据此判断」并点名该项数据。模型在缺少证据时直接作答会被纠正一次，之后同样结束。上一轮的工具结果不进入技能包轮次，技能包轮次只看到已完成的问答。
- 恢复指标经 Gateway 读取 `get_daily_recovery` 和 `get_vendor_hrv_baseline`，聚合与空结果口径复用 TS 的 `get_recovery_status`。

| 服务 | 环境变量 | 用途 |
| --- | --- | --- |
| stride-coach-api | `STRIDE_COACH_QA_SKILL_VERSIONS` | QA 可加载的发布版本，JSON 对象，例如 `{"run-review":1,"training-status":1}`。省略时 QA 不加载技能包；设置时必须同时配置 `tool_gateway` |
| stride-gateway | `STRIDE_GATEWAY_COACH_VERSIONS` | Coach 工具版本授权。已启用技能包固定的每个工具版本都必须在这里，否则 Gateway 返回 403，本轮报告对应证据不可用 |

保存或发布新的技能包不改变 QA 的生效版本。启用、切换或移除版本只需要更新 `STRIDE_COACH_QA_SKILL_VERSIONS` 并刷新 Coach API。Kubernetes 从 `stride-gateway-coach` Secret 的 `skill-versions` 键读取。

一轮对话在开始时读取生效配置，并把技能分配及其内容摘要写入本轮 checkpoint 的 metadata。同一轮的流式执行、原请求重试和中断后续跑都沿用这份分配和已选中的技能版本；下一轮才读取新的生效配置。切回原配置后，新一轮恢复原绑定。

Coach 调用 `POST /internal/coach/tool-calls` 时，来自技能包的读取额外携带 `skill_id` 和 `skill_version`。Gateway 只接受该已发布版本声明的工具版本，并把两者记入调用记录。调用记录因此可以按 `turn_id` 关联到 Coach 日志中的 `Coach skill pack turn started` / `finished`，其中包含技能版本、配置摘要、每个必需证据的状态、实际工具版本、调用 ID 和数据源。

 Coach 用 `POST /internal/coach/tool-versions` 按固定的工具 ID 和版本读取已发布的工具契约（描述、读写属性和输入 Schema），用于没有 Coach 适配器的包工具。

### 技能包嵌套引用

技能包在 `config.yaml` 的 `skill_dependencies` 里引用已发布的子包，每项写明子包 ID 和精确版本。发布时 Gateway 解析整条引用链，阻断缺失或未发布的版本、自引用、循环引用和超过四层的链，错误信息带完整引用路径。快照和内容摘要固定各子包的 ID、版本和摘要。子包发布新版后，父包原有版本继续引用旧版；父包显式改引用并发布后才使用新链。

Admin 的技能包页面在「技能包引用（含间接）」中展示直接和间接引用、固定版本、摘要和对应工具，可以从引用打开指定版本。试跑结果显示每个实际执行的包及其版本、证据和带归因的调用记录。

选包时 Coach 会读取整条引用链：链里有未发布、可写或读不到的包时，这个父包不会进入选择。命中父包的轮次由同一个技能包执行器处理。父包按问题调用子包，子包继承本轮的可信运动员、日期和数据源，各自检查必需证据。子包返回结构化结果（技能 ID、版本、摘要、结果状态、答复和证据），父包据此汇总。子包取不到必需证据时，本轮以「这次没有取到……」结束，父包不再作答；子包向运动员提问时，这个问题就是本轮的回复。引用链在轮次开始时固定，流式执行、原请求重试和中断后续跑读回同一条链。

父包汇总多个子包时，回复消息带 `card: { $type: "skill-pack-results", data }`，`data.packs` 按执行顺序列出每个包的 ID、名称、版本、摘要、从父包到该包的引用路径、结果状态和证据（含调用 ID），子包另带答复摘要。单包轮次不带这张卡片。卡片沿用现有的结构化产物契约，随消息持久化，可在历史中回看；客户端在注册渲染器之前按正文渲染。

引用链最多 4 层、16 个子包。每个包每轮最多 12 轮工具调用，整条链最多 48 次业务工具调用。包声明的工具如果对应 Coach 的组合工具（例如 `get_recovery_status`），用组合工具执行；其余工具按 Gateway 发布的契约直接执行。两种方式都通过 Gateway，使用包固定的版本并带技能标记。

试跑链路里 Gateway 另有两项校验。子包只能调用自己声明的工具，把别的包的工具报在自己名下会返回 403。Coach 的试跑回复必须列出所有发生过工具调用的包，隐去其中任何一个都会被判为无效回复。

首批两个包的源文件在 `config/coach-skills/`：`run-review` 复用 `analyze-activity`，`training-status` 复用 `analyze-body-status`。发布到 Admin：

```sh
STRIDE_ADMIN_TOKEN='<admin access token>' \
  pnpm --filter @stride/coach-agent publish:skill -- config/coach-skills/run-review
```

命令输出技能 ID、版本、内容摘要和固定的工具版本。内容与当前生效版本一致时不重复发布。通用跑步知识、其余 QA 技能、比赛策略、训练计划和不带技能包的问答继续走原有流程。

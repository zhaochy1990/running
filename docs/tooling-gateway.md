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

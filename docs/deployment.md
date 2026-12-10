# Deployment / Docker / CI/CD

**何时读**：改 `Dockerfile` / `.github/workflows/*`、调 reparse webhook、或调 prod / Azure 资源时必读。

## Docker

Multi-stage build (`Dockerfile`)：

1. **Stage 1** (node:24-alpine)：Vite 构建 frontend
2. **Stage 2** (python:3.13-slim)：Python runtime with FastAPI/uvicorn，拷贝构建好的 frontend

`.dockerignore` 排除 `data/` 但放行 `data/*/TRAINING_PLAN.md`，让默认 training plans 进 image。

## 前端：独立静态容器 `stride-web`（ADR 0017 演进）—— Azure 部署已废弃

> **已废弃（2026-09）**：不再部署到 Azure。`.github/workflows/deploy-web.yml` 已删除，本节
> 保留用于理解历史 cutover 决策；`stride-web` 镜像现在仅由 `Dockerfile.web` 定义，不再有
> Azure Container App / ACA route-flag override 流程。
>
> 前端已从共享镜像拆出，成为独立静态容器（**不再有 Node/Hono BFF**）。完整取舍见
> [`docs/adr/0017-frontend-bff-strangler-split.md`](adr/0017-frontend-bff-strangler-split.md)
>（下文带 `STRIDE_ROUTE_*` 路由 flag / readiness contract 的 BFF 内部细节已随 BFF 移除，不再适用）。

目标态：**`stride-web` = 静态 Vite SPA**（无 BFF、不做 SSR）；Caddy 是唯一流量入口，
`stride-running.cn` → 前端容器，`api.stride-running.cn` → 各后端（Go/Python/auth）。SPA 的
API origin 由构建期 `VITE_API_BASE_URL` 烘焙（`src/lib/apiRouting.ts`），浏览器跨域直连
`api.stride-running.cn`，网关须对 `https://stride-running.cn` 放行 CORS。届时：

- **两份镜像、两条 workflow**。`deploy-web.yml`（已删除）曾构建 `Dockerfile.web`，一次构建后 tag 推到
  **GHCR + 阿里云 ACR 两个 registry**，部署到新 Container App `stride-web`；它拥有 `VITE_*` +
  AMap 的 Key Vault build-arg。**Azure Container App 从 GHCR 拉取（authoritative）**，ACR 是为
  大陆拉取 / 未来搬到 Tencent 预备的镜像镜像。既有 `deploy.yml` 收敛为 Python-only：去掉
  `Dockerfile` 的前端构建 stage + `COPY frontend/dist`、去掉 `frontend/**` path filter。
  **`strength_illustrations/**` path filter 保留** —— `strength_library.py` 仍在 stride-app 上
  读这些文件来拼 image URL（byte-serving 已搬到 stride-web，但 URL 版本号仍靠后端扫盘）。
- **BFF 拥有 `/api` 路由（strangler）**：版本化 TS 路由表按 path 把 `/api/*` 分流到
  `PYTHON_API_URL`（stride-app）或 `GO_API_URL`（Tencent `stride api`），缺省 Python；
  每个 endpoint 由各自的 `STRIDE_ROUTE_*` 环境变量选择上游（值为 `go` → Go，未设置 / 其它值 →
  Python），所以单个 endpoint 的 cutover 只需在部署环境里设该变量，无需改路由表代码；
	`/api/auth/*` 走 `AUTH_UPSTREAM_URL`。这**反转了 ADR 0012 的 browser-direct-to-Go**。Web onboarding 生产 cutover 必须原子地设置 `web-onboarding-v2` 完整 12 项 route flags：profile GET/POST/PATCH、injury GET/POST/PUT/DELETE、watch login、incremental sync、pipeline/job polling 和 onboarding completion。Plan setup 另有 `plan-setup-v1` 完整 4 项 flags：training-goal GET/POST、incremental sync 和 pipeline polling。部署前，workflow 通过 `/api/readyz/onboarding` 和 `/api/readyz/plan-setup` 检查 Go origin 的两个静态 readiness contract，以及（若配置）direct gateway 的同一路径；`/api` 前缀确保 readiness 复用网关现有 API 转发规则。不执行 authenticated 或 mutating gateway route probe，因为没有 harmless endpoint/token。两个 contract 共享的 route flags 在提交给 ACA 前按变量名去重；同名同值只保留一次，同名异值则 fail closed。随后 `deploy-web.yml` 清理所有 manifest `STRIDE_ROUTE_*` ACA overrides，再写入完整 flags，并核对部署后的 exact env set。缺失/部分 route、readiness contract 不匹配或部署后 flag 丢失都会失败。readiness endpoint 不认证、不接收或打印 end-user credential、JWT 或 internal token；BFF 启动也拒绝未实现的 Go route 或原子 cutover。Python season-plan generation remains unchanged and is outside this Go cutover. 发布后的 profile PATCH、injury CRUD、onboarding 和 incremental pipeline 必须作为单独的 production release-verification 步骤，由持有合法用户令牌的发布人员执行。
- **Team API cutover（ADR 0026）**：15 个已迁移 method/path 可通过各自 `STRIDE_ROUTE_*` flag 切到 Go；`POST /api/teams/:teamId/sync-all` 未迁移，保持 flag 未设置并继续走 Python。feed + GET/POST/DELETE likes 虽有独立 flag 便于验证，生产必须作为一个原子 cutover/rollback 单元：
  - `STRIDE_ROUTE_GET_TEAMS_TEAMID_FEED`
  - `STRIDE_ROUTE_GET_TEAMS_TEAMID_ACTIVITIES_USERID_LABELID_LIKES`
  - `STRIDE_ROUTE_POST_TEAMS_TEAMID_ACTIVITIES_USERID_LABELID_LIKES`
  - `STRIDE_ROUTE_DELETE_TEAMS_TEAMID_ACTIVITIES_USERID_LABELID_LIKES`

  四项一起设为 `go` 或一起清除；Go/MySQL likes 不 backfill、不 dual-write 到 legacy Azure，回滚不会同步两边历史。完整 flag 清单见 `frontend/.env.web.local.example`。
- **Ability / race-prediction cutover**：`/api/{user}/ability/{current,history,weights,backfill}` 与
  `/api/{user}/race-predictions(+history)` 已由 Go 实现（对应 `ability.go` / `predictions.go`），六个
  `STRIDE_ROUTE_*` flag 在 `Dockerfile.web` 中默认设为 `go`（与 health/hrv/pmc/zones 一类独立 Go 路由一致，
  不设 deploy-web.yml ACA override，该 workflow 已删除）。`/api/{user}/pbs` Go 未实现，保持 Python。Web 与移动端都经同
  一前门 `api.stride-running.cn`，BFF 按该 manifest 分流到 Go。移动端请求路径中的 user id 为 JWT `sub`
  （来自 `/api/users/me/profile` 的 `id`），通过 Go 的 `authorizeUser` 租户检查。
- **`strength_illustrations/` 搬进 `stride-web` 镜像**（前端拥有 UI 插图资源）。
- **分阶段 cutover（已完成）**：`stride-web` 先上新 host 验证 → 翻 `stride-running.cn` 到
  `stride-web`（同一 `stride-env`、同 static IP 的 hostname rebind，DNS 不变）→ backend 收尾部署里
  移除 `mount_frontend` / `static.py`（及短暂的 `routes/auth_proxy.py` fallback）。`stride-app`
  现在是纯 `/api/*` 后端，不再服务 SPA。
- **ACR push 复用 Go 服务已有的 ACR**（`ALIYUN_ACR_REGISTRY` var +
  `ALIYUN_ACR_USERNAME`/`ALIYUN_ACR_PASSWORD` secrets，与 `release.yml` 同款），namespace
  硬编码 `stride`，镜像即 `${ALIYUN_ACR_REGISTRY}/stride/stride-web`（与 `stride/stride-api`、
  `stride/stride-worker` 并列）。
   ACR mirror 步骤放在 deploy + 新 revision 进入 `Running` 之后、`if: always()`，misconfig 只让 job 变红不阻断部署。

### Go team API runtime and schema startup

Before enabling any team route flag, the Go `stride api` deployment must have working MySQL/RabbitMQ configuration, JWT verification config, and `STRIDE_WORKER_API_AUTH_SERVICE_URL`. The browser's original `Authorization` header passes through `stride-web` to Go; Go forwards it unchanged to auth-service for canonical team/membership authorization. `AUTH_UPSTREAM_URL` on `stride-web` is a separate browser-auth proxy setting and does not satisfy the Go dependency.

On every `stride api` boot, startup runs `AutoMigrateTeamLikes` after the core/user/plan schema steps. It creates or reconciles only canonical MySQL `team_likes`; teams and memberships remain auth-service-owned. Any migration error fails startup, so deploy health checks must pass before team flags are enabled. The table intentionally starts without an Azure likes backfill.

## CI/CD（GitHub Actions）

两个 workflow 驱动生产：

### `.github/workflows/daily-sync.yml` —— Go daily watch sync

每天 00:00 Asia/Shanghai（GitHub Actions 可能延迟）从 Go API 的 `GET /api/internal/sync-users`（持有 provider credential 的用户集合，devops#660/#661）拉取用户列表，调用 `POST /api/{uuid}/sync` 并传入 `{"mode":"incremental"}`。它使用仓库变量 `STRIDE_GO_API_URL` 和专属 secret `STRIDE_GO_INTERNAL_TOKEN`；部署 Go API 时必须将同一个 secret 注入为 `STRIDE_WORKER_API_INTERNAL_TOKEN`，否则内部认证会返回 401。Python 的 `STRIDE_INTERNAL_TOKEN` 不可用于 Go 服务。workflow 为每个用户 / 上海日期使用幂等键，并轮询 `GET /api/pipelines/{run_id}`；只有 pipeline 到达 `done` 才计为成功。

### `.github/workflows/deploy.yml` —— 已删除（不再部署到 Azure）

该 workflow 曾把 Python `stride-app` / `stride-job-worker` 重建并部署到 Azure Container Apps。
客户端请求已全部由腾讯云 Go API 承担，Azure 部署路径废弃，workflow 已移除。下方保留的
training-load 回填契约仍由 Python API 实现，仅作为实现说明，不再与任何部署流程绑定。

训练负荷算法升级时，由部署方手动调用受内部 token 保护的
`/internal/training-load/users`。服务端枚举所有
UUID 目录中的 `coros.db`（不依赖可能滞后的 `.slug_aliases.json`）。365 天扫描（约
1.2M 条 timeseries）不能放进单个 ACA 请求，也不能交给另一个直接打开 SQLite 的
worker；deploy 因此按用户串行 POST `/internal/training-load/backfill/step`，每次只推进
最多 30 天，并在 `503` / 网络失败时指数退避重试。

API 内按 user 互斥 watch 数据写入与 training-load shard。每片成功后将 `next_start`、末端 ATL/CTL
及本轮固定 calibration 写入 `sync_meta.training_load_backfill_progress`；请求超时或 API
重启后从这里续传。首片从零 prior 开始，后续片显式接续上一片末端状态。同步若在回填
未完成时写入新 watch 数据，会清除旧 progress，下一片从零安全重建，避免使用过期前态。

`daily_training_load` 是按日期唯一的 canonical 存储；`algorithm_version` 只记录生成该行
的算法版本，不参与主键或读取过滤。算法升级期间旧行继续可读，新回填按日期原位覆盖。
是否跳过全量回填只看 `sync_meta.training_load_backfill_complete`，不能用“存在任意当前版本
行”代替。只有最后一片成功且实际写出 daily rows 后才更新 completion marker；空窗口
返回 `skipped=no_source_data` 但不写 marker，失败或零行结果同样不写 marker。deploy
校验每个带 shard 的响应 `daily_rows_written > 0`，并要求非终态响应提供且推进
`next_shard_start`；任一异常都会失败。

`/internal/training-load/backfill` 只允许最多 90 天的诊断性短窗口。异步 worker 仍服务 onboarding 等既有 pipeline；其中
onboarding handlers 直接写 per-user SQLite 是独立的历史架构债，本次只移除专用
`training_load_backfill` worker writer，不能把 worker 描述为全局 SQLite 零写入。

### `.github/workflows/release.yml` —— 制品发布（PR 检查见 `ci.yml`）

一次 push 到 `master` 走三个阶段，由共享的 `zhaochy1990/configurations/calver-release`
composite action 驱动（见 ADR 0031）：

1. **bump-versions** —— 按 `.github/release-packages.json` 的路径判据算出本次 push 触及的
   制品及其下一个 CalVer（`YYYY.M.MICRO`，逐制品递增，跨月归 1）。**不写文件、不提交。**
2. **build** —— `stride-worker` / `stride-api` / `stride-coach-api` / `stride-coach-worker` /
   `stride-web` 中变更的那些，在独立 runner 上并行构建，镜像推送到**阿里云 ACR**。
   每个用独立的 BuildKit GHA cache scope，避免并发导出缓存互相覆盖。
3. **commit-versions** —— 全部构建成功后，把本次发布计划写进仓库根的 `versions.json`，
   一个 commit。交给它的是阶段 1 的原样结果，不会重算——构建期间若有别的 push 落地，
   重算会记下一个没有任何镜像存在的版本号。

随后 `pin-images` job 把发布计划 dispatch 给 `stride-devops` 的 `pin-images.yml`，由后者在
固定分支 `deploy/pin-images` 上累加更新整栈的 `versions.env` 并开 PR。合并那个 PR + 在 CVM
跑 `./up.sh` 才是上线。

**不再推 GHCR，也不再推 `:latest`。** `versions.env` 锁定精确 tag，没有任何消费方读浮动 tag。
阿里云个人版 ACR 不支持 BuildKit 0.32 默认生成的 OCI artifact provenance，因此
BuildKit 固定为最后确认可用的 `v0.31.2`。

构建失败时 `versions.json` 保持不动，下次 push 会算出同样的版本号重新构建；残留只是几个
没有任何清单引用的孤儿镜像 tag。

#### Race detection worker configuration

The worker's independent race-detection module (ADR 0029) requires
`STRIDE_WORKER_RACE_DETECTION_API_KEY`. The deployment must inject it only into
`stride-worker`; `stride-api` neither loads nor needs the key. The committed
`src/go/config.yml` supplies the non-secret defaults:

- endpoint `https://api.deepseek.com`;
- API protocol `chat-completions`;
- model `deepseek-flash`;
- timeout 30 seconds;
- maximum concurrency 8.

They can be overridden with the corresponding `STRIDE_WORKER_RACE_DETECTION_*`
environment variables. Missing/empty key or invalid race-detection settings make
the worker fail at startup by design. Before rollout, add the provider key to the
deployment's secret store and expose it as
`STRIDE_WORKER_RACE_DETECTION_API_KEY`; never commit or print its value.

The worker also supports `race-detection.api-kind: responses` for a
worker-reachable OpenAI-compatible Responses endpoint. Local Agent Maestro
(`http://127.0.0.1:23333/api/openai/v1`, model `gpt-5.6-luna`) is suitable
for local golden validation only: that loopback service runs inside VS Code and
is not reachable from the deployed worker container. Do not point production at
this local URL. Copy `src/go/config.local.example.yml` to the ignored
`src/go/config.local.yml`, set its local MySQL DSN, and run
`make test-racedetection`; production continues to read `src/go/config.yml`.

After the schema and worker are deployed, enqueue internal-only
`race_detection_backfill` once per existing user to inspect historical HM/FM
candidates. It is not a scheduled job and is unnecessary for newly synced
activities. The job is partial-success: confirmed rows are committed as they are
found, while a failed candidate remains absent and causes the job to retry/fail.

From `src/migration`, run `node src/race-prediction.js` to preview the real-user
count. Use `--commit --run-key <batch>` with `STRIDE_INTERNAL_TOKEN` to enqueue
the jobs. Repeat `--user <uuid>` to select users. Reuse the batch key to resume
an interrupted invocation. Use a fresh key for a new attempt after a terminal
failure. The command reports failures and continues to the remaining users.

#### WeChat Pay module configuration (devops#904)

The points-shop shipping-fee checkout lives in `internal/wxpay` (WeChat Pay
APIv3, official SDK). The module is INERT until every field of the
`wxpay:` section in `src/go/config.yml` is set via env — fee-charged
redemptions answer `503 payment_unavailable` (zero-fee goods unaffected), the
pay endpoint and the `POST /api/wxpay/notify` callback stay unmounted, and the
worker skips the 30-minute timeout-close sweep. To go live, extend
`k8s/scripts/create-secrets.sh` (stride-devops) with the keys

- `WXPAY_APPID`, `WXPAY_MCHID`, `WXPAY_MERCHANT_SERIAL_NO`,
  `WXPAY_PRIVATE_KEY_PEM` (full PEM text), `WXPAY_APIV3_KEY`

and expose them to BOTH `stride-api` and `stride-worker` as
`STRIDE_WORKER_WXPAY_APP_ID / _MCH_ID / _MERCHANT_SERIAL_NO /
_PRIVATE_KEY_PEM / _APIV3_KEY`; `wxpay.notify-url` is plain deployment config
(absolute https URL, e.g. `https://api.stride-running.cn/api/wxpay/notify`).
A partially configured section never half-serves: client construction is
all-or-nothing. Unit tests craft callback signatures/decryptions with test
keys; no real WeChat integration is exercised in CI.

#### Route shapes（route_thumb_json）与已退役的 PNG 管线

The worker's route step no longer renders or uploads anything: since devops#829
the PNG pipeline is retired and `activities.route_thumb_json` (the shape JSON
clients draw themselves, devops#827/#828) is the only trace channel. The sync
pipelines' `route_shapes` step fills `route_thumb_json` for activities that
have GPS but no stored shape — pure compute, no COS involvement, so the worker
needs no `cos:` credentials at all anymore (its only remaining bucket client is
the fail-fast ts-blob store).

`route_thumbnails_shape_backfill` (devops#830, version-scoped in devops#1037)
is the operator-triggered historical recompute of the same column: since the
v2 wiring it selects rows whose stored shape is missing or older than the
current algorithm version (`has_gps AND COALESCE(JSON_EXTRACT(route_thumb_json,
'$.v'), 0) < 2`), optionally narrowed to a Shanghai-date window via the
`date_from`/`date_to` job inputs. Idempotent per athlete and window:
recomputed rows carry the current version and drop out of the candidate query,
a rerun reports `{"candidates":0}`; traces with too few valid fixes are
counted as `no_gps` and left NULL on purpose (the client keeps the sport-icon
fallback). The sync-pipeline `route_shapes` step stays a gap fill — it never
upgrades stale versions, so history rewrites happen only through this
operator-triggered job. Enqueue it once per existing user via the internal
`POST /jobs` when a recompute is wanted, in athlete batches if the gap is
large.

The payload is validated before anything is read or written, and every
violation fails the job permanently as `bad_payload` (no retry) instead of
"succeeding" with nothing done: a malformed date (not `YYYY-MM-DD`), a reversed
window (`date_from` later than `date_to` — it would match no rows and look
exactly like the no-op rerun above), and any unknown input key (a window sent
as `from`/`to` would otherwise decode as an empty window and recompute the
athlete's whole history; the error lists the offending keys). An empty payload
— no input at all, or `{}` — is the explicit full recompute of the athlete's
stale set.

Retired surface (devops#829):

- `route_thumbnails_backfill` is deleted from the catalog — the API now rejects
  it as an unknown job type, and the `{"force":true}` regeneration escape hatch
  died with it (the epic's runbook had already cancelled the forced backfill).
- `route_thumbnails` stays cataloged and worker-registered for one version as a
  logged no-op tombstone, so pipeline runs whose stored step definitions still
  carry the old step dispatch cleanly instead of poisoning at dispatch. Remove
  both with the next contract-cleanup pass once no pre-retirement run can still
  be alive.
- `activities.route_thumb_url` is frozen legacy: nothing writes it, the column
  and the list endpoint's `thumb_url` field stay (read-only) as the old-client
  long-tail fallback, pointing at the stock PNG objects already in COS.
- The stock `thumbnails/*` COS objects and the column cleanup are a **gated
  operator action** (enumerate + batch-delete + clear the column): do NOT run
  it until the user explicitly approves — the old clients still load those
  URLs. Decision record: epic devops#826 / ticket devops#829.
- The `cos:` config block now serves the API only (avatar and feedback-image
  uploads); `stride-worker` no longer reads it.

### 赛季训练计划统一读取切流

Web 从登录 JWT 的 `sub` 构造 `GET /api/users/{user_id}/master-plan/current`，并通过 BFF 的动态路由转发到 Go；`GET /api/users/me/master-plan/current` 仅作为后端兼容别名保留。该接口从
MySQL `master_plan` 的唯一 active 行读取，并按 `content_version` 返回 Markdown 或结构化
内容；不得 fallback 到 Python、Azure、文件或 SQLite。Web 镜像在 `Dockerfile.web` 中把
`STRIDE_ROUTE_GET_USERS_USER_ID_MASTER_PLAN_CURRENT=go` 设为默认值；`deploy-web.yml`（已删除）
未提供额外 readiness gate，发布顺序由人工负责。

`master_plan.version` 改名为 `revision` 是停机式破坏性迁移：

1. 运行 target-aware migration dry-run，人工审阅不含计划正文、运动员姓名、凭据或 token 的 manifest。
2. 构建并发布新 Go API 与 Web 镜像，但此时不要 rollout。
3. 开始完整 Go API 维护窗口：从流量入口摘除服务并停止全部旧实例，确认旧容器不会因 restart policy 再启动。维护窗口内，所有已通过 BFF 切到 Go 的 Web 功能都不可用，不只是 `/plan`。
4. 由 `src/migration` 工具幂等执行列 rename、CHECK 更新、数据写入与回读校验。
5. 启动新 Go API并验证 unified current 的 Markdown、JSON 与 404 场景。
6. 将新 Go API重新接入流量并结束维护窗口。
7. 最后部署 Web。

commit 前必须用已人工审阅 manifest 的 hash 重新核对 Azure 源和 MySQL 目标；任一变化都
停止执行并要求重新 dry-run/review。迁移失败时保持 Go API 停止，修复后重跑；工具不自动反向 rename。旧 Go 镜像不知道
`revision`，禁止直接回滚；必须先人工反向迁移 schema。完整契约见
[`spec/go-current-season-plan-cutover.md`](../spec/go-current-season-plan-cutover.md) 与 ADR 0024。

### 运动员基线校准（calibration）

`calibration` 是手动全量 `onboarding` 和增量 `data_sync` 的内置步骤
（race_detection 之后、compute 之前）。增量同步允许使用上一次有效的校准结果继续执行。
校准重算 180 天窗口并 upsert 当天的 `running_calibration_snapshot` + zones（同日多次同步
原地覆写，行 id 稳定）。独立的周度触发 workflow（`weekly-running-calibration.yml`）
已随 devops#921 删除——data_sync 每日 cron 覆盖全部绑表用户，周度批完全冗余。

### `.github/workflows/race-calendar-sync.yml` —— 每日比赛日历同步

每天 00:00 Asia/Shanghai 触发，通过 Go API 的 `POST /pipelines` 启动 internal-only
系统 pipeline `race_calendar_sync`（无 subject user），两步：

1. `fetch_wa_api_key`（可选，`ContinueOnFailure`）：抓取 worldathletics.org 页面
   的初始 JS chunk，从站点配置对象里提取当前 AppSync GraphQL **endpoint + API key**
   （该 key 是公开的、内嵌在站点 bundle 里，世界田联可随时轮换），并用一个极小的
   introspection 探针验证它确实可用，返回 `{"endpoint":...,"api_key":...}`。
2. `race_calendar_sync`：用第一步发现的（缺省时用 `config.yml` 配置的）
   key 调 World Athletics GraphQL API（`getMinisiteCalendarEvents`，Label Road
   Races 组）拉取当前上海年份的赛事，写入 MySQL 的 `race_calendar` 表
   （`source` 用固定中文值 `国际田联`，业务键 `(source, name, race_date)`，不含
   任何上游内部 id；整年同步，上游消失的赛事会被删除）。写入时把上游 `venue`
   解析成三级地址 `country`（3 字母 ISO）/`province`（中国中文省、国外英文州）
   /`city`（中国城市映射中文名如 厦门市、国外保留英文原名），由 `race_date`
   派生 `month`/`dayofmonth` 以便按月查询；`name_cn` 供后续人工填充中文名，同步
   永不覆盖。

> **管理端合并语义**：`race_calendar` 每行带 `origin`（`sync` / `manual`）与
> `admin_overrides`（被管理员接管的非键字段名 JSON 数组）。同步改为**逐字段
> 合并**：被 override 的字段保持现值，其余字段取抓取值；`origin='manual'` 的行
> （管理员新建，或在 admin-dashboard 改了名称/比赛日期而被升级脱离镜像）既不
> 更新也不删除；陈旧删除只作用于 `origin='sync'` 且无 override 的行，并连带删
> 除其 `race_calendar_item`。中国田协 pipeline 另行把上游 `raceItem` 列表写成
> `race_calendar_item`，**项目行同样逐字段合并**（ADR 0039）：项目的赛道内容列
> （距离/爬升/补给/关门/奖金…）与起跑时间/报名费/名额由管理员维护、同步永不写入
> （上游只给项目名与类型 token）；管理员改过的项目类型记入该项目行的
> `admin_overrides`，改项目名则整行脱离镜像。上游不再列出的项目，无管理员数据
> 即删除，否则打 `content_stale` 保留待管理员处理。Admin-dashboard 的「赛事管理」
> tab 通过 Go `cmd/api` 的 `/api/admin/races*`（仅 admin JWT / TierAdmin）做完整
> CRUD。

> **发布顺序（ADR 0039）**：项目级逐字段合并依赖 `race_calendar_item` 的新列，而
> 退役表 `race_item_content` 的 drop 只在 API 侧执行（`AutoMigrateRaceContent`）。
> `stride-api` 与 `stride-worker` 在 `versions.env` 共用同一个 tag、同批发布，
> 正常发布流程无需额外步骤；只要别在两者只更新其一的窗口里触发中国田协 pipeline。

> **旧表清理**：本 feature 早期迭代曾把数据写进 `competition_calendar` 表，重构后该表不再
> 更新，AutoMigrate 也不会 drop 它。若生产环境曾跑过旧版本，请人工确认后
> `DROP TABLE IF EXISTS competition_calendar;`（它没有独立数据，镜像语义由
> `race_calendar` 承接）。

该设计让 key 轮换**自愈**：第一步失败时 pipeline 继续，第二步回落到配置 key，日历
照常同步；同时 workflow 会检查 run 的 step 状态，key 发现步骤挂掉时显式失败以便人工
介入。Idempotency-Key 按上海日固定，重复触发安全；handler 本身幂等（upsert）。默认
拉当前年份，如需多赛季可在 workflow `workflow_dispatch` 时把 `input` 改成
`{"seasons":["2026","2027"]}`。依赖 `STRIDE_GO_API_URL` variable 与
`STRIDE_GO_INTERNAL_TOKEN` secret（同 Go API `STRIDE_WORKER_API_INTERNAL_TOKEN`）。

### `.github/workflows/sync-data.yml` —— 已删除（不再同步到 Azure Files）

该 workflow 曾把 `data/*/logs/**` 的 markdown / json / 体测图片、`TRAINING_PLAN.md`、`status.md`、
`profile.json`、`data/privacy.md` 上传到 `authstorage2026`（RG `rg-common-prod`），并在 plan 变更后
调 `POST /internal/plan/reparse` 回填 `WeeklyPlanStore`。不再部署到 Azure 后该路径废弃，workflow
已移除。

后果：`git push` authoring artifacts **不再**向任何远端传播 —— `data/` 下的内容只存在于本地
checkout。weekly plan 的发布走受支持的 MySQL 写接口（见 `AGENTS.md`）。

## Weekly feedback manual rollout

ADR 0028 的生产启用必须由人工完成，本仓库部署 workflow 不自动打开 PUT route：

1. 部署包含 `weekly_feedback` schema、Go GET/PUT 和迁移 CLI 的版本，但保持 feedback PUT 仍指向 Python。
2. 对生产目标运行默认 dry-run，保存并人工审阅零错误 manifest；核对 manifest 的 MySQL `database_name`、`server_uuid`、用户清单和记录哈希。
3. 使用同一 manifest/hash 显式 `--commit`，等待单事务写入和 readback verification 成功。失败时保持 BFF 不变。
4. 在同一个 BFF revision 中确认两个 week GET 已指向 Go，再设置 `STRIDE_ROUTE_PUT_USER_WEEKS_WEEKNAME_FEEDBACK=go` 和 `STRIDE_WEEKLY_FEEDBACK_CUTOVER_COMPLETE=true`。BFF 会拒绝只切 PUT，也会在 completion marker 存在后拒绝任一路由回退。
5. 用真实用户验证 list、detail、非空保存、清空和 reload；确认 `sport_note` 未拼接到周反馈。
6. 验证成功后，将同名 GitHub Actions repository variable `STRIDE_WEEKLY_FEEDBACK_CUTOVER_COMPLETE` 设为 `true`。不要通过恢复 Python PUT 回滚；需要回滚时先制定 MySQL 数据一致性方案。

**DB-row 内容**（如 `activity_commentary`）**不**住在 markdown 里。用 `coros-sync -P <user> commentary push <label_id> --url $STRIDE_PROD_URL`，POST 到 server 的 `/api/{user}/activities/{label_id}/commentary`。

### Season-plan generation scope

Python season-plan generation is unchanged and outside this Go profile, injury, and plan-setup cutover. No canonical-reader readiness or deployment wiring is required here.

### Structured-plan reparse webhook

迁移期每次 push `data/*/logs/*/plan.md` 或 `plan.json` 后，曾由 `sync-data.yml` 调 `POST /internal/plan/reparse?user=&folder=`（header `X-Internal-Token`），把旧 authoring artifact 导入 `WeeklyPlanStore`（prod `strideweeklyplan`）。**该 workflow 已随 Azure 部署一并删除**，此 webhook 现在无自动触发者。新计划直接生成并保存为 `WeeklyPlan`，不再创建或 review `plan.md`；SQLite 也不保存新的结构化周计划。
历史回填（首次上线 `strideweeklyplan` 时）靠 `sync-data.yml` 的 `workflow_dispatch`：先幂等创建 Azure Table，再枚举全部历史
`plan.json` 并通过同一 webhook 回填。该入口已消失，若日后需要回填须另建受支持的一次性脚本。

要工作必须配两件事：

- **GitHub Actions secrets**：`STRIDE_PROD_URL`（如 `https://api.stride-running.cn`）和 `STRIDE_INTERNAL_TOKEN`（随机 32+ 字符）
- **Azure Container App env var**：相同 `STRIDE_INTERNAL_TOKEN` 值，如 `az containerapp update --name stride-app --resource-group rg-running-prod --set-env-vars STRIDE_INTERNAL_TOKEN=<value>`

server 端没设 → route 返 401；两端都没设 → workflow step 静默跳过。

## Infrastructure

- **Container**：Azure Container Apps（`stride-app` in `rg-running-prod`）
- **Registry**：阿里云 ACR（`crpi-*`，namespace `stride`）。GHCR 已不再发布（ADR 0031）
- **Storage**：Azure Files share `stride-data` on `authstorage2026`（RG `rg-common-prod`），挂到 `/app/data` —— 含 per-user SQLite databases / credentials / logs / training plans
- **Auth**：Entra ID OIDC for deployment；独立 auth-service（见 [auth-wiring.md](./auth-wiring.md)）做 API-level authn/authz

## Coach 工具与技能包迁移

同一轮部署使用相同的 `COACH_SKILLS_GENERATION` 更新 Go API 和 TS Coach API，并更新 Admin Dashboard。Go API 启动时增加技能相关表。生产环境的新一代在管理员首次发布 Agent 配置前沿用现有 Coach 行为。在「Coach 管理」初始化内置技能，分配六个入口，再发布整套配置。已开始的对话和澄清续问沿用原版本。构建快照失败时，已加载过有效发布的服务实例继续使用同代最近一次可用的快照。

工具试调由 Go 和 TS 两侧共同核对隔离环境及测试运动员。设置 `COACH_SKILLS_TRIAL_ENV=isolated`，并在两侧配置相同的 `COACH_SKILLS_TRIAL_USERS`。Dashboard 显示当前注册的工具版本和实际试调环境。后台计划继续使用独立的确定性 worker。任务保存在提交时的 Coach 发布记录，已确认失败的同输入重投继承原关联；这条关联供追溯聊天及任务版本。

### 注册 MCP 工具

Coach API 从 `COACH_MCP_TOOLS` 读取 JSON 数组，集群的可选 `coach-mcp-tools` Secret 可提供该变量。每项填写 `id`、`url`、远端 `name`、`owner`、`scope: "public"`、`effect: "read"`、`input_schema`、`output_schema` 和 `schema_sha256`。用 `mcpSchemaDigest` 对远端列出的输入及输出 Schema 计算摘要。需要认证时可声明 `token_env`，其名称为 `COACH_MCP_PUBLIC_<NAME>_TOKEN`，凭据放在 Secret。部署时固定契约，调用时重新核对远端名称、Schema 摘要和只读声明。入参的对象和数组元素使用封闭契约。工具契约版本由端点、工具名和 Schema 摘要共同决定。同一工具 ID 可同时登记多个版本，管理端按版本展示和试调。升级工具时保留仍可重试的发布所引用的旧契约和其可调用端点，待重试窗口结束后再移除。

技能包可保存 `SKILL.md`、`config.yaml`、参考资料和脚本文件。现有 Coach 入口均由已注册工具和业务代码执行。脚本文件随版本保存，脚本沙箱执行属于后续交付。

### 回退

在部署前保存 Go、Coach API、Admin Dashboard 的镜像标签及小程序发布版本。回退时在部署配置中恢复这些标签并清空 `COACH_SKILLS_GENERATION`。使用新版部署脚本，它会先滚动更新并等待旧 Coach API 就绪，再部署旧 Go 和 Admin。小程序服务端协议保持向后兼容，可从微信发布管理恢复旧版本。留存新表和历史发布记录，不做逆向数据迁移。

## Build Commands

```bash
# Frontend dev
cd frontend && npm run dev      # Vite dev server with HMR
cd frontend && npm run build    # tsc -b && vite build (used in Docker)

# Backend dev
PYTHONIOENCODING=utf-8 uvicorn stride_server.main:app --reload --port 8000

# Full Docker build
docker build -t stride .
docker run -p 8080:8080 -v ./data:/app/data stride
```


## 首次同步部署

首次同步使用 `onboarding_initial_sync`，近期原始数据发布后由 Runner 启动关联的 `onboarding_backfill`。现有 `sync_data_at_onboarding` 控制手表同步能力。启用时，新绑表凭据和首次同步的 Run、Job 在一个事务中保存。后台运行和重试使用 `pipeline_runs` 与 `jobs`，覆盖、分析结果和检查点沿用现有表。

从旧 Session 版本首次切换时，需要先停止旧任务的领取和用户重试，让旧 Worker 完成剩余任务。现有 k3s 部署脚本会同时应用 API 和 Worker 的清单。

1. 在部署窗口用旧 API 已支持的 `STRIDE_WORKER_API_FEATURES_SYNC_DATA_AT_ONBOARDING=false` 暂停首次同步入口，等待全部旧 API 副本完成滚动。首次同步在此期间不可用。旧 Worker 继续处理已接单的任务。

   ```sh
   ssh test 'sudo -n k3s kubectl -n stride set env deploy/stride-api STRIDE_WORKER_API_FEATURES_SYNC_DATA_AT_ONBOARDING=false'
   ssh test 'sudo -n k3s kubectl -n stride rollout status deploy/stride-api --timeout=300s'
   ```

2. 用只读 SQL 确认旧 Session 已到终态、旧独立 Job 已离开队列。

   ```sql
   SELECT state, COUNT(*) FROM onboarding_sync_sessions
   WHERE state IN ('waiting_legacy', 'dispatching', 'running') GROUP BY state;

   SELECT job_type, status, COUNT(*) FROM jobs
   WHERE status IN ('queued', 'running')
     AND (idempotency_key LIKE 'onbsync:%' OR idempotency_key LIKE 'onbhist:%')
   GROUP BY job_type, status;
   ```

3. 如果旧 Worker 开启了自动历史重算，还要等以下查询返回 0。旧 Worker 会在同步 Session 结束之后派发历史分析，前两项暂时为空时仍有可能继续创建任务。

   ```sql
   SELECT COUNT(*) AS legacy_history_pending
   FROM onboarding_sync_sessions AS s
   JOIN watch_binding_state AS b ON b.user_id = s.user_id
     AND b.revision = s.binding_revision AND b.provider = s.provider
   WHERE s.state <> 'superseded' AND s.historical_analysis_reason IS NULL
     AND (
       SELECT COUNT(DISTINCT stage) FROM onboarding_sync_stage_coverage
       WHERE session_id = s.session_id AND stage IN ('historical_raw', 'auxiliary')
         AND status IN ('completed', 'completed_with_gaps')
     ) = 2
     AND NOT EXISTS (
       SELECT 1 FROM historical_metrics_recompute_runs AS m
       JOIN historical_recompute_runs AS c ON c.run_id = m.calibration_run_id
         AND c.user_id = m.user_id AND c.binding_revision = m.binding_revision
         AND c.bundle_fingerprint = m.calibration_bundle_fingerprint
         AND c.state IN ('completed', 'completed_with_gaps')
       WHERE m.user_id = s.user_id AND m.binding_revision = s.binding_revision
         AND m.created_at >= s.created_at AND m.state IN ('completed', 'completed_with_gaps')
         AND m.published_at IS NOT NULL AND m.output_fingerprint IS NOT NULL
     );
   ```

4. 重查在途 Job 后，按正常的镜像 pin 流程运行 `k8s/deploy.sh apps`。新 API 和 Worker 就绪后，删除此次切换的临时环境覆盖值并等待 API 滚动完成，恢复首次同步入口。

   ```sh
   ssh test 'sudo -n k3s kubectl -n stride set env deploy/stride-api STRIDE_WORKER_API_FEATURES_SYNC_DATA_AT_ONBOARDING-'
   ssh test 'sudo -n k3s kubectl -n stride rollout status deploy/stride-api --timeout=300s'
   ```

后续发布按日常流程执行。旧 Session 状态从新接口退出，已导入的活动、健康数据和已有记录保留。

在 Admin Dashboard 核对「首次同步」和「历史补齐」两条 Run 已关联，再用 `GET /api/users/me/onboarding/sync` 核对近期数据、历史数据和历史分析的 readiness。

## 首次同步后的历史重算

当 Worker 的 `STRIDE_WORKER_RUNTIME_HISTORICAL_RECOMPUTE_ENABLED` 和 `STRIDE_WORKER_RUNTIME_HISTORICAL_METRICS_RECOMPUTE_ENABLED` 均开启时，`onboarding_backfill` 在历史数据与比赛识别完成后运行历史校准和历史指标重算。两个步骤沿用同一上海日期与冻结校准结果，缺项完成允许接力。任一执行开关关闭时，流水线标记相应历史分析步骤为跳过。新建 Run 在重算步骤收尾后补齐列表的路线形状。历史重算失败时，路线形状等待该步骤重试恢复后再生成。形状生成失败时记录缺口，并允许单独重试。已有 Run 沿用创建时的步骤顺序。

发布新的步骤顺序前，先完成兼容版本的滚动部署，核对全部 API 和 Worker 实例均按 Run 保存的步骤名查找执行定义。新顺序启用后的回滚目标须保留该兼容逻辑，以便继续处理已创建的 Run。

新数据导致历史重算输入作废时，Runner 可在同一 Run 内从历史校准重新推进。超过自动重跑预算或 Job 重试耗尽时，在 Admin Dashboard 查看 Run 的失败步骤和错误码，结合重算表的 `supersede_reason` 定位原因。确认绑定和数据稳定后，可用 `POST /api/users/me/onboarding/sync` 的 `{"retry":true}` 重试。单独运行历史重算的内部 Job API 仍可使用。

在 `historical_metrics_recompute_runs` 核对 `published_at`、`output_fingerprint` 和终态，然后用首次同步状态接口验证 `readiness.historical_analysis`。同一绑定、日期和输入的有效发布结果可以被复用。发布结果的缺项会显示为「已就绪（有缺项）」。

历史校准每 30 个自然日把快照、配速与心率区间、逐日台账和检查点放在一个事务里提交，Worker 中断后从最后一个已提交的日期续跑。一次校准里每条曲线最多读取一次；再次运行直接复用已备妥的活动证据，不再读曲线。排查耗时看该作业的 `result_json.stats`：`queue_wait_ms`、`evidence_prep_ms`、`day_compute_ms`、`batch_write_ms`、`final_freeze_ms` 五个阶段耗时，以及 `curve_reads`、`unique_curves`、`evidence_reused`、`evidence_built` 四个计数。中断后续跑的作业只统计本次执行。

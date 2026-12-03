# Go `cmd/api`: watch-management endpoints (GET/DELETE `/api/users/me/watch`)

The Go `cmd/api` so far only *connected* a watch (`POST /api/users/me/watch/login`, ADR 0013). We add the two endpoints that manage an **already-connected** watch — the Python `WatchPage` surface — as a coexisting port with contract parity: `GET /api/users/me/watch` (status) and `DELETE /api/users/me/watch` (disconnect). Manual sync-trigger and single-activity resync stay out of scope (they belong to the deferred sync-endpoints port).

## Decision

- **`GET /watch` returns the exact Python `WatchInfo` JSON** — `{provider, provider_display_name, logged_in, email, device, last_sync_at, capabilities[]}` — so a later browser cutover is just routing. No provider bound → `200` with nulls and `logged_in:false`.
- **`cmd/api` now reads the watch-data MySQL tables** (`activities`, `sync_meta`, `provider_credentials`) to serve status. This *expands* the ADR 0012/0013 framing, where `cmd/api` held only its own app-level tables (`user_profile`, `user_onboarding`) plus RabbitMQ. It is safe because Go owns one canonical MySQL schema shared by writer and reader (ADR 0006): `provider`+`logged_in`+`email` come from `provider_credentials`, `device` from the latest `activities` row (`ORDER BY date DESC LIMIT 1`), `last_sync_at` from `sync_meta[last_sync_time]`, and `provider_display_name`+`capabilities` from the provider registry.
- **`last_sync_at` gets a new writer.** Go's `watch_sync` handler previously stored only the `last_label_id` cursor. The shared `watchsync` handler now stamps `sync_meta[last_sync_time]=now(UTC RFC3339)` on **any** successful sync (one provider-agnostic place). Best-effort: a failed stamp never fails an otherwise-successful sync. Chosen over deriving from job rows because `sync_meta` is durable per-user state that survives job-row pruning.
- **`logged_in` stays presence-only** (`len(provider_credentials.secret) > 0`), matching Python's `is_logged_in`. No "token expired / re-authentication required" state — detecting expiry needs a live provider round-trip on the status hot path and new frontend UX. Credential-health is a deferred, separately-designed feature.
- **`capabilities` reflect the Go registry, not Python.** Go's COROS adapter currently advertises only `sync_hrv_detail` (push/delete are unimplemented placeholders), so `GET /watch` returns fewer chips than Python for COROS. This is honest to the Go implementation rather than a hard-coded parity list.
- **`DELETE /watch` deletes the `provider_credentials` row and resets `watch_ready→false`, retaining all synced data.** No credential row → `400` (nothing bound); a row exists → delete it and return `200 {ok, provider}`. Because Go has no `config.json` default-provider state (binding *is* the credential row), Python's `409` "bound-but-not-logged-in" case cannot arise, so it is not implemented. Disconnect clears credentials directly via a store method; `Provider.Logout` stays a no-op for now (there is no server-side token to revoke).
- **Disconnect clears watch state, not onboarding completion.** `DELETE /watch` deletes credentials, resets `watch_ready`, and clears the vestigial `onboarding_run_id`, retaining synced data. It deliberately **leaves `completed_at` alone**: onboarding completion derives from the profile rather than from owning a watch (ADR 0013), so unbinding a watch must not push an already-onboarded user back into onboarding.
- **Handlers extend the existing `userRoutes` registrar** (ADR 0013), reusing the authed group + user-tier JWT. `display_name`+`capabilities` are fetched through a new `ProviderInfo` port satisfied by a cmd-layer adapter (mirror of `providerLoginAdapter`), keeping `internal/api` free of `provider`/`registry` imports.

## Consequences

- **Coexistence follow-up:** the frontend still calls per-provider `/coros/login`+`/garmin/login`; routing must continue to respect the `coros_ready → watch_ready` frontend compatibility tracked in ADR 0013.
- **Capability divergence is visible:** until the Go COROS adapter implements push/delete, the WatchPage would show fewer capability chips under Go than under Python. Acceptable during coexistence; closes as adapters gain features.
- **`Provider.Logout` remains dead code.** When a provider grows real server-side session revocation, disconnect should route through `Logout` instead of the direct store delete.


## 首次绑定奖励（#1183）

`POST /api/users/me/watch/login` 通过数据源的登录验证后，会在同一事务保存凭据和绑表状态，记录首次绑定事实，发放一次 5 分并写入 `earn_watch_bind` 流水。现有绑表响应保持原有字段，客户端通过 `GET /api/users/me/points` 查询到账。解绑、重绑以及另一数据源沿用同一砺跑账号的发放记录。凭据刷新、建档、完成 Onboarding 和后台同步各自沿用原有行为。账号注销会删除首次绑定事实及对应的积分数据。

# 小程序首次同步验收

新绑表使用统一的 Pipeline + Job。首次同步开关沿用 `sync_data_at_onboarding`。

## 绑表与进入首页

1. 资料保存后可以绑表或跳过。成功绑定时，服务端在同一事务中保存凭据、`onboarding_initial_sync` 和第一条 Job。绑表成功后退出小程序，任务仍会执行。
2. `POST /api/users/me/onboarding/sync` 创建或认领当前绑定的首次同步 Run。重复提交和两端同时操作得到相同的 `initial_run_id`。响应兼容字段 `session_id` 也使用这个 Run ID。
3. 近期同步处理近 90 个上海自然日的活动和近 28 天健康数据。小程序等 `recent_data` 成为 `ready` 或 `ready_with_gaps` 后进入首页，保留 90 秒软超时和「先进入首页」。Runner 在近期原始数据发布后启动关联的 `onboarding_backfill`，历史补齐继续在后台运行。
4. 「手表管理」通过 `GET /api/users/me/onboarding/sync` 只读展示状态、覆盖范围和缺项。同步失败可用 `POST {"retry":true}` 重试失败项，已完成的获取结果继续复用。旧 Session 对应的活动还在历史记录里。

## 真机验收

- [ ] 使用新微信账号和有多年数据的 COROS 或 Garmin 账号。保存资料、绑表并观察首次同步，近期数据就绪后进入首页。
- [ ] 在 Admin Dashboard 核对该用户的 `onboarding_initial_sync` 与关联的 `onboarding_backfill`。首次同步完成后，首页可以打开近期活动查看心率、圈速和轨迹，后台补齐仍可继续。
- [ ] 绑表成功后立即退出，再打开应用或换另一台设备。两条流水线仍只有一组。管理页显示同一个首次同步进度。
- [ ] 核对近期活动窗口、实际健康覆盖，以及超出 90 天的历史活动。正常空档、暂时获取失败和永久缺项各自显示原因。
- [ ] 在测试环境验证同步失败和手动重试。Admin Dashboard 能定位失败 Job，重试继续使用原 Run。已同步的近期活动仍可打开。
- [ ] 测试跳过绑表和安全回跳。跳过绑表可直接进入首页，合法深链回跳到目标页，无效深链进入默认页面。

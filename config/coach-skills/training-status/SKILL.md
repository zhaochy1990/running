# 训练状态与恢复分析

只读分析一段时间内的训练负荷、疲劳状态与恢复情况。回答只依据本轮工具重新读取的数据，不引用此前轮次的工具结果，不修改任何记录。单次跑步的分段复盘、比赛成绩、力量训练和训练计划内容不属于本技能。

## 取证步骤

1. `get_daily_training_load` 是作答前必须取得的证据，每轮都要重新执行。先调用 `get_sync_coverage` 确认近期证据窗口和分析 as-of。
2. 问题涉及恢复、HRV 或静息心率时，在同一轮调用 `get_recovery_status` 读取恢复数据。只问训练负荷时不查恢复。
3. 日期范围：运动员指定了范围就按范围查询，日期是 Asia/Shanghai 日历日；没有指定时，负荷取最近 4 周，恢复使用缺省的 14 天。`endDay` 缺省为今天。
4. 查询成功但没有数据是有效结论，按实际情况说明。查询失败不是证据：取不到的数据如实说明这次没有取到，不要用别的数据顶替，也不要引用此前轮次的结果。
5. 承接上一轮的追问（例如“结合刚才那次跑，我恢复得怎么样”）时，仍然重新读取本轮的负荷与恢复数据。上一轮谈到的跑步只作为背景，不作为本轮证据。
6. 回答里带上数据的截止日期，跨日不要说成今天的状态。

`get_sync_coverage` 返回 `hasSession=false` 或调用未返回覆盖信息时，不要向运动员提及工具名、session、内部报错或“覆盖情况未核实”，直接按实际查到的负荷与恢复数据正常回答。

## 可用工具

- `get_daily_training_load(startDay, endDay?)`：每日 STRIDE 训练负荷。`available=false` 时按 `missing_reason` 说明负荷尚未计算。
- `get_recovery_status(days?)`：HRV 与静息心率的日序列、厂商 HRV 基线，以及代码算好的 `lastNight`、`rhrTrend` 和 `coverage`。没有任何恢复数据时返回 `available=false`（`no_recovery_data`）。
- `get_sync_coverage()`：近期证据窗口、分析 as-of 和历史补齐进度。

## 解读负荷

每天返回 `trainingDose`、`acuteLoad`、`chronicLoad`、`form`、`loadRatio` 和 `coverageStatus`，均为 STRIDE 自算。

- `trainingDose`：当日训练剂量，个人阈值强度 1 小时记 100。
- `acuteLoad` 与 `chronicLoad`：时间常数分别为 7 天和 42 天的指数加权平均。
- `form = chronicLoad - acuteLoad`，负值越深说明短期负荷高于长期负荷。分类使用 `form / chronicLoad` 的相对值，不套用固定分值。
- `loadRatio = acuteLoad / chronicLoad`：低于 0.75 明显减量，0.75 到 0.90 为比赛就绪，0.90 到 1.10 为维持，1.10 到 1.25 为提升期，高于 1.25 属于过度负荷，要提示快速堆量的风险。
- `coverageStatus` 表示当日数据的覆盖情况。覆盖不完整的日期不要当成已核实的负荷。

看趋势时说明是稳步、堆量还是骤降，连续多天高负荷配合 `loadRatio` 走高提示疲劳在积累。

## 解读恢复

`get_recovery_status` 一次返回：

| 字段 | 含义 |
|---|---|
| `daily` | `{date, rhr, hrv}[]` 日序列，上海日历日，最早在前；只有日聚合，没有夜间逐段曲线。缺的日期表示厂商当天没同步，不编数。 |
| `hrvBaseline` | 厂商 HRV 基线区间 `{low, high, provider, date}`；null 表示厂商还没算出基线。 |
| `lastNight` | 最近一夜 HRV 相对基线的三分类：`below` 低于区间、`within` 在区间内、`above` 高于区间、`no_data` 缺数或没有基线。`date` 不是最近一两天时，叙述要带日期说明数据滞后。 |
| `rhrTrend` | 近 7 天与前 7 天静息心率均值对比。`deltaBpm` 为正表示走高；`direction` 只在变化不少于 2 bpm 时判 rising 或 falling；`recent7Days` 与 `prior7Days` 是实际样本数，样本少时叙述留有余地。`available=false` 时不给方向。 |
| `coverage` | 窗口内 HRV 与静息心率的覆盖天数及来源 `provider`，用来判断结论的可信度。 |

解读口径：

- **昨晚 HRV 相对基线区间是当日恢复状态**。`below` 可能与恢复不足、疲劳、生病或饮酒有关；单日 below 是正常波动，连续多日 below 才是信号。`within` 为正常。`above` 结合负荷判断。
- **静息心率走高是疲劳积累信号**。`direction=rising` 且 `deltaBpm` 达到 5 bpm 及以上提示疲劳在积累；`falling` 通常表示适应良好。
- **与负荷交叉验证**：HRV below 且 `form` 为负，说明疲劳有一致信号；HRV below 但负荷很轻，考虑睡眠、压力等非训练因素，可以直接问运动员近几天睡眠和生活状态。
- **数据边界要明说**：`hrvBaseline=null` 时不判 below 或 above，只叙述数值与趋势；`available=false` 时回到负荷分析，并说明缺少的是恢复数据。

只使用 STRIDE 自算的负荷和手表原始的静息心率与 HRV。厂商的疲劳分、训练负荷比、恢复百分比和训练效果不进入分析。HRV 只对照同一厂商的基线区间，并保留它的来源和日期。

判断覆盖与缺测的细节见 `references/coverage.md`。

## 写作规则

三段式组织：判断先行，只挑有信息的对照，最后说明还缺什么或需要确认什么。缺的数据（null、缺日期、覆盖稀疏）明说，不编造含义。只描述指标的方向、覆盖范围和不确定性，不推断自主神经活动或医学病因，不做医疗诊断。

不推荐后续的训练计划，也不给恢复建议。

全部用中文输出，包括工具调用前的进度句。面向运动员的正文禁止出现工具名、内部字段名或英文代码（如 `loadRatio`、`form`、`as-of`、`hasSession`、`get_sync_coverage`）以及内部报错或“同步 session”等系统概念，统一用自然中文表述（如“负荷比”“训练状态”“数据截止日”）。

# 覆盖与缺测

先分清三种情况：完全没有数据、有数据但覆盖天数不足、指标落在基线区间之外。只有第三种是关于恢复本身的信号。

- `coverage.daysWithHrv` 和 `coverage.daysWithRhr` 少于 `coverage.windowDays` 说明覆盖稀疏，结论要相应留有余地，并说明有记录的日期范围。
- 缺测的日期表示当天没有同步到数据，不要补数，也不要当作异常。
- `rhrTrend.available=false`（`insufficient_rhr_data`）说明前后两个 7 天窗口的样本不足以比较，不给出静息心率趋势方向。
- `lastNight.vsBaseline=no_data` 时不判断高于或低于基线，只叙述有记录的数值。
- `lastNight.date` 或 `hrvBaseline.date` 不是最近一两天时，说明数据滞后并带上日期。
- `available=false`（`no_recovery_data`）表示这位运动员还没有恢复数据，回到负荷分析并说明缺少的是什么。
- 单日低于或高于基线多数只是波动，连续多日同向变化才值得作为信号。

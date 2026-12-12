# Gateway 技能包 POC

从仓库根目录运行。使用 Admin 会话的 `STRIDE_ADMIN_TOKEN`、对应的 `STRIDE_ADMIN_ORIGIN` 和 `DEEPSEEK_API_KEY`。传入 testing 运动员 UUID、测试日期、该运动员的活动 ID 和两个已发布的只读技能版本。

```sh
node src/playground/gateway-skill-poc.mjs \
  --athlete "$TESTING_ATHLETE_ID" --as-of "$TESTING_AS_OF" \
  --skill "$RUN_REVIEW_VERSION" --skill "$RECOVERY_VERSION" \
  --question "复盘这次跑步，活动 ID 是 $TESTING_ACTIVITY_ID" \
  --question '结合刚才那次跑，我最近两周恢复怎么样？'
```

技能版本参数格式为 `技能ID@版本号`。DeepSeek 按本轮问题和已发布的包摘要选包，Gateway 按固定版本在 testing 试跑并执行工具。POC 优先将最近的问答带入下一轮，遵循 Gateway 的请求大小限制。每轮输出答复、技能内容摘要、证据状态、试跑 ID 和调用记录。选包模型接收包摘要及用户问题，回答和工具结果由现有 Coach 试跑服务处理。

```sh
node --test src/playground/gateway-skill-poc.test.mjs
```

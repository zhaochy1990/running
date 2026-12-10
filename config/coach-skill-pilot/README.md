# 通用 Coach 技能试点

在仓库根目录执行下面的命令。需要本机可用的 `DEEPSEEK_API_KEY`。演示使用合成运动员、真实模型和内存会话，生成的发布文件放在临时目录。

```sh
pnpm --filter @stride/coach-agent... install --frozen-lockfile
pnpm --filter @stride/coach-agent... run build
pnpm --filter @stride/coach-agent run pilot:skills
```

四轮分别验证跑步复盘、承接上文查询恢复、发布新版提示和新增工具、回滚。输出包含所选技能、发布版本、内容摘要、实际工具调用、耗时和回答。第三轮在流式运行期间切回旧版本，该轮继续使用新版，第四轮使用旧版本。

## 在隔离 Coach API 中试用

1. 在 `skills/<技能名>/SKILL.md` 修改指导。在该目录的 `config.yaml` 维护匹配条件、工具名单、每轮必需查询和参考文件名。参考正文放在同一目录的 `references/`。本试点支持五个只读业务工具和读取本包参考资料。
2. 在 `release.yaml` 设置版本和分给 `qa` 的技能。执行下方命令生成发布文件。
3. 启动隔离的 Coach API 时设置 `COACH_SKILL_PILOT_CATALOG=/tmp/stride-pilot-active.json`。普通聊天和流式聊天走同一个 Coach 图。对话中继续修改源文件、更新版本并重新发布，下一轮会读取新版本。每个版本会保存在同目录的 .releases 归档中，回滚可按版本号执行。

```sh
node src/coach_agent/scripts/publish-skill-pilot.mjs config/coach-skill-pilot /tmp/stride-pilot-active.json
node src/coach_agent/scripts/publish-skill-pilot.mjs --rollback /tmp/stride-pilot-active.json pilot-1
```

配置开启后，普通 QA 使用被分配的技能；未匹配和带结构化目标的 QA 请求返回试点范围提示。比赛策略、训练计划及指定记录的力量复盘继续走原有独立入口。首次加载要求发布文件有效，运行中读到无效文件会沿用最近加载成功的版本。试点通过同目录原子替换在单实例发布，持久化版本管理和多实例发布见[完整设计](https://github.com/zhaochy1990/stride-devops/issues/1210)。

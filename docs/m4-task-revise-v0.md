# M4 人工确认后的任务修订 v0

## 目标

`coder task status` 能把 PR 的 CI/review 反馈拉回本地，但它明确不自动把评论喂给模型。这个切片补上闭环中仍由人控制的一步：操作者阅读状态、patch 和 evidence 后，显式运行

```sh
coder task revise <task-id> --prompt <text> [--output text|jsonl]
```

coder 把这条新指令追加到同一 durable thread，让模型在原有 issue 上下文、既有补丁和工具轨迹基础上继续修改。它适用于 review 后的小幅修正，也适用于操作者发现本地 patch/evidence 不足后的补充要求。

## 安全边界

- `--prompt` 是操作者的显式输入；没有这种输入时命令拒绝运行。coder 不从 issue、PR、review comment、CI 或模型输出中自动推导“应该修订”。
- v0 不自动抓取或注入 GitHub 评论。操作者可以用 `coder task status` 阅读反馈，再自行选择、摘录或改写进 `--prompt`。
- 修订 prompt 的外层产品提示明确说明：如果操作者文本中引用 GitHub review、issue、CI 或其他外部材料，那些引用仍是 untrusted task data，不因为被粘贴进操作者指令就获得更高优先级。这不是“提示注入不可能”的承诺；它只是把权限边界表达清楚。
- 命令复用任务记录的模型、审批模式、预算、fallback、沙箱网络/读写授权和安全策略快照。修订不会静默放宽原任务 posture。
- 不创建 commit、branch、tag 或 PR，不写 GitHub，不自动 merge；修订后的外向发布仍必须等后续 publish 命令由人显式确认。

## durable execution 语义

- 只有 durable thread 到达 input boundary 才允许修订。存在待回答审批、turn-limit checkpoint、outcome-unknown 副作用或先前 invocation 尚未恢复时，命令 fail closed，并提示先用 `coder resume` 检查/回答；不用新输入覆盖未完成状态。
- 新输入使用同一 thread，而不是新 thread：模型能看到原 issue、已有补丁、之前运行过的命令和拒绝/批准的上下文。JSONL 的 `run.started` 继续标记 `resumed=true`，表示这不是初始 invocation。
- headless invocation 结束后复用现有 artifact 写入路径：issue 任务会刷新 `patch.diff`/`patch.json`，并把这次 committed shell 轨迹合并进 `evidence.json`。审批或取消后的恢复语义不变。

## 后续不属于本切片

- 自动选择 review comments、自动总结 CI failure、自动把反馈送入模型。
- 自动更新已发布分支/PR 正文或同步新的 evidence digest；修订后是否发布仍由人显式运行 `coder task publish --update`，安全语义见 `docs/m4-publish-update-v0.md`。
- 交互式反馈选择器、review-thread resolution 查询、批量最小化评论。

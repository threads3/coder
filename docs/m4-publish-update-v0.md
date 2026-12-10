# M4 修订后发布更新 v0

## 目标

`coder task revise` 能让操作者在同一 durable thread 中修订补丁，但已经发布的 PR 仍指向旧 commit 和旧 evidence digest。这个切片补上闭环的最后一步：操作者重新审查 `patch.diff` 和 `evidence.json` 后，显式运行

```sh
coder task publish <task-id> --yes --update [--include-evidence]
```

coder 把当前审查补丁 materialize 成新的单 commit，用 conditional lease 更新已发布分支，并把 PR 正文替换为当前生成的数据最小化 evidence 摘要。修订循环因此保持“操作者显式确认 → coder 写远端”的边界，而不是由模型、评论或 CI 自动更新。

## 安全边界

- `--update` 只适用于已经记录 `published_url`、`published_branch`、`published_commit` 的任务；未发布任务仍走初次 publish。重复不带 `--update` 的 publish 仍只返回原结果，不改远端。
- 更新沿用记录的 branch 和 PR。`--branch` 与 `--draft` 在更新模式下拒绝：branch 是恢复身份的一部分，draft 状态不在本切片改变。
- 仍只支持 canonical github.com 同仓库流程。更新前重新校验 issue、记录的 PR URL、origin 和 pushurl 属于同一个仓库；token 仍只从 `GITHUB_TOKEN`/`GH_TOKEN` 读取，不进入 argv、任务记录、正文或日志。
- PR 必须仍是该 branch 上同一个 open PR。找不到 open PR、PR URL 变化或远端 branch 缺失时 fail closed。
- 远端 branch head 必须等于本地记录的 `published_commit`，或等于 update push 前持久化的 `publish_pending_commits`。pending commits 是 exact object identity，不能把 tree/message 相同当作 provenance：maintainer 可能签名或重建一个内容相同但 commit metadata 不同的对象。除此之外，任何不等都说明 reviewer、维护者或操作者可能已经推送了额外提交；coder 不覆盖，要求人工检查并选择其他恢复路径。
- 新补丁仍先写成 `patch.diff`，再在临时 worktree 中按字节应用和提交。hygiene 排除的依赖文件不会重新进入发布 commit。
- push 使用 `--force-with-lease=refs/heads/<branch>:<remote-head>` 和 `--no-follow-tags`。API lookup 之后的并发写会使 push 失败；即使 lease 被绕过，前面的 head 相等检查也保证 coder 不会有意覆盖非自己发布的提交。

## PR 正文和证据

- 正文仍由 coder 生成，数据最小化规则不变：默认只上传计数、false claims、生成时间和 artifact SHA-256；只有本次显式 `--include-evidence` 才上传成功测试命令的 exact bash input，永远不上传 shell 输出或 assistant claims。
- 更新会替换整个 PR 正文。v0 把正文视为 coder 拥有的生成 artifact，而不是合并人工编辑；需要保留额外说明时应放在 PR comment 或 issue 中。这个限制写入文档，避免误以为 update 会做三向合并。
- update push 前会先把 exact candidate 追加记录为 `publish_pending_commits`；列表覆盖“重试已发起新 push、旧 push 仍在途”的交错。push 成功但 PATCH 正文失败或进程崩溃后，重新运行同一命令是安全的：远端 head 与该 pending commit exact match 时，重试把它视为 coder 自己 outcome-unknown 的更新；若 tree/message 也相同则不再 push，否则可以在该自有 commit 上继续 lease 更新，然后重试同一个幂等 PATCH。保存最终 metadata 前崩溃也可重入。
- `workspace.json` 继续记录最新 `published_commit`，并新增 `publish_updated_at` 表示最近一次显式 update 完成时间；初次 `published_at` 不改写。

## 非目标

- 不自动判断“何时应该 update”，不读取 review comments，不在 revise 结束时自动 push。
- 不支持 stack 多 commit、interactive rebase、fork head、企业版/多 host、GraphQL、review thread 状态同步。
- 不合并或保留手工编辑过的 PR 正文，不更新 draft 状态，不自动评论 issue/PR，不自动 merge。

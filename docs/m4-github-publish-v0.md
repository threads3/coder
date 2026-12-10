# M4 GitHub 审查后发布 v0

## 目标

在 issue intake 和 patch artifact 之后，补上一个不自动发生的交付动作：用户先查看 `patch.diff`/工作区/验证证据，再显式运行 `coder task publish <task-id>`，coder 把完全相同的审查补丁转换成 GitHub 分支和 pull request。

本切片的安全核心不是“能不能开 PR”，而是把外向写操作和模型执行隔离开：模型永远不被要求 commit、branch、push 或开 PR；只有人类在任务结束后显式运行 publish 命令才会写远端。

## 确认策略

- `publish` 本身是一次显式的人为确认；它不从 issue、评论或模型输出中读取“是否发布”的指令。
- 首次实现要求显式 `--yes`，避免把命令名误输或脚本拼接当成审查完成。
- 命令只接受带有 issue 元数据的任务，拒绝普通 prompt 任务；这样 PR 永远能追溯到 canonical issue URL。
- 已经记录 `published_url` 的任务重复执行会返回原结果，不重复 push 或开 PR。

## 威胁模型和边界

- GitHub token 只从 `GITHUB_TOKEN`/`GH_TOKEN` 读取。token 不进入命令行参数、任务记录、patch artifact、PR 正文、日志或 shell history。
- HTTPS push 使用临时 credential helper 文件读取进程环境里的 token；helper 文件本身不含 token，并且只对 canonical `github.com` HTTPS credential request 返回 token，防止 `pushurl`/`insteadOf` 把凭据引向镜像或第三方主机。helper 在命令结束后删除。SSH remote 继续使用用户自己的 SSH 凭据；如果配置单独 `pushurl`，它也必须解析到同一个 canonical GitHub 仓库。
- 只支持 canonical `https://github.com/<owner>/<repo>` 同仓库流程：本地 `origin` 必须解析到 issue 所属仓库。fork/镜像、多 remote、GitHub Enterprise、自动 issue 评论和状态同步仍不属于本切片。
- 任务必须是独立 worktree，`HEAD` 仍等于启动 `base_commit`，且当前 diff 非空。这样 publish 不会把用户手工提交或仓库中无关状态偷偷带进 PR。
- 分支名由 coder 生成或用户显式传 `--branch`；coder 生成时只使用 issue 编号、标题 slug 和任务后缀的安全字符，不把 issue 原文直接拼进 ref。
- PR base 使用 GitHub 仓库的默认分支。当前切片不验证本地 base commit 是否落后；这与普通手工 PR 一样由 GitHub 的 mergeability/review 展示，不在 publish 时伪装成已验证。

## patch 一致性

publish 不直接在原任务 worktree 中 `git add` 或 commit。它先重新提取 `patch.diff`，然后在同一 Git object store 的临时 worktree 中：

1. 从任务 `base_commit` checkout；
2. `git apply patch.diff`；
3. 在临时 worktree 中 add/commit；
4. push 该 commit 到远端分支；
5. 删除临时 worktree。

因此 PR 内容与用户审查过的 patch artifact 字节级一致，hygiene 排除的 virtualenv/依赖文件不会因为 publish 又进入提交。临时 commit 使用仓库已有 Git author/committer 配置；没有配置时明确报错，不伪造用户身份。

## 崩溃恢复

- push 成功但 PR 创建失败或进程崩溃后，重新运行会先查询同一 head 分支是否已有 open PR；有则复用并记录，不重复创建。
- committer timestamp 会让同一补丁在两次 materialize 中产生不同 commit ID，所以恢复不比较 commit ID；它要求远端 commit 在本地 object store 可检查，并且 tree 与完整 commit message 都与当前审查补丁一致。这样既允许时间戳不同，又不会仅仅因为内容树相同就采用一个提交信息不同的陌生分支。
- 如果远端分支已存在但没有 open PR，只有上述 tree/message 一致性成立时才把它视为上次中断的 publish 并继续创建 PR；否则命令 fail closed，不覆盖别人分支。push 使用“仅允许创建”的 conditional lease 和 `--no-follow-tags`，即使 lookup 后有人并发创建同名分支或用户全局启用 tag 跟随，也不会把别人的分支 fast-forward 或顺手发布 tag。
- `workspace.json` 记录 `published_url`、`published_branch`、`published_commit`、`published_at`。这些不是凭据，只是审计元数据。

## 后续不属于本切片

- fork 仓库 head 语法、企业版、多 host、GraphQL。
- 自动评论 issue、自动 merge；手动只读 `coder task status` 的 CI/review 拉取由 `docs/m4-github-status-v0.md` 补充。
- 交互式选择分支名或 PR 正文编辑器。
- 把测试证据作为 PR 的强结构化机器校验；证据呈现的数据最小化设计由 `docs/m4-publish-evidence-v0.md` 补充，仍不替用户声称验证结果。

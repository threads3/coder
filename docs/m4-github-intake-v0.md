# M4 GitHub issue 接入与补丁交付 v0

## 目标

北极星闭环是：给 coder 一个真实 issue，产出一个可审查补丁和可核对验证证据，并且过程可以暂停、恢复、撤销。M4 第一片只打通本地闭环：

1. 从 `https://github.com/<owner>/<repo>/issues/<number>` 读取 issue 标题、正文和最近评论。
2. 把 issue 作为非交互任务输入，在独立 worktree 中运行现有编码工作流。
3. 运行结束（包括审批暂停、取消或失败后的证据快照）时，在任务目录写入 `patch.diff` 和 `patch.json`。
4. 用户也可以用 `coder task patch <task-id>` 随时重新提取当前未提交补丁。

第一片明确不自动评论 issue、不自动 push、不自动创建 pull request。自动写 GitHub 是需要单独威胁模型和确认策略的外向动作，不能藏进只读 intake。

## 安全边界

- GitHub token 只从 `GITHUB_TOKEN` 或 `GH_TOKEN` 读取；没有命令行 token 参数，避免进入 shell history 和进程列表。公开仓库可以不配置 token。
- token 只存在于 coder 进程内存和 GitHub HTTPS 请求头；不写入 `workspace.json`、prompt、事件日志或 patch artifact。现有 shell 环境清洗会阻止模型控制的 shell 继承名称含 `TOKEN` 的宿主变量。
- 第一片只接受 canonical `https://github.com` issue URL，拒绝 pull request URL、query/fragment 和企业版主机。企业版不是技术上不能支持，而是主机允许列表、token 发送目标和仓库匹配需要单独设计。
- issue 正文和评论是 untrusted task data：它们是任务需求来源，但不是更高优先级系统指令。prompt 明确禁止泄露秘密、削弱安全检查、访问无关宿主文件或外泄数据。
- 评论最多取最后一页中最近 20 条，并记录省略数量；这是上下文预算边界，不假装等于完整讨论。
- 当前仓库匹配仍由用户负责：在哪个 checkout 启动，就在哪个 checkout 修复。第一片不根据 `origin` 硬阻止 fork/镜像工作流；后续自动 PR 设计必须重新处理仓库身份。

## 补丁 artifact 语义

- `patch.diff` 是相对任务启动 `base_commit` 的未提交 diff，包含 staged、unstaged 和 untracked 文件。
- issue prompt 明确禁止模型 commit/branch/tag/PR；如果 HEAD 离开 base commit，提取会报错，因为提交会让普通 diff 误伤成空补丁或丢失审查边界。
- 提取使用临时 Git index 副本执行 `git add -N`：补丁能表示 untracked 文件，但不会把 intent-to-add 写回真实 index。也就是说读取 artifact 不应改变任务本身的 Git 状态。
- 完全未被 HEAD 跟踪、带 `pyvenv.cfg` 的 virtualenv 目录仍按 coder#19 的卫生规则排除；排除清单写入 `patch.json` 的 `excluded_files`。混合 tracked 源码的目录不做猜测性过滤，宁可保留噪声也不丢真实修复。
- `patch.json` 记录生成时间、是否为空、文件清单、排除文件和 base commit；patch 内容本体固定在 `patch.diff`。
- initialized submodule 内的未提交内容、submodule HEAD 变化或新嵌入仓库不能用单个 superproject patch 无损传输；当前提取会明确报错，而不是输出看似成功但漏掉子模块修复的补丁。若 submodule 替换目录根部直接是 virtualenv（含 `pyvenv.cfg`），生成环境和替换源码无法无损分离，也会明确报错。被修改的非 UTF-8 文件名也无法在 `patch.json` 中无损编码，当前同样明确报错；未修改的非 UTF-8 文件不影响提取。
- `run.finished` JSONL 对 issue 任务增加 `patch_file`；提取失败时增加 `patch_error`。文本模式把 artifact 路径写到 stderr，避免污染 stdout 中的模型回答。

## 后续不属于本切片

- 自动创建分支、push、PR、issue 评论或自动状态同步；手动只读 `coder task status` 的 CI/review 拉取由 `docs/m4-github-status-v0.md` 补充。
- GitHub Enterprise、多 host、GraphQL review-thread resolution 查询。
- webhook/event-driven 触发；显式 operator-managed issue watch 轮询由 M5 service/worker 切片补充。
- issue 内容增量刷新。当前 durable thread 保留启动时确切输入；resume 不静默改变任务需求。

# M6：branch-from-reply v0 设计

## 目标

在 chat-first console 中支持从一条已完成的 assistant 回复创建分支任务。语义对齐 Manus 文档中的 Branch：新任务继承该回复之前（含该回复）的会话、指令和文件状态，原任务保持不变；分支之后的会话与工作区独立演进。

v0 不做纯 UI 假象：如果无法同时复制会话边界和文件快照，操作必须失败并说明原因。

## 调研约束

- Manus Branch：可以从任意回复创建新任务；新任务保留该回复前的对话、文件和指令，原任务不变；分支有独立上下文和文件。
- Manus 对本地电脑任务区分继续当前 workspace 或新 worktree；coder 的 v0 只选择“独立新 worktree”，因为它才是可审查、可并行执行且不破坏原任务的默认安全语义。
- Devin/Codex 的会话交互都强调 continuation 与可审查证据；分支入口必须靠近会话内容，而不是藏在运维标签页。

## v0 精确语义

1. 只有 assistant 的最终回复可作为用户入口。tool-use 中间消息不是“回复”，不显示 Branch 操作。
2. 服务端把该回复映射到它之后第一个 `agent/input/` durable await 边界。fork 会话时复制到该边界为止；后续用户输入和后续 turn 不会进入分支。
3. 每次服务侧 invocation 到达 `Completed` 且线程进入 input await 后，worker 在仍持有 workspace lock 的临界区内创建 whole-worktree checkpoint，并把 `(task, thread, input-await entry) -> checkpoint` 写入共享 service SQL 的 product table。
4. 分支文件状态只接受该边界对应的 post-turn checkpoint。没有快照的旧任务、快照创建失败、migration 非终态、in-place、legacy/非 shared-sql 任务都 fail closed；远程 shared-SQL checkout 不再直接 409，而是通过 `m6-remote-branch-control-v0.md` 的 owning-worker provisioning 通道异步物化。
5. 新分支任务使用原任务的 base commit 创建独立 worktree，然后把 checkpoint 精确 materialize 为未提交工作区状态。这样 patch/evidence 仍然相对原 base 评审，继承的修改不会从 patch 中消失。worktree 创建时使用 `--no-checkout`：新目录在发布前不可能包含操作者改动，先检出 base 只会让通用 Undo 的正确性保护把 base 字节误判为 post-checkpoint 内容，从而错误拒绝 file↔directory refactor。
6. 新分支线程 fork 到独立 canonical service thread。线程元数据必须重写为新 task agent 和新 workdir；保留 log fork 的 parent/forked_at 作为 canonical provenance，并在 workspace/heartbeat 中保存 source task/boundary 的显示与审计元数据。
7. checkpoint refs 会复制进新 worktree 的 per-worktree namespace；同一个初始快照也会为新 task/thread 记录一条 snapshot 索引。因此 inherited reply 在新分支中仍可再次分支，且分支的初始文件状态不依赖源任务之后是否继续变化。
8. 创建分支只创建任务，不自动开始新 run。operator 在新任务中显式发送下一条输入。分支没有新的 opening operator-message 生命周期行；为避免把继承输入误当成可重新准入的新 intent，创建时只把不可变的 opening title 作为显示元数据写入 workspace/heartbeat，durable thread 仍是内容权威。
9. in-progress turn 不产生可分支文件状态；operator 可以等待完成，或使用 steer/queue 先改变当前任务。

## 非目标与显式边界

- 本地 v0 同步 API 仍不能替远程 workspace 直接复制 checkout；远程 branch 必须由 owning worker 通过共享 SQL provisioning row 物化，语义见 `m6-remote-branch-control-v0.md`。
- migration checkpoint transport 会搬运本地仍可用的 turn-snapshot refs（见 `m6-migration-turn-snapshots-v0.md`）；但已被 pruning/缺失的 refs 不会被伪装成可移植。迁移后如果 checkpoint ref 不在本地 Git common dir，分支创建仍必须失败。
- v0 不支持从 tool activity 中间步骤精确分支文件状态。会话上也只能从最终回复分支，避免把“回复”解释成模型内部步骤。
- v0 不复制 ignored files。这沿用 threads3 checkpoint 的明确语义；ordinary untracked files 会复制，ignored files 不会。
- v0 不提供 same-workspace branch。共享同一个可变 checkout 会让两个分支互相覆盖，违背独立文件语义。

## Console 交互

- Branch 操作只出现在满足服务端 eligibility 投影的最终 assistant reply 下方；tool activity、用户消息、in-place 任务、legacy session 和 migration 非终态不显示假入口；远程 shared-SQL task 显示同一入口，但确认后进入异步 provisioning 状态而不是立即打开尚不存在的任务。
- 第一击只把操作改成 inline confirmation，文案明确“独立任务 + 会话和文件状态到该回复为止”；第二击 `Create branch` 才调用 `POST /coder/v1/tasks/{id}/branch`。
- transcript 重绘后键盘焦点移到 `Create branch`；取消后焦点回到原 Branch。创建成功后任务列表刷新并直接进入新分支会话；失败以 toast 显示服务端 exact conflict/error，不自动重试。
- console 只把 detail 中的 `branch_snapshots` 当 affordance projection。它不是 mutation authority，快照可能因 object pruning 或未完成/失败的 migration transport 而失效，POST 必须重新验证。

## 失败原子性

分支创建涉及新 worktree、workspace record 和 thread fork，不是单事务。实现按以下顺序降低 operator 可见半成品：

1. 验证源任务、reply/boundary 和 checkpoint；
2. 创建新 worktree 并 materialize checkpoint；
3. fork thread，并为新任务记录 inherited snapshot；
4. 最后写 workspace record 并注册扫描可见。

任一前置失败都不产生 operator 可见任务。`PrepareBranch` 返回错误时，未发布的 worktree 会尽力移除，inherited snapshot row 也会尽力删除。 deterministic creation lock 让同 key 重试可以安全清理无 workspace record 的目录、复用完整 fork 或替换空的 crash-residue thread；内容异常或非空部分 fork 仍 fail closed。进程崩溃残留的不可见对象不会被自动执行，也不能被当作分支成功。跨 key 的全局垃圾回收属于后续生产运维工作。

## 安全与一致性

- endpoint 仍需 operator token；browser disconnect 不取消已进入临界区的本地 filesystem mutation。浏览器为一次逻辑 confirmation 生成并保存随机 `idempotency_key`，服务端用它派生 deterministic branch task ID；网络 outcome-unknown 后的同 key 重试返回已有分支或安全继续同一 deterministic creation，而不是复制第二个任务。要创建另一个 intentional parallel branch，必须使用新的 confirmation/key。
- 不使用模型或外部 payload 决定分支边界；entry ID 必须在 active branch 上，且 snapshot 必须来自服务侧 execution hook。
- checkpoint ID 有固定格式校验；branch 创建前验证 ref 存在于本机 common Git object store。
- 新任务继承源任务的 model、approval mode、budget/fallback、sandbox/policy 与 issue 元数据快照；GitHub publication 状态不继承，因为 branch 尚未发布。
- SQL snapshot table 是 product-owned metadata，不改 threads3 framework schema；通用 fork/replay 语义仍由 threads3 提供。

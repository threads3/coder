# M6：远程 branch-from-reply 控制面 v0

## 目标

让 operator 在任意控制台上对远程 worker 拥有的 task 创建 branch，而不是要求 operator 登录 owning worker 或把远程 branch 伪装成本地 UI 状态。branch 仍然是真实、独立的 task/workspace/thread/checkpoint：共享 SQL 只承担跨机器控制面，文件状态和会话历史永远由 owning execution domain 的 worker materialize。

## 非目标

- 不做跨机器共享文件系统，也不假定控制面能直接 SSH/HTTP 到 worker。
- 不把 branch 请求写成普通聊天 input；控制操作不能污染会话、抢占 run 或绕过 queue placement。
- 不在 v0 支持 in-place workspace、legacy 非 shared-SQL thread、迁移中的 checkout，或自定义目标 placement。branch 首先在 source 当前 owning placement 创建，因为 checkpoint Git objects 只保证存在于该 domain。
- 不承诺 mixed-version worker fleet 能理解新 provision kind；同一 service scope 的 worker/control-plane 必须运行兼容版本，否则 fail-closed。
- 不把 provisioning row 当作 workspace/thread 权威。完成状态只是生命周期证据；workspace.json、durable thread 和 checkpoint refs 仍是真实审计权威。

## 设计

1. 复用 `coder_service_provisions` 作为“worker-materialized task creation”控制通道，并新增 `source_kind="branch"`。这不是普通 remote intake：`source` 是 source task ID，`prompt`/model/approval 等 intake launch 字段必须为空，branch workspace 从 source workspace record 继承不可变 launch policy。spec 只额外携带 exact `branch_source_thread`、`branch_boundary_entry` 和 `branch_checkpoint`，防止 worker 因控制面/磁盘状态交错或 source 之后再次 fork 而 materialize 另一个回复点。
2. branch task ID 仍由 source task、boundary 和浏览器/operator 提供的 idempotency key 确定性派生。相同 key 的网络重试收敛到同一个 provision row/workspace；不同 key 表示 operator 有意识地创建另一个独立 branch。row 已经 completed 时重试返回 existing；failed 时同 key 的再次 POST 或 Workers 面板的显式 Retry 都是人工 retry；pending/provisioning 时返回当前异步状态，不制造第二个 mutation。cancelled 表示 operator 已放弃这次 logical mutation，同 key 不复活；console 会清掉该 key；reload 后也会用同一 deterministic hash 对账 terminal provision row 并退休对应 key，之后再次点击 Branch 是有意识的新 branch。
3. 控制面验证 shared-SQL 中可验证的边界：source 是 shared-SQL 非 in-place task、assignment active 且目标 placement 不是本机、没有 unresolved migration、reply boundary 合法、turn snapshot 成功且 checkpoint 非空。控制面不能验证远程 Git object，因此 object availability 永远由 owning worker 在 mutation 前重新验证；缺失/pruned ref 使 provision failed，而不是在控制面假装 branch 已创建。
4. owning worker 在 scan/provisioning loop 中 SQL compare-and-swap claim row。执行时重新打开 source workspace、重新读取 assignment/migration/snapshot，并验证当前 assignment 仍等于 row target 和本 execution placement；然后复制 checkpoint commit/index/meta refs、把 checkpoint materialize 成新 worktree 的 uncommitted state、fork durable thread 到 boundary、记录 inherited snapshot、发布 workspace.json 并注册 service workspace。branch HEAD 保持 source base，保证 inherited changes 仍出现在 patch review 中。
5. branch 不产生首个 run，因此 `run_id` 为空只对 `source_kind="branch"` 合法；普通 intake 仍必须完成 durable queue admission 才能 completed。partial workspace recovery 沿用 provisioning lock 和 deterministic task ID：没有 workspace.json 的目录是 provision-owned creation scratch，可清掉重试；已发布 record 只有字段与 exact spec/provenance 匹配才能复用，绝不覆盖不相关证据。
6. migration/decommission 边界保持 fail-closed。unresolved migration 使 branch admission/execution 拒绝；placement decommission 与 provision admission/retry 继续使用同一 lifecycle lock。迁移完成后，failed branch provision 的显式 retry（同 key POST 或 Workers 面板 Retry）可按 source 当前 active assignment 重新定向；pending/provisioning row 与 migration start 的并发交错不能保证全序，因此 worker 执行前的 assignment/migration recheck 是权威边界。
7. console 对 remote shared-SQL task 显示同样的人工确认式 Branch affordance。POST 返回 accepted/pending 时不清除 idempotency key、不立即打开不存在的 task；UI 在 provisioning 状态里显示 branch creation，完成后 task 出现在 session list，失败后显示 exact worker error 并允许人工 retry。local task 的同步 created/existing 行为保持不变。

## 崩溃和并发语义

- SQL row、Git refs/worktree、thread fork、workspace.json 不是单事务；v0 的诚实边界是 deterministic identity + compare-and-swap claim + exact recovery，而不是伪造成 atomic。
- worker 在 claim 后崩溃会由 stale-claim requeue 恢复；同一 execution domain 的本地 provisioning lock 防止 renewal stall 造成的并发 materialization。
- browser disconnect 不取消 worker mutation。operator 看到 202/pending 后刷新页面仍能通过 provision row 和 deterministic task ID 恢复状态。
- failed 不自动热循环；只有 operator 再次 POST 同一 branch 或点击 Retry 才重试；Workers 面板对 branch row 的 Retry 会重读 source 当前 active assignment，避免迁移后仍投向旧 placement。取消只适用于 pending；claimed/completed/failed 不被伪装成可撤销。

## 验证

- 单 worker integration：远程 assignment 的 POST 只写 provision，owning worker scan 后创建真实 branch；文件、thread parent/fork boundary、snapshot、opening title 与本地 branch 语义一致。
- 幂等/恢复：同 key 重复 POST 不重复创建；stale claim requeue 后 partial scratch 被清理；已发布 metadata 不匹配时 fail-closed。
- 边界：missing/unhealthy snapshot、pruned checkpoint ref、legacy/in-place、migration active、assignment moved、placement decommissioned。
- console：remote branch affordance、pending/error 状态、完成后出现在 session list；真实 Chrome 和 Electron 回归。
- PostgreSQL/MySQL provision schema smoke，完整 race/vet/staticcheck。

# M5：单宿主 service/worker v0 边界

## 目标

北极星要求 coder 的运行可以安全暂停、恢复、审查和撤销。M5 的第一步不是直接做 Web 控制台，而是证明并固定服务化执行边界：多个 coding workspace 可以由一个 `x/serve` worker 服务执行，同时 REST 线程投影、审批恢复和 coding agent 的真实执行写入同一份 durable thread log。

本切片实现：

- 新增 `coder serve`，在 loopback 地址提供 threads3 原生 REST/SSE 内核。
- 新启动任务记录在共享 SQLite thread store 中；`coder resume`、`coder task revise` 和 service worker 可以使用同一份会话日志。
- service 使用同一个 SQLite 数据库中的 durable SQL queue；worker 崩溃后未确认的队列项可以重新租用，线程写所有权由 SQL lease 跨进程保护。
- 每个任务 workspace 作为一个 service agent 暴露，agent 名为任务 ID。
- service 创建 thread 时通过 `ThreadMetadata` 写入精确 `workdir`；`x/code` 对共享 store 中缺少 workspace 绑定的 thread fail-closed。
- 每次 invocation、streaming、resume 或 reconcile 都持有对应 workspace 的 coder 锁，避免 service 与 CLI 同时修改同一 checkout；steering 只写 durable 会话 inbox，不直接接触 checkout。
- 服务要求本地 operator bearer token；token 只写入 `operator-token` 文件，不打印到终端。

## 明确非目标

v0 仍不是完整托管 worker 池：

- 不自动接收 GitHub issue，也不创建任务 workspace；任务仍由现有 `coder -p` / `coder --issue` 命令创建。
- 不实现 Web 控制台；只暴露 REST/SSE。后续控制台应使用这组 API，而不是绕过 durable log。
- 只支持单宿主 SQLite/loopback。多机 worker 调度、TLS/OIDC、多租户 quota 和远程 sandbox 是后续切片。
- 服务启动后创建的**已有任务之外的旧 JSONL 会话不会迁移**。`workspace.json` 空 `session_backend` 表示 legacy per-project JSONL；新任务写入 `session_backend: shared-sql`。legacy workspace 仍可被 service 用于新 thread，但旧 thread 不会出现在 SQL store 中。
- 当前扫描发生在 service 启动时。新增任务后需要重启 service 才会注册为 agent；动态注册和任务 intake 属于下一片。
- `coder serve` 不替换人工发布/审批边界；REST approve/reconcile 只是同一 durable approval 机制的服务入口。

## 存储布局

共享数据库为：

```text
<state>/threads3/sessions/service/coder.db
```

它同时保存：

- `log.NewSQL` 的 durable thread log；
- `serve.NewSQLQueue` 的 run queue 和共享 run rows。

该路径故意位于 threads3 `sessions` 子树内。`x/code` 已对整个 sessions 子树做 shell 读拒绝；把数据库放到 config 目录其他位置会让离线 shell 的宽宿主读视图看到 transcript/审批内容。

operator token 默认是：

```text
<state>/threads3/sessions/service/operator-token
```

文件权限为 `0600`，原子创建。默认路径同样在 shell 拒绝读取的 sessions 子树内，避免 worker 中的 shell 命令把服务控制面凭据读入模型上下文。不要用命令行参数传 token。

## 线程和主体模型

v0 是单 operator 模型，固定主体为 `local/operator`。新 CLI 任务的 thread ID 形如：

```text
local/operator/<task-id>
```

这使 CLI 创建的 thread 与 REST 认证命名空间一致。新任务还把 durable agent identity 写成任务 ID；否则 CLI 线程会记录泛化的 `coder` agent，service 无法安全判断它属于哪个 workspace。service 的 token 具有本地 operator 的 admin scope；多租户隔离不是 v0 能力。

REST 创建 thread 时，`x/serve` 生成 `local/operator/thread-*`，然后由 coder 的 `ThreadMetadata` 钩子写入 agent 对应 workspace 的绝对 `workdir`。空 thread ID 会在钩子中 fail-closed，因为 workspace 绑定必须稳定可审计。

## Workspace 执行互斥

`x/serve` 不知道 coder 的 workspace 锁语义；这层产品策略在 `internal/t3` 的 locked agent wrapper 中实现。锁只覆盖一次实际执行：

- queued `Invoke` 和 streaming invocation：锁覆盖整个 iterator/调用生命周期；
- `Resume` / `Reconcile`：锁覆盖该操作；`Steer` 不加 workspace 锁，因为它只写会话 inbox/input，真正消费 steering 的 active invocation 已持有锁；
- run 因审批暂停并返回后锁释放，因此 operator 可以恢复审批。

这与 CLI 使用同一个 crash-released workspace lock。它不是分布式放置调度器；多机器 worker 需要后续引入共享 placement/lease 语义。

## 恢复和崩溃语义

- thread log 的 SQL writer lease 跨进程唯一；另一个进程不能在 lease 有效期内写同一线程。
- queue lease 过期后任务可被其他 worker 重新租用；重复执行依赖 `agent.Input.Key` 和 durable replay/效果对账，不靠 worker 内存状态。
- service 关闭会先停止 x/serve worker，再关闭已构造的 workspace agent，最后关闭数据库，避免正在 unwinding 的执行失去 process manager 或 store。
- 未完成模型流仍遵循 threads3 的 durable recovery 语义；`coder resume` 用空输入继续原 invocation，不注入替代 prompt。

## 后续切片建议

1. 动态任务注册和一个显式 service intake API：输入 issue/prompt，创建 workspace、线程和 queue item。
2. Web 控制台：复用 REST/SSE，不直接读 SQLite，不绕过审批。
3. 多 worker 放置：在共享 queue 上增加 workspace-aware placement，而不是仅靠本地文件锁。
4. TLS/OIDC 或多租户 principal 后再开放非 loopback listener。

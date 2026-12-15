# M6：migration 搬运 turn-snapshot checkpoint refs v0 设计

## 目标

`coder_service_turn_snapshots` 已经把“某个 input-await 边界可分支”映射到 post-turn whole-worktree checkpoint，但 checkpoint commit/index/meta refs 是 per-worktree Git refs。migration 如果只搬运当前/restore-audit checkpoint，迁移完成后 SQL 仍声称存在可分支快照，本地对象库却没有对应 refs，branch API 只能 fail closed。

本里程碑补齐这个语义缺口：迁移包显式搬运 turn snapshot 所需的 Git checkpoint refs，使迁移后的本地 branch-from-reply 在对象可用时继续工作。

## 核心语义

1. 共享 service SQL 中的 snapshot row 是跨 execution domain 已共享的元数据，不需要放进 migration package，也不能把 package 当成第二权威。
2. migration package 需要搬运的只是这些 row 指向的本地 Git objects/refs：`refs/worktree/threads3/checkpoints/<id>`、`<id>-index`、`<id>-meta`。
3. export 读取该 task 全部 successful snapshot rows 的 distinct checkpoint IDs。`checkpoint` 为空或带 `error` 的 row 本身不可分支，不产生传输需求。
4. 对 successful row：
   - ref 在 source object database 中完整存在时加入 bundle；
   - ref 已缺失时跳过，因为该快照在 source 上本来就已经不可分支；迁移必须保持这个状态，而不能因为历史 Git maintenance 让整个 checkout 永远不可迁移；
   - checkpoint ID 格式非法时 export fail closed，因为这是共享 SQL 元数据损坏，不能与“对象已被 pruning”混淆。
5. 同一个 checkpoint 可能同时是 migration current checkpoint、restore-audit checkpoint、inherited branch snapshot 或多个 turn snapshot；manifest 只记录一次。
6. import 继续沿用现有严格语义：manifest 中列出的每个 checkpoint 的 commit/index/meta refs 必须全部 materialize 到 target per-worktree namespace，缺一即失败；不会用 SQL row 的存在伪装对象存在。
7. 迁移后 branch API 仍重新验证 boundary、snapshot row、checkpoint 格式和本地 object availability。migration transport 只解决对象可达性，不改变 branch admission。

## 边界与失败策略

- 该设计不实现远程控制面直接创建 branch；migration 完成并把 routing authority 移到 target 后，branch 仍在 owning worker 本地执行。
- 需要实际搬运的 checkpoint 数量仍受 migration package 固定上限 `serviceMigrationPackageMaxCheckpointIDs` 和 SQL artifact 64 MiB compressed transport bound 限制。该上限只在过滤 source 已缺失 refs 后适用；已经不可分支的历史 metadata 不会让整个 checkout 永久不可迁移。snapshot metadata scan 还有更大的固定上限 `serviceMigrationSnapshotMetadataScanLimit`，超过后或可用对象仍超 transport cap 时 migration 明确失败，而不是静默丢弃新快照或假装传输完成。增量 object transport、snapshot GC/compaction 属于后续生产运维工作。
- unlock/rollback 不删除已经 fetch 到 target object database 的 snapshot objects。它们只是不可见的内容寻址对象和 per-worktree refs；routing 回 source 后不构成执行权威。对象清理属于后续 Git maintenance。
- ignored files 仍不属于 threads3 checkpoint 契约；migration 不改变这个边界。

## 验证

- 单元测试证明 export manifest 包含可用的 turn-snapshot checkpoint，并跳过已经缺失的历史 ref。
- 端到端 synthetic two-placement migration 测试证明： migration 完成后 target worktree 能解析 snapshot 的 commit/index/meta refs，console detail 仍投影同一快照 affordance，并且 target branch API 可以从迁移前的 assistant reply 创建真实 branch。
- 现有破坏性 import 安全顺序不变：先验证 package 和 refs，再创建/记录 target safety checkpoint，最后 Undo 和写 mutable metadata。

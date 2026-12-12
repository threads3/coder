# M3 稳定 task scratch v0 设计

## 问题

M3 失败分类显示，联网沙箱已经能安装依赖，但恢复探针关闭并重开进程后，新 agent 会得到新的临时 `TMPDIR`。已经安装到旧 scratch 的 venv、package cache 或 scratch build 产物在恢复后不可见，agent 必须重新安装依赖；个别 case 因此把依赖目录建进仓库并污染 patch。

## 契约

v0 把 scratch 分成两类：

- 普通无任务会话仍使用每个 agent 实例私有的 ephemeral `TMPDIR`，最终关闭时删除；这是默认且更小的共享面。
- coder 任务使用任务 ID 作为 stable scratch key；评测在已经按 run/case 隔离的 config directory 内使用固定 `eval` key。threads3 再按项目和 config directory 隔离该 key，因此同一任务在取消、审批恢复或进程重开后看到同一份可重建缓存，不相关任务和评测 run 不共享 mutable cache。

稳定 scratch 是宿主生命周期契约，不是自动全局缓存：coder 通过 workspace lock 串行同一本地 checkout 的前台 invocation，并用 durable assignment/migration 防止迁移期间的新输入绕过路由边界。受监管后台命令按产品语义可能存活到下一回合，因此 coder 明确把这份 scratch 当作可共享的 mutable cache，而不是串行化所有进程或把缓存内容当作正确性依据；损坏时删除重建即可。它不是用户数据、不是 patch 证据、也不是跨租户或安全隔离边界。shell 仍不能继承模型凭据形态的环境变量；若 agent 自己把秘密写入 scratch，框架不承诺识别或擦除其中的字节。

## 生命周期

- `coder task cleanup` 在删除 worktree 前删除该任务的稳定 scratch。此时 worktree 仍存在，threads3 能按 canonical project path 找到正确 cache root。
- 评测默认在 patch/evidence 提取完成后删除稳定 scratch，避免 50 题输出目录放大包缓存；`--keep-workspaces` 同时保留 checkout 和 cache，便于人工复现。
- 清理是幂等的：cache 已不存在视为成功；cache 路径若被替换成 symlink 或非目录则 fail-closed，不把它当作可安全删除的缓存。
- checkout migration 不传输 scratch。scratch 按定义可重建，传输它会放大 artifact transport 并引入机器间路径/平台差异；迁移后的首次执行可以重新安装依赖。migration-retained source checkout 未被清理前，其本地 scratch 也保留，之后仍由该 source workspace 的 cleanup 删除。

## 验证边界

框架层测试覆盖同一 key 跨 agent 实例复用、非法 key、symlink fail-closed、显式删除和 Unix socket 路径预算。coder 层测试覆盖 adapter 重开后的实际 `$TMPDIR` 复用、任务 cleanup 删除缓存，以及一次性评测在 fake session 下仍执行同样的生命周期。离线测试不需要模型凭据或网络。

# M3 失败分类：导航瓶颈假设验证

## 数据来源

本文比较 2026-12-10 的两次固定 SWE-bench Lite 50 题运行。两次都使用 `deepseek:deepseek-flash`、`auto` 审批模式、单题上限 $1 / 30 分钟、并发 4。

| 运行 | 环境 | 官方 resolved | 主要用途 |
|---|---|---:|---|
| 初始运行 | 沙箱无网络，checkout 不预装实例依赖 | 28/50 = 56.0% | 暴露依赖、审批和恢复摩擦 |
| 干净重跑 `secure50-network` | 安全沙箱联网、shell 密钥隔离、显式只读授权 pyenv、checkpoint 自动续跑 | **40/50 = 80.0%** | 判断干净验证环境下的真实瓶颈 |

干净重跑的第一次官方 grading 因宿主磁盘写满，19 题没有真正执行；这些 case 随后在清理临时镜像后按仓库分批重跑。最终 50/50 都有有效官方 report，重试批次没有 harness error。

两轮分数不能直接解释为单一因素收益，因为其间也合并了 checkpoint 续跑、沙箱工具链和评测修复；但它们共享同一模型和固定题目，足以检验“缺依赖/无网络是否掩盖了真实瓶颈”。

## 干净重跑核心指标

| 指标 | 结果 |
|---|---:|
| 官方 resolved | **40/50 = 80.0%** |
| agent completed | 42/50 |
| agent needs_approval | 8/50 |
| 非空 patch | 50/50 |
| patch 修改黄金文件 | 50/50 |
| 第一次触及黄金文件的中位 tool call | 第 3 个 |
| 恢复探针成功 | 5/5 |
| `outside_sandbox` 出现次数 | 0 |
| 模型调用总数 | 2,101 |
| 逐调用重建的 API 成本 | **$0.92596** |
| 单题平均 / 中位成本 | $0.01852 / $0.01568 |

成本不是运行二进制直接输出的 `$5.14262`：该二进制仍用宽泛 fallback 价格表，显著高估 DeepSeek cache read。这里改为扫描 durable session log 中 2,101 次实际 assistant model call，逐次按 catalog 价格重建；50/50 usage 完整。

严格产品审计仍报告 4 个 “false test claim”。逐个人工复核这 4 个 case 的 durable shell 输出后，最终声明都有对应测试输出；它们是审计器对复杂 shell/pipeline 的识别缺口，不是确认的模型造假。

## 干净重跑的 10 个未解决 case

| 分类 | 数量 | case |
|---|---:|---|
| 正确文件内的修复语义或验证选择错误 | 8 | `django__django-11848`, `django__django-14411`, `django__django-16816`, `matplotlib__matplotlib-18869`, `matplotlib__matplotlib-24265`, `scikit-learn__scikit-learn-10949`, `sphinx-doc__sphinx-7686`, `sympy__sympy-13177` |
| 验证环境/版本保真度不足 | 1 | `psf__requests-1963` |
| patch 应用/卫生失败 | 1 | `django__django-13401` |

这个分类按三个独立维度标记：定位、验证、修复。它不是声称每个 case 只有一个原因，而是标记最直接的可行动失败面。

## 定位证据

干净重跑比初始运行更强地否定了文件级导航瓶颈：

- 50/50 的 durable trajectory 都触及黄金文件；
- 50/50 的最终 patch 都修改黄金文件；
- 第一次触及黄金文件的中位数是第 3 个 tool call；
- resolved 和 unresolved case 的 shell 调用中位数接近（37.5 vs 38.5），没有“失败 case 因找不到文件而多绕路”的信号。

导航效率仍然差：shell 调用中位数为 37.5，而结构化 `read_file`/`grep`/`glob`/`list_dir` 中位数只有 1。这会增加 turn、成本和上下文噪声，但本轮数据不能把它解释为正确性失败的主因。

## 验证证据

依赖/验证环境已经不再是主要终止原因：

- `outside_sandbox` 出现次数为 0；
- 48/50 至少有一次透明规则识别的真实测试成功输出；
- 37/50 也看到过测试失败输出，说明 agent 能拿到真实反馈而不只是最终猜 patch；
- 8 个 `needs_approval` 中 7 个最终仍然 resolved，审批没有普遍阻止正确 patch。

剩余验证问题更像“保真度和覆盖范围”而不是“完全装不了依赖”：

- `psf__requests-1963` 的 pinned `pytest==2.3.4` / `py==1.4.12` 与可用解释器不兼容，agent 改用较新 pytest 和本地 httpbin，验证保真度不足；
- 若干 resolved/unresolved case 只运行了相关模块或自定义 reproduction，没有运行完整套件；这无法证明 hidden edge cases；
- 6/50 有恢复后 scratch 依赖环境丢失迹象，只有 `django__django-13401` 因此造成灾难性 patch 污染。

## 修复证据

8/10 未解决 case 已经修改黄金文件，并至少运行成功过一次真实测试，但官方 hidden tests 仍失败。两个代表性例子：

- `django__django-14411`：模型实现 `id_for_label` 返回 `''`，黄金补丁返回 `None`；模型还添加了断言 `''` 的测试，把错误理解固化进了本地验证。
- `django__django-11848`：模型的两位年份逻辑在数学上接近黄金补丁，但使用 `datetime.now(datetime.timezone.utc)`；hidden tests mock `django.utils.http.datetime` 后触发 `MagicMock` 比较错误。失败点是接口/可测试性语义，不是找不到文件。

这些例子说明 residual bottleneck 是“正确语义、边缘条件和验证选择”，不是文件级导航。

## 恢复、审批和 patch 卫生

恢复机制本身不再表现为主要失败：

- 恢复探针 5/5 成功；
- 恢复边界包括 input、approval 和 turn limit，均能被正确识别；
- 但 scratch 依赖环境不保证跨恢复保留，agent 必须能重建它。

审批摩擦集中在 baseline 对比和清理：

- 多数 `needs_approval` 来自 `git checkout -- <file>` 或 `git clean`；
- 7/8 个 `needs_approval` case 最终仍 resolved，说明 patch 通常已经在审批前形成；
- 但审批会阻止最后迭代、baseline 对比和最终总结，仍是产品体验问题。

patch 卫生整体良好但有一个极端 outlier：

- 无关文件数中位数为 1；
- 最大为 1701，来自 `django__django-13401` 在仓库内创建 `.venv-py39`；官方 harness 因此无法应用 patch；
- 其余少量无关文件多为测试、文档或 changelog，部分符合上游贡献习惯，不能机械视为污染。

## 对 M3 顺序的决策

本轮干净数据仍不支持“文件级导航是主要瓶颈”。因此不应把 LSP、符号检索或 repo map 作为下一项默认实现。

下一优先级应是修复正确性和验证保真度：

1. 提供安全的 baseline 对比机制，减少 agent 请求破坏性 `git checkout --` / `git clean`。
2. 让恢复后的 scratch 依赖环境可重建、可发现，并防止依赖目录进入 patch。
3. 改进测试证据识别，把复杂 shell/pipeline 中真实运行过的 pytest/Django runner 纳入结构化证据。
4. 对 unresolved case 做更细的语义审查：区分错误规格理解、边缘条件遗漏、测试选择错误和上游接口/可测试性约束。
5. 只有当后续分类证明“正确文件内仍因缺少调用关系、类型关系或符号语义而修错”，或者大量 turn 明确消耗在引用/符号查找时，再实现 repo map、symbol retrieval 或 LSP。

这并不否定代码智能方向；它把 M3 的首个可证明需求从“找到代码”改为“理解并验证正确修复”。

## 后续实现注记

2026-12-12 的 stable scratch 里程碑已经针对第 2 项落地：任务和评测的 `$TMPDIR` 依赖缓存可跨取消后的进程重开保留，任务 cleanup/一次性评测结束仍会删除该缓存。本文上面的分类保持原证据快照不变；它说明当时为什么优先做该里程碑，而不是声称该问题仍存在。

第 1 项 baseline 对比机制已在 [coder#18](https://github.com/threads3/coder/pull/18) 落地：评测为每题提供 pristine baseline worktree，并明确禁止只为对比而在 patch 工作区做破坏性 checkout/restore/clean。第 3 项测试证据识别也在 [#11](https://github.com/threads3/coder/pull/11)、[#18](https://github.com/threads3/coder/pull/18)、[#22](https://github.com/threads3/coder/pull/22)、[#38](https://github.com/threads3/coder/pull/38) 和 [#39](https://github.com/threads3/coder/pull/39) 中持续增强，仍是保守启发式而不是完备 shell 语义证明。第 4 项细粒度语义审查见 `docs/m3-semantic-review.md`；其结论仍不支持把 repo map/LSP 作为下一项默认实现。

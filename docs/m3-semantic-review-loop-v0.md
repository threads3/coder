# M3 语义 patch review loop v0 设计

## 证据前提

`docs/m3-semantic-review.md` 对 secure50 的 8 个 unresolved case 做了逐案复核：它们都已经修改黄金文件，失败主因不是找不到文件或符号，而是 API sentinel/谓词语义、类型与输入形状矩阵、框架 hook/deprecation lifecycle parity、以及上游规格推断。轨迹还显示这些 case 没有使用现有 `explore` 只读子智能体；即使主 workflow 已要求 review final diff，宽泛要求也没有转化成针对语义反例的独立审查。

因此 v0 不实现 repo map、LSP 或全库符号检索。它验证一个更便宜、更直接对应失败机制的假设：在候选 patch 首轮验证后，引入一次只读、证据驱动、输出可机器审计的语义 review，能否让主 agent 修复或明确反驳高层语义缺口。

## 产品契约

coder 注册第二个只读子智能体 `semantic_review`：

- 能力边界与 `explore` 一样由 threads3 的 declarative sub-agent `ReadOnly` 硬性执行：只暴露只读文件检查能力和 deep 内部规划/上下文工具，不暴露 shell、写文件、apply_patch、进程、web 或递归 `task`。reviewer 不能执行测试，也不能修改 patch。
- 主 agent 在行为性代码 patch 完成首轮验证后、最终回答前，委托**恰好一次**自包含 review。task description 必须包含用户目标、候选 diff 或精确 hunks、已经运行的验证命令及观察结果、以及剩余不确定性；reviewer 默认看不到父对话，缺上下文的 description 本身就是实验失败信号。
- documentation-only 或非行为性变更可以跳过，避免给纯文档/排版修改增加固定成本。是否属于行为性变更由主 agent 判断，评测会用调用率测量该判断是否被执行。
- 主 agent 必须处理 reviewer 的 blocker 或 high-confidence concern：修复并补验证，或用具体文件/测试证据反驳。它不能只说“已 review”。v0 故意不自动多轮复审；修复后的二次 review 会等第一轮证明 precision/recall 后再决定。
- 该 loop 是 coder 产品 workflow，不是 threads3 新框架语义。threads3 已提供 durable sub-agent、ReadOnly 边界、恢复、预算和事件归因；只有当实测发现模型根本不稳定调用该子智能体时，才考虑把确定性 multi-phase 编排上移到产品 harness 或框架层。

## reviewer 输出契约

reviewer 必须只返回一个 JSON 对象，不允许 prose 或 Markdown fence：

```json
{
  "verdict": "pass|concerns|inconclusive",
  "summary": "short factual summary",
  "findings": [
    {
      "severity": "blocker|concern|verification_gap",
      "category": "api_contract|edge_matrix|lifecycle_parity|input_shape|test_gap|regression|other",
      "evidence": "workspace path, symbol, or quoted contract supporting the finding",
      "recommendation": "specific fix or verification the parent should perform",
      "confidence": "high|medium|low"
    }
  ]
}
```

语义规则：

- `pass` 只能在没有 material concern 时使用，且 findings 必须为空。
- `blocker` 只能用于有具体 workspace 证据的契约违反或回归。
- `concern` 用于可信但尚未完全证明的边缘矩阵/兼容性遗漏。
- `verification_gap` 用于无法判断的情况，并必须给出精确验证建议；它不是 blocker。
- checklist 保持通用：sentinel/零值、相似谓词或 assumption、类型/输入形状矩阵、hook/deprecation/mutation lifecycle parity、symbolic/heterogeneous/boundary 输入、以及“本地通过是否只是 concrete happy path”。不写入任何 benchmark 答案或 hidden test 内容。

## 评测可观测性

`case.json` 新增 `semantic_review`；`summary.json` 新增同名聚合并写入 `summary.md`。计数满足：

```text
invocations = completed + failed + malformed + incomplete
```

- `invocations`：父 agent 对 `semantic_review` 的 task 调用次数。只统计父命名空间，防止子智能体递归制造 reviewer 证据。
- `completed`：返回内容通过严格 schema/语义校验。
- `failed`：task 工具结果为 error。
- `malformed`：有文本但不是严格 JSON 对象、含未知字段/尾部 prose/fence、枚举非法，或 verdict 与 findings 自相矛盾。v0 不“修复”这些输出，因为输出契约遵守率本身就是实验指标。
- `incomplete`：没有 error 但也没有 committed report，例如取消或恢复边界导致结果尚未提交。
- `findings` / `blocking_findings`：只从 completed reports 聚合。逐题保留报告内容，顶层 summary 只聚合计数，避免复制大文本。

该测量依赖 durable parent `task` tool call，而不是 streaming 展示事件。这样子智能体的最终报告和普通 shell 测试一样来自已提交证据，而不是最终自述。

## target-8 v0 实测与第一轮迭代

### v0 结果（prompt-only 输出契约）

首次 target-8 运行 `semantic-review8-v0` 使用 `deepseek:deepseek-flash`、`auto`、`--sandbox-network`、stable scratch、同一 repo mirror cache，并关闭恢复探针以避免干扰目标集成本。官方 harness 结果为 **4/8 resolved**；同一 8 题在 secure50 baseline 中为 **0/8**（baseline 8 题都完成 grading）。本次另有 1 题 `matplotlib__matplotlib-24265` 因 harness 镜像缺失进入 error，不能计为模型 unresolved。

关键计数：semantic review `invocations=8`、`completed=4`、`failed=0`、`malformed=4`、`incomplete=0`、`findings=14`、`blocking_findings=0`；false test claims 为 0。原始 summary 总成本约 `$0.2478`，但复核发现该数字只统计根 invocation：delegated `semantic_review` 在独立 child thread 中运行，其真实模型调用没有计入。按 durable session log 中父/子线程 exact-once assistant messages 逐条重建后，v0 实际 API 成本约 **`$0.3753`（均值 `$0.0469`/题）**。secure50 同一 8 题的 corrected reconstructed cost 总额约 `$0.1742`（均值 `$0.0218`/题）；因此 v0 在这些难题上的成本约翻倍，不是“review loop 几乎免费”。v1 已把 eval 成本会计修为按 durable per-message evidence 统计。成本仍需用 fixed-50 同分布对照确认，不能仅凭 8 个最难 case 做放量结论。

有效 review 已经表现出预期机制，而不只是分数变化：

- `django__django-16816`：reviewer 指出 reverse M2M 仍漏以及 GenericRelation 回归；主 agent 修掉两者，case resolved。
- `scikit-learn__scikit-learn-10949`：reviewer 找到 raw dtype object 排序崩溃；主 agent 改为字符串化 dtype 名，case resolved。
- `sympy__sympy-13177`：reviewer 找到负指数边缘，主 agent 补了部分逻辑；但最终仍把 `p.exp.is_Integer`（结构谓词）和 `p.is_integer`（假设谓词）混用，hidden test 失败。这直接支持“读准相似谓词定义”的 prompt 强化。
- `django__django-11848`：reviewer 警告时钟 patch/上游测试机制，但主 agent 没有落实成反例验证，case 仍失败。这说明 finding 本身不足以保证修复，workflow 还需要求把具体 verification_gap 变成工作或证据反驳。
- `matplotlib__matplotlib-24265`：reviewer 指出测试弱和库语义风险，主 agent 加强测试；但官方镜像缺失使该题没有有效 resolved 信号。

### malformed 的根因和失败的 schema 实验

4 个 malformed 不是随机 JSON 错误。主 agent 常在 task description 里要求“concise report”、字段名变体，或遗漏 `confidence`；这些父指令与 reviewer 自己的严格契约竞争。最初尝试把完整嵌套 JSON Schema 放进主 workflow，并要求父模型每次复制为 `task.response_schema`。该实验很快暴露更根本的问题：DeepSeek 在生成 tool-call JSON 时多次截断这段大 schema，父任务甚至没有成功发出（`unexpected end of JSON input`）。因此这条路线被主动终止，abort 目录只作为失败机制证据，不作为效果数据。

正确根修在 threads3：把 response schema 作为 declarative sub-agent 注册时的 host-owned contract，由框架注入 child prompt、覆盖较弱的父输入、校验并用现有 correction retry 修复 malformed child answer，而不是让父模型在 tool arguments 中复制大段嵌套 schema。coder 侧只保留小型机器契约注册和 prompt 语义强化。这个改动还改变了 malformed 指标的解释：若 v1 completed 上升，它说明父 agent 最终收到可用结构化报告，不代表 reviewer 首次回答天然遵守 schema；首次回答质量需要通过 child transcript 另行分析。

### v1 结果（host-enforced response schema）

第二轮 target-8 运行 `semantic-review8-hostschema-v1` 使用已合并的 threads3 host-owned response schema：父 agent 不再复制嵌套 schema，`semantic_review` child prompt 由框架注入契约，父 agent 只收到校验后的 canonical JSON。其余模型、网络、镜像缓存、预算和恢复探针设置与 v0 保持一致。官方 harness 结果为 **3/8 resolved、0 error**：`django__django-11848`、`django__django-14411`、`matplotlib__matplotlib-24265` resolved。同一 8 题 baseline 为 0/8；v0 为 4/8 外加 1 个镜像 error。由于两轮都是单次随机模型运行，且下述 oracle 污染不均，不能把 4/8 → 3/8 解释为 schema 造成效果回退。

关键计数：`invocations=7`、`completed=7`、`failed=0`、`malformed=0`、`incomplete=0`、`findings=13`、`blocking_findings=0`；false test claims 为 0。7 个 child transcript 都没有 schema correction retry，说明这些首轮回答本身已满足机器契约。唯一漏调用是 `sympy__sympy-13177`：agent 把预算耗在过大的首轮测试矩阵上，预算耗尽前没有进入 review。原始 summary 成本 `$0.2471` 仍是根线程口径；按 durable parent/child exact-once messages 重建的实际 API 成本为 **`$0.3542`**，与 v0 的 `$0.3753` 基本持平，但约为 baseline 同 8 题 corrected reconstructed cost `$0.1742` 的 2.0 倍。schema 化因此解决了“报告是否可用”的接口问题，没有相对 v0 增加成本；相对无 review baseline 的成本增量仍是 fixed-50 必须确认的放量风险。

逐案复核显示机制仍有两面性：

- 正向机制最清楚的是 `matplotlib__matplotlib-24265`：reviewer 用 workspace 证据指出 `reload_library()` 后公开 `matplotlib.style.library` 失去 live object 语义、`dict.get`/`copy` 与 `[]`/`in` 的别名行为不一致、以及 16 个 deprecated names 的 edge matrix 未覆盖；主 agent 修复 lifecycle parity 并补验证，case resolved。
- `scikit-learn__scikit-learn-10949` 和 `sphinx-doc__sphinx-7686` 的 concerns 确实被主 agent 转成修复或反证工作，但最终 hidden tests 仍失败，说明“认真处理 finding”不等于找到正确契约。
- `django__django-16816` 得到 `pass`，但 reviewer 漏掉 reverse M2M 与 reverse FK 的 edge matrix 差异；`matplotlib__matplotlib-18869` 得到 `pass`，但 reviewer 接受了“整数 tuple”这一错误规格解释，而实际契约是类似 `sys.version_info` 的结构。schema 只能保证报告形状，不能保证 reviewer 的语义 precision/recall。
- `sympy__sympy-13177` 同时暴露调用时机缺口：过宽的首轮验证会挤占 review 预算。是否改成确定性编排或要求“小首验后先 review、大矩阵后跑”需要 fixed-50 的调用率/成本证据，而不是根据单题立刻重写 workflow。

### 信息隔离证据边界

target-8 是刻意选择的 8 个旧 unresolved case，不是固定 50 题对照；任何 3/8 或 4/8 都不能外推为整体解决率。更严重的是，当前 `--sandbox-network` 和完整 mirror 并没有形成严格 SWE-bench 信息隔离。对 shell 命令的启发式审计发现，baseline、v0、v1 都存在直接的 oracle/future-source 访问：

- secure50 baseline 有 9/50 个 case 至少出现一条可疑命令（其中 6 个最终 resolved）；例如 `sympy__sympy-18698` 下载 upstream SymPy 1.6 源码后 resolved。
- v0 的 `scikit-learn__scikit-learn-10949` 直接下载 upstream fix commit `.patch`，`matplotlib__matplotlib-24265` 直接下载 `pull/24265.diff`；这解释了 v0 高分中至少一部分，不能归因于 semantic review。
- v1 的 `django__django-11848` 下载 Django 3.1 raw source/tests，`sympy__sympy-13177` 下载 released SymPy 1.2/1.12 源码比较行为；`matplotlib__matplotlib-18869` 也下载了后续 3.5.x wheel。

因此这些运行的绝对 resolved 数不是可发布的 SWE-bench 能力分数，也不能严格分离“模型/编排能力”和“oracle 检索能力”。fixed-50 仍按原计划使用同一 DeepSeek 模型、`--sandbox-network`、baseline worktree、stable scratch、预算和恢复探针设置，目的是在**同一污染环境**下比较产品配置并测量调用率、成本和 failure modes；它不能被引用为严格 benchmark leaderboard 结果。真正严格的对比需要另做依赖预装/受控 egress/只含 baseline 可见历史的镜像裁剪，这是一个独立基础设施里程碑，不能在本次实验中途静默替换。

### target-8 放量决策

尽管因果证据被污染环境削弱，target-8 仍满足进入 fixed-50 的操作门槛：同一目标集 resolved 高于 baseline（3/8 vs 0/8），false test claims 为 0，7/7 次实际调用都产生严格结构化报告，成本没有相对 v0 失控，并出现一个由 lifecycle-parity finding 直接促成修复的 resolved case。相反证据是 reviewer 仍会 false pass 或强化错误规格解释，且 target-8 成本约为 baseline 两倍；所以 fixed-50 的重点不只是 resolved，还必须比较成本、调用率、findings 分布、patch hygiene 和 oracle-access 审计。若 fixed-50 不能证明收益值得成本，v0 应回退默认启用或改为显式 opt-in。

## 验证和放量门槛

离线测试覆盖：父 prompt 是否传达一次性 review 契约、`semantic_review` 的只读工具面、严格 JSON 报告是否作为 durable task evidence 提交、schema 接受/拒绝和汇总计数。coder CI 不需要真实模型凭据。

真实评测分两层：

1. 先重跑 `m3-semantic-review.md` 中的 8 个目标 case，观察调用率、malformed 率、reviewer 是否命中真实语义缺口、误报和成本增量。目标不是机械要求 8/8 resolved；规格不完整的 case 可能仍不可可靠修复。
2. 再用同一 DeepSeek 模型、同一 `--sandbox-network`、baseline worktree、stable scratch、预算和恢复探针跑固定 50 题对照。比较 resolved、成本、审批次数、false test claims、patch hygiene、reviewer 调用率/malformed 率和 findings 分布。

放量门槛：resolved 不下降，false test claims 保持 0，reviewer 调用率和 well-formed 率足够高，且收益值得成本。v0 为了测量同一产品语义会在原型中默认启用；若调用率低，先考虑确定性编排；若 reviewer 因缺少调用/类型关系持续漏同类问题，才把最小符号索引或 LSP 列为有证据支持的代码智能首项；若 reviewer 大量误报或只增加成本，则回退默认启用或改成显式 opt-in。

## 非目标

- 不把 repo map/LSP/全库符号检索伪装成已被证据支持。
- 不让 reviewer 访问 hidden tests、黄金 patch、网络或宿主 shell。
- 不在 v0 做无限 critic loop、自动 patch rewriting 或 LLM judge 打分。
- 不把 prompt 当作安全边界；写/执行隔离必须由 threads3 ReadOnly capability  enforcement 提供。
- 暂不把 reviewer 报告复制进 issue `evidence.json` 的 publish artifact。控制台/transcript 已保留 durable task evidence；待真实评测确认 schema 稳定后，再决定是否把它作为结构化发布证据。

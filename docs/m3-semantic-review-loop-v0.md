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

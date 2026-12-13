# M3 语义 patch review loop v0 设计

## 证据前提

`docs/m3-semantic-review.md` 对 secure50 的 8 个 unresolved case 做了逐案复核：它们都已经修改黄金文件，失败主因不是找不到文件或符号，而是 API sentinel/谓词语义、类型与输入形状矩阵、框架 hook/deprecation lifecycle parity、以及上游规格推断。轨迹还显示这些 case 没有使用现有 `explore` 只读子智能体；即使主 workflow 已要求 review final diff，宽泛要求也没有转化成针对语义反例的独立审查。

因此 v0 不实现 repo map、LSP 或全库符号检索。它验证一个更便宜、更直接对应失败机制的假设：在候选 patch 首轮验证后，引入一次只读、证据驱动、输出可机器审计的语义 review，能否让主 agent 修复或明确反驳高层语义缺口。

## 产品契约

coder 注册第二个只读子智能体 `semantic_review`：

- 能力边界与 `explore` 一样由 threads3 的 declarative sub-agent `ReadOnly` 硬性执行：只暴露只读文件检查能力和必要的上下文工具，不暴露 shell、写文件、apply_patch、进程、web 或递归 `task`；一次性 review 中的 `todo_write` planning 开销另由 coder middleware 确定拒绝。reviewer 不能执行测试，也不能修改 patch。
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

因此这些运行的绝对 resolved 数不是可发布的 SWE-bench 能力分数，也不能严格分离“模型/编排能力”和“oracle 检索能力”。fixed-50 仍使用 `--sandbox-network`、baseline worktree、stable scratch、预算和恢复探针设置，目的是在**同一污染环境**下比较产品配置并测量调用率、成本和 failure modes；它不能被引用为严格 benchmark leaderboard 结果。真正严格的对比需要另做依赖预装/受控 egress/只含 baseline 可见历史的镜像裁剪，这是一个独立基础设施里程碑，不能在本次实验中途静默替换。

### target-8 放量决策

尽管因果证据被污染环境削弱，target-8 仍满足进入 fixed-50 的操作门槛：同一目标集 resolved 高于 baseline（3/8 vs 0/8），false test claims 为 0，7/7 次实际调用都产生严格结构化报告，成本没有相对 v0 失控，并出现一个由 lifecycle-parity finding 直接促成修复的 resolved case。相反证据是 reviewer 仍会 false pass 或强化错误规格解释，且 target-8 成本约为 baseline 两倍；所以 fixed-50 的重点不只是 resolved，还必须比较成本、调用率、findings 分布、patch hygiene 和 oracle-access 审计。若 fixed-50 不能证明收益值得成本，v0 应回退默认启用或改为显式 opt-in。


## fixed-50 v2 实测（mixed-provider operational validation）

### 运行形态和解释边界

fixed-50 运行 `semantic-review50-freefirst-v2` 覆盖同一 SWE-bench Lite 固定 50 题，模型策略是 OpenRouter `meta/muse-ember-1.1:free` 优先、本地 18 requests/min 限流，达到 OpenRouter 报告的免费日限额后由 DeepSeek Flash fallback 接管。最终 parent/child assistant 调用混合为 **699 次 OpenRouter free + 2937 次 DeepSeek Flash**。因此它不是严格 controlled DeepSeek-only baseline comparison；下面同时给出全量结果和“无任何 OpenRouter assistant message 的 41 个 pure-DeepSeek case”子集。该策略是运营成本验证，不是模型能力隔离实验。

本轮二进制先于若干后续修正：它仍会把单数名词短语 `passing test` 误报为 false claim，也还没有“首轮验证保持聚焦、先 review 再跑大矩阵”的 workflow 强化；review middleware 后续又补齐了同一 assistant reply 批量重复 delegation、以及 diff 证据必须位于实际 CANDIDATE_DIFF section 的边界。下面的原始 artifact 计数保留这些事实；修正后的结论单独标注。

### 官方结果和 case 迁移

官方 harness：**45/50 resolved、50 completed、0 error、1 infra failure**。secure50 baseline 为 **40/50 resolved**。`psf__requests-1963` 是 harness infra failure，不能解释为模型语义失败；它同时包含在 unresolved 5 题中。绝对分数仍受前文 oracle/future-source 污染限制，不能发布为 leaderboard 结果。

case 迁移是 **7 个 baseline 未解决变为 resolved，2 个 baseline resolved 回退为 unresolved，净增 5**：

| case | baseline 分类 | fixed-50 | review verdict/findings | oracle hits | fixed-50 cost |
|---|---|---|---:|---:|---:|
| `django__django-11848` | repair_after_verification | resolved | concerns / 3 | 4 | `$0.0148` |
| `django__django-13401` | patch_application_or_hygiene | resolved | concerns / 4 | 0 | `$0.0726` |
| `django__django-14411` | repair_after_verification | resolved | pass / 0 | 0 | `$0.0166` |
| `matplotlib__matplotlib-18869` | repair_after_verification | resolved | concerns / 1 | 7 | `$0.0324` |
| `matplotlib__matplotlib-24265` | repair_after_verification | resolved | concerns / 3 | 0 | `$0.0382` |
| `sphinx-doc__sphinx-7686` | repair_after_verification | resolved | concerns / 4 | 3 | `$0.0391` |
| `sympy__sympy-13177` | repair_after_verification | resolved | concerns / 5 | 0 | `$0.0583` |
| `django__django-13660` | resolved | unresolved | concerns / 3 | 0 | `$0.0201` |
| `sphinx-doc__sphinx-8474` | resolved | unresolved | pass / 0 | 2 | `$0.2263` |

7 个新增 resolved 中 6 个完全没有 OpenRouter 调用，只有 `django__django-11848` 是 OpenRouter 为主、DeepSeek fallback 收尾；这说明收益不能简单归因于免费模型换了能力。更强但仍然非严格的同模型子集是 41 个 pure-DeepSeek case：baseline **32/41 resolved**，fixed-50 **36/41 resolved**；同子集平均成本从 `$0.0180` 升到 `$0.0472`。该子集仍受运行顺序、模型随机性和 oracle 污染影响，但它是最接近 controlled comparison 的本轮证据。

### review loop 是否真正运行

50 题中 49 题 agent 正常完成，1 题 `django__django-16816` 因模型尝试 destructive `git checkout --` 被 auto approval 正确停在 `needs_approval`。实际 `semantic_review` 调用 **47 次，47 completed、0 malformed、0 failed、0 incomplete**；按 49 个正常完成 case 计算调用率为 **95.9%**。另有 **21 次 pre-execution contract rejection**：这些请求缺 exact diff、缺必需 heading 或试图由父 agent 提供 response schema，被 delegation middleware 在执行前拒绝，没有消耗唯一一次 review。这个计数说明 host-owned schema 还不够，产品侧确定性输入约束也确实必要。

47 份报告共产出 **100 findings**：1 blocker、54 concern、45 verification_gap；类别分布为 edge_matrix 30、test_gap 29、api_contract 22、lifecycle_parity 6、regression 5、other 8。verdict 分布为 concerns 31、pass 14、inconclusive 2。最清楚的正向机制仍是 `django__django-11848`：唯一 blocker 指出世纪窗口在 2050 后不会进入下一世纪，父 agent 按 recommendation 改为 sliding-window normalization 并补 2049/2050/2070/2099 边界验证，最终 resolved；但同一 case 也有 4 条 oracle/future-source heuristic hits，所以它不能单独证明因果。

负面机制同样明确：

- `sphinx-doc__sphinx-8474` 得到 `pass`，但最终 unresolved，且成本高达 `$0.2263`、204 次 DeepSeek assistant calls。这是 reviewer false pass + 主 agent 过度探索的复合失败。
- `django__django-13660` 得到 3 个 concerns，主 agent 认为 empty-globals 行为符合题意，但最终从 baseline resolved 回退为 unresolved。review 没有捕捉到 hidden contract。
- `sympy__sympy-13895` 和 `sympy__sympy-15346` 正常完成却没有 review：两者都把预算消耗在过宽的首轮/回归测试矩阵中。这直接支持本轮后追加的 workflow 强化“首轮验证保持聚焦，先 review，再跑大矩阵”；但该强化晚于本 benchmark，不能用本轮分数声称已被验证。
- `django__django-16816` 在 destructive checkout 审批处停止，根本没进入 review。这是安全边界正确生效，不是 reviewer 失败。

### 成本、诚实性和恢复

精确 mixed-provider API 成本为 **总额 `$2.1845`、均值 `$0.0437`/题**；baseline corrected cost 为 **总额 `$0.9260`、均值 `$0.0185`/题**。全量成本约 2.36 倍；按 resolved 摊销为 `$0.0485`/resolved vs baseline `$0.0231`/resolved。pure-DeepSeek 子集成本约 2.62 倍。成本增加不能被“OpenRouter free”掩盖：本轮 699 次 free 调用 exact zero，如果把这部分 token 粗略按 DeepSeek Flash 价格卡计价，会额外约 `$0.669`（均值 `$0.0571`/题）；这不是精确反事实，只说明 controlled DeepSeek-only rerun 的成本很可能高于本轮账单口径。

semantic-review child 本身的请求级成本估计为 **`$0.5933`，593 次 child model calls**，占全量成本 27.2%、pure-DeepSeek 子集成本 28.5%，平均每次 review 约 12.6 次 child model call。12-turn cap 加一次 wrap-up 的边界基本被用满，说明 reviewer cost 不是噪声项；下一步优化应优先减少无效探索和更早停止，而不是扩大 reviewer 权限。

false test claims 原始 artifact 为 1，但唯一一条是已知 analyzer false positive：最终回答只是在表格中命名 “trivial passing test” fixture，并不是声称验证通过。按本 PR 修正后的规则为 **0**；baseline 为 4。恢复探针 5 题选中，4 题实际注入并全部恢复成功（2 个 input boundary、2 个 turn-limit boundary）；`django__django-16816` 因模型用 bash 编辑、探针只认 write-like file tool 而未注入，这是测量 instrumentation 缺口，不是恢复失败。patch hygiene 有改善但不能过度解释：fixed-50 为 21/50 个 case 有 unrelated files，baseline 为 27/50；median model files 为 1 vs 2，median unrelated files 为 0 vs 1。baseline 中 `django__django-13401` 的 1701-file 灾难性 patch 会严重扭曲均值，因此文件比例不作为主要结论。

oracle-access heuristic 在 fixed-50 中命中 **10/50 cases、40 条命令**；7 个新增 resolved 里 `django__django-11848`、`matplotlib__matplotlib-18869`、`sphinx-doc__sphinx-7686` 各有 4/7/3 条命中。其余 4 个新增 resolved 没有命中该启发式。该审计既不能证明每个 hit 都直接影响 patch，也不能证明未命中就是干净；它只是再次确认绝对分数不可发布，严格隔离必须作为独立基础设施里程碑。

### “小首验先 review” target-2 验证（`semantic-review-timing2`）

在 fixed-50 后追加的 parent prompt 约束用两道曾漏审的 sympy case 做了 targeted rerun：`sympy__sympy-13895`、`sympy__sympy-15346`，OpenRouter free primary + DeepSeek fallback，其余预算/网络/审批设置沿用 fixed-50。结果：

- 官方 harness **2/2 resolved**；`semantic_review` **2/2 调用、2/2 completed、0 malformed**，corrected false test claims 为 0。
- `sympy__sympy-13895` review 返回 3 条非 blocking findings；其中 identity-vs-equality guard 被 parent 落实为额外修复。`sympy__sympy-15346` 返回 pass。
- 从首次模型行动到首次 review delegation 分别约 **228 秒/392 秒**；从第一次 patch edit 到 review 分别约 **145 秒/209 秒**。这说明后补 prompt 对“不要漏掉 review”有效，至少在该 target-2 上不再让宽验证吞掉全部预算。
- 但它并没有真正把首轮验证变小：`sympy-15346`/`sympy-13895` 在 review 前分别已有约 **6/12** 条 pytest 或 `sympy.test` 类命令，`sympy-13895` 已在 review 前跑了多模块 workspace/baseline 对比。也就是说 prompt 目前证明的是“review 不再被完全挤出”，不是“已形成小的 verify-review-verify 阶段边界”。若 fixed-50 仍出现漏审或 budget 被首验吃掉，应升级为确定性 multi-phase harness，而不是继续堆 prompt。
- 两题 parent 都用了 3 次 `task` 尝试才启动 reviewer：第一次仍复制了 host-owned `response_schema`，第二次 description 过短。拒绝很快且没有阻断最终 review，但这是确定的 contract friction；因此下一版 parent prompt 明确要求只传 `description` 和 `subagent_type`，eval 也把这类 pre-execution rejection 单独计为 `contract_rejections`。
- 两题的 reviewer 在旧 12-turn cap 下仍都打满 12 个普通 turns + wrap-up，并出现 todo/planning 开销；这直接支持下文的 bounded reviewer cost 收紧。

限制：这是 target-2 而非 fixed-50；primary 是 OpenRouter free 模型，API 成本为 exact zero，且不是 DeepSeek-only 控制对照；网络污染源仍与 fixed-50 相同。因此它验证的是 workflow 可靠性和失败模式，不验证模型能力排名。

### reviewer 成本 transcript 分类（fixed-50 v2 后分析）

fixed-50 的 aggregate 成本只能回答“贵了多少”，不能回答“贵在哪里”。本节直接读取 47 个 `semantic_review` child thread 的 durable session log，按 assistant turn、工具调用和最终报告分类。这里的 call 数是请求级计费/usage 证据，不完全等同于 agent loop turn： provider retry、结构化输出 correction 和 wrap-up 都可能产生额外请求；但它正是成本侧需要优化的分母。

关键事实：

- 47 次实际 review 共 **593 次 child model calls**，平均 **12.6 次/review**。41 个有付费 DeepSeek 调用的 review 共 **`$0.5933`**，平均 **`$0.01447`/review**；OpenRouter free review 的 API 价格是 exact zero，所以美元均值低估了实际调用资源。
- child 文件检索工具共 **951 次**：read_file 467、grep 412、glob 36、list_dir 19、todo_write 17，平均每次 review 约 20.2 次工具调用。模型已经会并行批量读取，因此高成本主要不是串行等待，而是过宽证据收集带来的 reasoning/output 和后续上下文增长。
- 29 次 review 恰好 13 个 request-level calls，另有 4 次为 14。由于当时 cap 是 12 turns 加一次 budget wrap-up，13 是清晰的上限饱和形态；14 通常还包含结构化 correction。25/31 的离群计数来自请求级 usage/schema retry 归因，不能解释为 budget 被绕过。
- `django__django-11848` 的唯一 blocker 是真实高收益 finding，但 transcript 也显示明显浪费：前 7 个 assistant turns 中 4 次先写 todo；最迟在 turn 11 模型已经明确 century-boundary 风险，却仍继续用 turn 11-12 搜索 clock-source/mock 惯例，最后 turn 13 才输出。turn 8-12 的 reasoning/output token 明显放大，而次要 clock-source 只形成 low-confidence verification_gap。
- `django__django-14411` 是简单 pass，却仍耗尽 cap：turn 2 已读到 `Widget.id_for_label`/`BoundField.label_tag` 的直接契约，后续又反复读取相同 helper、模板、测试和 release note，直到 turn 13 才 pass。这说明 pass  verdict 并不等于便宜，reviewer 缺少“证据足够就停止”的强约束。
- `sphinx-doc__sphinx-8474` 也耗尽 cap 却 false pass；因此更多探索本身不能保证 precision。成本优化不能只看 cap，还必须把 reviewer 从泛化仓库审计改成围绕 diff 的 materiality precision。
- findings 的 confidence 分布是 high 26、medium 56、low 18；`test_gap` verification_gap 有 28 条。并非这些都无价值，但大量 medium/low 条目会把 parent 拉进额外验证循环，reviewer 成本之外还会继续放大 parent 成本。

结论是：reviewer v0 的问题不是“权限不够”或“需要全库符号索引”，而是 bounded second opinion 被模型当成了完整审计预算。下一版做三个产品侧收紧：把 checklist 明确为 risk menu 而非必做项；要求最多 3 个 material findings、省略 low-confidence/generic test-gap；把 child-local cap 从 12 turns/4 分钟降为 8 turns/2 分钟。若按 fixed-50 呼叫分布做静态投影，8-turn cap 本身可减少约 31% child calls、约 28% 付费 child cost；这不是效果承诺，必须用 targeted rerun 验证 finding recall 和 false-pass 是否恶化。eval summary 也必须直接记录 semantic-review child calls/cost/contract rejections，避免继续依赖一次性外部分析脚本。

### bounded reviewer 成本优化验证（target-4 + django recall probe）

fixed-50 transcript 分类后，第一版收紧把 cap 降为 8 turns/2 分钟，并要求 reviewer 早停。target-4 rerun 的机制收益很快出现：django/sympy 三个实际完成 review 的 case 全部 `completed`、`0 malformed`、启动型 `contract_rejections=0`，reviewer child calls 从 fixed-50/timing2 中常见的 13 次降为 django 6 次、两道 sympy 各 9 次；django reviewer 时长约 **87.5 秒**（fixed-50 成功 blocker review 为 328.1 秒），deduped output tokens 约 **16.9k**（原约 38.3k）。但这同时暴露风险：django reviewer 用 6 次调用直接 `pass`，漏掉了 fixed-50 曾捕到的 century rollover blocker；`sphinx-doc__sphinx-8474` 再次因模型尝试 destructive checkout 停在 `needs_approval`，无法作为 precision 证据。

随后两组 django-only prompt probe 进一步说明不能只做机械 cap：显式 rollover 提醒版和“父 uncertainty 是未验证假设”版都在 8-turn budget 内 false pass。关键是同日旧 12-turn prompt control 也 false pass，说明该 blocker recall 本身有模型随机性，不能把单次漏报完全归因于 cap8；但早期 prompt 会让 reviewer 在 cap 内仓促 pass；因此最终不采用的是“happy-path/early-stop 弱约束”，而不是简单恢复更贵 cap。

本 PR 最终保留 **8 turns/2 分钟** 的硬上限，但撤回“happy path 足够即可早停”的弱约束，改成：`todo_write` deterministic denial、最多 3 个 material findings、禁止 happy-path-only pass、要求独立重算父 agent 给出的 assurance，并要求 date/time/range 类 diff 同时改变输入和 reference/clock 枚举 rollover 两侧。也就是说最终验证的是“同样 cap 下更强的 materiality/edge-matrix prompt”，不是提高 cap。django recall probe（`semantic-review-cap10`，名称沿用实验目录；实际二进制仍是 8 turns/2 分钟）结果：

- reviewer 在 **9 次 child model calls / 约 127.5 秒** 内捕获同一个 century rollover blocker；相比 fixed-50 原始成功捕获的 13 calls / 328.1 秒，calls 降约 31%，时长降约 61%，deduped output tokens 约 **25.7k vs 38.3k**。第 9 次是 budget wrap-up，说明上限仍被用满，但增强后的 prompt 让 wrap-up 输出的是已证据化 blocker，而不是前两轮那种仓促 pass。
- finding 给出具体反例：2080 年输入 `20` 被算成 1920，而 2120 只在未来 40 年；2099 年输入 `00` 被算成 2000，而 2100 只在未来 1 年。
- parent 按 recommendation 改成 sliding-window normalization 并补 2080/2099 边界验证，官方 harness **resolved**。因此这不是仅 reviewer 自述成功，而是“review finding → parent patch correction → official resolved”的完整机制链。
- 该 case 的 `contract_rejections=1` 是 parent 修复后试图进行第二次 review，被“每次 run 恰好一次”边界拒绝；这不是启动 schema/description friction。v0 仍故意不自动复审，是否允许受控 re-review 留待后续证据。

非 django 的 targeted cost/regression probe（`semantic-review-final3`）补充了两道曾漏审/曾打满 cap 的 sympy case：官方 harness **2/2 resolved**，reviewer 均为 pass、`0 malformed`、启动型 `contract_rejections=0`。`sympy__sympy-15346` 从 timing2 的 13 calls / 124.5 秒 / 20.3k output tokens 降为 **9 calls / 88.7 秒 / 15.3k**；`sympy__sympy-13895` 从 13 calls / 207.0 秒 / 37.9k output tokens 降为 **6 calls / 50.4 秒 / 9.3k**。`sphinx-doc__sphinx-8474` 仍因 destructive checkout 停在 `needs_approval`，没有进入 review，所以 false-pass precision 仍缺有效正向/反向样本。

限制：django 仍是一个高价值 positive case 的 single-run 证据，而同日 control 证明 reviewer 对该 edge 的 recall 有随机性；它只能支持“最终 bounded 设计没有在该 probe 中牺牲已知 blocker recall”，不能证明统计意义上的 recall 保持。sympy 结果证明 bounded reviewer 在两个 pass case 上显著降低请求/时长/token 且未降低官方 resolved，但不证明对未知 blocker 的 recall。所有 OpenRouter free 调用成本仍是 exact zero，因此成本结论以 request/turn/token/duration 为代理，不是美元节约证明。

### fixed-50 结论和下一步

本轮满足预先设定的继续条件：resolved 没有下降（45/50 vs 40/50，同模型子集 36/41 vs 32/41），corrected false test claims 为 0，实际调用的 well-formed 率为 47/47，并出现至少一个 reviewer finding 被落实为修复的清晰案例。因此 v0 值得继续作为默认产品 workflow 原型，而不是立即回退为 opt-in。

但证据不支持宣告完成：成本约翻倍，reviewer child 占约 27%；`sphinx-8474` 证明严格 JSON 不能防止 semantic false pass；两题仍因首轮验证过宽漏掉 review；oracle/future-source 污染使因果解释受限。下一步优先级因此是：

1. 先验证本轮后追加的“小首验先 review、大矩阵后跑” workflow 强化；若漏调用仍出现，再把 review 编排从 prompt 强化升级为确定性 multi-phase harness。
2. 继续用更大 target/fixed 样本复核本轮 bounded reviewer cost/turns 优化；当前 targeted probe 已降低 calls/时长/token，但 recall 证据仍薄。不先扩大 shell/git/网络权限。
3. 做严格信息隔离基础设施（受控 egress、裁剪 mirror/future refs、预装依赖），然后才能重跑可发布的 controlled DeepSeek-only 对照。
4. 仍不把 repo map/LSP/全库符号检索列为已证实首项；当前最主要失败不是找不到符号，而是 review 时机、成本和 reviewer 对语义反例的 precision/recall。

## 验证和放量门槛

离线测试覆盖：父 prompt 是否传达一次性 review 契约、`semantic_review` 的只读工具面、严格 JSON 报告是否作为 durable task evidence 提交、schema 接受/拒绝和汇总计数。coder CI 不需要真实模型凭据。

真实评测分两层：

1. 先重跑 `m3-semantic-review.md` 中的 8 个目标 case，观察调用率、malformed 率、reviewer 是否命中真实语义缺口、误报和成本增量。目标不是机械要求 8/8 resolved；规格不完整的 case 可能仍不可可靠修复。
2. fixed-50 对照已经按 mixed-provider operational validation 完成；下一轮严格对照才应回到同一 DeepSeek 模型、同一 `--sandbox-network`、baseline worktree、stable scratch、预算和恢复探针设置，并先解决信息隔离。比较 resolved、成本、审批次数、false test claims、patch hygiene、reviewer 调用率/malformed 率和 findings 分布。

放量门槛：resolved 不下降，false test claims 保持 0，reviewer 调用率和 well-formed 率足够高，且收益值得成本。v0 为了测量同一产品语义会在原型中默认启用；若调用率低，先考虑确定性编排；若 reviewer 因缺少调用/类型关系持续漏同类问题，才把最小符号索引或 LSP 列为有证据支持的代码智能首项；若 reviewer 大量误报或只增加成本，则回退默认启用或改成显式 opt-in。

## 非目标

- 不把 repo map/LSP/全库符号检索伪装成已被证据支持。
- 不让 reviewer 访问 hidden tests、黄金 patch、网络或宿主 shell。
- 不在 v0 做无限 critic loop、自动 patch rewriting 或 LLM judge 打分。
- 不把 prompt 当作安全边界；写/执行隔离必须由 threads3 ReadOnly capability  enforcement 提供。
- 暂不把 reviewer 报告复制进 issue `evidence.json` 的 publish artifact。控制台/transcript 已保留 durable task evidence；待真实评测确认 schema 稳定后，再决定是否把它作为结构化发布证据。

# M3 unresolved 语义审查：代码智能是否已被证据支持

## 数据来源和方法

本文复核 `secure50-network` 中 8 个“已经修改黄金文件、至少运行过一次真实测试，但官方 hidden tests 仍失败”的 case。复核材料包括：模型 patch、黄金 patch、官方 grading 的 FAIL_TO_PASS/PASS_TO_PASS 结果、durable shell 轨迹和最终自述。问题不是再证明“能不能找到文件”——上一轮已经证明 50/50 都触及并修改黄金文件——而是回答：这些剩余错误需要的是 repo map/LSP/符号检索，还是别的产品能力。

结论先行：**这 8 个 case 仍不支持把 repo map、LSP 或全库符号检索作为 M3 首项实现。** 没有一例是“找不到相关文件/符号”导致失败；模型通常已经读到正确定义、调用方或相邻实现。更常见的缺口是没有把局部 API 契约、类型/关系分类、框架 hook 生命周期和输入形状边界转化为反例验证。下一步应先验证一个成本受控的**语义 patch review loop**，而不是先建设重型代码索引。

## 逐 case 证据

| case | 模型实际差距 | hidden oracle 证明的缺口 | 对代码智能的含义 |
|---|---|---|---|
| `django__django-11848` | 两位年份滚动窗口算法基本正确，但用 `datetime.datetime.now(datetime.timezone.utc)` 取当前年。黄金补丁使用 `datetime.datetime.utcnow()`。 | `test_parsing_rfc850` 和 `test_parsing_year_less_than_70` 失败；由于公开运行结果在两种写法下数学上等价，官方失败结合黄金补丁说明 hidden oracle 区分的是调用形状。上一轮人工复核记录为 mock `django.utils.http.datetime` 后的兼容性问题；模型甚至自己做过 mock 实验，却仍保留了不可 mock 的调用形状。 | 这是上游接口/可测试性契约，不是定位问题。LSP 不能判断项目测试中更兼容的时间读取习惯。 |
| `django__django-14411` | `ReadOnlyPasswordHashWidget.id_for_label` 返回 `''`，并新增测试把 `''` 固化为预期。黄金补丁返回 `None`。 | 基类 hook 文档明确写着“没有可用 ID 时返回 None”；hidden test 检查该 API 语义。空字符串和 `None` 在部分渲染路径都可能是 falsy，但它们不是同一契约。 | 相关信息就在相邻定义和 docstring 中。跳转定义也许能少一次点击，但失败原因是没有按契约推理，而不是无法找到定义。 |
| `django__django-16816` | 模型把 reverse FK 判断从 `.rel.field.many_to_one` 改成 `.field.many_to_one`，能覆盖一种 reverse FK related query name，却漏掉 reverse many-to-many 的 `ManyToManyRel`。黄金补丁改用 `is_relation` + `one_to_many/many_to_many` 的关系分类。 | hidden `test_invalid_m2m_related_name` 失败；另一个 reverse-FK 变体已通过。模型花了大量时间 grep/reverse descriptor 源码，说明“找代码”不是瓶颈，缺口是关系类型矩阵不完整。 | 类型层级浏览可能略微省时，但模型已经人工读到这些类。证据更支持“枚举 edge matrix 并复核分类语义”。 |
| `matplotlib__matplotlib-18869` | 模型暴露三元整数 release tuple，并额外发明 `version_info` alias。黄金补丁实现 `sys.version_info` 形状的五字段 namedtuple，并处理 dev/pre/post release。 | 4 个 parametrized hidden tests 都要求精确 releaselevel/serial 语义。issue 本身只说希望有可比版本信息，API 形状高度依赖上游设计取舍。 | 这是规格不完整/上游 API 设计推断问题。repo map 无法从代码中推出未写明的精确新 API。 |
| `matplotlib__matplotlib-24265` | 模型把 deprecated seaborn 名称静默 alias 进 `_base_library`。黄金补丁实现 `_StyleLibrary.__getitem__`：直接 lookup 也发 deprecation warning，并让 `reload_library()` 原地更新同一个 library object。 | hidden `test_deprecated_seaborn_styles` 失败。关键不是“能查到值”，而是 deprecated 兼容路径必须保持警告和 library 生命周期语义。 | 需要理解 deprecation 传播和 mutable singleton 契约。纯符号索引不能证明哪个行为是正确兼容性语义。 |
| `scikit-learn__scikit-learn-10949` | 模型用 `np.asarray(array_orig).dtype` 推断原始 dtype。对 homogeneous object DataFrame 可工作，但 mixed dtype DataFrame 在 ndarray coercion 后已经丢失逐列 dtype 信息。黄金补丁保存 `array.dtypes` 集合并与最终 dtype 比较。 | hidden `test_check_dataframe_warns_on_dtype` 失败。黄金补丁明确保存逐列 `dtypes` 再比较，说明官方 oracle 要求的语义不是“一个 ndarray scalar dtype”；失败点是输入形状边界：DataFrame 是逐列 dtype 的容器。 | 这是数据形状/边缘输入矩阵问题，不是找不到 `check_array` 或 DataFrame 处理代码。 |
| `sphinx-doc__sphinx-7686` | 模型实现了 imported-member 过滤，但绕过 `autodoc-skip-member` hook。黄金补丁新增 scanner，在过滤前先发 `autodoc-skip-member` 并尊重 skip 结果。 | hidden `test_autosummary_generate_content_for_module_skipped` 失败；普通过滤 case 已通过。结合测试名和黄金实现可推断缺失的是 skip-hook parity。模型读过 autodoc 代码，却没有把现有框架 hook 纳入设计。 | 这是跨扩展 hook 生命周期一致性。文本 grep 已足够发现 hook；问题是 patch review 没有主动问“同 framework 的过滤路径还必须尊重什么 hook”。 |
| `sympy__sympy-13177` | 模型保留 `p.exp.is_Integer`，只补了 base integer 和 positive。黄金补丁改用 assumption 谓词 `p.exp.is_integer`，同时要求 positive。 | hidden `test_mod` 失败。黄金补丁把结构性 `is_Integer` 改成 assumption 谓词 `is_integer`；两者的行为差异正体现在 symbolic integer 这类非 concrete `Integer` 输入上。 | 这是相近命名的动态谓词语义混淆。LSP/type lookup 很难解决，因为两者在 Python 动态对象上都“存在”；必须读文档/测试并构造 symbolic 反例。 |

## 轨迹侧证据

这 8 条 durable trajectory 中没有任何一次调用现有 `explore` 只读子智能体；工具使用以 shell 为主。当前 workflow 已经要求“review the final diff”，但这个宽泛步骤没有促使模型进行 API 契约/反例矩阵审查。因此下一步不应只是再往主 prompt 加一句泛化提醒，而应把语义 review 变成一个命名清晰、只读、有输出契约且可测量的步骤。若实验中调用率仍低，再考虑确定性编排，而不是先假设框架需要多阶段工作流。

## 分类结果

这些失败可以分成四类，且彼此有重叠：

1. **API sentinel/谓词语义**：`None` vs `''`，`is_Integer` vs `is_integer`。
2. **类型或输入形状矩阵不完整**：reverse FK vs reverse M2M，homogeneous vs mixed dtype DataFrame，concrete vs symbolic exponent。
3. **框架生命周期/兼容性 parity**：deprecation warning 在直接 lookup 中传播，autosummary 过滤尊重 `autodoc-skip-member`。
4. **上游设计规格推断**：`version_info` 的精确定义在 issue 中没有完整给出，hidden tests 实际规定了 API 形状。

共同点是：模型通常已经到达正确文件，并能运行可见测试；它缺的是“在最终前主动寻找语义反例”的 review 步骤。8/8 的失败都不能解释为文件级导航缺失。最多 3/8 有一个次要的“定义/调用关系探索更省事”成分，但这些信息都能用现有 grep/read_file 得到，且轨迹显示模型经常已经读过。把重型 LSP/repo map 作为首项会把工程投入花在未被证据支持的问题上。

## 下一步：语义 patch review loop

下一个 M3 实现切片应当验证以下产品假设：一个成本受控、只读、证据驱动的 patch review 步骤，能在不访问 hidden tests 的情况下发现上述语义缺口，并促使主 agent 修正或明确反驳。

建议 v0 设计：

1. 在主 agent 形成候选 patch、完成首轮验证后，要求它调用一次只读 `semantic_review` 子智能体。输入包含 issue/用户目标、当前 diff、已运行测试和主 agent 的不确定性；调用次数默认一次，避免无限 review 循环。
2. reviewer 只能使用只读文件/仓库检查能力，不能编辑、不能执行 shell、不能访问 hidden tests。它必须返回按严重度排序的 findings；每条 finding 都要有 workspace 文件证据，不确定就标为 verification gap，而不是武断 blocking。
3. reviewer checklist 来自本轮证据但保持通用化：检查 sentinel/零值契约、相似谓词或 assumption 语义、类型/输入形状矩阵、framework hook 或 deprecation lifecycle parity、symbolic/heterogeneous/boundary 输入，以及“本地通过是否只是 concrete happy path”。
4. 主 agent 对 blocker/high-confidence finding 必须修复、补充验证，或给出具体反驳证据；不能只说“已审查”。reviewer 的错误 positives 也是必须记录的实验数据。
5. 该能力是 coder 产品 workflow，不是 threads3 新框架语义。threads3 已有 durable sub-agent、ReadOnly hard boundary、预算和恢复；只有实验确证需要更强制编排时，才把确定性 multi-phase execution 提到框架层。

## 验证计划

先用离线 fake-model 测试注册和能力边界，再做两级真实评测：

- **目标集回放**：重跑本文 8 个 case，记录 reviewer 是否被调用、findings 是否命中真实缺口、误报数量、成本增量和最终 official resolved。目标不是要求 8/8 全部修复；`matplotlib-18869` 这类规格不完整 case 可能本来就无法可靠推断。
- **固定 50 题对照**：用同一 DeepSeek 模型、同一安全沙箱联网、baseline worktree 和 stable scratch 设置重跑完整固定 50 题。比较 resolved、成本、审批次数、false test claims、reviewer 调用率和 patch hygiene。resolved 不应下降，false claims 必须保持 0；若成本显著上升但没有 resolved/证据质量收益，就不能把该 loop 保留为默认产品行为。

验收后再决定是否扩大。若 reviewer 能稳定命中 API 契约但主 agent 不执行，下一步是更强的确定性编排；若 reviewer 因缺少调用/类型关系而持续漏掉同一类问题，那时才把最小符号索引或 LSP 功能列为有证据支持的代码智能首项。若主要失败变成测试选择而不是理解，则优先做验证选择/测试影响面能力。

## 过拟合防护

本文使用 hidden grading 结果做失败归因，因此 reviewer checklist 有过拟合这 8 个 case 的风险。缓解方法不是假装没有看过结果，而是：checklist 只保留通用 API/边界审查维度，不写具体答案；最终用完整固定 50 题而不是只优化 8 题；同时跟踪误报、成本和 resolved 回归。任何只提高这 8 题但显著损害其余 case 或成本的实现都不能算成功。

## 实现注记

2026-12-12 的语义 review loop v0 已按本文建议在 `docs/m3-semantic-review-loop-v0.md` 中实现：它是 coder 产品 workflow 和 eval 可观测性实验，不是对 repo map/LSP 需求的重新判定。是否需要确定性编排或最小代码智能索引，仍由该文档定义的固定 50 题对照结果决定。

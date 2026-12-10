# M3 失败分类：导航瓶颈假设验证

## 数据来源

本文分析 2026-12-10 的 DeepSeek flash 固定 50 题运行：`deepseek:deepseek-flash`、`auto` 审批模式、单题上限 $1 / 30 分钟、并发 4。官方 Docker harness 结果为 28/50 resolved；这里只分析 22 个未解决 case，其中 13 个有非空 patch、9 个空 patch。

这次运行有一个已知环境偏差：本地 checkout 不预装各 SWE-bench 实例的 Python 依赖，沙箱默认又无网络。因此它适合暴露产品摩擦，但不能直接当作纯编码能力评估。

## 终态分类

| 终态 | 数量 | 直接表现 |
|---|---:|---|
| 空 patch，停在依赖安装审批 | 9 | 全部在 `pip install`/下载依赖的 `outside_sandbox` 审批处暂停 |
| 非空 patch，停在依赖安装审批 | 3 | 已写出修复候选，但验证依赖安装需要 `outside_sandbox` 审批 |
| blocked：50 turn 上限 | 5 | 全部伴随依赖 hunting、手写 dependency stub 或复制 mpmath/asgiref/sqlparse 等噪音文件 |
| completed 但 patch 错误 | 5 | 到达终局并给出补丁，但官方 hidden tests 未通过 |
| 合计 | 22 | 17/22 的终态或主要干扰直接来自依赖/验证环境 |

关键事实：5 个 turn-limit case 的 patch 都包含依赖 stub/vendored dependency 噪音，而不是纯粹把 turn 花在代码理解上。

## 文件级导航证据

对 22 个失败 case 扫描 durable tool trajectory 中第一次出现黄金补丁文件的位置：

- 19/22 曾显式读取、grep 或以 shell 命令触及黄金文件；
- 第一次触及黄金文件的中位数是第 3 个 tool call；
- 只有 `sympy__sympy-12419`、`sympy__sympy-13895`、`sympy__sympy-15346` 没触及黄金文件，而这 3 题都在 9–24 个 tool call 内停在 mpmath 安装审批，尚未进入正常探索阶段。

13 个非空但未解决 case 中，9 个 patch 已修改黄金文件。剩余 4 个未修改黄金文件的 case 也全都曾触及黄金文件；它们主要被依赖环境或 turn 上限截断，而不是“找不到文件”。

因此，本轮数据不支持“文件级导航是主要失败瓶颈”。更准确的结论是：

1. **依赖/验证环境是第一噪声源和第一终止原因**。它直接造成空 patch、审批暂停、dependency stub 污染和 turn 上限消耗，也剥夺了模型用真实测试反馈修正错误补丁的机会。
2. **正确定位后的修复推理仍是重要失败面**。9/13 个非空失败 patch 已落到黄金文件仍未通过 hidden tests；这说明仅改进导航不足以解决主要正确性问题。
3. **导航效率确实差，但不是本轮可证明的主要正确性瓶颈**。agent 极度依赖 shell 做读取/搜索：resolved case 的 shell 命令中位数为 37.5，failed case 为 27.5；结构化 `read_file`/`grep`/`glob`/`list_dir` 中位数都只有 2。resolved case 反而运行更长、shell 更多，所以不能把 shell 导航量直接解释成失败原因。它更像是普遍成本和 turn 预算消耗，而不是失败-specific 信号。

## 对 M3 顺序的决策

不直接进入 LSP subprocess。原 roadmap 要求“先证明导航瓶颈，再做 LSP/符号检索/repo map”；本轮证据证明的是另一个瓶颈：**可验证执行环境**。

M3 第一步调整为：

1. 先消除依赖环境噪声：让 eval agent 在预装依赖的 per-instance 环境中运行，或提供安全的沙箱内联网/密钥隔离机制；优先选择更接近官方 SWE-bench image 的预装环境。
2. 同时改善 blocked/turn-limit 原因的可观测性，避免把预算、审批和 durable recovery 混在一个状态里。
3. 用修正后的环境重跑固定 50 题，再重复本分类。若那时仍看到大量 turn 花在符号/引用查找，或正确文件内补丁因缺少调用关系理解而失败，再实现 repo map / symbol retrieval / LSP。

这并不否定代码智能方向；它只是把顺序改成先得到能区分“找不到代码”和“修不对代码”的干净实验数据。

## 后续分类 rubric

下一轮每个失败 case 按三个独立维度标记，而不是混成一个原因：

- **定位**：是否触及黄金文件、是否修改黄金文件、第一次触及位置；
- **验证**：是否安装/找到依赖、是否运行真实测试、是否被审批或沙箱终止；
- **修复**：patch 是否触及正确语义点、是否缺少边缘条件、是否引入无关文件。

只有这三类噪声分开后，LSP/符号检索/repo map 的收益才可测量。

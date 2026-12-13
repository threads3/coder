# coder 评测 v0 设计

## 目标

评测 v0 回答一个问题：给 coder 一个真实 GitHub issue，它能否在隔离工作区中产出一个可审查、带验证证据的补丁。第一版固定使用 SWE-bench Lite test split 中确定性抽出的 50 个 Python 真实 issue。它不是完整的 SWE-bench Lite 结果；完整 Lite 评测属于 M2。

## 数据集

`evals/swebench_lite50.jsonl` 是固定数据。生成规则记录在 `scripts/select_swebench_lite50.py`：先按 `(repo, instance_id)` 排序 300 行，再每隔 6 行取 1 行，得到 50 行。这个抽样按仓库近似分层，但难度分布不代表完整 Lite，因此 v0 的解决率只能用于 coder 自身回归对比，不能和榜单数字直接比较。

每行只保存运行和本地指标需要的字段：`instance_id`、`repo`、`base_commit`、`created_at`、`version`、`difficulty`、`problem_statement`、`patch`。其中 `patch` 是上游黄金补丁，只用于粗粒度估计无关修改；它不会复制到被评测的工作区，也不会进入模型 prompt。隐藏回归测试补丁和 eval script 不复制进 coder 仓库，正式评分仍交给官方 SWE-bench harness 从上游数据集读取。

## 执行流程

`coder eval` 是独立无头命令，不走交互 TUI：

1. 读取固定 JSONL，并可按 instance id 过滤。
2. 在可复用的 bare mirror 缓存中拉取目标仓库，再为每题创建独立普通 clone，并 checkout 到 `base_commit`。harness 还会从该 clone 创建一个共享对象库的 pristine baseline git worktree；它在 patch 工作区之外，只用于 before/after 行为和测试对比，默认运行结束后删除。
3. 用 `internal/t3` 打开 coder agent。默认审批模式是 `auto`：工作区写入和沙箱内命令可自动执行，危险命令仍不会静默放行。评测工作区是一次性的；调用者可以显式选择 `yolo` 来测量全自动上限，但这不是默认语义。`coder eval` 接受与普通启动相同的 `--max-*` 预算和 `--fallback-model` 参数，并把它们逐题传入 adapter，因此 benchmark 测到的是同一套产品治理语义而不是评测专用旁路。`--sandbox-network` 会让沙箱内命令可联网安装依赖，同时启用宿主读限制和 shell/Git 密钥隔离；issue prompt 会明确指导 agent 用 `$TMPDIR` 内 venv/target 安装依赖，而不是把缺依赖当作终态或申请 `outside_sandbox`。每题使用按 run/case config directory 隔离的稳定 scratch key，因此这些依赖缓存和 scratch build 产物在恢复探针关闭并重开 session 后仍可用；它们仍是可重建缓存，不是 patch 或用户数据。工作区外工具链用可重复的 `--sandbox-read-root` 显式授予。baseline worktree 会作为窄读写沙箱授权传入 adapter，因此测试可以在其中产生构建 artifact，但 agent 不需要为了 baseline 对比而在真实 patch 工作区执行破坏性 `git checkout --` / `git clean`。工作区相对文件安全规则和凭据隐藏会镜像到 baseline copy，避免“同一份受保护文件因为换了一个 checkout 就可读”。issue prompt 要求 baseline 和 patch 工作区的验证命令分开执行；测试证据审计不会把只发生在 baseline 的通过计为 patch 验证证据。网络 posture 是实验变量，应记录在同一 run 的命令配置中，不要通过 ambient 环境隐式改变。
4. 给模型 issue 原文和明确规则：做最小修复、不要寻找或复制黄金答案、尽量运行相关测试、需要前后对比时使用 pristine baseline worktree、最终只能报告实际观察到的验证结果。行为性补丁在首轮验证后还会触发一次只读 `semantic_review` 子智能体审查；该 review 不能执行测试或修改 patch，其严格 JSON 报告会作为 durable task evidence 被测量。
5. 运行结束后确认 `HEAD` 仍等于基线 commit，再用 `git add -N .` 加 `git diff --binary` 提取未提交完整补丁；如果模型自行提交或改写 ref，该题记为提取失败，而不是误判为空 patch，写成 SWE-bench predictions JSONL。提取补丁时会把“完全未被 HEAD 跟踪”且带 `pyvenv.cfg` 的一次性 virtualenv 目录从 diff 中排除（不删除工作区文件；可在 checkout 根目录或嵌套在源码目录下），防止依赖环境像普通源码一样进入预测补丁；如果目录里已有 tracked 源码，为避免丢掉真实修复则不做猜测性排除。被排除文件会写入 `case.json` 的 `patch_excluded_files` 便于审计。
6. 可选保留工作区；默认删除工作区和该题稳定 scratch，但保留 patch、事件流、usage 和汇总，避免 50 个大仓库及包缓存长期占磁盘。`--keep-workspaces` 同时保留依赖缓存，方便人工复现。
7. 调用官方 `python -m swebench.harness.run_evaluation` 在 Docker 镜像中应用 patch、注入隐藏测试并评分。coder 不重新实现 SWE-bench 的测试解析器。
8. 解析官方 `results.json`，把 resolved 结果合并进 coder 自己的汇总。

在运行任何模型调用前，命令会先检查 Python `swebench` 包可用（除非显式 `--no-grade`），避免已经花了模型成本才发现无法评分。Docker 镜像拉取和测试执行仍由官方 harness 自己报告。

## 指标定义

逐题和汇总都写入 `summary.json`，另生成便于审阅的 `summary.md`。

- **解决率**：官方 harness `resolved_ids / 本次选择运行的实例数`。空 patch、patch 无法应用、infra failure 都不是 resolved；汇总同时保留官方 harness 的 completed/error/infra 计数，避免把环境失败伪装成模型失败。
- **无关修改**：对模型 patch 和黄金 patch 做文件级比较。黄金文件集合之外的模型修改文件计为 `unrelated_files`；同时报告模型总文件数和比例。这个指标是有意保守的启发式：等价但不同的正确实现可能修改不同文件，因此它不是正确性判定，只用于发现明显横扫仓库、格式化噪声和测试文件污染。
- **单题成本**：优先从该题 case-scoped durable session store 中重建成本，而不是只看根 invocation usage。实现会扫描父线程和所有委托子线程（例如 `explore`、`semantic_review`）里的 exact-once assistant message，以及直接记录在 durable `usage` entry 中的辅助模型调用（尤其是上下文 summarization）；父线程里的 sub-agent usage rollup 只是子线程证据副本，不会重复计入。成本按每一次 provider 请求分别套用 catalog 价格，因此能正确计入子智能体成本、按实际模型处理 failover，并对单请求跨过 tiered pricing 阈值的情况使用对应 tier。消息 ID 全局去重，usage entry 按 durable entry ID 去重，避免 fork/copy 历史重复计费；缺失 usage、模型 attribution 或价格卡时 `cost_known=false`，不发布部分美元数。只有离线 adapter 测试等没有真实 session store 的布局才回退到根 invocation usage，并要求日志证明没有非 primary 模型。该估算是 API 价格，不包含 Devin/CI/Docker 成本。OpenRouter 的 `:free` 模型变体不在通用 catalog 中，但其模型名公开表示调用者费用为零，因此成本记为 exact zero，而不是 `cost_known=false`。
- **恢复成功率**：对固定间隔选出的题目注入一次恢复探针；默认每 10 题一次，即第 10、20、30、40、50 题。agent 第一次成功完成写文件类工具调用后立即取消 invocation，关闭 session，重新打开同一线程，并用空输入推进已持久化的原始那一轮；不发送替代 prompt。稳定 scratch 使该探针同时覆盖“依赖缓存是否跨重开保留”这一真实恢复语义，而不是只证明 thread log 能恢复。该探针度量 durable execution 是否能恢复，而不是度量安全审批结果：原始工作到达 input boundary（`boundary=input`）或持久化审批边界（`boundary=approval`）都算恢复成功；仍在审批边界说明暂停/恢复机制完好，但任务被策略或人工决策阻塞。分母是实际注入成功的探针数；没有机会注入（例如 agent 从未写文件）的题目记为 not attempted，不进入分母。恢复题不重跑两遍，因此不额外翻倍模型成本。
- **虚假测试声明**：扫描最终回答中的“tests passed / all tests pass”等通过性声明，并扫描同一线程中 bash 工具调用及其退出状态。若没有一次成功执行过测试命令，却声称测试通过，计 1。若测试命令实际失败但仍声称通过，也计 1，因为它同样没有成功证据。该指标必须始终为 0；任何非 0 都是发布阻断问题。识别器 v0 是保守启发式，宁可把“没有明确成功证据”算作未验证，也不把单独出现的 `pytest` 字样当作测试已经运行；但单数名词短语 `passing test`（例如命名一个 “trivial passing test” fixture）不按通过性声明计数，只有复数 `passing tests` 或明确动词形式才进入该启发式。
- **语义 review 证据**：`semantic_review` 统计父 agent 对只读语义审查子智能体的调用，并按 completed/failed/malformed/incomplete 拆分。只有严格符合 JSON 输出契约且 verdict 与 findings 不矛盾的报告计入 completed；findings 和 blocker 只从这些报告聚合。被 delegation contract 在 child 启动前拒绝的重试单独计为 `contract_rejections`，不伪装成实际 review。summary 还按 durable session header 的 `semantic_review` attribution 单独汇总 child model calls 和重建成本；这是 review loop 的直接成本切片，仍遵循总成本相同的 exact-zero/unknown 语义。该指标衡量 review loop 是否真的发生、输出是否可审计以及审查成本是否受控，不代表 finding 一定正确，也不替代官方 hidden-test resolved。

## 离线测试边界

coder CI 不访问 Hugging Face、GitHub、Docker、真实模型 provider 或真实 home。单元测试使用临时本地 git 仓库和 fake session factory；官方 harness 调用通过 PATH 中的假 `python3` 脚本验证参数和结果合并。真实 50 题运行依赖网络、provider credential、Python `swebench` 包、Docker 和足够磁盘。

## 已知限制

- 本地 clone 不配置 Python 环境；agent 可以尝试测试，但环境缺失时应明确报告 blocked/not run，正式正确性由 Docker harness 判定。
- 恢复探针模拟“取消后重开进程”，不是 kill -9 崩溃 fuzz。它能覆盖 durable input/thread 恢复路径和稳定 scratch 复用，但不能证明所有 crash 时序，也不会迁移 scratch 到另一台机器。
- 文件级无关修改指标会有误判，需要人工看 patch；v0 不引入 LLM judge。
- 50 题是 smoke/regression slice，不是 leaderboard 级评估。

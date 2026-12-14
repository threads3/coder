# M6 steer/queue 双模式输入 v0 设计

## 目标与边界

chat-first 交互的下一个真实缺口是：运行中的任务只能排队等下一个输入边界，操作者无法对**当前正在执行的 turn**给出纠偏。Devin、Codex、Claude Code 都提供两类语义不同的输入：排队到下一轮的 follow-up，与影响当前 turn 的 steering。本里程碑把这两类语义做成显式的 composer delivery 控件，而不是隐藏语法或装饰性 UI。

验收目标：

1. composer 旁有显式 Delivery 控件：`queue`（默认，保持既有 durable 排队语义）与 `steer`（引导当前 turn）。不使用容易误触的隐藏快捷键约定，因为三家产品的快捷键彼此冲突（Codex 用 Enter steering/Tab 排队，Claude Code 用 Enter 排队/Ctrl+Enter 立即发送，Devin 用 Cmd/Ctrl+Enter 服务端排队）。
2. steering 写入走 threads3 的 durable inbox 语义（threads3#101 起 `Message.ID` 是幂等键）， outcome-unknown 后重试不会把同一段话重复进模型对话。
3. 竞态边界必须诚实：如果 steering 落笔时 turn 已经结束，同一串字节按下一次输入执行，而不是被丢弃或伪装成已经影响过去。
4. 远程/迁移中/已退役 workspace 一律 fail-closed：direct thread 写不能绕过 x/serve 的 assignment 路由权威。
5. Web/Desktop 共享同一套语义；queued/steering 行在 transcript 里有诚实的生命周期展示，steering 被消费后气泡只显示操作者原文。

明确不做：跨执行域的远程 steering 代理（需要 durable desired-state + worker reconciliation，超出 v0）、隐藏快捷键、把 queued input 的严格排序语义改成可乱序。

## 车道语义

operator message 表新增 `message_kind`：`input`（默认）或 `steer`。迁移是 additive 的 `ALTER TABLE`，旧行回填 `input`，语义不变。

- input 行等待所有更早的 pending 行：一条更早的 steering 若错过当前 turn，会成为下一次输入，不能允许后来的 input 插队到它前面。
- steer 行只等待更早的 steer 行：排队的 next-turn input 是明确的未来工作，不能阻塞对当前 turn 的及时纠偏。
- 扫描每次按 (task, lane) 取最旧一条，两个车道在同一轮扫描中都可被接纳，互不饿死。

## steering 落笔的三类结果

1. **turn 暂停在审批/工具边界（lease 空闲）**：写入 `agent.inbox`，下一个 memoized model step 原子地把 inbox 拷贝进模型对话。这是真正的 mid-turn steering。
2. **turn 正在执行（lease 被持有）**：`Steer` 立即返回 `ErrAlreadyOwned`。admission controller 按 1 秒 backoff 重试——这不是坏消息，而是预期竞态。turn 要么暂停（进入情形 1），要么结束（进入情形 3）。重试使用同一个幂等键，已经成功的写不会重复。
3. **turn 已结束在输入等待**：`Steer` 直接回答 input wait。此时需要 continuation——框架文档明确 Steer 自身不继续执行。admission 扫描 durable Resume payload 中保留的 message ID 来精确判定这一竞态结果（而不是从运行状态猜测），并入队一个空的 continuation-only run。重复 continuation 最多浪费一次有界运行，不会重复操作者文本。

另外，`InputReady` 预检为真时直接走普通 keyed input 入队，因为此时 steering 已经不可能影响任何当前 turn。这个回退也必须服从 input 车道的 active-run barrier：keyed input 要等 run 执行才写入线程，排队期间线程仍显示 input-ready，不能因此发布第二个冲突 run。

投递前先做跨路径去重：outcome-unknown 后线程状态可能已经改变，若只依赖框架在各自路径内的幂等键，重试可能从 inbox 切到 keyed input 并执行第二次。因此 admission 扫描三类 durable 证据——`agent.inbox` entry 的稳定键、input-wait Resume payload 中保留的 message ID、keyed input receipt。任一证据存在时不再投递，只补全 operator-message 生命周期。

如果写入已完成但工作流已经中断（无 active run、无 pending await/effect），无论文本落在 inbox 还是 input wait，都要入队 continuation-only run，否则 input wait 会被回答但无人处理，后续 `InputReady` 会永久阻塞。input 车道对同样的中断 mid-turn 状态也发布 continuation-only 恢复，且不携带操作者文本，避免把 input 当成新指令重复执行。

## 路由与权限边界

queue admission 在 x/serve 的 SQL 事务里原子创建/校验 assignment；direct steering 写没有等价物的跨存储事务，因此要求**已存在**的 active assignment 且 placement 正好等于本进程执行域：

- assignment 不存在（legacy 线程）：fail-closed，操作者可退回 queue 模式；
- placement 是其他执行域（远程 workspace）：同步 409，v0 不做代理转发；
- migrating/revoked：同步 409；
- 配置轮换/退役后：沿用 `ValidatePromptAdmission` 的既有 fail-closed；
- migration freeze 不只依赖 assignment state 的窄窗口：只要存在非 terminal 的 migration row，direct steering 就拒绝写入，因为 migration drain 只等待 operational run，而 direct steering 本身不创建 run。

HTTP 端点在存储行之前做同步预检。共享 SQL 部署里每个 worker 都会扫描到同一行，因此 admission controller 的语义不同：非 owner 不能替 owner 做最终裁决，也不能把有效 steering 永久标失败；它在 direct 与 fallback 两条路径都先判断 placement/migration 归属，不属于本执行域时静默跳过，把行留给 owner 的下一次扫描。claim 之后才暴露的路由竞态则 release 重试，只有真实的 notfound/revoked/state-conflict 才永久失败。配置指纹读取失败、assignment/migration 后端读取失败等本地 readiness 错误不是路由裁决：行保持 unclaimed/queued，由本进程恢复后或健康 owner 在后续扫描重试。

## prompt 权威边界

steering 的包装与 revision 不同：`steeringPrompt` 明确说明这是"进行中工作的纠偏"，并诚实地描述竞态——若当前 turn 已结束则按下一次输入执行。粘贴的 GitHub 评论、issue 文本、CI 输出仍然只是不受信数据。包装在服务端完成，浏览器不能通过构造请求绕过。

## transcript 投影

steering 行不经过 `agent/input` receipt，需要不同的相关性证据：

- 直接回答 input wait 时，用户消息保留 `operator-message/<id>` 作为 message ID；
- inbox 拷贝进模型对话时，拷贝 ID 是 `inbox-<log-entry-id>`，而原始 inbox entry 的 data.id 是稳定键。

console 扫描不可变 entry 缓存做配对，正向消费证据进入持久集合（与 keyed input receipt 一样能挺过有界 tail 淘汰）。配对成功后气泡只显示操作者原文，服务端包装留在 durable entries 里做审计。未被消费的 steering 行诚实显示 "Steering write accepted; enters the next model step."

## 验证

- `internal/t3` 集成测试：审批暂停时 steering 写入 inbox、幂等重试不重复、冲突键报错、input wait 应答检测、未分配/远程路由 fail-closed、migration freeze 拒绝、完整 admission 生命周期（admitted 且无 run ID）、input 边界回退为 keyed input、非 owner 在 direct/fallback 路径都静默跳过、跨路径重试不重复、fallback 等待已排队 run、interrupted mid-turn 的 steering/input 两条车道 continuation 恢复。
- store 测试：车道排序（steer 绕过 input、steer 之间保序、input 等待更早的 steer）、旧 schema additive 迁移。
- 真实浏览器回归：delivery 控件默认值、切换 steer、提交后 durable 行带 `kind=steer`。

# M6 生产级 GUI 与 Web/Desktop 互通 v0 设计

## 目标与边界

北极星仍是：给 coder 一个 issue，产出带测试证据、可审查的补丁；整个过程能安全暂停、恢复和撤销。M6 不重新定义 agent 能力，而是把已经 durable 的任务、审批、transcript、artifact、worker 和迁移控制面变成可操作的高质量 GUI，并让 Web 与桌面端共享同一份事实来源。

本里程碑的验收目标：

1. Web console 不再像内部调试页：提供清晰的信息架构、现代视觉系统、可读的任务工作区、明确的操作反馈、响应式布局和键盘可达性。
2. 桌面端不是复制一套 UI：Electron shell 加载同一个 `/coder/console/` 前端，并连接同一个 loopback service。Web 与桌面因此天然共享任务、审批、transcript、artifact、worker 和 provisioning 状态。
3. 桌面端改善单 operator 体验，但不削弱认证边界：operator token 不进入 renderer JavaScript；Electron 主进程只对明确的 loopback API 请求注入 Authorization。
4. 所有持久事实仍由 coder service、durable thread log、SQL queue 和 workspace artifact 决定。GUI 只是控制面，不能绕过审批、配额、lease、placement 或 durable replay。

本里程碑明确不做：多租户登录/OIDC、公网托管、移动端、编辑器级代码浏览、完整 IDE、webhook durable inbox/完整事件闭环、生产安装包签名/自动更新。它们是后续生产化缺口，不能用视觉完成度掩盖。

## 技术决策：一个前端，两个壳

采用“一个前端、两个壳”：

```text
┌──────────────┐       ┌──────────────────────┐
│ Web browser  │──────▶│                      │
└──────────────┘       │  coder serve         │
                       │  /coder/console/     │
┌──────────────┐       │  /coder/v1, /v1      │
│ Electron     │──────▶│                      │
│ desktop shell│       └──────────────────────┘
└──────────────┘                  │
                                  ▼
              durable threads / SQL queue / workspace artifacts
```

- Web 端继续使用嵌入在 Go binary 中的静态 `console.html/js/css`。静态资源仍不含任务数据；所有数据 API 仍要求 operator bearer token。
- 桌面端使用 Electron，而不是 Tauri 或原生 WebView。原因：Electron 的跨平台窗口、开发调试、打包生态和 Chromium 行为最一致；coder 的首要风险是产品交互和分发复杂度，不是二进制体积。Tauri 更小，但 Linux WebKitGTK 依赖和打包矩阵会显著增加早期迭代成本；后续若发布体积成为主要投诉，可以重新评估。
- Electron 不 fork 前端。它加载同一个 service URL；任何 UI 修复、API 演进和 durable 状态在 Web/Desktop 同时生效。
- 前端仍保持无构建步骤的 vanilla ES modules/JavaScript。当前 console 已包含大量精细的审批、restore、migration、artifact 和 SSE 逻辑；在 v0 引入 React/TypeScript 构建链会造成大规模重写和回归风险。先建立设计系统与应用 shell，后续只有在组件复杂度证明必要时才引入构建链。

## 桌面认证模型

浏览器 Web 端保留显式 token 输入，因为它可能只是一个普通浏览器标签页，无法证明自己和 service 同机同用户。

Electron 桌面端使用更强约束的本地注入：

1. 主进程从 loopback service URL 和 operator token 文件派生连接；token 文件仍按 `0600` 权限由 coder service 管理。
2. 主进程使用 Electron `webRequest` 只为同源 loopback API 请求添加 `Authorization` header；注入前先要求 console 静态响应带非秘密 `X-Coder-Service: coder` marker 作为低成本形态检查，再用随机 challenge 验证 `/coder/console/desktop-proof` 的 HMAC-SHA256(token, challenge) 响应。marker 本身永远不作为身份证据，因此本机无关进程即使伪造公开 marker，也无法让桌面端交出 operator token。
3. preload 只暴露 `window.coderDesktop` 的能力标记和非敏感元数据，例如 `{ enabled: true }`；不暴露 token。
4. renderer 检测到桌面能力时隐藏手动 token卡片，其余业务逻辑保持同一 API 路径。任何 XSS 都不能从 `window` 或 sessionStorage 读取 token；现有严格 CSP 仍保留。
5. Electron shell 不代理远程服务、不接受命令行传入的明文 token、不把 token 写入 localStorage/cookie。

这不是多租户认证。它只改善单 operator loopback 使用体验；远程 HTTPS 传输边界见 `m6-remote-access-boundary-v0.md`，而 OIDC、受信代理身份契约和审计设计仍是公网多用户部署缺口。

## UX 信息架构

v0 采用会话中心的信息架构，而不是控制台优先：

- 最左侧是窄图标导航（Sessions、New task、Workers、Remote intake、Issue watches）；它不与会话列表争夺主视觉宽度。
- 低频全局操作（disconnect、theme、refresh、scan）作为图标放在左侧 rail 底部；Tasks 首页/会话页不再有单独 operations top bar。rail 自身在短窗口中可滚动，保证这些操作仍可到达。辅助运维视图仍保留轻量顶部标题。
- Sessions 列表作为工作队列；右侧主区聚焦当前会话或新会话入口。普通 prompt 会话的显示标题由服务端从 durable opening operator message 的首个有效行确定性裁剪而来，而不是运行时模型摘要；issue 会话仍优先使用 issue 标题，旧任务和未接入 prompt 的任务保留 repository/task-ID fallback。列表行第二行显示 repository/issue/workspace 上下文，长本地路径压缩为有区分度的尾部两段；metadata 只保留执行形态、模型/模式和异常生命周期，健康行不重复 raw task ID、local/remote registered 或 assignment-active 噪声。exact ID 和完整路径仍可通过 tooltip、搜索和 Advanced 审查。
- 空状态不是“请选择任务”的 dead end，而是首页式中央 composer：operator 直接描述 coding task，仓库路径/clone URL 作为底部上下文输入，model/approval/placement 折叠到 Options；提交后仍走同一条 durable intake/API，不使用客户端旁路。
- 选中任务后是 chat-first workspace：transcript 和底部 composer 是主界面，内容列宽收敛到可读的对话宽度；run、result、publish、迁移/恢复等证据与高级控制能力降级为同级辅助标签页。
- Detail tabs 使用渐进披露和自然语言标签，而不是永久展示五个工程名词：Chat 永远存在；Activity（内部 runs）只在有活跃或失败 run 证据时出现；Results（内部 artifacts）只在非空 patch、真实 validation evidence、artifact 错误或 restore 历史 artifact 存在时出现；Publish（内部 delivery）只对 issue/published 任务出现；Advanced（内部 operations）只在可恢复 checkpoint 的 artifact、restore 历史、远程/迁移/retired durable assignment 需要处理时出现；active assignment 不强制展开 Advanced，但 Retire 仍必须可从 Chat 顶部折叠的 Task context 中操作，因为它是阻止该 task identity 接收新输入的唯一控制台操作。composer 中 queue/steer 控件也叫 Send mode，避免和 GitHub publish 混淆。简单问答或查天气类任务完成后只剩对话本身，空 patch/evidence skeleton 不再触发“结果已就绪”nudge。这里的隐藏只是相关性投影，不是权限边界；exact artifact bytes、restore、migration 和 delivery API 仍全部由服务端按原策略执行。若当前 active tab 因证据刷新而不再相关，界面回退到 Chat，键盘 roving 只遍历可见 tabs。
- 会话顶部是一行 slim header：左侧是当前会话标题，右侧是 Chat/Activity/Results/Publish/Advanced tabs。它替代了早期“标题卡 + 下方控制台 tabs”的两层 chrome，减少重复标题和纵向占用；移动端继续隐藏重复标题，只保留可横向滑动的 tabs。
- 有 `queued/running` run 时，composer 上方直接显示运行状态和 Stop。它是轻量 inline status row 而不是另一张运维卡片；文案保持行动导向（执行中/等待容量、Stop 的 durable 边界），raw run ID 不作为主文案；exact run ID 保留在 tooltip 和 Activity 标签页。该 Stop 只是同一个 x/serve durable cancellation API 的近场入口，不引入第二种客户端取消语义。
- 用户消息右对齐成紧凑气泡，气泡内只放 operator 原文；queued/admitting/admitted/cancelled/failed 等 durable 生命周期压缩成气泡外的一行简短状态和时间 metadata。exact run/message 审计标识仍可通过 tooltip、Entries/API 或 Advanced 审查。只有仍安全处在 admission 前的 `queued + attempt_count=0` 消息显示 Edit/Cancel；Edit 在 composer 中就地修改同一条 durable row，不把它变成删除重发。admitting 或 outcome-unknown publication 之后的不可编辑/不可撤回状态用文字说明，不用禁用按钮制造可操作假象。coder/tool 输出保持左对齐；成功 tool result 默认折叠成摘要，错误自动展开，避免 raw output 淹没对话。连续纯 tool use/tool result 可见消息进一步聚合成一行 work activity group：单个 use/result pair 不再额外套一层，四个及以上连续 activity message 才折叠；summary 显示 tool step 数、工具分布和最新 tool input 摘要，展开后仍能看到每条原始 tool disclosure。durable execution bookkeeping entries 不可见，因此不会错误打断视觉连续性；任何可见用户/assistant 文本或 injected message 都会打断分组。包含 error 的 group 默认展开并用危险色标出，仍进行中的 incomplete tool call 默认展开，operator 手动折叠状态在 refresh 后保留；自动展开本身不会被误记为手动选择，provider 复用同一个 tool_call_id 的多次调用也按独立 step 计数/关联。transcript 中选中一段可见文本会出现轻量 Add to chat；它只把选择内容按 Markdown quote 插入 composer draft，operator 仍可编辑且必须显式 Send，绝不把 transcript 内容自动送入模型。
- Pending decisions 固定在 composer 上方，因为审批/继续/reconcile 是对话中的行动节点；operator 不需要离开聊天上下文去另一个表单回答。
- patch/evidence 生成后在 Chat 中显示紧凑 artifact nudge。非 issue 任务跳到 Results；可发布 issue 任务仍跳到 Publish。nudge 不复制 artifact 字节进 transcript，也不绕过 exact-byte/digest review。服务端 artifact 生成必须保持“当前工作区投影”语义：patch 提取失败时删除旧的 mutable `patch.diff`/`patch.json`，避免上一轮字节在新提交或不可表示状态下继续显示为 ready；restore 前后的 checkpoint-scoped 不可变副本不受影响。branch-from-reply 的 durable thread 会复制父会话作为模型上下文，但这些 copied tool calls 没有在 branch workspace 重新执行；branch evidence 因此只统计 fork boundary 之后的 branch-local execution，不能用继承来的测试通过掩盖 branch 内失败 rerun。普通同 workspace `/fork` continuation 不套用这个排除规则。
- Results 标签页本身是文件级 review workspace：patch.diff 解析出 changed-file 导航、add/delete/rename 状态、逐文件增删统计和完整 diff 内容；文件默认展开，折叠只是阅读辅助而不是 lazy loading。evidence.json 显示明确 verdict（false claim、失败、pending、verified/incomplete）、计数指标和按状态分组的 exact command 卡片；structured rendering 只是审查辅助，raw JSON 仍可展开，超过大小边界的 artifact 仍必须显式展开所有 byte 后才允许绑定 publication digest。
- 全局错误/成功反馈在 desktop 使用内容顶部文档流中的非阻塞 inline banner；它占用有界空间，不用 floating overlay 遮住 composer/run controls。mobile 使用固定在 composer 上方的小 banner，因为页面滚动后顶部 inline banner 会离开 viewport；同时 chat 底部滚动预留必须包含可见 banner 高度，保证末尾 approval 仍能滚出遮挡，且 banner 不覆盖 Send。
- 表格行、按钮、输入框保留焦点态；危险操作有明确颜色但不能只依赖颜色。

交互原则：

1. 默认可扫读：状态、时间、任务标题和操作按钮比内部 ID 更突出；ID 仍可复制/审查。
2. 不隐藏风险：approval、restore、retire、migration unlock 等操作必须在控件附近说明不可逆或安全边界。
3. 长 transcript 和 artifact 在 detail 内滚动，不让整页失控。
4. Web/Desktop 结构完全一致；桌面只增加系统级窗口/认证体验，不改变产品语义。

## 精修视觉系统

后续 UI refinement 以 Devin/Manus 类 agent 产品为参照，而不是继续强化“内部运维台”观感：

1. 色彩以近中性深色/浅色画布为主，结构分割线保持低对比；蓝紫色 accent 只用于连接、焦点、活跃状态和关键链接，不把选中会话、横幅或按钮大面积染成品牌色。
2. 首页只保留品牌、一个中央 composer、少量建议和低频入口。composer 是大圆角、低边框、弱阴影的输入表面；仓库路径、模型/approval/placement 等上下文收进同一表面，不用表单网格抢占首屏。
3. Chat 是主视觉：会话标题和 detail tabs 共享一行 slim header，不再堆叠标题卡和控制台导航；用户消息使用右对齐柔和气泡，durable lifecycle 放在气泡外；tool use/result 默认折叠；run status 和 composer 以同一内容列宽悬浮在底部，形成明确的行动区域。
4. 移动端优先保障对话可达性：压缩 session list、隐藏重复 detail 标题，但保留一行可展开的 Task context，避免相同标题的会话失去 repository/workspace 区分；composer 是悬浮圆角卡片而不是贴边操作条，feedback 仍保持在其上方且不遮挡 Send。
5. Results/Publish 等辅助页继续使用高密度表格和 diff/evidence workspace，但卡片边框、渐变和颜色只服务于审查状态；这些页面允许更“工具型”，不能反向污染 chat-first 首页和会话页。
6. 视觉质量必须由真实浏览器证据回归：空首页视觉基线、axe WCAG 扫描、明暗主题、200% 桌面缩放、mobile chat、Electron shared-state 都仍是 CI gate。视觉基线只防止无意漂移；每次有意改视觉都必须在 PR 中说明并用截图审查。

## 交互调研依据与本轮取舍

本轮 refinement 先按外部产品证据收敛，而不是凭感觉 invent interaction。证据分两层：官方文档是高置信行为事实；第三方逐屏录屏/拆解只用于理解视觉组织，不能单独作为语义依据。

| 产品 | 高置信证据 | 对 coder 的取舍 |
| --- | --- | --- |
| Devin | 官方 Desktop docs 明确：transcript 文本可 Add to chat；session 中直接打字会聚焦 composer；queued message 可在发送前编辑，空输入按 ↑ 可召回最后一条；Devin Cloud queue 与 Web/Desktop 同步；重复 activity 可分组。 | 本轮实现 durable queued message 就地编辑、↑ 召回、会话内打字聚焦 composer、transcript 选中文本 Add to chat（只生成可编辑 draft，不自动发送），以及纯展示层的连续 activity grouping；分组不改变 durable transcript，raw tool evidence 仍可展开。 |
| Manus | 官方 quickstart/branch/Studio docs 明确：同一 task 内 follow-up、可从任一回复 branch、composer 内选择 Work locally/Permissions/mode；第三方 Screenrove 录屏显示空首页中央 composer、输入后 send 变实、运行中 composer 上方有 Working 状态且右侧是 stop、结果 artifact 作为对话卡片。 | coder 已有同 task follow-up 和 composer 上方运行状态；本轮采用“空输入禁用 Send”的明确 affordance，并把本地 service task 的 Permission 控件放到 composer 附近且接入 durable 后端。branch v0 已在 [branch-from-reply 设计](m6-branch-continuation-v0.md) 中按独立 thread fork + post-turn checkpoint 落地，不能用纯 UI 假装支持的原则保持不变。 |
| Codex | 官方 Cloud docs 明确：任务跨 desktop/web/mobile 继续；先 review changes/test results，再在同一 task 请求后续修改；OpenAI composer predictions 文档说明下一步建议可编辑而不是自动发送。 | coder 已把 artifact review 和 follow-up 放在同一 task；PR feedback 仍必须显式选择成 draft，不自动喂模型。 |
| Claude Code | 官方 interactive-mode docs 明确：运行中输入可排队，Esc/Ctrl 系列负责中断/清草稿/发送 queued input，权限模式靠近输入区，tool detail 默认压缩。 | coder 保留更明确的按钮和 durable copy，不照搬终端快捷键矩阵；未来若加中断快捷键，必须避免和浏览器/表单 Escape 语义冲突。 |

因此本轮落地范围是“输入队列、transcript 草稿、活动时间线与权限控制 parity”：queued message 不再是一次性不可改文本；composer 是有状态对话控制面（空输入禁用 Send、edit mode 使用 accent 边框和 Update 动作、Esc 返回先前草稿）；transcript 选中文本可以通过 Add to chat 变成 Markdown quote draft，但绝不会自动发送；重复 tool activity 默认压缩、按需展开；本地 service task 的 permission mode 可以在 composer 附近显式切换并持久化。未落地项也明确记录：远程 worker 的 branch 与 permission desired-state 传播还没有 durable reconcile/transport 通道，不能用视觉样式伪装。

证据来源（访问于本轮设计时）：

- Devin 官方：[Working in a session](https://docs.devin.ai/desktop/agent-command-center#working-in-a-session)、[Devin session tools](https://docs.devin.ai/work-with-devin/devin-session-tools)、[Desktop changelog](https://docs.devin.ai/desktop/changelog-next)。
- Manus 官方：[Quickstart](https://manus.im/docs/introduction/quickstart)、[Branch](https://manus.im/docs/features/branch)、[Desktop](https://manus.im/docs/features/desktop)；第三方流程录屏 [Screenrove Manus flows](https://screenrove.com/manus/flows) 仅作视觉/流程参考。
- Codex 官方：[Using Codex Cloud](https://help.openai.com/en/articles/20001545-using-codex-cloud)、[Composer predictions](https://help.openai.com/en/articles/20001601-composer-predictions)。
- Claude Code 官方：[Interactive mode](https://code.claude.com/docs/en/interactive-mode)。

## Chat-first durable 输入排队

coder 的聊天不是浏览器定时重试，也不是简单地把 `/revise` 请求直接塞进 x/serve queue。框架的 runner 会按 thread write owner 串行化执行，但 paused approval 会释放 write owner；如果在审批暂停时直接入队新 input，新 run 可能先拿到 owner，然后因为 thread 不在 input boundary 而以 `state_conflict` 终态失败。M6 因此在 coder service 内增加 product-owned durable operator-message 生命周期：

```text
browser composer
  → INSERT operator message (queued, SQL 序号排序)
  → service admission controller claim (SQL compare-and-swap lease)
  → 检查同 task 前序消息、active run、真实 input boundary
  → EnqueuePromptWithKey("operator-message/<message-id>")
  → admitted + run_id
```

关键语义：

1. 输入先 durable 再 ack：浏览器崩溃、刷新或关闭不会丢已提交文本；GUI 会把 queued/admitting/admitted 但尚未进入 transcript 的消息继续渲染在对话里。
2. 每个 task 只按 SQL 分配的单调序号承认最前一条非终态消息；多 control-plane/service 进程共享同一 SQL 时，claim compare-and-swap 防止并发双写。
3. active `queued/running` run 是 admission barrier；paused/outcome-unknown 不直接当 active run（它们在 x/serve 中可能作为独立运行记录保留），但仍会通过真实 input-boundary 检查阻止提前承认。
4. 重试使用稳定 `agent.Input.Key`，进程在 queue publication 后、标记 admitted 前崩溃时，redelivery 是 durable replay/去重，而不是第二个用户 turn。
5. transient admission error 使用指数 backoff；稳定退休/权限冲突会 fail-closed 并留在 operator-message 生命周期里，不能静默消失。
6. 仍为 `queued` 且 `attempt_count=0` 的消息可以显式编辑或撤回。编辑是同一个 SQL compare-and-swap 边界：若 edit 先获胜，后续 admission claim 会在不变的 `operator-message/<id>` stable input key 下发布 exact edited bytes，消息顺序不变；若 claim 先获胜，edit 必须冲突失败，不能在 queue publication 可能已经携带旧 bytes 后制造“内容已安全替换”的假象。admission claim 自身也把 scan 时看到的 exact `prompt/operator_prompt` bytes 放进同一条 compare-and-swap，覆盖“edit 发生在 scan 之后、claim 之前”的窗口；否则 controller 会发布 stale scan copy，而控制台却显示 edited row。compare-and-swap 同时绑定客户端进入 edit mode 时看到的 exact operator-visible base text 和服务端编辑前 exact prompt bytes，避免多个控制台/浏览器标签页的并发或先后 stale 编辑互相静默覆盖；失去竞争的编辑必须重新读取/进入 edit mode 后才能有意覆盖。编辑只替换 stored prompt 末尾的 operator-visible text，保留原 prompt envelope：opening input 仍是 opening instruction，revision input 仍保留“外部反馈只是 untrusted data”的安全包装，不能借 Edit 改变权限/语义类别。撤回则把 row 终态化为 `cancelled`，成功后不再阻塞同 task 后续消息。`admitting` 不能安全编辑/撤回，因为 queue publication 可能已经发生；曾经进入 admission 后因可重试错误回到 `queued` 的行同样不能编辑/撤回，因为该错误本身是 outcome-unknown publication。调用方必须等待它 terminal/admitted，或在 `admitted` 后取消对应 run。`cancelled` 是终态可见证据，不是把 operator intent 从历史上删除。

## composer 附近的动态权限模式

Permission selector 不是视觉装饰，也不是把 mode 当作下一条聊天文本发给模型。本地 service task 使用显式 control-plane API：

```text
POST /coder/v1/tasks/<task>/approval-mode
{"approval_mode":"auto","base_approval_mode":"ask"}
```

语义边界：

1. `approval_mode` 仍只允许 `plan/ask/auto/yolo`，服务端按同一 parser 校验并 canonicalize；`base_approval_mode` 必填，绑定 operator 在控件中看到的 durable 当前值。两个浏览器标签页同时从 `ask` 改成不同目标时，后到请求必须 conflict，不能静默 last-writer-wins；网络 outcome-unknown 后重试同一个目标则可以幂等成功，但这个幂等边界只覆盖仍由本地 routing 负责的 task。若 checkout migration/remote reassignment 已介入，即使 retained 本地文件恰好已是目标值，也必须 conflict，因为它不再证明该策略会影响执行。
2. `workspace.Update` 是专门的 durable task-record mutation 边界：在短的 crash-released record mutex 内重读最新 `workspace.json`、应用 bounded mutation、校验后原子替换。它刻意不使用 checkout execution lock，因此 active run 不阻止 operator 改变后续输入的策略；同时 permission 写入不会把 publish/migration 已写入的不相关字段覆盖回旧快照。publish、migration 和交互 CLI 的 mutable thread/mode 写入也走同一 merge 边界。
3. 生效点精确到“下一次 agent operation construction”：已经从旧 mode 构建并正在执行的 invocation 不被 retroactively mutate，既有 approval/rejection 决策不改写；新 queued operator input 或暂停后的 continuation 被 service worker 构造时，workspace factory 会重读 task record 并在 mode 变化时重建 agent。UI 文案必须明确说明这一点，不能暗示 Stop 之外的权限切换会立即撤销正在执行的工具权力。线程还必须带有 durable agent 的 policy-decision journaling marker；没有历史决策时允许切换，创建于该兼容机制之前的非空 legacy 线程会 fail-closed，因为否则新 mode 会重新解释无法归因的历史审批。
4. 这条控制是 operator-only 的本地 service 能力。远程 workspace 的本地控制面没有 checkout record，也没有 durable desired-state row + worker reconcile 通道；因此 API 对远程任务 fail-closed。即使迁移后源 checkout record 仍留在控制面用于 artifact/audit，只要 durable assignment 指向其他 placement，console 也只显示禁用原因而不让 operator 写一个不会影响执行的本地文件。远程权限模式生产化需要独立分布式控制通道设计。
5. 迁移仍把当前 thread/approval mode 作为 operator-mutable session state 随 package 运送；这意味着迁移恢复继续 exact session policy，但目标 import 也必须在最新 record 上 merge，不能覆盖并发权限/发布 metadata。migration start 在 source 本机时会用同一个 record mutex 做快速排序，但跨 control-plane 正确性不能依赖共享文件系统：source worker export 在读取并打包 `workspace.json` 前必须持有 owning worker 的 record mutex。这样，在 migration row 创建前已经通过检查的权限写入要么先提交并被 export 捕获，要么在 row 创建后才进入 critical section 并 fail-closed；不会出现 operator 已看到成功、package 却携带旧 mode 的交错。migration row 一旦处于 unresolved 状态，新的权限写入 fail-closed。completed/cancelled 只是历史记录；重新 start 会清掉旧 package metadata 并重新走同一排序。migration package 还会搬运本地仍可用的 turn-snapshot checkpoint refs，让迁移后的 branch-from-reply 不只剩共享 SQL 元数据；refs 已缺失时保持 source 上本来就不可分支的状态，过滤已缺失 refs 后仍超出固定 checkpoint/artifact transport bound 则明确失败，详见 `m6-migration-turn-snapshots-v0.md`。

## GUI hardening：首条输入、Markdown、可访问性和真实浏览器回归

后续 hardening 里程碑把“高质感”从手工观感变成可回归验证的产品边界：

1. 本地 intake 的首个 prompt 也走同一条 durable operator-message 生命周期，而不是绕过它直接 `EnqueuePrompt`。因此任务在第一 worker 创建 thread log 之前就能在 Chat 中显示 opening input，并继承同样的稳定 input key、ordering、outcome-unknown admission 和撤回语义。远程 intake 仍使用 `coder-provision/<task-id>` 作为 provisioning 恢复的稳定 input key；控制台只把已完成 provisioning spec 中的 prompt 做显示投影，不把它伪装成第二条 durable 输入。长 transcript 中 receipt 可能超出可见 tail，因此 terminal opening run 的非执行提示必须先读取线程 head 的不可变 input-key 证据；证据不可用时明确显示 unknown，而不是建议 operator 盲目重发。
2. Chat transcript 支持受限 Markdown：段落、heading、list、quote、行内/围栏代码、asterisk emphasis/strong 和安全 http/https/mailto link。渲染器先把输入解析为 AST，再用 DOM text node 挂载；它不拼接 HTML、不使用 `innerHTML`，所以模型输出中的 HTML、图片和 `javascript:` link 只能作为文本或无效 link 呈现，不能成为 markup/script。underscore emphasis 明确不在子集内，避免 `snake_case`/`__dunder__` 在复制时丢失下划线。
3. tool use/result 默认成为紧凑可折叠节点，错误结果自动展开；长 JSON/命令输出仍在边界内滚动，不让一条工具结果淹没整段对话。tool result 通过可见 branch 的 `tool_call_id` 跨 model-wire message 关联真实工具名。operator revision 的 durable transcript 仍保留安全包装作为审计事实，但 chat 会用不可变 `operator-message/<id>` receipt 精确投影回 operator 原文，不把内部包装伪装成用户输入。
4. detail tabs 使用 roving `tabindex`、方向键/Home/End、`aria-controls`/`aria-labelledby` 和真实 `hidden` panel；splitter 可键盘调整并持久化；composer 高度随输入 autosize。表单控件也按类型分层：text input 可以占满网格列，checkbox/radio 必须保持紧凑原生尺寸、贴近 label 并使用 accent color；否则 Delivery 这类高密度表单会把复选框渲染成大空白方块。颜色 token 至少按 WCAG AA 正文对比度约束调整，且提供 `prefers-reduced-motion` 降级。后续 axe 审计又修正了更细的结构问题：空 Sessions 列表在没有真实 option 时不再伪装成 listbox；顶部当前视图名是真实 h1；主题按钮的可访问名与可见文字一致；queued/cancelled 不再用低透明度压低正文/metadata 对比度；Markdown link 始终有下划线而不是只靠颜色区分。
5. `cmd/coder/console_e2e.js` 是真实浏览器 CDP harness：它构建真实 coder binary、创建临时 Git repo、启动 control-plane-only service、粘贴 token 连接 console，并验证 opening input、Markdown/XSS 边界、keyboard contract、splitter、主题、移动布局、高倍桌面缩放和浏览器 runtime exception。移动布局契约要求任务列表紧凑、detail 不从半个空屏之后开始、chat composer 固定在 viewport 底部；desktop feedback 是 topbar 下方的普通文档流 banner，mobile feedback 是 composer 上方的固定 banner。harness 必须用真实可见 feedback 做几何断言，确认它不覆盖 desktop composer/run controls 或 mobile Send，并且在页面滚动后仍可见、chat 底部预留包含其高度，而不是用空元素得到 vacuous pass。随后它启动真实独立 `coder worker`，让生产 OpenAI streaming adapter 对 loopback fixture 执行一次真实 durable tool call，并在浏览器中断言 tool use/result 的渲染、跨消息工具名关联和归因；tool output 不会假借 model-wire `user` 角色显示成 operator 发言。它还等待 queued operator projection 被不可变 keyed input receipt 替换，防止同一条输入在 chat 中重复；并断言 operator 原文、气泡外生命周期状态、时间 metadata、exact run tooltip 和 cancellation affordance 的结构边界，避免对话重新退化成 operations log。composer 附近的 Permission 控件也在同一真实浏览器中切到 `ask` 再切回 `auto`，并通过 control-plane detail API 验证 durable task record 两次落盘；这证明控件不是静态装饰，同时不改变后续 fixture 的启动策略。加 `--desktop` 时还通过 xvfb/Electron 验证 Web/Desktop 共享状态以及 renderer 读不到 operator token；安全外链仍交给系统浏览器/mail client，若 OS launcher 拒绝，主进程把受限错误事件传回共享 console 显示，而不是留下 unhandled rejection。harness 关闭时会等待并清理浏览器/Electron profile，避免 CI 或本机泄漏临时凭证状态。
6. `cmd/coder/testdata/console-empty-dark.png` 是空 dark shell 的 1440×960 视觉基线；harness 在同一个 Chrome 页面内用 canvas 做 absolute-pixel diff，CI 阈值为 2%，因此不依赖宿主机 ImageMagick/独立图像工具版本。它只防止 shell/layout 无意漂移，不能替代完整产品旅程截图审查。确有有意视觉变更时才用 `--write-baseline` 更新，并在 PR 中说明。

这些验证仍不是完整可访问性审计：axe 自动扫描、明暗主题、移动布局和 200% 桌面缩放已进入 CI，但尚未覆盖真实屏幕阅读器矩阵、Windows/macOS 桌面 shell、触摸设备实测或完整浏览器厂商矩阵；也不能把 Linux xvfb 的 Electron 结果等同于签名生产安装包。

## 可访问性与浏览器兼容矩阵 v0

本里程碑把可访问性从人工观感变成 CI gate：

1. `axe-core` 4.14.1 只作为测试/开发依赖存在，不进入 Go binary、Web runtime 静态资产或桌面安装包运行界面。真实浏览器 harness 在页面加载后注入 axe，并按 WCAG 2.0/2.1 A/AA 规则扫描；serious/critical violation 直接失败。当前覆盖空 chat 首页、advanced intake、Workers/Remote intake/Issue watches、任务 Chat、真实渲染的 pending approval fixture、全部 detail tabs、dark/light 主题、200% 桌面缩放和 mobile chat，而这些 fixture 路径 lower-impact violation 也保持为 0。
2. 结构修复遵循语义优先而不是 hack 扫描器：空 session list 在无 option 时退化为普通说明文字，有真实行时才恢复 listbox；topbar 当前视图使用 h1；主题按钮不再让 aria-label 与可见文字冲突；正文/metadata 的 dark/light faint token 满足 AA 对比度，queued/cancelled 不再通过 opacity 降低可读性；链接始终带下划线。
3. 浏览器兼容采用能力边界而不是 user-agent 黑名单：coder console 需要 streaming fetch/AbortController/TextDecoder/ReadableStream、ResizeObserver、`form.requestSubmit`、CSS `color-mix()` 和 `:has()`。因此 v0 支持矩阵是 Chrome/Edge 111+、Safari 16.2+、Firefox 121+；Electron 45 shell 的 embedded Chromium 天然满足该矩阵。缺少任一能力的浏览器会显示明确 `role=alert` 提示、隐藏 token/业务界面并禁用全部控件，避免半兼容浏览器把点击变成 outcome-unknown 操作。静态 HTML 还以 `browser-unverified` fail-closed 状态首发并默认显示兼容性提示；只有能力 gate 通过的脚本才能移除该状态，因此 Chrome 79 这类连 modern syntax 都无法解析的浏览器也不会留下看似可用但没有 handler 的 token/composer 表单。
4. CI 的真实浏览器证据仍是 Chrome + Linux xvfb Electron。Firefox/Safari 是根据上述能力和公开平台支持矩阵声明的 supported target，不是持续实测证据；真实 Firefox/Safari 回归、VoiceOver/NVDA/Orca、触摸设备矩阵仍属于生产缺口，不能把本里程碑说成完整可访问性认证。

## 生产级发布缺口

M6 之后仍不能把 coder 对外宣称生产级。GUI 只是生产化的必要部分，剩余硬性缺口包括：

1. 认证与边界：OIDC、细粒度授权、多租户配额、远程凭据代理、审计身份归属。
2. 安全隔离：受控 egress、依赖镜像、隐藏 oracle/future-source 信息、更多 sandbox/kernel isolation 验证。
3. 分发与运维：桌面安装包签名、自动更新、崩溃上报、遥测、日志导出、升级迁移、离线安装包。
4. 可靠基准：严格信息隔离后的 controlled benchmark、召回/误报统计、成本和延迟 SLO。
5. GitHub 产品闭环：webhook durable exactly-once/replay window 与更多事件类型、自动/机器人 PR 回写、inline review comment 处理、组织级权限模型；当前只有人工逐条确认的 conversation comment 写回。
6. Web console 的 Firefox/Safari 真实浏览器持续矩阵、屏幕阅读器审计、触摸设备实测，以及覆盖更多用户旅程的视觉回归。

因此 M6 的完成标准是“高质感单 operator GUI beta”，不是“生产级 SaaS/企业产品”。

## 桌面开发/运行方式

```sh
cd desktop
npm install
CODER_BINARY=/path/to/coder npm start
```

若 loopback service 已运行，Electron 会直接连接 `CODER_SERVE_URL`（默认 `http://127.0.0.1:7788`）；否则它尝试用 `CODER_BINARY` 或打包资源中的 coder binary 启动 `coder serve`。`CODER_HOME` 的解析与 CLI 一致，`CODER_TOKEN_FILE` 仅用于明确的测试/开发覆盖，不接受明文 token。`CODER_DESKTOP_WORKERS` 可改变自动启动 service 时的 embedded worker 数，默认 4。

v0 的 npm 依赖只用于桌面壳开发和运行，不进入 Go binary，也不要求 Web console 用户安装 Node。生产安装包签名、自动更新、crash reporting 和 OS 级发布流水线仍是后续缺口。

## Linux 桌面分发 v0

桌面分发采用 electron-builder，但只在明确边界内交付 unsigned beta artifact：

1. `npm run build:service` 在仓库根目录交叉/本机编译 `cmd/coder`，输出到 `desktop/build/coder`（Windows 目标未来为 `coder.exe`）。直接运行该脚本时默认目标跟随宿主平台，也可由 `CODER_PACKAGE_GOOS`/`CODER_PACKAGE_GOARCH` 显式覆盖；但正常打包不要手工组合这两个环境变量，而是由 `desktop/dist.js` 统一对齐。打包 binary 使用 `CGO_ENABLED=0`、`-trimpath`、`-buildvcs=false` 和 `-ldflags '-s -w'`：这是为了得到可复制的静态服务可执行文件并减少本地路径/调试元数据，不改变 service 的 durable 语义；常规开发和 CI 仍单独验证 CGO-enabled Go build。
2. `desktop/electron-builder.yml` 显式列出 shell 文件（`main.js`、`preload.js`、`package.json`、`icon.png`），并把 `build/coder` 作为 `extraResources` 放到安装产物 `resources/coder`。`desktop/main.js` 本来就在开发 fallback 之前优先探测 `process.resourcesPath/coder`，因此 packaged shell 不需要用户另行安装 CLI，也不会把 repo 内的开发 binary 意外当作发布内容。
3. `npm run dist` 构建 Linux `AppImage` 和 `deb`；`npm run dist:dir` 只构建 unpacked目录用于快速调试。两个入口都显式 `--publish never`，因此 CI/标签构建也不会隐式创建 GitHub Release 或上传 artifact；`dist.js` 还会拒绝调用方再用额外 `--publish` 参数改变这一边界。产物名采用 `coder-desktop-<version>-<arch>.<ext>`。Linux 图标来自可审查的 `icon.svg` 源文件生成的 `icon.png`；窗口运行时和系统桌面 metadata 使用同一图标。项目 Apache-2.0 `LICENSE` 也随可执行文件分发，packaging smoke 会拒绝缺失或空 license 的产物。
4. v0 每次打包只支持一个 Linux 架构：默认宿主架构，额外传 `--x64` 或 `--arm64` 可交叉打包单架构 artifact。`dist.js` 先把该 electron-builder 架构映射到 Go `amd64`/`arm64` 并编译 matching service，再调用 electron-builder；多架构 flags、不支持的 ia32/armv7l/universal、额外 `--linux` target matrix 或与目标冲突的 `CODER_PACKAGE_GOOS/GOARCH` 都会 fail fast。这是因为一个 artifact 只嵌入一个 `resources/coder`，不能允许 ARM64 shell 意外携带 x64 service。
5. `npm run dist:smoke` 不启动图形界面，而是检查 unpacked shell executable、`resources/app.asar`、可执行的 embedded `resources/coder`，并运行 embedded binary 的 `serve --help` 证明它确实能在当前 Linux 平台执行。`desktop/smoke-packaged-launch.js` 进一步在 xvfb 中启动真实 packaged shell，使用隔离 `CODER_HOME` 验证 embedded service ready、operator token/HMAC desktop proof 和 SIGTERM 后 service 不残留；unpacked/dpkg payload 直接给 Electron executable 发信号以验证 shell-owned service 生命周期，AppImage 则按容器 runtime 事实给 launcher process group 发信号。CI 的 desktop package smoke 构建完整 AppImage/deb 后对 unpacked、AppImage（用 `APPIMAGE_EXTRACT_AND_RUN=1` 避免依赖宿主 FUSE）和 dpkg 解包后的 shell 都运行同一 launch smoke；产品交互仍由真实 Chrome/Electron `console_e2e.js` 覆盖，不用打包 smoke 冒充端到端产品验证。
6. AppImage 的 freedesktop entry 不再无条件硬编码 `--no-sandbox`；默认保留 Electron/Chromium sandbox，AppRun 只在宿主确实缺少 unprivileged user namespaces 时才使用兼容性 fallback。CI 的 unpacked/dpkg 解包测试不经过真实安装，也不会安装 Debian AppArmor profile，因此会在一次性测试副本中显式设置 root-owned `chrome-sandbox`，而不是用 `--no-sandbox` 弱化测试语义。
7. `deb` 在 electron-builder 默认 Electron GUI 依赖之外显式声明 `git` 和 `bubblewrap`：前者是任务 worktree/clone 的基础运行时，后者是 Linux shell sandbox backend。实现通过追加 fpm `--depends` flags 完成，避免覆盖 electron-builder 默认依赖列表。AppImage 没有系统包管理器依赖机制，因此 AppImage 用户仍必须按 README 自行安装 Git/bubblewrap；这不是可省略约束。
8. electron-builder 和 Electron 只位于 `devDependencies`：它们不会进入 app.asar 的运行时依赖，也不要求 Web console 用户安装 Node。`tar` 通过 npm override 固定到 8.x，以避免构建机使用已停止修复的 tar 7 提取链；其余 npm audit 中的 glob/minimatch 问题属于构建期传递依赖，当前输入是仓库内受控路径，不能视为生产运行时暴露，但后续升级 electron-builder 时仍应重新审计。

这一层只证明“桌面 shell 和 service binary 能一起安装、启动和接受本地 smoke”。它明确仍不是生产发布闭环：没有代码签名、notarization、自动更新、崩溃上报、遥测 consent、离线安装镜像、Linux 发行版矩阵、macOS/Windows 证书/打包矩阵，也没有发布渠道或升级迁移测试。AppImage/deb 只能作为内部 beta 手工分发 artifact。

## 验证

- Go 侧继续执行完整验证：gofmt、三平台 vet、staticcheck、race tests、CGO build、`node --check`。
- operator-message SQL 生命周期必须有离线 ordering/claim/edit/cancel 测试，包括 edit 在 scan 后 claim 前获胜时 stale scanned bytes 必须冲突、edited bytes 才能继续 claim 的 exact-content CAS 回归；共享后端 smoke 至少覆盖 SQLite 单元测试以及 PostgreSQL/MySQL 的 sequence allocation、exact-collation lookup、claim CAS、queued edit/cancellation、terminal projection 和 opening-title batch query，避免只在 SQLite 验证占位符/排序规则。
- service control 集成测试必须覆盖“审批暂停时连续多条聊天输入，其中 queued row 被编辑/撤回后，恢复执行仍按提交顺序只承认 exact edited bytes”；这不是 UI 细节，而是 durable chat-first 的核心正确性。
- 静态 UI 不访问外部字体、图片或脚本，CSP 保持 `default-src 'self'`。
- Electron shell 的 main/preload/build/smoke 脚本都做 `node --check`；开发依赖不进入 Go binary。CI 还执行完整 Linux AppImage/deb 构建、unpacked packaging smoke，以及 unpacked/AppImage/dpkg 解包三种形态的 xvfb packaged launch smoke，验证 embedded service binary 存在、可执行、能运行 `serve --help`，并能被真实 packaged shell 启动/清理。
- Markdown parser 有 `node --test` 单元测试；真实浏览器 harness 还必须在页面内证明受信 link 可点、危险 link/HTML 没有变成元素，以及 opening input 在首个 worker run 前可见。
- CI 运行 `xvfb-run -a node cmd/coder/console_e2e.js --desktop`：同一 harness 覆盖 Web、Electron 共享状态、queued edit/↑ recall/Esc draft restore、会话内打字聚焦 composer、transcript selection Add-to-chat、空输入 Send disabled、activity grouping 的计数/折叠/错误展开/incomplete 默认展开/折叠状态记忆/复用 tool_call_id 计数、keyboard/splitter/theme/mobile contracts、axe WCAG 扫描、200% 桌面缩放、unsupported-browser fail-closed 边界和空 shell 视觉基线。真实 worker fixture 会执行两次顺序 bash tool call，因此 activity grouping 也直接用 durable use/result/use/result transcript 验证，而不是只测 DOM fixture。本地手动补充审查仍应检查长 transcript、真实审批流、artifact、restore/migration、屏幕阅读器和 Firefox/Safari 实机等 harness 尚未覆盖的高风险界面。
- 需要真实 UI 验证时，用本地 service 和测试 token 检查 Web 与桌面：连接、任务列表、transcript、审批、artifact、主题切换、导航和响应式布局。任何桌面特有能力都必须同时确认 renderer 读不到 token。

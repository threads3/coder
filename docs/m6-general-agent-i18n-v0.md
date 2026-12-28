# M6：通用 Agent 定位与中英国际化 v0

## 目标

coder 是通用 Agent，不只是编程工具。console 的第一用户旅程必须对非专业用户友好：用户用自然语言描述想让 coder 完成的工作，仓库、placement、model、GitHub、审批策略等都应是可选的进阶控制，而不是理解产品的前置门槛。

v0 同时建立中英双语界面基础：首先支持 English 和简体中文，默认跟随浏览器语言，operator 可以显式切换并持久化选择。Web/Desktop 共用同一套 console，因此同一实现同时覆盖两端。

## 定位修正

1. 面向用户的核心文案不再说 “coding task”。首页、intake、composer 和 suggestion 聚焦“描述要完成的工作”；文件、代码、文档和自动化都是 workspace 中的任务形态。主 agent workflow prompt 同步从“coding agent”修正为 general-purpose workspace agent；编码任务仍保留 code/test/semantic_review 的严格路径，非编码任务使用文件复查和任务适配验证，不强行要求测试；prompt 还要求模型默认使用用户请求的语言回答，同时保持路径、命令、标识符和证据原文不变。
2. 产品不谎称已经支持任意无 workspace 的通用云任务。v0 支持两种诚实路径：operator 提供项目文件夹或在所选机器上使用 Git 地址克隆，或留空后由所选机器上的 worker 创建一个空的隔离 workspace。空 workspace 在内部仍使用 coder 已有的 checkpoint/patch 安全边界：服务先创建一个 worker-owned empty source repository 和一条空 root commit，再创建普通 detached task worktree；因此通用任务创建的文件仍可审查为 patch。服务运行到达终态后也会为 empty workspace 写本地 patch/evidence artifact，因为 operator 没有另一个项目 checkout 可用来检查结果。后续通用 Agent 渐进披露里程碑把同一 task-scoped 提取扩展到普通仓库任务：非编码任务创建的文档、数据或脚本同样需要可审查结果；headless JSONL CLI 仍保持历史上的 issue-only 自动提取兼容边界。它不声称能访问 operator 未提供的任意本地文件，也不是云沙箱。
3. 技术控制仍保留，但归入 Options/Advanced/Operations。小白用户首要路径是：输入任务 → 选择或确认工作区 → 观察会话 → 审批/继续 → 查看结果。
4. agent/model/thread/checkpoint/run 等内部词不翻译成用户必须理解的术语；需要显示时优先使用“会话、运行、结果、待确认、工作区”。

## 国际化架构

1. 新增 `console_i18n.js`，在 `console.js` 前加载。语言资源是显式 dictionary，不做自动机器翻译，也不翻译缺失条目；缺失时回退 English，避免错误或半生不熟文案。
2. `en` 是源代码中的 canonical fallback，`zh-CN` 是第一批完整产品界面资源。浏览器语言以 `zh` 开头时默认中文，否则英文；operator 可在左侧 rail 切换，选择存入 `localStorage`。
3. v0 的语言切换使用 reload 重放静态界面。这样不会把已经渲染的用户消息、artifact 或 server evidence 错误重新翻译；语言偏好在 localStorage。[可信浏览器](browser-access.md)会重新验证身份，临时授权和手动令牌登录在刷新后需要重新连接。若页面 textarea 中仍有未发送草稿，切换前必须显式确认会丢弃草稿，不能把 operator 输入静默清掉。
4. 初始静态 HTML 中没有用户内容，因此启动时可以有界翻译静态 text/placeholder/title/ARIA。动态 UI 必须通过 `t(...)` 显式选择产品 chrome 文案；模型输出、operator 输入、文件内容、patch/evidence bytes、GitHub feedback、server exact error 永远不进入 dictionary 替换。
5. `html lang` 同步更新，ARIA label 与可见文案一致；语言切换控件本身有双语可理解 label。
6. v0 不做服务端错误消息全量翻译。server error 是 exact operational evidence，UI 可用本地化前缀说明“操作失败”，但保留原文以便检索、审查和日志关联。

## v0 覆盖范围

- 覆盖：左侧导航、连接 token、首页 composer、可选空 workspace、Suggestions、Sessions、task detail tabs、chat composer、run/stop、pending decisions、queued input、branch confirmation、artifact/evidence review、Delivery 主操作、intake、Remote task setup/Issue watches 的静态 chrome 与高频状态。
- 不覆盖：model/user/artifact 内容、server exact error、GitHub 外部文本、低频率技术诊断、Go CLI/TUI。CLI/TUI 国际化是后续独立里程碑，因为终端提示、测试 fixture 和机器可读 JSONL 边界不同。
- 视觉和交互不只换字：中文文案必须保持 composer 不溢出、移动布局不挤压、按钮长度可控；真实浏览器回归覆盖明暗主题、移动宽度和 200% 缩放。

## 小白友好交互原则

1. 默认路径少问问题：任务内容是唯一必要输入；项目可选，在输入框下方选择智能体、模型和审批方式。执行池的 placement 参数仅由 API 接收。
2. 每个危险动作使用“会发生什么”的短句，而不是内部一致性术语。例如 Stop 附近说明“会在安全执行边界停止”，Publish 说明“只有你确认后才会发到 GitHub”。
3. 技术状态保留可审查性，但不作为主叙事。exact error、run ID、placement、migration 仍可在 Operations/详情中查看。
4. 不用翻译掩盖能力边界。如果 remote、restore、publish 或 GitHub 功能不可用，文案必须明确说明原因，而不是泛化成“稍后重试”。

## 验证

- 真实 Chrome+E2E：中文/英文首页、composer、空 workspace intake、会话页、语言切换持久化、用户消息/artifact 内容不被翻译。
- Electron：同一语言偏好在桌面 shell 生效，token 隔离不变。
- axe、移动布局、200% 缩放、视觉基线；中文长文本不遮挡 Send/Stop。
- 完整 Go race/vet/staticcheck、node syntax、PostgreSQL/MySQL smoke。

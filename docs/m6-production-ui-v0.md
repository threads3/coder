# M6 生产级 GUI 与 Web/Desktop 互通 v0 设计

## 目标与边界

北极星仍是：给 coder 一个 issue，产出带测试证据、可审查的补丁；整个过程能安全暂停、恢复和撤销。M6 不重新定义 agent 能力，而是把已经 durable 的任务、审批、transcript、artifact、worker 和迁移控制面变成可操作的高质量 GUI，并让 Web 与桌面端共享同一份事实来源。

本里程碑的验收目标：

1. Web console 不再像内部调试页：提供清晰的信息架构、现代视觉系统、可读的任务工作区、明确的操作反馈、响应式布局和键盘可达性。
2. 桌面端不是复制一套 UI：Electron shell 加载同一个 `/coder/console/` 前端，并连接同一个 loopback service。Web 与桌面因此天然共享任务、审批、transcript、artifact、worker 和 provisioning 状态。
3. 桌面端改善单 operator 体验，但不削弱认证边界：operator token 不进入 renderer JavaScript；Electron 主进程只对明确的 loopback API 请求注入 Authorization。
4. 所有持久事实仍由 coder service、durable thread log、SQL queue 和 workspace artifact 决定。GUI 只是控制面，不能绕过审批、配额、lease、placement 或 durable replay。

本里程碑明确不做：多租户登录/OIDC、公网托管、移动端、编辑器级代码浏览、完整 IDE、webhook 驱动 intake、生产安装包签名/自动更新。它们是后续生产化缺口，不能用视觉完成度掩盖。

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
2. 主进程使用 Electron `webRequest` 只为同源 loopback API 请求添加 `Authorization` header。
3. preload 只暴露 `window.coderDesktop` 的能力标记和非敏感元数据，例如 `{ enabled: true }`；不暴露 token。
4. renderer 检测到桌面能力时隐藏手动 token卡片，其余业务逻辑保持同一 API 路径。任何 XSS 都不能从 `window` 或 sessionStorage 读取 token；现有严格 CSP 仍保留。
5. Electron shell 不代理远程服务、不接受命令行传入的明文 token、不把 token 写入 localStorage/cookie。

这不是多租户认证。它只改善单 operator loopback 使用体验；公网部署仍必须等待 OIDC/TLS/反向代理和审计设计。

## UX 信息架构

v0 采用任务中心的信息架构：

- 顶部：产品标识、连接状态、全局 refresh/scan、主题切换。
- 左侧：固定导航到 Intake、Tasks、Workers、Remote intake、Issue watches。
- 主区：任务列表作为工作队列；右侧/下方的 detail inspector 聚焦当前任务。
- Detail inspector 按操作顺序组织：状态元数据、transcript、pending decisions、runs、revision、artifacts、迁移/恢复等高级操作。
- 全局错误/成功反馈使用非阻塞 toast，而不是顶部一行容易被忽略的状态文本。
- 表格行、按钮、输入框保留焦点态；危险操作有明确颜色但不能只依赖颜色。

交互原则：

1. 默认可扫读：状态、时间、任务标题和操作按钮比内部 ID 更突出；ID 仍可复制/审查。
2. 不隐藏风险：approval、restore、retire、migration unlock 等操作必须在控件附近说明不可逆或安全边界。
3. 长 transcript 和 artifact 在 detail 内滚动，不让整页失控。
4. Web/Desktop 结构完全一致；桌面只增加系统级窗口/认证体验，不改变产品语义。

## 生产级发布缺口

M6 之后仍不能把 coder 对外宣称生产级。GUI 只是生产化的必要部分，剩余硬性缺口包括：

1. 认证与边界：OIDC/TLS、细粒度授权、多租户配额、远程凭据代理、审计身份归属。
2. 安全隔离：受控 egress、依赖镜像、隐藏 oracle/future-source 信息、更多 sandbox/kernel isolation 验证。
3. 分发与运维：桌面安装包签名、自动更新、崩溃上报、遥测、日志导出、升级迁移、离线安装包。
4. 可靠基准：严格信息隔离后的 controlled benchmark、召回/误报统计、成本和延迟 SLO。
5. GitHub 产品闭环：webhook/event-driven intake、PR 回写、review comment 处理、组织级权限模型。
6. Web console 的浏览器兼容矩阵、可访问性审计、端到端测试和视觉回归。

因此 M6 的完成标准是“高质感单 operator GUI beta”，不是“生产级 SaaS/企业产品”。

## 验证

- Go 侧继续执行完整验证：gofmt、三平台 vet、staticcheck、race tests、CGO build、`node --check`。
- 静态 UI 不访问外部字体、图片或脚本，CSP 保持 `default-src 'self'`。
- Electron shell 的 main/preload 都做 `node --check`；开发依赖不进入 Go binary。
- 需要真实 UI 验证时，用本地 service 和测试 token 检查 Web 与桌面：连接、任务列表、transcript、审批、artifact、主题切换、导航和响应式布局。任何桌面特有能力都必须同时确认 renderer 读不到 token。

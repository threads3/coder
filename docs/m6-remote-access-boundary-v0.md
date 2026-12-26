# M6 远程访问安全边界 v0 设计

> 本文记录直接通过 HTTPS 访问服务的 v0 设计。个人用户通过 SSH 将另一台机器加到同一任务列表时，请阅读[自有云主机接入与撤销](self-hosted-agents.md)。设备配对有独立的机器身份、授权期限和操作范围。

## 目标与边界

coder serve 的默认形态仍是单 operator、loopback、bearer token。这个默认形态不承诺网络隔离之外的任何生产身份语义，但能避免把控制面误暴露到局域网。M6 远程访问边界 v0 的目标不是把 coder 变成多租户 SaaS，而是给明确的自托管远程访问提供一个 fail-closed 传输层：

1. 明文 HTTP 永远只允许 loopback；`0.0.0.0`、物理网卡地址或 wildcard listener 不允许在没有 TLS 的情况下启动。
2. 操作者可以显式提供 TLS certificate/private key，把 service 以 HTTPS 暴露在指定地址或 wildcard 地址。
3. 操作者可以进一步提供 client CA，要求所有远程客户端持有由该 CA 签发的 client certificate（mTLS）。配置 client CA 后不存在“部分请求退回 bearer-token-only”的宽松模式。
4. TLS private key 与 operator token 一样属于控制面凭据；client CA bundle 则决定哪些客户端证书可信。它们的配置路径 lexical location 与最终目标都必须位于任何导出的 task workspace 之外，文件必须是 regular file，且权限不得削弱对应安全语义。
5. 浏览器、API、webhook、console 和 x/serve REST/SSE 仍走同一 authenticated service boundary；TLS/mTLS 只保护传输和客户端机器身份，不绕过 operator bearer token、审批、placement、durable queue 或 workspace isolation。

明确不做：OIDC 登录、多用户/多租户授权、细粒度 RBAC、审计主体归因、credential proxy、公网托管入口、证书自动签发/轮换、HSTS/安全代理配置模板、Windows/macOS 桌面远程连接。v0 的 mTLS client certificate 表示“某台被授权的 operator 机器”，不是应用层用户身份；不能把 client certificate CN 当作审计主体。

## 配置契约

```sh
coder serve \
  --addr 0.0.0.0:7788 \
  --tls-cert-file /etc/coder/tls.crt \
  --tls-key-file /etc/coder/tls.key
```

可选加强：

```sh
coder serve \
  --addr 0.0.0.0:7788 \
  --tls-cert-file /etc/coder/tls.crt \
  --tls-key-file /etc/coder/tls.key \
  --tls-client-ca-file /etc/coder/operator-clients-ca.crt
```

规则：

- `--tls-cert-file` 与 `--tls-key-file` 必须同时出现；只给一个会拒绝启动。
- `--tls-client-ca-file` 只有在完整 TLS certificate/key 配置下才有效。
- 没有 TLS 配置时，listener 只允许 `localhost` 或 loopback IP；有完整 TLS 配置时，loopback、物理网卡地址和 wildcard 都允许，由操作者显式选择部署形态。
- TLS 最低版本为 TLS 1.2，使用 Go 标准库的安全默认 cipher/curve 配置；v0 不开放 cipher-suite 自定义。
- private key 权限必须是 owner-only（不得带 group/other 读写位）。certificate 和 CA bundle 是公开配置，可以 world-readable，但仍必须是 regular file 且不得允许 group/other 写入；CA bundle 的完整性本身就是 client certificate trust decision 的一部分。
- certificate/key/CA 路径可以是通过 symlink 指向的证书管理目标；安全检查同时覆盖配置路径自身和最终目标。private key 和 client CA 不得有任何一端位于 exported workspace 内，否则模型可通过 workspace-confined file tools 读取 key，或替换 workspace 内 symlink/CA 来影响未来的 client trust decision。启动时校验是对明显误配置的 fail-closed 防护，不是跨未来 intake 的全局 invariant；operator 仍必须把这些文件放在永远不会作为 task repository/workspace 导出的位置，动态 intake/独立 worker 的全量 secret-location 联防属于后续硬化。

## 为什么不是“只加一个 bind 0.0.0.0 开关”

coder 的 bearer token 能执行代码、审批工具、读取 artifact、触发 GitHub 写操作，等价于完整控制面能力。明文 wildcard listener 会把 token 和控制命令暴露给网络路径上的观察者，也会让任何能访问端口的人直接尝试重放token。这样的“便利开关”无法通过 warning 变成安全边界，因此实现上直接拒绝，而不是打印提醒后继续。

TLS 解决了传输机密性和服务端身份；mTLS 进一步解决“端口暴露即可能反复尝试 bearer token”的被动暴露面。它们仍不解决应用层身份：所有请求仍共享同一个 operator token，服务端无法区分不同人员、执行细粒度授权或写入个人审计主体。

## 与 Web/Desktop console 的关系

Web console 不绑定传输协议。浏览器访问受信任 CA 或已安装企业 CA 的 HTTPS 地址时，仍粘贴同一 operator token；静态页面本身仍不含任务数据。

桌面端 v0 的自动 token injection 仍只面向 loopback service。这个边界有意保守：Electron shell 不把 operator token 注入未知远程来源，也不要求用户把 token 放进桌面配置文件。远程 HTTPS 使用场景在 v0 以浏览器/API 为主；桌面远程连接、证书 pinning 与 OIDC 登录属于后续产品切片。

## 反向代理、webhook 和 OIDC 的位置

mTLS 是 listener 级边界，TLS handshake 发生时无法按 HTTP path 放行。因此直接暴露的 `--tls-client-ca-file` service 无法接收 GitHub webhook：GitHub 不会持有 operator client certificate。需要公网 webhook 的部署应二选一：不为该 listener 配置 client CA（webhook endpoint 仍由独立 HMAC secret 保护），或在 operator 自己控制的反向代理中按 path/主机拆分 webhook 与 operator console/API，并只给后一路径套用额外客户端证书策略。coder v0 不提供该代理配置模板。

v0 不禁止操作者把 coder 放在已有反向代理之后，但 coder 不会把 `X-Forwarded-For`、`X-Forwarded-Proto` 或代理注入的用户 header 当作认证事实。生产级 OIDC 必须由 coder 自己验证登入令牌，或在一个明确信任的 deployment boundary 内与代理共享签名/身份契约；否则模型或远程调用方可以伪造身份头。该设计尚未实现，因此本里程碑不把任何代理部署声明为多用户安全。

## 验证边界

测试覆盖：

- plaintext loopback 继续可用，plaintext physical/wildcard listener 拒绝；
- TLS cert/key 不完整、client CA 缺少 TLS、key 权限过宽、key/CA 位于 exported workspace、CA bundle 可写/非 PEM 都拒绝；
- 使用临时自签发 CA、server certificate 和 client certificate 启动真实 `coder serve`；
- 无 client certificate 的 TLS handshake 被拒绝；
- 有 client certificate 但无 bearer token 的 API 请求仍被认证层拒绝；
- 有 client certificate 且有 bearer token 的 API 请求成功。

这些测试只证明传输/认证边界，不证明生产证书运营、浏览器证书安装体验、OIDC、多用户授权或审计语义。coder 因此仍不能称为生产级远程多租户产品；本里程碑只是把自托管远程访问从“明确不可能”推进到“单 operator 可 fail-closed 自托管”。

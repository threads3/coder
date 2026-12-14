# M4 GitHub webhook 触发 issue intake v0

## 目标

M5 已有 operator-managed issue watch 轮询：匹配 label 的 open issue 会以 immutable prompt 快照进入 durable remote provisioning，并用共享 SQL 的 issue object ID dedupe。轮询 correctness 已经成立，但默认 30 秒周期让自动化响应偏慢。本切片增加 GitHub webhook 触发面，使 `issues` 事件能立即唤醒同一套权威 intake 流程，同时不把 webhook payload 变成新的信任或恢复边界。

## 核心边界

- webhook 是**触发器**，不是 intake 权威。endpoint 只使用 payload 中的 repository identity 选择要唤醒的 watch，并可把 issue number 当作 lookup hint；issue 是否存在、是否 open、是否带 label、标题/正文/评论是什么，必须由服务端随后调用 GitHub API 重新拉取并复用同一 open/label/dedupe admission gate 判断。payload 中的 issue 文本永远不会直接进入 prompt，issue number 也不会单独授权 intake。
- webhook delivery 不追求 durable exactly-once。GitHub 事件本身可以重复、重放、乱序；重复触发会被 coalesce/rate-limit，即使真的重复执行也只是只读 GitHub fetch/scan，最终仍由共享 SQL issue-intake key 与 pending provisioning 的原子事务保证同一 issue 最多接入一次。
- 为保持恢复语义诚实，v0 不把 webhook row 伪装成 durable correctness authority：服务崩溃可能丢失一个已 ACK 但尚未处理的触发，因此 webhook 模式必须保留周期性 polling backstop。`--issue-poll-interval 0` 与 webhook secret 同时配置会拒绝启动；需要更低 backstop 延迟时可显式配置最小 5 秒。
- webhook endpoint 不使用 operator bearer token，因为 GitHub 不可能持有该本地控制面凭据。它使用独立的 HMAC-SHA256 secret 验证 `X-Hub-Signature-256`；secret 只来自 `CODER_GITHUB_WEBHOOK_SECRET` 或 `--github-webhook-secret-file` 指向的 regular 0600 文件，绝不写入 SQL、日志、响应或任务/artifact。webhook 会把外部事件频率转化为 GitHub 读 API 成本，因此启用 webhook 时还强制要求 `GITHUB_TOKEN`/`GH_TOKEN`；避免耗尽 unauthenticated 60 requests/hour quota。
- service 默认仍只监听 loopback。webhook 若要从公网可达，操作者可以显式使用 `m6-remote-access-boundary-v0.md` 中的 TLS 远程监听边界（直连 webhook 不能同时使用 listener 级 mTLS），或通过自己控制的反向代理/tunnel 转发到该 endpoint；组织级网络策略、证书运营和代理安全模板不属于本 v0。endpoint 的 HMAC 只证明 GitHub webhook 请求来源，不是 operator 控制面认证替代品。
- v0 只处理 `issues` event；其他 event 返回 202 ignored。处理动作也不根据 payload action 分支，因为权威状态必须重新拉取。

## 请求和调度形状

`POST /coder/v1/github/webhook`：

1. body 上限 1 MiB；只接受 POST。
2. 必须带格式正确的 `X-Hub-Signature-256: sha256=<hex>`，并用 constant-time HMAC 比较；缺失/错误返回 401，且不得读取 watch 或触达 GitHub。
3. `X-GitHub-Event` 不是 `issues` 时返回 202 ignored。
4. JSON 必须包含 canonical `repository.full_name`；`issue.number` 若存在只作为 lookup hint，缺失/非正数时回退到普通 repository scan。payload 其余字段即使畸形或含恶意文本也不会进入模型/prompt。
5. 合法请求被非阻塞写入内存 wake channel，立即返回 202。channel 满时丢弃多余触发并仍返回 202，因为 polling backstop 保持 correctness；这同时防止 webhook flood 把控制面内存变成无界队列。消费端会非阻塞合并队列里完全相同的 repository/issue wake。

service 的 issue-watch goroutine 在同一个 select loop 中串行处理 ticker poll 与 webhook wake，避免 webhook 和周期轮询并发扫描同一 mutable GitHub list。带正数 issue number 的 wake 对匹配 repository 的 enabled watch 共享一次 authoritative `FetchIssue`；无 number 时才走普通 incremental/full list scan。exact hint 不推进 list high-water，因为单个 issue 不能证明其他行状态。webhook 触发还有 service-wide 与 per-repository 的 5 秒内存 rate limit；被合并或丢弃的触发由 mandatory polling backstop 恢复 correctness。没有匹配 watch 时不触达 GitHub。

## 观测与控制台

webhook 不引入新的产品表。watch 的 `last_poll_at/error` 仍由同一条 `RecordServiceIssueWatchPoll` 路径记录，因此控制台看到的是权威 poll 的结果，而不是 payload 是否曾经到达。v0 不在控制台显示 webhook delivery ID；它只是低延迟触发证据，不是业务状态。

## 非目标

- 不实现 organization webhook 多 secret、per-repo secret rotation、webhook delivery durable inbox 或 replay window。
- 不处理 pull request review comment、check run、push 或 workflow event，也不自动把外部评论喂给模型。
- 不实现 OIDC/多租户 principal；TLS/mTLS 单 operator 远程传输边界见 `m6-remote-access-boundary-v0.md`。
- 不把 webhook 当成暂停 watch 后仍允许 intake 的旁路：paused watch 不会被 webhook 处理。

## 验证

离线测试覆盖：disabled endpoint、missing/malformed/wrong signature 不触发 poll，非 issues event ignored，合法 HMAC `issues` event 触发真实 GitHub fixture 的权威 fetch/admission，重复事件不重复创建 provisioning，exact-hint fetch、5 秒 rate limit、重复 wake coalescing、paused watch 不绕过、secret file 权限/互斥配置、缺少 polling backstop 或 GitHub token 时启动 fail closed。

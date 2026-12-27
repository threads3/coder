# M5：service/worker v0 边界

## 目标

北极星要求 coder 的运行可以安全暂停、恢复、审查和撤销。M5 的服务化切片先固定执行边界：多个 coding workspace 可以由一个 `x/serve` worker 服务执行，同时 REST 线程投影、审批恢复和 coding agent 的真实执行写入同一份 durable thread log；随后在同一边界上增加动态注册、显式 intake 和单 operator Web 控制台 v0。

当前实现：

- 新增 `coder serve`，在 loopback 地址提供 threads3 原生 REST/SSE 内核和 coder 产品级任务控制 API。`--workers` 为正数时 service 内嵌执行；显式 `--workers 0` 会把该进程固定为纯控制面，仍负责认证、注册、intake/admission、控制台和运行查询/取消，但不消费队列，并拒绝会在请求上下文本地执行 coding agent 的 streaming run/resume、非后台 resume 和非后台 outcome reconcile；后台 reconcile 是 durable admission，可由独立 worker 执行；纯控制面可以推进 migration 的 SQL 协调状态，但不会执行 export/import 的 checkout mutation。
- 新增 `coder worker`，不开放 HTTP 控制面，只在同一共享 SQL queue 上运行 worker，并周期性扫描任务记录注册 workspace agent；同一宿主机可运行多个独立 worker 进程组成小型 worker 池，也可以承接 `--workers 0` 控制面提交的 durable queue work。
- 新启动任务记录在共享 SQLite thread store 中；`coder resume`、`coder task revise` 和 service worker 可以使用同一份会话日志。
- service 默认使用同一个 SQLite 数据库中的 durable SQL queue；也可通过受保护的 `service-store.json` 选择 PostgreSQL 或 MySQL 共享 SQL 后端。worker 崩溃后未确认的队列项可以重新租用，线程写所有权由 SQL lease 跨进程保护。队列 admission 会为每个 workspace agent 写入 opaque execution-domain placement key（稳定本地 placement host 派生），worker 的 SQL dequeue 只可见匹配 key 或 legacy 无 placement 的工作。coder worker 通过扫描同一 operator inventory 获得能力，而不是按单个 workspace 分配；因此正确的异构边界是本地执行域。每个域只使用一个 key，scan/intake 新增 workspace 不增加 filter cardinality，也就不会让新 intake 与已有 queued work 竞争有界的 placement slot。
- 每个任务 workspace 作为一个 service agent 暴露，agent 名为任务 ID。执行型 service/`coder worker` 会通过共享 SQL worker directory 周期发布随机 process-instance worker ID、execution-domain placements、可构造 agent 和小型非 secret metadata（包括 canonical thread、仓库/路径和 issue 显示字段）。纯控制面不伪造本地执行能力；它把这些心跳合并为远程 workspace discovery，并用 threads3 的显式 remote registration 做 placement-bound admission。对于远程机器上已经存在并被该机器 worker 扫描到的任务，控制台可以列出任务并共享控制 transcript、审批、取消和 revision；真实 checkout mutation 仍只发生在拥有该 workspace 的远程 worker 上。
- service 创建 thread 时通过 `ThreadMetadata` 写入精确 `workdir`；`x/code` 对共享 store 中缺少 workspace 绑定的 thread fail-closed。
- 每次 invocation、streaming、resume 或 reconcile 都持有对应 workspace 的 coder 锁，避免 service 与 CLI 同时修改同一 checkout；steering 只写 durable 会话 inbox，不直接接触 checkout。
- 服务要求本地 operator bearer token；token 只写入 `operator-token` 文件，不打印到终端。
- 支持显式动态注册：`POST /coder/v1/tasks/scan` 扫描启动后由 CLI 创建的任务并注册为 workspace agent，无需重启 service。
- 支持显式任务 intake：`POST /coder/v1/tasks/intake` 输入 prompt 或 issue URL，可选已有目录或 Git 地址，创建 workspace、持久化与 CLI 相同的启动快照、动态注册 agent，并把首个 prompt 放入 durable SQL queue。请求带 `placement` 时进入远程 intake/clone：控制面预分配 task ID，把版本化、无凭据的启动 spec 写入共享 SQL provisioning row；目标执行域 worker 通过 compare-and-swap 认领，在 worker 本地从绝对 repo 路径或 clone URL materialize workspace，注册 agent，并用由 task ID 派生的稳定 input key 入队首个 prompt。`pending` 可在被认领前取消，`failed` 必须显式 retry；已认领行不伪装可取消，因为 clone、workspace mutation 或首次 queue admission 可能已经开始。clone URL 只允许 `https`/`ssh`/`file`；HTTPS 禁止 userinfo，SSH 禁止密码，认证材料只能来自目标 worker 自己的 Git/SSH 配置。远程 intake v0 不支持 in-place；控制面也不要求本地存在模型凭据，模型名由认领 worker 在 materialize 前解析和验证。
- 支持显式 GitHub issue watch：`POST /coder/v1/issue-watches` 由 operator 配置 canonical github.com `owner/repo`、label（默认 `coder`）、必选远程 execution-domain placement、可选 clone URL/model/approval mode；service 按 `--issue-poll-interval`（默认 30 秒，最小 5 秒，`0` 禁用）轮询 open issues；首轮/进程重启后的扫描会分页到匹配集合末尾，避免仍在 open 状态的已接入新 issue 永远遮住更老 issue。单个 service 进程在完成扫描后可用 GitHub inclusive `since` high-water（带少量重叠）降低 API 成本，并至少每小时回到一次完整分页扫描作为 mutable list 的安全backstop；该 high-water 只是内存优化，崩溃或重启不会成为正确性权威。v0 只读 GitHub，匹配 issue 的标题/正文/最近评论在抓取时刻组成不可变 prompt 快照；后续 issue 更新不会静默改任务，必须用现有显式 revise。每个 issue 用 GitHub 返回的不可变 numeric object ID 在共享 SQL 中有 durable dedupe row（owner/repo/number 只作审计显示，因此仓库 rename 不会重跑同一 issue），provisioning row 与 dedupe row 在同一 SQL 事务和 lifecycle critical section 中提交，因此重复轮询、重复 watch 或多个控制面不会把同一 issue 建成两个任务。watch 可 pause/resume/delete；pause/delete 与新 admission 使用同一 lifecycle critical section，operator 操作提交后，使用旧 enabled 快照的 poller 也不能继续接收新 issue。delete 只删除已暂停配置，dedupe/task 审计仍保留，重建 watch 不会重跑旧 issue。GitHub token 只来自控制面进程环境 `GITHUB_TOKEN`/`GH_TOKEN`，不写入 SQL/日志；clone 凭据仍只来自目标 worker 本地 Git/SSH 配置。自动 intake 必须指定远程 placement，避免 untrusted issue input 意外直接在控制面机器执行。service 还可配置独立 GitHub webhook HMAC secret（`CODER_GITHUB_WEBHOOK_SECRET` 或 0600 `--github-webhook-secret-file`）：`POST /coder/v1/github/webhook` 只接受 valid `issues` event，并只把 repository identity 当成唤醒提示、把 issue number 当成 lookup hint；随后仍通过 authoritative GitHub fetch/scan 重新判断 open/label/prompt，payload 文本不会直接进任务。webhook wake 是有界内存调度提示，不是 durable inbox，因此 webhook 模式必须保留非零 polling backstop；为控制外部事件转化为 API 成本，启用 webhook 还要求控制面配置 `GITHUB_TOKEN`/`GH_TOKEN`，并在进程内按 service-wide/per-repository 5 秒速率合并触发。
- 新增 `/coder/console/` 单 operator Web 控制台 v0：任务列表/scan/intake、GitHub issue watch 创建/暂停/恢复/删除和最近 dedupe 映射、线程状态、实时 transcript、运行发现和 durable 取消、逐项 approve/reject 审批、turn-limit continue/stop、显式 revision prompt、人工 outcome-unknown reconcile verdict、checkpoint restore/undo、远程 worker assignment 的 retire/reinstate、显式 checkout migration 的启动/重试/取消、placement decommission、patch/evidence artifact 查看和 restore 前后 artifact 历史快照查看全部通过认证 API 完成。

## 明确非目标

v0 仍不是完整托管 worker 池：

- 不支持 GitHub Enterprise/多 host，也不自动评论 issue、push、创建 PR 或 merge。GitHub webhook 只支持 canonical github.com 的 `issues` event 低延迟触发，且不是 durable inbox 或 payload 权威；issue watch 本身必须由 operator 显式创建，轮询/webhook 唤醒后的权威扫描只读带指定 label 的 open non-PR issues，并分页发现全部匹配候选。控制台也只能使用这组 API 和 x/serve REST/SSE，不能绕过 durable log。
- 跨机能力覆盖两类 workspace：远程机器上预先存在且被远程 `coder worker` 扫描注册的 workspace，以及通过 durable remote intake/clone 在目标 worker 上新创建的 workspace。共享 PostgreSQL/MySQL 让控制面可以发现这些能力、把 revision/审批/取消放入带远程 placement 的 durable queue、读取同一份 thread log，并审查经 SQL 复制的固定 `patch.diff`/`patch.json`/`evidence.json`/`artifact-errors.jsonl`；它仍不能在控制面执行 checkpoint restore。控制台会明确禁用远程 restore 操作。显式 checkout migration 可以在两个已扫描执行域之间搬运 checkpoint 重构的 workspace 状态和固定 review/restore artifact。它继承 checkpoint 边界：Git ignored 文件不会被捕获或传输；任务稳定 scratch 也不传输，因为它是机器本地、可重建的依赖缓存，迁移后的首次执行可重新安装。它不是灾难恢复：source 必须仍能导出 checkpoint package，target 必须已经有同一 task identity/policy 的可构造 workspace 记录和 base Git object；in-place checkout 不适用 checkpoint package migration。remote intake/clone 只解决“首次创建”这一目标 worker materialization，不反向表示 migration 可以恢复已经不可用的 source。
- worker heartbeat 是 operational discovery，不是 liveness lease、安全边界或路由权威。durable assignment row 现在是 task identity 的长期路由权威，但它仍不证明 worker 存活、也不保存 checkout/artifact。崩溃 worker 的 row 可有界保留以便区分优雅退出和失联；控制面导入的 remote registration 是进程内 admission cache，worker 长时间离线且 heartbeat 被 retention 清理后，重启的控制面可能需要 worker 重新上报才能再次发现该任务。placement decommission 是独立的永久 tombstone：只有在没有 active/migrating assignment、没有未完成 migration 且没有 pending/provisioning 远程 intake 涉及该 placement 后才能写入，使用它的 worker 会退出或拒绝启动。TLS/OIDC、多租户 quota 和远程 sandbox 仍是后续切片。
- 服务启动后创建的**已有任务之外的旧 JSONL 会话不会迁移**。`workspace.json` 空 `session_backend` 表示 legacy per-project JSONL；新任务写入 `session_backend: shared-sql`。legacy workspace 仍可被 service 用于新 thread，但旧 thread 不会出现在 SQL store 中。
- service 控制面的动态扫描仍是显式 API 操作；service 本身不做后台 watcher。独立 `coder worker` 为了发现并执行新 intake 的队列项，会按 `--scan-interval` 在本地任务记录上周期性扫描，但扫描只注册 agent，不会自行创建输入或绕过 queue admission。
- `coder serve` 不替换人工发布/审批边界；REST approve/reconcile 只是同一 durable approval/audit 机制的服务入口，控制台不会替 operator 推断 outcome-unknown verdict。

## 存储布局

默认共享数据库为：

```text
<state>/threads3/sessions/service/coder.db
```

可选后端配置文件为：

```text
<state>/threads3/sessions/service/service-store.json
```

文件必须是 regular file、不得带任何 group/other 权限（通常 `chmod 0600`）、恰好一个 JSON object。SQLite 是缺省值；网络后端示例：

```json
{"backend":"postgres","dsn":"postgres://user:password@db.example.internal/coder?sslmode=verify-full"}
```

或：

```json
{"backend":"mysql","dsn":"user:password@tcp(db.example.internal:3306)/coder?tls=true"}
```

`service-store.json` 只能由 operator 在受保护目录中显式创建/修改；不要用命令行参数传 DSN，避免 shell history 成为凭据存储。coder 不会把 DSN 复制进 `workspace.json`、事件或错误文本。网络数据库会持有 transcript、审批和队列内容，因此它是证据信任边界的一部分：远程部署时应使用专用数据库、最小权限账号和数据库原生 TLS 参数。backend family 和网络 logical endpoint 都是非敏感迁移元数据：新任务会记录 `session_store_backend` 和 `session_store_endpoint`；早期 shared-sql 记录缺省视为 `sqlite`。endpoint 只包含主机/socket、数据库以及 PostgreSQL search_path 这类决定 unqualified schema 表位置的字段，不包含密码。此后直接把配置切到另一个 backend family、主机/socket、数据库或 search_path 不是迁移，resume/service 会 fail-closed，而不是在空数据库里假装线程不存在；只轮换同一 endpoint 的密码仍可使用。修改 `service-store.json` 后必须重启所有 `coder serve`/`coder worker`；仍在运行的进程会拒绝新的 mutating HTTP admission 和新 workspace 注册，但已经入队到旧数据库的工作会继续用该进程持有的旧后端一致 drain，避免既丢任务又把新旧数据库写成分裂历史。

所选数据库同时保存：

- `log.NewSQL` 的 durable thread log；
- `serve.NewSQLQueue` 的 run queue、共享 run rows、queue placement side table、worker directory rows 和 durable worker assignment lifecycle rows。

同目录的 `placement-host-id` 是稳定随机本地执行域身份（0600，不是凭据）：service 与 worker 用它派生 opaque execution-domain placement key。创建时先完整写入并同步临时文件，再用不覆盖现有文件的 hard link 原子发布最终路径，避免并发/崩溃暴露空身份；文件损坏会让服务启动 fail-closed，因为静默换身份会把已排队工作 stranded 在旧 key 下。

执行型进程默认每 2 秒替换自己的 worker heartbeat snapshot， graceful close 再 best-effort 删除该行。一个 heartbeat 包含 worker 级 placement filter、当前 registry 中真实可构造的 agent，以及每个 agent 的小型字符串 metadata；显式 remote admission entry 会被故意过滤，避免控制面把“可路由到别处”误报成“本地可执行”。metadata 是共享 SQL 中的明文操作数据，只允许 canonical thread、仓库/路径和 issue 显示字段这类非 secret 事实，不能放 token、DSN 或大内容。多个同 placement worker 可合法服务同一 agent；不同 placement 同时声称同一远程 agent 会被视为冲突并拒绝新 assignment，而不是任选一个执行域。

heartbeat 只是发现证据，durable assignment row 才是路由生命周期权威。控制面首次导入远程 workspace 时为该 task identity 创建 active assignment；之后同 placement rediscovery 只是刷新进程内 registration cache。若 heartbeat placement 与 active row 不同，coder 会关闭新输入 admission，必须由 operator 显式 migration；若 row 是 revoked tombstone，rediscovery 永远不会自动复活它，必须显式 reinstate。assignment row 不证明 worker 存活，也不复制 checkout 或 workspace 文件。migration 只改变未来输入的 routing authority；已经入队的 row 保留 admission 时固定的 placement 并仍可能由原执行域 drain。显式 migration/reinstate 要求目标 execution-domain 的原始 heartbeat 已扫描同一 canonical task thread；若 durable thread 已存在，目标扫描的 checkout path 还必须与线程 `workdir` 绑定完全一致，因为 x/code 会在每次 invoke/resume 前重新强制这一绑定。允许旧/新执行域扫描短暂重叠，因为显式 operation 正是解除这种重叠的方式，但重叠消失前同步仍 fail-closed。worker 每次完整扫描都会收窄后续 heartbeat capability：已删除或不再可构造的 workspace 可继续 drain 已入队工作，但不能作为 migration/reinstatement 目标证据。

该路径故意位于 threads3 `sessions` 子树内。`x/code` 已对整个 sessions 子树做 shell 读拒绝；把数据库放到 config 目录其他位置会让离线 shell 的宽宿主读视图看到 transcript/审批内容。

operator token 默认是：

```text
<state>/threads3/sessions/service/operator-token
```

文件权限为 `0600`，原子创建。默认路径同样在 shell 拒绝读取的 sessions 子树内，避免 worker 中的 shell 命令把服务控制面凭据读入模型上下文。不要用命令行参数传 token。

任务目录顶层仍保存当前 review artifact；restore 历史快照保存在 `<task>/restore-artifacts/<safety-checkpoint>/<before|after>/`。该目录是任务本地审计数据，不是通用文件服务命名空间；控制台只能通过 audit index 和固定 artifact 名称读取。

## 动态注册和任务 intake

`coder serve` 启动时仍会扫描已有任务；启动后新增的任务有两条显式控制面路径：

- `POST /coder/v1/tasks/scan`：重新扫描任务记录，把尚未注册的合法 workspace 注册为 agent。重复扫描幂等，单个损坏记录只产生 warning，不影响其他任务。
- `POST /coder/v1/tasks/intake`：一步创建并启动新任务。请求 JSON：

```json
{
  "repo": "/absolute/path/to/repo",
  "prompt": "fix the bug",
  "model": "deepseek:deepseek-flash",
  "approval_mode": "auto",
  "in_place": false
}
```

同一接口也支持直接从 Git 地址开始。先查 `GET /coder/v1/service` 的 `git_clone`。本机请求发给当前服务，配对请求经 `POST /coder/v1/targets/{id}/api/coder/v1/tasks/intake` 转发给所选主机。下面的 `request_id` 仅为示例，每个新任务由调用方生成独立的随机 ID。

```json
{
  "clone_url": "https://github.com/threads3/coder.git",
  "prompt": "Explain how to run the tests",
  "request_id": "905fe45e89e2a482592a25c8db6823fe"
}
```

省略 `placement` 时，接收服务使用本机 Git 权限克隆默认分支，记录 `clone_url` 和 `clone_branch`，在独立工作树中启动任务。地址可以是 HTTPS 或 SSH，不能带密码、HTTPS 用户信息、查询参数或片段。只对本机操作员开放本地 `file:///` 镜像。`clone_url` 与已有项目路径、指定基线或原地工作互斥。通过 API 显式传 `placement` 时仍使用共享 SQL 执行池。配对设备不可指定 `placement`。

配对请求必须带 `request_id`。连接中断后向原目标的 `POST /coder/v1/tasks/intake/receipt` 提交同一 `request_id`。`202` 且 `status` 为 `preparing` 表示仍在准备，不能当作任务成功。`unknown` 表示结果待核对。只在回执返回任务和首条操作员消息后确认已接收。

`prompt` 与 `issue_url` 必须且只能提供一个；`model` 和 `approval_mode` 可省略并使用 `coder serve` 启动时配置的默认值。`repo` 必须是绝对路径，避免 service 进程当前目录变化改变任务含义。intake 会复用 CLI 的同一份启动快照逻辑：模型、审批模式、预算、fallback、sandbox network/read roots 和 policy 都写入 `workspace.json`，因此之后 CLI `resume`、service worker 和 checkpoint rollback 看到一致语义。

成功响应为 `201`，包含 `task_id`、`agent`、`thread`、`run_id`、`workspace`、`model`、`approval_mode` 和 `status: queued`；checkpoint 捕获失败不会阻止任务入队，但会以 `checkpoint_warning` 返回。API 只同步等待 durable queue admission，不等待模型执行完成；执行状态仍通过 x/serve 的 run/thread API 查询。若 queue admission 失败，workspace 和注册记录可能仍然存在以便操作员恢复，错误响应会包含对应任务上下文；不会假装执行已经开始。

service worker 在每次 invocation、审批 resume 或 outcome-unknown reconcile 到达终态时，仍在 workspace 锁内为每个服务任务生成 `patch.diff`/`patch.json` 并合并 `evidence.json`；这不只覆盖 GitHub issue，因为 coder 是通用 workspace agent，本地文件/分析/空工作区任务同样需要可审查结果。证据从共享 durable thread log 重建 committed tool-use/tool-result（包括 `/task/`、`/async/` 子线程），并用 artifact 中持久化的 thread cursor 精确限定“上次成功写入证据之后”的新消息；因此审批前后的证据不会互相伪装成新结果，进程重启或 reconcile 也不会丢失已提交但尚未写 artifact 的消息。operator 另建的 REST thread 不会混入 issue 证据。operator 取消运行时，artifact 提取使用有上限的取消独立上下文。artifact 写入失败不会把已经完成的模型运行改写为队列失败，而是追加到任务目录的 `artifact-errors.jsonl`；`coder task evidence` 在 evidence 缺失时会指出该诊断文件。使用 PostgreSQL/MySQL service store 时，worker 还会在每次终态 artifact 写入后以及有界扫描发现本地 mtime/size 变化时，把固定 `patch.diff`、`patch.json`、`evidence.json` 和 `artifact-errors.jsonl` 作为一个原子快照复制到 coder 自有的 SQL transport 表。文件缺失、非普通文件或超过 64 MiB 会成为 tombstone，避免旧副本伪装成当前证据；单个文件普通读失败不会删除其他 artifact 的最后完整副本。扫描恢复路径必须等到 durable assignment 已存在且非空 placement 等于本执行域；尚未建立 assignment 的首次扫描、migration 目标在 reassignment 前的扫描都不会复制或 tombstone 其他执行域的 artifact；reassignment 后，如果目标 checkout 缺少旧 artifact，transport 还会记录 publisher execution-domain provenance，只有原发布域缺失文件时才生成 tombstone。每次运行结束后的发布 hook 不受该扫描门禁限制，因为它本身就来自已被 placement-pinned queue row 接纳的执行。副本按固定 chunk 存储，控制面读取时重新验证 chunk 序列、总字节数和 SHA-256；digest 只保证 transport 一致性和发现 corruption，不是对恶意数据库写入者的认证。SQLite 后端不复制这些字节，因为本地控制台本来就能读取任务目录。该 transport 不是通用文件服务；scan replication 不复制 checkout、restore-artifacts 或任意任务文件。只有显式 checkout migration 会把这些固定产品字节打包进一个有界、digest-verified migration package。

scan/intake 两个写端点和控制台读端点都与 `/v1` 使用同一个 operator bearer token，但在产品 mux 层独立验证。这样即使未来调整 x/serve 适配器路由，也不会意外出现未认证的任务创建入口。`coder worker` 不监听 HTTP，也不读取或创建 operator token；它只持有进程内随机凭证来满足嵌入式 x/serve kernel 的构造边界。`--token-file` 仅用于重复 service scan 的凭证位置校验，防止包含控制面 token 的 in-place workspace 被 worker 自动注册；worker 不读取 token 内容，但要求该路径已经存在，避免把未来才会创建的凭证位置误判为安全。v0 不做自动 issue polling、批量 intake 或多租户身份映射。

## Web 控制台 v0

`GET /coder/console/` 提供嵌入在 coder 二进制中的静态控制台。HTML/JS/CSS 不携带任何任务数据，因此可以在 loopback 上无认证返回；所有数据请求仍由浏览器显式携带 operator bearer token 访问 `/coder/v1` 或 `/v1`。页面把 token 保存在当前标签页的 session storage，不写入 localStorage；静态资源带严格 CSP、`nosniff` 和 `no-store`。这不是多租户浏览器认证设计，只是单 operator loopback v0。

新增产品 API：

- `GET /coder/v1/tasks`：列出 durable task record、注册状态和扫描警告；不为列表强行验证每个 live Git checkout，避免一个坏 worktree 隐藏其他任务。共享 worker directory 中可安全 assignment 的远程 workspace 也会以 `remote` 投影合并列出，包含 placement、advertising workers、heartbeat staleness 和 remote registration 状态；同一 ID 的本地记录优先，冲突/缺 placement/metadata 异常以 warning 显示。
- `GET /coder/v1/workers`：列出 worker heartbeat、placement、agent capability/metadata、heartbeat age/stale 显示、本地 heartbeat 发布错误和远程 assignment sync 错误。响应明确说明远程控制边界；staleness 只是控制台显示启发式，执行安全仍来自 SQL queue lease、placement equality 和 workspace lock。
- `GET /coder/v1/tasks/{id}`：返回单个任务元数据、patch/evidence/artifact-error 摘要和当前 checkout migration 协调行。远程任务返回同一 thread/display 元数据，并从已验证的 SQL artifact 副本生成摘要；响应仍明确标注 `remote_limitation`：直接操作 checkout 文件和 checkpoint restore 不在控制面可用。
- `GET /coder/v1/tasks/{id}/artifacts/{patch.diff,patch.json,evidence.json}`：只暴露三个明确 review artifact，不是通用文件 API。本地任务读取任务目录；远程任务读取共享 SQL 中经过 chunk 序列、大小和 SHA-256 验证的副本，缺失返回 not found，损坏返回 conflict，绝不会把未验证字节当作 evidence。控制台把 `patch.diff` 渲染为按文件分组的彩色 unified diff，把 `evidence.json` 渲染为计数、exact successful command、pending/failed command 和 claims 的结构化审查视图；渲染只使用 `textContent`/DOM 文本节点，patch metadata 和解析失败内容仍显示 inert raw fallback，evidence 的原始 JSON 也保留在折叠区，浏览器视图不替代完整 artifact。
- `GET /coder/v1/tasks/{id}/restore-artifacts/{index}/{before|after}/{name}`：只暴露 restore audit 明确索引的历史 artifact。服务端重新读取审计、校验固定 artifact key 和条目 metadata，并在发送前重新计算 byte count/SHA-256；digest 不匹配会拒绝渲染，避免本地损坏被误认为 rollback 时保存的证据。
- `POST /coder/v1/tasks/{id}/revise`：在线程处于 input boundary 时，把显式 operator revision prompt 包装后放入 durable queue；非 ready、未注册或空 prompt 会被明确拒绝。远程任务不要求本地 checkout 存在，但要求 heartbeat metadata 带 canonical service thread、远程 agent 已作为 placement-bound remote registration 导入，并同样通过 input-boundary 检查；queue row 在 admission 时固定远程 placement，因此只能由对应 execution-domain 的 worker 执行。
- `GET /coder/v1/tasks/{id}/publication`：返回本地 workspace 中记录的 publication metadata，不访问 GitHub。`POST /coder/v1/tasks/{id}/publish` 是控制台 Delivery 面板的显式人工外向写边界，必须携带 `confirm` 和浏览器所审查 `patch.diff` 字节的 SHA-256，有效 evidence 存在时也必须携带并校验 evidence digest；服务端复用 CLI publish 的 exact patch materialization、workspace lock、conditional push/lease 和 crash recovery，重复请求不会重复建分支/PR。`GET /coder/v1/tasks/{id}/publication/status` 只读拉取 PR head/check/review/comment 投影，评论文本只展示给 operator，不自动喂给模型。完整边界见 `docs/m4-github-console-publish-v0.md`。
- `POST /coder/v1/tasks/{id}/assignment/revoke`：写入 durable revoked tombstone，关闭该 task identity 的新输入 admission 和后续 heartbeat rediscovery；不删除远程文件/artifact，也不取消或改写已经入队的工作。存在未完成（包括 failed）checkout migration 时产品端拒绝 retirement/reinstatement，因为 migration row 可能仍保存恢复所需的 target safety provenance。
- `POST /coder/v1/tasks/{id}/assignment/migrate`：请求体 `{"placement":"coder-exec-...","source":"coder-exec-..."}`；`source` 只在首次 migration 且多域扫描造成 ownership 歧义时需要。目标 execution-domain 必须已在原始 worker heartbeat 中扫描同一 task identity。端点返回 `202` 和 durable migration row，而不是立即改路由：framework assignment 先进入 `migrating` hold 冻结新输入，已接纳工作继续 drain；source worker 在 drain 和后台进程预检完成后导出 migration package，target worker 验证并导入后才完成 assignment routing。
- `POST /coder/v1/tasks/{id}/migration/retry`：只允许 terminally failed migration，或在 unlock 尚未提交前显式放弃该恢复分支。export 阶段失败会清空未提交的 package 元数据并重新从 source export 开始；package 已发布后失败则说明 export 已提交，retry 会从同一个 immutable package 的 target import 继续，并保留首次记录的 target safety checkpoint provenance，不会在半应用后盲目改包或把“部分迁移后的 target”误当作原始 target。
- `POST /coder/v1/tasks/{id}/migration/unlock`：只允许已经记录 target safety checkpoint 的 failed import，或上次 unlock 失败后显式重试。端点只写 durable recovery branch；target worker 认领后将 checkpoint refs、后台进程/线程预检、immutable pre-import `workspace.json` 备份和 artifact 历史快照串成同一次 rollback，把 target checkout 和 mutable workspace metadata 一起恢复到首次 pre-import safety checkpoint，然后进入普通 cancellation handshake，由控制面把 framework routing hold 放回 source 并清理 migration package。unlock 本身也可 stale-requeue；`unlock_failed` 可重试 unlock，也可用 retry 明确回到 deterministic import。
- `POST /coder/v1/tasks/{id}/migration/cancel`：只有在没有 worker 拥有 export/import package step 时取消；`exporting`/`importing` 会明确冲突，因为控制面不能在还在发布的大 artifact 下面清理字节，也不能假装 destructive import 可原子撤销。operator 可在确定性 claim 完成、失败或被 stale requeue 后重试取消。控制面先把 framework routing hold 放回 source，再把 migration row 标记 cancelled；export 阶段失败且尚未发布 package 的 migration 也可取消；package 已发布但 target safety checkpoint 尚未记录的失败同样可取消，因为 destructive undo 在该记录前不可能开始。target safety checkpoint 一旦写入就不再允许直接 cancel，operator 应 retry deterministic import，或显式 unlock 让 target worker 恢复该 checkpoint 后再走同一 cancellation handshake。
- `GET /coder/v1/placements/decommissioned`：列出永久 placement tombstone。
- `POST /coder/v1/placements/decommission`：请求体 `{"placement":"coder-exec-..."}`。只有所有 active/migrating assignment 已迁离且没有未完成 migration 涉及该 placement 才能成功；tombstone 永久生效，使用该 placement 的独立 worker 在下个扫描周期退出，embedded serve worker 由 tombstone watcher 触发 shutdown；两者重启时都直接拒绝加入 fleet。
- `POST /coder/v1/tasks/{id}/assignment/reinstate`：请求体同 migration。只有在 revoked tombstone 上显式恢复路由，目标同样必须有同一 task 的 heartbeat 扫描证据；heartbeat rediscovery 本身永远不会复活 tombstone。
- `POST /coder/v1/tasks/{id}/restore`：把非 in-place 任务 worktree 回滚到 operator 显式提交的有效 checkpoint。初始任务 checkpoint 和后续 restore 前生成的 safety checkpoint 都是合法目标；目标必须存在于此 worktree 的 per-worktree checkpoint namespace，不存在或格式错误会在创建任何新 backup 前拒绝；服务端先通过 agent 级 operational run projection 拒绝 queued/running/未知状态工作，再获取同一 workspace 执行锁并复查；rollback 前还会用 threads3 的只读进程租约投影拒绝仍可能写入 checkout 的 managed background bash 进程；真正覆盖文件前必须成功创建当前 worktree 的 safety checkpoint，创建失败则 restore fail-closed。完成后任务目录追加 `restore-history.jsonl`，记录目标 checkpoint、pre-restore safety checkpoint、状态和 artifact 警告；CLI 可用 `coder task restore <task-id> [checkpoint]` 显式恢复有效 safety checkpoint；审计用于发现，不是恢复权限门槛；控制台详情页展示同一审计历史，并允许把每条记录中的精确 safety checkpoint 作为显式目标反向恢复。对 M5 之前留下的 legacy 任务记录，restore 会同时检查原 JSONL 线程日志和服务共享 SQL 日志，避免只看见空 JSONL 而漏掉服务侧暂停审批或 outcome-unknown effect。rollback 接受后使用取消独立上下文，并由 service shutdown 门禁等待已接受的 rollback 完成，避免浏览器断线、HTTP graceful shutdown 超时或进程退出把文件恢复截成半截；不施加任意秒级超时，因为大 worktree 可能合法超过它；`patch.diff` 会在同一把锁内刷新为 rollback 后的当前 diff，`evidence.json` 仍保留撤销前真实执行的历史证据。

restore 还保留任务目录内的 artifact 历史：safety checkpoint 创建后、Undo 覆盖任何文件前，服务端/CLI 会先刷新当前 patch artifact，再把精确的 `patch.diff`、`patch.json` 和可选 `evidence.json` 复制到 `restore-artifacts/<safety-checkpoint>/before/`；成功 rollback 后刷新当前 patch，并复制到同一命名空间的 `after/`。如果 rollback 前 patch 提取失败，旧的 mutable patch 文件不会被误标成“before”快照，因为它可能描述更早状态；`evidence.json` 仍是历史执行审计，可以独立保留。审计条目的 `artifacts` 映射记录每个快照的 byte count 和 SHA-256；rollback 前已存在/已成功提取的 artifact 若复制失败，会在 Undo 开始前 fail-closed；此时 safety checkpoint 已存在但 worktree 尚未被覆盖，operator 修复任务目录后可以重试。rollback 后的历史副本或当前 patch 刷新失败只能写入 artifact warning，因为 worktree rollback 已完成；Git safety checkpoint 仍是 byte 级恢复机制。顶层 artifact 后续仍可被新执行替换，`restore-artifacts` 中的副本不会被覆盖。

控制台现在可以逐项回答工具审批。按钮仍然只是调用认证后的框架接口 `POST /v1/threads/{id}/resume`，并始终使用 `background: true`：HTTP 请求只等待 durable queue admission 并返回 run id，真正写审批答案和继续 workflow 都由 service worker 执行。因此刷新或关闭浏览器不会把长任务执行绑定到请求生命周期；同一答案在 SQL queue 重试时由 threads3 的 durable resume 精确去重。控制台一次只构造一个叶子审批的答案；delegated task envelope 会展开嵌套审批，但不会用一次点击批量批准所有子调用。当审批请求显式允许 `edit`/`respond` 时，控制台也提供对应决策：`edit` 要求 operator 输入完整替换 args JSON，浏览器只做 JSON 语法校验并按原文拼接进 durable resume，避免大整数或数字写法经 JavaScript 对象往返后变化；`respond` 要求非空 operator 文本，明确不执行工具并把该文本作为成功 tool result 返回给模型；它只是 operator 声明，不会生成 shell/test 执行证据，测试通过声明仍由 evidence 机制独立校验。两者都需要逐次确认，不会批量回答其他审批。outcome-unknown 副作用有独立的 applied/rerun 控制：控制台展示框架投影中的 effect payload（包括该 effect 启动时的原始工具输入/命令）和精确 `effect_id`，operator 必须自行检查 workspace/外部系统后选择 “Effect happened” 或 “Effect did not happen”，可填写 audit note 和可选 result JSON。控制台从不根据文件是否存在、命令文本或模型输出猜测 verdict；`applied` 表示该次副作用已发生且不会重跑，`not-applied` 会重跑该次副作用。请求始终使用 `background: true`，并携带精确 `effect_id` 与按 `(thread,key,effect_id)` 确定的 `write_id`：浏览器刷新或 admission 响应丢失后的手动重试会重放同一个逻辑 verdict，而 rerun 产生的新 attempt 不会被旧 verdict 误答。result JSON 在浏览器中只做形状校验，不会经 JavaScript 对象往返序列化，因此大整数数字写法仍原样进入 threads3 的精确 JSON 队列。turn-limit checkpoint 不是工具审批，控制台显示为独立的 continue/stop 决策并发送 durable boolean answer；`continue` 只购买一个新的有界 turn block，`stop` 只放弃当前 input，不改变后续输入或工具审批策略。控制台还提供显式 revision 表单，但它调用产品端点 `POST /coder/v1/tasks/{id}/revise`，而不是直接调用通用 run API：服务端先确认线程处于 input boundary，再把 operator 文本包装成 coder 的 revision prompt，确保粘贴的 GitHub review/issue 内容仍是不可信数据。线程状态来自 `GET /v1/threads/{id}` 的框架投影，因此显示的是 durable thread 的 ready/running/paused/outcome_unknown 状态，而不是独立的任务状态机。

控制台详情页的 Worker assignment 区域展示 durable assignment state、revision、placement、更新时间和 migration row 的 state/source/target/checkpoint/error，即使本地 `workspace.json` 已删除、heartbeat 暂时消失、只剩 tombstone 也会保留稀疏 lifecycle 行。操作员可以粘贴 target/source execution-domain placement 后启动显式 checkout migration、对失败但未进入 import 的 migration 重试/取消、或用 Retire 写 assignment tombstone；按钮只调用上述认证产品 API，不直接写 SQL。Workers 表还显示 decommissioned placement，并允许在没有剩余 routing authority 后永久退役旧 execution domain。已复制的固定 review artifact 只是历史审查材料；migration package 才是 checkout/restore-artifact 的显式迁移通道。

控制台详情页的 Restore checkpoint 按钮调用上述产品 restore 端点，而不是直接操作 Git 或 SQLite。按钮只在本地非 in-place 且存在记录 checkpoint 的任务上可用；远程任务会显示限制并禁用 restore 按钮，因为 checkout 和 checkpoint 状态仍在远程 worker 文件系统；固定 review artifact 按钮可直接读取 SQL 副本。按钮需要浏览器确认；服务端返回 conflict 时，操作员应先等待或取消对应 queued/running run；若冲突来自 managed background process，应先等待该进程退出或通过后续 agent turn 显式停止它。控制台把主按钮或审计行中的精确 checkpoint 作为显式目标提交；这不是权限门槛，因为同一 operator 已通过 CLI 拥有相同恢复能力，但它防止一键默认动作代替人工选择。service 成功后响应也携带新的 pre-restore safety checkpoint；控制台审计视图展示目标、safety checkpoint、状态、警告和每条记录的 before/after artifact 按钮（按钮标题含审计 digest），历史 patch/evidence 复用同一结构化渲染但来自 immutable snapshot；控制台还为每条有 safety checkpoint 的记录提供 “Recover pre-restore state” 按钮，反向恢复同样走服务端预检、强制备份和审计追加。该操作不是 admission lock：rollback 第二次检查后新 admitted 的运行会被 workspace 锁排在 rollback 完成之后执行，真正防止交叉写文件的是同一执行锁。若操作员已经打开 `patch.diff`/`patch.json`，成功后控制台会重新加载该 artifact；若服务端报告 artifact 刷新失败，控制台会清空可能过期的字节而不是继续展示 rollback 前 diff。

控制台详情页还提供实时 transcript：它先通过认证后的 `GET /v1/threads/{id}/entries` 读取有界 recent tail（首屏最多 400 条），随后优先连接 `GET /v1/threads/{id}/entries/stream`。该 SSE 是服务端对 authoritative durable log 的 follower，可以观察独立 worker 正在执行的 durable background run；coder 使用的 SQLite SQL store 支持 ranged entries，长连接只按批读取当前范围，不为每个控制台订阅复制完整线程。浏览器 `EventSource` 不能携带 Authorization header，因此控制台使用自定义 fetch stream 解析 SSE，并用 immutable entry `Seq` 作为断线恢复 cursor。控制台仍按不可变 entry 的 parent 链重建 active branch，并渲染 user/assistant/injected 消息、tool use 和 tool result；它有意不直接读 SQLite，也不把 execution entries 解释成另一个状态机。若旧部署没有该端点、连接失败或首次 tail 尚未建立，有界 entries polling 作为兼容/故障回退；较慢的详情刷新仍用于 reconcile run/artifact 等非 entry 投影。fork/branch 通过 parent 链重新投影；大文本和 tool input/output 只在视觉上截断；浏览器 JSON 投影不是字节级 forensic export，完整精确内容仍以 durable entries API/CLI 为准。transcript 可包含敏感命令和输出，只保存在当前浏览器内存和当前任务选择中，切换任务或清除 token 会丢弃缓存并关闭流。

运行中的任务另有只读的 `GET /coder/v1/tasks/{id}/reply-stream?thread_id=…`。控制台只在选中且有排队或执行中任务时用 operator token 订阅。模型回调仅转发正文增量，不转发思考内容、工具参数或重放事件。执行器在共享 SQL 表 `coder_service_live_replies` 中为每次模型调用暂存最多 256 KiB 的正文前缀，便于独立部署的控制面读取。首帧与重连返回当前前缀，后续 SSE `reply` 帧发送新增文字。断开这个连接不会停止任务，也不会再次请求模型。

临时前缀可能包含敏感信息，应按会话数据保护共享数据库。正常结束、取消或出错时执行器会尝试删除记录。执行器意外退出后，记录在最后一次更新的 12 秒后不再可见，过期行会在后续发布时清理。预览不会写入对话历史，也不参与引用、分支或验收。正式消息仍通过 entries 流或分页刷新获取，旧版执行器或没有增量的模型也能显示最终结果。

本地任务的 `POST /coder/v1/tasks/{id}/question?stream=1` 支持独立提问。流式响应采用 NDJSON，`delta` 为临时文字，只有 `answer` 表示完整结果。收到 `error` 或提前断流时保留问题，不自动重试。没有增量或未请求流式输出时仍可返回单个 JSON 对象。

任务详情页还用 `GET /v1/threads/{id}/runs` 展示有界 operational run 摘要，并对 `queued`/`running` run 提供显式确认的 Cancel 按钮。按钮只调用框架原生 `DELETE /v1/threads/{id}/runs/{run}`：服务端先验证 run 属于该 thread，再同时处理本地执行取消和 SQL queue 的 durable cancel 记录；控制台不读取数据库、不猜测 run ID，也不把取消伪装成撤销。这个列表在 service 重启后仍能发现早前 admission 留下的 SQL queued/running 工作，包括 thread log 尚未创建的 queue-first intake。取消是协作式的：已经开始的 durable side effect 不会被杀掉或回滚，而是在执行边界停止；terminal run 不提供取消按钮。

## 线程和主体模型

v0 是单 operator 模型，固定主体为 `local/operator`。新 CLI 任务的 thread ID 形如：

```text
local/operator/<task-id>
```

这使 CLI 创建的 thread 与 REST 认证命名空间一致。新任务还把 durable agent identity 写成任务 ID；否则 CLI 线程会记录泛化的 `coder` agent，service 无法安全判断它属于哪个 workspace。service 的 token 具有本地 operator 的 admin scope；多租户隔离不是 v0 能力。

共享 SQL service store 的交互式 `/fork` 也留在同一命名空间：用户提供的裸 fork 名会映射为 `local/operator/<task-id>/fork/<name>`，无参数 `/fork` 会在同一位置生成随机 fork ID；显式提供已经合法的服务命名空间 ID 则保持原样。legacy JSONL 会话不改变 x/code 的精确 fork 语义。fork 会复制已提交对话 entry，因此 issue evidence 的 cursor 合并按 immutable entry ID 排除已在父线程审查过的副本；只有 fork 点之后的新执行才能把测试输出计为新证据，避免旧 pass 掩盖 fork 后同命令失败。

REST 创建 thread 时，`x/serve` 生成 `local/operator/thread-*`，然后由 coder 的 `ThreadMetadata` 钩子写入 agent 对应 workspace 的绝对 `workdir`。空 thread ID 会在钩子中 fail-closed，因为 workspace 绑定必须稳定可审计。

## Workspace 执行互斥

`x/serve` 不知道 coder 的 workspace 锁语义；这层产品策略在 `internal/t3` 的 locked agent wrapper 中实现。锁只覆盖一次实际执行：

- queued `Invoke` 和 streaming invocation：锁覆盖整个 iterator/调用生命周期；
- `Resume` / `Reconcile`：锁覆盖该操作；`Steer` 不加 workspace 锁，因为它只写会话 inbox/input，真正消费 steering 的 active invocation 已持有锁；
- run 因审批暂停并返回后锁释放，因此 operator 可以恢复审批。

这与 CLI 使用同一个 crash-released workspace lock。多进程 worker 池可以安全共享同一宿主机的 queue；同一 checkout 的执行仍被该锁序列化。SQL placement filter 负责让 worker 不领取其他执行域的 workspace work；远程 registration 只把 admission 显式绑定到该 placement，不是分布式锁、远程 workspace 分发机制或 checkout transport。跨机 revision/approval/cancel 之所以可用，是因为 control-plane API 只写共享 durable queue/log，而文件 mutation 仍发生在远程 worker 的本地锁内。

## 恢复和崩溃语义

- `coder task cleanup` 对 shared-SQL workspace 会先校验任务记录的 backend/logical endpoint 仍等于当前受保护 service-store 配置，再写 durable assignment tombstone，最后才删除本地 worktree/`workspace.json`；endpoint rotation 后无法凭当前配置证明写的是原数据库，因此 cleanup 会 fail-closed 并保留 metadata。tombstone 写入失败时不会开始破坏性删除，因此 retirement 不可能在 cleanup 之后丢失。若 tombstone 已提交但后续文件删除失败，路由仍保持关闭，operator 修复文件状态后重试 cleanup；重新启用同一远程 task identity 必须显式 reinstate。cleanup 不删除远程 checkout/artifact，也不取消已经入队或正在执行的工作。revoked tombstone 还会关闭 coder 产品的本地 revision/intake admission；已注册 factory 只保留给已入队 drain，不是绕过 tombstone 的新输入通道。
- checkout migration 的协调行、framework assignment hold、package artifact 和每一步 compare-and-swap 都在共享 SQL 中。coder service 在任何 worker 模式下都拒绝 x/serve 的 request-context 兼容执行形状（streaming run、非 background resume/reconcile），因为这些调用不进入 durable queue，迁移 drain 无法观察或围栏；客户端必须使用 durable background admission。 coder 还启用 threads3 的 assignment-aware local admission：带 placement 的本地 workspace 在首次 durable admission 时原子建立 assignment，之后 migration hold/revoked tombstone 对本地 factory 与远程注册同样生效，不能因控制面可构造 workspace 而绕过。migration start 要求 source/target 都有同一 task identity/path 的 heartbeat 扫描证据；heartbeat 构造时还会重新确认已注册 checkout workdir 仍存在且是目录，避免 cleanup 后到下一次 scan 前的缓存继续伪装成可构造证据；该存在性检查不替代 import 的 cleanliness/content 验证；source export 先重新确认 drain/后台进程静止，再创建 source checkpoint；package 是 gzip+tar，包含 manifest、当前 checkpoint、仍存在的历史 restore checkpoint refs 与本地仍可用的 turn-snapshot checkpoint refs 的 Git bundle、workspace record、固定 patch/evidence/artifact-error/restore-history 和封闭 restore-artifacts vocabulary，压缩后受 64 MiB artifact transport 限制、解压后受 256 MiB 固定上限约束，并拒绝 symlink、非普通文件、重复/未知/越界路径。v0 不重写 immutable thread `workdir` metadata：已有 durable thread 的 target scan checkout path 必须与创建该 thread 时绑定的绝对路径完全一致；跨机部署若要做 active checkout migration，需要让 worker 使用一致的 checkout 路径约定。完全没有执行历史的 first-use routing 还没有该绑定，可以由 target 创建。path 重写/搬迁属于后续框架设计，不在本里程碑伪装支持。target import 先验证 artifact digest、publisher 是否等于 source placement、manifest/task/checkpoint、target workspace identity/immutable policy 和 base Git object，再提取精确 checkpoint refs；workspace path/repository/Git topology 保持 target-local，而 checkpoint、active thread、approval mode 和 publication metadata（含仍存在本地的 pending update commit 对象）是 package 传输的 operator-mutable session state；已被 Git prune 的 publication commit 不再阻塞 checkout migration，因为该对象对 publish retry 已经不可用，manifest 会精确记录哪些 publication object 实际被传输并在 import 校验；这些 turn-snapshot refs 让迁移后的 branch-from-reply 不只剩共享 SQL 元数据；已缺失的 snapshot refs 保持 source 上本来不可分支的状态，过滤已缺失 refs 后仍超出固定 checkpoint/artifact transport bound 则明确失败（见 `m6-migration-turn-snapshots-v0.md`）。随后先在 target 任务目录用 no-replace hard link 发布按 migration checkpoint 命名的 pre-import `workspace.json` 备份，再创建首次 target safety checkpoint 并写入 durable row；只有记录成功后才执行 destructive undo。retry 不会用“已经部分迁移的 target”覆盖这个首次 checkpoint，因此它始终是放弃 migration 时可回的原始 target 基线。当前 patch/evidence 等 mutable artifact 按 package 快照替换；restore-history 和 restore-artifacts 是 append-only operator evidence，因此 target 已有审计会保留并与 source 历史合并；相同 checkpoint key 的 restore artifact 只有字节完全一致时才允许幂等跳过，冲突在任何 destructive undo 前 fail-closed，绝不覆盖 target 证据。migration 在 destructive undo 前会先追加 `migration-started` safety checkpoint 记录，成功/失败再追加对应结果；显式 unlock 成功会追加 `migration-unlocked`，并在 undo 前按普通 restore 合同为“失败 import 后的 partial target”再捕获一个 recovery checkpoint 和 artifact 历史快照，因此放弃 migration 本身也不销毁审查证据。worker 在 undo/extract 中途崩溃会留下 `importing` row，stale claim requeue 后用同一 immutable package 确定性重试；失败不会自动热循环，必须显式 retry/cancel。在 SQL worker directory 的大小/数量上界内，普通 heartbeat 会优先保留本执行域 durable active/migrating assignment 以及仍未完成的 migration target 行；heartbeat snapshot 构造和 SQL upsert 在同一进程内串行，避免已在飞行中的旧 snapshot 晚于同步 cutover publication 落库并用陈旧 metadata 覆盖它；完成 import 前，target worker 还会把 package 中权威的 mutable review artifact 快照重新发布到 SQL artifact transport（缺失文件可 tombstone source 旧副本），避免 routing 完成后远程控制台看到陈旧 patch/evidence；完成 import 后，控制面先完成 framework assignment routing，再删除大型 SQL migration package（checkpoint 已进入 target Git，review bytes 已进入 target 任务目录），最后把 product migration row 标记 completed；source 进程会保留旧 checkout factory 只用于已入队 drain，但它的 admission registration 会按 durable assignment retarget 到 target placement，因此 source 控制台之后仍能提交 revision/审批，而这些新输入只按 target placement 路由，不会在旧 checkout 执行；revision 和控制台线程投影也会读取 durable assignment 指向的 target heartbeat 中的 fork-aware active thread，而不是 retained source `workspace.json` 中冻结的旧 thread；如果同一 authoritative target placement 的多个 worker 对 active thread 给出不一致证据，revision/投影会 fail-closed 而不是按 heartbeat 写入时间猜测，因为 heartbeat 时间不是 workspace scan 时间；source heartbeat 仍以 `migration_retained` 标记发布物理 scan 证据，唯一用途是证明显式反向 migration 的 target checkout 仍存在；routing-only assignment migration 和 reinstatement 不复制 checkout，因此不能接受 retained 证据，普通远程发现也不会把它当作可分配 capability；崩溃重启可以重复后半段 compare-and-swap/幂等删除，不会重复 destructive import。pre-import cancel 也会删除 deterministic package，避免失败/取消迁移在 SQL 中遗留大对象。CLI resume/revise/restore/publish 在持有同一 workspace lock 时检查 assignment/migration row，拒绝 foreign、migrating 或未完成 migration 的本地执行，因此绕过 service API 的直接 CLI 输入不会在 checkpoint 导出后改写 source。唯一刻意例外是 failed/unlock 恢复分支中，operator 可在 target execution domain 用 CLI restore 精确指定 durable row 中的 target safety checkpoint，以此执行文档化的人工反向恢复；普通输入仍被冻结。自动 unlock 不依赖控制面能访问 target 文件系统：target worker 认领 durable row 后在同一 workspace lock 内恢复 checkpoint 和 pre-import workspace metadata，成功后才进入普通 cancellation handshake；如果 metadata 备份缺失、线程/进程预检失败或 undo 失败，row 进入 `unlock_failed`，operator 修复后可重试 unlock，也可显式 retry 回到 deterministic import。placement decommission 还要求已知 assignment、canonical service thread 或仍保留 drain factory 的 task 先把 queued/running/outcome_unknown work drain；否则带原 placement 的队列行会因 worker 永久停用这个 token 而永远无法执行。tombstone 不是 worker liveness 证明；它只永久撤销一个 opaque scheduling identity，实际执行安全仍来自 SQL queue lease、assignment placement equality 和 workspace lock。
- thread log 的 SQL writer lease 跨进程唯一；另一个进程不能在 lease 有效期内写同一线程。
- queue lease 过期后任务可被其他 worker 重新租用；重复执行依赖 `agent.Input.Key` 和 durable replay/效果对账，不靠 worker 内存状态。
- GitHub issue watch、issue dedupe 和 remote intake provisioning row 都在共享 SQL 中。watch row 是无 secret 的 operator intent；issue dedupe row 保存 immutable issue object ID、admission 时的 owner/repo/number、watch/task 和小型显示 metadata，不复制可变 prompt 作为第二权威。轮询是 at-least-once：控制面重启或网络失败后可能重复完整扫描，但 issue key insertion 与 pending provisioning insertion 同事务提交；崩溃不会出现“只有 dedupe、没有 provision”或反向的半提交状态。已 admitted issue 的 prompt 是抓取时刻快照，暂停 watch 不取消已存在 provisioning row，operator 仍用 provisioning pending cancel 或 failed retry 管理单行生命周期。worker claim 会周期性刷新；所有生命周期时间戳使用共享数据库时钟，30 秒未刷新的 `provisioning` 行回到 `pending`，因此 worker 崩溃不会永久卡住 intake。worker 本地 clone/materialization 还有固定 15 分钟 deadline：不可达 SSH、凭据提示或网络 stall 不能靠续期无限占用 claim，到期会作为可显式 retry 的 provisioning failure 暴露。`claim_count` 是 durable ever-claimed 证据；只有从未被 claim 的 `pending` 行可取消，stale requeue 后即使状态又回到 `pending` 也不能伪装成“尚未开始”而取消。首个 prompt 使用 `coder-provision/<task-id>` 作为稳定 `agent.Input.Key`：queue publication 和 provisioning completion 不能进入一个框架事务，崩溃或 stale claim 仍可能产生 at-least-once 的重复 queue row，但 durable replay 不应把同一逻辑 prompt 执行成第二轮用户输入。clone 缓存在目标 worker state 的 `provision-sources/<task>/repository`；只有同时是有效 Git worktree 且能解析 `HEAD^{commit}` 的 clone 才被视为完整并可幂等复用，empty upstream 的 unborn clone 会作为 provision-owned cache reset 后重试。新 clone 还会先创建/刷新 `provision-mirrors/<sha256(source)>/repository.git` 这一 worker 本地 exact-source mirror，再用 `git clone --reference <mirror> --dissociate` 复制任务所需对象；mirror 只缓存对象，refs 仍以原始 source 为准，`--dissociate` 保证已发布 checkout 不依赖 mirror 存活。mirror 使用与 GC 由同一 crash-released cache lock 序列化，`source.txt` 精确匹配失败会把 provision-owned cache reset 后重建；七天未使用的 mirror 会在 worker scan 中 best-effort 删除，active 或 locked mirror 不会被清理。workspace cleanup 在 Git worktree removal 成功后识别 `provision-sources/<task>/repository` ownership 并删除不再被引用的 per-task clone cache；若其他 workspace 记录或 Git worktree registration 仍共享该 repository，cleanup 会保留 cache，最后一个依赖者 cleanup 时再回收。cache preparation/cleanup 使用同一 crash-released cache lock 序列化，避免并发创建 worktree 与删除 metadata 竞态；path-source intake 或 operator repository 不会因 task ID 巧合被删除。provision 上下文取消也不会启动新的 fallback reset；worker 会等待本地 clone/reset unwinding 后才释放 provisioning lock，避免 stale attempt 删除 retry 内容。未发布 `workspace.json` 的半成品目录可由同一 provision reset，并会先移除精确匹配的 Git worktree registration；已经发布的 workspace 记录则是审计证据，provisioning 不会自动删除，恢复时也必须与不可变 launch spec 精确匹配。尤其是一旦 launch record 已原子发布，recovery 不得重新捕获“初始” checkpoint，否则首轮执行后的编辑会被错误变成 undo 基线。remote intake start/retry 与 placement decommission 共享同一短 SQL lifecycle critical section：start/retry 在临界区内重查 placement tombstone，decommission 在临界区内重查 active intake，避免两张产品表之间的 check-then-act 竞态把 intake 接收到已退役 execution domain。prompt/spec 仍有显式 byte bounds（prompt 256 KiB、总 spec 384 KiB），以覆盖真实长 issue prompt 而不把 SQL 行变成无界存储。branch-from-reply 也复用这一 provisioning 控制通道，但 `source_kind="branch"` 不携带 prompt/model/approval 等 intake launch 字段；它 pin source task、source thread、input boundary 和 checkpoint ID，由 owning worker 在 claim 后重新校验 active assignment、migration、snapshot 和本机 Git object 再创建独立 worktree/thread。branch 没有首个 run，因此空 `run_id` 只对该 kind 合法；failed row 的同 key POST 或 Workers 面板 Retry 是显式 retry，migration 后 retarget 也只能发生在这一人工边界。完整语义见 `m6-remote-branch-control-v0.md`。
- service 关闭会先停止 x/serve worker，再关闭已构造的 workspace agent，最后关闭数据库，避免正在 unwinding 的执行失去 process manager 或 store。
- 未完成模型流仍遵循 threads3 的 durable recovery 语义；`coder resume` 用空输入继续原 invocation，不注入替代 prompt。

## 后续切片建议

1. remote intake/托管自动化操作细化：当前支持显式 retry/cancel、exact-source mirror 复用、固定 retention GC、workspace cleanup 联动清理、显式 GitHub issue watch 轮询和 HMAC webhook 唤醒，但没有 webhook durable exactly-once inbox/replay window、凭据代理、进度字节流、operator 可调 mirror retention、按仓库粒度的 mirror 配额、把已 admitted issue 的更新自动刷新进既有任务或自动 GitHub 写回。
2. OIDC/多租户 principal、细粒度授权和审计身份归属；TLS/mTLS 单 operator 远程传输边界已由 `m6-remote-access-boundary-v0.md` 覆盖。

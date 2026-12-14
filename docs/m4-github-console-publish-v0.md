# M4 GitHub publish/status 控制台闭环 v0

## 目标

M4 已有 CLI 级 `task publish` 和只读 `task status`，但 chat-first Web/Desktop 控制台仍要求操作者离开 GUI 才能发布或检查 PR。这个切片把同一条人工审查发布边界接入控制台：操作者在 Artifacts 中审查 `patch.diff` 与 `evidence.json`，在 Delivery 中显式确认后发布或更新 PR，并可按需拉取只读 head/check/review/comment 状态。

## 产品边界

- 发布仍然是显式人工动作。模型不会被要求 commit、branch、push 或开 PR，也拿不到 GitHub token；控制台按钮只是代替 CLI 的 `--yes`，服务端仍要求 JSON `confirm: true`。
- 服务端发布复用 `publishTask` 的同一实现：重新提取并 materialize 当前 `patch.diff` 的精确字节到临时 commit，不直接提交任务 worktree；hygiene 排除、canonical github.com 仓库校验、push URL 校验、条件 push/lease 和 crash recovery 语义不变。
- GUI 的 review checkbox 是交互确认，不是新的安全权限。真正的边界仍是 operator bearer token、服务端显式 confirm 字段、workspace lock 和 publish 实现本身。浏览器在 Artifacts 中打开当前 `patch.diff`/`evidence.json` 时会对完整响应字节计算 SHA-256；小 artifact 完整挂载后立即绑定，超过控制台单块预览阈值的 artifact 必须用分块控件显式展开到全部字节后才绑定。publish 请求必须携带 patch digest；有效 `evidence.json` 存在时，GUI 和服务端都要求 evidence digest。服务端先比较 evidence digest，再在 workspace lock 内重新提取 patch 并比较 patch digest；若任务在审查后继续改动，发布在任何 GitHub mutation 前拒绝，要求重新打开 artifact 并审查。CLI 的 `--yes` 行为保持兼容，不要求 digest。
- `GET /coder/v1/tasks/{id}/publication` 是便宜的本地 durable metadata 投影，console detail 刷新时使用；`GET /coder/v1/tasks/{id}/publication/status` 才访问 GitHub，并且只在操作者点击 Refresh status、或刚完成一次显式 comment writeback 的直接后续中调用，避免普通三秒轮询把外部 API 和 untrusted review 文本混入控制台刷新循环。
- PR review/comment body 只作为文本渲染给操作者。它们不会自动进入 model prompt、不会自动触发 revision，也不会写回 GitHub。操作者可以在有界 status snapshot 中勾选 check/review/inline comment/conversation comment，再点击 Draft revision；console 只把所选项目生成为 composer 中的人工可编辑 revision draft，不会自动发送。draft 用 JSON Lines 保留 exact body、作者、时间、URL 和 inline path/line，JSON quoting 防止反馈里的 Markdown fence/HTML 变成 prompt 结构或 DOM markup；长 feedback 默认折叠但保留完整文本，勾选会自动展开，若操作者再次折叠则第一次 Draft 只重新展开、不生成草稿，避免看不见的尾部内容直接进模型；操作者仍可删减、改写或放弃。只有显式 Send 后才进入现有 durable operator-message/revision 生命周期，并继续由服务端 revision prompt 标记为 untrusted external data。
- Delivery 还包含一个窄的人工 PR writeback：操作者在文本框中写下给 reviewer 的 conversation comment，勾选“已审查这段精确文本”后才能 POST。console 和服务端都不会从 model output 自动生成评论，也不会在后台重试。GitHub issue-comment API 没有 idempotency key，因此 outcome-unknown 网络错误必须显式显示；操作者应先打开/刷新 PR 状态，再决定是否重新提交。服务端只接受非空、合法 UTF-8、无除换行/回车/Tab 外控制字符且不超过 60000 bytes 的 exact body，并把写入限制在 durable publication metadata 指向的 canonical github.com PR 的 issue-comment endpoint。
- v0 仍只支持本地 isolated issue task。远程 workspace 的 checkout/lock 在远端执行域，console 会明确禁用 publish；这不是多租户远程发布面。

## API 形状

- `POST /coder/v1/tasks/{id}/publish`：body 为 `confirm`、必需的 `reviewed_patch_sha256`，以及可选 `reviewed_evidence_sha256`、`update`、`draft`、`branch`、`include_evidence`。`confirm` 或 patch digest 缺失/非 hex 时返回 400，且不得触及 Git；服务端存在有效 `evidence.json` 而请求省略其 digest，或任一已供给 digest 与当前 artifact 不一致时返回 409，且不得发生 GitHub mutation。缺失/损坏 evidence 仍按既有 evidence_error 边界处理，不变成机器 merge gate。成功响应复用 publish 输出中的 PR/branch/commit/digest/counts，但不返回 evidence artifact 的本地文件路径。
- `GET /coder/v1/tasks/{id}/publication`：返回 workspace 中记录的 issue、published URL/branch/commit、时间戳和 outcome-unknown pending commit 数，不访问 GitHub。
- `GET /coder/v1/tasks/{id}/publication/status`：复用 CLI status 的只读 GitHub 投影，返回 head 是否仍等于 `published_commit`、check/review 汇总和有界 comment 列表。
- `POST /coder/v1/tasks/{id}/publication/comment`：body 为 `confirm` 和 exact `body`；缺失确认、空文本、非法 UTF-8/控制字符或超过 60000 bytes 返回 400，未发布/仓库不一致/缺少 token 返回 409。成功时只返回 comment ID、HTML URL 和提示，不把评论体复制进任务记录或 thread log。

## 崩溃、并发和幂等

POST handler 不使用浏览器 request context 决定外部写入是否继续：浏览器刷新或断开不会让操作卡在一个依赖客户端生命周期的位置；操作有五分钟的实现级超时。并发 double-click 或重复 POST 由同一个 workspace lock 串行化。初次 publish 的第二个请求在锁后读到已记录 publication，返回 `already_exists` 而不是重复 push/建 PR。update 仍沿用已有 exact-head、`force-with-lease` 和 `publish_pending_commits` provenance 恢复规则。

## 证据呈现

GUI 默认不勾选 `include_evidence`。只有操作者明确选择，成功测试命令的 exact bash input 才进入 PR 正文；默认仍只有计数、虚假声明状态和 artifact digest。缺失或损坏的 evidence 不阻止人工发布，但会作为 `evidence_error` 显示在响应中；这继承 CLI 的数据最小化边界，不把 artifact 变成机器 merge gate。

## 非目标

- 不实现 webhook/event-driven intake、review comment 自动分流、机器人回复、inline review-thread reply 或 exactly-once comment outbox。手工 conversation comment 已支持，但 GitHub API 本身不提供幂等键；自动重试、定时机器人回复和 review-thread 语义仍是后续切片。
- 不自动 merge、不修改 branch protection、不把 check/review 汇总解释成 GitHub 的合并许可。
- 不支持 GitHub Enterprise、多 host、多租户授权或凭据代理；token 仍只来自服务进程环境中的 `GITHUB_TOKEN`/`GH_TOKEN`。
- 不把 Delivery 面板当作完整 code review UI；精确审查入口仍是 Artifacts 中的 patch/evidence 渲染。

## 验证

离线集成测试覆盖：未认证/未 confirm 不触达 GitHub，审查后 patch/evidence 被改动、或有效 evidence 存在但 digest 被省略时不发生 GitHub mutation，控制台 API 使用 service 启动时的 state root 而不是重新解析 `CODER_HOME`，初次 publish 建分支/PR、显式 update 推送同一 reviewed patch 的后续 commit，重复 publish 不重复外部写入，响应保留 evidence digest/counts且不泄露本地 artifact file 字段，publication metadata/status API 返回 head/check/review/comment 投影；comment writeback 覆盖未认证/未 confirm/空 body 不触达 GitHub、exact body POST 到 recorded PR 的 issue-comment endpoint、成功后 status 能读回同一文本。真实浏览器 E2E 覆盖 Delivery tab 在无 issue 任务上的 fail-closed 呈现、浏览器 SHA-256 计算、大 artifact 完整展开前不绑定 review digest、restore 后的自动 reload 不继承人工 review，以及 feedback 选择生成的 draft 保留未发送 operator 文本、只包含所选反馈、exact body 可按 JSON Lines 还原、长反馈再次折叠时先展开而不直接 drafting，且不会自动提交；评论写回覆盖未发布禁用、byte count、未确认禁用、exact body 只 POST 一次、成功后清空表单并直接刷新可见 status。

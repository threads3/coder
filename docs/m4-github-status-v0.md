# M4 GitHub 状态反馈 v0

## 目标

publish 之后，操作者需要知道远端 PR 是否仍对应本地审查过的 commit、CI 是否通过、reviewer 是否留下反馈。这个切片提供只读的 `coder task status <task-id>`：把 GitHub PR 状态、check runs、review 摘要和评论拉回本机 JSON 输出，帮助人决定下一步。

本切片明确不把评论自动喂给模型、不自动修改 workspace、不自动评论 issue/PR、不自动 merge。评论和 review 是 untrusted input；是否把它们作为下一轮任务输入必须由人显式决定。

## 安全边界

- 只支持 canonical `https://github.com/<owner>/<repo>/pull/<number>`。fork head、GitHub Enterprise、多 host 和 GraphQL 仍不属于本切片。
- GitHub token 只从 `GITHUB_TOKEN`/`GH_TOKEN` 读取；公开仓库可以不配置 token。token 不写入任务记录、artifact、日志或 shell 环境。
- REST 只读 endpoint：PR metadata、check runs、reviews、inline review comments、issue conversation comments。命令不写 GitHub。
- 评论正文只进入本机 stdout 的 JSON；JSON string escaping 会编码控制字符。coder 不把正文拼进 shell、prompt 或 GitHub 写请求。
- REST 不能可靠表达 GraphQL review-thread resolution 状态，因此 v0 不声称评论“未解决”；它只报告可见评论及其时间/作者/位置。

## 输出语义

- `head_matches_published_commit` 比较 PR 当前 head SHA 与 workspace 记录的 `published_commit`。为 false 时，远端分支已经不同于 publish 时审查的补丁，后续操作必须重新审查。
- check runs 原样保留 name/status/conclusion/html_url，并额外给出 passed/failed/pending/neutral 计数。计数只是本地汇总，不改变 GitHub 的 branch protection 语义。
- reviews 保留 author/state/body/html_url/submitted_at；review comments 保留 author/body/html_url/path/line/created_at/updated_at；issue comments 保留 author/body/html_url/created_at/updated_at。
- check runs 最多读取并保留 100 条，避免任意丢弃失败检查；reviews、inline review comments 和 issue comments 每类最多读取 100 条并按时间保留最新 20 条。`truncated` 表示读取或保留阶段可能有省略；它不是完整历史证明。需要完整讨论时，操作者应打开 PR 页面。

## 后续不属于本切片

- 自动选择 review comments 并变成新的模型输入；人工显式修订入口由 `docs/m4-task-revise-v0.md` 补充。
- 自动更新已发布分支/PR正文或同步新的 evidence digest；显式人工更新由 `docs/m4-publish-update-v0.md` 补充。
- issue/PR 自动评论、自动关闭、自动 merge。
- GraphQL unresolved thread 查询和批量最小化评论。

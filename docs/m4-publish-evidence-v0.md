# M4 publish 测试证据呈现 v0

## 目标

`evidence.json` 已经把 issue 任务的验证证据沉淀为本地 durable artifact，但 publish 创建的 PR 目前只说“请审查验证证据”，远端 reviewer 看不到任何可核对的信息。这个切片把证据以数据最小化方式接入发布流程：本地 publish 输出显示证据摘要；PR 正文默认只包含计数、虚假声明状态和 artifact digest；只有操作者显式加 `--include-evidence`，才把成功测试命令文本上传到 PR。

## 数据最小化边界

- 永远不自动上传完整 shell 输出。输出可能很大，也可能复制文件内容、环境信息或偶然敏感数据。
- 默认 PR 正文不包含命令文本，因为命令可能包含本地绝对路径、测试过滤词、内部服务名或操作者不想公开的信息。默认只包含：attempted/successful 数量、claims 数量、`false_claims`、生成时间和 evidence 文件字节 SHA-256。
- `--include-evidence` 是单独的人为选择，不由模型、issue 或评论触发。它只上传成功命令的 exact bash input（来自 `successful_command_details`）；不上传 shell 输出、assistant claims、pending 恢复关联状态或完整 artifact。exact input 必须保留换行和引号内空白，否则 reviewer 复制到的就不是同一 shell 程序。早期只有 display-normalized 命令的 artifact 不会被伪装成可执行 shell。 混合 artifact 中无法恢复的 display-only 成功命令会计入本地/PR 计数，但不会伪装成 exact shell，正文明确标注数量。
- 上传命令最多 50 条且总字节预算为 16000；超长或超预算命令整条省略，绝不截断成未执行过的命令。省略数量在正文中明确标注，digest 仍对应完整本地 artifact。 每条成功命令使用独立 shell fence，避免多行命令之间丢失调用边界；成功命令计数优先使用 exact input detail，避免 display normalization 把引号内不同空白折叠成同一条。
- artifact 缺失或损坏不阻止 publish，保持上一切片的显式人工决策边界；但 PR 正文会明确说明发布时没有可读证据，publish 的本地 JSON 输出带 `evidence_error`。这避免把无证据静默伪装成有证据。

## 本地审查体验

`publish` 的 JSON 输出增加可选 `evidence` 对象：`file`、digest、命令/声明计数和 `false_claims`。本地路径只出现在操作者机器上的输出，不进入 PR 正文。操作者仍可用 `coder task evidence <task-id>` 查看完整 artifact。

## 崩溃恢复和幂等

证据摘要在创建 PR 时写入正文。重复 publish 仍返回已记录的 `published_url`，不重复 push、创建或更新 PR；因此事后追加 `--include-evidence` 不会偷偷改写已发布正文。修订补丁并重新审查后，`coder task publish <task-id> --yes --update` 是单独的显式 rewrite：它更新 lease-protected branch 并把 PR 正文替换为本次命令生成的摘要；只有这次 update 也带 `--include-evidence` 才上传命令文本。具体安全语义见 `docs/m4-publish-update-v0.md`。

## 非目标

- 不把 evidence 变成 merge gate、status check 或机器可验证证明。
- 不自动评论 issue、不自动 merge；手动只读 `coder task status` 的 CI/review 拉取由 `docs/m4-github-status-v0.md` 补充。
- 不尝试自动识别并脱敏命令中的所有敏感信息；这正是默认不上传命令文本的原因。

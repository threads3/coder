# M4 issue 测试证据 artifact v0

## 目标

北极星要求“带测试证据、可审查的补丁”。issue intake 已经产生 `patch.diff`/`patch.json`，publish 已经能把审查后的补丁发布成 PR，但验证证据仍主要来自模型最后一段自述。这个切片把证据变成任务目录里的 durable artifact：每次 issue 任务运行或恢复结束时，coder 根据真实 committed shell 工具轨迹生成并合并 `evidence.json`。

## 证据边界

如果最终答复里的测试通过声明缺少对应的执行记录，Coder 会拦下这段答复。在这种情况下，`evidence.json` 仍会记录 `false_claims: 1`，方便审查者发现误报。证据文件不会为此存储被拦截的原文。模型在自动复验期间收回结论、修复问题并取得新证据后，再根据最终答复判断。

- 只把 shell 工具的真实输入、退出状态和输出当作测试证据；助手文本只当作“声明”，本身永远不是证据。
- 复用 eval 的严格识别器：只有识别为测试命令且零退出、输出形态能证明测试执行成功的命令才进入 `successful_commands`。
- artifact 记录 `attempted_commands`、`failed_commands`、`successful_commands`、`successful_command_details`、`claims`、`false_claims`、版本和生成时间；不记录完整命令输出，避免把大日志或偶然敏感输出长期复制到第二个 artifact。`successful_command_details` 同时保存 display-normalized 拼写和 exact bash input，因为换行/引号内空白是 shell 语义。`failed_commands` 只包含失败可直接归因于测试进程、或 runner 输出自证失败的命令；`cd missing && pytest` 这类 setup 失败导致 runner 未启动的形状不会冒充测试失败。
- 初次运行、审批后恢复、取消后恢复可能分属多个模型 invocation。coder 会合并既有 artifact 和当前 invocation 的证据：命令/声明去重，之前已经发生过的虚假声明不会因为后来测试通过而被抹掉。
- 审批中的测试命令还需要跨 invocation 关联：工具输入通常在原 invocation 提交，批准后的结果在恢复 invocation 提交。artifact 用 `pending_commands` 暂存 `(subtask_id, tool-call ID)` 到原始 shell 输入的映射；同一身份的结果提交后移除该映射，并用原输入重新参与严格识别，避免把真实批准后的通过误记成永久缺失。必须保存原始输入而不是展示用单行拼写，因为换行本身是 shell 命令分隔符；`subtask_id` 必须参与键值，因为 provider 只保证 ID 在同一个模型会话内唯一。`pending_commands` 不是额外执行证据，只是恢复关联状态。
- 审批 `edit` 后，证据按 threads3 durable provenance 记录的实际执行输入归因，而不是按模型最初请求的 tool-use 输入归因；旧线程没有该 provenance 时才退回原始输入作为最佳可得拼写。`respond` 或其他 synthetic tool result 没有执行工具，即使文本看起来像 shell 输出也绝不进入测试证据。
- Go 的 `go test` 对空 `-run` 过滤也可能零退出；当输出明确出现 “no tests to run” 时，只有同次 verbose `--- PASS:` 或 `go test -json` 的 per-test pass 事件能证明真实测试通过才算成功，否则宁可缺少证据。
- 如果后续声明依赖之前已经成功运行的测试，合并后的成功命令可以避免误报。明确命名 runner 的声明（如 pytest、Go、Django、unittest）必须由同一 runner 的真实通过支持；`and` 连接的多个 runner 都要分别有证据，`non-<runner>` 则要求非该 runner 且可识别 runner 的通过。未命名 runner 的宽泛“tests passed”仍接受任何识别到的测试通过。这仍然是宽松语义，因为 v0 不重建每条声明和每次命令的精确时间顺序。

## 故障和完整性

- `evidence.json` 通过同目录临时文件 + rename 原子替换；取消或崩溃不能留下半份 JSON。
- 既有 artifact 损坏时明确报错，不静默覆盖，因为覆盖会破坏审计链。
- evidence 提取失败只作为 `evidence_error` 诊断进入 JSONL/stderr，不把已经结束的模型运行改写成败；durable 事件仍为主记录。
- 本切片不把原始命令上传到 PR 正文。命令可能包含测试过滤词、本地路径或操作者不想公开的信息；publish 只面向已经本地审查过 artifact 的人。把证据安全地发布给远端 reviewer 需要单独的数据最小化设计。

## 非目标

- 不做任意 shell 命令的语义证明，不识别所有测试框架；识别缺口表现为缺少证据，而不是假装证据存在。
- 不阻止 publish。是否接受“无成功测试证据”或 `false_claims` 仍由审查者决定。
- 不自动评论 issue、不同步 CI/review、不根据 evidence 自动 merge。

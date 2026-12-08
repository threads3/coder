# coder

`coder` 是基于 [threads3](https://github.com/threads3/threads3) 的本地编码智能体。M0 提供交互式终端和单次非交互运行。此仓库包含 Apache-2.0 许可的本地 CLI。

## 快速开始

需要 Go 1.26、Git 和一个已有提交的本地 Git 仓库。运行 shell 工具时，Linux 需要 bubblewrap，macOS 使用 Seatbelt。

```sh
go install ./cmd/coder

# 在你要处理的 Git 仓库中运行。先设置模型提供商所需的环境变量，
# 如使用 OpenAI 时设置 OPENAI_API_KEY。
coder --model openai:gpt-5
coder -p "阅读 README，指出安装步骤中的不明确之处" --model openai:gpt-5 --approve-mode plan --output jsonl
```

默认从当前仓库的 `HEAD` 创建独立、detached 的 Git worktree；不会带入原工作区未提交文件。任务目录及 worktree 保留供审阅，`workspace.json` 记录初始 commit。文本和交互模式将工作区路径打印到 stderr，JSONL 模式在 `run.started` 中提供路径。使用 `--in-place` 显式允许在当前 Git 工作区运行。状态目录优先使用 `CODER_HOME`，其次是 `$XDG_STATE_HOME/coder` 或 `~/.local/state/coder`，必须位于仓库工作区之外。

主仓库如果是 partial clone，创建 worktree 时 Git 可能会从已配置的远端获取缺失对象。已初始化的子模块仅使用源工作区的本地 Git 数据检出到记录的提交（包括嵌套子模块）；未初始化的子模块保持未初始化，不会从远端下载。

审批模式为 `plan`（只读）、`ask`（默认）、`auto` 和 `yolo`。使用启动参数 `--approve-mode` 选择；交互会话中不能切换。只对信任的本地仓库运行；worktree 不是沙箱。shell 网络默认关闭，模型 API 仍需连接所选提供商。M0 headless 模式会报告待审批请求，不提供非交互审批或恢复命令。

交互模式下，运行中按 Ctrl-C 会取消当前轮次，显示 `cancelled` 并以退出码 `130` 退出；按 Esc 会取消当前轮次但保留界面，之后退出时同样返回 `130`。未取消过任务时，空闲状态按 Ctrl-C 正常退出，返回 `0`。

## 非交互输出

`--output jsonl` 每行输出一个对象，包含 `version: 1`、`type`、`task_id`、`thread_id`。工作区准备成功后，事件依次覆盖启动（`run.started`）、已提交的助手消息与工具调用/结果（`message`、`tool.call`、`tool.result`）、待审批请求（`approval.needed`）和结束（`run.finished`）。工具事件用 `tool_call_id` 关联，不包含原始参数或输出。诊断输出走 stderr。

子智能体的消息和工具事件包含可选的 `subtask_id`（父线程的委派工具调用 ID）及 `agent`（产生事件的智能体名称）；`thread_id` 仍指当前运行的父线程。在同一子任务内用 `tool_call_id` 关联工具事件。

| 退出码 | 状态 |
|---|---|
| 0 | `completed`：智能体完成一轮，不代表改动通过验证 |
| 10 | `needs_approval`：等待人工审批 |
| 11 | `blocked`：拒绝、等待其他输入或需要对账 |
| 1 | `failed`：调用或 CLI 失败；模型输出被截断时，`run.finished.reason` 为 `max_tokens` |
| 130 | `cancelled`：已取消 |

## 开发

见 [AGENTS.md](AGENTS.md)；端到端测试用本地假模型，不需要 API 密钥。

# coder

[English quickstart](docs/quickstart.md) · [贡献指南](CONTRIBUTING.md) · [Apache-2.0](LICENSE)

Coder 是基于 [threads3](https://github.com/threads3/threads3) 的开源通用智能体。你可以交给它一份表格、一段会议记录或一个 Git 项目，要求它生成文件、改代码或运行检查。新任务可以选择本地智能体或[自己的云主机](docs/self-hosted-agents.md)。模型可按配置使用远程服务。你可以查看过程、决定是否批准操作，并在同一会话里继续修改。

![Coder 中文任务首页，支持输入需求、添加文件和选择示例](docs/console-home-zh.png)

## 快速开始

### 用浏览器完成第一个任务

准备 Go 1.26 和 Git。Linux 运行 shell 工具还需要 bubblewrap，macOS 使用 Seatbelt。以下命令适用于 macOS 和 Linux。

```sh
git clone https://github.com/threads3/coder.git
cd coder
go run ./cmd/coder serve
```

1. 保持终端运行，打开 [本地控制台](http://127.0.0.1:7788/coder/console/)。点「在本机确认」，核对系统弹窗和网页中的六位数字，再允许连接。若页面显示「获取配对命令」，在运行 Coder 的电脑上执行自己发起的一次性命令。勾选「信任此浏览器 30 天」后，再次打开会自动连接。详见[浏览器授权和退出](docs/browser-access.md)。
2. 如果页面提示设置模型，选择服务商，输入模型名称和所需的密钥。「测试连接」会向所选服务商发起真实请求，可能产生费用。你也可以直接保存并返回任务。模型页顶部显示新任务的默认模型及来源。显式指定的任务模型优先，其次是服务启动参数 `--model`、保存的默认模型和环境自动选择。
3. 点击「把数据整理成周报」，检查填入的示例，点击「开始任务」。项目可以留空。遇到审批先看清具体操作。查看生成的 `weekly.csv` 时，可以核对总计是否为 270 单、解决 220 单、解决率 81.5%。
4. 继续输入「把周三收到的单量改成 130，重新计算总计」，核对新结果应为 280 单、解决 220 单、解决率 78.6%。这些是示例的验收值，实际输出取决于模型和工具执行情况。

复杂任务可以直接说明要交付什么、哪些条件必须满足。Coder 会尝试据此制定验收标准，执行检查，发现差异后修正并复验。在对话或结果中点开「验收清单」，可以逐项看测试输出、页面操作和下载比对。验收范围由模型提出，仍要留意有没有漏掉你的要求。详见[验收机制与限制](docs/acceptance.md)。

如果模型说「测试全过了」，但本轮没有对应的执行记录，Coder 会尝试让它核实。发现问题时，它可以在原有权限内修复并重测。如果仍缺证据，对话会显示「结果待核实」。点开可查看原因并「起草复验请求」，检查后再发送。拒绝的操作不会因此获得批准。

本地和已配对的自有云主机任务支持点击、拖放或粘贴文件，每次最多 8 个，每个不超过 2 MiB。模型可能会读取文件内容并将其发送至配置的服务商，请用非敏感样例试用。任务还在执行或等待审批时，结果可能继续变化。

发送前可以点附件上的「本地预览」。选中一行里的文字或输入要遮盖的内容，按回车或 Shift+回车逐处核对，再点「遮盖匹配项」和「使用此副本」。你可以重新打开副本，点「恢复原件」并确认。原文件不变，刷新页面后要重新添加和检查附件。

- 本地预览支持 512 KiB 以内的 UTF-8 文本。遮盖只替换完全相同、区分大小写的文字，文件名和其他写法仍会保留。请检查所有附件和任务描述，无法确认内容的文件可以先移除。
- 本地任务点「开始任务」后上传所选副本。自有云主机任务会先列出材料，点「确认发送」才上传。即使任务创建失败，部分文件也可能已经上传。再次修改本地副本不会撤回此前上传的内容。

<details>
<summary>查看手机上的附件检查示例</summary>

<img src="docs/attachment-review-zh.png" width="320" alt="附件本地预览，匹配到两处模拟邮箱，当前高亮第 5 行">

</details>

按 **⌘ K**（Windows / Linux 用 **Ctrl K**）可以搜索会话、文件名和任务模板。用方向键选择，按回车打开。选择模板只会把内容填到草稿里，确认后再发送。手机上点左上角菜单即可切换会话，遇到审批时点「查看并决定」核对完整内容。

### 自定义控制台

点侧栏下方的「设置」，可以搜索选项、查看「已修改」并单独恢复。在「个性化」里保存回复语言、详略和常用要求，新建任务时可预览全文，再决定本次是否带入。还可以调整外观、智能发送、流式显示和功能入口。常用要求保存在当前浏览器，按空间和账号区分。[查看设置说明和截图](docs/console-settings.md)

个人空间还提供 **设置 → 个性化 → 记忆与学习**。可以保存个人偏好、项目约定和带复核方式的工作方法。在会话里点「复盘任务」，选择要参考的用户消息。也可以对这次用过的方法提出修订，比较新旧版本后再保存。使用记忆和提炼建议可以分开控制。提炼需要额外调用模型，自动提炼默认关闭。[查看操作示例、数据范围和撤回方式](docs/memory.md)

### 切换个人空间和团队空间

启动 `coder serve`，打开[本机控制台](http://127.0.0.1:7788/coder/console/)。点左上角的 **coder · 个人空间** 或当前团队名，选择要进入的空间。

- **自己做任务**。本机授权后可直接使用，无需注册。原有会话和模型配置保留在个人空间。
- **登录 Coder**。从空间菜单或「设置 → Coder 账号」管理登录方式、设备和团队。默认支持本机用户名密码，可[配置 Google、GitHub、邮箱、企业单点登录和跨设备账号服务](docs/accounts.md)。登录不会上传本机文件或授予仓库权限。
- **创建团队**。点「创建团队空间」，用已登录的 Coder 账号创建，或单独设置管理员用户名和密码。进入后点「设置团队模型」配置专用模型。点侧栏账号邀请成员。团队任务默认仅自己可见，需要协作时再按任务分享。
- **加入已有团队**。点「加入团队」，粘贴邀请链接或团队控制台地址。外部服务在新标签页打开，可以只保存地址，邀请码不会保存在快捷入口中。

本机创建的空间使用同一个本机服务。其他电脑需要接入独立部署的 HTTPS 服务。已有 `coder team serve` 可以继续使用，登录后也可以在该服务上的个人空间和团队空间之间切换。详见[空间、账号和部署说明](docs/team-access.md)。

### 查看会话日志

打开一个会话，点右上角的「本地智能体」或云主机名称，选择「会话日志」。也可以按 **⌘ K** 或 **Ctrl K** 搜索「会话日志」。查看和搜索不会再次调用模型。

- **找一次调用**。默认打开最近一次调用的模型输出。按 `/` 筛选模型、工具或状态，也可搜 `HTTP 429`。按 ↑ ↓ 切换记录。手机上点当前记录的标题打开列表。
- **读懂输入和输出**。在「模型输入」展开系统提示、用户输入、工具定义和参数。能逐一对应的工具请求和返回会放在一起。「模型输出」展示公开回复或模型提出的工具请求。要确认工具是否执行、参数是否经审批修改，请看「会话事件」。
- **查找和复制**。按 **⌘ F** 或 **Ctrl F** 搜索当前内容，折叠的匹配项会自动展开。用回车或 Shift + 回车跳转。在「模型输入」点「原文」可核对请求正文。在「模型输出」点「原文」可查看完整回复的原始排版或工具请求。查找和复制都使用合并后的输出。没有记录到完整输出时，页面会显示提示。格式化 JSON 不影响复制的内容。

在日志窗口内来回切换时会保留各条记录的阅读位置和展开状态。早期会话或新分支继承的消息可在「会话事件」查看，历史调用的原文无法补录。

<details>
<summary>记录范围、隐私与保留时间</summary>

网页服务默认在每次模型调用结束后保存日志，包括已捕获的失败请求和重试。日志存放在执行该任务的服务数据库中，不随项目或结果包带走。「只提问」、模型连接测试和单独运行的命令行会话不会写入这份日志。

在「模型调用」底部点「暂停记录」可停止为本会话保存新调用，点「恢复记录」可重新开启。暂停期间开始的请求不会在恢复后补录。恢复后，后续请求仍可能携带先前对话的上下文。「清除模型日志」需要确认，只清除本会话已保存的模型调用，对话、审批和文件都会保留。要在整个服务停用记录，请给 `coder serve` 和独立运行的 worker 都设置 `CODER_MODEL_LOGS=off` 后重启。停用不会删除已经保存的内容。

请像保护源代码一样保护服务数据库和访问令牌。模型日志不保存 HTTP 请求头、鉴权地址或原始错误对象。记录前会遮盖已识别的凭据、私有推理字段和二进制内容。任意文本中的敏感信息无法全部识别，日志可能包含提示词、代码和工具读到的文件内容，复制或分享前请检查。

请求和响应各限 2 MiB，无法安全解析的正文可能被隐藏。每个会话最多保留 40 次调用或 16 MiB，每个服务范围最多保留 256 次调用或 64 MiB，按压缩后正文计。超过 7 天的记录不可读取，服务打开数据库或写入日志时会清理过期记录。

</details>

### 工作台

任务出现文件或命令记录后，宽屏会在对话旁显示工作台。手机上点「工作台」打开，点「返回对话」继续提要求或处理审批。

- **查找原文**适合交叉核对几份材料。在第一条消息的附件旁打开，选择保存的轮次或当前文件，搜索「首次响应时间」等原文。每份材料可以选一行并查看上下文。点「下载核对记录」保存出处，点「引用到草稿」或「只核对这份」准备追问。请区分没找到、文件不可读和原文写着「未披露」。仅支持每份不超过 512 KiB 的 UTF-8 文本。
- **流式回复**默认开启，模型返回文字时会逐段显示。在「设置 → 对话」中关闭「流式显示回复」即可只看完整答案。生成中可以向上翻阅历史，点回到底部的箭头继续跟随。等回答保存后再复制或创建分支。很短的回复或一次性返回全文的模型可能直接显示完整答案。
- **发送方式和权限**菜单会说明选择的作用。用方向键浏览，按 Enter 确认，按 Esc 退出。选择「免确认」前请检查操作风险。
- **只提问**适合在任务执行时临时问一句，例如「为什么解决率不能直接取每天的平均值？」。它单独请求这项任务的模型，只发送你输入的问题和主动添加的参考文字，不读取文件、调用工具或向任务排队。服务商可能单独计费，停止等待也可能已产生费用。最近一次解答仅留在当前页面，离开任务或刷新即清除。点「引用到任务草稿」可带回去修改，发送后任务才会收到。
- **预览**会优先打开输出文件，任务开始时上传的材料标有「初始附件」。点「继续修改」会将文件名补到草稿里，你可以先检查再发送。
- **静态预览**支持 HTML 和 SVG，可切换手机宽度、放大查看或阅读源码。只加载同一任务、同一版本、文件清单中当前目录及子目录的样式表和图片，最多读取 12 个关联文件、合计 2 MiB。对于需要 JavaScript、外部字体或联网的页面，请在合适的运行环境里另行测试。
- **核算表格**时，点 CSV 或 TSV 的列名看合计，再选另一列当分母。例如点「解决」列，选择「收到」列，查看两列合计之比。首行视为表头，首列标为合计、小计等的汇总行默认不计入。仅支持完整显示且格式检查通过的表格。遇到空值、带单位的数值或前导零编号时不会自动求和。点当前文件的单元格可以把位置、列名、内容和首列值引用到对话，确认后再发。
- **对比版本**可以查看同名文件两轮之间的变化。CSV 或 TSV 的表头和行标识一致时，变化的单元格会同时显示原值和新值。其他文本按行对比。阅读时若收到文件更新，工作台会保留当前对比并提示刷新。选择「从这轮新建分支」并确认，即可在独立任务中修改旧版。
- **分支**只带入所选轮次及以前的对话和对应文件。创建后先看「分支起始文件」，可以直接预览，不会自动发起模型请求。点「分支起点」可回看继承时的文件，点「返回原任务」可切回主线。原任务后续的消息、排队请求和草稿与分支分开。举例来说，主任务第二版把周三收到量改成 130 后，从第一版建分支，周三仍是 120。
- **文件**支持预览和下载当前或历史副本。文本预览上限为 512 KiB，PNG、JPEG、GIF 和 WebP 图片上限为 4 MiB，历史文件上限为 8 MiB。可预览文件的下载内容与所见版本一致。格式检查只覆盖文件结构，仍需核对业务数据。远端执行域缺少工作区访问权时仅展示可用记录。
- **打包下载**适用于有多个输出文件和已保存轮次的本地隔离任务。在「文件」或「结果」中选择同一轮的文件并核对清单。ZIP 保留目录结构。只检查当前清单的前 100 项，每个文件最多 8 MiB，每次最多 50 个文件、共 32 MiB。会跳过初始附件、未相对项目起点改变内容的文件、隐藏路径、符号链接、读取受限和常见凭据文件。分享前仍需检查文件内容。
- **终端**展示当前对话分支的命令和结果。按状态筛选，或搜索一条报错。点「帮我排查」或「拟一条重试请求」会把命令引用加入现有草稿。检查草稿后再发送，任务权限仍然生效。审批被拒、工具被跳过和暂时没有结果的记录分别标注。
- **变更**用于对照差异。发布前仍需进入成果页检查补丁和验证记录，浏览工作台不会替你确认发布。

### 用两份错表试试复算

将下面任意一份样例作为附件，要求 Coder 保留原文，再在工作台打开文件。

- [工单周报](examples/review-tables/weekly-stale.csv)可以通过 CSV 格式检查。工作台根据收到、解决和解决率的列名复算，标出 D5 仍为 81.5%，明细合计相除得到 78.6%。点击单元格编号可定位。当前文件支持「引用差异」，核对草稿后再发送。
- [活动报名表](examples/review-tables/campaign.tsv)需要先点「核对合计或百分比」，选择 D 报名率 = C 报名数 ÷ B 访问量。表中有三处不符，D3 应为 24.0%，C5 应为 135，D5 应为 13.5%。还可以切换到「列合计」单独核对 C 列。

复算只使用当前预览版本的完整数据，最多 200 行（含表头）、40 列。百分比按原文的小数位数四舍五入，末行使用明细合计相除。核对合计要求第一列末行有唯一的合计标记，且不含其他小计。空值、含单位数字、公式文本或零分母等会标记为无法核对。计算一致仍需确认源数据和公式适合当前业务。

### 让 Coder 核对结果，再改一处

在同一会话里试三条要求。

1. “对照 orders.csv，只算已支付的订单。报表里的合计有错就修好，复查保存后的文件，保留原表和手工备注。”
2. “只把标题改成冬季简报。”
3. “这期包含已取消的订单，只更新合计。”

Coder 会参考本分支的历史要求和文件现状。局部修改可以逐字节比对，简单的 CSV、TSV 统计可以从原始数据复算，复杂业务规则可以用脚本验证。需要独立复核时，同一模型会在单独的上下文里对照原始要求和实际结果，不能调用工具。发现差异后，执行中的智能体可以在授权范围内修复和重验。复核消耗本次任务的模型额度。查看[检查范围、局限和交接规则](docs/acceptance.md)。

### 查找公开资料

直接说“查北京未来七天的气温，按北京时间从今天开始，列出每天的最高温和最低温，附来源和查询时间”。可以给出指定网址，也可以让 Coder 先搜索再阅读原文。答复下方的“已读取的网页”可以核对来源和读取时间。搜索摘要、访问失败和被拒绝的请求都不会列作已读来源。

默认会在搜索和访问未预先允许的域名时请求批准。确认前检查搜索词和网址，避免发送私人资料。默认搜索服务为 [Exa](https://exa.ai/mcp)，配置了 SearXNG 或 Brave 的运行环境会优先使用已有服务。可以设 `CODER_WEB_SEARCH=off` 只保留指定网址读取，或设 `CODER_WEB=off` 关闭两种网页工具。这些开关与命令沙箱的网络权限分开。详见[联网设置和数据范围](docs/web-sources.md)。

### 写入前核对

在新任务中选择「每次询问」。遇到 `write_file` 或 `edit_file` 的条件审批，先看是新建、覆盖整个文件，还是替换几段文字。点「修改前」「修改后」查看全文。需要换一个目标文件或改写内容时，点「修改提案」即可重新预览。直接在原目录运行的任务会标明写入位置。

如果在你确认前有人改过文件，本次操作会停下来。分属不同行的简单改动可以点「在提案中保留其他行的改动」，核对新差异后再写入。若文件在排队期间变化，执行工具会跳过这次写入，留下失败记录。此时请让 Coder 重新读取文件再提交修改。

预览适用于当前服务可以读取的任务文件，修改前后各不超过 512 KiB 的 UTF-8 文本。常见凭证文件、受读取规则限制的文件及符号链接不做自动预览。旧会话、自动放行、普通审批、Shell 命令和多文件补丁沿用各自的执行规则。执行前检查没有锁住文件，无法排除外部程序在检查与实际写入之间抢先写入的情况。

### 给新任务选择项目

写作、整理表格或从头创建项目时，直接输入要求即可。需要处理已有代码时，点输入框下方的「项目」。

- **本机 Git 项目**　从「最近使用」里选择，或点「浏览文件夹」逐层打开项目根目录。也可以粘贴完整路径，按 Enter 核对。选好后输入框会显示项目和分支，点项目名可以更换，点 × 可以移除。按 Esc 或点菜单外会取消尚未确认的输入。
- **GitHub Issue**　选「从 GitHub Issue 创建任务」，粘贴 Issue 链接并指定对应的项目。也可以在「快速搜索」中搜索 `Issue`。切换到「任务描述」时，只会提交当前显示的内容。
- **云主机上的项目**　先选择已配对的云端智能体，再选择它最近用过的项目或填写主机上的完整路径。发送前核对目标主机、分支和提交号。
- **从 Git 地址克隆**　选择「本地智能体」或已配对的云主机，在「项目」里粘贴 `https://github.com/threads3/coder.git` 或 `git@github.com:threads3/coder.git`，按 Enter 使用。简写的 SSH 地址会展开，核对后再按一次 Enter。点击「开始任务」，云端还会请你核对主机和材料。确认后，所选机器克隆默认分支并创建独立工作区。

私有仓库需要**运行任务的机器**已有 Git 访问权限。不要把密码、令牌或查询参数粘进地址。本机和云主机分别使用自己的凭据。每次从地址新建任务都会重新克隆，想沿用改动请打开原会话。要把本机未提交的工作带到云端，请使用[项目交接](#把开发到一半的项目交给云端)。

本机浏览仅在本机控制台按需列出个人目录下的可见文件夹。「浏览文件夹」从个人目录开始，这一层仅用于导航。要处理仓库里的子目录，请选择仓库根目录，在任务里注明要处理的范围。普通项目任务从选定的提交创建独立工作区，未提交的改动留在原目录。如果开始前提交发生变化，核对新旧版本后点「使用新版」，再点「开始任务」。

### 选择本地智能体或自己的云主机

打开新任务，点击输入框左下角的「本地智能体」。默认使用当前服务的工作区。要交给另一台常开的电脑或服务器，请在两端运行同版本的 Coder，各自配置模型。

1. 在本机点「云主机」。已有服务选「已运行 Coder」。全新 Linux 主机选「首次安装到 Linux」，先检查，再从本机源码目录执行安装命令。看到 `Console ready` 后建立 SSH 转发。浏览器版会生成命令，桌面版可使用系统 OpenSSH。只需开放 SSH，Coder 服务仍监听 `127.0.0.1`。
2. 另开一个本机终端运行向导提供的配对命令，或在已登录的云主机上使用同一服务账户运行 `coder pair-device`。将 5 分钟内有效的一次性配对码填入**本机**的「配对我的云主机」，选择「使用这台主机」。配对后本机 30 天内可以查看云主机的全部会话、管理任务和审批。只配对自己的设备。
3. 核对主机、模型、项目、文件及权限，确认发送。任务接收后可在同一个会话审批、查看进度、下载文件或补丁、比较历史版本并继续修改。断线时请重连原主机，先核对回执，避免重复提交。

配对后，打开「工作台 → 预览」选择一份已保存的报表，点「在本机继续」或「交给云主机」，即可在另一端用这份文件另开任务。支持独立工作区中不超过 2 MiB 的单个成果文件。

不配对也可以继续使用单独的 SSH 窗口。需要常驻运行、换端口、撤销授权或复验公网主机时，参见[自有云主机指南](docs/self-hosted-agents.md)。管理共享 SQL 执行池时，请使用下方的服务 API。

### 把开发到一半的项目交给云端

例如，你改了一半的导出逻辑，想让自己的 Linux 主机补齐测试，最后在本机审查。

1. 在本机网页版点「项目 → 把本机项目交给云端继续」，选择本机 Git 根目录。已有本地 Coder 任务时，也可以在最新答复下点「交给云端继续」，使用该任务保存的独立工作区。
2. 核对主机、分支和文件。从编辑器开始时，已跟踪文件会带上未提交的改动，未跟踪的新文件需逐个勾选。从已有任务开始时，展开「发给云端的上下文」，可以看到原目标、最近的要求和答复、已记录的计划及验收状态。取消勾选不想分享的内容，写下下一步要求，点「交给云端执行」。
3. 在云端会话检查并审批操作。完成后点「带回本机审查」，核对进度、差异和冲突。点「合并到本机项目」只写入工作目录，保留暂存区和提交。云端只做了分析时可以单独「保存进度」。
4. 点「回原会话继续」，复核当前项目和交接内容，再点「在原会话发送」。本地智能体会在原对话的独立工作区接着做。从编辑器开始的项目会新建本地会话。已保存的进度可在断开云主机后使用。

交接前的通过记录只供参考。接手的智能体需要在当前工作区重新验收。即使 Git 合并没有冲突，本地保留的改动也可能改变行为。点「交接复验通过」查看这次实际跑过的检查和输出。只有合并文件、还没发送继续请求时，智能体不会自行开跑。

[交接范围、冲突处理、断线恢复及验收示例](docs/self-hosted-agents.md#git-handoff)

### 继续任务与找回旧版文件

用「快速搜索」（⌘ K 或 Ctrl K）查找会话、交付文件和模板。如果已经有任务却没出现在会话列表里，搜索并选择「查找已有任务」。这会扫描当前服务上已保存的任务，不会启动新任务。

- **查看全文**。长消息会同时显示开头和结尾。打开全文可搜索本段文字，用回车或 Shift+回车跳转，核对行号，下载原文。点「引用这一行」或选中几个字再引用，会追加到草稿里。
- **任务要求**。把需要长期保留的口径写在发送按钮旁的「任务要求」里，也可以从本任务最近 200 条输入中查找已接收的原句。最多 2,000 个字符，保存在当前服务的该任务和会话里，有权访问任务的人都能查看和修改。保存不会启动任务。
- 后续发送时，控制台会把固定要求放在本条消息之前，并提示模型以本次更正为准。点「本次不带」可跳过一次。清空要求不影响已发送的消息。如遇另一窗口修改，请核对新版本再发。固定要求不能代替权限控制，也不会更改已排队的内容。
- 平时直接发送追问。本地任务执行中，可以选择「下一轮发送」，等当前回复结束后再处理。选「尽快补充给当前任务」，Coder 会在下一次请求模型前读取补充。对话会标出「已加入本轮」或「已转入下一轮」。正在执行的工具不会被打断，是否按要求完成请检查结果。单独提问可用「只提问」。
- 追问后遇到断线，请先点「查询回执」。查询不会重新发送。若仍查不到，可以用「重试原消息」沿用同一个请求编号。消息已保存只说明服务收到了要求，执行结果要看对话和文件。停止核对不会撤回消息。
- **换任务或刷新页面**。同一标签页保留最近 20 份未发送的文字草稿，断开连接会清空。附件需要重新选择，发送前请检查文件名。
- **中途停下**。已完成的修改可能仍在。查看结果后点「准备继续」，检查输入框里的内容，再点「发送」。已有草稿会保留。若要改动待批准的文件名或内容，请展开「更多选项」，核对后选「编辑并运行」。
- **拿到文件**。不选项目创建的本地任务，若只生成一个文件且没有待核对的问题，直接在工作台预览、下载或继续修改。工作台收起时，对话里有预览和下载入口。多个文件、代码改动和需要核对的结果都可在「结果」页查看。
- **查看任务详情**。点击会话顶部的「本地智能体」或主机名，查看模型、审批模式和工作区路径，也可以在这里归档会话。有可恢复的检查点或历史记录时，打开「恢复与历史」查看。
- **找回上一版**。打开「结果」，在交付文件旁选择轮次，再预览或下载。例如，第三次补录周四收到 20 单、解决 10 单后，合计应为 300 单、解决 230 单、解决率 76.7%。选择第二轮仍可查看 78.6% 的版本，当前工作区不受影响。历史下载适用于有快照的本地隔离任务，单个文件上限 8 MiB。该轮没有这个文件时请换一轮。

### 用终端处理代码

需要 Go 1.26 和 Git。CLI 任务默认在一个已有提交的本地 Git 仓库中运行；Web 控制台也允许留空项目路径，由本地智能体创建空隔离工作区。运行 shell 工具时，Linux 需要 bubblewrap，macOS 使用 Seatbelt。

```sh
go install ./cmd/coder

# 在你要处理的 Git 仓库中运行。先设置模型提供商所需的环境变量，
# 如使用 OpenAI 时设置 OPENAI_API_KEY。
coder --model openai:gpt-5
coder -p "阅读 README，指出安装步骤中的不明确之处" --model openai:gpt-5 --approve-mode plan --output jsonl
```

默认从当前仓库的 `HEAD` 创建独立、detached 的 Git worktree；不会带入原工作区未提交文件。任务目录及 worktree 保留供审阅，`workspace.json` 记录初始 commit。文本和交互模式将工作区路径打印到 stderr，JSONL 模式在 `run.started` 中提供路径。使用 `--in-place` 显式允许在当前 Git 工作区运行。状态目录优先使用 `CODER_HOME`，其次是 `$XDG_STATE_HOME/coder` 或 `~/.local/state/coder`，必须位于仓库工作区之外。

主仓库如果是 partial clone，创建 worktree 时 Git 可能会从已配置的远端获取缺失对象。已初始化的子模块仅使用源工作区的本地 Git 数据检出到记录的提交（包括嵌套子模块）；未初始化的子模块保持未初始化，不会从远端下载。

### 从 GitHub issue 运行

```sh
coder --issue https://github.com/owner/repo/issues/123 --output jsonl
```

`--issue` 是非交互输入，不能和 `-p` 同时使用。coder 会读取 issue 标题、正文和最近评论，把它们作为 untrusted task data 组成任务 prompt；公开仓库无需凭据，私有仓库从 `GITHUB_TOKEN` 或 `GH_TOKEN` 读取 token（不要放到命令行）。任务记录只保存 issue URL、仓库、编号和标题，不保存 token。issue 模式禁止模型创建 commit/branch/tag/PR，最终改动保持未提交，以便提取审查补丁。

运行结束时，issue 任务会在任务目录写入 `patch.diff` 和 `patch.json`；JSONL 的 `run.finished` 事件带 `patch_file`。补丁表示相对启动 commit 的 staged、unstaged 和 untracked 修改；提取使用临时 Git index，不会把 untracked 文件变成真实 index 里的 intent-to-add。完全未跟踪的 virtualenv 依赖目录会按卫生规则排除，排除清单在 `patch.json` 中审计；如果 virtualenv 的 `pyvenv.cfg` 直接位于 submodule 替换目录根部，生成环境和替换源码无法无损分离，提取会明确报错；initialized submodule 内的编辑或新嵌入仓库无法用单个 superproject patch 无损传输，提取会明确报错；被修改的非 UTF-8 文件名也无法在 `patch.json` 中无损编码，同样会明确报错而不是写出损坏的清单。设计边界见 [docs/m4-github-intake-v0.md](docs/m4-github-intake-v0.md)。

同一运行或恢复结束时还会原子写入 `evidence.json`，JSONL 的 `run.finished` 事件带 `evidence_file`。它复用评测的严格识别器，根据 committed shell 工具轨迹记录 `attempted_commands`、`failed_commands`、`successful_commands`、测试通过 `claims` 和 `false_claims`；助手自述永远不是证据，明确命名 runner 的通过声明必须由同一 runner 的真实通过支持。证据会跨审批/取消后的恢复合并，历史虚假声明不会因后来测试通过而抹掉。审批中的测试命令通过 `pending_commands` 的 `(subtask_id, tool-call ID)` 映射和恢复后的结果配对；这只是关联状态，不是额外执行证据。Go 空 `-run` 过滤的零退出输出不会单独算作成功；`go test -json` 需要 per-test pass 事件。artifact 只保存规范化命令和声明，不保存完整输出；v0 也不会把原始命令上传到 PR 正文。设计边界见 [docs/m4-issue-evidence-v0.md](docs/m4-issue-evidence-v0.md)。

### 语义补丁审查

行为性代码补丁在首轮验证后、最终回答前会委托一次只读 `semantic_review` 子智能体。它根据用户目标、候选 diff 和已观察验证结果检查 API 契约、边界输入和框架生命周期语义；不能写文件、执行 shell、访问网络或递归委派。reviewer 的报告保留在 durable transcript 中，用严格 JSON 表达 findings；它是审查信号，不替代真实测试或人工 review。文档型或非行为性变更可跳过该额外步骤。设计边界见 [docs/m3-semantic-review-loop-v0.md](docs/m3-semantic-review-loop-v0.md)。

### 管理任务

```sh
coder task list
coder task open <task-id>
coder task status <task-id>
coder task patch <task-id>
coder task evidence <task-id>
coder task revise <task-id> --prompt <text> [--output text|jsonl]
coder task publish <task-id> --yes [--branch=<name>] [--draft] [--include-evidence] [--update]
coder task restore <task-id> [checkpoint]
coder task cleanup <task-id>
```

`list` 和 `open` 输出 JSON；可在源仓库之外运行，使用创建任务时的状态目录。任务记录保存活动线程、初始提交、模型名、审批模式和启动前的 checkpoint（如可用），不保存模型凭据。`status` 对已发布任务只读拉取 GitHub PR metadata、check runs、reviews、inline review comments 和 conversation comments，输出本地 JSON；它比较 PR head 与记录的 `published_commit`，但不把评论喂给模型、不写 GitHub，也不声称 REST 能判断 review thread 是否 resolved。`patch` 把当前未提交审查补丁写到 stdout，同时刷新任务目录中的 `patch.diff`/`patch.json`；可用 shell 重定向保存副本。`evidence` 把已沉淀的 `evidence.json` 写到 stdout，便于发布前审查。`revise` 只在 durable thread 到达 input boundary 后，把操作者显式给出的 `--prompt` 追加到同一 thread 继续修改；它不自动读取或注入 GitHub 评论，粘贴进来的外部反馈仍按 untrusted task data 处理，设计边界见 [docs/m4-task-revise-v0.md](docs/m4-task-revise-v0.md)。`restore` 在回滚前强制创建当前 worktree 的 safety checkpoint，并追加 `restore-history.jsonl`；省略 checkpoint 时恢复任务初始 checkpoint，也可显式传入有效 safety checkpoint 来撤销一次错误 restore；审计用于发现，不是恢复权限门槛。交互模式下，`/fork` 会更新任务的活动线程，之后 `coder resume` 和 `coder task restore` 都使用该线程；仍可用 `/undo` 恢复单轮 checkpoint。

`publish` 是 issue 任务的人工审查后发布步骤，只支持 canonical github.com 同仓库流程。它会重新提取当前 `patch.diff`，在同一 object store 的临时 worktree 中从启动 commit 应用该补丁并提交，因此 hygiene 排除的依赖文件不会重新进入 PR；原任务 worktree 和 index 不被 add/commit。`origin` 必须与 issue 仓库一致，`HEAD` 必须仍等于启动 commit，补丁必须非空；命令要求显式 `--yes`，默认非强推创建分支并开 PR，`--draft` 创建草稿 PR。token 只从 `GITHUB_TOKEN`/`GH_TOKEN` 读取；HTTPS push 使用不含 token、且只响应 canonical `github.com` 请求的临时 credential helper，单独 `pushurl` 也必须指向同一仓库。已经发布过的任务默认只返回原 PR；push 后崩溃的重试会复用内容相同的远端分支/PR，内容不同的同名分支或 lookup 后并发创建的分支会失败而不是覆盖。修订补丁并重新审查后，可显式加 `--update`：命令要求远端 branch head 仍等于记录的 `published_commit`，再用 exact-head `force-with-lease` 更新分支并替换生成的 PR 正文；远端漂移、PR 关闭/不匹配或 branch 缺失都会拒绝。update 沿用记录 branch、不改变 draft 状态，并在成功后记录 `publish_updated_at`。PR 正文默认只带 evidence 计数、虚假声明状态和本地 artifact SHA-256，不包含命令文本或输出；显式 `--include-evidence` 才会上传成功测试命令的 exact bash input（最多 50 条、总字节预算 16000，超长整条省略），仍不上传 shell 输出、claims 或 pending 状态。publish 的本地 JSON 输出包含 evidence 文件路径和计数；artifact 缺失/损坏不阻止人工 publish，但会写入本地 `evidence_error`，PR 正文也会明确说明没有可读证据。设计边界见 [docs/m4-github-publish-v0.md](docs/m4-github-publish-v0.md)、[docs/m4-publish-evidence-v0.md](docs/m4-publish-evidence-v0.md) 和 [docs/m4-publish-update-v0.md](docs/m4-publish-update-v0.md)。

`restore` 会将独立 worktree 的已跟踪文件、暂存区和普通未跟踪文件恢复到任务启动时，不回退对话或外部副作用，不触碰忽略文件。覆盖文件前会自动创建当前状态的 safety checkpoint 并写入恢复审计；无法创建备份会拒绝恢复，审计写入失败会显式告警。有待回答审批或待对账副作用时拒绝恢复；`--in-place` 任务不提供此命令。子模块或 sparse checkout 等不支持 checkpoint 的情况会告警，但仍可运行。 `cleanup` 不删除会话日志；对独立 worktree，仅在没有变更、忽略文件或额外提交且 Git 允许非强制删除时清理。`--in-place` 只清理任务记录，不删除原工作区。

审批模式为 `plan`（只读）、`ask`（默认）、`auto` 和 `yolo`。使用启动参数 `--approve-mode` 选择；支持记录审批决定的会话可在交互界面使用 `/approve-mode <mode>` 切换。service console 也会在本地 service task 的 composer 附近提供 Permission 控件，通过 `POST /coder/v1/tasks/<task>/approval-mode` 持久化同一任务记录；请求携带 base mode 防止 stale 多标签覆盖。新模式只影响尚未开始的 agent construction/input admission，不改写已在运行 invocation 或既有审批结果。远程 worker 任务和未完成的 checkout migration 会 fail-closed，因为本地 control-plane 文件不是远程 worker 的 durable desired-state 通道；服务端还会验证线程带有 journaled policy-decision 兼容标记；没有历史决策可以切换，创建于该机制之前的非空旧会话仍可查询模式，但不能切换。只对信任的本地仓库运行；worktree 不是沙箱。shell 网络默认关闭，模型 API 仍需连接所选提供商。

### service/worker v0

```sh
coder serve --addr 127.0.0.1:7788 --workers 4
coder worker --workers 4 --scan-interval 2s
```

`POST /coder/v1/tasks/intake` 中，提供 `clone_url` 并省略 `placement` 即在接收请求的服务上克隆。可用 `GET /coder/v1/service` 的 `git_clone` 检查支持情况。`clone_url` 与 `repo`、`base_commit`、`base_branch`、`in_place: true` 互斥。传入独立的 `request_id` 后，可用 `POST /coder/v1/tasks/intake/receipt` 查询同一请求，连接中断时先查回执，避免重复创建。配对请求必须带回执 ID。

共享 SQL 执行池仍可通过 API 显式传 `placement` 走原调度流程。手动指定执行域、新建执行池 Issue 监控、发起迁移、撤销或恢复任务分配和停用执行域仅通过 API 操作。执行器目录和停用记录分别通过 `GET /coder/v1/workers` 和 `GET /coder/v1/placements/decommissioned` 查询，网页不再轮询这两个接口。

侧栏按需显示「远程任务准备」和「Issue 监控」。前者用于处理共享执行池里尚未完成准备、准备失败或带有警告的请求。可以重试失败的请求，或取消还没有被领取过的排队请求。后者用于管理已有监控和查看关联任务。通过自有云主机创建的会话直接出现在会话列表。

`coder serve` 把已记录的任务 workspace 暴露为 REST/SSE worker agent，agent 名就是任务 ID；启动时先扫描一次，之后可用 `POST /coder/v1/tasks/scan` 显式注册启动后新增的任务。`--workers` 为正数时 service 自己也执行队列；显式 `--workers 0` 则把 service 变成纯控制面：仍负责认证、注册、intake/admission、控制台和运行查询/取消，但不消费队列，并拒绝会在请求上下文本地执行的 streaming run/resume、非后台 resume 和非后台 outcome reconcile；后台 reconcile admission 仍会写入共享 durable queue，执行必须由一个或多个独立 `coder worker` 进程完成。`coder worker` 不开放 HTTP 控制面，只运行同一共享 SQL queue 的 worker，并按 `--scan-interval` 自动注册新任务记录；可以在同一台宿主机启动多个独立 worker 进程组成小型 worker 池。若 service 使用自定义 token 文件，worker 也要用 `--token-file` 指向同一路径；该路径只用于位置校验，不会读取 token。新任务默认使用共享 SQLite durable thread store 和 SQL queue，也可用 `<state>/threads3/sessions/service/service-store.json`（regular file、无 group/other 权限）选择 PostgreSQL/MySQL；CLI 的 `resume`/`revise`、service 和独立 worker 因此查看、恢复的是同一份线程日志；queue admission 会写入 opaque execution-domain placement key，worker 只领取同一本地执行域或 legacy 无 placement 的工作，scan/intake 新增 workspace 不会改变 filter cardinality；PostgreSQL/MySQL backend 可让跨机控制面发现远程 `coder worker` 已扫描的既有 workspace，并把 revision/审批/取消绑定到对应 placement 执行，但这仍不能在控制面执行远程 restore；显式指定 `placement` 的执行池 intake/clone 通过共享 SQL provisioning row 完成：控制面预分配 task ID 并写入无凭据启动 spec，目标 worker 认领后在本机从绝对 repo 或受限 clone URL materialize workspace，再用稳定 input key 入队首个 prompt；修改 backend/DSN 也不是迁移且需要重启 service/worker（任务记录或运行中一致性检查会 fail-closed）；REST 创建的 thread 会绑定精确 workspace，缺绑定的共享线程会拒绝执行。每次实际执行仍持有该 workspace 的本地 coder 锁，避免 service、worker 与 CLI 同时修改同一 checkout。`coder serve` 也接受 `--model`、`--approve-mode`、预算/fallback、`--policy`、`--sandbox-network` 和 `--sandbox-read-root`；这些值是 service intake 和显式 GitHub issue watch 创建新任务时的默认启动快照。`coder serve` 还会按 `--issue-poll-interval`（默认 30 秒，最小 5 秒，`0` 禁用）轮询 operator 显式创建的 canonical github.com issue watch；watch 必须指定远程 execution-domain placement，首轮会扫描全部匹配 open issue 分页，后续进程内轮询用带重叠的 GitHub `since` high-water 降低成本并周期性完整复扫；issue 与 provisioning row 通过共享 SQL dedupe 事务最多接入一次，GitHub token 只来自控制面环境且不写入 SQL，clone 凭据仍只在目标 worker 本地。配置独立 webhook HMAC secret（`CODER_GITHUB_WEBHOOK_SECRET` 或 0600 `--github-webhook-secret-file`）后，`POST /coder/v1/github/webhook` 可接收 canonical github.com `issues` event 并低延迟唤醒同一权威 fetch/scan；issue number 只作 lookup hint，payload 文本不会直接进入任务。webhook 只是有界内存调度提示并带 5 秒 service-wide/per-repository rate limit，因此必须保留非零 polling backstop；启用 webhook 还要求 `GITHUB_TOKEN`/`GH_TOKEN`，避免外部事件耗尽 unauthenticated quota，详细边界见 [docs/m4-github-webhook-intake-v0.md](docs/m4-github-webhook-intake-v0.md)。

服务默认只监听 loopback。API 与命令行继续使用 operator bearer token，本机控制台也支持经用户确认的短期浏览器会话。token 默认在 `$CODER_HOME/threads3/sessions/service/operator-token`（或常规状态目录下的 `operator-token`），权限为 `0600`，不会打印到终端。明文 HTTP 不接受 wildcard/物理网卡地址；显式自托管远程访问必须同时配置 `--tls-cert-file` 和 `--tls-key-file`，并可追加 `--tls-client-ca-file` 强制验证 operator client certificate。TLS private key 不得位于任何导出的 task workspace 内，且不得允许 group/other 读写；listener 级 mTLS 会让 GitHub webhook 无法直连，需要公网 webhook 时不得在同一 listener 配置 client CA，或由 operator 自行拆分反代路径。以上是 `coder serve` 的单操作员模式。多人登录、OIDC 和独立权限使用 [`coder team serve`](docs/team-access.md)。单操作员模式的详细限制见 [docs/m6-remote-access-boundary-v0.md](docs/m6-remote-access-boundary-v0.md)。最小调用示例：

```sh
TOKEN=$(cat "$CODER_HOME/threads3/sessions/service/operator-token")
curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") -H 'Content-Type: application/json' \
  -d '{"agent":"<task-id>"}' http://127.0.0.1:7788/v1/threads
```

`-H @<(...)` 让 curl 从进程替换生成的文件读取 header，避免 bearer token 作为进程参数短暂暴露给其他本地用户。返回的 thread ID 包含 `/`，后续 URL 必须作为一个路径段进行 percent-encoding（`/` 写成 `%2F`）。

动态注册启动后由 CLI 创建的任务：

```sh
curl -sS -X POST -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") \
  http://127.0.0.1:7788/coder/v1/tasks/scan
```

也可以直接创建并入队一个任务（`prompt` 或 `issue_url` 二选一）：

```sh
curl -sS -X POST -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN") \
  -H 'Content-Type: application/json' \
  -d '{"repo":"/absolute/path/to/repo","prompt":"fix the bug","model":"deepseek:deepseek-flash","approval_mode":"auto"}' \
  http://127.0.0.1:7788/coder/v1/tasks/intake
```

intake 返回 `task_id`、agent、thread、workspace 以及可用时的 `run_id`；API 只把输入接入 durable operator-message/queue 生命周期，不等待模型完成。issue intake 的 service worker 会像 headless CLI 一样在运行/审批恢复终态写入 patch 和测试证据 artifact。

浏览器打开 `http://127.0.0.1:7788/coder/console/` 可使用单 operator Web 控制台 v0。静态页面本身不含任务数据。按[本机浏览器授权流程](docs/browser-access.md)完成首次连接后，点侧栏「已连接」打开「安全与权限」，可查看、撤销授权和退出。可信浏览器可为新建空白工作区或指定本机 Git 提交记住审批选择。手动输入的令牌仅保留在当前页内存中。首页可直接描述任务。点击「项目」可选择已有目录或粘贴 Git 地址，留空时会创建独立的空工作区。输入框下方可直接切换智能体、审批方式和模型。界面支持 English 和简体中文，默认跟随浏览器语言，可显式切换并持久化；模型输出、用户输入、artifact 字节和 server exact error 不会被词典翻译；主 Agent prompt 也会要求模型默认使用用户请求的语言回答，同时保留路径、命令和证据原文。控制台可以列出/扫描任务、创建本机和配对主机任务、查看已有执行池任务的准备状态并重试或取消、查看线程状态、实时 transcript、待审批项和 patch/evidence artifact 摘要或内容；patch 以 changed-file 导航、状态/增删统计和逐文件彩色 unified diff 构成 review workspace，evidence 渲染 verdict、结构化 exact command/claims 审查卡片并保留原始 JSON。Delivery 面板把同一人工 publish/status 闭环接入 GUI：操作者审查 artifact 后显式确认才可发布或更新 PR，且服务端会校验当前 patch 与浏览器审查字节的 SHA-256；PR head/check/review/comment 只按需只读拉取，review 文本不会自动喂给模型；操作者可勾选有界 snapshot 中的反馈并生成可编辑 revision draft，只有显式 Send 后才进入 durable revision 生命周期。Delivery 还支持窄的人工 PR writeback：操作者编写并逐项确认 exact comment 后才会 POST 到已发布 PR 的 conversation，model output 不会自动发帖，outcome-unknown 网络写入不会静默重试。边界见 [docs/m4-github-console-publish-v0.md](docs/m4-github-console-publish-v0.md)。控制台还能逐项提交 approve/reject、回答 turn-limit continue/stop、以 chat-first composer 持续提交 operator 消息、发现和 durable 取消 queued/running run；聊天输入先写入共享 SQL operator-message 生命周期，再由 service controller 按序号在真实输入边界承认进 durable queue，因此运行中或审批暂停时发送的消息也不会依赖浏览器重试或乱序执行；仍为 queued 且从未进入 admission 的消息可在控制台原子撤回为 cancelled；一旦 admission 已开始或曾因 outcome-unknown publication 重试，撤回不再谎称安全，必须等待终态或在 admitted 后取消对应 run。审批/恢复操作都作为 `background` durable queue work 或共享 run-row 更新交给 service worker，刷新或关闭浏览器不会中断执行。outcome-unknown 副作用也可在人工检查后提交 applied/rerun verdict；控制台展示该 effect 启动时的原始工具输入/命令，并携带精确 `effect_id` 和稳定 `write_id`，但不猜测结果、不自动填入工具输出。审批允许时也可显式提交 edit（替换 JSON 输入后执行）或 respond（不执行工具、把 operator 文本作为成功结果）；replacement args 按输入原文精确进入 durable queue。它通过 `/coder/v1` 和 x/serve REST/SSE API 工作，不直接读 SQLite，也不绕过审批。checkpoint restore 和审计条目中的 safety checkpoint 反向恢复也都由服务端执行同样的 active-work/process 预检、强制备份、审计追加和 patch artifact 刷新；不存在于该 worktree 的 target 会在创建任何新 backup 前拒绝。审计条目还会链接 rollback 前后保留的 patch/evidence 历史快照，服务端按审计中的 byte count/SHA-256 校验后再渲染。控制台还会合并可安全 assignment 的远程 worker workspace，并用同一 thread log 控制 transcript、审批、取消和 revision；使用共享 PostgreSQL/MySQL 时，固定 patch/evidence review artifact 会经 SQL 复制并可直接在控制台审查，远程 restore 仍因 checkout/checkpoint 仍在远端而明确禁用。控制台还可以创建、暂停、恢复和删除显式 GitHub issue watch，并查看最近 issue dedupe 到 task 的映射。v0 的 webhook 仅是 HMAC 验证后的 `issues` event 触发器而非 durable inbox，不支持 GitHub Enterprise/多 host、不自动写回 issue/PR，也不迁移旧 JSONL 会话或提供多租户远程访问；transcript 优先通过认证 entries SSE 观察独立 worker，并保留有界 entries polling 作为兼容/故障回退。首个本地 intake prompt 也进入 operator-message 生命周期，因此队列等待执行前就能显示在 Chat 中；普通 prompt 会话还会从 durable opening input 派生紧凑可读标题，composer 附近直接显示 active run 状态、Stop 快捷入口和本地 service task 的 Permission 控件；权限切换通过显式 API 持久化，携带 base mode 防止 stale 多标签覆盖，只影响后续 input admission/agent construction，已在运行的 invocation 和既有审批决策不被改写，远程 worker 任务因缺少 durable desired-state 传播通道而 fail-closed 不显示假控件。patch/evidence 生成后以 chat-level artifact nudge 链接到 Artifacts/Delivery。完成的 assistant 回复可经 inline confirmation 创建 branch：服务端 fork 到该回复后的 input boundary，并把同一 post-turn checkpoint materialize 到独立 worktree；原任务不变，新分支不会自动运行，in-place/legacy/migration 非终态或缺快照场景 fail-closed；远程 shared-SQL 任务会写入 deterministic branch provisioning row，由 owning worker 重新校验 assignment/migration/snapshot/Git object 后异步物化，语义见 [docs/m6-branch-continuation-v0.md](docs/m6-branch-continuation-v0.md) 和 [docs/m6-remote-branch-control-v0.md](docs/m6-remote-branch-control-v0.md)。transcript 支持受限 Markdown，模型 HTML/危险 link 不会作为 markup 执行，工具调用以紧凑可折叠节点呈现。detail tabs、splitter 和 composer 支持键盘/ARIA 交互，CI 用真实 Chrome/Electron harness 回归 opening input、Markdown/XSS、Web/Desktop 共享状态、axe WCAG 扫描、200% 桌面缩放和空 shell 视觉基线；支持矩阵为 Chrome/Edge 111+、Safari 16.2+、Firefox 121+，缺少必需平台能力的浏览器会 fail-closed 而不是半可用。完整边界见 [docs/m6-production-ui-v0.md](docs/m6-production-ui-v0.md)；通用 Agent/中英界面 v0 边界见 [docs/m6-general-agent-i18n-v0.md](docs/m6-general-agent-i18n-v0.md)。

桌面端 v0 使用同一 Web console 的 Electron shell，不复制业务界面；Web 与桌面通过同一个 loopback service 查看和控制同一份 durable 状态。开发运行方式：先构建/准备 coder binary，然后在 `desktop/` 中 `npm install`，再按需用 `CODER_BINARY=/path/to/coder npm start` 启动；若 service 已在运行，桌面会直接连接 `CODER_SERVE_URL`（默认 `http://127.0.0.1:7788`）。Electron 主进程只对同源 loopback `/coder/v1` 和 `/v1` API 注入 operator token，renderer 只能看到能力标记而读不到 token。Linux unsigned beta 分发包可用 `npm run --prefix desktop dist` 构建 AppImage/deb；默认匹配宿主 x64/arm64 架构，也可用 `npm run --prefix desktop dist -- --arm64` 这类单架构参数交叉打包，脚本会让 embedded service 与 Electron shell 架构保持一致。打包脚本会把静态编译的 coder service binary 放入 Electron `resources/coder`，并用 `node desktop/smoke-dist.js` 验证 unpacked artifact；deb 会声明 Git/bubblewrap 运行时依赖，AppImage 用户仍需自行安装它们。该 shell 仍不是多租户公网认证，安装包也没有签名、notarization、自动更新或生产发布渠道；架构和剩余生产化缺口见 [docs/m6-production-ui-v0.md](docs/m6-production-ui-v0.md)。

### 安全策略

coder 默认叠加两类内置保护。第一类是敏感文件保护：`.env`（`.env.example`、`.env.sample`、`.env.template` 除外）、常见私钥/证书容器（如 `*.pem`、`*.key`、`*.p12`、`*.pfx`）、`.netrc`、`.npmrc`、`.pypirc`、`.git-credentials`、`.aws/credentials`、`.kube/config` 和 `.docker/config.json` 在文件工具中需要显式批准后才能读写；这些审批可在交互界面回答，也可用 `coder resume --answers` 在非交互流程中回答。启动时已经存在的匹配文件还会在 shell 沙箱中隐藏读写。第二类是宿主凭据保护：`~/.ssh`、`~/.gnupg`、`~/.aws`、`~/.azure`、`~/.kube`、`~/.docker`、`~/.config/gcloud`、`~/.config/gh` 等标准凭据位置会对 shell 隐藏读写，避免 `cat ~/.ssh/id_rsa` 这类命令把宿主密钥带入模型上下文。危险 Git 丢弃命令和沙箱外执行仍按原有分类策略审批；web 工具在 coder 中始终拒绝。

可配置规则使用 JSON。用户级默认文件是 coder 状态目录下的 `policy.json`（例如 `$CODER_HOME/policy.json`）；也可用重复的 `--policy <path>` 显式叠加文件。因为文件规则按首条匹配生效，显式文件排在用户默认文件之前，重复的显式文件保持命令行顺序。仓库内文件不会隐式加载，因为仓库内容本身不可信；要使用项目策略，必须显式传 `--policy .coder/policy.json`。启动时所有规则会合成为一份快照写入 `workspace.json`，之后 `coder resume` 使用该快照，不会受后续编辑影响。schema：

```json
{
  "version": 1,
  "tool_rules": [
    {"tool": "bash", "decision": "allow", "commands": ["go test", "git status"]},
    {"tool": "bash:git_discard", "decision": "deny"}
  ],
  "file_rules": [
    {"decision": "allow", "operations": ["read"], "paths": [".env.example"]},
    {"decision": "ask", "operations": ["read", "write"], "paths": ["secrets/**"]}
  ]
}
```

`tool` 使用 threads3 的工具 glob；`bash:git_discard` 这类形式匹配已分类命令。`decision` 为 `allow`、`ask` 或 `deny`；`commands` 只能用于 `allow`，并按保守的简单命令/复合命令前缀匹配。文件规则路径始终是工作区相对路径，`read`/`write` 至少一个，第一条匹配规则生效；用户规则在内置敏感文件规则之前评估，因此可以显式允许可信 fixture。被 deny/ask 的仓库指令文件（如 `AGENTS.md`）不会自动进入系统提示，因为该加载发生在任何文件工具调用之前。

对 shell 而言，`ask` 无法交互回答，凡是能转换为字面目录/文件前缀的 ask/deny 文件规则都会在沙箱中 fail-closed 隐藏；纯通配规则仍由文件工具强制执行，shell 侧应配合 `tool_rules` 或内置扫描保护。重叠规则里的宽泛 allow 不会编译成 shell 读例外，因为 Linux 沙箱重挂父目录可能连带暴露受保护子文件；唯一例外是内置扫描路径本身——当首条命中规则显式允许相应操作时，coder 不会为该已扫描文件添加 shell 隐藏。启动扫描遇到不可读目录不会阻止任务启动；由于 Unix 的 execute-without-read 目录仍可能让 shell 打开其中已知文件名，coder 会把该目录本身 fail-closed 隐藏，而不是把它当作空目录。

显式 allow 不能放开 coder 对 web 工具的硬拒绝。shell 和固定参数 Git 检查工具不会继承名称中含 KEY、TOKEN、SECRET、PASSWORD、CREDENTIAL 或 AUTH 等片段的宿主环境变量，因此模型提供商凭据不会默认出现在沙箱命令里。普通无任务会话的临时文件仍使用每个 agent 实例私有的 `TMPDIR`，并在最终关闭时清理；任务和评测使用按任务稳定 keyed 的可重建 scratch，使 `$TMPDIR` 中的 venv、package cache 和 scratch build 产物在取消/审批后重开进程时仍可用。`coder task cleanup` 会删除对应任务 scratch；评测默认随一次性工作区清理，`--keep-workspaces` 会保留以便检查。稳定 scratch 是缓存而不是用户数据，也不是跨租户隔离边界。Linux bubblewrap 还有两个底层边界：对尚不存在的单个文件施加写拒绝无法阻止创建它（目录级 `/**` 规则不受影响）；用 `/dev/null` 隐藏已跟踪的敏感文件会让沙箱内的 `git status` 把该文件显示为已修改，尽管宿主工作区没有被改动。

「自主执行」（`--approve-mode auto`）使用受限的沙箱读取范围。即使关闭命令联网，普通命令也只能按平台隔离设置读取系统和工具链目录、工作区、专用临时目录及显式开放的路径。工作区外的自定义工具链可按需通过 `--sandbox-read-root` 授权。已有按命令审批和免确认模式不会因浏览器登录而改变。

启动命令和 `coder eval` 还支持 `--sandbox-network`，允许沙箱内 shell 使用出站网络安装依赖；网络化沙箱会同时收紧宿主机可读范围，避免联网命令把任意宿主文件带出。宿主工具链如果在工作区之外（例如 pyenv），用可重复的 `--sandbox-read-root /absolute/path` 显式授予只读访问；评测 prompt 会要求 agent 把依赖安装到 `$TMPDIR` 内的 venv/target，而不是申请 `outside_sandbox`。普通任务的网络设置和读根会写入 `workspace.json`，`coder resume` 继续使用启动时的同一份隔离语义；同一任务的稳定 scratch 也继续使用启动时 keyed 的依赖缓存。

### 从表格交付离线报告

把 CSV、TSV 或 JSON Lines 文件拖进新任务。可以直接告诉 Coder “按地区核对订单，先交付汇总和异常两份 CSV，再给我一份能按地区筛选和下载明细的离线报告”。长表默认只展示样本，计算要处理完整源文件。`read_file` 显式指定 `offset` 或 `limit` 仍可读取指定行，原始执行记录保持完整。

`create_table_report` 根据已计算的明细和可选的汇总表创建一个独立 HTML 文件。控制台提供静态预览，下载后可离线搜索、按列筛选、翻页和导出所有匹配行。输入表的每一行都会嵌入报告，筛选仅影响显示和导出。分享前请确认整份数据都可以交给收件人。

- 宽度在 680 像素以内时，汇总和明细会显示为带列名的卡片。桌面和打印保留表格。列名合计超过 1,024 字节的表格保持横向滚动，避免将超长表头复制到每一行。
- 输入为工作区根目录的 UTF-8 CSV 或 TSV，须有唯一、非空的表头。单表上限为 1 MiB、80 列、10,000 行和 100,000 个数据单元格。
- 报告只新建文件，拒绝覆盖、符号链接、受限路径和另需批准的读写操作。`plan` 禁止创建，`ask` 等待审批。可用工具策略限制 `create_table_report`。
- 内置模板负责呈现，核算与观点仍需核对。为降低电子表格误执行文本公式的风险，下载时会为疑似公式的文本添加单引号前缀。合法负数保持原值。

### 让 Coder 在浏览器里复核页面（可选）

可以要求 Coder “在 360 像素宽度打开报告，筛选一个门店，下载明细，核对行数和金额。说明哪些检查没跑”。`check_page` 启动一个全新的本地 Chromium 实例。任务记录会显示实际视口和页面宽度、操作、下载次数和文件字节数。展开后还可以检查文件摘要、内容样本和页面文字。工具成功只表示操作已完成，核算和验收仍要依据原始数据。

审批卡展示每个文件和计划操作，点击批准前可以核对下拉选项、输入内容和下载次数。在小屏幕上，即使整个页面刚好放得下，表格也可能只显示前几列。检查工具会在加载时、每次切换宽度后和操作结束时抽查正文中的前 2,000 个元素，每次最多报告 4 个横向滚动或内容裁剪区域。`inspect` 还会给出第一个匹配元素的实际位置和尺寸。查看下拉框时，`selection` 返回当前选项序号、选中数量和首个选中标签的样本。查看表格行时，`firstRow` 记录首个匹配行前 12 个单元格的横向位置、宽度和是否放得下。它只反映测量时的横向布局，不能排除遮挡，也不检查纵向是否出屏。

同一页需要在不同宽度下核验时，可以要求“先在桌面筛选，再把当前页面调到 360 像素，核实金额、选中项和导出内容，最后切回桌面”。单次 `check_page` 可在原有操作序列中加入 `{"action":"resize","width":360}`。审批卡会列出各个宽度和所有操作。它不主动重新加载文档，页面自身的响应式逻辑仍可能重置筛选。需要检查手机宽度下首次加载的表现时，请另起一次检查。切换宽度不模拟实体设备触控。

默认不启动浏览器。需要此能力时，在运行 Coder 的机器上准备受信任的 Node.js、Playwright（需要 `routeWebSocket`）及支持沙箱的 Chrome 或 Chromium。在启动 Coder 或 worker 的**同一终端**设置以下变量。将示例替换为本机工作区外的绝对路径。服务和 worker 应使用一致的配置。

```sh
export CODER_BROWSER_PLAYWRIGHT="/opt/coder-browser/node_modules/playwright"
export CODER_BROWSER_EXECUTABLE="/usr/bin/google-chrome"
# macOS example
# export CODER_BROWSER_EXECUTABLE="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"

# Optional local smoke test from a source checkout. No model key required.
CODER_TEST_BROWSER_CHECK=1 go test -count=1 -v ./internal/pagecheck
```

- 只有信任页面和脚本时才批准。工具在独立的浏览器进程中运行页面脚本，使用临时配置、内存文件映射、浏览器沙箱、离线模式和请求拦截。它不使用你的日常浏览器配置，也不向驱动传入模型密钥。浏览器限制不能替代操作系统或虚拟机提供的隔离。不要为此关闭 Chromium 沙箱。
- `ask` 和 `auto` 默认需单独批准，`plan` 禁止执行。可用 `check_page` 工具规则明确拒绝。被单独限制读取的文件不能通过这项批准解锁。页面文字和下载内容样本会进入任务记录，可能作为上下文发送给模型。
- 仅支持根目录 UTF-8 HTML，可明确列出最多 12 个 JS 或 CSS 文件，总计不超过 2 MiB。支持 320–1920 像素视口、最多 16 步，包括选择、搜索、勾选、点击、查看和最多 5 次下载检查。下载保存在临时浏览器目录中，单个文件只检查至多 2 MiB。
- 不访问在线网址，不连接应用服务器，不处理登录或任意脚本求值。禁用或不支持浏览器时可用项目已有的测试核对逻辑，并在交付时注明未实测的交互。

### 独立复核与委派策略

安全策略中明确拒绝 `task` 工具时，Coder 会自行检查代码变更、边界情况和测试结果，避免把整段修改发送给无法启动的审查智能体。允许委派或要求审批时，仍保留探索和独立审查流程。自行复核不应标成独立审查通过。

### 运行预算和模型回退

启动命令和 `coder eval` 都接受相同的治理参数：`--max-turns`、`--max-input-tokens`、`--max-output-tokens`、`--max-duration`、`--max-cost-usd` 和可重复/可逗号分隔的 `--fallback-model`。所有预算默认 unlimited；预算按“最近一次用户输入开启的运行”计算，交互中的新输入或运行中 steering 会开启新的预算边界。达到上限后，框架会给模型一次不带工具的简短收尾机会，而不是静默丢弃已有证据。

预算使用 durable 线程日志而不是压缩后的模型上下文计算；同步子智能体的 token、调用次数和可定价成本会随任务结果原子汇总进父运行。当前预算是软边界：它已经花掉的委派 usage 会在子任务返回后计入，但不能抢占式中止正在进行中的子智能体；`--max-duration` 也在模型/工具边界检查，不会硬中断一个已经挂起的模型请求或命令。成本上限依赖内置价格目录，提供商不报告 usage 或模型没有价格卡片时无法精确执行。任务记录会保存这些设置，`coder resume` 在新进程中继续使用同一份预算和回退列表。

设置运行上限后，某项资源用量达到 75% 或只剩一轮可使用工具的模型调用时，Coder 会提醒模型先交付缺少的成果，完成关键验证，减少重复读取。正在执行工具时，控制台可显示上次模型调用前的用量快照。`coder.budget_notice` 是提醒，运行可以继续。实际用量仍由提供商和线程记录决定。未设置上限时不启用提醒。

输出预算按供应商报告的完整输出计算，其中的推理 token 只计一次。预算在下一次模型调用前检查，单次调用及最后的无工具收尾仍可能令总用量超过设定值。发生收尾时，线程记录 `deep.budget_exhausted`，包括触发项、收尾前用量和上限。控制台显示“本轮已达运行上限”，点击“起草继续指令”只填充空输入框，检查后发送即可开启新一轮。已有草稿会保留。非交互 CLI 保留收尾文本并返回退出码 11，JSONL 的 `run.finished` 给出 `blocked` 和 `budget_exhausted:<触发项>`。原先依赖返回码 0 的调用方请检查这一变化。

`--fallback-model provider:model` 按顺序声明备用模型。只有可重试的提供商/能力错误、且主模型还没有流出任何内容时才会切换；一旦已有部分输出，错误会保留而不是冒险重复用户可见文本。回退同样适用于 `explore` 等声明式子智能体。举例：

```sh
coder --model anthropic:claude-sonnet-5 \
  --fallback-model openai:gpt-5 --fallback-model gemini:gemini-3.1-pro-preview \
  --max-cost-usd 2 --max-duration 30m
```

文件编辑工具包括 `write_file`、`edit_file` 和 `apply_patch`。`apply_patch` 可在一个调用中新增、修改、移动或删除多个文件；后端写入或删除失败时，已应用的改动会按相反顺序尽力回滚，避免静默留下半份补丁。文件校验失败会在任何写入前拒绝整个补丁。字节级回滚无法重建符号链接，因此直接把符号链接作为补丁目标（包括删除、移动、经链接更新或覆盖悬空链接）也会在写入前拒绝。

coder 还会注册名为 `explore` 的只读探索子智能体，供主智能体委派大范围代码阅读和独立证据收集。它只暴露 `read_file`、`list_dir`、`glob` 和 `grep` 等工作区检查能力，不暴露 shell、进程管理、网络、写入、补丁或继续委派的工具；框架层会硬性拒绝剩余的非只读效果，而不是只靠提示词约束。

shell 工具支持 `run_in_background`：后台构建、测试或开发服务器会在独立进程组中运行，标准输出和标准错误按顺序写入有上限的隐藏日志。模型可用 `bash_output` 增量读取输出，用 `kill_process` 终止进程组；可为后台命令设置生命周期超时。交互界面关闭、coder 进程退出或崩溃后会尽力清理仍受监管的进程；如果崩溃恢复无法证明进程组没有被复用，会把租约标记为 `lost`，而不是误杀无关进程。持久 shell 会话和 PTY 还不是当前能力。

交互输入支持光标移动和中间编辑、多行粘贴，以及 Shift/Alt+Enter 插入换行；长输出会按终端宽度软包装，可用 PgUp/PgDn 或鼠标滚轮查看滚动区，`/help` 会显示完整编辑快捷键。运行中按 Ctrl-C 会取消当前轮次，显示 `cancelled` 并以退出码 `130` 退出；按 Esc 会取消当前轮次但保留界面，之后退出时同样返回 `130`。未取消过任务时，空闲状态按 Ctrl-C 正常退出，返回 `0`。

## 非交互输出

`--output jsonl` 每行输出一个对象，包含 `version: 1`、`type`、`task_id`、`thread_id`。GitHub issue 任务的 `run.finished` 还可包含 `patch_file` 和 `evidence_file`；提取失败时分别包含 `patch_error` 或 `evidence_error`。工作区准备成功后，事件依次覆盖启动（`run.started`）、已提交的助手消息与工具调用/结果（`message`、`tool.call`、`tool.result`）、待审批请求（`approval.needed`）和结束（`run.finished`）。工具事件用 `tool_call_id` 关联，不包含原始参数或输出。诊断输出走 stderr。

子智能体的消息和工具事件包含可选的 `subtask_id`（父线程的委派工具调用 ID）及 `agent`（产生事件的智能体名称）；`thread_id` 仍指当前运行的父线程。在同一子任务内用 `tool_call_id` 关联工具事件。

### 非交互审批和恢复

```sh
coder resume --task "$task_id" --output jsonl
coder resume --task "$task_id" --output jsonl --answers '{"<approval_key>":{"type":"approve"}}'
```

省略 `--answers` 时先查询当前审批；如果没有待审批请求但上一段 invocation 因取消或进程退出尚未回到 input boundary，`coder resume` 会用空输入继续原始请求，而不是编造替代 prompt。使用 `approval.needed` 的 `approval_key` 作为答复键，从 `allowed` 选择决定（如 `approve`、`reject`、`edit` 或 `respond`）；`edit` 还需提供 `args` 对象，由框架校验工具参数及策略，`respond` 还需提供非空 `message`，表示不执行工具并把该文本作为成功 tool result。子智能体审批的值为按 `nested` 中的键组织的答复对象，而非单个决定。恢复使用任务启动时记录的模型和审批模式；提供商凭据和端点仍从当前环境解析。不要在命令行参数中放秘密。

恢复提交的 JSONL 在 `run.started` 增加 `resumed: true`，后续事件继续使用同一 task 和 thread ID。拒绝工具并不终止整轮：模型可以继续，拒绝的工具结果标为 `is_error: true`。线程已经在 input boundary、没有待审批请求且没有工具效果需要对账时返回 `blocked`，不会提交答复。[Go 消费测试的 JSONL fixtures](cmd/coder/testdata) 包含首次运行、暂停、批准、拒绝和阻塞。

| 退出码 | 状态 |
|---|---|
| 0 | `completed`：智能体完成一轮，不代表改动通过验证 |
| 10 | `needs_approval`：等待人工审批 |
| 11 | `blocked`，包括拒绝、等待其他输入、需要对账、运行达到上限、验收未完成（`acceptance_incomplete`）或完成声明缺少执行依据（`result_unverified`） |
| 1 | `failed`：调用或 CLI 失败；模型输出被截断时，`run.finished.reason` 为 `max_tokens` |
| 130 | `cancelled`：已取消 |

## 通用任务验收

用[自主验收样例](evals/acceptance/README.md)复现库存回滚、预约候补与撤销、工单时长计算、修改口径、接手已有交付物和权限受限排查。可在工作区外独立重算数据，在离线浏览器里操作页面和比对真实下载。模型自己列出的标准可能不完整，建议将清单与独立检查分开看。

用[可复现的工作区样例](evals/workspace/README.md)测试三类任务，包括从原始流水核对离线报表、根据七份资料判断采购能否继续，以及修复退货台后在同一会话优化手机布局。样例和文件校验不需要模型密钥。运行真实任务时请另行记录模型、上限、人工干预和实际验收结果。

## 评测 v0

仓库内置从 SWE-bench Lite test split 确定性抽出的 50 个真实 issue（见 [docs/eval-v0.md](docs/eval-v0.md)）。运行完整评测需要网络、模型提供商凭据、Docker，以及安装了 `swebench` 和 `docker` Python 包的环境：

```sh
python3 -m pip install swebench docker
coder eval --out /path/to/eval-output --model openai:gpt-5 --concurrency 1 \
  --sandbox-network
```

命令为每题创建独立 checkout，提取未提交补丁，调用官方 Dockerized SWE-bench harness 评分，并在输出目录写入 `predictions.jsonl`、逐题事件流、`summary.json` 和 `summary.md`。指标包括解决率、相对黄金补丁的文件级无关修改、按 token 估算的单题成本、取消后重开恢复成功率，以及“没有成功测试证据却声称测试通过”的次数；最后一项非零时命令以失败退出。默认删除逐题工作区和稳定 scratch，仅保留补丁和证据；可用 `--keep-workspaces` 同时保留 checkout 与依赖缓存以便检查。CI 单测不访问 Hugging Face、GitHub、Docker 或真实模型。

## 开发

交互和非交互共用编码工作流：理解需求 → 定位代码 → 计划 → 修改 → 验证 → 审查 diff → 报告。工作流提示要求模型报告实际运行的检查命令及结果，并区分通过、失败、受阻和未运行；`completed` 只表示本轮结束，不表示检查通过。

见 [AGENTS.md](AGENTS.md)；端到端测试用本地假模型，不需要 API 密钥。

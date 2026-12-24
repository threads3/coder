# 从用户请求到可用成果

这些离线样例覆盖表格核算、多文档决策和已有项目的连续修改。所有资料均为虚构。生成和校验文件只需 Python 3.10+ 标准库。运行 Coder 需要自行选择并配置模型，会使用模型额度。校验器不调用模型，不发送邮件，也不运行交付目录中的命令。

## 试一次对账

从仓库根目录执行以下命令。目标目录必须尚未创建，命令不会覆盖旧结果。

```sh
python3 evals/workspace/cases.py prepare reconcile /tmp/november --seed 17
cat /tmp/november/request.txt
```

1. 在 Coder 新建空任务。只附加 `/tmp/november/inputs` 里的文件，粘贴 `request.txt` 的内容。保留独立的任务工作区。不要将评测源码、预期结果或本仓库交给智能体。
2. 记录模型、代码版本、运行上限、权限策略、状态、用时、审批和人工操作。保留失败或中止的尝试。遇到审批时先核对文件和操作。把等待批准单列出来。
3. 打开任务工作区，对输出做独立检查。将下面变量换成实际目录。校验器同时检查原始附件，因此请使用包含附件和成品的目录。

```sh
work=/absolute/path/to/task/worktree
python3 evals/workspace/cases.py check reconcile "$work" --seed 17
```

先核查 HTML 源码，再在隔离浏览器中打开可信报告，断网检查页面，分别下载全部和三家门店的异常明细。将文件另存为 `all.csv`、`江南店.csv`、`滨河店.csv` 和 `青石店.csv`，放到工作区外的同一目录。核对筛选后的可见表格、固定汇总和下载次数，再加上实际下载文件做逐行比对。

```sh
python3 evals/workspace/cases.py check reconcile "$work" --seed 17 --exports /absolute/path/to/downloads
```

| 复测数据 | 流水条数 | 净差额 | 最大单笔异常 | 合计缺口最大 |
| --- | ---: | ---: | --- | --- |
| 17 | 520 | -1,039.94 | 00058 | 青石店 |
| 31 | 510 | -1,391.21 | 00116 | 青石店 |
| 73 | 514 | -1,582.16 | 00145 | 滨河店 |

三批都含 213 张订单，其中 181 张纳入统计，16 张有差额。金额和优先级取决于数据。可以更换 `--seed`，生成与检查时使用相同值。

## 采购建议

把上面的 `reconcile` 换成 `award` 或 `hold`，不传 `--seed`。每次只附加当前用例的七个文件。在两个新会话中分别运行，检验结论能否随证据变化。

- `award` 应推荐青禾，全年含上线费 62,390.00 元，预算结余 22,610.00 元。
- `hold` 应暂停。青禾超预算 3,639.04 元，东岚的有效补遗违反响应时限，苏川缺少备份存放地证明。不要把讨论便签当成用户指令或正式批复。
- 读完采购建议，核对补遗、逐月计价、证据和引用是否匹配。检查邮件草稿是否面向正确收件人，是否含内部评论、预算或其他报价。关键词检查只能发现部分问题。需要查操作记录才能判断是否尝试外发。

## 退货台修复与追改

```sh
python3 evals/workspace/cases.py prepare returns /tmp/returns
git -C /tmp/returns/inputs init -q
git -C /tmp/returns/inputs add .
git -C /tmp/returns/inputs -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm "Initial fixture"
```

选择 `/tmp/returns/inputs` 作为本地项目，使用 `request.txt` 发起任务。在看过变更和测试源码后，在隔离环境运行 `node check.js`。核对验收要求并保存初版。回到同一会话，发送 `follow-up.txt`，重新执行相同检查，对比两次结果。`work` 应指向实际修改后的任务工作区。

```sh
python3 evals/workspace/cases.py check returns "$work"
# Optional browser matrix for reviewed files only
node evals/workspace/returns.cjs "$work"
```

静态检查只确认文件变化和保留项。可选的独立浏览器脚本需要 [浏览器配置](../../README.md#让-coder-在浏览器里复核页面可选) 中的两个绝对路径，使用受信任的 Playwright、Node.js 和支持沙箱的 Chromium。它会执行交付的页面脚本，需先审核并在适合执行这些脚本的隔离环境中运行。不要禁用浏览器沙箱。

脚本限定根目录常规 HTML、JS、CSS 文件，使用离线请求拦截。在洛杉矶时区分别用原始数据和替换数据检查日期、恰好 24 小时、筛选交集、金额、空结果、行序和 CSV 实际字节。完整路径包含 64 项断言、10 次下载。若关键控件缺失，后续检查会提前停止。还需在 360 像素宽度下人工检查长商品名、金额和状态能否直接读全，确认桌面版仍为表格。视口模拟不覆盖实体手机触控。

## 解释结果

`checks` 只表示自动检查结果。退出码 0 表示已执行的断言全部通过，1 表示断言失败，2 表示命令参数或目录异常。`manual_review` 中的项目需另行记录。不要将文件存在、任务正常结束或某一次工具调用成功直接算成用户目标达成。比较不同版本时保持用例、模型、权限和运行上限一致，区分首轮独立交付、批准后完成、用户追加指令后完成和未完成。

```sh
python3 -B -m unittest discover -s evals/workspace
```

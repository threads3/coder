# 多仓批次预占

接口为 CommonJS 的 plan.js，导出函数 plan(lots, events)。只用原生 JS，保持函数可在浏览器运行，禁止依赖模块、文件、时钟或全局状态。输入是普通 JSON 数组，不得修改。每次返回 {lots, results}，前者保持原字段和顺序，只更新 qty。后者按事件原顺序，每条 {id,status,picks}。picks 是实际扣减或退回的 [[批号,整数数量], ...]，无动作时为空数组。

* 每个批号 lot 唯一。过期日 expires 与 day 均为 YYYY-MM-DD，到期当天仍能出库。按事件数组顺序逐个处理，先按仓 warehouse 和 sku 严格匹配，qty 为零的批次跳过。先出最早过期的批次，同日按 ASCII 批号升序。不得负数或部分成功。
* reserve 需要正安全整数 qty，否则 invalid。库存不足 shortage，不得改变库存。成功 reserved。
* cancel 的 ref 指向先前成功且尚未撤销的 reserve，按原顺序原样归还全部 picks，哪怕已过期，返回 cancelled。找不到、指向失败单、指向撤销单、或二次撤销均为 invalid。
* 按 id 去重，包括失败事件。再次出现的 id 不看其他字段，一律返回 duplicate，不能改变首次记录，也没有实际动作。批号和事件 id 可为任意非空字符串。只有上述两类事件，其他字段合法。允许空数组。
* 用 node check.js 运行已有测试。请另建 regression.js，用 Node 内置断言补回归。

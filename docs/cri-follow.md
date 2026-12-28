# 用持续追加的容器日志监控接口

[English](#english) · [固定导出与纯增量读取](../examples/cri) · [监控与通知](monitor.md) · [完整性检测的边界](resources/rotation-recovery.md)

`monitor --live --cri-follow` 把增量读取、滚动时间窗和事件历史接在一起。支持标准 CRI 和混合应用日志。v0.7.0 的 Linux 和 macOS 原生包支持单接口监控，也支持[同一份日志监控多个接口](#同一份日志监控多个接口)。

## 在本机复现

下面的 Bash 示例在仓库根目录或解压后的原生包目录运行，只创建虚构日志和专用历史库。无需容器、外部通知或模型。它使用上一个完整 UTC 分钟，生成 18 条 120 ms 请求和 2 条 2,100 ms 请求，其中一条返回 503。

```bash
work=$(mktemp -d)
if [ -x ./opsagent ] && [ ! -f go.mod ]; then
  cp ./opsagent "$work/opsagent"
else
  go build -o "$work/opsagent" ./cmd/opsagent
fi

python3 - "$work/requests.log" <<'PY'
from datetime import datetime, timedelta, timezone
import json, sys
at = datetime.now(timezone.utc).replace(second=0, microsecond=0) - timedelta(seconds=1)
with open(sys.argv[1], "w") as f:
    for i in range(20):
        event = dict(message="request.done", method="POST", path="/checkout",
                     duration=120 if i < 18 else 2100, status=503 if i == 19 else 200)
        print(at.isoformat(), "stdout F", json.dumps(event), file=f)
PY

watch_orders() {
  "$work/opsagent" monitor --live --service orders-api \
    --cri-file "$work/requests.log" --cri-follow \
    --cri-request-message request.done --method POST --route /checkout \
    --history "$work/watch.db" --archive-prefix archive- \
    --window 5m --api-p95-ms 1500 "$@"
}
watch_orders --once
```

在同一分钟运行，预期 `status=alert`、`stream.state=ready`，匹配 20 条，P95 为 2,100 ms，达到阈值 2 条（10%），5xx 有 1 条（5%）。若刚好跨过分钟边界，最后一个完整分钟没有样本，会显示 `stale`。重新演练请使用新的临时目录。

| 要验证的行为 | 在同一 Bash 会话里操作 | 预期 |
| --- | --- | --- |
| 重启去重 | 再运行 `watch_orders --once` | 同一时间窗仍是 20 条，`changed=false` |
| 正常轮转 | `mv "$work/requests.log" "$work/archive-1" && touch "$work/requests.log"`，然后 `watch_orders --once` | 已保留的旧文件可续读，`history_gap=false` |
| 断流 | 无新请求跨过下一分钟再运行 `watch_orders --once` | `incomplete`，不会宣告恢复。单轮退出码非零 |
| 看板 | `watch_orders --dashboard 8787` | 打开[本机控制台](http://127.0.0.1:8787/)，查看最近检查及历史事件。Ctrl+C 结束 |

仅对上面创建的虚构文件进行截断演练。重新从头执行示例，在首次成功检查后直接运行以下命令，跳过表中的轮转。

```bash
: > "$work/requests.log"
watch_orders --once
watch_orders --once
```

两次都显示 `history_gap=true`、`gap_reason=truncated`。首次新增一条完整性事件，第二次沿用原事件。两次单轮检查均因证据不完整返回非零。结束后可自行移除本轮临时目录。

## 看懂结果

默认每轮结束后等 5 秒。可用 `--every` 调整。每批最多读 1 MiB，每轮最多连续读 8 批。`--max-bytes` 可设为 1 至 8,388,608 字节，建议大于最长一行。`--max-batches` 可设为 1 至 8。文件总大小可超过单批预算。首次启动从活动文件起点开始，已有归档不会被当作新数据导入。

每轮以启动时的 UTC 整分钟为截止点。以 10:05:20 运行、5 分钟窗口为例，统计 [10:00, 10:05)，10:05 这一分钟暂存到下一轮整分钟后。可设置 1 至 1440 个整分钟。迟到但仍在窗口内的匹配记录计入，过期记录淘汰。匹配记录晚于当前分钟时本批失败，检查系统时钟后再试。

- `stream.slow_requests` 按单条耗时大于或等于 `threshold_ms` 计数。`slow_rate` 和 `error_5xx_rate` 都以匹配请求数为分母，取值 0 到 1。5xx 和慢请求可能重叠。没有可用数据时比例为 `null`。
- P95 按所有匹配耗时的频数求最近秩。19 条 100 ms 与 1 条 2,100 ms 合并，P95 仍为 100 ms。单条超时不必然触发 P95 告警。沿用原规则，P95 达到阈值或 5xx 达到 1% 时触发告警。
- 标准 CRI 可使用 `--outcome-map`，业务结果全未知时仍保留缺失标记。混合模式使用 `--cri-request-message`，只对 HTTP 和耗时判断恢复。混合模式不能指定结果映射。
- 正常服务告警复用既有冷却、通知和事件看板。只有显式开启 `--notify` 或 `--ai` 时才使用相应外部服务。不要在服务标签中放敏感数据。

| `stream.state` | 解释和处理 |
| --- | --- |
| `ready` | 已追到读取时的快照末尾，最近完整分钟有匹配数据。请另看顶层 `status` 判断接口是否异常 |
| `catching_up` | 本轮批数用完。`backlog_bytes` 仅指当前文件，`pending_files` 是后续待处理文件数 |
| `partial` | 活动文件末行还没写完，保留已读完整行并等待下一轮 |
| `idle` | 最近完整分钟未见目标请求，但同一日志流有其他有效请求。先核对路由筛选和流量 |
| `empty` / `stale` | 整个窗口没有目标请求，或仅有较早的目标样本。最近完整分钟也没有其他有效请求证据，无法判断是否停写 |
| `unavailable` | 读取、解析、状态校验或保存失败。核对日志格式、权限、时间、单行及容量限制。修复后需有更新的完整分钟才能恢复 |
| `history_gap` | 检测到[历史缺口风险](../examples/cri#轮转后续读与历史缺口)。即使积压归零也保留警告。数字只代表已读取的请求 |

## 同一份日志监控多个接口

`--cri-routes` 接受同一服务的 2 至 8 个接口，和单接口参数 `--method`、`--route` 二选一。每项写成 `别名=方法 路径`。别名用非敏感名称，首字符为英文字母或数字，可含 `_`、`-`、`.`，最长 32 个字符。别名和方法路径组合都不能重复。标准 CRI 精确匹配日志中的方法和路由模板，混合模式只匹配指定消息的请求方法和字面路径。不会自动合并不同的订单 ID。

在解压后的原生包目录或源码根目录运行下面的例子。它会生成 40 条虚构请求，写入新的临时目录，不需要密钥。与上面的单接口例子使用不同的历史库。

```bash
demo=$(mktemp -d)
if [ -x ./opsagent ] && [ ! -f go.mod ]; then
  cp ./opsagent "$demo/opsagent"
else
  go build -o "$demo/opsagent" ./cmd/opsagent
fi
python3 - "$demo/app.log" <<'PY'
from datetime import datetime, timedelta, timezone
import json, sys
at = datetime.now(timezone.utc).replace(second=0, microsecond=0) - timedelta(seconds=1)
with open(sys.argv[1], "w") as f:
    for i in range(20):
        for path, duration, status in [
            ("/checkout", 2100 if i < 4 else 120, 200),
            ("/pay", 90, 503 if i < 2 else 200),
        ]:
            event = dict(message="request.done", method="POST", path=path,
                         duration=duration, status=status)
            print(at.isoformat(), "stdout F", json.dumps(event), file=f)
PY
watch_routes() {
  "$demo/opsagent" monitor --live --service orders-api \
    --cri-follow --cri-file "$demo/app.log" --cri-request-message request.done \
    --cri-routes 'checkout=POST /checkout,pay=POST /pay,search=GET /search' \
    --history "$demo/routes.db" --archive-prefix archive- \
    --window 5m --api-p95-ms 1500 "$@"
}
watch_routes --once
```

在同一分钟查看 `cri_routes` 数组，或执行 `watch_routes --dashboard 8787` 后打开本机看板。按别名展开详情或筛选历史。示例日志停止追加，下一完整分钟将缺少新样本。

| `route_label` | 匹配数 | P95 | 慢请求占比 | 5xx 占比 | 判断 |
| --- | ---: | ---: | ---: | ---: | --- |
| `checkout` | 20 | 2,100 ms | 20% | 0% | 达到延迟阈值 |
| `pay` | 20 | 90 ms | 0% | 10% | 5xx 比例偏高 |
| `search` | 0 | — | — | — | `idle`，同一分钟有 40 条其他请求 |

**如何读结果**　顶层 `status` 按告警、证据不完整、恢复、正常的顺序取优先级。各子项含 `route_label`、`status`、`changed`、`stream` 与通知状态。这里顶层为 `alert`，同时 `missing` 包含 `cri`，因为 `search` 没有新证据。只要有接口缺数据或通知失败，`--once` 打印 JSON 后以非零状态退出。本例预期退出码为 1。不要把静默接口的 0 条样本解释为错误率 0%。

**哪些相互独立**　每个接口有自己的请求数、耗时直方图、5xx 比例、告警、冷却和恢复状态。下单恢复时，支付仍可处于告警中。任一接口变化会保存一条整组快照，最多保留最近 100 次变更。别名出现在看板、事件历史和已配置的通知中。模型默认关闭。启用后，各接口按别名顺序共享进程请求预算，路由别名和路径不进入模型证据。

**哪些共用**　同一服务、日志文件、消息筛选、时间窗、阈值和归档设置。每批数据读取一次，每行解析一次。每条请求最多进入一个目标接口的统计。所有接口共享每轮读取上限、一个检查点、2,000 万条匹配请求、262,144 个直方图区间和 8 MiB 聚合状态上限。一个批次解析失败时，所有窗口和游标都停在上次成功提交的位置。历史缺口影响全组，同一缺口只发一条共享提醒。

仅调整接口的列出顺序可以复用历史库。增删接口、改别名、改方法或路径时请使用新的 `--history`。单接口模式继续使用原来的 `stream` 字段和历史格式。若各接口需要不同的阈值、时间窗或通知渠道，请分开监控。

### 多接口遇到未写完的末行

以下行为适用于 `main` 上的 `--cri-routes`，v0.7.0 下载包仍按接口处理半行。单接口监控保持原行为。持续写入时，读取快照可能恰好停在一条请求记录中间。

| 轮询结果 | 看板、历史与通知 |
| --- | --- |
| 首轮末行不完整 | 8 个接口共用文件时，全部显示 `partial` 和 `incomplete`。保留分钟趋势，`changed=false`，不新增事件、不发通知。`--once` 仍以 1 退出 |
| 下一轮已补齐 | 按上次有效的接口状态继续判断。正常接口不会凭空出现恢复。已有告警保留冷却，新增的慢请求或 5xx 仍参与判断 |
| 连续两轮末行不完整 | 记录一条全组事件 `cri_tail_event=partial`。已启用通知时，按共享冷却规则发送一次提醒。持续未完成时不按接口重发 |
| 持续半行后读取完成 | `cri_tail_event=complete` 只说明日志读取已恢复。只有原渠道成功接收过共享提醒才发送补齐通知。各接口按实际指标独立判断，同轮仍可能出现业务告警 |

按轮次确认，默认两次检查之间等待 5 秒。相同历史库下，`--once` 和进程重启后可继续确认。共享提醒单独使用 `--cooldown`。冷却期间持续存在的半行到期后可补发，若已经补齐，跳过这次提醒。共享提醒触发后，若补齐时还有待读批次，先保留提醒，等待追平。文件截断等历史缺口优先处理，不等待第二轮。单个样本不足、读取失败和空闲接口继续使用各自原有规则。

## 看最近 60 分钟的接口趋势

在上面的多接口示例中运行 `watch_routes --dashboard 8787`，打开[只读看板](http://127.0.0.1:8787/)，在「CRI 接口趋势」选择接口，展开「查看每分钟数值」。单接口模式使用 `default` 标签。

假设最近 5 分钟有 4 分钟很快，只有最后 1 分钟出现等待。告警卡片按整个 `--window` 计算 P95。趋势图的每个点从该分钟内的请求独立计算 P50、P95 和 P99。表格同时展示请求数、达到耗时阈值的条数和 5xx 数。横轴使用 UTC 结束时间，`10:03` 表示 `[10:02, 10:03)`。不能对五个 P95 求平均来还原滚动 P95。

- 最近 60 个完整分钟按时间保留。没有状态变化也会更新趋势，仍只保留最近 100 条事件变更。看板接口 `GET /api/incidents` 在顶层返回 `cri_trend`。监控命令每轮输出仍只报告本轮结果。
- 每个 `end` 对应一组 `routes`。只读取 `state=ready` 的数值。图中缺失分钟断开，真实 0 ms 仍画在零点。历史缺口、没读完的批次和未完成的末行不能作为有效样本。
- 初次启动可从当前保留的滚动窗口补入已有分钟。默认窗口只有 5 分钟，启动时不会凭空出现一小时曲线。迟到请求仍在窗口内时，会修正对应分钟。超出窗口的请求无法补算。趋势不额外读取文件，也不存请求标识或原始行。
- 监控结束后，在同一终端执行 `"$demo/opsagent" dashboard --history "$demo/routes.db" --port 8787`，可按最后一次采集的时间只读回看。旧历史库没有这些点，不能还原过去未保存的分钟。

## 请求少时如何判断告警

`--cri-min-requests` 只用于 `--cri-follow`，范围 1 至 20,000,000。默认 1 保留原行为。它按**每个接口自己的滚动窗口匹配数**判断，其他接口的流量不会计入。修改门槛请使用新的 `--history` 文件。

以下示例复用上面的 40 条虚构请求。请在生成日志的同一分钟执行，单独建立一个门槛为 25 的监控历史库。

```bash
"$demo/opsagent" monitor --live --once --service orders-api \
  --cri-follow --cri-file "$demo/app.log" --cri-request-message request.done \
  --cri-routes 'checkout=POST /checkout,pay=POST /pay,search=GET /search' \
  --history "$demo/minimum.db" --archive-prefix archive- \
  --window 5m --api-p95-ms 1500 --cri-min-requests 25
```

| 接口 | 观察结果 | 告警判断 |
| --- | --- | --- |
| `checkout` | 20 条，P95 2,100 ms，4 条慢请求 | 低于 25 条，保留读数，`status=incomplete`，不触发 P95 告警 |
| `pay` | 20 条中有 2 条 5xx | 仍按 5xx 比例告警 |
| `search` | 无请求，其他接口有流量 | `idle`，不宣告恢复 |

只因样本不足时，不发通知、不请求模型，也不解除上次告警。已有完整数据但未到门槛时仍为 `stream.state=ready`，`stream.min_requests` 标出门槛，`missing` 包含 `cri`，因此示例的 `--once` 退出码仍为 1。达到门槛后，正常评估延迟与恢复。业务失败和历史缺口仍独立判断。门槛设得过高会使低流量接口长期无法凭延迟判断恢复，请参考该接口平时同样时长的请求量。

## 从告警追到一条请求

`stream.triage` 在告警或证据不足时提供三项本地判断。`known` 汇总已观察到的事实，`unknown` 说明这些证据还不能回答什么，`next_check` 给出下一项只读检查。可在 JSON、看板的最近检查和历史详情中查看。生成这些建议无需密钥，不会主动读取其他文件或发起网络请求。已配置的通知会附上核查建议。

**同一分钟，其他接口还有请求吗？** 假设只监控 `POST /checkout`，上一完整分钟只看见 17 条合法的 `GET /checkout`。结果为 `status=incomplete`、`stream.state=idle`、`stream.other_requests=17`。这 17 条即使全部返回 503，也不会计入目标接口的错误率。空闲期间保留之前的告警，不向群里发通知，不消耗模型预算或重置冷却计时。`--once` 仍以非零状态退出。必须重新看到目标请求，且可用窗口的指标正常，才能确认恢复。未追平、残行和历史缺口优先处理。

仅计入同一日志流内通过请求校验、方法或路径不匹配的记录。混合日志还须匹配 `--cri-request-message`。启动输出和其他类型的消息不计入。`other_requests` 每分钟最多计到 2,000 万，没有正数证据时省略。旧检查点可读，无法补算已经读过的其他请求。新版写入额外计数后，旧程序可能无法读取该历史库。降级前请保留升级前的备份。

**具体哪一步慢？** P95 是整个窗口的统计量，无法标识某一次请求。拿到同一窗口内获准使用的脱敏调用记录后，才可以单独分析一条链路。以下命令在解压后的原生包目录运行（源码根目录可用 `go run ./cmd/opsagent` 替换 `./opsagent`），使用独立的[虚构案例](https://github.com/sky-bai/opsagent/tree/main/examples/incidents/device-command-polling)，与前面的 20 条请求没有关联。

```sh
./opsagent explain-trace \
  --file examples/incidents/device-command-polling/spans.jsonl \
  --trace aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa --service orders --json
```

`orders` 用时 1,640 ms。并行重叠时间只算一次，直接子调用共覆盖 30 ms，剩余 1,610 ms。`largest_gaps` 按时长列出最多三段未覆盖区间，以网关收到请求为起点。先查看 `[40, 840) ms` 前后的应用事件，再看 `[845, 1640) ms`。缺少子调用记录可能来自埋点缺失、等待或本地计算，不能据此认定是慢 SQL。删除 `--json` 可查看中文报告。

仅支持[关联示例](https://github.com/sky-bai/opsagent/tree/main/examples/sdk-client/correlation)约定的脱敏 JSONL 结构和服务标签。所选服务在该条链路中必须只出现一次。命令只输出指定服务的耗时摘要，不写回监控历史，也不会把链路标识放进通知。

## 轮转、通知与恢复

指定 `--archive-prefix archive-` 对应同目录的 `archive-1`、`archive-2` 等文件。默认编号递增，如果 `.1` 最新，请设置相应的前缀，并加 `--archive-order desc`。优先使用重命名后新建文件的轮转方式。原地截断可能永久删除未读字节，程序无法知道具体丢失了多少行。

检测到历史缺口时，优先提示数据完整性风险，首次事件可越过普通告警冷却期，不调用模型。后续同一风险在重启后仍可见，不重复通知，也不自动宣告接口恢复。此时常规接口判断暂停。保留旧历史和归档，按业务序号核对，确认后以新历史库建立新的观测起点。新库会从当前活动文件开头读取，不能补回已经删除的内容。没有报警只能说明尚未检测到缺口。

每批用同一个本地事务提交多文件检查点和分钟统计。专用历史库还保存最近 100 次状态变化。重启时沿用相同的日志路径、服务、筛选条件、窗口、阈值、归档规则和映射。不同监控进程不能共享同一个历史库。正常重启可复用已提交的告警状态。外部通知和本地事务各自完成，在通知发出后、事件保存前崩溃仍可能重复通知。

每个窗口含尚未闭合的分钟，最多保留 2,000 万条匹配请求的计数、262,144 个不同的分钟和毫秒耗时组合，序列化聚合上限 8 MiB。超限时本批不会推进。只保存聚合计数、读取位置及校验摘要，不存原始请求。对高基数负载可改用更短的窗口和独立历史库。

## English

Unpack a v0.7.0 native archive or build from source, then run the Bash example above on Linux or macOS. This opt-in mode follows one CRI method and route with a private history database and numbered archives. It does not require an external model or notifier. Existing `tail` and fixed-export monitors keep their previous behavior.

The five-minute default window ends at the last UTC minute boundary. P95 uses an exact histogram across batches. Both the slow count (duration at least the configured threshold) and HTTP 5xx count use all matched requests as the denominator. The example yields 20 requests, P95 of 2,100 ms, two slow requests and one HTTP 503. Run it before the next minute boundary. Older samples alone cannot establish recovery.

Each batch commits its cursor and histogram together. A partial line, unread backlog, malformed input or missing recent evidence prevents a healthy verdict. A detected archive gap produces a persistent integrity alert, suppresses regular verdicts and bypasses normal cooldown once. Preserve the files, reconcile with an independent source and start a fresh history after review. Truncation may destroy unread bytes. Normal restart deduplication cannot guarantee exactly-once external delivery across crashes.

### Multi-route monitoring

On `main` after v0.7.0, the first unfinished record leaves all routes visibly incomplete and updates the minute trend without creating a transition. A second consecutive partial poll opens one shared `cri_tail_event=partial`. The monitor remembers the last business evidence across restarts using the same history. The shared notice has its own cooldown and stays open during catch-up. A `complete` tail event only confirms that the reader caught up. A completion notice goes only to the channel that received the original warning. Independent route alerts can still fire in the same report. Gaps take priority. Single-route behavior is unchanged.

For [multiple routes in a single pass](#同一份日志监控多个接口), replace `--method` and `--route` with `--cri-routes 'checkout=POST /checkout,pay=POST /pay,search=GET /search'`. Use 2–8 distinct non-sensitive labels and exact method/path pairs for one service. Each batch advances a single cursor and all histograms atomically. Routes share the window, threshold, limits and process model budget. Rates, alerts, cooldowns and recoveries are independent. One archive gap generates a single shared warning. Reordering is safe. Changing the route set or labels requires a fresh history.

Read each `cri_routes` entry for its status and metrics. In the example, checkout has 20% slow requests, pay has 10% HTTP 5xx responses and search is idle. The group status is `alert`. The missing search sample still causes `--once` to exit with status 1. The dashboard supports label search and per-route details.

The dashboard retains up to 60 closed UTC minutes per route, independent of alert transitions. The chart and table show actual one-minute counts and percentiles, with gaps for missing data. Late arrivals within the rolling window can correct a point. Stop monitoring before opening the same history in read-only mode. The `cri_trend` array belongs to `/api/incidents`.

Set `--cri-min-requests 25` on a new history to require 25 matched requests **per route in the rolling window** for latency alerts and recovery. The default is 1. Smaller samples remain visible. They cannot by themselves send a notification or start a model request. The guard does not suppress 5xx, business failures or archive integrity alerts.

When the last closed minute contains only validated requests for other methods or routes, `stream.state=idle` and `status=incomplete`. The optional `other_requests` count saturates at 20 million per minute. These requests cannot trigger recovery, change target metrics or notify a channel. Silence alone does not establish that logging stopped. Back up the history before upgrading if a downgrade is planned.

Alerts and incomplete samples include local `stream.triage` guidance. Use the separate `explain-trace` command above with the sanitized correlation fixture in the native archive or source tree. It reports the union of direct child intervals and up to three uncovered intervals. A percentile cannot select a trace. An uncovered interval alone cannot identify a cause.

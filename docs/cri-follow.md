# 用持续追加的容器日志监控一个接口

[English](#english) · [固定导出与纯增量读取](../examples/cri) · [监控与通知](monitor.md) · [完整性检测的边界](resources/rotation-recovery.md)

`monitor --live --cri-follow` 把增量读取、滚动时间窗和事件历史接在一起。适用于一个服务的一条路由，支持标准 CRI 和混合应用日志。从 v0.6.0 起，Linux 和 macOS 原生包均可使用。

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
| `idle`（源码新增） | 最近完整分钟未见目标请求，但同一日志流有其他有效请求。先核对路由筛选和流量 |
| `empty` / `stale` | 整个窗口没有目标请求，或仅有较早的目标样本。最近完整分钟也没有其他有效请求证据，无法判断是否停写 |
| `unavailable` | 读取、解析、状态校验或保存失败。核对日志格式、权限、时间、单行及容量限制。修复后需有更新的完整分钟才能恢复 |
| `history_gap` | 检测到[历史缺口风险](../examples/cri#轮转后续读与历史缺口)。即使积压归零也保留警告。数字只代表已读取的请求 |

## 从告警追到一条请求

本节功能需使用最新源码构建，v0.6.0 下载包不包含这些改动。`stream.triage` 在告警或证据不足时提供三项本地判断。`known` 汇总已观察到的事实，`unknown` 说明这些证据还不能回答什么，`next_check` 给出下一项只读检查。可在 JSON、看板的最近检查和历史详情中查看。生成这些建议无需密钥，不会主动读取其他文件或发起网络请求。已配置的通知会附上核查建议。

**同一分钟，其他接口还有请求吗？** 假设只监控 `POST /checkout`，上一完整分钟只看见 17 条合法的 `GET /checkout`。结果为 `status=incomplete`、`stream.state=idle`、`stream.other_requests=17`。这 17 条即使全部返回 503，也不会计入目标接口的错误率。空闲期间保留之前的告警，不向群里发通知，不消耗模型预算或重置冷却计时。`--once` 仍以非零状态退出。必须重新看到目标请求，且可用窗口的指标正常，才能确认恢复。未追平、残行和历史缺口优先处理。

仅计入同一日志流内通过请求校验、方法或路径不匹配的记录。混合日志还须匹配 `--cri-request-message`。启动输出和其他类型的消息不计入。`other_requests` 每分钟最多计到 2,000 万，没有正数证据时省略。旧检查点可读，无法补算已经读过的其他请求。新版写入额外计数后，旧程序可能无法读取该历史库。降级前请保留升级前的备份。

**具体哪一步慢？** P95 是整个窗口的统计量，无法标识某一次请求。拿到同一窗口内获准使用的脱敏调用记录后，才可以单独分析一条链路。以下命令在源码仓库根目录运行，使用独立的[虚构案例](https://github.com/sky-bai/opsagent/tree/main/examples/incidents/device-command-polling)，与前面的 20 条请求没有关联。

```sh
go run ./cmd/opsagent explain-trace \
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

Unpack a v0.6.0 native archive or build from source, then run the Bash example above on Linux or macOS. This opt-in mode follows one CRI method and route with a private history database and numbered archives. It does not require an external model or notifier. Existing `tail` and fixed-export monitors keep their previous behavior.

The five-minute default window ends at the last UTC minute boundary. P95 uses an exact histogram across batches. Both the slow count (duration at least the configured threshold) and HTTP 5xx count use all matched requests as the denominator. The example yields 20 requests, P95 of 2,100 ms, two slow requests and one HTTP 503. Run it before the next minute boundary. Older samples alone cannot establish recovery.

Each batch commits its cursor and histogram together. A partial line, unread backlog, malformed input or missing recent evidence prevents a healthy verdict. A detected archive gap produces a persistent integrity alert, suppresses regular verdicts and bypasses normal cooldown once. Preserve the files, reconcile with an independent source and start a fresh history after review. Truncation may destroy unread bytes. Normal restart deduplication cannot guarantee exactly-once external delivery across crashes.

### Source changes after v0.6.0

When the last closed minute contains only validated requests for other methods or routes, `stream.state=idle` and `status=incomplete`. The optional `other_requests` count saturates at 20 million per minute. These requests cannot trigger recovery, change target metrics or notify a channel. Silence alone does not establish that logging stopped. Back up the history before upgrading if a downgrade is planned.

Alerts and incomplete samples include local `stream.triage` guidance. Use the separate `explain-trace` command above with the sanitized correlation fixture in a source checkout. It reports the union of direct child intervals and up to three uncovered intervals. A percentile cannot select a trace. An uncovered interval alone cannot identify a cause.

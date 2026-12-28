# 接口自动发现与历史基线

[English](#english) · [窄屏截图](assets/discovery-mobile.png)

当接口从平时的 120 ms 变成 800 ms 时，即使没有达到统一的 1,500 ms 告警线，OpsAgent 也可以从请求日志发现这次变化。图中是虚构数据，显式启用了模板显示。

![自动发现订单接口变慢，另两个接口正常](assets/discovery.png)

## 先离线验证

在源码根目录运行，依赖 Go 和 Python 3。测试在临时目录生成虚构日志，用真实 CLI 连续启动两次，核对同期基线、近期基线、低样本、路径脱敏和重启去重。

```bash
work=$(mktemp -d)
go build -o "$work/opsagent" ./cmd/opsagent
python3 scripts/check-discovery.py "$work/opsagent"
```

## 两种接入方式任选其一

每组命令使用独立历史库。首次运行指定一个不存在的文件，后续复用它。目录应为当前用户私有。服务名会出现在通知里，请使用非敏感名称。

### 本地 CRI 文件

Linux 和 macOS 支持。保留原有增量游标、轮转顺序与单轮追平上限，所有接口共享一次读取。默认每轮结束后等 5 秒。与指定路由、业务结果映射和 AI 参数互斥。

```bash
./opsagent monitor --live --service orders-api \
  --cri-follow --cri-file /path/to/requests.log --archive-prefix rotated- \
  --cri-discover --cri-request-message request.done --window 5m \
  --history ./discovery.db --dashboard 8787
```

混合日志的示例行如下。时间戳必须落在所分析的窗口内。省略 `--cri-request-message` 时使用标准格式，字段为 `service`、`method`、`route`、`status` 和 `duration_ms`。

```text
2026-05-04T12:03:00Z stdout F {"message":"request.done","method":"GET","path":"/orders/42","duration":800,"status":200}
```

### VictoriaLogs

仅查询有权限的实例。通过环境注入 `OPSAGENT_VICTORIALOGS_URL`（HTTPS 基础地址，可带路径前缀，不含查询参数、用户信息和 API 后缀）和可选的 `OPSAGENT_VICTORIALOGS_TOKEN`（只读 Bearer 凭据）。明文 HTTP 仅允许本机回环 IP。客户端不跟随重定向，不使用系统代理。凭据不作为命令行参数。

```bash
./opsagent monitor --live --victorialogs --service orders-api \
  --cri-request-message request.done --window 5m \
  --history ./vl.db --once --vl-backfill-days 3
```

- 默认对 `service` 做精确匹配。可用 `--vl-service-field app` 换字段。同名服务建议加 `--vl-namespace-field namespace --vl-namespace demo`。字段名必须与实例一致。
- 事件名默认匹配 `message`。采集时若已重命名为 `_msg`，加 `--vl-message-field _msg`。混合日志读取 `_time, method, path, status, duration`。不指定事件名则要求服务筛选后的全部行符合标准请求格式，读取 `_time, method, route, status, duration_ms`。耗时须为整数毫秒。暂不解析嵌套在字符串中的业务 JSON。
- 默认只查询一个已关闭窗口，预留 1 分钟入库时间。`--vl-delay` 可设为 0 至 1 小时。上例额外请求最近 3 天相同时段，最多 4 次 GET。回查最多 7 天，仅允许单次模式。连续监控去掉 `--once --vl-backfill-days 3`，可加 `--dashboard 8787`。默认每分钟检查一次。
- 成功查询的窗口（含空窗）按历史库缓存，重复检查不再请求。失败批次整体丢弃。迟于等待期入库的数据、进程停机期间未查询的时段不会自动补齐。调整等待期或筛选条件后使用新库。更换租户或凭据权限范围也应换库。
- 每窗最多 50,000 行，额外请求一行判断超限。原始响应和转换后的批次各限 8 MiB，单行小于 16 KiB，单次请求 10 秒超时。超限或服务端报告部分结果时不判健康。上游若未声明截断，客户端无法独立证明数据完整。排查时核对保留期、字段名和平台统计。
- 使用 [VictoriaLogs 查询 API](https://docs.victoriametrics.com/victorialogs/querying/#querying-logs) 的 `GET /select/logsql/query` 与 [LogsQL 精确过滤](https://docs.victoriametrics.com/victorialogs/logsql/#exact-filter)。开发验证使用隔离的本机 VictoriaLogs v1.57.0 和虚构事件，覆盖两种事件字段、命名空间过滤和重复启动。

## 如何读结果

| 检查项 | 约定 |
| --- | --- |
| 窗口 | 默认 5 分钟，支持 5、6、10、12、15、20、30、60 分钟。UTC 对齐，含起点、不含终点。每轮判断最近一个已结束的固定窗口。 |
| 归组 | 方法和规范化路径共同标识一个接口。去掉查询参数，将数字、命名参数、UUID、长十六进制和部分疑似令牌段折叠为 `:id`。启发式规则可能合并长字面量或遗漏短标识。 |
| 最低请求量 | 当前和历史窗口分别要求至少 20 条，可用 `--cri-min-requests` 调整。低于门槛标记 `low_volume`，暂停本接口的告警和恢复，包括 5xx。 |
| 历史基线 | 先取前 7 天同一 UTC 时段中至少 3 个合格窗口的 P95 中位数，否则尝试紧邻的前 7 个固定窗口。两组不混合，不纳入当前窗。缺少历史时显示 `learning`。 |
| 告警条件 | 正基线下，达到基线 2 倍且增加至少 100 ms。也可独立触发 `--api-p95-ms` 的绝对阈值或 HTTP 5xx 占比达到 1%。后两项在学习期同样有效。 |
| 持续与恢复 | 相对告警保留触发时的基线，防止长期故障拉高参照值。已有告警的接口消失或样本不足时列入 `unresolved`。只有所有已告警接口都有充分恢复证据才发整体恢复。 |
| 展示与通知 | `discovery.routes` 告警优先，同组按当前 P95 降序，最多展示 64 条。`route_count` 和 `alert_count` 统计整个窗口。可选 `--notify` 和 `--cooldown`，按整组去重，外发只含服务标签、匿名 ID、汇总和时间，不含路径。 |
| 容量 | 每窗最多 512 个接口、16,384 个不同的接口与耗时组合，每接口最多 2,000 万次请求。超限显示 `capacity`，不使用残缺窗口建立基线。保留最近 7 天的对照窗口以及当前和进行中的窗口。库文件可复用空页，不保证缩小。 |

`--once` 输出一行 JSON。`discovery.state` 为 `empty`、`partial`、`catching_up`、`history_gap`、`capacity` 或 `unavailable` 时，不解除已有告警。检查 `missing`、数据源、采集延迟与日志轮转。历史缺口需要保留归档、核对完整性并启用新的历史库。服务层 `ok` 表示未触发告警，仍要看各接口是否处于学习期或低流量。控制台在本机 `http://127.0.0.1:8787` 展示最新检查和事件变更。

默认用 `r-` 加方法、空格和规范化路径的 SHA-256 前 16 个十六进制字符标识路由。ID 可被猜测。仅在确认全部路径字段均可展示时才加 `--cri-show-templates`，这会在控制台、标准输出和历史库中保留不超过 80 字节的规范化模板。不得把该开关当作通用脱敏器。发现模式不调用模型，也不推断故障根因。

## English

Use the offline check above first. Choose **one** source per private history file. For growing CRI logs use `--cri-follow --cri-discover`. For VictoriaLogs set `OPSAGENT_VICTORIALOGS_URL` to an authorized HTTPS base URL and optionally inject `OPSAGENT_VICTORIALOGS_TOKEN` through the environment. Use `--victorialogs` in place of all file options. Only literal loopback IPs may use HTTP. Scope by service and, if needed, an exact namespace field/value pair. Specify `--cri-request-message` for integer millisecond `duration` and `path`. Use `--vl-message-field _msg` when ingestion renamed `message`. Otherwise provide structured requests with `duration_ms` and `route`.

Each successful remote window is cached once, even when empty. Allow for ingestion delay before closing a window (default 1 minute). Late arrivals are not automatically replayed. Explicit `--once --vl-backfill-days 3` requests up to three prior daily slots in addition to the latest closed slot. Each GET is limited to 10 seconds, 50,000 rows and 8 MiB. Server-side omissions cannot always be detected.

The default 5-minute UTC windows require 20 requests per route. Compare against the median of at least three qualifying P95s in the last seven daily slots, falling back to the preceding seven windows. A relative alert requires both 2× and +100 ms. An optional absolute threshold or 1% HTTP 5xx can trigger during learning. Missing or sparse traffic cannot clear an open alert. Reports show up to 64 rows out of 512 routes per window, alerts first. Hash IDs are guessable. Enable `--cri-show-templates` only for reviewed, non-sensitive paths. This analysis uses no model.

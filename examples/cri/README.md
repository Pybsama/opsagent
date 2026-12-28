# 单服务容器日志与断点续读

[English](#english) · [虚构请求](requests.cri) · [结果码映射](../outcomes/orders-map.json)

在仓库根目录用 `go build -o opsagent ./cmd/opsagent` 构建，或在包含本示例的解压目录运行。全程只需要本地文件，无需集群权限、网络和模型。

## 一次分析一个时间窗

```sh
./opsagent diagnose --source cri --file examples/cri/requests.cri \
  --service orders-api --method POST --route /orders/:id \
  --outcome-map examples/outcomes/orders-map.json \
  --end 2026-01-08T09:35:00+08:00 --duration 5m --api-p95-ms 1500 --json
```

四行中有三条 POST 请求，另外一条 GET 被筛除。窗内两条来自标准输出，一条来自标准错误。三次耗时为 120、2200、230 毫秒。按升序取第 ⌈0.95 × 3⌉ 条，P95 为 2200 毫秒，达到阈值。其中一次 HTTP 200 对应业务失败。一次取消不计入分母，业务失败率为 1/2。小样例只演示算法。

- 只支持 [Kubernetes CRI 日志格式](https://github.com/kubernetes/design-proposals-archive/blob/main/node/kubelet-cri-logging.md)的一个子集。每行由带时区的 RFC3339 时间（最多纳秒）、`stdout` 或 `stderr`、`F` 和一个 JSON 对象组成，用空格分隔。以外层时间为准，统一换算为 UTC。标准错误流本身不代表请求失败。
- JSON 必填 `service`、`method`（大写）、`route`（预先生成的模板）、`duration_ms`（0 至 86400000 的整数）和 `status`（100 至 599）。可选 `outcome` 或 `result_code`，详见[业务结果](../outcomes)。只取所需字段。不要提供生产原文、具体用户路径、查询参数或凭据。
- 一个文件只允许一个服务。先验证每行，再精确筛选方法与模板，最后使用左闭右开时间窗。省略 `--end` 时取最后一个匹配时间所在秒的下一秒，默认窗长 30 分钟。固定文件最多 8 MiB，每行内容小于 16 KiB。无匹配记录会报错。CRI 只按显式设置的 P95 绝对阈值判断延迟。
- 使用 `monitor --live --once --service orders-api --cri-file PATH --window 5m` 可检查最近完整分钟对齐的窗口。需使用时间足够新的固定导出。样例时间固定，请用上面的 `diagnose` 回放。禁止叠加其他日志来源。默认格式缺数据或没有可判断业务结果时，监控保留缺失标记，不会仅凭这一窗宣布恢复。

## 混合应用日志 · Mixed application logs

如果容器同时写启动文本、其他 JSON 事件和请求日志，可用 `--cri-request-message` 指定请求消息名。默认解析方式保持不变。以下命令只读取[虚构的混合文件](mixed.cri)。

```sh
./opsagent diagnose --source cri --service orders-api --file examples/cri/mixed.cri \
  --cri-request-message request.done --method POST --route /checkout \
  --api-p95-ms 2100 --json
```

6 行中有 2 条匹配，耗时分别为 160 和 2100 毫秒。P95 为 2100 毫秒，触发阈值。另一条 503 属于其他路径。两次匹配都是 HTTP 200，仍有 `unknown=2`、`failure_rate=null`。

仅在 `diagnose --source cri` 显式指定 `--api-p95-ms` 时，报告会额外统计耗时达到或超过阈值的请求。标准和混合模式都以同一时间窗内通过筛选的全部请求为分母，包括业务结果未知的请求。上例中，耗时恰好 2100 毫秒的请求计入，文本显示 `1/2 (50.00%)`。JSON 中的 `latency_limit` 包含毫秒阈值 `threshold_ms=2100`、条数 `at_or_above=1` 和比例 `rate=0.5`（0 到 1）。省略阈值时不输出该字段。

- 只使用已获授权、来自单个服务的本地普通文件。`--service` 为操作者指定的服务标签。若 JSON 对象包含 `service`，它必须与标签一致。未声明服务的日志无法自动鉴别来源。
- 每行仍需完整 CRI 头和外层时间。忽略普通文本以及顶层 `message` 不匹配的事件。去除首尾空白后以 `{` 开头的载荷必须是有效 JSON 对象，重复键、分片、超限或无效编码均报错。不要给 JSON 加文本前缀。消息名为 1 至 128 个 ASCII 字母、数字、下划线、点或连字符，首字符是字母或数字。
- 对命中消息名的每个对象，先校验大写 `method`、以斜杠开头的 `path`、整数 `status`（100 至 599）与整数 `duration`（毫秒，0 至 86400000）。再按必填的 `--method` 和 `--route` 精确比较。`--route` 使用固定路径，不能带 `:id` 占位符或查询串。程序不解析 URI、不匹配后缀、不转换秒数。
- 请求体、响应体、标识和业务字段均不参与统计。此模式拒绝 `--outcome-map`，不从 HTTP 状态推断业务成功。请避免在参数中提供含个人信息的路径，诊断输出只含汇总。
- `monitor --live --cri-file PATH` 和 `tail --source cri` 也接受相同的消息名与两个过滤参数。此模式仅监控 HTTP 与延迟，`recovered` 只表示这些信号解除。无匹配或读取失败时，监控标为缺失。改变模式或消息名后，需另用历史库或检查点。默认模式继续要求可判定的业务结果。

需要告警和看板时，使用[增量窗口监控](../../docs/cri-follow.md)。以下 `tail` 命令只输出批次汇总。

## 从上次读完的字节继续

Linux 或 macOS 下，在同一终端执行以下命令。用专用临时目录演示，实际重启续读请指定持久、可信、仅当前用户可写的本地目录。

```sh
work=$(mktemp -d)
head -n 2 examples/cri/requests.cri > "$work/requests.log"
read_orders() {
  ./opsagent tail --source cri --service orders-api --file "$work/requests.log" \
    --outcome-map examples/outcomes/orders-map.json --checkpoint "$work/orders.cursor"
}
read_orders
read_orders
tail -n 2 examples/cri/requests.cri >> "$work/requests.log"
read_orders
mv "$work/requests.log" "$work/previous.log"
head -n 1 examples/cri/requests.cri > "$work/requests.log"
read_orders
```

四次独立启动依次得到 2 条、没有新增（`result: null`）、2 条、1 条（`gap: "rotated"`）。每批输出一行汇总 JSON。`tail` 也可读 `--source outcomes` 的业务结果 JSONL，后者不接受方法、模板或延迟参数。增量批次没有固定时窗，不能把空批次当作恢复，也不能直接平均多批的 P95。

| 输出或情形 | 行为 |
| --- | --- |
| `start_offset`、`end_offset` | 本次消费的字节区间，包含起点、不包含终点。首次从零开始。所有完整行都被筛掉时仍推进，`matched` 为 0，时间为零值。 |
| `more: true` | 还有字节超出本批预算。默认每批最多读取 1 MiB 新数据，`--max-bytes` 可设 1 至 8388608 字节，包含换行。另有少量固定大小的检查点和边界校验读取。首行超预算时报错，请核对行长和预算。 |
| `partial: true` | 到达文件末尾，末行缺少 LF。只处理前面的完整行，下一轮重读未完成部分。 |
| `P` 标签、损坏行、重复 JSON 键或服务不符 | 即使在窗外也拒绝整份输入。增量模式拒绝整个当前批次，位置不变。请先在上游重组分片或修正导出。 |
| `gap: "rotated"` 或 `"truncated"` | 文件身份变更、长度缩短至偏移之前或边界摘要变化，回到零点。默认单文件模式不会追读旧文件，可能漏掉旧尾部或重读内容。保留旧文件，按需单独核对。相同文件截断后迅速回长，若旧位置前最多 256 字节相同，可能无法识别。 |
| 文件暂时消失、权限不符、检查点损坏或绑定变化 | 报错退出，保留原检查点。修复后重试。确认需要从头重放时另选新检查点。 |

### 持续读取与自适应追平

省略 `--every` 时只处理一批。指定 `--every 5s` 时，如果本批 `more: true`、`end_offset > start_offset` 且检查点提交成功，程序立即读取下一批。追平、遇到未完成的末行或达到批数上限后，等待 5 秒再开始下一轮。等待间隔可设为 5 秒至 24 小时。

每轮默认最多 8 批，包含首批。`--max-batches` 仅可与 `--every` 一起使用，取值 1 至 8，设为 1 可恢复每批后等待的行为。批数和字节预算限制每轮工作量，实际 CPU 和内存占用随输入而变化。

沿用上面的临时目录，为四行样例单独建一个检查点。把每批预算缩小到 200 字节，每批只容纳一行。前两批连续输出，等 5 秒后再输出两批。按 Ctrl+C 停止。

```sh
./opsagent tail --source cri --service orders-api --file examples/cri/requests.cri \
  --outcome-map examples/outcomes/orders-map.json --checkpoint "$work/catchup.cursor" \
  --max-bytes 200 --every 5s --max-batches 2
```

### 观察积压与消费延迟

`tail --source cri` 和 `tail --source outcomes` 每批都输出顶层 `reader` 对象，即使 `result` 为空也可查看读取进度。

| `reader` 字段 | 如何解读 |
| --- | --- |
| `snapshot_bytes`、`backlog_bytes` | 本批读取时的文件大小，以及该大小减去 `end_offset` 后的剩余字节数。含未换行的末行，未计入快照之后的追加。 |
| `state` | `caught_up` 已读完快照，`partial` 等待末行补齐，`catching_up` 本轮可继续读取，`batch_limit` 仍有积压但已到本轮上限。 |
| `batch`、`max_batches` | 本轮第几批（从 1 开始）及批数上限。单次读取为 1/1。 |
| `observed_at`、`lag_ms`、`oldest_lag_ms` | 解析后、输出前的 UTC 时间（RFC3339Nano），以及该时间距本批最新、最早匹配事件的整毫秒数，向下取整。CRI 使用外层时间。 |
| `lag_status` | `ok` 时两项延迟有效。`empty` 无完整行，`no_match` 全被过滤，`future_timestamp` 有匹配事件时间晚于观测时间。后三种情况下两项延迟均为 `null`。 |
| `checkpoint_state` | 本批开始时没有检查点（`new`）、从已有检查点续读（`resumed`），或检测到轮转、截断后重置（`reset`）。当前批次的提交发生在输出之后。 |

用同一检查点连续读取五次，只匹配 POST。前三批各读入一条匹配请求，第四批读过 GET，第五批空读。

```sh
(
  set -e
  demo=$(mktemp -d)
  for i in 1 2 3 4 5; do
    ./opsagent tail --source cri --service orders-api --file examples/cri/requests.cri \
      --outcome-map examples/outcomes/orders-map.json --checkpoint "$demo/reader.cursor" \
      --method POST --max-bytes 200
  done
  rm "$demo/reader.cursor"
  rmdir "$demo"
)
```

观察 `backlog_bytes` 依次变为 436、282、137、0、0。第四批已追平，但 `lag_status` 为 `no_match`，第五批为 `empty`。样例时间固定，回放旧日志时即使积压为零，事件也可能很旧。延迟受写入端和读取端时钟偏差影响，不能据此推算请求耗时或未读行的等待时间。

### 轮转后续读与历史缺口

支持显式开启多文件续读，适用于 `tail --source cri` 和 `tail --source outcomes`。先确认目录内只有同一服务使用约定的归档前缀。只选择一种编号约定。

| 实际换代顺序 | 参数 |
| --- | --- |
| `archive-1` → `archive-2` → `active.log`，编号递增 | `--archive-prefix archive-` |
| `app.log.3` → `app.log.2` → `app.log.1` → `app.log`，1 最新 | `--archive-prefix app.log. --archive-order desc` |

前缀是同目录下的文件名开头，限 1–127 个 ASCII 字母、数字、下划线、点或短横线，首字符只能是字母、数字或下划线。后缀为 1 至 2147483647 的十进制正整数。不展开路径或通配符，不解压归档，也不解析日期格式。归档应当在换代后停止追加，可信目录内不能有编号冲突、软链接或硬链接候选。活动路径必须存在且可读。每次扫描最多允许 4096 个目录项，队列含活动文件最多 64 个，同时保留的已提交文件句柄不超过 64 个。超过限制时停止并保留原进度。

**首次启用请使用单独的新检查点。** 多文件格式 v2 与单文件格式 v1 彼此拒绝复用。未指定 `--archive-prefix` 时沿用原行为。首次启动从活动文件头开始，不自动导入此前已有的归档。切换模式可能重读当前文件，应保留旧检查点，选定切换边界并核对重复。新格式在同一个私有文件中按顺序保存每个待处理文件的设备号、inode、偏移、摘要和首个历史缺口，无日志正文或路径明文。目录锁、输出后再提交和中断可重放的约定不变。

以下演练从仓库根目录运行。先读一行，追加未消费的第二行，停机期间连续轮转两次，再从同一检查点补读。

```sh
(
  set -eu
  d=$(mktemp -d)
  read_batch() {
    ./opsagent tail --source cri --service orders-api --file "$d/active.log" \
      --checkpoint "$d/reader.cursor" --archive-prefix archive- \
      --outcome-map examples/outcomes/orders-map.json
  }
  sed -n '1p' examples/cri/requests.cri > "$d/active.log"
  read_batch
  sed -n '2p' examples/cri/requests.cri >> "$d/active.log"
  mv "$d/active.log" "$d/archive-1"
  sed -n '3p' examples/cri/requests.cri > "$d/archive-2"
  sed -n '4p' examples/cri/requests.cri > "$d/active.log"
  read_batch
  read_batch
  read_batch
  read_batch
  rm "$d/reader.cursor" "$d/active.log" "$d/archive-1" "$d/archive-2"
  rmdir "$d"
)
```

预期依次读到活动文件第一行、归档尾部第二行、中间归档第三行、新文件第四行，最后一次为空。持续模式加 `--every 5s`，仍受 `--max-batches` 和 `--max-bytes` 限制。追读已知后续文件时，即使当前文件 `more=false` 也能继续下一批。

| 多文件模式的 `reader` 字段 | 含义 |
| --- | --- |
| `file_role` | `archive` 是旧文件，含仍持有句柄的已删除文件。`active` 是当前文件。 |
| `pending_files` | 该批文件之后已知的待处理文件数，零时省略。`backlog_bytes` 只计算该批文件。 |
| `history_gap` | 已观测到历史不完整风险时为 true。成功提交后跨空读与重启保留。false 只表示尚未发现风险。 |
| `gap_reason` | 首次风险原因。`missing_archive` 找不到文件，`archive_sequence` 编号断档或无法确定归档顺序，`truncated` 活动文件截断或边界变化，`archive_changed` 旧文件内容变化，`partial_archive` 旧文件结束时残留不完整行。 |

顶层 `gap=rotated` 表示切换文件，即使旧记录全数补齐也可以出现。`history_gap=true` 时应将跨文件诊断标为证据可能不全，保留归档并按业务序号核对，确认缺口后再选择是否另建检查点开启新的观测区间。不要把历史风险解释成精确漏读条数。

持续进程可通过已打开的文件句柄读完被删除的旧文件。进程退出后该能力随之消失。已释放的文件、原地截断的字节和从未看见且没有归档的中间文件可能无法恢复或识别。当前实现也不能保证读到旧文件确认结束之后才追加的记录。参见[七组同机对比](../../docs/resources/rotation-recovery.md)。

### 检查点与重放

**轮转风险**　`caught_up` 只覆盖当前快照。默认单文件模式换文件后不会自动追读旧尾部，停机期间的中间文件也可能跳过。请保留旧文件并核对缺口。参见 [Linux 七组轮转实测](../../docs/resources/log-rotation.md)。

每批解析和标准输出写入成功后，程序重新检查文件，使用同目录临时文件同步后原子替换检查点。输出后、提交前中断可能造成重复，消费者应能处理重放。进程不确认下游是否已持久化。

单文件模式检查点是 121 字节的私有二进制文件（`0600`）。仅保存版本、设备和 inode、偏移、来源绑定与边界摘要、校验和。绑定包含绝对日志路径、格式、服务、方法、模板和映射文件内容。检查点不保存日志原文或路径明文。每批处理期间会独占检查点父目录的文件锁，并发读取不同来源请各用独立目录。不要共用一个检查点或使用符号链接。检查点本身被删除后程序会当作首次运行。

## English

Build with `go build -o opsagent ./cmd/opsagent` at the repository root or use the unpacked native archive. Run the first command above for a fixed window. Three POSTs match, two on stdout and one on stderr. P95 is 2200 ms. One HTTP 200 hides a business failure. The cancellation is excluded, so one of two decidable requests failed.

Only single-service local CRI exports are supported. In the default mode each line needs an outer RFC3339 timestamp with zone, `stdout` or `stderr`, the complete tag `F` and a JSON object separated by spaces. Use `service`, uppercase `method`, route template `route`, integer `duration_ms` (0 to 86400000), integer `status` and optionally `outcome` or `result_code`. See [business outcomes](../outcomes#english). Filters match exact templates and methods before the UTC half-open window is applied. Validate every line, even outside the window. A partial CRI tag `P`, invalid JSON, duplicate keys or mixed services fail the entire input. Reassemble fragments upstream. Fixed exports must be at most 8 MiB and lines under 16 KiB. Only an explicit absolute P95 threshold triggers a CRI latency signal.

With an explicit `--api-p95-ms`, `diagnose --source cri` also reports how many matching requests took at least that many milliseconds. Both modes use the same filtered window as P95, including requests with unknown business outcomes. In the mixed example, one of two requests meets the 2100 ms threshold. The text shows `1/2 (50.00%)` and JSON includes `"latency_limit":{"threshold_ms":2100,"at_or_above":1,"rate":0.5}`. The rate is a fraction from 0 to 1. Without the flag the summary is omitted.

For [mixed application logs](#混合应用日志--mixed-application-logs), opt into `--cri-request-message request.done --method POST --route /checkout`. The example above yields two matches, four filtered lines, P95 of 2100 ms and two unknown business outcomes. Use this mode only for a trusted single-service file. An explicit `service` must match the configured label. Complete CRI frames and valid timestamps are required even for unrelated text. After trimming whitespace, payloads starting with `{` must be valid JSON objects without duplicate keys. Other text is ignored.

Only an exact top-level `message` selects a request. Use an ASCII identifier of 1–128 letters, digits, dots, underscores or hyphens starting with a letter or digit. Every such request needs uppercase `method`, a slash-prefixed `path`, integer HTTP `status` (100–599) and integer `duration` in milliseconds (0–86400000). Filters match the literal path and method. No template expansion or URI parsing occurs. Never pass identifying paths. Body fields and business codes are ignored and `--outcome-map` is rejected. In this mode `monitor` tracks HTTP and latency only. No matches or a read failure still mean missing evidence. Use a fresh history or cursor when switching modes or markers.

The incremental example runs `tail` four times on Linux or macOS. Expect 2 rows, null, 2 rows, then 1 row with `gap: "rotated"`. Use `--source outcomes` for business JSONL without CRI filters. Each run reads a single batch unless `--every` is set (5s to 24h). Counts cover complete LF-terminated rows in [start_offset, end_offset). Filtered rows advance the cursor. Empty batches give no evidence of recovery. `more` means data beyond the per-batch budget (default 1 MiB, maximum 8 MiB). `partial` leaves an unfinished last line for the next read. A row over budget fails the batch.

With `--every`, both sources support adaptive catch-up. After a successful checkpoint commit, the reader starts another batch immediately if `more` is true and `end_offset > start_offset`. Each batch emits one JSON line. The reader waits for the configured interval after it catches up or reaches the round limit. The default is eight batches including the first. Use `--max-batches` (1–8, requires `--every`) to lower this limit. Set it to 1 to wait after every batch. These limits bound work per round without imposing a hard CPU or memory cap.

The [catch-up example](#持续读取与自适应追平) uses a fresh checkpoint and 200 bytes per batch. It emits two one-row summaries, waits five seconds, then emits two more. Press Ctrl+C to stop.

Both sources emit a top-level `reader` object even for an empty batch. In the [five-read example](#观察积压与消费延迟), `backlog_bytes` drops from 436 to 282, 137, 0 and 0. It equals `snapshot_bytes - end_offset`, including any unfinished final line. Later appends appear in a subsequent snapshot. The one-based `batch` and `max_batches` describe the current round. The `state` field distinguishes `caught_up`, `partial`, `catching_up` and `batch_limit`. The last state means bytes remain but this round has used its batch allowance.

The reader samples `observed_at` in UTC after parsing and before output. When `lag_status` is `ok`, `lag_ms` and `oldest_lag_ms` measure the ages of the newest and oldest matching events in this batch, rounded down to whole milliseconds. Clock skew and historical replays affect both values. Both are null for `no_match` (the fourth read filters out the GET), `empty` (the fifth read) or `future_timestamp`. The incoming `checkpoint_state` is `new`, `resumed` or `reset`. It cannot confirm the current batch's commit.

See the [Linux rotation tests](../../docs/resources/log-rotation.md#english-summary) for unread tails and skipped files during downtime. Use a separate trusted persistent local directory per concurrent consumer. A nonblocking directory lock protects the private 0600 checkpoint. It stores file identity, offset and digests, with no raw logs or plaintext paths. Changing the source path, service, format, filters or mapping requires a fresh checkpoint. Keep it across restarts. Missing logs or invalid checkpoints fail closed. A missing checkpoint starts from zero. Output precedes atomic checkpoint replacement, so interruption can replay a batch. Rotation or detected truncation resets the offset with a gap warning. The default single-file mode does not drain the old file. A truncate-and-regrow that preserves the last 256 bytes before the cursor can go unnoticed.

### Numbered archive recovery

Opt into multi-file mode using a new checkpoint and `--archive-prefix archive-` for ascending numbers in the active file’s directory. For conventional `app.log.1` (newest) and `app.log.2` (older) use `--archive-prefix app.log. --archive-order desc`. Keep uncompressed numbered files in a trusted directory and stop writing to them after rotation. The reader starts at the active path on first use. The two checkpoint formats are deliberately separate. A fresh checkpoint can replay the active file.

The reader tracks up to 64 pending files including the active one and scans at most 4,096 directory entries. `reader.file_role` is `archive` or `active`. `pending_files` counts known subsequent files and is omitted at zero. A switch can set `gap=rotated` even after full recovery. `reader.history_gap` and the first `gap_reason` persist across successful commits and restarts. A false value cannot rule out unseen generations. If history is incomplete, preserve the files and reconcile with an independent record source. After unlink, recovery depends on a surviving descriptor or a retained archive. Truncated bytes cannot be recovered from the same file. See the [paired Linux measurements](../../docs/resources/rotation-recovery.md#english-summary).

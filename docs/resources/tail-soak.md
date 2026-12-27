# Linux 持续写入与轮转两小时 · Two-hour Linux tail soak

[GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52125041981/job/161178522629) · [受测提交](https://github.com/sky-bai/opsagent/commit/50c0ad283116b59a14aa22adbe22fc9aaeaaaf4f) · [原始采样和逐批区间](tail-soak.json) · [测量脚本](../../scripts/tail_soak.py) · [资源记录](../resources.md)

## 读完了吗？

在 GitHub 托管的 Ubuntu 运行器上，写入器用 7,200.000 秒生成 14,400,000 条合成记录，平均每秒 2,000.00 条。`tail` 跟随 120 次重命名轮转，按序读到 14,400,000 条，其中 213,500 条来自旧文件。核对 2,972 个非空批次，未发现缺失、重复或历史缺口告警。停写后约 351 ms 收到最后一批记录，使用原检查点重启后没有重读。

本次固定使用 `50c0ad283116` 构建带采样探针的 `tail`。结果仅覆盖这个读取器和下述负载。`monitor --cri-follow` 的滚动统计、告警与看板不在本轮测量范围内。

## 前 60 分钟

首小时内收到 1,486 个非空批次，最后一批在 3,597.550 秒返回。此时写入 7,195,000 条，已连续核对至第 7,195,000 条，相差 0 条。这是该批报告时的进度。第 60 分钟没有停写、排空或重启。下表的「首小时」行仅汇总这段时间的资源与延迟，不能作为一次独立的一小时恢复测试。

## 资源与延迟

共采集 1,442 个进程样本。单核平均 CPU 为 **0.53%**，驻留内存中位数 **15.03 MiB**，内核驻留内存高水位 **16.92 MiB**。采样时堆分配最大值为 4.21 MiB。

| 分钟 | 单核 CPU | RSS 中位 MiB | RSS 采样最大 MiB | Go 堆中位 MiB | 文件描述符中位 / 最大 | 协程中位 / 最大 | 批内最新事件年龄 P95 ms | 批内最早事件年龄 P95 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0–15 | 0.52% | 14.83 | 16.12 | 2.24 | 7 / 9 | 4 / 4 | 1,771 | 5,016 |
| 15–30 | 0.53% | 14.84 | 16.12 | 2.46 | 7 / 10 | 4 / 4 | 1,771 | 5,015 |
| 30–45 | 0.53% | 14.89 | 16.07 | 2.59 | 7 / 9 | 4 / 4 | 1,774 | 5,018 |
| 45–60 | 0.53% | 15.03 | 16.15 | 2.45 | 7 / 9 | 4 / 4 | 1,772 | 5,018 |
| 60–75 | 0.53% | 15.04 | 16.30 | 2.53 | 7 / 9 | 4 / 4 | 1,772 | 5,018 |
| 75–90 | 0.54% | 15.05 | 16.28 | 2.57 | 7 / 9 | 4 / 4 | 1,773 | 5,016 |
| 90–105 | 0.53% | 15.10 | 16.12 | 2.57 | 7 / 9 | 4 / 4 | 1,773 | 5,015 |
| 105–120 | 0.52% | 15.17 | 16.64 | 2.57 | 7 / 9 | 4 / 4 | 1,773 | 5,017 |
| 首小时 | 0.53% | 14.89 | 16.15 | 2.47 | 7 / 10 | 4 / 4 | 1,772 | 5,017 |
| 全程含排空 | 0.53% | 15.03 | 16.64 | 2.54 | 7 / 10 | 4 / 4 | 1,772 | 5,017 |

每 15 分钟取最靠近起止边界的进程样本，批次按收到报告的时间分组。全程行包含停写后的排空与确认阶段。批内最新事件年龄最大 4,556 ms，最早事件年龄最大 5,031 ms。文件快照剩余字节的批次最大值为 567,520。

首尾两个 15 分钟区间的 RSS 中位数分别为 14.83 和 15.17 MiB，增加 0.34 MiB。八个区间的 CPU 均在单核 0.52% 到 0.54% 之间。1,442 次采样中有 1,434 次为 7 个文件描述符。除首次采样为 2 个协程外，其余均为 4 个。没有观察到文件描述符或协程随轮转次数持续增长。RSS 的轻微上升是否会延续，还需要更长的独立测量。

[默认一小时工作流与独立结果](tail-soak-hour.md)也提供了较短的验证方式。

## 怎么读这些数字

- 写入器每 50 毫秒追加 100 行合成 CRI 日志，每行 160 字节，连续写入两小时。每 100 行注入一个 HTTP 503 标记。测试只读本地文件，不接入业务系统，不调用模型。
- 单个 `tail` 进程使用 `GOMAXPROCS=2`、`--every 5s`、`--archive-prefix archive-`，每批最多 1 MiB，每轮最多连续读 8 批，轮与轮之间等待 5 秒。写入期间保留所有编号旧文件。首次轮转计划在第 30 秒，此后每分钟一次，等读完活动文件后 0.5 至 2.5 秒再重命名并新建，以避开提交检查点的时刻。
- 每批按文件代次、偏移量和固定行宽还原全局序号区间，要求前后相接。再核对行数、匹配数、首尾时间戳和 503 数量。`archive_rows` 只统计从已重命名文件读到的行。停写并排空后等一次活动文件空读，再正常退出。复用检查点启动一次，要求从末尾恢复且无数据返回。
- CPU 按 Linux `/proc` 中进程用户态和内核态的时钟增量计算，100% 代表占满一个逻辑核。RSS 表示进程驻留内存，区间最大值取采样点，全程高水位另取 `VmHWM`。均不包含 Python 写入器。Go 探针和进程指标约每 5 秒采一次，读取 `/proc` 略晚于 Go 采样。短暂的峰值可能出现在两个采样点之间。探针本身占一个协程和一个文件描述符，常规构建不包含探针。
- `lag_ms` 和 `oldest_lag_ms` 分别是生成报告时本批最新、最早事件的年龄。每个非空批次计一次，P95 按排序后的第 `ceil(0.95 × 批次数)` 项取值。一个轮询周期内可能产生多批。`backlog_bytes` 仅表示该批所在文件快照的未读字节，不能代表所有文件的积压总和。
- 原始 JSON 的 `samples` 和 `batches` 分别按 `sample_columns` 和 `batch_columns` 读取。前者以进程内采样器启动为零点，后者以开始写入为零点，时间为写入器读到报告的时刻。`boundaries` 从 0 开始，每项为该代文件之前已写入的累计行数。`first` 和 `last` 是包含两端的全局行号。

## 覆盖边界

单次合成负载可以发现明显的持续增长和读取遗漏，无法排除低频泄漏或证明生产环境恰好一次交付。本轮只测定长行、顺序编号归档及正常退出后的重启。没有注入写入中途宕机、归档过早删除、磁盘满或原地截断。原地截断仍可能丢失尚未读取的字节，见[七种轮转场景](rotation-recovery.md)。

## 复现

从 [Linux tail soak](https://github.com/sky-bai/opsagent/actions/workflows/tail-soak.yml) 手动运行，或在 Linux 仓库根目录执行以下命令。预留至少 3 GiB 临时空间和构建所需空间。`--seconds 20` 可先做一次短测。

```bash
python3 -B -m unittest discover -s scripts -p test_tail_soak.py
CGO_ENABLED=0 GOWORK=off go build -tags opsagent_soak -mod=readonly \
  -trimpath -buildvcs=false -ldflags='-s -w' -o /tmp/opsagent-soak ./cmd/opsagent
python3 -B scripts/tail_soak.py /tmp/opsagent-soak --seconds 7200 --output /tmp/soak.json
```

[工作流](../../.github/workflows/tail-soak.yml)在成功运行后将环境信息补入 `SOAK_SUMMARY`。按日志顺序分别拼接 `SOAK_SAMPLES` 和 `SOAK_BATCHES` 后的 JSON 数组，即可还原两组样本。[写入与核验脚本](../../scripts/tail_soak.py)退出时清理本轮生成的日志和检查点。

## 首次试跑与判据修正

[首次任务](https://github.com/sky-bai/opsagent/actions/runs/52116715702/job/161151908544)在约 57 分 47 秒中止。旧脚本把来源异常、半行和历史缺口合成一条错误，现有日志无法确定当时具体命中了哪一项。这次数据不计入两小时统计。

通过真实 `tail` 入口单独复现了旧判据的一种误报。先写 47 行和第 48 行的前 96 字节，在 7,616 字节快照上只提交 7,520 字节。补齐到 100 行后，下一批从 7,520 字节恢复，读到余下 53 行。旧脚本在第一批就终止。修正后只允许活动文件存在小于一行的未完成尾部，并要求后续序号连续、停写后全部读完。归档残行、历史缺口、重复和缺失仍会使测试失败。这次改动只涉及测量脚本及测试，没有修改读取器。

## 复现

运行器镜像版本 `20261129.29.1`，内核 `Linux 7.0.0-1018-aws`，可见 4 个逻辑 CPU，工具链 `go version go1.27.5 linux/amd64`、`Python 3.12.3`。工作流见 [Linux tail soak](../../.github/workflows/tail-soak.yml)。在 Linux 的受测源码目录中执行以下命令，临时目录需至少 3 GiB 可用空间。

```sh
work=$(mktemp -d)
go build -tags opsagent_soak -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w' \
  -o "$work/opsagent" ./cmd/opsagent
python3 -B scripts/tail_soak.py "$work/opsagent" --seconds 7200 --output "$work/soak.json"
```

使用 `--seconds 20` 可先检查脚本与采样器。工作流在脚本输出外添加了提交、运行器和任务标识等字段。

## English

A Linux `tail` process followed 120 numbered renames while the writer appended 14,400,000 synthetic records over two hours. The audit found no missing or repeated ranges, including after a clean restart. Mean CPU was 0.53% of one logical core. Median RSS was 15.03 MiB and the kernel high-water mark was 16.92 MiB. The P95 age of the newest event per nonempty batch was 1,772 ms. The writer ran separately. The run covers retained archives and controlled renames. It cannot establish exactly-once delivery across crashes, exclude slow leaks or characterize the rolling monitor.

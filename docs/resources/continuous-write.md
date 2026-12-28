# Linux 持续写入压力测试 · Continuous CRI writes

[运行记录](https://github.com/sky-bai/opsagent/actions/runs/52095384070) · [逐轮原始数据](continuous-write.json) · [实测提交 6036aea](https://github.com/sky-bai/opsagent/tree/6036aea602ef1a60898ca343001f24afc7837b50) · [其他资源测量](../resources.md)

> 这是引入连续追平前的历史记录。新版默认行为及同机重测见[自适应追平对照报告](tail-catchup.md)。

2026-12-27 UTC，GitHub Actions，Linux amd64，每个任务有 4 个可用逻辑核。Go 1.27.5，Python 3.12.3。相对 v0.5.0，仅新增压测脚本、测试和工作流，OpsAgent 产品代码相同。

**每秒 5,000 条、每条 160 字节时，默认每批 1 MiB 会持续积压。** 停写后还要 171.01 秒才能读完。增大到 8 MiB 后，追平用时 0.83 秒，单进程峰值内存从 15.64 MiB 变为 23.76 MiB。每秒 100 和 1,000 条的样本中，默认配置均能读完每轮打开时的文件快照。

## 写入端

| 目标（条/秒） | 实际平均（条/秒） | 写入秒数 | 总行数 | 字节数 | 最晚追加偏差（ms） |
| ---: | ---: | ---: | ---: | ---: | ---: |
| [100](https://github.com/sky-bai/opsagent/actions/runs/52095384070/job/161083649317) | 99.998 | 60.00097 | 6,000 | 960,000 | 248.100 |
| [1,000](https://github.com/sky-bai/opsagent/actions/runs/52095384070/job/161083649644) | 999.989 | 60.00068 | 60,000 | 9,600,000 | 1.801 |
| [5,000](https://github.com/sky-bai/opsagent/actions/runs/52095384070/job/161083649670) | 4,999.953 | 60.00056 | 300,000 | 48,000,000 | 2.016 |

100 条/秒这组最大追加延迟为 248.1 毫秒。写入端按后续的原定时间继续，可能出现短时集中追加。三档速率均为全程平均值。

## 读取端

| 条/秒 | 每批 MiB | 写入期单核 CPU | 峰值 RSS（MiB） | 峰值待确认 | 停写待确认 | `more=true` 轮数 | 追平（秒） |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 1 | 0.050% | 13.93 | 530 | 445 | 0 | 0.5729 |
| 100 | 8 | 0.033% | 14.05 | 530 | 445 | 0 | 0.5696 |
| 1,000 | 1 | 0.433% | 14.70 | 5,050 | 4,750 | 0 | 0.2816 |
| 1,000 | 8 | 0.450% | 14.87 | 5,050 | 4,800 | 0 | 0.2787 |
| 5,000 | 1 | 0.383% | 15.64 | 227,917 | 227,917 | 45 | 171.0133 |
| 5,000 | 8 | 1.233% | 23.76 | 25,750 | 21,500 | 0 | 0.8337 |

三个文件合计 366,000 行。每个文件的两个读取进程均匹配了该文件全部行数，逐批偏移及 503 数量校验通过。六次复用检查点的重启均未重放。轮询相位会影响追平时间，单次测量的毫秒级差异不宜用于比较快慢。

## 为什么高负载下 CPU 低也会落后

每秒 5,000 条会在 5 秒内追加 4,000,000 字节，约 3.81 MiB。默认 1 MiB 每批最多容纳 6,553 条完整记录。即使忽略解析时间，按 5 秒等待计算也只有约 1,311 条/秒。读取进程在等待下一轮时占用的 CPU 很低，同时文件在继续增长。

下面取每个时间点前最近一次已收到的累计匹配数，用来区分正常轮询等待和持续积压。

| 已写入时间 | 已追加 | 1 MiB 累计匹配 | 8 MiB 累计匹配 |
| ---: | ---: | ---: | ---: |
| 15 秒 | 约 75,000 | 13,106 | 50,500 |
| 30 秒 | 约 150,000 | 32,765 | 126,500 |
| 45 秒 | 约 225,000 | 52,424 | 202,500 |
| 60 秒 | 约 300,000 | 72,083 | 278,500 |

**选型建议**

先按实测每秒字节数乘以「5 秒等待 + 每批处理时间」估算每轮新增字节，再给突发写入留余量。若负载接近本次 5,000 条/秒样本，可先用 `--max-bytes 8388608` 验证内存和追平情况。更长的日志会降低每批可读行数。低速样本没有显示出需要统一提高默认值的理由。

## English summary

Two separate OpsAgent readers shared one synthetic append-only file per runner. They used independent checkpoints and waited five seconds after each batch. At 100 and 1,000 rows/s neither reader left unread data in the snapshot it opened. At 5,000 rows/s the default reader had 227,917 unacknowledged rows when writes stopped, compared with 21,500 for the 8 MiB reader. Drain time was 171.01 s and 0.83 s respectively. Peak RSS rose from 15.64 to 23.76 MiB.

Both readers matched every expected batch count, byte range and HTTP 503 count. All six restarts returned empty results. This single 60-second sample per rate covers clean shutdown with one synthetic file. Repeat with representative row sizes and bursts before sizing production readers.

## 测量方法

- 三个 GitHub 托管的 Ubuntu 24.04 任务并行运行，每档一次。每台机器有一个 Python 写入端、两个独立的 `opsagent tail` 进程。两个进程读取同一个文件，使用独立目录和检查点，均设 `GOMAXPROCS=2`。一组省略 `--max-bytes`，另一组设为 `8388608`。两者均在每批处理完成后等待 5 秒，`more=true` 时也会等。
- 从空文件起步，两个进程都完成首次空读后开始写入。按单调时钟每 50 毫秒向同一文件追加 5、50 或 250 条完整记录，持续 60 秒，不等待消费确认。每条 160 字节，包含换行符、固定时间戳、递增序号和虚构的 `POST /checkout` 请求，每百条有一条 HTTP 503。统计的是追加到文件的速度，未逐次强制刷盘。
- **待确认行数**为已写入行数减去已收到结果的累计匹配行数，包括正在处理和等待下一轮的记录。峰值在每次追加后取样。`more` 表示读取当时的文件快照还有剩余数据。近期追加的记录可能要到下一轮才能看到，所以单看停写瞬间的待确认数无法区分正常轮询和持续积压。
- **追平时间**从最后一次写入返回算到收到覆盖最终偏移的报告。程序在输出后才提交检查点，脚本会另等一轮空读，发送 SIGINT，再用同一检查点重启执行一次，确认仍为空。额外空读和重启不计入追平时间。
- **写入期 CPU** 为读取进程在写入期间的用户态与内核态时间之和除以实际写入时长，100% 表示占满一个逻辑核。数据来自 Linux `/proc/<pid>/stat`，计时粒度会影响低负载结果。**峰值 RSS** 取 `/proc/<pid>/status` 的 `VmHWM`，覆盖启动至追平后的空轮，单位换算为 MiB。写入端、编译与重启进程均未计入。JSON 另列写入结束时的峰值和追平阶段 CPU 秒数。
- **完整性**逐批检查起止偏移连续、每批字节预算、行宽、行数、匹配数、503 数量和缺口、半行标志。原始 JSON 中 `polls` 每行依次为相对开始时间（秒）、当时累计写入、累计匹配、`more`。首轮空读和独立重启不在数组内。

## 复现

要复现本次双进程测量，请在[实测版本 6036aea](https://github.com/sky-bai/opsagent/tree/6036aea602ef1a60898ca343001f24afc7837b50) 的源码根目录运行下列命令。当前 [Linux continuous write](https://github.com/sky-bai/opsagent/actions/workflows/continuous-write.yml) 会同时构建两个版本并启动四个进程，详情见[新旧版本对照](tail-catchup.md)。

在 Linux 上复现一档需 Go 和 Python 3。脚本仅使用标准库，在临时目录内生成并清理虚构数据。

```sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
CGO_ENABLED=0 GOWORK=off go build -mod=readonly -trimpath -buildvcs=false \
  -ldflags='-s -w' -o "$work/opsagent" ./cmd/opsagent
python3 scripts/continuous_write.py "$work/opsagent" 5000
```

脚本在平均写入速率偏差达到 2%、单次追加晚到 500 毫秒及以上、停写后 300 秒内未完成确认、计数不符或重启重放时失败。出现积压本身是有效的测量结果。参见[工作流](https://github.com/sky-bai/opsagent/blob/6036aea602ef1a60898ca343001f24afc7837b50/.github/workflows/continuous-write.yml)、[脚本](https://github.com/sky-bai/opsagent/blob/6036aea602ef1a60898ca343001f24afc7837b50/scripts/continuous_write.py)和[校验测试](https://github.com/sky-bai/opsagent/blob/6036aea602ef1a60898ca343001f24afc7837b50/scripts/test_continuous_write.py)。

## 适用范围

本次只测单文件、本地追加、全部命中筛选条件的虚构 CRI 日志。共享文件缓存和 CPU 可能影响两进程表现。每档只有一个 60 秒样本，无法推断长期内存趋势、生产吞吐上限或崩溃时恰好一次交付。未覆盖轮转、截断、超长行、多服务并发、磁盘持久化延迟或模型调用。实际部署应按日志字节速率和轮询耗时复测，并持续观察多轮待确认量和内存余量。

# 自适应日志追平 · Bounded tail catch-up

[GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52106303610) · [完整数据](tail-catchup.json) · [旧版 6344176](https://github.com/sky-bai/opsagent/tree/6344176a4ae9a712ee80138b84b6df4d9f36840b) · [新版 e94f932](https://github.com/sky-bai/opsagent/tree/e94f9322e2c8493ecf3e5ff4568bd5801fb6f2a6) · [使用说明](../../examples/cri#持续读取与自适应追平)

2026-12-27 UTC，Linux amd64，每台 4 个可用逻辑核，Go 1.27.5，Python 3.12.3。**在每秒 5,000 条、默认每批 1 MiB 的同机测试中，停写后的追平时间从 171.42 秒降至 1.18 秒，缩短 99.31%。** 这个百分比只描述此次停写后的等待时间。

## 默认 1 MiB 配置的变化

| 5,000 条/秒，持续 60 秒 | 旧版 | 新版 |
| --- | ---: | ---: |
| 已收到报告的行数（停写时） | 72,083 | 280,500 |
| 待确认行数（停写时） | 227,917 | 19,500 |
| 写入期平均待确认行数 | 114,460.30 | 12,576.13 |
| 写入期平均单核 CPU | 0.367% | 1.517% |
| 读取进程总 CPU（秒） | 0.90 | 0.96 |
| 峰值 RSS（MiB） | 15.65 | 17.86 |
| 最终匹配行数 | 300,000 | 300,000 |

在 5 秒等待期内会新增约 3.81 MiB。默认每批只能读下 6,553 条完整记录，旧版在每批后都等 5 秒。新版仅在仍有数据、偏移前进且检查点已提交时连续读取，每轮最多 8 批。达到上限或追平后恢复等待。每批仍单独输出一条 JSON。省略 `--every` 时仍然只读一批，`--every 5s --max-batches 1` 可恢复旧节奏。

**如何看待资源变化**　新版在写入期间处理了更多日志，平均待确认行数降低 89.0%。旧版把大量处理留到停写后。比较处理相同行数的计算开销时，应同时看总 CPU 秒。两个版本在低速两档都没有出现 `more=true`，没有触发连续读取。

### 第一轮发生了什么

以新版默认配置的前四条报告为例，5.0439 秒时第一批只读到第 6,553 行，随后 68 毫秒内又提交了三份读取结果。第四批已覆盖它打开文件时的完整记录，恢复正常等待。收到第四份报告时又写入了 250 条新记录。

| 报告时间（秒） | 已写入 | 累计匹配 | `more` |
| ---: | ---: | ---: | --- |
| 5.0439 | 25,000 | 6,553 | true |
| 5.0683 | 25,250 | 13,106 | true |
| 5.0902 | 25,250 | 19,659 | true |
| 5.1118 | 25,500 | 25,250 | false |

## 三档对照

| 目标（条/秒） | 实际（条/秒） | 写入秒数 | 总行数 | 最大追加延迟（毫秒） |
| ---: | ---: | ---: | ---: | ---: |
| [100](https://github.com/sky-bai/opsagent/actions/runs/52106303610/job/161118763697) | 99.998 | 60.00103 | 6,000 | 75.273 |
| [1,000](https://github.com/sky-bai/opsagent/actions/runs/52106303610/job/161118763526) | 999.986 | 60.00084 | 60,000 | 2.584 |
| [5,000](https://github.com/sky-bai/opsagent/actions/runs/52106303610/job/161118763226) | 4,999.970 | 60.00036 | 300,000 | 24.347 |

| 条/秒 | 每批 MiB | 版本 | 平均待确认 | 停写待确认 | 追平（秒） | 写入期单核 CPU | 总 CPU 秒 | 峰值 RSS（MiB） |
| ---: | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 1 | 旧 | 252.59 | 475 | 0.2758 | 0.033% | 0.02 | 14.30 |
| 100 | 1 | 新 | 252.59 | 475 | 0.2746 | 0.033% | 0.02 | 13.91 |
| 100 | 8 | 旧 | 253.00 | 475 | 0.2755 | 0.050% | 0.03 | 13.70 |
| 100 | 8 | 新 | 252.59 | 475 | 0.2720 | 0.033% | 0.03 | 13.79 |
| 1,000 | 1 | 旧 | 2,550.96 | 4,700 | 0.3409 | 0.517% | 0.33 | 15.35 |
| 1,000 | 1 | 新 | 2,550.96 | 4,700 | 0.3853 | 0.567% | 0.37 | 15.46 |
| 1,000 | 8 | 旧 | 2,551.00 | 4,700 | 0.3749 | 0.567% | 0.35 | 15.63 |
| 1,000 | 8 | 新 | 2,550.96 | 4,700 | 0.3844 | 0.567% | 0.37 | 15.18 |
| 5,000 | 1 | 旧 | 114,460.30 | 227,917 | 171.4233 | 0.367% | 0.90 | 15.65 |
| 5,000 | 1 | 新 | 12,576.13 | 19,500 | 1.1792 | 1.517% | 0.96 | 17.86 |
| 5,000 | 8 | 旧 | 13,006.04 | 20,250 | 1.0753 | 1.483% | 0.94 | 23.75 |
| 5,000 | 8 | 新 | 13,001.46 | 20,500 | 1.0163 | 1.400% | 0.90 | 23.79 |

三档共写入 366,000 行。12 个进程均通过逐批校验、追平确认和重启验空。8 MiB 对照组在高负载下旧版用时 1.08 秒，新版用时 1.02 秒。每档只有一个样本，避免从小幅时间差推断稳定优势。

## English summary

At 5,000 synthetic 160-byte rows/s for one minute, two builds reading the same file with a 1 MiB batch budget took 171.42 s and 1.18 s to catch up after the writer stopped. Average outstanding rows fell from 114,460.30 to 12,576.13. Peak RSS was 15.65 and 17.86 MiB. Both finished all 300,000 rows. A single sample per rate does not establish a production capacity limit.

With `--every`, the new reader can process up to eight batches per round, committing each checkpoint before continuing. Use `--max-batches 1` to restore one batch per round. All 12 readers passed the offset, count, HTTP 503 and clean restart checks.

## 测法与读数

- 每档只跑一次，三个独立的 GitHub 托管 Ubuntu 24.04 任务并行。每个任务用相同的 Go 工具链、编译参数和 `GOMAXPROCS=2` 启动四个读取进程，共享一个持续追加的文件，每个进程独占一个检查点目录。CPU 与文件缓存可能相互影响。上次[独立压测](continuous-write.md)只有两个进程，本次比较使用本轮重跑的旧版数据。
- 每行 160 字节，固定时间戳的虚构 CRI 请求，全部匹配筛选条件，每百行设置一条 HTTP 503。两个版本每批分别用默认 1 MiB 和显式 8 MiB。所有进程首次空读后开始写入，按单调时钟每 50 毫秒追加一组完整行，持续 60 秒，不强制刷盘。脚本对平均速率偏差和单次追加延迟设有检查。
- **平均待确认**是 1,200 次追加后采样的「已写入行数减已收到报告的累计匹配行数」的算术平均，包含等待轮询及正在处理的行。**停写待确认**只取最后一次追加后的样本。**追平时间**从最后一次追加返回到收到覆盖最终偏移的报告，受轮询时点影响，不等同于单条日志延迟。
- **写入期 CPU** 以单个逻辑核为 100%，从 `/proc/<pid>/stat` 获取进程用户态和内核态时间。**总 CPU 秒**覆盖首次空读后至追平并再次空读，包含等待期间的进程开销，受系统计时粒度影响。**峰值 RSS** 为每个进程从启动至最终空读的 `VmHWM`，包含共享页。编译、写入程序和重启进程均未计入。
- **完整性**逐批验证首尾字节偏移、字节预算、行宽、行数、匹配数、503 计数以及缺口和半行标志。收到最后一批后再等空读，发 SIGINT，使用同一检查点重启验空。空读确认与重启均不计入追平时间。无法由此推断崩溃、轮转、截断时恰好一次交付。
- [原始 JSON](tail-catchup.json) 的 `baseline` 和 `current` 分别为旧版和新版。`polls` 的每行是输出时的相对秒数、写入数、累计匹配数和 `more`。`more=true` 表示单批未读完该轮打开时的文件快照。新版可能立即再读一批，因此不能把这个标志的出现次数直接当作积压持续时间。

## 复现

在 [Linux continuous write](https://github.com/sky-bai/opsagent/actions/workflows/continuous-write.yml) 选择 **Run workflow**。工作流会将所选版本与固定的旧版 `6344176` 放在同一个任务中比较。任务摘要展示汇总，步骤日志里搜索 `OPSAGENT_RESULT` 可获取完整 JSON。手动重跑不会改写这份报告。

要在 Linux 上精确选择这次的两个源码版本，可在已包含这两个提交的仓库根目录运行下列命令。使用 Go 1.27.5、Python 3 和 Bash。示例选择每秒 5,000 条这一档。

```bash
(
  set -eu
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  build_cli() {
    mkdir "$work/$1"
    git archive "$2" | tar -x -C "$work/$1"
    (cd "$work/$1" && CGO_ENABLED=0 GOWORK=off go build -mod=readonly -trimpath \
      -buildvcs=false -ldflags='-s -w' -o "$work/$1/opsagent" ./cmd/opsagent)
  }
  build_cli before 6344176a4ae9a712ee80138b84b6df4d9f36840b
  build_cli after e94f9322e2c8493ecf3e5ff4568bd5801fb6f2a6
  python3 "$work/after/scripts/continuous_write.py" "$work/after/opsagent" \
    5000 --baseline "$work/before/opsagent"
)
```

本次没有测试长时间内存趋势、多服务竞争、不同日志行宽、存储设备饱和或真实业务吞吐。建议在代表性数据上同时看待确认行数趋势、CPU 和 RSS。持续写入量超过每轮的读取能力时，达到 8 批后仍会等待，积压依然可能增长。

# OpsAgent 运行资源记录 · Runtime footprint

[复现脚本](../scripts/measure-resources.py) · [Linux 测量工作流](../.github/workflows/resources.yml) · [业务结果演练](../examples/outcomes)

## 八接口监控 · Eight-route monitor

[连续一小时](resources/monitor-hour.md) · [原始数据](resources/monitor-hour.json) · [升级与回退演练](resources/monitor-upgrade.md)。同一进程监控 8 个接口，新增 720 万条合成请求，单核平均占用 0.9381%，RSS 高水位 18.82 MiB。末尾保留 60 个完整分钟，重启验证通过。

[10 分钟验收](resources/monitor-acceptance.md) · [原始数据](resources/monitor-acceptance.json)。同一份合成日志每秒新增约 2,000 条，8 个接口共用一个读取进程。121 轮报告和看板一致，重启后保留全部 7 次变化。单核平均占用 0.5733%，RSS 高水位 17.14 MiB。下面的 `tail` 测试仅覆盖增量读取，两组工作负载不同。

## Linux 持续写入与轮转 · Sustained writes and rotation

两个独立的 GitHub Actions 任务分别以约每秒 2,000 条的速度写入 160 字节合成记录。按文件代次与批次序号核对，均未发现漏读、重复或重启后重读。结果仅覆盖带采样探针的 `tail`。下表的事件年龄按每个非空批次中最新的一条计算。

| 时长 | 读取条数 | 重命名轮转 | 单核 CPU | RSS 中位 MiB | RSS 高水位 MiB | 最新事件年龄 P95 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| [1 小时报告](resources/tail-soak-hour.md) · [原始数据](resources/tail-soak-hour.json) | 7,200,000 | 60 | 0.48% | 14.75 | 16.17 | 1,771 |
| [2 小时报告](resources/tail-soak.md) · [原始数据](resources/tail-soak.json) | 14,400,000 | 120 | 0.53% | 15.03 | 16.92 | 1,772 |

[Linux tail soak](../.github/workflows/tail-soak.yml) 默认持续写入一小时。手动运行可选两小时。两个任务使用不同提交和运行器，不能直接用差值衡量性能变化。

Each run verified contiguous batches and a clean checkpoint restart with retained archives. These independent runs measure the instrumented reader only. They do not measure multi-route monitoring or imply a guarantee for production workloads.

## 轮转续读同机对照 · Paired rotation recovery

[七组结果与复现步骤](resources/rotation-recovery.md) · [逐批 JSON](resources/rotation-recovery.json) · [GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52114645683)

启用 `--archive-prefix` 后，重命名、删除重建、带积压轮转与停机轮转四组从有缺失变为全部读完。两组对照仍完整。原地截断组仍缺 81,500 条，历史缺口警告保留至重启之后。

With archive recovery enabled, six workloads reached full coverage. The truncation run still missed rows and retained a warning across restart.

## 单文件轮转历史基线 · Original rotation baseline

[七组结果与复现步骤](resources/log-rotation.md) · [逐批数据与缺失序号](resources/log-rotation.json) · [GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52111167019)

持续写入时重命名 6 次，本次 300,000 条中有 78,000 条未进入汇总。停止写入并追平后再重命名的对照组完整。两组均识别到 6 次轮转。切换文件后，即使当前积压为零，也需要单独核对旧文件末尾。

The reader can reach the end of the new file while leaving unread rows behind in older files. Five of seven workloads showed gaps in coverage. No duplicate rows were observed.

## 自适应日志追平 · Bounded tail catch-up

[同机对比与复现步骤](resources/tail-catchup.md) · [逐批 JSON](resources/tail-catchup.json) · [GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52106303610) · [参数说明](../examples/cri#持续读取与自适应追平)

新版 `tail --every 5s` 默认在有积压时每轮连续读取最多 8 批。每秒 5,000 行、每行 160 字节、每批 1 MiB 的 60 秒实测中，停写后追平用时从 171.42 秒降至 1.18 秒。平均待确认行数减少 89.0%，峰值 RSS 由 15.65 增至 17.86 MiB，总 CPU 时间从 0.90 增至 0.96 秒。旧版在同一台机器上重新测量。

With a 1 MiB batch budget at 5,000 rows/s, post-write drain time fell from 171.42 s to 1.18 s. Peak RSS rose by 2.21 MiB. All 12 readers passed the coverage and clean restart checks. Use `--max-batches 1` with `--every` for the older pacing.

## 追平优化前的 Linux 持续写入 · Historical baseline

[压测报告与复现步骤](resources/continuous-write.md) · [逐轮 JSON](resources/continuous-write.json) · [GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52095384070)

每档持续写入 60 秒，每条 160 字节。默认每批 1 MiB 在 100 和 1,000 条/秒下能读完每轮快照。在 5,000 条/秒下，停写后 171.01 秒追平，改为 8 MiB 后用时 0.83 秒，峰值 RSS 从 15.64 增至 23.76 MiB。所有进程最终行数一致，复用检查点重启均未重放。

For 5,000 synthetic 160-byte rows/s with a five-second wait between batches, the 1 MiB reader took 171.01 s to catch up after writes stopped. The 8 MiB reader took 0.83 s and peaked at 23.76 MiB RSS. Each rate was sampled once for 60 s. These observations apply to this workload only.

## 基础测量范围 · Offline baseline

2026-12-26，v0.5.0 开发版，测量[源码 b04ec5b](https://github.com/sky-bai/opsagent/tree/b04ec5bf9aefda04a6e5102d4de2dbf150af79e8)。测量已编译的 OpsAgent 子进程。单次任务含启动、读取、解析和输出，每组预热 1 次后独立运行 5 次，取中位数。监控每组启动 1 个进程，首次立即检查，每轮结束后等 5 秒，第 4 轮输出后发送 SIGINT 并等待退出，共有 3 段等待。

- **耗时**为从启动子进程到回收的墙钟时间。**CPU 时间**为进程用户态和内核态时间之和。监控的平均单核占用 = CPU 时间 ÷ 墙钟时间 × 100%，包含轮次间等待。瞬时峰值可能更高。
- **内存**为每次进程生命周期内的峰值常驻集（RSS）。macOS 用 `wait4` 读取字节数。Linux 用 GNU time 的 `%M` 读取 KiB，避免把 Python 启动器的内存高水位算进轻负载结果。两者统一换算成 MiB。它包含常驻代码和共享页，与 Go 堆、平均内存和容器的内存限额口径不同。
- 固定输入都是成功事件，每行 84 字节。单次分析自动决定窗口，监控使用 5 分钟固定窗口，每轮重读同一份 840,000 字节的虚构文件。四轮共解析 40,000 行，只有 10,000 行输入。脚本校验每轮计数和退出状态。
- 无模型请求、通知、业务服务器、数据库、磁盘历史或面板。日志生成、编译、Python 父进程开销不计入表格。Linux 的 CPU 与墙钟时间包含启动 GNU time 的少量开销。短时样本不代表持续运行的上限。上线前应按实际服务数、文件大小、采集间隔和启用的模块另做长时间观测。

## macOS arm64

Apple M1，macOS 15.1，Go 1.27.5，Python 3.10.10。原生程序 9,158,642 字节。查看[原始统计](resources/darwin-arm64.json)中的中位数、最小值和最大值。

| 单次命令 | 耗时中位数（ms） | CPU 时间中位数（ms） | 峰值 RSS 中位数（MiB） | 峰值 RSS 范围（MiB） |
| --- | ---: | ---: | ---: | ---: |
| 内置 slow 快照 | 14.04 | 11.60 | 11.31 | 11.17–11.44 |
| 业务结果 1,000 行 | 15.62 | 13.57 | 12.36 | 12.25–12.56 |
| 业务结果 10,000 行 | 30.93 | 30.39 | 17.08 | 16.94–17.77 |

| 监控场景 | 轮次 | 总耗时（s） | CPU 总时间（ms） | 平均单核占用 | 峰值 RSS（MiB） |
| --- | ---: | ---: | ---: | ---: | ---: |
| 内置演示 | 4 | 15.02 | 14.56 | 0.10% | 11.31 |
| 每轮读取 10,000 行 | 4 | 15.22 | 112.61 | 0.74% | 16.44 |

## Linux amd64

[GitHub Actions 实测](https://github.com/sky-bai/opsagent/actions/runs/51926360326)，Ubuntu 24.04 临时运行器，4 个可用逻辑 CPU，Go 1.27.5，Python 3.12.3。原生程序 9,760,928 字节。查看[原始统计](resources/linux-amd64.json)。两台机器的操作系统、硬件和计量方式不同，结果分别用作各自环境的参考。

| 单次命令 | 耗时中位数（ms） | CPU 时间中位数（ms） | 峰值 RSS 中位数（MiB） | 峰值 RSS 范围（MiB） |
| --- | ---: | ---: | ---: | ---: |
| 内置 slow 快照 | 3.29 | 3.87 | 9.37 | 8.99–9.37 |
| 业务结果 1,000 行 | 4.88 | 5.45 | 10.62 | 10.43–10.74 |
| 业务结果 10,000 行 | 20.00 | 25.73 | 14.68 | 14.12–14.87 |

| 监控场景 | 轮次 | 总耗时（s） | CPU 总时间（ms） | 平均单核占用 | 峰值 RSS（MiB） |
| --- | ---: | ---: | ---: | ---: | ---: |
| 内置演示 | 4 | 15.01 | 5.33 | 0.04% | 9.49 |
| 每轮读取 10,000 行 | 4 | 15.06 | 76.46 | 0.51% | 14.46 |

## CRI 增量读取 · Incremental reads

2026-12-26，用[源码 1268bb7](https://github.com/sky-bai/opsagent/tree/1268bb74d4035301c0c4c314cf5dc4d7a50201a8)测量 [`tail --source cri`](../examples/cri)。每个平台运行一个进程，首轮读取 10,000 行，随后三轮各追加 100 行。共 10,300 行，每行 139 字节，最终偏移 1,431,700。每批预算 4 MiB。脚本逐轮校验计数、首尾偏移、完整性和缺口标志。计时从子进程启动到退出，包含三次各 5 秒的等待。第 4 轮输出后立即发送 SIGINT，未要求最后一次检查点已经落盘。

| 环境与原始数据 | 总耗时（秒） | CPU 总时间（毫秒） | 平均单核占用 | 峰值 RSS（MiB） |
| --- | ---: | ---: | ---: | ---: |
| [macOS arm64](resources/cri-darwin-arm64.json) | 15.13 | 76.14 | 0.50% | 17.58 |
| [Linux amd64](resources/cri-linux-amd64.json) | 15.04 | 38.16 | 0.25% | 14.59 |

两端都使用 Go 1.27.5。Apple M1 使用 macOS 15.1、Python 3.10.10，程序 9,261,762 字节。[GitHub Linux 运行记录](https://github.com/sky-bai/opsagent/actions/runs/51928921528)使用 Ubuntu 24.04、4 个逻辑 CPU、Python 3.12.3，程序 9,879,712 字节。每次只处理新增完整行，检查点保存在临时目录。与上方固定窗口的输入格式、行数和统计逻辑均有差异，不能据此计算加速比。

The `tail_cri` sample starts with 10,000 synthetic CRI rows and appends 100 before each of three more polls. Peak RSS covers one process. Average single-core CPU includes three five-second waits. This short run measures process cost including local checkpoint handling. It does not estimate sustained throughput or verify the final checkpoint after SIGINT.

## 模型排序的本地处理开销 · Mock ranking

2026-12-26，在 [b6c1bb7](https://github.com/sky-bai/opsagent/tree/b6c1bb6fb81bf7a9ff04303d38aa2573e38914ba) 上对三家提供方使用固定的模拟响应。每次处理一条已生成的告警，创建独立预算，筛选指标，构造请求，解析回答并校验引用。Go 1.27.5，`GOMAXPROCS=2`，每项取 3 次测量的中位数。[原始值](resources/monitor-ranking.json) · [Linux 运行记录](https://github.com/sky-bai/opsagent/actions/runs/51931101532)

| 平台 | 模拟提供方 | 每次耗时（微秒） | 每次分配（字节） | 分配次数 |
| --- | --- | ---: | ---: | ---: |
| darwin-arm64 | deepseek | 24.683 | 15437 | 183 |
| darwin-arm64 | openai | 28.734 | 19185 | 215 |
| darwin-arm64 | ollama-cloud | 21.253 | 14854 | 170 |
| linux-amd64 | deepseek | 24.017 | 15433 | 183 |
| linux-amd64 | openai | 29.845 | 19178 | 215 |
| linux-amd64 | ollama-cloud | 22.744 | 14850 | 170 |

```sh
CGO_ENABLED=0 GOMAXPROCS=2 go test -mod=readonly ./internal/app -run '^$'   -bench '^BenchmarkMonitorRank$' -benchmem -benchtime=1s -count=3
```

这里的每次分配量只统计 Go 基准中的分配，无法代表进程峰值 RSS。计时不含网络、模型推理或采集。Ollama Cloud 样本使用当时未锁版本、关闭思考的请求。实际云端用量见[两轮虚构告警实测](monitor-ai.md)。

These medians describe local processing with mock replies. Allocation volume differs from resident memory. The benchmark excludes network latency, inference and collection.

## 重复告警与云端用量 · Repeated alerts

2026-12-27 在 Apple M1、macOS 15.1 上，用 Go 1.27.5 构建[源码 29b15d9](https://github.com/sky-bai/opsagent/tree/29b15d9810d8635fa3c9334445e42d104606ab16)。两个独立进程并行运行，各检查 14 轮。每轮均为 `alert`，只有第一轮 `changed=true`。[逐轮数据](resources/monitor-repeat.json)包含每次输出时的累计用量，**不要跨轮相加**。

| 模式 | 首次输出 | 运行时长 | CPU 总时间 | 平均单核占用 | 峰值 RSS | 请求次数 | 总 Token |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 仅规则 | 0.036 s | 65.422 s | 33.217 ms | 0.0508% | 11.984 MiB | 0 | 0 |
| Ollama Cloud Max | 3.282 s | 68.325 s | 46.120 ms | 0.0675% | 15.719 MiB | 1 | 675 |

云端组调用 `deepseek-v4.1-flash:1214`，首轮选中消费失败方向，输入 307、输出 368 Token。后 13 轮均为 `skipped`，没有出现 `budget`，未知用量请求数为零。首末输出间隔 65.031 秒，跨过一分钟冷却期后，相同告警仍未追加请求。进程另设一次请求上限。重启、更多实例或新的告警变化都会影响用量，详见[触发条件和预算](monitor-ai.md)。

### 测量方法 · Method

- 两组各使用独立的虚构 JSONL 文件。每条事件的 `time` 为启动前约 100 秒的 UTC 时间，`service` 为 `orders-api`，依次写入 20 条 `consumer_error`、1 条 `pool_timeout`、1 条 `upstream_error`，事件类型字段为 `event`。运行中不追加数据，未设置通知或磁盘历史。
- 共用参数为 `monitor --live --service orders-api --app-log "$file" --window 5m --every 5s --cooldown 1m`。云端组增加 `--ai --ai-provider ollama-cloud --ai-thinking max --ai-budget 1 --ai-max-output-tokens 4096`。云端调用可能产生费用。下方基础测量脚本不会执行这一组。
- 从启动前计时，读取第 14 条输出后发送 SIGINT，等待正常退出。用 `wait4` 统计子进程用户态和内核态 CPU 时间之和、峰值常驻内存。单核占用为 CPU 时间除以包含等待的运行时长。逐轮 RSS 由 `ps` 在收到输出后采样，可能低于峰值。首次输出包含启动、读取和云端组的网络往返。
- 每种模式仅测一次。短时小文件测试无法预测持续写入时的资源上限、生产告警率或月度费用。

One cloud request used 307 input and 368 output tokens. All 13 subsequent checks skipped ranking, including the check after the one-minute cooldown. The process also had a one-request cap. Read the final cumulative counters once. These two short runs used fixed synthetic files. The offline script below makes no cloud calls.

## 复现 · Reproduce

在源码根目录使用 Go 和 Python 3.8+，脚本支持 macOS 与 Linux，Linux 需要安装 GNU time（`/usr/bin/time`）。首次获取构建依赖可能需要网络。请用预先构建的程序，以免把 Go 编译器开销算入诊断。

```sh
mkdir -p bin
CGO_ENABLED=0 GOWORK=off go build -mod=readonly -trimpath -buildvcs=false \
  -ldflags='-s -w' -o bin/opsagent ./cmd/opsagent
python3 scripts/measure-resources.py "$PWD/bin/opsagent"
```

也可在 GitHub Actions 手动运行 **Runtime resource sample**。工作流在临时 Linux 运行器上构建程序，将版本、文件大小和 JSON 结果写入本次运行摘要。仅修改测量脚本或对应工作流的 PR 会自动触发这项额外检查。

The macOS and Linux baseline tables show a short synthetic sample, with no application servers, models, notifications, dashboard or on-disk history. The three one-shot rows show median wall time, median user plus system CPU time and median peak resident memory (MiB) with its range, after one warm-up and five measured runs. The monitor rows show four rounds in one process, three five-second waits, total CPU time, average utilization of one core including waits and peak RSS. Each fixed-window monitor round rereads the same 10,000 records. Exclude build time and the Python driver. Recheck with representative traffic before sizing a deployment.

# 八接口持续监控验收 · Eight-route acceptance

[Actions run 52142118142](https://github.com/sky-bai/opsagent/actions/runs/52142118142) · [Tested revision a627f5a](https://github.com/sky-bai/opsagent/commit/a627f5a65268be9b64008a6e34cc16305cda462e) · [Raw data](monitor-acceptance.json) · [Workflow](../../.github/workflows/monitor-acceptance.yml)

## 一条日志流能否分别判断八个接口？

一次 Linux 实测中，单个 `monitor --live --cri-follow` 进程处理了 100 条预置请求和 1,200,000 条新增请求。121 轮报告逐轮核对了 8 个接口的统计和状态、本机看板、分钟趋势。停止后重启，检查点、7 条事件与 11 个分钟点通过校验。预置分钟用于在启动时提供已闭合的窗口。

| 完整分钟结束点 | 接口 | 观察到的变化 |
| ---: | --- | --- |
| 0 | lookup | 单分钟只有一条慢请求，滚动样本始终少于 10，证据不足 |
| 2、8 | checkout | P95 达到阈值后告警，慢请求移出五分钟窗口后恢复 |
| 3、9 | pay | 5xx 占比触发告警，错误移出窗口后恢复 |
| 4、5 | search | 其他接口有流量，目标接口空闲，随后恢复 |

重启时 `--once` 的退出码为 1。低流量接口仍然证据不足，符合预期。另启只读看板复核已保存的趋势和事件，排除只在原进程内可见的情况。

## 资源 · Monitor process only

| 指标 / Metric | 本次结果 / Result |
| --- | ---: |
| 单个逻辑核平均占用 / CPU, one core | 0.5733% |
| 常驻内存中位数 / Median RSS | 15.88 MiB |
| 常驻内存高水位 / RSS high-water mark | 17.14 MiB |
| 采样堆最大值 / Max sampled Go heap | 2.88 MiB |
| 文件描述符 / goroutine 采样最大值 | 10 / 5 |
| 历史库采样最大值 / Max sampled history | 256 KiB |
| 每轮返回时最大的快照积压 / Max reported snapshot backlog | 0 B |

GitHub 托管 Ubuntu 24.04，Linux amd64，4 个逻辑核，Go 1.27.5，`GOMAXPROCS=2`。采样探针通过 `opsagent_soak` 构建标签启用，包括额外的文件描述符和采样协程。CPU 以首末采样的进程时钟差计算，共 121 个采样点，不含 Python 写入与校验进程。快照积压为零表示各轮读到了该轮快照末尾，轮询间仍会有新写入。这里只覆盖单次合成负载，不代表吞吐上限或其他主机的容量。

## Reproduction

Use [the workflow](../../.github/workflows/monitor-acceptance.yml) or run these commands at the repository root on Linux with Go 1.27.5, Python 3.12 and a writable temporary directory.

```sh
python3 -B -m unittest discover -s scripts -p 'test_monitor_*.py'
work=$(mktemp -d)
CGO_ENABLED=0 GOWORK=off go build -tags opsagent_soak -mod=readonly \
  -trimpath -buildvcs=false -ldflags='-s -w' -o "$work/opsagent-accept" ./cmd/opsagent
python3 -B scripts/monitor_acceptance.py "$work/opsagent-accept" --output "$work/acceptance.json"
```

The [writer](../../scripts/monitor_fixture.py) appends 100 synthetic 160-byte rows every 50 ms for 600 seconds. The five-minute window uses a 1,500 ms P95 limit and a ten-request minimum. The [oracle](../../scripts/monitor_oracle.py) independently constructs the expected populations. Every five seconds the [driver](../../scripts/monitor_acceptance.py) checks each route against those expectations and compares the CLI to the loopback dashboard. All 121 reports passed. The final 88 route-minute rows sum to 1,200,100 requests. Counts and distributions are checked in aggregate, without a per-request identity ledger. No notifications, model calls, rotations or browser rendering are part of this run.

The JSON lists column names for the sample and round arrays. CPU is expressed as a percentage of one logical core. Memory includes the in-process probe. Zero reported snapshot backlog does not bound latency between polls. See [rotation testing](rotation-recovery.md) for a different workload.

## 延长验证时间 · Longer runs

[手动运行工作流](https://github.com/sky-bai/opsagent/actions/workflows/monitor-acceptance.yml)默认 60 分钟，可选 10 或 120 分钟。修改测试脚本的拉取请求仍只跑 10 分钟。在 Linux 上也可为上面的 Python 命令添加 `--minutes 60` 或 `--minutes 120`。两小时需要约 2.3 GB 的合成日志空间，另需预留检查点和采样空间。

The manual workflow defaults to 60 minutes. Choose 120 minutes to observe a full hour after the chart first reaches capacity. Pull requests that change this harness run for 10 minutes. The same monitor and history stay open between cycles. Only the initial cycle receives a seed. Every ten minutes the writer repeats the traffic pattern, with new UTC timestamps. The oracle carries the five-minute window across cycle boundaries and checks which 60 points remain. With only complete snapshots, expect 37 route transitions at one hour and 73 at two hours. Only the final retained trend is included in the output alongside all samples, rounds and transitions.

## 写入中的半行 · Partial active records

当前源码还会在已有延迟告警时再次分段写入，核对没有重复告警或虚假恢复。[八接口回归测试](../../internal/app/stream_endurance_test.go)验证重启、短暂半行和新增的 503，[共享通知测试](../../internal/app/monitor_partial_test.go)覆盖持续半行、通知失败、切换渠道、冷却和历史缺口。

[一次未完成的两小时任务](https://github.com/sky-bai/opsagent/actions/runs/52144380852)在第 47 分钟读到 `partial` 后退出。验收脚本要求每轮都有完整样本，忽略了文件末行可能还没有换行符。该轮没有完成重启校验，也没有完整的资源汇总。

修订后的脚本先在独立目录写入 50 行和下一行的 96 字节，然后补齐剩余数据。校验重启后恰好统计 100 行，以及再次读取不会重复计数。该探针不计入持续写入的时间和请求数。

During the measured run, a partial report must show 1–159 pending bytes on all eight routes, no complete sample, no gap, no alert and an incomplete trend point. The next poll must reconcile all counts and the trend. Two consecutive partial reports, a missing completed minute, a false recovery or a changed journal fail the test. These strict timing limits apply to this writer. On `main` after v0.7.0 a single partial poll must leave the incident journal unchanged. The next complete poll is checked against the last fully verified business state. The probe also repeats the split with a latency alert already open. Prolonged fragments are tested separately in Go. `partial_rounds` lists zero-based indexes into `rounds`. Each journal entry may contain several route transitions.

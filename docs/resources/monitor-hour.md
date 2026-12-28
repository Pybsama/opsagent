# 八接口连续一小时 · Eight routes for one hour

[Linux 运行记录](https://github.com/sky-bai/opsagent/actions/runs/52152320089) · [60 分钟原始数据](monitor-hour.json) · [10 分钟复测](https://github.com/sky-bai/opsagent/actions/runs/52152297971) · [10 分钟原始数据](monitor-recheck.json) · [被测提交](https://github.com/sky-bai/opsagent/commit/9a8ad7fc96e96065e3085560026b9aabdcb04bc9)

## 结论和范围

同一个监控进程连续运行 60 分钟。预置 100 条请求，再以每秒约 2,000 条的节奏写入 7,200,000 条 160 字节的合成日志。8 个接口共用一个增量读取位置，分别计算五分钟窗口。716 轮检查全部对照预期值与本机看板。最后 60 个完整分钟保留 480 个接口分钟值，合计 7,200,000 个请求。预置分钟已移出趋势。关闭进程后用同一个历史库重启，读取位置、事件和趋势通过校验。

本次在 GitHub 托管的 Ubuntu 24.04 上运行，Linux 7.0.0-1020-azure，4 个逻辑核，Go 1.27.5 linux/amd64，Python 3.12.3，`GOMAXPROCS=2`。生产代码与 [v0.7.0](https://github.com/sky-bai/opsagent/releases/tag/v0.7.0) 相同，测试构建额外启用 `opsagent_soak` 进程内采样。未启用模型和外部通知，没有向真实服务发送请求。

## 进程资源

| 指标 | 一小时实测 |
| --- | ---: |
| 进程采样点 | 721 |
| CPU 平均占一个逻辑核 | 0.9381% |
| RSS 中位数 | 16.46 MiB |
| RSS 高水位 | 18.82 MiB |
| Go 堆对象采样最大值 | 4.25 MiB |
| 文件描述符 / goroutine 采样最大值 | 10 / 7 |
| 历史库文件采样最大值 | 1024 KiB |
| 报告内快照最大剩余字节 / 最终剩余字节 | 128 / 0 |
| 接口状态变化数 | 53 |

| 分钟 | 单核 CPU | RSS 中位 MiB | RSS 采样最大 MiB | 堆采样最大 MiB | 段末历史库 KiB |
| --- | ---: | ---: | ---: | ---: | ---: |
| 0–15 | 0.863% | 15.91 | 16.68 | 3.71 | 256 |
| 15–30 | 0.914% | 16.33 | 16.97 | 2.83 | 512 |
| 30–45 | 0.954% | 16.55 | 17.61 | 3.99 | 512 |
| 45–60 | 1.020% | 16.89 | 18.06 | 4.25 | 1024 |

分段以最接近各边界的采样点计算，相邻段共用端点。CPU 为用户态和内核态累计时钟增量除以经过时间。RSS 高水位来自 Linux `VmHWM`，与每五秒采样一次的最大 RSS 可能不同。历史库大小包含数据库预分配空间。额外采样协程和文件描述符计入监控进程，写入和校验进程不计入。快照剩余字节只反映各轮读取时的文件末尾，无法代表轮询之间的最大积压或单请求消费延迟。

## 为什么另做一次半行校验

> 本页保留当时的实测结果。后续的[半行防抖](../cri-follow.md#多接口遇到未写完的末行)改变了短暂半行的处理方式。下方 53 次变化属于旧版。按本文末尾命令运行当前 Go 回归测试时，一轮半行不应触发通知。

[最初的两小时任务](https://github.com/sky-bai/opsagent/actions/runs/52144380852)在第 47 分钟遇到 `partial`，原脚本强制读取完整样本后退出。该轮未通过，也没有并入一小时数据。[修订后的验收](https://github.com/sky-bai/opsagent/pull/101)在正式计时前，先用单独的临时文件写入 50 行和第 51 行的 96 字节。校验 8 个接口都报告证据不足，补齐后精确统计 100 行，再重启不重复计数。持续写入阶段也实际遇到一次半行。

### 53 次接口变化怎样解读

- 工作负载设计了 37 次接口变化。另有 16 次来自同一次共享日志的短暂中断。不能按 53 次故障或 53 次外部通知解读。
- 运行到 43 分 34.60 秒，`rounds[519]` 显示末尾还有 128 字节。8 个接口同时进入证据不足。5.05 秒后 `rounds[520]` 剩余 0 字节，完成同一分钟的校验。5 个接口恢复，2 个仍满足告警条件，低流量接口因样本少继续显示证据不足。
- 如果接入群通知，建议用模拟通知渠道先验证短暂中断是否产生重复提醒。本次禁用了真实通知，无法据此推算投递次数。历史库仍在增长，末段 RSS 中位数比首段高约 0.98 MiB，尚不能判断长时间运行是否趋于稳定。

另有[当时的离线回归测试](https://github.com/sky-bai/opsagent/blob/2b661fdf7f0c7d82e300093010edcbe9362f0823/internal/app/stream_endurance_test.go)使用临时日志、真实历史库和模拟时间，跨 UTC 午夜生成 120 个分钟、4,320 条请求，第 61 分钟留下未完成行。重启后确认半行状态还在，补齐后同一分钟恢复，最终再次重启仅保留第 61 至 120 分钟。这项离线测试的 8 个接口在中断前都正常。模拟发送器记录到 8 次证据不足提醒和 8 次恢复提醒，未连接真实通知渠道。模拟时间用于验证状态和历史保留，持续运行实测时长仍为一小时。

## Reproduction

Use the [manual workflow](https://github.com/sky-bai/opsagent/actions/workflows/monitor-acceptance.yml) and select 60 minutes, or follow the [Linux instructions](monitor-acceptance.md#reproduction) with `--minutes 60`. Input repeats a ten-minute pattern six times, including slow requests, HTTP 503 responses, an idle route and a low-volume route. The seed is written once. Each cycle shares the same process, five-minute window and checkpoint. No rotation is included. An active record was incomplete at 2,614.60 seconds and reconciled 5.05 seconds later. The two reports account for 16 of the 53 route changes. Notifications were disabled. The earlier 120-minute attempt failed at minute 47. The successful one-hour run and the simulated 120-minute regression are separate results.

Run these offline checks at the repository root. They recompute the resource summary and the expected final chart from the archived data, then test eviction and restart with simulated timestamps.

```sh
PYTHONPATH=scripts python3 -B - <<'PYTHON'
import json
from pathlib import Path
from monitor_acceptance import summarize
from monitor_oracle import check_trend
for name in ("monitor-recheck", "monitor-hour"):
    d = json.loads(Path("docs/resources", name + ".json").read_text())
    assert summarize(d["samples"], d["rounds"], d["clock_ticks"]) == d["runtime"]
    check_trend(d["cri_trend"], d["start_epoch"], d["seconds"] // 60)
    assert d["restart_verified"] and d["fragment_probe_verified"]
    assert d["rounds"][-1][2:] == [0, 0]
    counts = sum(row["matched"] for p in d["cri_trend"] for row in p["routes"])
    assert counts == d["written"] + (d["seed"] if d["seconds"] < 3600 else 0)
    print(name, d["written"], "new rows verified")
PYTHON
go test -count=1 -run '^TestCRIEightRouteTrendRetentionAcrossRestart$' ./internal/app
```

# 接口诊断面板与离线升级演练

[English](#english) · [接口发现](discovery.md) · [交集与优先级](review-quality.md)

## 查看一次告警

在[接口发现命令](discovery.md)中加入 `--discovery-rca`，指定**新的** `--history` 文件。使用 `--dashboard 8787` 查看本机页面。若监控已经停止，也可用 `opsagent dashboard --history ./rca.db --port 8787` 打开对应历史库。不要用两个进程同时打开正在写入的文件。

1. 在最新窗口或历史事件里确认 UTC 起止时间、请求数和阈值。展开异常或观察接口下的「排查证据」。旧报告没有这个入口时仍可查看原有汇总。
2. 对照整窗交集与样本。交集行使用其自身的耗时阈值。交集为零说明没有观察到重合，缺失则表示无法计算。每窗最多 8 个接口保留诊断，每个最多 3 条样本。缺少关联不代表没有错误，调用与等待也不能直接相加。
3. 先读观察和只读核查建议，再看证据缺口。若已另行启用模型并通过校验，才显示首选、备选与规则对照。优先级有分歧时先检查慢请求和业务失败是否同一批。根因仍待调用链等证据确认。
4. 模型不可用时保留规则告警。通知先于模型复核，只包含服务标签、状态、时间、匿名接口 ID 和聚合信号。请使用非敏感服务标签。模板、样本、关联事件、模型内容与证据明细留在本机。告警集合未变不会因复核而重复发送，数据不全不能解除告警。

## 运行离线验收

在完整 Git 仓库根目录运行，需 Go 1.22 或以上版本、Node.js、Python 3、Linux 或 macOS。预先准备好依赖及 v0.8.0 标签。测试自行生成虚构数据，VictoriaLogs 使用回环测试服务，模型和通知使用替身，不需要密钥。

```bash
set -eu
work=$(mktemp -d)
go build -mod=readonly -o "$work/current" ./cmd/opsagent
node --test internal/dashboard/stream.test.js
go test -mod=readonly -count=1 -run 'TestDiscovery|TestVictoria' ./internal/app
python3 scripts/check-discovery.py "$work/current"
python3 scripts/check-discovery.py "$work/current" --rca
mkdir "$work/old"
git archive v0.8.0 | tar -x -C "$work/old"
(cd "$work/old" && go build -mod=readonly -o "$work/v080" ./cmd/opsagent)
python3 scripts/check-discovery.py "$work/current" --previous "$work/v080"
```

- CRI 检查同一文件的六个接口，预期 3 个告警、1 个观察接口。新进程复用历史时不应产生新告警。开启诊断后检查样本字段、引用范围、根因未知和建议，两个模式分别使用全新历史库。
- `TestDiscoveryReviewLifecycle` 模拟一次缺乏依据的 MySQL 推断。首次和一次纠正都被拒绝，尝试次数为 2，剩余额度为 0。重启命中缓存，随后经历一次 503、一次低样本和一次正常窗口。合计 4 次日志查询、1 次告警和 1 次恢复，模型预算按进程计算。
- 升级脚本使用旧版建立历史，候选版按原参数继续，验证误开诊断会被拒绝，最后用旧版重新打开原库。实际切换前先停止写入并备份。启用诊断请另建历史库，回退时恢复旧命令与旧库。此测试不覆盖将诊断历史降级到旧格式。

### 资源口径

在两个新 Python 进程中分别执行普通与 `--rca` 检查。`child_cpu_ms` 为两次 CLI 运行的用户态加内核态 CPU 时间，`peak_child_rss_bytes` 为系统报告的子进程峰值常驻内存，`history_bytes` 为每次退出后的文件字节数。跨窗口重试时请重新测量。以下是 macOS arm64、Go 1.27.3 的单次本地记录，包含进程启动，不衡量长期增长或生产吞吐。

| 模式 / Mode | CPU ms | Peak RSS bytes | History bytes, first → replay |
| --- | ---: | ---: | ---: |
| 普通 / Plain | 22.999 | 13,959,168 | 131,072 → 131,072 |
| 本地诊断 / Local RCA | 22.968 | 15,810,560 | 131,072 → 131,072 |

## English

Add `--discovery-rca` to a [discovery command](discovery.md#english) with a **fresh** history file and `--dashboard 8787`. Open the loopback page. Expand the evidence under an alert or watch route in the latest window or a saved incident. Check the UTC window and denominators first. Up to eight routes retain up to three examples each. Missing joint counts are unknown. Sample timings may overlap. A model suggestion ranks checks only. Inspect contrary evidence before attributing a cause. Old reports still show their original metrics.

Run the shell block above from a full checkout with the v0.8.0 tag and dependencies available on Linux or macOS. The drill uses temporary CRI logs, loopback VictoriaLogs, a fake model and an in-memory notification sink. It needs no cloud credentials. Expect three alerts and one watch across six routes. Two invalid answers consume two attempts without removing the alert. A cache hit, a 503 and insufficient traffic must not cause extra notifications. Only a healthy window clears the alert. Notifications omit samples, paths and reviews. Use a non-sensitive service label.

Stop writers and back up history before an upgrade. `--previous` checks the old binary, candidate in legacy mode, refusal to mix sampling scopes and reopening with the old binary. Roll back using the old flags and database. Do not downgrade the separate RCA database. The table measures combined CPU time, peak child RSS and file sizes over two short processes per mode, including startup. Repeat the commands to measure your platform. A zero replay delta does not predict long-term storage growth.

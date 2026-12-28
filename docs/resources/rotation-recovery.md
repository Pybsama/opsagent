# 轮转续读前后对比 · Log rotation recovery

[七组任务](https://github.com/sky-bai/opsagent/actions/runs/52114645683) · [逐批数据与缺失区间](rotation-recovery.json) · [参数与离线演练](../../examples/cri#轮转后续读与历史缺口) · [旧版 7ef5396](https://github.com/sky-bai/opsagent/tree/7ef53963714b9a435f1c551e657c5ba543f93144) · [新版 636774b](https://github.com/sky-bai/opsagent/tree/636774b5ef657361886b37881f506245e132de5f)

2026-12-27 UTC，GitHub Actions，Ubuntu 24.04，Linux amd64，4 个可用逻辑核，Go 1.27.5，Python 3.12.3。

**开启 `--archive-prefix archive-` 后，七组中有六组读全。** 持续写入重命名、删除重建、带积压轮转和停机期间轮转四组，旧版均有缺失，新版全部覆盖。两组对照保持完整。原地截断仍会漏读，程序记录了重启后仍可见的历史缺口。

## 同一输入上的新旧版对照

本次重新编译并运行旧版，和新版在同一台机器读取同一份输入。旧版列取自这次同机运行，数值会随轮询时点变化。上次的[单版本测量](log-rotation.md)保留作历史参考。

| 场景 | 写入 | 旧版缺失 | 新版缺失 | 新版唯一读到 | 新版从旧文件读取 | 重启后历史缺口 |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| [不轮转](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335398) | 300,000 | 0 | 0 | 300,000 | 0 | 未检出 |
| [停写追平后重命名](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145334844) | 180,000 | 0 | 0 | 180,000 | 0 | 未检出 |
| [持续写入时重命名](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335357) | 300,000 | 81,500 | 0 | 300,000 | 79,250 | 未检出 |
| [删除后立即重建](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335396) | 300,000 | 55,750 | 0 | 300,000 | 47,250 | 未检出 |
| [原地截断](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335305) | 300,000 | 81,250 | 81,500 | 218,500 | 0 | truncated |
| [带积压重命名](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335338) | 300,000 | 138,750 | 0 | 300,000 | 266,000 | 未检出 |
| [停机期间连续轮转](https://github.com/sky-bai/opsagent/actions/runs/52114645683/job/161145335162) | 300,000 | 111,750 | 0 | 300,000 | 110,250 | 未检出 |

两版各核对了 1,980,000 条输入。14 个读取进程的结果均未发现重复区间，最后一次重启均为空。此处“缺失”指未出现在该次运行的汇总中。历史风险为“未检出”仅表示程序未观察到缺口。完整性由测试端独立对账。停写对照组单次追加最大偏差 433.60 毫秒，删除重建组为 200.54 毫秒。原始数据保留各组的写入节奏和最大偏差。

## 为什么结果不同

- **停机期间轮转**　每次停机时连续更换两次文件。旧版一共报告了 6 次切换，新版读到了 12 次。第一次重启时，旧版从第 26,500 条直接跳到第 40,001 条。新版先读旧尾部第 26,501–37,500 条，再读中间归档的第 37,501–40,000 条，最后接回活动文件。六个中间文件共 15,000 条。
- **带积压轮转**　新版 18 次达到每轮读取上限，266,000 条是在文件换下后才读到。停写后给足时间排空，最终读全。此结果只说明本次样本最终覆盖完整，不代表消费速率始终跟得上写入。
- **删除重建**　持续运行的新版进程保留旧文件的打开句柄，路径删除后仍能补读。若读取进程已退出且旧文件没有可用归档，该方法无法恢复。
- **原地截断**　旧版漏读 81,250 条，新版漏读 81,500 条，后者多了 250 条，正好相当于一次追加。两个进程的轮询时点不同，仅一次测量无法判定稳定差异。文件内容被截掉后，即使保留句柄也无法取回。新版 6 次识别截断，`reader.history_gap=true`、`gap_reason=truncated` 一直保留到正常重启之后。

## 使用边界

默认单文件模式保持原有读取方式。多文件模式需要新的检查点和可信的同目录编号归档，按编号顺序从上次已知文件开始续读。归档应停止写入，保留到确认消费结束。遇到缺口应结合独立业务序号、上游计数或备份核对。未测试压缩归档、任意时间命名、目录长时间缺失、突然断电或切换后继续向旧文件追加。每组只测一次，不能据此承诺恰好一次交付或生产零丢失。

## English summary

With numbered archive recovery enabled, the new reader covered all rows in six of seven paired workloads. Live renames, unlink and recreate, constrained reads and two rotations during each shutdown all reached full coverage. Both controls remained complete. In-place truncation removed unread bytes before either reader could recover them. The baseline missed 81,250 rows and the new reader missed 81,500. The new checkpoint retained the truncation warning after restart. Neither build showed duplicate ranges. These results cover one synthetic run per scenario.

## 测量与核验方法

- 运行器为 GitHub 托管的 Ubuntu 24.04，Linux amd64。每组独立运行一次，两个程序使用相同的编译器和参数，读取同一个持续写入的文件，各用独立的输出和检查点目录。每个进程设置 `GOMAXPROCS=2`。两者共享 CPU、文件系统和缓存，不同进程的轮询时点可能有偏差。
- [前一轮的七种场景](log-rotation.md#怎么测)保持不变。每个场景 60 秒，6 个 10 秒周期。写入时每 50 毫秒追加 250 行，每行 160 字节，目标每秒 5,000 行。停写对照组每周期暂停 4 秒，实际写入 36 秒。默认每批 1 MiB、每轮最多 8 批、轮间等待 5 秒。积压组每批限制为 320,000 字节，停写后继续排空。
- 以 `seq` 和外层时间戳编码连续递增的全局序号，核对每个非空批次的首尾事件时间、文件代次、字节偏移、行数、匹配数以及每百条一次的 HTTP 503 标记。对每个版本分别核算区间并集、缺失与重叠，不用总数相抵。该方法依赖合成输入定长且有序，程序不会从任意业务日志自动推算遗漏条数。
- 追至最后序号后，继续等待活动文件空读，正常退出并复用同一检查点重启验空。新版同时校验历史缺口不被后续批次或重启清除。工作流在有缺失时给出警告，原地截断必须提示风险，其他六组要求新版完整，所有组均拒绝重复。绿色状态表示满足各场景判据。
- [原始 JSON](rotation-recovery.json) 保留每个任务的 `baseline`、`current`、`boundaries` 和任务链接。`batches` 内各列见 `batch_columns`，文件代次从 0 开始。`missing_ranges` 使用包含首尾的序号区间。`archive_rows` 统计实际从旧文件读到的记录，不能直接等同于两版缺失数之差。

## 复现

从 [Linux log rotation](https://github.com/sky-bai/opsagent/actions/workflows/log-rotation.yml) 手动触发，所选版本会与固定版 `7ef5396` 对照。每个任务的摘要列出主要结果，步骤日志中搜索 `ROTATION_RESULT` 可查看完整 JSON。手动复跑不会覆盖本次归档。

在已包含两个提交的 Linux 仓库根目录，用 Bash、Go 1.27.5 和 Python 3 复跑一个场景。最后一条命令的 `offline` 可换成 `control`、`drained`、`rename`、`recreate`、`truncate` 或 `backlog`。

```bash
(
  set -eu
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  build_reader() {
    mkdir "$work/$1"
    git archive "$2" | tar -x -C "$work/$1"
    (cd "$work/$1" && CGO_ENABLED=0 GOWORK=off go build -mod=readonly -trimpath \
      -buildvcs=false -ldflags='-s -w' -o "$work/$1/opsagent" ./cmd/opsagent)
  }
  build_reader before 7ef53963714b9a435f1c551e657c5ba543f93144
  build_reader after 636774b5ef657361886b37881f506245e132de5f
  python3 -B "$work/after/scripts/log_rotation.py" "$work/after/opsagent" offline \
    --baseline "$work/before/opsagent"
)
```

[工作流](../../.github/workflows/log-rotation.yml) · [压测脚本](../../scripts/log_rotation.py) · [归档选择与续读](../../internal/logcursor/recovery.go) · [多文件检查点](../../internal/logcursor/ledger.go)

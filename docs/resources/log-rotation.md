# Linux 日志轮转压力测试 · Log rotation under load

[GitHub Actions 实测](https://github.com/sky-bai/opsagent/actions/runs/52111167019) · [逐批 JSON 与缺失区间](log-rotation.json) · [实测提交 7b04d9d](https://github.com/sky-bai/opsagent/tree/7b04d9d6e123f7873f47c3be31486883d814a688) · [资源记录](../resources.md)

> 本文保留单文件模式的历史基线。开启归档续读后的实测见[七组新旧版对照](rotation-recovery.md)。

**换文件时存在漏读风险。** 读取进程会从新文件开头继续，但不会自动补读旧文件尾部。持续写入时重命名轮转 6 次，本次有 78,000 条记录未进入汇总。提前暂停写入并留出追平窗口的对照组没有缺失。两组的轮转信号都是 6 次。

## 结果

2026-12-27 UTC，Linux amd64，4 个可用逻辑核，Go 1.27.5，Python 3.12.3。点击场景名可查看对应的 GitHub Actions 任务。

| 场景 | 实际轮转 | 检出信号 | 写入 | 唯一读到 | 未读 | 未读比例 | 重读 |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: |
| [不轮转](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281447) | 0 | 无 | 300,000 | 300,000 | 0 | 0.00% | 0 |
| [停写并追平后重命名](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281272) | 6 | `rotated` × 6 | 180,000 | 180,000 | 0 | 0.00% | 0 |
| [持续写入时重命名](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281552) | 6 | `rotated` × 6 | 300,000 | 222,000 | 78,000 | 26.00% | 0 |
| [删除后立即重建](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281740) | 6 | `rotated` × 6 | 300,000 | 221,250 | 78,750 | 26.25% | 0 |
| [原地截断](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281553) | 6 | `truncated` × 6 | 300,000 | 222,000 | 78,000 | 26.00% | 0 |
| [人为积压后重命名](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281546) | 6 | `rotated` × 6 | 300,000 | 163,500 | 136,500 | 45.50% | 0 |
| [停机期间连续轮转](https://github.com/sky-bai/opsagent/actions/runs/52111167019/job/161134281488) | 12 | `rotated` × 6 | 300,000 | 186,500 | 113,500 | 37.83% | 0 |

七组都处理到当前文件末尾，正常退出后复用原检查点重启，均返回空批次。两个对照组数据完整，另外五组出现缺失。原地截断组最大单次追加延迟为 363.72 毫秒，该组全程平均速率仍为每秒 4,999.98 条。停写对照组实际写入 36 秒，按全程 60 秒计算平均每秒约 3,000 条。

## 从第一轮定位缺口

以 `rename` 为例，第一次轮转前，最后一批读到第 25,250 条。此时该批文件快照大小和结束偏移都是 4,040,000 字节，`backlog_bytes` 为 0。写入端继续追加，直到第 40,000 条时重命名了文件。下一批从新文件第 0 字节读起，第一条序号是 40,001。

| 区间（含首尾） | 结果 |
| --- | --- |
| 1–25,250 | 已汇总 |
| 25,251–40,000 | 旧文件尚未读取的 14,750 条，未自动补读 |
| 40,001–46,553 | 新文件的第一批，输出 `gap=rotated` |

在 `offline` 中，每次停机期间换了两次文件。12 次轮转只看到 6 次重置。6 个中间文件各含 2,500 条，合计 15,000 条完全跳过，另有 98,500 条在较早文件的尾部。一次 `gap` 只能说明两次打开之间发生了变化，无法给出中间的文件数或缺失量。

**使用建议**　如果要求日志完整，保留轮转归档并按文件代次及独立的业务序号核对旧文件末尾。具备停写条件时，可在切换前确认旧文件已读至最终大小且检查点已提交。演练中的暂停时长仅适用于本次样本。尚未补齐旧文件时，应把跨越 `gap` 的诊断标明为证据可能不完整。参见[增量读取与检查点说明](../../examples/cri#检查点与重放)。

## English summary

The reader resumed at the new path but left unread tails in prior files. The live rename run missed 78,000 of 300,000 synthetic rows. A constrained reader missed 136,500. During planned downtime, twelve file replacements produced six reset signals, and six entire intermediate files were skipped. Both controls were complete. All seven readers finished the final path and restarted empty, including the five runs with missing rows. The reported percentages describe one timed run per scenario. They do not predict production loss rates.

## 怎么测

每个任务运行独立的 GitHub 托管 Ubuntu 24.04 运行器。每个场景测一次，持续 60 秒，分为 6 个 10 秒周期。写入时每 50 毫秒追加 250 条完整 CRI 记录，每条含换行共 160 字节，目标每秒 5,000 条。读取进程设置 `GOMAXPROCS=2`，使用 `tail --every 5s`，每轮最多 8 批，默认每批 1 MiB。生产代码与测试前的主分支相同。文件和检查点均在各任务的临时目录内。

| 场景 | 每个周期的操作 |
| --- | --- |
| `control` | 持续写入同一路径，不轮转。 |
| `drained` | 第 4 秒后暂停写入 4 秒，第 8 秒重命名并创建新文件，再恢复写入。用文件末尾偏移核实实际追平情况。每周期只写 6 秒。 |
| `rename` | 写入持续进行。第 8 秒把旧文件改名保留并在原路径新建文件。 |
| `recreate` | 第 8 秒删除原路径后立即重建。保留旧文件描述符至新文件创建，防止 inode 被立刻复用。 |
| `truncate` | 第 8 秒把文件原地截断到零并从头写入，文件身份不变。 |
| `backlog` | 与 `rename` 相同，但每批限制为 320,000 字节，每轮最多读 16,000 条，主动制造积压。 |
| `offline` | 第 7 秒正常停止读取进程，第 7.5 秒和第 8 秒分别重命名并换新文件，第 9 秒用原检查点重启。写入端继续工作。 |

## 如何核对

1. 写入端使用跨文件递增的全局序号，每条同时写入 `seq` 和 CRI 外层时间的微秒部分。每百条标记一次 HTTP 503，所有请求匹配同一筛选条件。固定的合成事件时间只用于核对序号。
2. `tail` 只输出汇总。对每个非空批次，用最早事件时间、记录数和最晚时间加 1 纳秒的右开边界核对序号区间。同时核对该代文件内的字节偏移、快照长度、匹配行数和 503 数量。缺失数和重复数分别按区间空缺和重叠计算。这依赖于输入定长、顺序递增、每批连续的条件，未逐条导出原始日志。
3. 每组结束后等到覆盖最后一个文件的末尾并再收到空批，正常退出后复用同一检查点，验证重启仍为空。此时 `backlog_bytes=0` 只说明当前快照读完，不能据此判断之前换下的文件是否完整。
4. 原始 JSON 中 `boundaries` 为各代文件交换时及最终累计写入行数，起始值为 0。`missing_ranges` 为首尾均包含的全局序号区间。`batches` 只记录非空批次，各列含义见 `batch_columns`。文件代次从 0 开始。`gaps` 统计报告的轮转或截断信号，包含空批信号。
5. 工作流校验两个对照场景完整、轮转信号数量符合演练设计、无重复、未读区间止于换代边界、最终重启验空。风险场景缺失旧尾部会产生警告并记录 `complete=false`。**判断数据完整性请看 `complete`、`missing` 和 `duplicates`。**

## 复现

在 [Linux log rotation](https://github.com/sky-bai/opsagent/actions/workflows/log-rotation.yml) 选择 **Run workflow** 可执行当前的[双版本对照](rotation-recovery.md)。本文原始单版本测法需使用实测提交。任务摘要显示完整性与缺失区间，日志中搜索 `ROTATION_RESULT` 可取回逐批 JSON。手动运行不会覆盖已归档的记录。

也可以在本文所列提交的仓库根目录使用 Linux、Go 和 Python 3 复跑一个场景。脚本不会读取现有业务日志。

```bash
(
  set -eu
  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  python3 -B -m unittest discover -s scripts -p test_log_rotation.py
  CGO_ENABLED=0 GOWORK=off go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags='-s -w' -o "$work/opsagent" ./cmd/opsagent
  python3 -B scripts/log_rotation.py "$work/opsagent" rename
)
```

[工作流](https://github.com/sky-bai/opsagent/blob/7b04d9d6e123f7873f47c3be31486883d814a688/.github/workflows/log-rotation.yml) · [压测脚本](https://github.com/sky-bai/opsagent/blob/7b04d9d6e123f7873f47c3be31486883d814a688/scripts/log_rotation.py) · [对账测试](https://github.com/sky-bai/opsagent/blob/7b04d9d6e123f7873f47c3be31486883d814a688/scripts/test_log_rotation.py) · [读取与检查点逻辑](https://github.com/sky-bai/opsagent/blob/7b04d9d6e123f7873f47c3be31486883d814a688/internal/logcursor/consume.go)

## 适用范围

本次测的是当前路径已经指向新文件，或原文件内容已经被替换时的读取结果。未刻意制造读取中途换文件、长时间路径缺失、inode 快速复用、写入端继续写旧文件、进程崩溃或磁盘故障。轮转和轮询的时点会改变缺失量。每组仅一个样本，表中比例不能外推为生产丢失概率。测试中的“缺失”指未进入本次 OpsAgent 汇总，保留在归档文件中的记录仍可能单独补读。

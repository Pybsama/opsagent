# Linux 一小时持续写入与轮转 · One-hour Linux tail soak

[GitHub Actions](https://github.com/sky-bai/opsagent/actions/runs/52133296219/job/161204963980) · [受测提交](https://github.com/sky-bai/opsagent/commit/5358a9f53a775f17208422f47882818a44e25f73) · [原始采样和逐批区间](tail-soak-hour.json) · [两小时报告与测量方法](tail-soak.md) · [资源记录](../resources.md)

## 一小时后停写，再验证恢复

本轮独立运行了 3,600.001 秒的写入阶段，生成 7,200,000 条 160 字节的虚构 CRI 日志，平均每秒 2,000.00 条。一个 `tail` 进程经历 60 次重命名轮转，读到 7,200,000 条，其中 107,600 条来自编号归档文件。全部 1,484 个非空批次的序号区间连续，未见缺失、重复或历史缺口告警。停写后约 1,955 ms 收到最后一批记录。正常退出后从同一检查点重启，没有重读。

[另一次两小时测试](tail-soak.md#前-60-分钟)也列出了首小时的资源样本。两次任务分别运行在独立的 GitHub 托管环境中，代码提交和报告时刻也有差异。请分别阅读数据，不宜据此比较优化幅度。

## 资源与延迟

共采集 722 个进程样本。平均 CPU 为单核的 **0.48%**，驻留内存中位数 **14.75 MiB**，内核驻留内存高水位 **16.17 MiB**。采样时堆分配最大值为 3.46 MiB。

| 分钟 | 单核 CPU | RSS 中位 MiB | RSS 采样最大 MiB | Go 堆中位 MiB | 文件描述符中位 / 最大 | 协程中位 / 最大 | 批内最新事件年龄 P95 ms | 批内最早事件年龄 P95 ms |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0–15 | 0.48% | 14.72 | 15.17 | 1.76 | 7 / 9 | 4 / 4 | 1,775 | 5,017 |
| 15–30 | 0.48% | 14.74 | 15.14 | 2.27 | 7 / 9 | 4 / 4 | 1,771 | 5,016 |
| 30–45 | 0.48% | 14.76 | 15.68 | 2.34 | 7 / 9 | 4 / 4 | 1,771 | 5,015 |
| 45–60 | 0.48% | 14.77 | 15.16 | 2.55 | 7 / 9 | 4 / 4 | 1,770 | 5,016 |
| 全程含排空 | 0.48% | 14.75 | 15.68 | 2.38 | 7 / 9 | 4 / 4 | 1,771 | 5,016 |

每段取最靠近时间边界的进程样本。批次按收到报告的时刻分组，全程行包含最后的排空和确认。批内最新事件年龄最大 4,511 ms，最早事件年龄最大 5,069 ms。上述数字仅对应这一负载下带采样探针的 `tail` 进程。写入器和 `monitor --cri-follow` 的接口统计、看板与模型调用均不计入。

第 2,210.550 秒采集时，活动文件最后一行只写入了 64 字节。读取器保留未完成的尾部，之后的批次从完整行边界续读。最终所有序号都连续。归档文件中的残行仍会让验证失败。

四个 15 分钟区间的 CPU 取两位小数均为 0.48%，RSS 中位数从 14.72 到 14.77 MiB。文件描述符采样最大值为 9，协程数最大值为 4。采样中的 Go 堆分配中位数有所上升，仅凭这项指标不能判断是否存在内存泄漏。

## 选择压测时长

打开 [Linux tail soak](https://github.com/sky-bai/opsagent/actions/workflows/tail-soak.yml)，选择 **Run workflow**。保持 `hours=1` 可做日常验证，改成 `2` 可观察更长时间的资源变化。先检查 20 秒的短样例。准备环境、排空与重新启动的耗时另计。

| 触发方式 | 持续写入 | 计划写入量 | 计划轮转 | 整个任务超时 |
| --- | ---: | ---: | ---: | ---: |
| 涉及压测脚本、探针或工作流的主分支 PR，或手动默认值 | 1 小时 | 7,200,000 条 | 60 次 | 85 分钟 |
| 手动选择 `2` | 2 小时 | 14,400,000 条 | 120 次 | 145 分钟 |

运行器镜像版本 `20261129.29.1`，内核 `Linux 7.0.0-1020-azure`，可见 4 个逻辑 CPU，使用 `go version go1.27.5 linux/amd64`、`Python 3.12.3`。手动复现可使用[两小时报告中的构建命令](tail-soak.md#复现)，在本次受测提交上把 `--seconds 7200` 换成 `--seconds 3600`。

## English

[Linux tail soak](../../.github/workflows/tail-soak.yml) uses a one-hour write phase by default. Select `2` in the manual workflow to run the extended workload. This independent one-hour job read 7,200,000 synthetic rows across 60 renames with no observed missing or repeated ranges and a clean restart. The reader averaged 0.48% of one CPU core. Median RSS was 14.75 MiB and the kernel high-water mark was 16.17 MiB. This measures the instrumented `tail` reader only.

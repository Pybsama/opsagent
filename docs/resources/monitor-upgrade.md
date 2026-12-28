# 升级和回退演练 · v0.6.0 → v0.7.0

[安装与校验](../../RELEASING.md) · [检查脚本](../../scripts/check-cri-upgrade.py) · [CRI 监控说明](../cri-follow.md)

## 升级时会重复告警吗？

本次使用 macOS arm64 的两个正式发布包和虚构日志。第一次运行让 `checkout` 的 20 个请求都耗时 1,600 ms，超过设定的 1,500 ms。另一个接口 `pay` 有 4 个请求，每个 120 ms。所有记录在同一个已经结束的分钟内。每步都等单轮进程退出后才操作它的历史库。

| 操作 | 实测结果 |
| --- | --- |
| v0.6.0 单接口监控，备份历史库 | `checkout` 20 条，进入告警，`changed=true` |
| v0.7.0 沿用原库，显式设置最低样本数 1 | 匹配 20 条，保留告警，`changed=false` |
| 再增加 2 条 `checkout` 请求，省略最低样本数 | 匹配 22 条，未重复计数，无历史缺口 |
| 尝试在原库切至多接口，或把最低样本数改为 2 | 两次均拒绝启动。原配置继续读到 22 条 |
| 同时恢复 v0.6.0 和它的历史库备份 | 从备份位置重新读入后续 2 条，总数 22 |
| v0.7.0 使用新库监控两个接口，再交换参数顺序 | 仍为 22 条和 4 条，第二次没有新的状态变化 |

只检测本地告警状态。测试没有启用通知，无法据此推断网络重试时收件方只收到一次。回退使用旧版备份，要求对应的日志仍可读。若备份之后已经有外部通知，回退前还需核对可能重放的时间段。

## Reproduce on Linux or macOS

Download the matching native archives for [v0.6.0](https://github.com/sky-bai/opsagent/releases/tag/v0.6.0) and [v0.7.0](https://github.com/sky-bai/opsagent/releases/tag/v0.7.0). Verify each against its own `SHA256SUMS` before extracting to separate directories. From a source checkout, pass the two trusted executables in old-to-new order.

```sh
python3 -B scripts/check-cri-upgrade.py ./v0.6.0/opsagent ./v0.7.0/opsagent
```

This check needs Python 3.9+ and no model, server or credentials. It creates and removes its own temporary data, and may wait for a minute boundary. Expect four `PASS` lines. The tested Apple silicon binaries retained the open incident, rejected scope changes on the old history, resumed from the matching backup and accepted a reordered route list. Other platforms and crash recovery are outside this measurement.

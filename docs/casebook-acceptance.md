# 故障知识库离线验收

[English](#english) · [接口诊断](discovery.md) · [虚构案例](../examples/casebook/eval/cases.json) · [查询与预期答案](../examples/casebook/eval/queries.json)

验收回答三个问题。检索能否找到指定版本的案例？证据不够时能否返回空列表？开启检索后，告警、请求和已有历史会怎样变化？全部输入为手写虚构数据，无需模型、日志平台和密钥。这里没有真实故障根因标签。

## 复现

在 Linux 或 macOS 上使用 Python 3.9+。已解压的发行包可以直接执行前两条命令。脚本只在临时目录生成访问日志和历史库。

```sh
python3 scripts/test_casebook.py
python3 scripts/check-casebook.py ./opsagent
```

如需验证旧历史，使用完整源码仓库、Go 1.22+、已缓存的依赖和本地 v0.9.0 提交。在仓库根目录执行下列命令。第二个二进制必须来自可信源码。CI 使用同一固定提交。

```sh
set -eu
work=$(mktemp -d)
mkdir "$work/v090"
git archive f3526046f818bee5831023c7bf5518da56906876 | tar -xf - -C "$work/v090"
(cd "$work/v090" && go build -mod=readonly -o "$work/previous" ./cmd/opsagent)
go build -mod=readonly -o "$work/current" ./cmd/opsagent
python3 scripts/test_casebook.py
python3 scripts/check-casebook.py "$work/current" --previous "$work/previous"
go test -mod=readonly -count=1 -v -run '^TestCasebookCRIIsolation$' ./internal/app
```

脚本输出两行 JSON。第一行为检索计数与失败题名，第二行为资源和历史检查。预期列表、顺序、范围、告警或历史检查不符时以非零状态退出。没有传入 `--previous` 时，`legacy_reuse` 显示 `skipped`，不可计为通过。资源值只记录，不按毫秒差异判定通过。

## 如何读检索分数

测试集独立于入门示例和模型请求。11 条虚构复盘中，10 条用于固定时间查询，1 条单独用于动态监控窗口。16 条题面各自规定环境、服务、时刻和信号。脚本只将这些输入交给实际 `casebook search`，再对照人工列出的有序 `编号@修订`。空数组要求拒答。样本覆盖同分排序、前三条截断、信号缺失、撤销、生效和失效边界及环境与服务隔离。

| 指标 | 分子 / 分母 | 本次样例 |
|---|---|---:|
| Top-3 命中 | 前三项至少命中一个预期版本的正例 / 应命中查询 | 8 / 8 |
| 整题漏召回 | 前三项没有任何预期版本的正例 / 应命中查询 | 0 / 8 |
| 正确拒答 | 返回空列表的反例 / 应拒答查询 | 8 / 8 |
| 错误引用 | 未匹配预期的返回项 / 全部返回项 | 0 / 14 |
| 漏掉引用 | 前三项未覆盖的预期项 / 预期前三项总数 | 0 / 14 |
| 跨范围泄漏 | 已知编号的环境或服务不符的返回项 / 全部返回项 | 0 / 14 |
| 严格一致 | 编号、修订、个数和顺序全部一致的查询 / 全部查询 | 16 / 16 |

每个预期项只抵扣一次，重复、虚构、错版和第四项都算错误引用。未知编号无法核对范围，计入错误引用。跨范围错误可同时计入两项。仅顺序出错也会让验收失败。分母为零时不计算比率。这里的引用是检索返回项，模型是否选用了它由独立模拟测试验证。

例如 `id-tie` 要求三条引用。只返回第一条仍算 Top-3 命中，却漏掉两条，严格一致也失败。六个反例测试专门核对评分器，覆盖部分命中、重复、错版、越界、第四位、顺序及空结果。通过这套固定样例无从推断真实排障准确率。

## 开关对照与历史兼容

- **本地监控**　每轮写入同一份 60 条虚构 CRI 请求，三条路由各 20 次。慢且有 5xx 的路由应命中 KB-1011，仅慢的路由应返回空，第三条仍在学习基线。两组均应有两条告警，去除检索附注后，整个发现报告和信号应一致。首次启动标记变化，重启不重复告警。模型和通知均关闭。
- **模拟请求**　另用 20 条虚构请求，一个窗口、两次启动，替换通知与模型传输。每种模式通知都是 1 次且内容相同。关闭检索、仅本地检索、允许模型引用且命中时，模型请求分别为 1、1、1 次。前两者请求体完全相同。允许引用但环境无匹配时为 0 次。所有数字都是本地模拟调用计数。
- **历史库**　同一范围可重启复用。启用检索、停用检索、切换环境这三种混用都会被拒绝，原范围仍可读取。带 `--previous` 时，v0.9.0 先以未开启检索的初诊模式写库，新版按相同范围复用并核对告警去重。首次启用检索请使用独立历史库。本演练只做向前读取。

## 资源记录

两组各做六轮，交替先后顺序，每轮新建独立库，启动一次再重启一次。`wait4` 单独读取每个子进程，CPU 取每轮两次用户态与内核态时间之和的中位数，常驻内存取 12 次峰值的最大值。历史库大小分别取首次和重启后的最大值。额外的范围校验、旧版进程和搜索命令不参与统计。

| macOS arm64，Go 1.27.3 | 两次启动 CPU 中位数 | 峰值常驻内存 | 首次 / 重启后库大小 |
|---|---:|---:|---:|
| 关闭检索 | 19.450 ms | 13533184 B | 131072 / 131072 B |
| 本地检索 | 19.970 ms | 13631488 B | 131072 / 131072 B |

这是一次小样本进程级测量，含启动、解析、读写和重启成本。文件分配粒度与调度噪声都会影响结果，不宜据此估计长期容量或宣称性能改善。CI 每次在检查摘要记录各自的 Linux 数值。

## English

The first command block runs from an extracted archive on Linux or macOS with Python 3.9+. The second uses a full checkout, Go 1.22+, cached dependencies and a pinned trusted v0.9.0 commit for forward history reuse. Without `--previous` the legacy check is explicitly skipped. No production records, API keys or model calls are needed.

The synthetic catalog and hand-labeled queries above are separate from the tutorial. Ten cases exercise ranking and abstention, one drives the monitor fixture. The CLI sees only the query inputs. Of eight positive queries, eight hit at least one expected ID and revision within the first three and zero missed all. Eight of eight negative queries abstained. Of 14 returned references, zero were wrong and zero crossed service or environment. Of 14 expected references, zero were missing. Unknown IDs count as wrong. A duplicate can match only once. Results beyond the third slot cannot earn credit. All 16 lists matched exactly, including order. Any disagreement fails acceptance. These are retrieval checks on fixed examples, not measurements of root-cause accuracy.

The monitor reads the same 60 generated requests with retrieval off and on. Two alerts must agree, including current evidence after removing optional case annotations. Restart must not repeat the transition. Three scope changes must fail safely. Keep a separate journal when enabling retrieval. A separate mock test observes one identical notification per mode, with 1/1/1/0 model requests for off, local, scoped hit and scoped miss. Off and local payloads are identical.

The table reports six alternating trials per mode. Each trial starts a new process with a fresh journal and then restarts it. CPU is median combined user and system time per pair. RSS is the highest child peak across 12 runs. Database sizes are maxima at first exit and restart. Extra scope and legacy probes are excluded. CI records Linux measurements separately. Resource numbers include startup costs and are informational only.

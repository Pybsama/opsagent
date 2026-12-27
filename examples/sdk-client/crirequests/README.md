# Select checkout requests from a mixed CRI log / 从混合 CRI 日志筛选结账请求

Run from `examples/sdk-client` with Go 1.22 or later.
在 `examples/sdk-client` 目录使用 Go 1.22 或更高版本运行。

```sh
GOWORK=off go run -mod=readonly ./crirequests < ../cri/mixed.cri
GOWORK=off go test -mod=readonly -count=1 ./crirequests
```

```text
6 lines
2 matched
4 filtered
P95 2100ms
2 unknown business outcomes
failure rate unavailable
```

## How to read the result

The example passes stdin to `outcomes.ReadCRI` for `orders-api` from 01:30 UTC
(inclusive) to 01:35 UTC (exclusive) on 2026-01-08. Only `request.done` events
for `POST /checkout` match. The startup line, background job, GET request and
preview route are filtered out. The two matches took 160 and 2100 ms, so the
nearest-rank P95 is 2100 ms.

Both responses have HTTP status 200. A checkout can still be declined in the
response body. Request mode treats both business outcomes as unknown, so there
is no denominator for a failure rate. A malformed request aborts the read
before any summary is printed.

## 如何理解结果

示例通过 `outcomes.ReadCRI` 从标准输入读取 `orders-api` 的虚构日志。
时间窗为 2026 年 1 月 8 日 UTC 01:30（含）至 01:35（不含）。
只保留消息为 `request.done`、方法为 `POST`、路径为 `/checkout` 的请求。
启动信息、后台任务、GET 请求和预览路径都被筛除。
两条匹配记录耗时分别为 160 和 2100 毫秒，按最近秩计算的 P95 为 2100 毫秒。

两次响应的 HTTP 状态码都是 200，但响应体仍可能表示结账失败。
请求模式将两次业务结果都记为未知，因此没有可用于计算失败率的分母。
如果请求记录损坏，程序会在输出汇总前报错退出。

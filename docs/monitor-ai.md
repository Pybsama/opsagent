# 告警排序与调用预算 · Monitor ranking

[English](#english) · [监控说明](monitor.md) · [本地开销](resources.md)

默认状态为 `ai_status: disabled`。即使环境变量里有密钥，`monitor` 也要显式带 `--ai` 才会读取模型凭据。`--live` 只允许采集，`--demo` 禁止模型和通知。`tail` 只汇总增量日志，不发起模型请求。

## 先在本机试三组虚构告警

从源码根目录执行。脚本使用 zsh 和 Go。首次构建可能需要下载 Go 依赖。以下命令不请求模型。

```sh
./scripts/monitor-cloud.zsh --offline
```

每组都有连接池等待超时、上游错误和消费失败。三类事件的计数依次为 (20, 1, 1)、(1, 20, 1)、(1, 1, 20)。先核对输出中的 `samples` 和 `findings`。三条线索同时存在时，可以观察模型是否随证据改变优先级。出现次数本身不能证明根因。

确认有使用权限、网络可用且接受费用后，**任选一条**。脚本在终端隐藏输入所选平台的密钥，直接回车取消。无需粘贴到聊天、命令行参数或配置文件。

```sh
./scripts/monitor-cloud.zsh ollama-cloud          # 最多 1 次，请求第一组
./scripts/monitor-cloud.zsh ollama-cloud --suite  # 最多 3 次，每组独立进程 1 次
```

脚本固定使用 `--ai-budget 1`，不发起纠正请求。v0.10.0 脚本为 Ollama Cloud 显式指定 `max`，每次最多输出 8192 Token。脚本只接受显式的平台名。上例使用 Ollama Cloud 签发的 Key，调用其托管的 DeepSeek 模型。若使用其他平台，先确认支持部署地区，再将 `ollama-cloud` 换为 `deepseek` 或 `openai` 并使用对应平台自己的密钥。

`ai_status: selected` 表示返回值通过验证。对比每组 `ai`、`alternative` 和本地 `findings`。`fallback` 时检查 `ai_reason`。`auth` 表示鉴权或访问权限失败，请确认密钥来自所选平台。`balance`、`rate_limit`、`timeout` 分别表示余额、限流和超时。`invalid` 表示回答无法通过本地验证。退出码为零只说明监控完成，云端分析仍可能失败。

## 两轮云端回放记录

### 第一轮 · 未锁定版本，关闭思考

2026-12-26，使用[源码 b6c1bb7](https://github.com/sky-bai/opsagent/tree/b6c1bb6fb81bf7a9ff04303d38aa2573e38914ba)的 `monitor --live --once` 与 [Ollama Cloud 托管的 deepseek-v4.1-flash](https://ollama.com/library/deepseek-v4.1-flash)。三次独立启动，限制每次最多一个请求、输出 256 Token。均使用虚构事件。表内是本地验证后查回的候选含义。

| 连接池超时 / 上游错误 / 消费失败 | 首选 | 备选 | 输入 / 输出 Token |
| --- | --- | --- | ---: |
| 20 / 1 / 1 | 连接池 | 上游 | 282 / 24 |
| 1 / 20 / 1 | 上游 | 连接池 | 282 / 24 |
| 1 / 1 / 20 | 连接池 | 上游 | 282 / 24 |

三次都返回 `selected`。共 846 个输入、72 个输出，合计 918 Token，用量来自接口响应，未换算为金额。第三组中，模型的前两项都没有覆盖计数最高的消费失败，原始规则列表仍保留这条线索。遇到这种情况应结合业务影响核实。该演练没有已确认的故障根因，不能据此计算诊断准确率，也不能推断不同地区或不同平台的可达性。其他两家提供方仅做模拟传输测试。

### 第二轮 · 1214，max

同日用相同的三组虚构事件，显式指定 `--ai-provider ollama-cloud --ai-thinking max --ai-max-output-tokens 4096`。Ollama Cloud 的 [1214 版本说明](https://ollama.com/library/deepseek-v4.1-flash:1214-cloud)给出的远端 API 模型名为 `deepseek-v4.1-flash:1214`。通过[模型元数据接口](https://docs.ollama.com/capabilities/thinking)核对到 `false`、`low`、`high`、`max` 四种取值，提供方默认 `high`。监控明确请求 `max`。1M 是上下文容量。

| 连接池超时 / 上游错误 / 消费失败 | 首选 | 备选 | 输入 / 输出 Token | 合计 |
| --- | --- | --- | ---: | ---: |
| 20 / 1 / 1 | 连接池 | 上游 | 307 / 582 | 889 |
| 1 / 20 / 1 | 上游 | 连接池 | 307 / 418 | 725 |
| 1 / 1 / 20 | 消费失败 | 上游 | 307 / 440 | 747 |

三次均通过引用校验。第二轮共 921 个输入、1440 个输出，合计 2361 Token，约为第一轮的 2.57 倍。两轮共 3279 Token。第三组的首选随配置变化。模型版本、思考档位和输出上限同时改变，每个场景只运行一次，不能单独归因于思考档位。复现实验不保证返回同样的排序。

## 在授权环境选择一家提供方

| 参数（需同时启用 `--ai`） | 环境变量 | 固定模型 | 唯一目标 |
| --- | --- | --- | --- |
| `--ai-provider deepseek` | `DEEPSEEK_API_KEY` | `deepseek-flash` | `https://api.deepseek.com/chat/completions` |
| `--ai-provider openai` | `OPENAI_API_KEY` | `gpt-5.4-mini` | `https://api.openai.com/v1/responses` |
| `--ai-provider ollama-cloud` | `OLLAMA_API_KEY` | `deepseek-v4.1-flash:1214` | `https://ollama.com/api/chat` |

显式选择 `--ai-provider ollama-cloud` 时锁定 1214，默认 `--ai-thinking max`，可改为 `off`、`low` 或 `high`。单独传 `--ai` 继续走旧的 Ollama Cloud 别名 `deepseek-v4.1-flash`，关闭思考，以免升级后增加已有任务的消耗。建议在启动参数中写明提供方。各平台凭据独立。缺少对应密钥时启动失败，不尝试其他平台。请用密钥管理工具注入所选环境变量。启用前确认服务商支持部署地区并获得数据外发授权。参阅 [OpenAI 支持地区](https://help.openai.com/en/articles/7947663-chatgpt-and-openai-api-supported-countries-and-territories)、[结构化输出](https://developers.openai.com/api/docs/guides/structured-outputs)、[DeepSeek JSON 输出](https://api-docs.deepseek.com/zh-cn/guides/json_mode)。

下例要求 `events.jsonl` 是已授权、包含最近完整分钟数据的固定应用日志导出。持续运行时定期原子替换导出。首次联调建议用 `--once`。

```sh
./opsagent monitor --live --service orders-api --app-log events.jsonl \
  --ai --ai-provider ollama-cloud --ai-thinking max --ai-budget 3 --once
```

常规监控只发送[白名单](../internal/app/monitor_evidence.go)中的固定来源、数值、相对时间、缺失来源和候选说明。服务名、请求 ID、实例、队列、原始日志、精确时间和文件路径不进入模型输入。聚合指标也可能敏感。OpenAI 请求使用 `store: false`，数据留存仍取决于服务商政策。每次只请求一个固定 HTTPS 地址，不跟随重定向，开启思考时超时 60 秒，其余 15 秒，响应上限 64 KiB。不切换提供方。

模型只返回主候选、支持证据、反证、历史引用和备选的标识。监控没有提供反证和历史记录时，这两项必须是空字符串。Go 检查字段、候选、引用和互斥关系，再从本地查回建议。未通过时保留规则结果。模型无法发送通知、修改服务器或执行命令。

## 回答被拒绝后会再请求吗

常规排序和发现复核都只对[指定的回答校验失败](review-quality.md#模型回答为何被拒绝)尝试纠正一次。进程须有剩余额度。第二次请求沿用相同的提供方、模型、脱敏事实、输出上限和单次超时，只追加本地固定提示，不回传上次回答。网络或 HTTP 错误、响应结构异常、工具调用、响应超限和输出用量超限都不重试。

每次请求各占一个名额，可能分别计费。若只允许整个进程请求一次，设置 `--ai-budget 1`。查看 `ai_repair.first_validation` 和 `ai_repair.status` 可区分纠正成功、失败、额度不足和取消。

## 发现模式的 AI 复核

`--cri-discover` 和 `--victorialogs` 默认只做本地分析。启用复核须同时传入 `--discovery-rca --ai`，不能指定 `--vl-end` 或非零的 `--vl-backfill-days`。发现模式使用[独立的聚合字段白名单](../internal/app/discovery_ai.go)。上面的云端回放仅覆盖应用日志排序。

搭配本地案例库时，`--ai` 不会自动发送检索结果。显式添加 `--ai-case-references` 需要同时提供 `--casebook` 和 `--casebook-env`。它允许在原复核请求内发送 `case_signals`（临时编号对应的固定信号名）和候选的 `incident_ids`。不发送案例编号、修订、环境、正文、核查建议或其他自定义字段。此模式只复核命中的接口，必须同时满足原有复核条件，未命中时保留本地结果。

`incident_id` 可为空。非空时必须来自本次首选候选的临时编号，不能替代当前证据。引用越界时记录 `history` 校验码。纠正共用同一组编号，下一次决策重新生成。通过校验后仅在本地对应的 `case_recall.references[]` 记录 `cited: true`。

通知处理后，每次符合条件的告警变化最多复核一个接口。查看顶层 `ai_status`、`ai_reason` 和 `ai_budget`，调用沿用相同的进程预算和超时。复核结果在 `discovery.routes[].rca.review`。超时、校验失败或预算耗尽时保留本地初诊。详见[接口筛选条件、外发字段与离线测试](discovery.md#ai-复核)。

当 `ai_reason=invalid` 时，查看同一记录中的 `ai_validation`，无需保存提供方的回答。参见[拒绝原因与离线质量汇总](review-quality.md)。

## 预算和用量怎么读

- `--ai-budget` 默认 3，允许 1–100。每个 `monitor` 进程独立计数，退出即结束。重启会获得新预算，即使用了 `--history`。定时反复启动 `--once` 也会重置预算。多实例及其他命令不共享这份额度。
- `--ai-max-output-tokens` 在显式选择 Ollama Cloud 时按思考档位设置。v0.10.0 `max` 默认 8192，允许 64–8192，`high` 和 `low` 默认 4096，允许 64–4096。关闭思考或使用其他提供方时默认 256，允许 64–1024。它限制单次请求的生成量。输入 Token、模型单价和供应商计费规则各不相同。**本地预算不保证账单金额上限**。如需金额限制，请另行设置平台侧费用控制和提醒。
- 仅变化后的异常、冷却期结束且仍待处理的异常才有机会请求。重复信号、健康、纯缺失和恢复不请求。每次发送前原子占用一个名额，纠正请求也要单独占用。发起后超时、失败、取消仍计一次。发起前已取消不扣次。进程崩溃时，外部请求与本地历史写入无法保证同时完成。
- `ai_budget.attempts` 为本进程已预留次数，`remaining` 为剩余次数。`attempts = known_requests + unknown_requests + in_flight`。耗尽后输出 `ai_status: budget` 和原有规则。跳过的轮次仍可看到本进程累计值。
- `usage` 只表示最后一次实际请求的可信用量，未知时省略。若实际发起了第二次请求，首次已知用量见 `ai_repair.first_usage`。`ai_budget` 中的 `prompt_tokens`、`completion_tokens` 和 `total_tokens` 只累计已知用量。失败或回答无效时仍可能有用量。字段缺失或数字不一致计入 `unknown_requests`，不能据此推断该次免费。历史记录保留当时快照，不包含密钥或模型原文。

## English

Monitoring makes no model calls by default. `--live` allows collection only. Add `--ai --ai-provider deepseek`, `openai` or `ollama-cloud` after checking authorization, regional availability and cost. The table lists the only allowed endpoints and environment variables. Explicit `--ai-provider ollama-cloud` pins `deepseek-v4.1-flash:1214` and defaults to `--ai-thinking max`. Other settings are `off`, `low` and `high`. Legacy `--ai` alone keeps the unversioned Ollama Cloud model with thinking disabled. Missing credentials fail startup. The monitor never follows redirects or switches providers.

The synthetic zsh script above uses three sets of counts for connection pool timeouts, upstream errors and consumer failures. `--offline` runs all three without a model. An explicit provider name prompts silently for its own API key and makes at most one potentially billable request. `--suite` makes up to three, one per process. The v0.10.0 script sets `--ai-budget 1` and explicitly caps Ollama Cloud output at 8192 tokens with max thinking. Press Enter to cancel. The first suite used 918 tokens and left consumer failures out of the top two for the third scenario. The historical replay with 1214, max thinking and a 4096-token output cap used 2361 tokens and prioritized consumer failures in that scenario. Multiple settings changed at once. Format validation cannot establish cause. Check `ai_status` and `ai_reason` even on a zero exit code.

Only approved numeric aggregates, relative timing, missing source names and fixed candidates leave the process. The model ranks candidates. Go validates the references and uses local findings only. Unchanged alerts, healthy rounds, missing-only events and recoveries do not trigger ranking. Calls time out after 60 seconds with thinking enabled or 15 seconds otherwise. Invalid answers, errors and exhausted budgets leave rule findings available.

In v0.10.0, ranking and discovery can each make one correction request after an [eligible validation failure](review-quality.md#english) if a budget slot remains. The same provider and model receive the same sanitized facts plus a fixed local hint. The previous answer stays out. Each attempt has its own timeout and output cap and can incur charges. Network, HTTP and envelope errors, tool calls, oversized responses and reported output above the cap never trigger correction. Set `--ai-budget 1` to prevent a second call.

For [discovery review](discovery.md#optional-ai-review), `--cri-discover` and `--victorialogs` require `--discovery-rca` when using `--ai`. Omit `--vl-end` and any nonzero `--vl-backfill-days`. The same timeouts and process budget apply to at most one route per eligible alert change after notification handling. Check top-level `ai_status`, `ai_reason` and `ai_budget`, then `discovery.routes[].rca.review`. The cloud runs above cover application log ranking only.

`--ai-budget` limits attempts per monitor process (default 3, range 1–100). Restarts, separate invocations and replicas each have independent limits. `--ai-max-output-tokens` caps generation per request. In v0.10.0, explicit Ollama Cloud defaults to 8192 for `max` (64–8192) and 4096 for `high` or `low` (64–4096). With thinking off or other providers the default is 256 (64–1024). An admitted attempt consumes a slot even if it fails. `usage` describes the last attempted call when known. Check `ai_repair.first_validation`, optional `ai_repair.first_usage` and `ai_repair.status` for the first rejection and correction outcome. `ai_budget` sums verified counts and tracks unknown usage and outstanding calls separately. Unknown usage may still be billed. Local limits do not cap input costs or the provider invoice.

### Optional case references

Discovery with `--ai` and a local casebook keeps the original model payload by default. Adding `--ai-case-references` requires `--ai --discovery-rca --casebook <file> --casebook-env <env>`. The existing request can then include fixed historical signal names and temporary handles only for matching candidates. Stable IDs, free text, scope labels and checks stay local. No match skips that route. An optional handle must belong to the primary candidate and cannot replace current evidence. One budgeted correction can reuse the handles. A subsequent decision cannot. Offline checks are in [discovery](discovery.md#ai-复核).

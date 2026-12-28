package app

import "fmt"

// These local suggestions never read additional sources. Keep all text
// independent of raw log content, webhook inputs, paths and trace IDs.
type streamTriage struct {
	Known     string `json:"known"`
	Unknown   string `json:"unknown"`
	NextCheck string `json:"next_check"`
}

func (e incident) streamAdvice() *streamTriage {
	v := e.Stream
	if v == nil || (e.Status != "alert" && e.Status != "incomplete") {
		return nil
	}
	switch v.State {
	case "history_gap":
		return &streamTriage{
			Known:     "检测到日志历史缺口风险，当前文件即使追平也不能证明历史完整。",
			Unknown:   "未读数据的数量和对接口指标的影响仍未知。",
			NextCheck: "保留旧文件和检查点，用同一时间窗的网关计数或业务序号核对归档连续性。",
		}
	case "unavailable":
		return &streamTriage{
			Known:     "本轮没有获得可用的读取结果。",
			Unknown:   "尚不能区分文件不可读、日志格式异常或本地状态保存失败。",
			NextCheck: "先核对日志文件的存在性、读权限和更新时间，再检查最后一条完整记录的格式与时间戳。",
		}
	case "partial":
		return &streamTriage{
			Known:     "活动文件末行还不完整。",
			Unknown:   "尚不清楚写入是否已经中断。",
			NextCheck: "对比下一轮文件大小和未完成行的字节数，核实写入端是否补齐换行。",
		}
	case "catching_up":
		return &streamTriage{
			Known:     fmt.Sprintf("当前文件快照还剩 %d 字节，另有 %d 个文件待处理。", v.BacklogBytes, v.PendingFiles),
			Unknown:   "尚未读取的请求可能改变这一窗口的分位数和错误率。",
			NextCheck: "比较相邻轮次的积压和待处理文件数，核实日志增长是否快于读取。",
		}
	case "idle":
		return &streamTriage{
			Known:     fmt.Sprintf("最近完整分钟未见目标请求，同一日志有 %d 条其他有效请求。", v.OtherRequests),
			Unknown:   "目标接口可能没有流量，也可能是筛选条件或采样策略发生变化。",
			NextCheck: "对照同一分钟的网关请求量，核对方法、路径和消息类型。",
		}
	case "empty", "stale":
		return &streamTriage{
			Known:     "本轮缺少能确认目标接口当前状态的新请求证据。",
			Unknown:   "无法仅凭日志静默区分服务空闲、日志停写和采集延迟。",
			NextCheck: "对比网关计数、日志文件更新时间与采集端最后成功时间。",
		}
	}
	known := fmt.Sprintf("%d 分钟内 %d 条匹配请求，P95 为 %d ms，%d 条达到 %d ms，%d 条返回 5xx。",
		v.WindowMinutes, v.Matched, v.P95MS, v.Slow, v.ThresholdMS, v.Errors)
	switch {
	case v.smallSample() && e.Status == "incomplete":
		return &streamTriage{
			Known:     known,
			Unknown:   fmt.Sprintf("样本不足 %d 条，暂不判断 P95 是否异常或已恢复。", v.MinRequests),
			NextCheck: "核对当前窗口请求量与筛选条件。仍可查看单次慢请求和每分钟耗时。",
		}
	case !v.smallSample() && v.P95MS >= v.ThresholdMS:
		return &streamTriage{
			Known:     known,
			Unknown:   "仅凭窗口 P95 无法判断一条慢请求在哪一步等待。",
			NextCheck: "从同一窗口选一条慢请求，核对脱敏调用时间线。用 explain-trace 计算直接子调用覆盖时间，检查未覆盖区间。",
		}
	case v.Errors*100 >= v.Matched && v.Matched > 0:
		return &streamTriage{
			Known:     known,
			Unknown:   "5xx 由网关、应用还是上游返回仍未知。",
			NextCheck: "选一条失败请求，对照同一请求在网关和应用中的状态码与上游返回时间。",
		}
	default:
		return &streamTriage{
			Known:     known,
			Unknown:   "HTTP 状态不能单独确认业务处理结果。",
			NextCheck: "核对失败请求的业务结果映射与同窗应用事件，不依据 HTTP 200 推断成功。",
		}
	}
}

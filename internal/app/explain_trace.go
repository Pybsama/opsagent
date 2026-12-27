package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/sky-bai/opsagent/pkg/correlation"
)

type traceGap struct {
	correlation.Interval
	Duration int64 `json:"duration_ms"`
}

type traceExplanation struct {
	Service   string     `json:"service"`
	Duration  int64      `json:"duration_ms"`
	Covered   int64      `json:"direct_children_ms"`
	Uncovered int64      `json:"uncovered_ms"`
	GapCount  int        `json:"gap_count"`
	Largest   []traceGap `json:"largest_gaps"`
	Origin    string     `json:"time_origin"`
	Limit     string     `json:"limitation"`
	Next      string     `json:"next_check"`
}

func explainTraceCLI(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("explain-trace", flag.ContinueOnError)
	var path, trace, service string
	singleString(fs, &path, "file", "本地脱敏调用记录 JSONL，最多 512 条，每行小于 4 KiB")
	singleString(fs, &trace, "trace", "选取一次请求的脱敏链路标识，32 位小写十六进制，不能全为零")
	singleString(fs, &service, "service", "链路中只出现一次的服务标签，例如 orders")
	asJSON := fs.Bool("json", false, "输出 JSON 摘要，最多列出三段最长空白")
	if err := parseLocal(ctx, fs, args, out); err != nil {
		return err
	}
	if path == "" || trace == "" || !servicePattern.MatchString(service) {
		return errors.New("请指定脱敏导出文件、链路标识和服务标签，详见 explain-trace -h")
	}
	report, err := readExport(path, func(r io.Reader) (correlation.Report, error) {
		return correlation.Replay(r, trace)
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var step *correlation.Step
	for i := range report.Steps {
		if report.Steps[i].Service != service {
			continue
		}
		if step != nil {
			return errors.New("该服务在所选链路有多次调用，无法唯一确定分析对象")
		}
		step = &report.Steps[i]
	}
	if step == nil {
		return errors.New("所选链路未找到该服务")
	}
	r := explainStep(*step)
	if *asJSON {
		return json.NewEncoder(out).Encode(r)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s 单次调用总耗时 %d ms，直接子调用覆盖并集 %d ms，未覆盖 %d ms。\n",
		r.Service, r.Duration, r.Covered, r.Uncovered)
	if r.GapCount > 0 {
		fmt.Fprintf(&b, "共 %d 段空白，按时长列出前 %d 段，%s。\n", r.GapCount, len(r.Largest), r.Origin)
		for _, g := range r.Largest {
			fmt.Fprintf(&b, "[%d, %d) ms，持续 %d ms\n", g.Start, g.End, g.Duration)
		}
	}
	fmt.Fprintf(&b, "%s\n下一步%s\n", r.Limit, r.Next)
	_, err = io.WriteString(out, b.String())
	return err
}

// Replay computes the union of direct children. Rank the resulting gaps
// without changing the reported service interval or exposing other steps.
func explainStep(s correlation.Step) traceExplanation {
	gaps := make([]traceGap, len(s.Gaps))
	for i, g := range s.Gaps {
		gaps[i] = traceGap{Interval: g, Duration: g.End - g.Start}
	}
	slices.SortStableFunc(gaps, func(a, b traceGap) int { return cmp.Compare(b.Duration, a.Duration) })
	r := traceExplanation{
		Service: s.Service, Duration: s.Duration, Covered: s.Covered, Uncovered: s.Uncovered,
		GapCount: len(gaps), Largest: gaps[:min(3, len(gaps))], Origin: "以网关收到请求为 0 ms",
		Limit: "未覆盖仅表示该时段没有记录到直接子调用，无法据此确定耗时原因。",
		Next:  "核对耗时最长的直接子调用及其内部时间线。",
	}
	if len(gaps) > 0 {
		r.Next = fmt.Sprintf("核对同一请求在 [%d, %d) ms 前后的应用事件，确认时钟一致并检查是否缺少调用记录。", gaps[0].Start, gaps[0].End)
	}
	return r
}

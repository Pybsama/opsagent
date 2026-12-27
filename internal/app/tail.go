package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"github.com/sky-bai/opsagent/internal/logcursor"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

// Output contains only byte offsets and aggregate data. Never marshal Batch,
// which contains the private log bytes, or the options, which include paths.
type tailReport struct {
	Source  string            `json:"source"`
	Start   int64             `json:"start_offset"`
	End     int64             `json:"end_offset"`
	More    bool              `json:"more"`
	Partial bool              `json:"partial"`
	Gap     string            `json:"gap,omitempty"`
	Reader  tailReaderMetrics `json:"reader"`
	Result  any               `json:"result"`
}

const maxTailBatches = 8

type tailConfig struct {
	cursor     logcursor.Options
	source     string
	opts       outcomes.CRIOptions
	threshold  int
	every      time.Duration
	maxBatches int
}

func tailCLI(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("tail", flag.ContinueOnError)
	var c tailConfig
	var mapping outcomeInput
	bindCRIMessage(fs, &c.opts.RequestMessage)
	singleString(fs, &c.source, "source", "cri 或 outcomes（必填），每批输出一行 JSON")
	singleString(fs, &c.cursor.Path, "file", "单服务本地追加日志，首轮从头读取")
	singleString(fs, &c.cursor.Checkpoint, "checkpoint", "专用私有检查点文件（必填），请使用可信目录")
	singleString(fs, &c.opts.Service, "service", "与导出匹配的服务名（必填）")
	singleString(fs, &c.opts.Route, "route", "仅 CRI，精确匹配导出中的路由模板")
	singleString(fs, &c.opts.Method, "method", "仅 CRI，精确匹配请求方法")
	singleString(fs, &mapping.config, "outcome-map", "可选的本地业务结果映射")
	singleString(fs, &c.cursor.ArchivePrefix, "archive-prefix", "启用轮转续读，指定同目录归档文件名前缀，后接正整数，需新检查点")
	singleString(fs, &c.cursor.ArchiveOrder, "archive-order", "归档从旧到新按编号 asc（默认递增）或 desc（.1 最新）")
	bindAPIP95(fs, &c.threshold)
	fs.IntVar(&c.cursor.MaxBytes, "max-bytes", 1<<20, "每批日志字节预算，最大 8 MiB")
	fs.DurationVar(&c.every, "every", 0, "每轮结束后等待 5s 至 24h，省略时只读一批")
	fs.IntVar(&c.maxBatches, "max-batches", maxTailBatches, "仅配合 --every，有积压时每轮最多连续读取的批数（含首批，1 至 8，1 禁用追平）")
	if err := parseLocal(ctx, fs, args, out); err != nil {
		return err
	}
	if c.opts.RequestMessage != "" && (c.source != "cri" || mapping.config != "") ||
		c.cursor.Path == "" || c.cursor.Checkpoint == "" || !servicePattern.MatchString(c.opts.Service) ||
		c.source != "cri" && c.source != "outcomes" || c.source != "cri" && hasFlag(fs, "route", "method", apiP95Flag) ||
		hasFlag(fs, "every") && (c.every < 5*time.Second || c.every > 24*time.Hour) {
		return errors.New("请检查 tail 的来源、服务、日志、检查点及间隔，详见 tail -h")
	}
	if c.maxBatches < 1 || c.maxBatches > maxTailBatches || c.every == 0 && hasFlag(fs, "max-batches") {
		return errors.New("tail --max-batches 仅配合 --every 使用，范围为 1 至 8")
	}
	if c.every == 0 {
		c.maxBatches = 1
	}
	if c.cursor.ArchivePrefix != "" {
		if c.cursor.ArchiveOrder == "" {
			c.cursor.ArchiveOrder = "asc"
		}
		c.cursor.Session = &logcursor.Session{}
		defer c.cursor.Session.Close()
	}
	if err := mapping.load(c.opts.Service); err != nil {
		return err
	}
	c.opts.Batch = true
	c.opts.Mapping = mapping.mapping
	if c.source == "cri" {
		if err := c.opts.Validate(); err != nil {
			return err
		}
	}
	// A different filter or mapping would otherwise skip previously excluded rows.
	c.cursor.Scope = strings.Join([]string{c.source, c.opts.Service, c.opts.Route, c.opts.Method, mapping.scope}, "\x00") + criMessageScope(c.opts.RequestMessage)
	for {
		err := c.consumeRound(ctx, out)
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil
		}
		if err != nil || c.every == 0 {
			return err
		}
		timer := time.NewTimer(c.every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// Keep the checkpoint boundary per batch. A successful emit alone does not
// guarantee a committed cursor, so always wait for Consume before continuing.
func (c tailConfig) consumeRound(ctx context.Context, out io.Writer) error {
	for i := 0; i < c.maxBatches; i++ {
		var more bool
		err := logcursor.Consume(ctx, c.cursor, func(b logcursor.Batch) error {
			more = b.PendingFiles > 0 || b.More && b.End > b.Start
			return c.emit(ctx, b, i+1, out)
		})
		if err != nil || !more {
			return err
		}
	}
	return nil
}

func (c tailConfig) emit(ctx context.Context, b logcursor.Batch, batch int, out io.Writer) error {
	report := tailReport{Source: c.source, Start: b.Start, End: b.End, More: b.More, Partial: b.Partial, Gap: b.Gap}
	var summary outcomes.Result
	if len(b.Data) > 0 {
		reader := bytes.NewReader(b.Data)
		if c.source == "cri" {
			r, err := readCRI(ctx, reader, c.opts, c.threshold)
			if err != nil {
				return err
			}
			summary = r.Result
			report.Result = r
		} else {
			r, err := outcomes.ReadBatch(ctx, reader, c.opts.Service, c.opts.Mapping)
			if err != nil {
				return err
			}
			summary = r
			report.Result = outcomeReport{Result: r, Signals: outcomeSignals(r.Failure, r.HTTP200Failures, r.Errors5xx, r.Matched)}
		}
	}
	report.Reader = readerMetrics(b, batch, c.maxBatches, summary, time.Now().UTC())
	data, err := json.Marshal(report)
	if err != nil {
		return errors.New("增量汇总编码失败")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data = append(data, '\n')
	if n, err := out.Write(data); err != nil || n != len(data) {
		return errors.New("增量汇总写入失败，检查点未推进")
	}
	return nil
}

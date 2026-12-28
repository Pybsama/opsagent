package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/sky-bai/opsagent/internal/logcursor"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

type streamConfig struct {
	discover, showTemplates bool
	rca                     bool
	minRequests             int
	routes                  []streamRoute
	follow                  bool
	prefix, order           string
	maxBytes, maxBatches    int
}

func (s *streamConfig) bind(fs *flag.FlagSet) {
	fs.BoolVar(&s.discover, "cri-discover", false, "自动发现接口，按完整时间窗比较历史 P95，默认满 20 条评估 P95，低流量另行分级")
	fs.BoolVar(&s.rca, "discovery-rca", false, "发现模式按接口保留有限样本，为前 8 个告警或观察接口生成本地初诊，需独立历史库，另加 --ai 才允许云端复核")
	fs.BoolVar(&s.showTemplates, "cri-show-templates", false, "仅用于已确认无敏感信息的路径，允许发现模式在本地显示和保存归一化模板")
	fs.BoolVar(&s.follow, "cri-follow", false, "增量监控 CRI 路由，检查点与分钟统计保存到 --history，默认每 5 秒读取")
	fs.IntVar(&s.minRequests, "cri-min-requests", 1, "每个滚动窗口评估 P95 告警与恢复所需的最少匹配请求数，1 至 20000000，指定路由时不影响 5xx 或业务失败告警，发现模式也限制 5xx")
	fs.Func("cri-routes", "同一日志的 2 至 8 个接口，例如 'checkout=POST /checkout,pay=POST /pay'，仅非敏感别名会写入报告", s.setRoutes)
	singleString(fs, &s.prefix, "archive-prefix", "增量监控的同目录归档前缀，后接正整数")
	singleString(fs, &s.order, "archive-order", "归档从旧到新的编号方向 asc 或 desc，默认 asc")
	fs.IntVar(&s.maxBytes, "max-bytes", 1<<20, "增量监控单批字节上限，最多 8 MiB")
	fs.IntVar(&s.maxBatches, "max-batches", maxTailBatches, "增量监控每轮批数上限，1 至 8")
}

func (c *monitorConfig) configureStream(fs *flag.FlagSet) error {
	s := &c.stream
	usage := errors.New("--cri-follow 需要 --live、--cri-file、--history、--archive-prefix、--api-p95-ms 和路由（--method 配合 --route，或 --cri-routes），请检查增量参数")
	if s.discover {
		if c.ai && (!s.rca || !c.vl.end.IsZero() || c.vl.days > 0) {
			return errors.New("发现模式的 --ai 需要 --discovery-rca，不能用于固定时间或历史回查")
		}
		if !s.follow && !c.vl.enabled || hasFlag(fs, "method", "route", "cri-routes", "outcome-map") || c.window < 5*time.Minute || c.window > time.Hour || time.Hour%c.window != 0 || c.window%time.Minute != 0 {
			return errors.New("--cri-discover 需要 --cri-follow 或 --victorialogs、5 至 60 分钟且整除一小时的窗口，不指定固定路由或 --outcome-map")
		}
		if !hasFlag(fs, "cri-min-requests") {
			s.minRequests = 20
		}
	} else if s.rca {
		return errors.New("--discovery-rca 仅适用于 --cri-discover 或 --victorialogs")
	} else if s.showTemplates {
		return errors.New("--cri-show-templates 仅适用于 --cri-discover")
	}
	if s.minRequests < 1 || s.minRequests > 20_000_000 {
		return errors.New("--cri-min-requests 必须在 1 至 20000000 之间")
	}
	if c.vl.enabled {
		return nil
	}
	if !s.follow {
		if hasFlag(fs, "cri-min-requests", "cri-routes", "archive-prefix", "archive-order", "max-bytes", "max-batches") {
			return usage
		}
		return nil
	}
	if s.order == "" {
		s.order = "asc"
	}
	if len(s.routes) == 0 && !s.discover {
		if c.method == "" || c.route == "" {
			return usage
		}
	} else if hasFlag(fs, "method", "route") {
		return usage
	}
	if c.demo || c.cri == "" || c.history == "" || (!s.discover && c.apiP95MS == 0) ||
		!logcursor.ValidArchivePrefix(s.prefix) || s.order != "asc" && s.order != "desc" ||
		s.maxBytes < 1 || s.maxBytes > 8<<20 || s.maxBatches < 1 || s.maxBatches > maxTailBatches ||
		hasFlag(fs, "sources") {
		return usage
	}
	log, err := filepath.Abs(c.cri)
	if err != nil {
		return usage
	}
	history, err := filepath.Abs(c.history)
	if err != nil || history == log || numberedFile(log, s.prefix) ||
		filepath.Dir(history) == filepath.Dir(log) && numberedFile(history, s.prefix) {
		return usage
	}
	c.cri = log
	if !hasFlag(fs, "every") {
		c.every = 5 * time.Second
	}
	return nil
}

func numberedFile(path, prefix string) bool {
	n, ok := strings.CutPrefix(filepath.Base(path), prefix)
	return ok && n != "" && strings.Trim(n, "0123456789") == ""
}

func (s streamConfig) scope(path string) string {
	if !s.follow {
		return ""
	}
	if s.minRequests > 1 {
		path += fmt.Sprintf("\x00min=%d", s.minRequests)
	}
	return fmt.Sprintf("/follow-v1=%x", sha256.Sum256([]byte(path+"\x00"+s.prefix+"\x00"+s.order)))
}

type streamView struct {
	MinRequests int                 `json:"min_requests,omitempty"`
	minutes     []streamMinutePoint // consumed before the incident is published

	RecoveryAfter *time.Time    `json:"recovery_after,omitempty"`
	OtherRequests int           `json:"other_requests,omitempty"`
	Triage        *streamTriage `json:"triage,omitempty"`
	State         string        `json:"state"`
	HistoryGap    bool          `json:"history_gap"`
	GapReason     string        `json:"gap_reason,omitempty"`
	BacklogBytes  int64         `json:"backlog_bytes"`
	PendingFiles  int           `json:"pending_files"`
	ThresholdMS   int           `json:"threshold_ms"`
	WindowMinutes int           `json:"window_minutes"`
	Slow          int           `json:"slow_requests"`
	Matched       int           `json:"matched"`
	Errors        int           `json:"errors_5xx"`
	P95MS         int           `json:"p95_ms"`
	SlowRate      *float64      `json:"slow_rate"`
	ErrorRate     *float64      `json:"error_5xx_rate"`
}

func (m *monitor) streamRound(ctx context.Context, end time.Time) ([]sourceSample, []string, *streamView) {
	store, v := m.readStream(ctx, end)
	samples, missing, view := m.cfg.streamSample(end, &store.window, v)
	view.minutes = m.cfg.streamMinutes(end, []outcomes.CRIWindow{store.window}, v.State)
	return samples, missing, view
}

// All routes share this one reader, transaction boundary and catch-up budget.
func (m *monitor) readStream(ctx context.Context, end time.Time) (*streamStore, streamView) {
	c := m.cfg
	store := &streamStore{db: m.journal.db}
	opts := c.batchOptions()
	if len(c.stream.routes) > 0 {
		store.windows = make([]outcomes.CRIWindow, len(c.stream.routes))
	}
	v := m.consumeStream(ctx, store, func(reader *bytes.Reader) error {
		if len(store.windows) > 0 {
			return outcomes.AddCRIRoutes(ctx, reader, opts, store.windows, end, c.window)
		}
		return store.window.Add(ctx, reader, opts[0], end, c.window)
	})
	return store, v
}

func (m *monitor) consumeStream(ctx context.Context, store logcursor.LedgerStore, add func(*bytes.Reader) error) streamView {
	c, cfg := m.cfg, m.cfg.stream
	v := streamView{State: "unavailable", WindowMinutes: int(c.window / time.Minute), ThresholdMS: c.apiP95MS}
	if cfg.minRequests > 1 {
		v.MinRequests = cfg.minRequests
	}
	cursor := logcursor.Options{
		Path: c.cri, MaxBytes: cfg.maxBytes, Scope: c.criScope() + c.outcomes.scope,
		ArchivePrefix: cfg.prefix, ArchiveOrder: cfg.order, Session: &m.session, Store: store,
	}
	for i := 0; i < cfg.maxBatches; i++ {
		var batch logcursor.Batch
		err := logcursor.Consume(ctx, cursor, func(b logcursor.Batch) error {
			batch = b
			return add(bytes.NewReader(b.Data))
		})
		// Truncation can be visible even when the replacement is malformed.
		// Record that observation without committing the invalid batch.
		if batch.HistoryGap != "" {
			v.HistoryGap, v.GapReason = true, batch.HistoryGap
		}
		if err != nil {
			return v
		}
		v.BacklogBytes, v.PendingFiles = batch.SnapshotBytes-batch.End, batch.PendingFiles
		if batch.More || batch.PendingFiles > 0 {
			if i+1 < cfg.maxBatches {
				continue
			}
			v.State = "catching_up"
			return v
		}
		if batch.Partial {
			v.State = "partial"
			return v
		}
		break
	}
	v.State = "ready"
	return v
}

func (c monitorConfig) streamSample(end time.Time, window *outcomes.CRIWindow, view streamView) ([]sourceSample, []string, *streamView) {
	v := &view
	missing := []string{"cri"}
	if v.State != "ready" {
		return nil, missing, v
	}

	v.OtherRequests = window.OtherRequests(end)
	latest, _ := window.Summary(end, time.Minute, c.apiP95MS)
	if latest.Matched == 0 && v.OtherRequests > 0 {
		v.State = "idle"
		return nil, missing, v
	}
	result, slow := window.Summary(end, c.window, c.apiP95MS)
	if latest.Matched == 0 {
		v.State = "stale"
		if result.Matched == 0 {
			v.State = "empty"
		}
		return nil, missing, v
	}
	v.State = "ready"
	v.Matched, v.Slow, v.Errors, v.P95MS = result.Matched, slow, result.Errors5xx, result.P95MS
	slowRate, errorRate := float64(slow)/float64(result.Matched), float64(result.Errors5xx)/float64(result.Matched)
	v.SlowRate, v.ErrorRate = &slowRate, &errorRate
	if v.HistoryGap {
		return nil, missing, v
	}
	s := sourceSample{Service: c.service, Source: "cri", Start: end.Add(-c.window), End: end,
		Metrics: criReport{CRIResult: result}.metrics()}
	if v.smallSample() {
		return []sourceSample{s}, missing, v
	}
	return []sourceSample{s}, nil, v
}

func (v *streamView) smallSample() bool {
	return v != nil && v.State == "ready" && v.Matched > 0 && v.Matched < v.MinRequests
}

func (e incident) hasGap() bool {
	return e.Stream != nil && e.Stream.HistoryGap
}

// A historical gap remains open until the operator reconciles the archive
// and begins a new history. A missing source must not re-arm the same alert.
func (e *incident) applyStreamState(last incident) {
	if e.Stream == nil {
		return
	}
	if last.hasGap() {
		e.Stream.HistoryGap, e.Stream.GapReason = true, last.Stream.GapReason
	}
	if !e.hasGap() {
		// Reopening the same file after an interruption can return the
		// original cached window. Require a newer closed minute before
		// announcing recovery, even after a process restart.
		if last.Status == "incomplete" && last.Stream != nil {
			after := last.Stream.RecoveryAfter
			if last.Stream.State == "unavailable" {
				after = &last.At
			}
			if after != nil && (len(e.Samples) == 0 || !e.Samples[0].End.After(*after)) {
				// A sibling may persist this state while this route is unchanged.
				e.Stream.RecoveryAfter = after
				if e.Status == "ok" {
					e.Status, e.Stream.State = "incomplete", "stale"
					e.Samples, e.Missing = nil, []string{"cri"}
				}
			}
		}
		return
	}
	e.Stream.State = "history_gap"
	e.Status = "alert"
	e.Samples = nil
	e.Missing = []string{"cri"}
	e.Signals = []string{"日志历史可能不完整"}
	e.Findings = []Finding{{Sources: []string{"cri"}, Hypothesis: "日志存在历史缺口风险", Verify: "保留归档并核对业务序号。核实后使用新的监控历史库。"}}
}

func (v streamView) message() string {
	if v.HistoryGap {
		return "\n日志完整性风险 " + v.GapReason
	}
	if v.State != "ready" || v.Matched == 0 {
		if v.Triage != nil {
			return "\n" + v.Triage.Known
		}
		return "\n暂无完整窗口，请核对日志写入和读取进度。"
	}
	note := ""
	if v.smallSample() {
		note = fmt.Sprintf("。样本不足 %d 条，暂不判断 P95 告警或恢复", v.MinRequests)
	}
	return fmt.Sprintf("\n%d 分钟内 %d 次请求，P95 %d ms，达到 %d ms 的 %d 次，5xx 占 %.2f%%",
		v.WindowMinutes, v.Matched, v.P95MS, v.ThresholdMS, v.Slow, 100*float64(v.Errors)/float64(v.Matched)) + note
}

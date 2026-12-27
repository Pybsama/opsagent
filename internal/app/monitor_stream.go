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
	follow               bool
	prefix, order        string
	maxBytes, maxBatches int
}

func (s *streamConfig) bind(fs *flag.FlagSet) {
	fs.BoolVar(&s.follow, "cri-follow", false, "增量监控单条 CRI 路由，检查点与分钟统计保存到 --history，默认每 5 秒读取")
	singleString(fs, &s.prefix, "archive-prefix", "增量监控的同目录归档前缀，后接正整数")
	singleString(fs, &s.order, "archive-order", "归档从旧到新的编号方向 asc 或 desc，默认 asc")
	fs.IntVar(&s.maxBytes, "max-bytes", 1<<20, "增量监控单批字节上限，最多 8 MiB")
	fs.IntVar(&s.maxBatches, "max-batches", maxTailBatches, "增量监控每轮批数上限，1 至 8")
}

func (c *monitorConfig) configureStream(fs *flag.FlagSet) error {
	s := &c.stream
	usage := errors.New("--cri-follow 需要 --live、--cri-file、--history、--archive-prefix、--method、--route 和 --api-p95-ms，请检查增量参数")
	if !s.follow {
		if hasFlag(fs, "archive-prefix", "archive-order", "max-bytes", "max-batches") {
			return usage
		}
		return nil
	}
	if s.order == "" {
		s.order = "asc"
	}
	if c.demo || c.cri == "" || c.history == "" || c.method == "" || c.route == "" || c.apiP95MS == 0 ||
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
	return fmt.Sprintf("/follow-v1=%x", sha256.Sum256([]byte(path+"\x00"+s.prefix+"\x00"+s.order)))
}

type streamView struct {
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
	c, cfg := m.cfg, m.cfg.stream
	v := &streamView{State: "unavailable", WindowMinutes: int(c.window / time.Minute), ThresholdMS: c.apiP95MS}
	missing := []string{"cri"}
	store := &streamStore{db: m.journal.db}
	cursor := logcursor.Options{
		Path: c.cri, MaxBytes: cfg.maxBytes, Scope: c.criScope() + c.outcomes.scope,
		ArchivePrefix: cfg.prefix, ArchiveOrder: cfg.order, Session: &m.session, Store: store,
	}
	opts := outcomes.CRIOptions{Options: outcomes.Options{Service: c.service, Mapping: c.outcomes.mapping},
		Method: c.method, Route: c.route, RequestMessage: c.criMessage, Batch: true}
	for i := 0; i < cfg.maxBatches; i++ {
		var batch logcursor.Batch
		err := logcursor.Consume(ctx, cursor, func(b logcursor.Batch) error {
			batch = b
			return store.window.Add(ctx, bytes.NewReader(b.Data), opts, end, c.window)
		})
		// Truncation can be visible even when the replacement is malformed.
		// Record that observation without committing the invalid batch.
		if batch.HistoryGap != "" {
			v.HistoryGap, v.GapReason = true, batch.HistoryGap
		}
		if err != nil {
			return nil, missing, v
		}
		v.BacklogBytes, v.PendingFiles = batch.SnapshotBytes-batch.End, batch.PendingFiles
		if batch.More || batch.PendingFiles > 0 {
			if i+1 < cfg.maxBatches {
				continue
			}
			v.State = "catching_up"
			return nil, missing, v
		}
		if batch.Partial {
			v.State = "partial"
			return nil, missing, v
		}
		break
	}
	v.OtherRequests = store.window.OtherRequests(end)
	latest, _ := store.window.Summary(end, time.Minute, c.apiP95MS)
	if latest.Matched == 0 && v.OtherRequests > 0 {
		v.State = "idle"
		return nil, missing, v
	}
	result, slow := store.window.Summary(end, c.window, c.apiP95MS)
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
	return []sourceSample{s}, nil, v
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
		if e.Status == "ok" && last.Status == "incomplete" && last.Stream != nil &&
			last.Stream.State == "unavailable" && len(e.Samples) == 1 &&
			!e.Samples[0].End.After(last.At) {
			e.Status, e.Stream.State = "incomplete", "stale"
			e.Samples, e.Missing = nil, []string{"cri"}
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
	return fmt.Sprintf("\n%d 分钟内 %d 次请求，P95 %d ms，达到 %d ms 的 %d 次，5xx 占 %.2f%%",
		v.WindowMinutes, v.Matched, v.P95MS, v.ThresholdMS, v.Slow, 100*float64(v.Errors)/float64(v.Matched))
}

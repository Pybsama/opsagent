package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/sky-bai/opsagent/pkg/victorialogs"
	bolt "go.etcd.io/bbolt"
)

type queryStats struct {
	Queries       int   `json:"queries"`
	CacheHits     int   `json:"cache_hits"`
	Rows          int   `json:"rows"`
	Bytes         int64 `json:"bytes"`
	ElapsedMS     int64 `json:"elapsed_ms"`
	FailedQueries int   `json:"failed_queries"`
}
type victoriaInput struct {
	unpack                                  bool
	endText                                 string
	end                                     time.Time
	messageField, namespaceField, namespace string
	enabled                                 bool
	field                                   string
	delay                                   time.Duration
	days                                    int
	client                                  victorialogs.Config
}

func (v *victoriaInput) bind(fs *flag.FlagSet) {
	fs.BoolVar(&v.unpack, "vl-unpack-json", false, "在日志平台从 _msg 内的 JSON 提取结构化请求字段")
	singleString(fs, &v.endText, "vl-end", "仅单次只读回放，指定 RFC3339 整分钟窗口终点，不可通知")
	fs.BoolVar(&v.enabled, "victorialogs", false, "从 OPSAGENT_VICTORIALOGS_URL 只读查询接口，使用历史基线自动发现异常")
	fs.StringVar(&v.field, "vl-service-field", "service", "VictoriaLogs 精确匹配 --service 的字段名")
	fs.StringVar(&v.messageField, "vl-message-field", "", "请求事件字段，默认 message，可选 _msg")
	fs.StringVar(&v.namespaceField, "vl-namespace-field", "", "可选命名空间字段，配合 --vl-namespace 精确筛选")
	fs.StringVar(&v.namespace, "vl-namespace", "", "精确匹配的命名空间值")
	fs.DurationVar(&v.delay, "vl-delay", time.Minute, "等待日志入库后再查询完整窗口，0 至 1 小时")
	fs.IntVar(&v.days, "vl-backfill-days", 0, "仅 --once 可按需查询此前 1 至 7 天同一时段，默认不回查")
}

func (c *monitorConfig) configureVictoria(fs *flag.FlagSet) error {
	v := &c.vl
	if !v.enabled {
		if hasFlag(fs, "vl-unpack-json", "vl-end", "vl-service-field", "vl-delay", "vl-backfill-days", "vl-message-field", "vl-namespace", "vl-namespace-field") {
			return errors.New("请配合 --victorialogs 使用 --vl-* 参数")
		}
		return nil
	}
	if c.demo || c.history == "" || v.field == "" || v.delay < 0 || v.delay > time.Hour ||
		v.days < 0 || v.days > 7 || v.days > 0 && !c.once ||
		c.every < time.Minute || c.every > c.window ||
		hasFlag(fs, "cri-follow", "cri-file", "archive-prefix", "archive-order", "max-bytes", "max-batches", "sources", "nginx-file", "app-log", "outcome-log", "plain-loopback", "memory-limit-bytes") {
		return errors.New("--victorialogs 需要 --live、--service 和独立 --history，仅使用一个日志源，每轮间隔 1 分钟至窗口时长，回查仅限 --once")
	}
	if v.endText != "" {
		end, err := time.Parse(time.RFC3339, v.endText)
		if err != nil || !c.once || end.Year() < 1971 || end.After(time.Now()) || !end.Equal(end.Truncate(time.Minute)) || hasFlag(fs, "notify", "vl-delay") {
			return errors.New("--vl-end 需要 --once、过去的整分钟时间，不能与 --notify 或 --vl-delay 同用")
		}
		v.end = end.UTC()
	}
	v.client = victorialogs.Config{
		UnpackJSON: v.unpack, Business: c.rules.business,
		Endpoint: os.Getenv("OPSAGENT_VICTORIALOGS_URL"), Token: os.Getenv("OPSAGENT_VICTORIALOGS_TOKEN"),
		Field: v.field, Service: c.service, Message: c.criMessage, MessageField: v.messageField,
		Namespace: v.namespace, NamespaceField: v.namespaceField,
	}
	if err := v.client.Validate(); err != nil {
		return err
	}
	c.stream.discover = true
	return nil
}

func (c monitorConfig) victoriaScope() string {
	v := c.vl
	binding := fmt.Sprintf("%s\x00%s/%s/%s/%s\x00%d\x00%d", v.client.Endpoint, v.field, v.messageField, v.namespaceField, v.namespace, v.delay, c.stream.minRequests)
	if v.unpack {
		binding += "/unpack-json"
	}
	if !v.end.IsZero() {
		binding += "/replay=" + v.end.Format(time.RFC3339)
	}
	return fmt.Sprintf("%s/vl-v1=%x", c.criScope(), sha256.Sum256([]byte(binding)))
}

// Query only closed, not-yet-cached slots. A successful empty response is
// cached too. One-shot backfill is explicit and never scans an entire day.
func (v victoriaInput) read(ctx context.Context, s *discoveryStore, stats *queryStats) string {
	var missing []time.Time
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(discoveryBucket))
		for i := 0; i <= v.days; i++ {
			start := s.end.Add(-s.width - time.Duration(i)*24*time.Hour)
			slot, err := loadSlot(b, start.Unix())
			if err != nil {
				return err
			}
			if slot == nil {
				missing = append(missing, start)
			} else {
				stats.CacheHits++
			}
		}
		return nil
	})
	if err != nil {
		return "unavailable"
	}
	if len(missing) == 0 {
		return "ready"
	}
	s.delta = make(map[int64]*discoverySlot)
	for _, start := range missing {
		s.delta[start.Unix()] = &discoverySlot{}
		stats.Queries++
		started := time.Now()
		usage, err := v.client.ReadMeasured(ctx, start, start.Add(s.width), s.visit)
		stats.ElapsedMS += time.Since(started).Milliseconds()
		stats.Rows += usage.Rows
		stats.Bytes += usage.Bytes
		if err != nil {
			stats.FailedQueries++
		}
		if errors.Is(err, victorialogs.ErrLimit) {
			return "capacity"
		}
		if err != nil {
			return "unavailable"
		}
	}
	if ctx.Err() != nil || s.save(nil, nil) != nil {
		return "unavailable"
	}
	return "ready"
}

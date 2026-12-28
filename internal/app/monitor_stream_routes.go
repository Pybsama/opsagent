package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

type streamRoute struct {
	label, method, path string
}

// Labels are operator-supplied, non-sensitive names. Never use request-derived
// paths for journal keys, notification text, or model inputs.
func (s *streamConfig) setRoutes(value string) error {
	usage := errors.New("请指定 2 至 8 个接口，例如 checkout=POST /checkout,pay=POST /pay，别名和方法路径组合均不可重复")
	if len(s.routes) != 0 || len(value) > 8192 {
		return usage
	}
	parts := strings.Split(value, ",")
	if len(parts) < 2 || len(parts) > 8 {
		return usage
	}
	var routes []streamRoute
	for _, part := range parts {
		label, match, ok := strings.Cut(strings.TrimSpace(part), "=")
		method, path, space := strings.Cut(match, " ")
		if !ok || !space || !servicePattern.MatchString(label) || len(label) > 32 || method == "" || path == "" {
			return usage
		}
		for _, r := range routes {
			if label == r.label || (r.method == method && r.path == path) {
				return usage
			}
		}
		routes = append(routes, streamRoute{label, method, path})
	}
	// The same order indexes both the journal and the persisted windows.
	slices.SortFunc(routes, func(a, b streamRoute) int { return strings.Compare(a.label, b.label) })
	s.routes = routes
	return nil
}

func (s streamConfig) routeKey() string {
	var key strings.Builder
	for _, r := range s.routes {
		fmt.Fprintf(&key, "%s=%s %s\n", r.label, r.method, r.path)
	}
	return key.String()
}

func (c monitorConfig) batchOptions() []outcomes.CRIOptions {
	base := outcomes.CRIOptions{Options: outcomes.Options{Service: c.service, Mapping: c.outcomes.mapping}, Method: c.method, Route: c.route, RequestMessage: c.criMessage, Batch: true}
	if len(c.stream.routes) == 0 {
		return []outcomes.CRIOptions{base}
	}
	opts := make([]outcomes.CRIOptions, len(c.stream.routes))
	for i, r := range c.stream.routes {
		opts[i] = base
		opts[i].Method, opts[i].Route = r.method, r.path
	}
	return opts
}

func (m *monitor) routeRound(ctx context.Context, end time.Time) (incident, error) {
	store, view := m.readStream(ctx, end)
	return m.evaluateRoutes(ctx, end, time.Now().UTC(), store.windows, view)
}

// Each route uses its own previous transition and cooldown. One journal entry
// records the whole round whenever any route changes, including idle routes.
func (m *monitor) evaluateRoutes(ctx context.Context, end, at time.Time, windows []outcomes.CRIWindow, view streamView) (incident, error) {
	m.evaluateMu.Lock()
	defer m.evaluateMu.Unlock()
	snapshot := m.journal.snapshot()
	prior := snapshot.Incidents
	var shared incident
	if len(prior) > 0 {
		shared = prior[0]
	}
	// Source-only notices never replace the last business evidence.
	for len(prior) > 0 && prior[0].CRITailEvent == "partial" {
		prior = prior[1:]
	}
	var last []incident
	routes := m.cfg.stream.routes
	if len(prior) > 0 {
		last = prior[0].CRIRoutes
		if len(last) != len(routes) {
			return incident{}, errJournal
		}
		for i, r := range routes {
			if last[i].RouteLabel != r.label || last[i].Stream == nil {
				return incident{}, errJournal
			}
		}
	}
	if len(windows) != len(routes) || len(routes) == 0 {
		return incident{}, errJournal
	}
	group := incident{At: at, Service: m.cfg.service, Sources: m.cfg.sources, Status: "ok", AIStatus: "disabled", NotifyStatus: "disabled", Signals: []string{}, Findings: []Finding{}, Samples: []sourceSample{}}
	if m.cfg.notify.Channel != "" {
		group.NotifyStatus = "skipped"
	}
	if m.cfg.ai {
		group.AIStatus = "skipped"
	}
	// A closed line may be followed by more than a batch of new data.
	// Keep an open source incident until the reader reaches a full snapshot.
	sharedWait := view.State == "partial" || (shared.CRITailEvent == "partial" && view.State == "catching_up")
	for i, r := range routes {
		var prev incident
		if len(last) > 0 {
			prev = last[i]
		}
		samples, missing, stream := m.cfg.streamSample(end, &windows[i], view)
		e, err := m.transition(ctx, at, samples, missing, stream, prev, r.label, sharedWait)
		if err != nil {
			return incident{}, err
		}
		group.includeRoute(e)
	}
	// The archive belongs to the source. Issue one shared integrity warning,
	// not one alert for every endpoint in the same file.
	first := group.CRIRoutes[0]
	group.LastAlert = shared.LastAlert
	if first.hasGap() {
		group.Signals = first.Signals
		if first.Changed && m.cfg.notify.Channel != "" && ctx.Err() == nil {
			first.RouteLabel = ""
			group.NotifyStatus = "sent"
			if err := m.send(ctx, m.cfg.notify, first.message()); err != nil {
				group.NotifyStatus = "failed"
			}
		}
	} else if err := m.sharedTail(ctx, &group, shared, snapshot.CRITrend, view.State); err != nil {
		return group, err
	}
	if m.cfg.ai {
		group.AIBudget = m.budget.snapshot(m.cfg.budget, m.cfg.outputLimit())
	}
	if ctx.Err() != nil {
		return group, ctx.Err()
	}
	points := m.cfg.streamMinutes(end, windows, view.State)
	views := make([]*streamView, len(group.CRIRoutes))
	for i := range views {
		views[i] = group.CRIRoutes[i].Stream
	}
	return group, m.journal.recordWithTrend(group, finalizeTrend(points, views))
}

func (group *incident) includeRoute(e incident) {
	group.CRIRoutes = append(group.CRIRoutes, e)
	if e.Changed && !group.Changed {
		group.Changed, group.ID = true, e.ID
	}
	if len(e.Missing) > 0 {
		group.Missing = []string{"cri"}
	}
	if e.NotifyStatus == "failed" || e.NotifyStatus == "sent" && group.NotifyStatus != "failed" {
		group.NotifyStatus = e.NotifyStatus
	}
	if e.AIStatus != "skipped" && e.AIStatus != "disabled" {
		group.AIStatus = e.AIStatus
	}
	for _, signal := range e.Signals {
		group.Signals = append(group.Signals, e.RouteLabel+" · "+signal)
	}
	switch e.Status {
	case "alert":
		group.Status = "alert"
	case "incomplete":
		if group.Status != "alert" {
			group.Status = "incomplete"
		}
	case "recovered":
		if group.Status == "ok" {
			group.Status = "recovered"
		}
	}
}

// sharedTail confirms an incomplete line on the next poll. The most recent
// trend point is committed with the journal, so --once and restarts use the
// same debounce rule as a continuously running monitor.
func (m *monitor) sharedTail(ctx context.Context, group *incident, prev incident, trend []streamMinutePoint, state string) error {
	channel := m.cfg.notify.Channel
	open := prev.CRITailEvent == "partial"
	var text string
	switch {
	case state == "catching_up" && open:
		group.Pending, group.OpenNotice = prev.Pending, prev.OpenNotice
		return nil
	case state == "partial":
		if len(trend) == 0 || len(trend[len(trend)-1].Routes) == 0 || trend[len(trend)-1].Routes[0].State != "partial" {
			return nil
		}
		cooled := prev.LastAlert == nil || !group.At.Before(prev.LastAlert.Add(m.cfg.cooldown))
		if open && (!prev.Pending || !cooled || channel == "") {
			group.Pending, group.OpenNotice = prev.Pending, prev.OpenNotice
			return nil
		}
		if err := group.markChanged(); err != nil {
			return err
		}
		group.CRITailEvent = "partial"
		if channel == "" {
			return nil
		}
		if !cooled {
			group.Pending = true
			return nil
		}
		group.LastAlert = &group.At
		text = "共享日志连续两轮末行不完整，请核对写入进度。各接口暂缺完整证据。"
	case state == "ready" && open:
		if err := group.markChanged(); err != nil {
			return err
		}
		group.CRITailEvent = "complete"
		if channel == "" || prev.OpenNotice != channel {
			return nil
		}
		text = "共享日志末行已补齐。各接口状态请查看最新检查。"
	default:
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	msg := fmt.Sprintf("OpsAgent · %s · %s\n%s UTC", group.Service, text, group.At.UTC().Format("2006-01-02 15:04:05"))
	if err := m.send(ctx, m.cfg.notify, msg); err != nil {
		group.NotifyStatus = "failed"
	} else {
		if group.NotifyStatus != "failed" {
			group.NotifyStatus = "sent"
		}
		if state == "partial" {
			group.OpenNotice = channel
		}
	}
	return nil
}

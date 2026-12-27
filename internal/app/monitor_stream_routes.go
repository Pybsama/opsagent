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
	prior := m.journal.snapshot().Incidents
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
	for i, r := range routes {
		var prev incident
		if len(last) > 0 {
			prev = last[i]
		}
		samples, missing, stream := m.cfg.streamSample(end, &windows[i], view)
		e, err := m.transition(ctx, at, samples, missing, stream, prev, r.label)
		if err != nil {
			return incident{}, err
		}
		group.includeRoute(e)
	}
	// The archive belongs to the source. Issue one shared integrity warning,
	// not one alert for every endpoint in the same file.
	first := group.CRIRoutes[0]
	if first.hasGap() {
		group.Signals = first.Signals
		if first.Changed && m.cfg.notify.Channel != "" && ctx.Err() == nil {
			first.RouteLabel = ""
			group.NotifyStatus = "sent"
			if err := m.send(ctx, m.cfg.notify, first.message()); err != nil {
				group.NotifyStatus = "failed"
			}
		}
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

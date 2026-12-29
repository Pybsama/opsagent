package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
)

func TestDiscoveryNoticeBoundaries(t *testing.T) {
	const id = "r-1234567890123456"
	var notices []string
	m := monitor{cfg: monitorConfig{service: "orders", notify: notify.Config{Channel: "feishu"}}, send: func(_ context.Context, _ notify.Config, msg string) error {
		notices = append(notices, msg)
		return nil
	}}
	var last incident
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	step := func(d *discoveryReport, status string, count int) {
		t.Helper()
		e, err := m.discoveryTransition(context.Background(), at, d, last)
		if err != nil || e.Status != status || len(notices) != count {
			t.Fatal(err, e.Status, len(notices))
		}
		last = e
		at = at.Add(time.Minute)
	}
	alert := aiAlert(id)
	alert.Routes[0].MaxMS = 1937
	step(alert, "alert", 1)
	want := "OpsAgent · orders · 异常\n2026-01-01 00:00:00 UTC\n发现 1 个异常接口、" + id + " P95 1800 ms，最大 1937 ms，5xx 0/21"
	if notices[0] != want {
		t.Fatal("unexpected alert projection")
	}
	last.RouteLabel = "private-label"
	last.Findings = []Finding{{Hypothesis: "private-hypothesis", Verify: "private-check"}}
	last.Discovery.Routes[0].RCA.Review = &discoveryReview{NextCheck: "private-check"}
	if last.discoveryNotice() != want {
		t.Fatal("notice exposed local details")
	}
	step(aiAlert(id), "alert", 1)
	step(&discoveryReport{State: "unavailable", Open: last.Discovery.Open, Unresolved: []string{id}}, "incomplete", 1)
	step(aiAlert(id), "alert", 1)
	step(&discoveryReport{State: "ready"}, "recovered", 2)
	if !strings.Contains(notices[1], "已恢复") || strings.Contains(notices[1], id) {
		t.Fatal("incorrect recovery projection")
	}
	step(&discoveryReport{State: "ready"}, "ok", 2)
}

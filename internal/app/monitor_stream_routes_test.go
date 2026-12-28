//go:build linux || darwin

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

const threeRoutes = "pay=POST /pay,checkout=POST /checkout,search=GET /search"

func routeArgs(dir, spec string) []string {
	args := streamArgs(dir)
	var keep []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--method" || args[i] == "--route" {
			i++
			continue
		}
		keep = append(keep, args[i])
	}
	return append(keep, "--cri-routes", spec)
}

func TestCRIRoutesOptions(t *testing.T) {
	dir := t.TempDir()
	parse := func(args []string) (monitorConfig, error) {
		return parseMonitor(context.Background(), args, io.Discard)
	}
	for _, spec := range []string{
		"", "a=GET /a", "a=GET /a,a=POST /a", "a=GET /a,b=GET /a",
		"a=GET /a,b=post /a", "a=GET /a,b=POST /a?credential", "a=GET /a,b=GET /:id",
		"a=GET /a,/b=GET /b", "a=GET /a,b=GET /b,",
		"a=GET /a,b=GET /b,c=GET /c,d=GET /d,e=GET /e,f=GET /f,g=GET /g,h=GET /h,i=GET /i",
	} {
		if _, err := parse(routeArgs(dir, spec)); err == nil {
			t.Fatalf("accepted invalid routes %q", spec)
		}
	}
	for _, extra := range [][]string{{"--method", "GET"}, {"--route", "/other"}, {"--cri-routes", threeRoutes}, {"--sources", "mysql"}} {
		if _, err := parse(append(routeArgs(dir, threeRoutes), extra...)); err == nil {
			t.Fatal(extra)
		}
	}
	if _, err := parse([]string{"--live", "--cri-file", "x", "--service", "svc", "--cri-routes", threeRoutes}); err == nil {
		t.Fatal("accepted outside follow mode")
	}
	cfg, err := parse(routeArgs(dir, "read=GET /checkout,write=POST /checkout"))
	if err != nil || len(cfg.stream.routes) != 2 {
		t.Fatal(err)
	}
}

func payRow(at time.Time, status int) string {
	return strings.Replace(streamInput(at, 90, status), "/checkout", "/pay", 1)
}
func searchRow(at time.Time) string {
	return strings.NewReplacer("POST", "GET", "/checkout", "/search").Replace(streamInput(at, 30, 200))
}

func TestCRIRoutesCLIAndHistory(t *testing.T) {
	dir := t.TempDir()
	at := streamMinute().Add(-time.Second)
	streamWrite(t, dir, streamInput(at, 1800, 200)+payRow(at, 503)+searchRow(at), false)
	run := func(spec string) (incident, error) {
		var out bytes.Buffer
		err := Run(context.Background(), append([]string{"monitor"}, routeArgs(dir, spec)...), &out)
		var e incident
		if err != nil {
			return e, err
		}
		if json.Unmarshal(out.Bytes(), &e) != nil || e.Stream != nil || len(e.CRIRoutes) != 3 || strings.Contains(out.String(), "/checkout") || strings.Contains(out.String(), "not-for-storage") || strings.Contains(out.String(), dir) {
			t.Fatal(out.String())
		}
		return e, nil
	}
	for i, spec := range []string{threeRoutes, "search=GET /search,pay=POST /pay,checkout=POST /checkout"} {
		e, err := run(spec)
		if err != nil || e.Status != "alert" || e.Changed != (i == 0) {
			t.Fatal(err, e.Status, e.Changed)
		}
		for j, label := range []string{"checkout", "pay", "search"} {
			route := e.CRIRoutes[j]
			if route.RouteLabel != label || route.Stream.Matched != 1 || route.Stream.OtherRequests != 2 || route.Status != []string{"alert", "alert", "ok"}[j] {
				t.Fatal(route)
			}
		}
	}
	for _, changed := range []string{strings.Replace(threeRoutes, "/pay", "/refund", 1), strings.Replace(threeRoutes, "pay=", "charge=", 1)} {
		if _, err := run(changed); !errors.Is(err, errJournal) {
			t.Fatal("scope mismatch", err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "history.db"))
	if err != nil || bytes.Contains(raw, []byte("/checkout")) || bytes.Contains(raw, []byte("not-for-storage")) {
		t.Fatal("history leaked request data", err)
	}
}

func routeMonitor(t *testing.T, dir string, sent *[]string) *monitor {
	t.Helper()
	m := streamMonitor(t, dir, sent)
	m.cfg.method, m.cfg.route = "", ""
	if err := m.cfg.stream.setRoutes(threeRoutes); err != nil {
		t.Fatal(err)
	}
	m.cfg.window = time.Minute
	return m
}

func routeStep(t *testing.T, m *monitor, at time.Time) incident {
	t.Helper()
	ctx := context.Background()
	end := at.Truncate(time.Minute)
	store, view := m.readStream(ctx, end)
	e, err := m.evaluateRoutes(ctx, end, at, store.windows, view)
	if err != nil || len(e.CRIRoutes) != 3 {
		t.Fatal(err, e.Status)
	}
	return e
}

func TestCRIRoutesIndependentAlertsAndRestart(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	at := end.Add(-time.Second)
	step := func(when time.Time) incident {
		m := routeMonitor(t, dir, &sent)
		defer stopStream(m)
		return routeStep(t, m, when)
	}
	streamWrite(t, dir, streamInput(at, 1600, 200)+payRow(at, 503), false)
	e := step(end)
	a, b, c := e.CRIRoutes[0], e.CRIRoutes[1], e.CRIRoutes[2]
	if e.Status != "alert" || !e.Changed || len(e.Missing) != 1 || len(sent) != 2 || !strings.Contains(sent[0], "checkout") || !strings.Contains(sent[1], "pay") || strings.Contains(sent[1], "/pay") {
		t.Fatal(e.Status, sent)
	}
	if a.Stream.P95MS != 1600 || a.Stream.Errors != 0 || b.Stream.P95MS != 90 || b.Stream.Errors != 1 || c.Stream.State != "idle" || c.Stream.OtherRequests != 2 || c.Stream.ErrorRate != nil {
		t.Fatal(a.Stream, b.Stream, c.Stream)
	}
	if e = step(end.Add(time.Second)); e.Changed || len(sent) != 2 {
		t.Fatal("repeated on restart", sent)
	}
	streamWrite(t, dir, streamInput(end, 90, 200)+payRow(end, 503)+searchRow(end), true)
	e = step(end.Add(time.Minute))
	if e.Status != "alert" || e.CRIRoutes[0].Status != "recovered" || e.CRIRoutes[1].Changed || len(sent) != 3 || !strings.Contains(sent[2], "checkout") || !strings.Contains(sent[2], "恢复") {
		t.Fatal(e.Status, sent)
	}
	streamWrite(t, dir, payRow(end.Add(time.Minute), 200), true)
	e = step(end.Add(2 * time.Minute))
	if e.Status != "incomplete" || e.CRIRoutes[1].Status != "recovered" || len(sent) != 4 || !strings.Contains(sent[3], "pay") {
		t.Fatal(e.Status, sent)
	}
}

func TestCRIRoutesCooldownSurvivesSiblingTransition(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	var sent []string
	for i := 0; i <= 10; i++ {
		at := end.Add(time.Duration(i) * time.Minute)
		ms := 1600
		if i == 1 {
			ms = 100
		}
		code := 200
		if i >= 3 {
			code = 503
		}
		streamWrite(t, dir, streamInput(at.Add(-time.Second), ms, 200)+payRow(at.Add(-time.Second), code), true)
		m := routeMonitor(t, dir, &sent)
		e := routeStep(t, m, at)
		stopStream(m)
		if e.CRIRoutes[0].Pending != (i >= 2 && i < 10) {
			t.Fatal(i, e.CRIRoutes[0])
		}
	}
	if len(sent) != 4 || !strings.Contains(sent[2], "pay") || !strings.Contains(sent[3], "checkout") {
		t.Fatal(sent)
	}
}

func TestCRIRoutesSharedBacklogRotationAndGap(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	at := end.Add(-time.Second)
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	row := streamInput(at, 70, 200)
	streamWrite(t, dir, row+payRow(at, 200)+searchRow(at), false)
	m.cfg.stream.maxBytes, m.cfg.stream.maxBatches = len(row), 1
	e := routeStep(t, m, end)
	for _, r := range e.CRIRoutes {
		if r.Stream.State != "catching_up" || r.Stream.BacklogBytes != int64(len(payRow(at, 200)+searchRow(at))) {
			t.Fatal(r.Stream)
		}
	}
	if err := os.Rename(filepath.Join(dir, "orders.log"), filepath.Join(dir, "archive-1")); err != nil {
		t.Fatal(err)
	}
	streamWrite(t, dir, row+searchRow(at), false)
	m.cfg.stream.maxBytes, m.cfg.stream.maxBatches = 1<<20, 8
	e = routeStep(t, m, end)
	for i, want := range []int{2, 1, 2} {
		if e.CRIRoutes[i].Stream.Matched != want || e.CRIRoutes[i].Stream.State != "ready" {
			t.Fatal(e.CRIRoutes[i].Stream)
		}
	}
	before := len(sent)
	streamWrite(t, dir, row, false)
	e = routeStep(t, m, end)
	if e.Status != "alert" || len(sent) != before+1 || !strings.Contains(sent[before], "truncated") {
		t.Fatal(e.Status, sent)
	}
	for _, r := range e.CRIRoutes {
		if !r.hasGap() || r.Status != "alert" {
			t.Fatal(r)
		}
	}
	if e = routeStep(t, m, end.Add(time.Hour)); e.Changed || len(sent) != before+1 {
		t.Fatal(e.Status, sent)
	}
}

func TestCRIRoutesShareModelBudget(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	m.cfg.ai, m.cfg.budget = true, 1
	provider, _ := m.cfg.rankProvider()
	t.Setenv(provider.keyEnv, "fixture")
	calls := 0
	m.transport = cloudTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		for _, word := range []string{"checkout", "pay=", "/pay", "not-for-storage", dir} {
			if bytes.Contains(raw, []byte(word)) {
				t.Fatal("sensitive model input")
			}
		}
		return nil, errors.New("offline")
	})
	streamWrite(t, dir, streamInput(end.Add(-time.Second), 1900, 200)+payRow(end.Add(-time.Second), 502), false)
	e := routeStep(t, m, end)
	if calls != 1 || e.AIBudget == nil || e.AIBudget.Attempts != 1 || e.CRIRoutes[1].AIStatus != "budget" || e.CRIRoutes[2].AIStatus != "skipped" {
		t.Fatal(calls, e.AIBudget, e.CRIRoutes[0].AIStatus, e.CRIRoutes[1].AIStatus)
	}
	if _, err := m.evaluateRoutes(context.Background(), end, end, []outcomes.CRIWindow{}, streamView{}); !errors.Is(err, errJournal) {
		t.Fatal("window count", err)
	}
}

func TestCRIRouteSiblingCannotClearReadFailure(t *testing.T) {
	dir := t.TempDir()
	end := time.Date(2026, 1, 10, 10, 0, 0, 0, time.UTC)
	var sent []string
	m := routeMonitor(t, dir, &sent)
	defer stopStream(m)
	at := end.Add(-time.Second)
	streamWrite(t, dir, streamInput(at, 100, 200)+payRow(at, 503), false)
	routeStep(t, m, end)
	path := filepath.Join(dir, "orders.log")
	if err := os.Rename(path, path+".keep"); err != nil {
		t.Fatal(err)
	}
	if e := routeStep(t, m, end.Add(time.Second)); e.CRIRoutes[0].Stream.State != "unavailable" {
		t.Fatal(e)
	}
	if err := os.Rename(path+".keep", path); err != nil {
		t.Fatal(err)
	}
	// Re-reading the cached pay alert persists the whole group. The checkout
	// sample still predates the read failure on all subsequent polls.
	for i := 2; i < 5; i++ {
		e := routeStep(t, m, end.Add(time.Duration(i)*time.Second))
		if e.CRIRoutes[0].Status != "incomplete" || e.CRIRoutes[1].Status != "alert" {
			t.Fatal(e.CRIRoutes)
		}
	}
	streamWrite(t, dir, streamInput(end, 100, 200), true)
	if e := routeStep(t, m, end.Add(time.Minute)); e.CRIRoutes[0].Status != "recovered" {
		t.Fatal(e)
	}
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func victoriaArgs(t *testing.T, endpoint string) []string {
	t.Helper()
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", endpoint)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "fixture-bearer")
	return []string{"--live", "--service", "orders-api", "--history", filepath.Join(t.TempDir(), "watch.db"), "--victorialogs", "--cri-request-message", "request.done", "--vl-message-field", "_msg", "--vl-namespace-field", "k.namespace", "--vl-namespace", "sandbox"}
}

func TestVictoriaOptions(t *testing.T) {
	args := victoriaArgs(t, "https://example.invalid/prefix")
	parse := func(extra ...string) (monitorConfig, error) {
		return parseMonitor(context.Background(), append(args, extra...), io.Discard)
	}
	c, err := parse()
	if err != nil || c.stream.minRequests != 20 || !c.stream.discover || c.vl.delay != time.Minute {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"--vl-backfill-days", "1"}, {"--once", "--vl-backfill-days", "8"}, {"--vl-delay", "-1m"}, {"--vl-message-field", "_time"}, {"--vl-service-field", "foo *"}, {"--vl-namespace", "x y"}, {"--every", "1s"}, {"--cri-file", "x"}, {"--sources", "redis"}, {"--route", "/x"}, {"--ai"}, {"--demo"}, {"--max-batches", "1"}, {"--victorialogs=false"}} {
		if _, err := parse(bad...); err == nil {
			t.Fatal(bad)
		}
	}
	for _, option := range [][]string{{"--vl-delay", "0s"}, {"--vl-service-field", "app"}, {"--window", "10m"}, {"--cri-min-requests", "5"}, {"--vl-namespace", "other"}, {"--cri-show-templates"}} {
		d, err := parse(option...)
		if err != nil || c.victoriaScope() == d.victoriaScope() {
			t.Fatal(option, err)
		}
	}
}

func TestVictoriaClosedWindows(t *testing.T) {
	end := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		q := r.URL.Query()
		if q.Get("query") != `"service":="orders-api" AND "k.namespace":="sandbox" AND _msg:="request.done" | fields _time,method,path,status,duration` || r.Header.Get("Authorization") != "Bearer fixture-bearer" {
			t.Error("filter or token")
		}
		e, err := time.Parse(time.RFC3339, q.Get("end"))
		if err != nil || e.After(end) || q.Get("start") != e.Add(-5*time.Minute).Format(time.RFC3339) {
			t.Error("unaligned range")
		}
		if n == 2 {
			http.Error(w, "private-diagnostic", http.StatusServiceUnavailable)
			return
		}
		ms := 120
		if e.Equal(end) {
			ms = 800
		}
		for i := 0; i < 20; i++ {
			fmt.Fprintf(w, `{"_time":%q,"method":"GET","path":"/shop/%d?token=PRIVATE","status":"200","duration":"%d"}`+"\n", e.Add(-time.Minute).Format(time.RFC3339), i, ms)
		}
	}))
	defer srv.Close()
	args := append(victoriaArgs(t, srv.URL), "--once", "--vl-backfill-days", "3")
	c, err := parseMonitor(context.Background(), args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	run := func() incident {
		j, err := openJournal(c.history, c.victoriaScope(), false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer j.close()
		m := monitor{cfg: c, journal: j}
		e, err := m.discoveryRound(context.Background(), end.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	if e := run(); e.Status != "incomplete" || e.Discovery.State != "unavailable" || calls.Load() != 2 || e.Discovery.QueryStats.Queries != 2 || e.Discovery.QueryStats.FailedQueries != 1 || e.Discovery.QueryStats.Rows != 20 {
		t.Fatal(e)
	}
	for _, first := range []bool{true, false} {
		e := run()
		if e.Status != "alert" || e.Changed != first || calls.Load() != 6 || len(e.Discovery.Routes) != 1 {
			t.Fatal(e, calls.Load())
		}
		row := e.Discovery.Routes[0]
		if row.Requests != 20 || row.BaselineSource != "same_time" || row.Ratio == nil || *row.Ratio != 6.67 {
			t.Fatal(row)
		}
	}
	raw, err := os.ReadFile(c.history)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{"fixture-bearer", "/shop", "PRIVATE", srv.URL, "private-diagnostic", "sandbox"} {
		if bytes.Contains(raw, []byte(x)) {
			t.Fatal("sensitive journal")
		}
	}
}

func TestVictoriaMonitorCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := r.URL.Query().Get("start")
		fmt.Fprintf(w, `{"_time":%q,"method":"POST","path":"/refund/42","status":"500","duration":"99"}`+"\n", at)
	}))
	defer srv.Close()
	args := append(victoriaArgs(t, srv.URL), "--once", "--cri-min-requests", "1", "--api-p95-ms", "1500", "--window", "10m")
	var out bytes.Buffer
	err := Run(context.Background(), append([]string{"monitor"}, args...), &out)
	var e incident
	if err != nil || json.Unmarshal(out.Bytes(), &e) != nil || e.Status != "alert" || e.Discovery.Source != "victorialogs" || strings.Contains(out.String(), "refund") {
		t.Fatal(err, out.String())
	}
	if err := Run(context.Background(), append(append([]string{"monitor"}, args...), "--vl-namespace", "different"), io.Discard); err == nil {
		t.Fatal("scope mismatch accepted")
	}
}

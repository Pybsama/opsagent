//go:build linux || darwin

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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscoveryRCAVictoriaReplay(t *testing.T) {
	const end = "2025-01-02T12:00:00Z"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || q.Get("end") != end || !strings.HasSuffix(q.Get("query"), "fields _time,method,path,status,duration,code") {
			t.Error("unexpected request or projection")
		}
		for _, event := range []struct{ status, ms, code int }{{200, 6000, 0}, {502, 350, 0}, {200, 150, 987654}} {
			fmt.Fprintf(w, `{"_time":"2025-01-02T11:59:00Z","method":"GET","path":"/private/42?token=SECRET","status":%d,"duration":%d,"code":%d}`+"\n", event.status, event.ms, event.code)
		}
	}))
	defer srv.Close()
	history := filepath.Join(t.TempDir(), "history.db")
	t.Setenv("OPSAGENT_VICTORIALOGS_URL", srv.URL)
	t.Setenv("OPSAGENT_VICTORIALOGS_TOKEN", "")
	policy := policyFixture(t, `{"business_result":{"field":"response.code","success_codes":[0]}}`)
	args := []string{"monitor", "--live", "--once", "--service", "orders", "--victorialogs", "--vl-end", end, "--vl-unpack-json", "--history", history, "--cri-request-message", "done", "--discovery-policy", policy}
	for i := range 2 {
		var out bytes.Buffer
		if err := Run(context.Background(), append(args, "--discovery-rca"), &out); err != nil {
			t.Fatal(err)
		}
		var e incident
		if err := json.Unmarshal(out.Bytes(), &e); err != nil || e.Discovery == nil || len(e.Discovery.Routes) != 1 {
			t.Fatal(err, out.String())
		}
		row := e.Discovery.Routes[0]
		want := []requestEvidence{{6000, 200, "success"}, {350, 502, "success"}, {150, 200, "failure"}}
		if row.RCA == nil || !slices.Equal(row.RCA.Samples, want) || row.Status != "watch" || e.AIStatus != "disabled" || e.Changed != (i == 0) {
			t.Fatal(out.String())
		}
		if calls.Load() != 1 || e.Discovery.QueryStats.CacheHits != i || e.Discovery.QueryStats.Queries != 1-i {
			t.Fatal("RCA repeated a remote query")
		}
		raw, err := os.ReadFile(history)
		if err != nil {
			t.Fatal(err)
		}
		for _, marker := range []string{"/private/", "SECRET", "987654"} {
			if bytes.Contains(raw, []byte(marker)) || bytes.Contains(out.Bytes(), []byte(marker)) {
				t.Fatal("private content in history or report")
			}
		}
	}
	if Run(context.Background(), args, io.Discard) == nil || calls.Load() != 1 {
		t.Fatal("reused an evidence-enabled database with sampling disabled")
	}
}

func TestDiscoveryRCACRIReportLimits(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	for _, args := range [][]string{streamArgs(dir), {"--demo", "--once"}} {
		if _, err := parseMonitor(ctx, append(args, "--discovery-rca"), io.Discard); err == nil {
			t.Fatal("accepted RCA outside discovery")
		}
	}
	args := append(discoveryArgs(dir), "--cri-min-requests", "1", "--api-p95-ms", "500")
	plain, err := parseMonitor(ctx, args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseMonitor(ctx, append(args, "--discovery-rca"), io.Discard)
	if err != nil || plain.criScope() == cfg.criScope() {
		t.Fatal("expected separate storage", err)
	}
	j, err := openJournal(cfg.history, cfg.criScope(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	m := monitor{cfg: cfg, journal: j}
	defer m.session.Close()
	end := time.Now().UTC().Truncate(cfg.window)
	var log strings.Builder
	for i := range 70 {
		line := streamInput(end.Add(-time.Minute), 800+i, 503)
		log.WriteString(strings.Replace(line, "/checkout", fmt.Sprintf("/item%d", i), 1))
	}
	streamWrite(t, dir, strings.TrimSuffix(log.String(), "\n"), false)
	e, err := m.discoveryRound(ctx, end)
	if err != nil || e.Discovery.State != "partial" || len(e.Discovery.Routes) != 0 {
		t.Fatal("diagnosed unfinished data", err)
	}
	streamWrite(t, dir, "\n", true)
	e, err = m.discoveryRound(ctx, end)
	if err != nil || e.Status != "alert" || e.Discovery.AlertCount != 70 || e.Discovery.RCAOmitted != 70-maxDiscoveryRCA || len(e.Discovery.Routes) != 64 {
		t.Fatal("wrong RCA coverage", err)
	}
	for i, row := range e.Discovery.Routes {
		if (row.RCA != nil) != (i < maxDiscoveryRCA) {
			t.Fatal("unexpected diagnosis rank", i)
		}
		if row.RCA != nil && (len(row.RCA.Samples) != 1 || row.RCA.Samples[0].DurationMS != 869-i) {
			t.Fatal("sample belongs to a different route")
		}
	}
	withoutDiscovery := e
	withoutDiscovery.Discovery = nil
	if e.message() != withoutDiscovery.message() {
		t.Fatal("request evidence escaped into notification")
	}
}

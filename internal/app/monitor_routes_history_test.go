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
	"strconv"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/nginxlog"
)

func TestRouteRankingJournalRestart(t *testing.T) {
	ctx := context.Background()
	end := time.Date(2026, 1, 8, 2, 0, 0, 0, time.UTC)
	var log bytes.Buffer
	request := func(at time.Time, route string, ms int) {
		fmt.Fprintf(&log, `{"time_iso8601":%q,"request_method":"GET","uri":"/%s/path-marker?ref=query-marker","status":200,"request_time":%.3f}`+"\n",
			at.Format(time.RFC3339), route, float64(ms)/1000)
	}
	request(end.Add(-7*time.Minute), "orders", 100)
	current := end.Add(-time.Minute)
	request(current, "stock", 400)
	request(current, "stock", 100)
	request(current, "returns", 4100)
	request(current, "orders", 3200)
	request(current, "orders", 600)
	// Items has the highest p99, but ranks behind orders by p95.
	for range 18 {
		request(current, "items", 300)
	}
	request(current, "items", 900)
	request(current, "items", 5200)
	path := nginxExportPath(t, log.String())
	orders := nginxlog.RouteStats{Template: "/orders/:id", Requests: 2, P50MS: 600, P95MS: 3200, P99MS: 3200}
	items := nginxlog.RouteStats{Template: "/items/:id", Requests: 20, P50MS: 300, P95MS: 900, P99MS: 5200}
	stock := nginxlog.RouteStats{Template: "/stock/:id", Requests: 2, P50MS: 100, P95MS: 400, P99MS: 400}
	returns := nginxlog.RouteStats{Template: "/returns/:id", Requests: 1, P50MS: 4100, P95MS: 4100, P99MS: 4100}

	for _, tc := range []struct {
		name           string
		minimum        int
		legacy         bool
		rows, unranked []nginxlog.RouteStats
	}{
		{"ranked, low volume and over limit", 2, false, []nginxlog.RouteStats{orders, items}, []nginxlog.RouteStats{returns, stock}},
		{"empty ranking", 21, false, []nginxlog.RouteStats{}, []nginxlog.RouteStats{stock, items, orders, returns}},
		{"before unranked was saved", 2, true, []nginxlog.RouteStats{orders, items}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "history.db")
			cfg, err := parseMonitor(ctx, []string{
				"--live", "--service", "shop", "--nginx-file", path, "--window", "5m",
				"--rank-routes", "/stock/:id,/items/:id,/orders/:id,/returns/:id",
				"--rank-min-requests", strconv.Itoa(tc.minimum), "--rank-limit", "2",
			}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			m := &monitor{reg: builtins, cfg: cfg}
			s, err := m.readSource(ctx, "api", end)
			if err != nil || s.Ranking == nil {
				t.Fatal("missing route sample", err)
			}
			if tc.legacy {
				// Older journals kept the top rows but no measurements for other routes.
				s.Ranking.Unranked = nil
			}
			m.journal, err = openJournal(db, "shop/api", false, false)
			if err != nil {
				t.Fatal(err)
			}
			e, err := m.evaluate(ctx, end, []sourceSample{s}, nil)
			m.journal.close()
			if err != nil || !e.Changed || e.Status != "alert" {
				t.Fatal("expected a saved alert", err)
			}
			info, err := os.Stat(db)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm()&0077 != 0 {
				t.Skip("filesystem cannot represent a private journal")
			}
			saved, err := os.ReadFile(db)
			if err != nil {
				t.Fatal(err)
			}
			if tc.legacy && bytes.Contains(saved, []byte(`"unranked"`)) {
				t.Fatal("expected a legacy event without unranked samples")
			}

			reader, err := openJournal(db, "", false, true)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.close()
			rec := httptest.NewRecorder()
			reader.handler("localhost").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/api/incidents", nil))
			for _, marker := range []string{"path-marker", "query-marker"} {
				if bytes.Contains(saved, []byte(marker)) || bytes.Contains(rec.Body.Bytes(), []byte(marker)) {
					t.Fatalf("raw request marker %q reached history or the dashboard", marker)
				}
			}
			var view incidentView
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &view) != nil || len(view.Incidents) != 1 {
				t.Fatal("expected a single saved transition after restart")
			}
			got := view.Incidents[0]
			if got.ID != e.ID || !got.At.Equal(end) || len(got.Samples) != 1 || !got.Samples[0].End.Equal(end) {
				t.Fatal("lost transition identity or sample time")
			}
			rank := got.Samples[0].Ranking
			if rank == nil || rank.Minimum != tc.minimum || rank.Limit != 2 || rank.Rows == nil ||
				!slices.Equal(rank.Rows, tc.rows) || !slices.Equal(rank.Unranked, tc.unranked) {
				t.Fatalf("unexpected persisted ranking: %+v", rank)
			}
		})
	}
}

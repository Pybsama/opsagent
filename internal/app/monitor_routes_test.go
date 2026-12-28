package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMonitorRouteRanking(t *testing.T) {
	ctx := context.Background()
	end := time.Date(2026, 1, 8, 2, 0, 0, 0, time.UTC)
	args := []string{"--live", "--service", "orders-api", "--nginx-file", "../../examples/nginx/timed.jsonl", "--window", "30m"}
	for _, tc := range []struct {
		name  string
		flags []string
		want  int
	}{
		{"disabled", nil, -1},
		{"low volume", []string{"--rank-routes", "/orders/:id"}, 0},
		{"threshold", []string{"--rank-routes", "/health,/orders/:id", "--rank-min-requests", "3", "--rank-limit", "1"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestMonitor(t)
			cfg, err := parseMonitor(ctx, append(args, tc.flags...), io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			m.cfg = cfg
			s, err := m.readSource(ctx, "api", end)
			if err != nil || s.Metrics["requests"] != 3 {
				t.Fatal("unexpected service totals", err)
			}
			e, err := m.evaluate(ctx, end, []sourceSample{s}, nil)
			if err != nil || !e.Changed {
				t.Fatal("expected an alert", err)
			}
			rec := httptest.NewRecorder()
			m.journal.handler("localhost").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/api/incidents", nil))
			var view incidentView
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &view) != nil || view.Latest == nil || len(view.Incidents) != 1 || strings.Contains(rec.Body.String(), "/orders/5") {
				t.Fatal("unexpected dashboard data")
			}
			for _, incident := range []*incident{view.Latest, &view.Incidents[0]} {
				rank := incident.Samples[0].Ranking
				if tc.want < 0 {
					if rank != nil || strings.Contains(rec.Body.String(), "route_ranking") {
						t.Fatal("ranking should be opt-in")
					}
					continue
				}
				if rank == nil || rank.Rows == nil || len(rank.Rows) != tc.want {
					t.Fatal("unexpected ranking size")
				}
				if tc.want == 0 && (len(rank.Unranked) != 1 || rank.Unranked[0].Template != "/orders/:id" ||
					rank.Unranked[0].Requests != 3 || rank.Unranked[0].P50MS != 720) {
					t.Fatal("small sample lost before reaching the dashboard")
				}
				if tc.want == 1 {
					row := rank.Rows[0]
					if rank.Minimum != 3 || rank.Limit != 1 || row.Template != "/orders/:id" || row.Requests != 3 || row.P50MS != 720 || row.P95MS != 3200 || row.P99MS != 3200 {
						t.Fatal("unexpected ranking values")
					}
				}
			}
			input, err := e.modelEvidence()
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(input)
			if err != nil || bytes.Contains(data, []byte("/orders")) || strings.Contains(e.message(), "/orders") {
				t.Fatal("route left the dashboard")
			}
		})
	}
}

func TestRouteTrendHistory(t *testing.T) {
	m := newTestMonitor(t)
	start := time.Date(2026, 1, 8, 23, 59, 0, 0, time.UTC)
	for round := 0; round < 4; round++ {
		stepMonitor(t, m, start.Add(time.Duration(round)*time.Minute), round)
		view := m.journal.snapshot()
		if round == 1 && (len(view.Incidents) != 1 || len(view.Latest.Samples[0].Ranking.Rows) != 0) {
			t.Fatal("missing route on a repeated check must not create an incident")
		}
	}
	rec := httptest.NewRecorder()
	m.journal.handler("localhost").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/api/incidents", nil))
	var view incidentView
	if json.Unmarshal(rec.Body.Bytes(), &view) != nil || len(view.Incidents) != 3 || view.Latest == nil ||
		view.Latest.ID != view.Incidents[0].ID {
		t.Fatal("expected the latest transition and three saved events")
	}
	for i, e := range view.Incidents {
		s := e.Samples[0]
		if s.Ranking == nil || !s.End.Equal(e.At) {
			t.Fatal("lost route sample time or ranking")
		}
		rank := s.Ranking
		if i == 1 {
			if len(rank.Rows) != 0 || len(rank.Unranked) != 1 || rank.Unranked[0].Requests >= rank.Minimum {
				t.Fatal("expected a low-volume window")
			}
		} else if len(rank.Rows) != 1 || rank.Rows[0].Template != "/orders/:id" || rank.Rows[0].P95MS != s.Metrics["p95_ms"] {
			t.Fatal("expected the same route before and after recovery")
		}
	}
}

func TestMonitorRejectsIncompatibleRanking(t *testing.T) {
	for _, args := range [][]string{
		{"--demo", "--rank-routes", "/orders/:id"},
		{"--live", "--service", "shop", "--app-log", "events", "--rank-routes", "/orders/:id"},
		{"--live", "--service", "shop", "--nginx-file", "access", "--route", "/a", "--rank-routes", "/a"},
		{"--live", "--service", "shop", "--nginx-file", "access", "--rank-min-requests", "5"},
	} {
		if _, err := parseMonitor(context.Background(), args, io.Discard); err == nil {
			t.Fatal("incompatible ranking arguments accepted")
		}
	}
}

package nginxlog_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/nginxlog"
)

func TestRouteRanking(t *testing.T) {
	ctx := context.Background()
	opts := options()
	opts.Route = ""
	opts.End = time.Date(2026, 1, 8, 16, 2, 0, 0, time.UTC)
	for _, input := range []struct{ name, previous, current string }{{"json", before, after}, {"combined", first, last}} {
		t.Run(input.name, func(t *testing.T) {
			request := func(path, seconds string) string {
				return strings.NewReplacer("/orders/secret", path+"?token=private", "1.001", seconds).Replace(input.current)
			}
			log := strings.Join([]string{
				input.previous,
				request("/orders/secret", "0.100"), request("/orders/another", "1.200"),
				request("/billing/private", "1.200"), request("/billing/other", "0.300"),
				request("/rare/private", "9.999"), request("/unlisted/private", "8.999"),
				request("/orders/latest", "2.000"), request("/orders/latest", "1.500"),
				strings.Replace(request("/orders/late", "7.000"), "16:01:59", "16:02:00", 1),
			}, "\n")
			base, err := nginxlog.Read(ctx, strings.NewReader(log), opts)
			if err != nil {
				t.Fatal(err)
			}
			templates := []string{"/orders/latest", "/orders/:id", "/rare/:id", "/billing/:id"}
			want := []nginxlog.RouteStats{
				{Template: "/orders/latest", Requests: 2, P50MS: 1500, P95MS: 2000, P99MS: 2000},
				{Template: "/billing/:id", Requests: 2, P50MS: 300, P95MS: 1200, P99MS: 1200},
				{Template: "/orders/:id", Requests: 2, P50MS: 100, P95MS: 1200, P99MS: 1200},
			}
			for _, tc := range []struct{ minimum, limit, n int }{{2, 10, 3}, {2, 2, 2}, {3, 10, 0}} {
				rank, err := nginxlog.NewRouteRanking(templates, tc.minimum, tc.limit)
				if err != nil {
					t.Fatal(err)
				}
				got, rows, err := rank.Read(ctx, strings.NewReader(log), opts)
				if err != nil || got != base || rows == nil || !slices.Equal(rows, want[:tc.n]) {
					t.Fatalf("min=%d limit=%d: unexpected ranking or changed totals: %v", tc.minimum, tc.limit, err)
				}
				if _, partial, err := rank.Read(ctx, strings.NewReader(log+"\nbroken"), opts); err == nil || partial != nil {
					t.Fatal("returned partial ranking")
				}
			}
			rank, err := nginxlog.NewRouteRanking(append(templates, "/absent"), 2, 2)
			if err != nil {
				t.Fatal(err)
			}
			got, rows, other, err := rank.ReadWithUnranked(ctx, strings.NewReader(log), opts)
			rare := nginxlog.RouteStats{Template: "/rare/:id", Requests: 1, P50MS: 9999, P95MS: 9999, P99MS: 9999}
			if err != nil || got != base || !slices.Equal(rows, want[:2]) ||
				len(other) != 2 || !slices.Contains(other, rare) || !slices.Contains(other, want[2]) {
				t.Fatal("expected only the low-volume and below-cutoff observations outside the ranking")
			}
			if _, rows, other, err := rank.ReadWithUnranked(ctx, strings.NewReader(log+"\nbroken"), opts); err == nil || rows != nil || other != nil {
				t.Fatal("returned partial route history")
			}
		})
	}
}

func TestRouteRankingConfig(t *testing.T) {
	for _, tc := range []struct {
		templates  []string
		min, limit int
	}{
		{nil, 1, 1}, {[]string{""}, 1, 1}, {[]string{"/a", "/a"}, 1, 1}, {[]string{"/a?token=private"}, 1, 1},
		{[]string{"/a"}, 0, 1}, {[]string{"/a"}, 1, 0}, {[]string{"/a"}, 1, 21},
		{[]string{"/" + strings.Repeat("a", 128)}, 1, 1}, {make([]string, 33), 1, 1},
	} {
		if _, err := nginxlog.NewRouteRanking(tc.templates, tc.min, tc.limit); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("unsafe configuration or error")
		}
	}
}

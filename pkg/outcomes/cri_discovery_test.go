package outcomes_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sky-bai/opsagent/pkg/applog"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func scanRequests(t *testing.T, message string, lines ...string) []outcomes.CRIRequestSample {
	t.Helper()
	var got []outcomes.CRIRequestSample
	err := outcomes.ScanCRIRequests(context.Background(), strings.NewReader(strings.Join(lines, "\n")), "labels", message,
		func(s outcomes.CRIRequestSample) error {
			got = append(got, s)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestScanCRIRequestsDiscovery(t *testing.T) {
	route := func(path string) string { return strings.Replace(criRow, "/orders/:id", path, 1) }
	got := scanRequests(t, "", criRow, route("/orders/:orderKey"), route("/orders/314?key=secret"),
		route(`/orders/0009\u003fkey=secret`), route("/orders/aBcD1234-1234-1234-1234-000000000000"),
		route("/orders/ffeeddcc"), route("/orders/opaque_key123456"),
		route("/orders/abcdefghijklmnopqrstuvwxyz"))
	want := outcomes.CRIRequestSample{
		At: time.Date(2026, 1, 8, 1, 0, 0, 0, time.UTC),
		ID: "r-08915d47ee882c5a", Method: "POST", Template: "/orders/:id", DurationMS: 120, Status: 200,
	}
	if len(got) != 8 {
		t.Fatal(len(got))
	}
	for _, s := range got {
		if s != want {
			t.Fatal(s)
		}
	}
	data, err := json.Marshal(want)
	if err != nil || strings.Contains(string(data), "orders") || strings.Contains(string(data), "POST") ||
		!strings.Contains(string(data), want.ID) {
		t.Fatalf("bad serialized sample %s, %v", data, err)
	}
	other := scanRequests(t, "", strings.Replace(criRow, "POST", "GET", 1), route("/v1/orders/"), route("/"))
	if len(other) != 3 || other[0].ID == want.ID || other[1].ID == want.ID ||
		other[1].Template != "/v1/orders/" || other[2].Template != "/" {
		t.Fatal(other)
	}
	// Query stripping must not change the strict exact-route API.
	rejectCRI(t, strings.NewReader(route("/orders/42?key=secret")), outcomes.CRIOptions{Options: options()})
}

func TestScanCRIRequestsMixed(t *testing.T) {
	line := strings.NewReplacer("/checkout", "/orders/999?key=secret", "200,", "503,", `"duration":0`, `"duration":42`).Replace(accessLine)
	got := scanRequests(t, "request.done",
		criTime+" stdout F startup: request.done",
		criTime+` stdout F {"message":"other","data":{"message":"request.done"}}`,
		line, strings.Replace(accessLine, criTime, "2026-01-08T00:59:59.100Z", 1))
	if len(got) != 2 || got[0].ID != "r-08915d47ee882c5a" || got[0].Template != "/orders/:id" ||
		got[0].DurationMS != 42 || got[0].Status != 503 || got[1].Template != "/checkout" ||
		!got[1].At.Before(got[0].At) || got[1].At.Nanosecond() != 100000000 {
		t.Fatal(got)
	}
	if len(scanRequests(t, "")) != 0 || len(scanRequests(t, "another", accessLine)) != 0 {
		t.Fatal("unexpected records")
	}
}

func TestScanCRIRequestsRejectsInvalidInput(t *testing.T) {
	visit := func(outcomes.CRIRequestSample) error {
		t.Fatal("invalid input visited")
		return nil
	}
	reject := func(r io.Reader, service, msg string) {
		t.Helper()
		err := outcomes.ScanCRIRequests(context.Background(), r, service, msg, visit)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected redacted error, got %v", err)
		}
	}
	reject(nil, "labels", "")
	reject(iotest.ErrReader(errors.New("secret")), "labels", "")
	reject(strings.NewReader(""), "bad service secret", "")
	reject(strings.NewReader(""), "labels", "bad message secret")
	reject(strings.NewReader(strings.Repeat("x", applog.MaxLineBytes)), "labels", "request.done")
	reject(strings.NewReader(strings.Repeat(criTime+" stdout F "+strings.Repeat("x", 8192)+"\n", 1024)), "labels", "request.done")
	if err := outcomes.ScanCRIRequests(context.Background(), strings.NewReader(""), "labels", "", nil); err == nil {
		t.Fatal("nil visitor accepted")
	}
	for _, row := range []string{
		strings.Replace(criRow, "labels", "secret", 1),
		strings.Replace(criRow, criTime, "secret", 1),
		strings.Replace(criRow, "POST", strings.Repeat("A", 17), 1),
		strings.Replace(criRow, "/orders/:id", `/a?secret","route":"/a`, 1),
		strings.Replace(criRow, "120", "120.5", 1),
	} {
		reject(strings.NewReader(row), "labels", "")
	}
	for _, path := range []string{"/../secret", "/a//secret", "/secret%2F123", "/secret#foo", "/secret@x",
		"/" + strings.Repeat("a", 129), strings.Repeat("/a", 33), strings.Repeat("/"+strings.Repeat("x", 128), 4)} {
		reject(strings.NewReader(strings.Replace(accessLine, "/checkout", path, 1)), "labels", "request.done")
	}
	for _, row := range []string{
		"secret stdout F startup", criTime + " stdout P secret", criTime + ` stdout F {"message":"request.done"}`,
		criTime + ` stderr F {"service":"secret","message":"other"}`,
	} {
		reject(strings.NewReader(row), "labels", "request.done")
	}
}

func TestScanCRIRequestsStop(t *testing.T) {
	sentinel := errors.New("secret")
	calls := 0
	err := outcomes.ScanCRIRequests(context.Background(), strings.NewReader(criRow+"\n"+criRow), "labels", "",
		func(outcomes.CRIRequestSample) error {
			calls++
			return sentinel
		})
	if calls != 1 || !errors.Is(err, sentinel) || strings.Contains(err.Error(), "secret") {
		t.Fatal(calls, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = outcomes.ScanCRIRequests(ctx, strings.NewReader(criRow+"\n"+criRow), "labels", "",
		func(outcomes.CRIRequestSample) error {
			calls++
			cancel()
			return nil
		})
	if calls != 2 || !errors.Is(err, context.Canceled) {
		t.Fatal(calls, err)
	}
}

func TestDiscoveryRouteID(t *testing.T) {
	want := scanRequests(t, "", criRow)[0].ID
	for _, path := range []string{"/orders/:orderID", "/orders/42?secret", "/orders/abcd1234"} {
		got, err := outcomes.DiscoveryRouteID("POST", path)
		if err != nil || got != want {
			t.Errorf("route %q: %q, %v, want %q", path, got, err, want)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{"", "/"}, {"post", "/"}, {"Post", "/"}, {"GET ", "/"}, {strings.Repeat("A", 17), "/"},
		{"POST", ""}, {"POST", "/secret/../x"}, {"POST", "/" + strings.Repeat("a", 129)},
	} {
		id, err := outcomes.DiscoveryRouteID(tc.method, tc.path)
		if err == nil || id != "" || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected no ID and a redacted error, got %q, %v", id, err)
		}
	}
}

package victorialogs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/applog"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

var start = time.Date(2026, 1, 8, 1, 0, 0, 0, time.UTC)

const row = `{"_time":"2026-01-08T01:00:00Z","method":"POST","route":"/orders/314?key=secret","status":"200","duration_ms":"120"}`

func discard(outcomes.CRIRequestSample) error { return nil }

func checkError(t *testing.T, err error) {
	t.Helper()
	if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("expected a redacted error, got %v", err)
	}
}

func TestRead(t *testing.T) {
	for _, tc := range []struct {
		field, message, token, query, data string
	}{
		{"", "", "", `"service":="orders.v2" | fields _time,method,route,status,duration_ms`, row},
		{"kubernetes.labels.app-name", "request.done", "secret",
			`"kubernetes.labels.app-name":="orders.v2" AND message:="request.done" | fields _time,method,path,status,duration`,
			`{"method":"POST","_time":"2026-01-08T01:00:00Z","path":"/orders/34\u003fkey=secret","status":200,"duration":120}`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/base/tenant/select/logsql/query" || r.ContentLength != 0 {
					t.Error("unexpected request")
				}
				q := r.URL.Query()
				if q.Get("start") != "2026-01-08T01:00:00Z" || q.Get("end") != "2026-01-08T02:00:00Z" ||
					q.Get("limit") != strconv.Itoa(maxRows+1) || q.Get("timeout") != timeout.String() ||
					q.Get("allow_partial_response") != "0" || q.Get("query") != tc.query || len(q) != 6 {
					t.Error("unexpected query")
				}
				auth := ""
				if tc.token != "" {
					auth = "Bearer " + tc.token
				}
				if r.Header.Get("Authorization") != auth || strings.Contains(r.RequestURI, "secret") {
					t.Error("incorrect token handling")
				}
				w.Header().Set("VL-Partial-Response", "false")
				io.WriteString(w, strings.Replace(tc.data, "01:00:00Z", "01:59:59.999999999Z", 1)+"\n"+tc.data)
			}))
			defer srv.Close()
			cfg := Config{Endpoint: srv.URL + "/base/tenant/", Service: "orders.v2", Token: tc.token, Field: tc.field, Message: tc.message}
			var got []outcomes.CRIRequestSample
			err := cfg.Read(context.Background(), start, start.Add(time.Hour), func(s outcomes.CRIRequestSample) error {
				got = append(got, s)
				return nil
			})
			if err != nil || len(got) != 2 {
				t.Fatalf("got %d samples, err %v", len(got), err)
			}
			want := outcomes.CRIRequestSample{ID: "r-08915d47ee882c5a", Method: "POST", Template: "/orders/:id", Status: 200, DurationMS: 120, At: start}
			if got[1] != want || got[0].At != start.Add(time.Hour-time.Nanosecond) {
				t.Error("unexpected sample or timestamp")
			}
			data, err := json.Marshal(cfg)
			if err != nil || strings.Contains(string(data), "secret") {
				t.Error("token in config JSON")
			}
		})
	}
}

func TestValidate(t *testing.T) {
	for _, endpoint := range []string{"https://logs.example", "https://logs.example:9428/base_v1/api", "http://[::1]:9428", "http://127.0.0.1"} {
		if err := (Config{Endpoint: endpoint, Service: "orders"}).Validate(); err != nil {
			t.Fatal(err)
		}
	}
	for _, endpoint := range []string{"", "http://localhost", "http://192.0.2.1", "ftp://127.0.0.1", "https:///secret",
		"https://secret@example.org", "https://host?secret", "https://host#secret", "https://host/../secret",
		"https://host/%2e%2e/secret", "https://host:0", "https://host:65536", "https://host:secret"} {
		checkError(t, (Config{Endpoint: endpoint, Service: "orders"}).Validate())
	}
	for _, cfg := range []Config{
		{}, {Service: `secret" OR *`}, {Service: "orders", Field: "secret | limit 1"},
		{Service: "orders", Message: `secret" OR *`}, {Service: "orders", Token: "secret\r\nX: value"},
	} {
		cfg.Endpoint = "https://example.org"
		checkError(t, cfg.Validate())
	}
}

func TestReadInvalid(t *testing.T) {
	for _, data := range []string{
		"secret", row + row, row + "\n\n", strings.Replace(row, "01:00:00Z", "01:01:00Z", 1),
		strings.Replace(row, "01:00:00Z", "00:59:59Z", 1), strings.Replace(row, "01:00:00Z", "secret", 1),
		strings.Replace(row, "POST", "post", 1), strings.Replace(row, "314", "../secret", 1),
		strings.Replace(row, "120", "120.0", 1), strings.Replace(row, "120", "", 1),
		strings.Replace(row, `"120"`, "1e2", 1), strings.Replace(row, "200", "600", 1),
		strings.Replace(row, `"200"`, `null`, 1), strings.Replace(row, `"200"`, `"200","status":"500"`, 1),
		strings.Replace(row, `"200"`, `"200","extra":"secret"`, 1), strings.Replace(row, `"route"`, `"path"`, 1),
	} {
		err := (Config{Service: "orders"}).scan(context.Background(), strings.NewReader(data), start, start.Add(time.Minute), func(outcomes.CRIRequestSample) error {
			t.Fatal("unexpected callback")
			return nil
		}, &Stats{})
		checkError(t, err)
	}
}

func TestReadLimits(t *testing.T) {
	full := row + strings.Repeat(" ", applog.MaxLineBytes-1-len(row)) + "\n"
	for _, data := range []string{
		strings.Repeat(row+"\n", maxRows+1), full + " " + full,
		strings.Repeat(full, applog.MaxBytes/applog.MaxLineBytes) + "x",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.(http.Flusher).Flush()
			io.WriteString(w, data)
		}))
		cfg := Config{Endpoint: srv.URL, Service: "orders"}
		err := cfg.Read(context.Background(), start, start.Add(time.Minute), discard)
		srv.Close()
		if !errors.Is(err, ErrLimit) {
			t.Fatalf("missing limit error, got %v", err)
		}
	}
}

func TestReadHTTPFailures(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Store(true) }))
	defer target.Close()
	for _, tc := range []struct {
		status  int
		partial string
	}{{302, ""}, {403, ""}, {206, ""}, {200, "true"}, {200, "unknown"}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.partial != "" {
				w.Header().Set("VL-Partial-Response", tc.partial)
			}
			w.Header().Set("Location", target.URL+"/secret")
			w.WriteHeader(tc.status)
			if tc.status != 200 {
				io.WriteString(w, "secret")
			}
		}))
		cfg := Config{Endpoint: srv.URL + "/secret", Service: "secret", Token: "secret"}
		checkError(t, cfg.Read(context.Background(), start, start.Add(time.Minute), discard))
		srv.Close()
		checkError(t, cfg.Read(context.Background(), start, start.Add(time.Minute), discard))
	}
	if redirected.Load() {
		t.Fatal("followed a redirect")
	}
}

func TestWindowAndCallback(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			io.WriteString(w, row+"\n"+row)
		}
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Service: "orders"}
	for _, length := range []time.Duration{0, time.Second, 61 * time.Minute, -time.Minute} {
		checkError(t, cfg.Read(context.Background(), start, start.Add(length), discard))
	}
	checkError(t, cfg.Read(context.Background(), start.Add(time.Second), start.Add(time.Minute+time.Second), discard))
	checkError(t, cfg.Read(context.Background(), start, start.Add(time.Minute), nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cfg.Read(ctx, start, start.Add(time.Minute), discard); !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("invalid request sent or unexpected error %v", err)
	}
	if err := cfg.Read(context.Background(), start, start.Add(time.Minute), func(outcomes.CRIRequestSample) error {
		t.Fatal("visited empty response")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("secret")
	visits := 0
	stats, err := cfg.ReadMeasured(context.Background(), start, start.Add(time.Minute), func(outcomes.CRIRequestSample) error {
		visits++
		return sentinel
	})
	checkError(t, err)
	if stats.Rows != 2 || stats.Bytes != int64(2*len(row)+1) {
		t.Fatalf("incomplete stats on callback error: %+v", stats)
	}
	if !errors.Is(err, sentinel) || visits != 1 {
		t.Fatal("visitor error was lost")
	}
}

func TestStopDuringRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Service: "orders"}
	if err := cfg.Read(ctx, start, start.Add(time.Minute), discard); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestBusinessProjection(t *testing.T) {
	const (
		service     = `"service":="orders"`
		message     = ` AND message:="request.done"`
		unpack      = " | fields _time,_msg | unpack_json from _msg fields "
		nested      = " | unpack_json from response fields (code)"
		standard    = " | fields _time,method,route,status,duration_ms"
		application = " | fields _time,method,path,status,duration"
	)
	for _, tc := range []struct {
		name        string
		app, unpack bool
		field, want string
	}{
		{"unpack application", true, true, "", service + message + unpack + "(method,path,status,duration)" + application},
		{"unpack standard", false, true, "", service + unpack + "(method,route,status,duration_ms)" + standard},
		{"direct", false, false, "result", service + standard + ",result"},
		{"direct in message", true, true, "result", service + message + unpack + "(method,path,status,duration,result)" + application + ",result"},
		{"nested", false, false, "response.code", service + " | delete code" + nested + standard + ",code"},
		{"nested in message", true, true, "response.code", service + message + unpack + "(method,path,status,duration,response)" + nested + application + ",code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Service: "orders", UnpackJSON: tc.unpack}
			data := row
			if tc.app {
				cfg.Message = "request.done"
				data = strings.NewReplacer(`"route"`, `"path"`, `"duration_ms"`, `"duration"`).Replace(data)
			}
			if tc.field != "" {
				cfg.Business = &outcomes.BusinessRule{Field: tc.field, SuccessCodes: []int{0}}
				_, leaf, nested := strings.Cut(tc.field, ".")
				if !nested {
					leaf = tc.field
				}
				data = strings.TrimSuffix(data, "}") + `,"` + leaf + `":-543210}`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query().Get("query"); q != tc.want {
					t.Errorf("query %q, want %q", q, tc.want)
				}
				io.WriteString(w, data)
			}))
			defer srv.Close()
			cfg.Endpoint = srv.URL
			seen := 0
			stats, err := cfg.ReadMeasured(context.Background(), start, start.Add(time.Minute), func(s outcomes.CRIRequestSample) error {
				seen++
				if s.Status != 200 || s.BusinessKnown != (tc.field != "") || s.BusinessFailed != s.BusinessKnown {
					t.Error("unexpected classification")
				}
				encoded, err := json.Marshal(s)
				if err != nil || strings.Contains(string(encoded), "-543210") {
					t.Error("raw business code leaked")
				}
				return nil
			})
			if err != nil || seen != 1 || stats != (Stats{Bytes: int64(len(data)), Rows: 1}) {
				t.Fatalf("got stats %+v, visits %d, err %v", stats, seen, err)
			}
		})
	}
}

func TestBusinessValidation(t *testing.T) {
	cfg := Config{Endpoint: "https://example.org", Service: "orders", Field: "app", NamespaceField: "ns", Namespace: "sample"}
	for _, field := range []string{
		"", "x,y", "response.code | fields *", "a.b.c", "_msg", "response._time", "_stream.code",
		"route", "path", "status", "duration_ms", "duration", "method", "service", "message", "app", "ns",
		"status.code", "response.status", "x.x", "response", "response.body", "response.headers",
	} {
		cfg.Business = &outcomes.BusinessRule{Field: field, SuccessCodes: []int{0}}
		if err := cfg.Validate(); !errors.Is(err, errConfig) {
			t.Errorf("invalid field %q accepted", field)
		}
	}
	cfg.Business = &outcomes.BusinessRule{Field: "result"}
	checkError(t, cfg.Validate())
	cfg.NamespaceField = "response.code"
	cfg.Business = &outcomes.BusinessRule{Field: "response.code", SuccessCodes: []int{0}}
	checkError(t, cfg.Validate())
	cfg.Business = nil
	cfg.UnpackJSON, cfg.Message, cfg.MessageField = true, "request.done", "_msg"
	checkError(t, cfg.Validate())
}

func TestBusinessResultsInResponseOrder(t *testing.T) {
	cfg := Config{Service: "orders", Business: &outcomes.BusinessRule{Field: "response.code", SuccessCodes: []int{0, 2}}}
	var data strings.Builder
	for _, extra := range []string{`,"code":"0"`, `,"code":-1`, "", `,"code":"secret"`, `,"code":1.0`, `,"code":"2"`} {
		data.WriteString(strings.TrimSuffix(row, "}") + extra + "}\n")
	}
	want := [][2]bool{{true, false}, {true, true}, {}, {}, {}, {true, false}}
	i := 0
	var stats Stats
	err := cfg.scan(context.Background(), strings.NewReader(data.String()), start, start.Add(time.Minute), func(s outcomes.CRIRequestSample) error {
		if i >= len(want) || [2]bool{s.BusinessKnown, s.BusinessFailed} != want[i] {
			t.Fatalf("incorrect decision at row %d", i)
		}
		i++
		return nil
	}, &stats)
	if err != nil || i != len(want) || stats.Rows != i || stats.Bytes != int64(data.Len()) {
		t.Fatalf("got stats %+v visits %d err %v", stats, i, err)
	}
	for _, extra := range []string{`,"code":0,"code":1`, `,"code":{}`, `,"response":"secret"`, `,"_msg":"secret"`, `,"code":"0","other":"secret"`} {
		bad := strings.TrimSuffix(row, "}") + extra + "}"
		err := cfg.scan(context.Background(), strings.NewReader(bad), start, start.Add(time.Minute), discard, &Stats{})
		checkError(t, err)
	}
}

func TestMeasuredOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		truncated  bool
		wantRows   int
		wantErr    error
	}{
		{"malformed row", row + "\nsecret", false, 2, errData},
		{"short transfer", row + "\npart", true, 1, errRead},
		{"too many rows", strings.Repeat(row+"\n", maxRows+1), false, maxRows + 1, ErrLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.truncated {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.data)+1))
				}
				io.WriteString(w, tc.data)
			}))
			defer srv.Close()
			cfg := Config{Endpoint: srv.URL, Service: "orders"}
			stats, err := cfg.ReadMeasured(context.Background(), start, start.Add(time.Minute), func(outcomes.CRIRequestSample) error {
				t.Fatal("visited incomplete response")
				return nil
			})
			if !errors.Is(err, tc.wantErr) || stats != (Stats{Bytes: int64(len(tc.data)), Rows: tc.wantRows}) {
				t.Fatalf("got %+v, err %v", stats, err)
			}
		})
	}
}

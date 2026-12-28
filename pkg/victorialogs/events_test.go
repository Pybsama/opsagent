package victorialogs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const eventLine = `{"_time":"2026-01-08T01:00:00Z","service":"orders"}`

func discardEvent(time.Time, string, string) error { return nil }

func TestReadEventsProjection(t *testing.T) {
	const query = `"k.app":="orders" AND "k.ns":="demo" AND NOT message:="request.done" | fields _time,trace_id,level,k.app,k.ns`
	const base = `{"_time":"2026-01-08T01:00:00Z","k.app":"orders","k.ns":"demo"`
	data := strings.Join([]string{
		strings.Replace(base, "01:00:00Z", "01:00:59.999999999Z", 1) + `,"trace_id":"id-1","level":"ERROR"}`,
		base + `,"trace_id":"secret?","level":"Warn"}`,
		base + `,"trace_id":123,"level":"info"}`,
		base + `,"trace_id":{"trace_id":"secret"},"level":"secret"}`,
		base + `,"trace_id":null,"level":42}`,
		base + `}`,
	}, "\n")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/tenant/select/logsql/query" ||
			r.Header.Get("Authorization") != "Bearer secret" || strings.Contains(r.RequestURI, "secret") ||
			q.Get("query") != query || q.Get("start") != "2026-01-08T01:00:00Z" || q.Get("end") != "2026-01-08T01:01:00Z" ||
			q.Get("limit") != "10001" || q.Get("timeout") != "5s" || q.Get("allow_partial_response") != "0" || len(q) != 6 {
			t.Error("unexpected event query or headers")
		}
		io.WriteString(w, data)
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL + "/tenant/", Field: "k.app", Service: "orders", Token: "secret",
		NamespaceField: "k.ns", Namespace: "demo", Message: "request.done", UnpackJSON: true}
	want := []event{
		{start.Add(time.Minute - time.Nanosecond), "id-1", "error"},
		{start, "", "warn"}, {start, "", "info"}, {start, "", "other"}, {start, "", "other"}, {start, "", "other"},
	}
	i := 0
	stats, err := cfg.ReadEvents(context.Background(), start, start.Add(time.Minute), "trace_id", func(at time.Time, key, level string) error {
		if i >= len(want) || (event{at, key, level}) != want[i] {
			t.Fatalf("unexpected values at event %d", i)
		}
		i++
		return nil
	})
	if err != nil || calls.Load() != 1 || i != len(want) || stats != (Stats{Rows: i, Bytes: int64(len(data))}) {
		t.Fatalf("calls %d visits %d stats %+v err %v", calls.Load(), i, stats, err)
	}
}

func TestReadEventsInvalid(t *testing.T) {
	valid := strings.TrimSuffix(eventLine, "}") + `,"ns":"demo"}`
	for _, tc := range []struct {
		name, bad string
		want      error
	}{
		{"service", strings.Replace(valid, "orders", "secret", 1), ErrScope},
		{"missing service", strings.Replace(valid, `"service":"orders",`, "", 1), ErrScope},
		{"namespace", strings.Replace(valid, "demo", "secret", 1), ErrScope},
		{"missing namespace", eventLine, ErrScope},
		{"time", strings.Replace(valid, "01:00:00Z", "secret", 1), ErrScope},
		{"before", strings.Replace(valid, "01:00:00Z", "00:59:59Z", 1), ErrScope},
		{"end", strings.Replace(valid, "01:00:00Z", "01:01:00Z", 1), ErrScope},
		{"extra", strings.TrimSuffix(valid, "}") + `,"_msg":"secret"}`, errData},
		{"duplicate", strings.TrimSuffix(valid, "}") + `,"trace_id":null,"trace\u005fid":"secret"}`, errData},
		{"duplicate service", strings.TrimSuffix(valid, "}") + `,"service":"orders"}`, errData},
		{"trailing", valid + "{}", errData},
		{"invalid utf8", valid + "\xff", errData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := valid + "\n" + tc.bad
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, data)
			}))
			defer srv.Close()
			cfg := Config{Endpoint: srv.URL, Service: "orders", NamespaceField: "ns", Namespace: "demo", Message: "request.done"}
			stats, err := cfg.ReadEvents(context.Background(), start, start.Add(time.Minute), "trace_id", func(time.Time, string, string) error {
				t.Fatal("visited invalid batch")
				return nil
			})
			checkError(t, err)
			if !errors.Is(err, tc.want) || stats != (Stats{Rows: 2, Bytes: int64(len(data))}) {
				t.Fatalf("unexpected stats %+v err %v", stats, err)
			}
		})
	}
}

func TestReadEventsLimitsAndFailures(t *testing.T) {
	full := eventLine + strings.Repeat(" ", 1023-len(eventLine)) + "\n"
	for _, tc := range []struct {
		name, body string
		rows       int
		want       error
	}{
		{"bytes accepted", strings.Repeat(full, 2048), 2048, nil},
		{"bytes exceeded", strings.Repeat(full, 2048) + "x", 2048, ErrLimit},
		{"rows accepted", strings.Repeat(eventLine+"\n", 10000), 10000, nil},
		{"rows exceeded", strings.Repeat(eventLine+"\n", 10001), 10001, ErrLimit},
		{"partial", "secret", 0, errRead},
		{"truncated", eventLine + "\nsecret", 1, errRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query().Get("query"); q != `"service":="orders" AND NOT message:="request.done" | fields _time,request_id,level,service` {
					t.Error("unexpected default projection")
				}
				switch tc.name {
				case "partial":
					w.Header().Set("VL-Partial-Response", "true")
				case "truncated":
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+1))
				}
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			cfg := Config{Endpoint: srv.URL, Service: "orders", Message: "request.done"}
			visits := 0
			stats, err := cfg.ReadEvents(context.Background(), start, start.Add(time.Minute), "request_id", func(time.Time, string, string) error {
				visits++
				return nil
			})
			want := Stats{Rows: tc.rows, Bytes: int64(len(tc.body))}
			switch tc.name {
			case "partial":
				want.Bytes = 0
			case "bytes exceeded":
				// The read that exceeds the cap may contain unprocessed lines.
				if stats.Rows < tc.rows-16 || stats.Rows > tc.rows {
					t.Fatalf("unexpected row count %d", stats.Rows)
				}
				want.Rows = stats.Rows
			}
			if !errors.Is(err, tc.want) || stats != want || err != nil && visits != 0 || err == nil && visits != tc.rows {
				t.Fatalf("unexpected stats %+v visits %d err %v", stats, visits, err)
			}
		})
	}
}

func TestReadEventsPreflightAndVisitor(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, eventLine+"\n"+eventLine)
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Service: "orders", Message: "request.done"}
	end := start.Add(time.Minute)
	for _, name := range []string{"_msg", "_time", "_stream", "level", "Message", "traceid", "request", "headers"} {
		bad := cfg
		bad.Field = name
		_, err := bad.ReadEvents(context.Background(), start, end, "traceid", discardEvent)
		checkError(t, err)
		bad.Field, bad.NamespaceField, bad.Namespace = "app", name, "demo"
		_, err = bad.ReadEvents(context.Background(), start, end, "traceid", discardEvent)
		checkError(t, err)
	}
	bad := cfg
	bad.Field, bad.NamespaceField, bad.Namespace = "app", "App", "demo"
	_, err := bad.ReadEvents(context.Background(), start, end, "traceid", discardEvent)
	checkError(t, err)
	_, err = cfg.ReadEvents(context.Background(), start, end, "_msg", discardEvent)
	checkError(t, err)
	_, err = cfg.ReadEvents(context.Background(), start, end.Add(time.Second), "traceid", discardEvent)
	checkError(t, err)
	_, err = cfg.ReadEvents(context.Background(), start, end, "traceid", nil)
	checkError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = cfg.ReadEvents(ctx, start, end, "traceid", discardEvent)
	if !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatal("invalid request sent or cancellation ignored")
	}
	sentinel := errors.New("secret")
	visits := 0
	stats, err := cfg.ReadEvents(context.Background(), start, end, "traceid", func(time.Time, string, string) error {
		visits++
		return sentinel
	})
	checkError(t, err)
	if !errors.Is(err, sentinel) || visits != 1 || stats.Rows != 2 || calls.Load() != 1 {
		t.Fatal("visitor error lost or retried")
	}
}
func TestReadEventsCanceledDuringRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, eventLine+"\n")
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Service: "orders", Message: "request.done"}
	_, err := cfg.ReadEvents(ctx, start, start.Add(time.Minute), "traceid", func(time.Time, string, string) error {
		t.Fatal("visited canceled response")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected error %v", err)
	}
}

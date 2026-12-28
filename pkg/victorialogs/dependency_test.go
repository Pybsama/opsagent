package victorialogs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadDependencyEvents(t *testing.T) {
	const query = `"app":="orders" AND "ns":="demo" AND NOT message:="request.done" | fields _time,trace_id,level,app,ns,dependency,duration_ms,wait_ms,memory_pct,previous_lag,lag`
	const base = `{"_time":"2026-01-08T01:00:00Z","app":"orders","ns":"demo","trace_id":"id-1","level":"WARN",`
	ptr := func(n int) *int { return &n }
	cases := []struct {
		fields string
		want   Dependency
	}{
		{`"dependency":"mysql","duration_ms":"86400000","wait_ms":0,"memory_pct":98,"lag":1`, Dependency{Kind: "mysql", DurationMS: ptr(86400000), WaitMS: ptr(0)}},
		{`"wait_ms":"86400000","dependency":"sql","duration_ms":0`, Dependency{Kind: "mysql", DurationMS: ptr(0), WaitMS: ptr(86400000)}},
		{`"dependency":"db","duration_ms":86400001,"wait_ms":"86400001"`, Dependency{Kind: "mysql"}},
		{`"dependency":"redis","memory_pct":"100","duration_ms":42,"wait_ms":10`, Dependency{Kind: "redis", DurationMS: ptr(42), MemoryPct: ptr(100)}},
		{`"dependency":"cache","memory_pct":101,"duration_ms":1.0`, Dependency{Kind: "redis"}},
		{`"dependency":"rabbitmq","duration_ms":"0","previous_lag":"2147483647","lag":0,"memory_pct":1`, Dependency{Kind: "rabbitmq", DurationMS: ptr(0), PreviousLag: ptr(2147483647), Lag: ptr(0)}},
		{`"dependency":"mq","previous_lag":2147483648,"lag":"9","duration_ms":1e3`, Dependency{Kind: "rabbitmq", Lag: ptr(9)}},
		{`"dependency":"mq","previous_lag":"-0","lag":"2147483648","duration_ms":"+1"`, Dependency{Kind: "rabbitmq"}},
		{`"dependency":"mysql","duration_ms":" 2","wait_ms":"1_000"`, Dependency{Kind: "mysql"}},
		{`"dependency":"redis","memory_pct":null,"duration_ms":true`, Dependency{Kind: "redis"}},
		{`"dependency":"mysql","wait_ms":{"wait_ms":4},"duration_ms":[5]`, Dependency{Kind: "mysql"}},
		{`"dependency":{"dependency":"mysql"},"duration_ms":3`, Dependency{}},
		{`"dependency":"secret","duration_ms":"4","lag":2`, Dependency{}},
		{`"memory_pct":100`, Dependency{}},
	}
	var rows []string
	for _, tc := range cases {
		rows = append(rows, base+tc.fields+"}")
	}
	data := strings.Join(rows, "\n")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("query") != query || q.Get("limit") != "10001" || q.Get("timeout") != "5s" || q.Get("allow_partial_response") != "0" || len(q) != 6 {
			t.Error("unexpected dependency query")
		}
		io.WriteString(w, data)
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Field: "app", Service: "orders", NamespaceField: "ns", Namespace: "demo", Message: "request.done", UnpackJSON: true}
	i := 0
	stats, err := cfg.ReadDependencyEvents(context.Background(), start, start.Add(time.Minute), "trace_id", func(at time.Time, key, level string, dep Dependency) error {
		if i >= len(cases) || !at.Equal(start) || key != "id-1" || level != "warn" || !reflect.DeepEqual(dep, cases[i].want) {
			t.Fatalf("unexpected dependency or event at row %d", i)
		}
		i++
		return nil
	})
	if err != nil || calls.Load() != 1 || i != len(cases) || stats != (Stats{Rows: len(cases), Bytes: int64(len(data))}) {
		t.Fatalf("calls %d visits %d stats %+v err %v", calls.Load(), i, stats, err)
	}
}

func TestDependencyEventsStrictProjection(t *testing.T) {
	valid := strings.TrimSuffix(eventLine, "}") + `,"dependency":"mysql","wait_ms":1}`
	for _, tc := range []struct {
		name, row string
		want      error
	}{
		{"extra", strings.TrimSuffix(valid, "}") + `,"sql":"secret"}`, errData},
		{"duplicate", strings.TrimSuffix(valid, "}") + `,"wait\u005fms":"secret"}`, errData},
		{"service", strings.Replace(valid, "orders", "secret", 1), ErrScope},
		{"end", strings.Replace(valid, "01:00:00Z", "01:01:00Z", 1), ErrScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, valid+"\n"+tc.row)
			}))
			defer srv.Close()
			cfg := Config{Endpoint: srv.URL, Service: "orders", Message: "request.done"}
			stats, err := cfg.ReadDependencyEvents(context.Background(), start, start.Add(time.Minute), "traceid", func(time.Time, string, string, Dependency) error {
				t.Fatal("visited invalid batch")
				return nil
			})
			checkError(t, err)
			if !errors.Is(err, tc.want) || stats.Rows != 2 {
				t.Fatalf("unexpected stats %+v err %v", stats, err)
			}
			stats, err = cfg.ReadEvents(context.Background(), start, start.Add(time.Minute), "traceid", discardEvent)
			if !errors.Is(err, errData) || stats.Rows != 1 {
				t.Fatal("ordinary event projection accepted dependency fields")
			}
		})
	}
}

func TestDependencyEventsPreflight(t *testing.T) {
	cfg := Config{Endpoint: "https://example.invalid", Service: "orders", Message: "request.done"}
	for _, name := range []string{"Dependency", "duration_ms", "wait_ms", "memory_pct", "previous_lag", "LAG"} {
		bad := cfg
		bad.Field = name
		checkError(t, bad.ValidateDependencies("traceid"))
		bad.Field, bad.NamespaceField, bad.Namespace = "app", name, "demo"
		checkError(t, bad.ValidateDependencies("traceid"))
	}
	checkError(t, cfg.ValidateDependencies("_msg"))
	_, err := cfg.ReadDependencyEvents(context.Background(), start, start.Add(time.Minute), "traceid", nil)
	if !errors.Is(err, errWindow) {
		t.Fatal("nil visitor accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = cfg.ReadDependencyEvents(ctx, start, start.Add(time.Minute), "traceid", func(time.Time, string, string, Dependency) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation ignored")
	}
}

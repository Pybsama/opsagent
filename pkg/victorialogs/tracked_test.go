package victorialogs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func TestTrackingConfig(t *testing.T) {
	cfg := Config{Endpoint: "https://example.org", Service: "orders", Message: "request.done"}
	for _, name := range []string{"traceid", "trace_id", "request_id"} {
		if err := cfg.ValidateTracking(name); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"", "TraceId", "request.id", "_msg", "trace_id | fields secret"} {
		checkError(t, cfg.ValidateTracking(name))
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.Endpoint = "http://example.org" },
		func(c *Config) { c.Message = "" },
		func(c *Config) { c.MessageField = "_msg" },
		func(c *Config) { c.Field = "Trace_ID" },
		func(c *Config) { c.NamespaceField, c.Namespace = "SERVICE", "prod" },
		func(c *Config) { c.Field, c.NamespaceField, c.Namespace = "App", "app", "prod" },
		func(c *Config) { c.NamespaceField, c.Namespace = "trace_id", "prod" },
	} {
		bad := cfg
		change(&bad)
		checkError(t, bad.ValidateTracking("trace_id"))
	}
	for _, name := range []string{"_time", "_msg", "_stream", "_custom", "LeVeL", "MESSAGE", "path", "request_id", "body", "headers"} {
		bad := cfg
		bad.Field = name
		checkError(t, bad.ValidateTracking("trace_id"))
		bad = cfg
		bad.NamespaceField, bad.Namespace = name, "prod"
		checkError(t, bad.ValidateTracking("trace_id"))
	}
	for _, name := range []string{"trace_id", "trace_id.code", "response.TRACE_ID"} {
		cfg.Business = &outcomes.BusinessRule{Field: name, SuccessCodes: []int{0}}
		checkError(t, cfg.ValidateTracking("trace_id"))
	}
}

func TestTrackingIdentifiers(t *testing.T) {
	for _, id := range []string{"a", "1", "a_B.1-2", strings.Repeat("a", 128)} {
		if !validTrace(id) {
			t.Errorf("rejected valid identifier of length %d", len(id))
		}
	}
	for _, id := range []string{"", "-", "0", "0000-0000", "NA", "n/a", "nOnE", "null", "UNKNOWN", "undefined", "nil", "a b", "a\n", "中文", "a/b", strings.Repeat("a", 129)} {
		if validTrace(id) {
			t.Errorf("accepted invalid identifier %q", id)
		}
	}
}

const trackedPrefix = `{"_time":"2026-01-08T01:00:00Z","method":"POST","path":"/orders/314?key=secret","status":"200","duration":"120"`

func TestTrackedProjectionAndOrder(t *testing.T) {
	const query = `"service":="orders" AND "ns":="prod" AND message:="request.done"` +
		" | fields _time,_msg,trace_id | unpack_json from _msg fields (method,path,status,duration,response)" +
		" | unpack_json from response fields (code) | fields _time,method,path,status,duration,code,trace_id"
	rows := []struct {
		extra, trace  string
		known, failed bool
	}{
		{`,"trace_id":"secret-1","code":1`, "secret-1", true, true},
		{`,"code":"0"`, "", true, false},
		{`,"trace_id":"unknown"`, "", false, false},
		{`,"trace_id":"000000"`, "", false, false},
		{`,"trace_id":null`, "", false, false},
		{`,"trace_id":42`, "", false, false},
		{`,"trace_id":{"trace_id":"secret"}`, "", false, false},
		{`,"trace_id":"secret-2"`, "secret-2", false, false},
	}
	var data strings.Builder
	for _, r := range rows {
		data.WriteString(trackedPrefix + r.extra + "}\n")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") != query || r.Header.Get("Authorization") != "Bearer secret" ||
			r.Header.Get("Cache-Control") != "no-store" || strings.Contains(r.RequestURI, "secret") {
			t.Error("unexpected projection or headers")
		}
		io.WriteString(w, data.String())
	}))
	defer srv.Close()
	cfg := Config{Endpoint: srv.URL, Token: "secret", Service: "orders", Message: "request.done", UnpackJSON: true,
		Namespace: "prod", NamespaceField: "ns", Business: &outcomes.BusinessRule{Field: "response.code", SuccessCodes: []int{0}}}
	seen := 0
	stats, err := cfg.ReadTracked(context.Background(), start, start.Add(time.Minute), "trace_id", func(s outcomes.CRIRequestSample, trace string) error {
		want := rows[seen]
		seen++
		if trace != want.trace || s.BusinessKnown != want.known || s.BusinessFailed != want.failed {
			t.Fatalf("unexpected identifier or business flags at row %d", seen)
		}
		if data, err := json.Marshal(s); err != nil || strings.Contains(string(data), "secret") || s.Template != "/orders/:id" {
			t.Fatal("unexpected sample or private data")
		}
		return nil
	})
	if err != nil || seen != len(rows) || stats != (Stats{Bytes: int64(data.Len()), Rows: len(rows)}) {
		t.Fatalf("stats %+v, visits %d, err %v", stats, seen, err)
	}
}

func TestTrackedFailures(t *testing.T) {
	sentinel := errors.New("secret")
	for _, extra := range []string{"", `,"request_id":"secret"`, `,"_msg":"secret"`, `,"traceid":"secret"`} {
		data := trackedPrefix + `,"request_id":"secret"` + extra + "}"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("query") != `"service":="orders" AND message:="request.done" | fields _time,method,path,status,duration,request_id` {
				t.Error("unexpected query")
			}
			io.WriteString(w, data)
		}))
		cfg := Config{Endpoint: srv.URL, Service: "orders", Message: "request.done"}
		stats, err := cfg.ReadTracked(context.Background(), start, start.Add(time.Minute), "request_id", func(_ outcomes.CRIRequestSample, id string) error {
			if extra != "" || id != "secret" {
				t.Fatal("unexpected callback")
			}
			return sentinel
		})
		srv.Close()
		checkError(t, err)
		want := errData
		if extra == "" {
			want = sentinel
		}
		if !errors.Is(err, want) || stats != (Stats{Bytes: int64(len(data)), Rows: 1}) {
			t.Fatalf("unexpected stats %+v, err %v", stats, err)
		}
	}
}

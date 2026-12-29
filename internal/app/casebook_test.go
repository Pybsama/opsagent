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

const exampleCases = "../../examples/casebook/orders.json"
const validRecord = `{"id":"KB-0001","revision":1,"service":"orders-api","environment":"lab","status":"confirmed","reviewed_at":"2025-03-01T00:00:00Z","valid_until":"2026-03-01T00:00:00Z","signals":["http","latency"],"check":"compare_status","past_cause":"private-marker","verified_by":"private-proof"}`

func caseFixture(t *testing.T, raw string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "private-path.json")
	if err := os.WriteFile(p, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCasebookValidation(t *testing.T) {
	wrap := func(row string) string { return `{"schema":1,"cases":[` + row + `]}` }
	valid := wrap(validRecord)
	file := caseFixture(t, valid)
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"casebook", "check", "--file", file}, &out); err != nil || out.String() != "{\"cases\":1,\"schema\":1}\n" {
		t.Fatal(err, out.String())
	}
	for _, raw := range []string{valid + valid, valid + strings.Repeat(" ", maxSnapshotBytes), wrap(validRecord + "," + validRecord),
		`{"schema":1,"cases":null}`, `{"schema":1}`, strings.Replace(valid, "private-proof", string([]byte{0xff}), 1)} {
		if _, err := readCasebook(caseFixture(t, raw)); err == nil {
			t.Error("invalid file accepted")
		}
	}
	for _, pair := range [][2]string{
		{`"schema":1`, `"schema":2`}, {`"id":`, `"id":"KB-0100","id":`}, {`"id":`, `"ID":`},
		{`"check":`, `"extra":1,"check":`}, {"confirmed", "draft"}, {"KB-0001", "/private"},
		{"2026-03-01", "2025-03-01"}, {"http", "redis"}, {"latency", "http"}, {"latency", "unknown"},
		{"private-marker", " "}, {"private-proof", strings.Repeat("a", 1025)}, {"compare_status", "run_command"},
	} {
		path := caseFixture(t, strings.Replace(valid, pair[0], pair[1], 1))
		out.Reset()
		err := Run(context.Background(), []string{"casebook", "check", "--file", path}, &out)
		if err == nil || strings.Contains(err.Error(), "private") || out.Len() != 0 {
			t.Errorf("unsafe validation for %s", pair[0])
		}
	}
	rows := make([]string, 129)
	for i := range rows {
		rows[i] = strings.Replace(validRecord, "KB-0001", fmt.Sprintf("KB-%04d", i), 1)
	}
	if _, err := readCasebook(caseFixture(t, wrap(strings.Join(rows, ",")))); err == nil {
		t.Fatal("case limit ignored")
	}
	if _, err := readCasebook(caseFixture(t, wrap(strings.Join(rows[:128], ",")))); err != nil {
		t.Fatal(err)
	}
}

func TestCasebookSearch(t *testing.T) {
	single := strings.Replace(validRecord, `"http","latency"`, `"http"`, 1)
	var rows []string
	for i, raw := range []string{single, validRecord, validRecord, strings.Replace(validRecord, "2025-03", "2025-04", 1),
		strings.Replace(validRecord, "confirmed", "revoked", 1), strings.Replace(validRecord, "lab", "prod", 1),
		strings.Replace(validRecord, "orders-api", "other", 1)} {
		rows = append(rows, strings.Replace(raw, "KB-0001", fmt.Sprintf("KB-%04d", i+1), 1))
	}
	file := caseFixture(t, `{"schema":1,"cases":[`+strings.Join(rows, ",")+`]}`)
	b, err := readCasebook(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		when    string
		signals []string
		want    []string
	}{
		{"2025-02-28T23:59:59Z", []string{"http", "latency"}, nil},
		{"2025-03-01T00:00:00Z", []string{"http", "latency"}, []string{"KB-0002", "KB-0003", "KB-0001"}},
		{"2025-05-01T00:00:00Z", []string{"latency", "http"}, []string{"KB-0004", "KB-0002", "KB-0003"}},
		{"2026-03-01T00:00:00Z", []string{"http", "latency"}, nil},
		{"2025-05-01T00:00:00Z", []string{"latency"}, nil},
		{"2025-05-01T00:00:00Z", []string{"http"}, []string{"KB-0001"}},
	} {
		at, err := time.Parse(time.RFC3339, tc.when)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range b.find("lab", "orders-api", at, tc.signals) {
			ids = append(ids, c.ID)
		}
		if !slices.Equal(ids, tc.want) {
			t.Fatalf("%v: %v", tc, ids)
		}
	}
	for _, tc := range []struct {
		signal, want string
		invalid      bool
	}{
		{"latency,http", `"id":"KB-0001"`, false}, {"latency", `"historical_cases":[]`, false}, {"latency,latency", "", true}, {"surprise", "", true},
	} {
		args := []string{"casebook", "search", "--file", exampleCases, "--env", "lab", "--service", "orders-api", "--as-of", "2026-01-01T00:00:00Z", "--signals", tc.signal}
		var out bytes.Buffer
		err := Run(context.Background(), args, &out)
		if tc.invalid {
			if err == nil || out.Len() > 0 {
				t.Fatal(tc, err)
			}
			continue
		}
		if err != nil || !strings.Contains(out.String(), tc.want) || !strings.Contains(out.String(), `"root_cause":"unknown"`) || strings.Contains(out.String(), "KB-0002") {
			t.Fatal(err, out.String())
		}
	}
}

func TestCasebookVictoriaReplay(t *testing.T) {
	var queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		for range 20 {
			fmt.Fprintln(w, `{"_time":"2025-03-02T08:24:30Z","method":"GET","path":"/private/42","status":503,"duration":1800}`)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	args := append(victoriaArgs(t, srv.URL), "--once", "--vl-end", "2025-03-02T08:25:00Z", "--discovery-rca", "--api-p95-ms", "1000")
	file := caseFixture(t, `{"schema":1,"cases":[`+validRecord+`]}`)
	flags := []string{"--casebook", file, "--casebook-env", "lab"}
	for _, bad := range [][]string{flags[:2], flags[2:], append(slices.Clone(flags), flags[:2]...)} {
		if _, err := parseMonitor(ctx, append(slices.Clone(args), bad...), io.Discard); err == nil {
			t.Fatal("incomplete/duplicate flags")
		}
	}
	cfg, err := parseMonitor(ctx, append(slices.Clone(args), flags...), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		var out bytes.Buffer
		if err := Run(ctx, append([]string{"monitor"}, append(slices.Clone(args), flags...)...), &out); err != nil {
			t.Fatal(err)
		}
		var e incident
		if err := json.Unmarshal(out.Bytes(), &e); err != nil || e.Status != "alert" || e.Changed != (i == 0) || queries.Load() != 1 || e.AIStatus != "disabled" {
			t.Fatal(err, e.Status, e.Changed, queries.Load())
		}
		a := e.Discovery.Routes[0].RCA
		if a == nil || a.RootCause != "unknown" || a.Recall == nil || a.Recall.Status != "matched" || len(a.Recall.References) != 1 || a.Recall.References[0].ID != "KB-0001" {
			t.Fatal("missing scoped citation")
		}
		raw, err := os.ReadFile(cfg.history)
		if err != nil || bytes.Contains(raw, []byte("private")) || strings.Contains(out.String(), "private") || !bytes.Contains(raw, []byte("KB-0001")) {
			t.Fatal("unsafe or missing citation", err)
		}
	}
	for _, extra := range [][]string{nil, {"--casebook", file, "--casebook-env", "prod"}} {
		if Run(ctx, append([]string{"monitor"}, append(slices.Clone(args), extra...)...), io.Discard) == nil || queries.Load() != 1 {
			t.Fatal("mixed scopes")
		}
	}
}

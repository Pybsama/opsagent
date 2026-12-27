package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const requestCRIRow = `2026-01-08T01:31:00Z stdout F {"message":"request.done","method":"POST","path":"/checkout","duration":2000,"status":200,"outcome":"success","result_code":"42","body":"secret"}` + "\n"

func TestCRIRequestDiagnose(t *testing.T) {
	log := nginxExportPath(t, requestCRIRow+
		strings.Replace(requestCRIRow, "request.done", "request.done.extra", 1)+
		strings.Replace(requestCRIRow, "/checkout", "/checkout/extra", 1)+
		strings.Replace(requestCRIRow, "POST", "GET", 1))
	args := []string{"diagnose", "--source", "cri", "--service", "orders-api", "--file", log,
		"--cri-request-message", "request.done", "--method", "POST", "--route", "/checkout", "--api-p95-ms", "2000"}
	raw := localOutput(t, append(args, "--json")...)
	var r criReport
	if json.Unmarshal([]byte(raw), &r) != nil || r.Matched != 1 || r.Filtered != 3 || r.P95MS != 2000 ||
		r.Unknown != 1 || r.Decidable != 0 || !slices.Contains(r.Signals, latencyAtLimit) || strings.Contains(raw, "/checkout") {
		t.Fatal(raw)
	}
	if text := localOutput(t, args...); !strings.Contains(text, "P95 2000 ms") || strings.Contains(text, "/checkout") {
		t.Fatal(text)
	}
}

func TestCRIRequestGuards(t *testing.T) {
	log := nginxExportPath(t, requestCRIRow)
	base := []string{"diagnose", "--source", "cri", "--service", "orders-api", "--file", log}
	mode := []string{"--cri-request-message", "request.done"}
	filter := []string{"--method", "POST", "--route", "/checkout"}
	full := slices.Concat(base, mode, filter)
	for _, args := range [][]string{
		slices.Concat(base, filter), slices.Concat(base, mode, filter[:2]), slices.Concat(base, mode, filter[2:]),
		slices.Concat(base, mode, []string{"--method", "POST", "--route", "/checkout/:id"}),
		slices.Concat(full, mode), slices.Concat(full, []string{"--outcome-map", criMap}),
		slices.Concat([]string{"diagnose", "--file", nginxExportPath(t, nginxExport)}, mode),
		slices.Concat([]string{"monitor", "--demo", "--once"}, mode),
		slices.Concat([]string{"monitor", "--live", "--once", "--service", "orders-api", "--app-log", log}, mode),
		slices.Concat([]string{"monitor", "--live", "--once", "--service", "orders-api", "--cri-file", log, "--outcome-map", criMap}, mode, filter),
		slices.Concat([]string{"tail", "--source", "cri", "--file", log, "--outcome-map", criMap,
			"--checkpoint", filepath.Join(t.TempDir(), "cursor"), "--service", "orders-api"}, mode, filter),
		slices.Concat([]string{"tail", "--source", "outcomes", "--file", "../../examples/outcomes/orders.jsonl",
			"--checkpoint", filepath.Join(t.TempDir(), "cursor"), "--service", "orders-api"}, mode),
	} {
		var out bytes.Buffer
		if err := Run(context.Background(), args, &out); err == nil || out.Len() != 0 || strings.Contains(err.Error(), "secret") {
			t.Fatal(args, err, out.String())
		}
	}
}

func TestCRIRequestMonitor(t *testing.T) {
	log := nginxExportPath(t, "")
	history := filepath.Join(t.TempDir(), "events.db")
	base := []string{"monitor", "--live", "--once", "--service", "orders-api", "--cri-file", log,
		"--history", history, "--method", "POST", "--route", "/checkout", "--api-p95-ms", "2000"}
	args := slices.Concat(base, []string{"--cri-request-message", "request.done"})
	row := strings.Replace(requestCRIRow, "2026-01-08T01:31:00Z", time.Now().UTC().Add(-2*time.Minute).Format(time.RFC3339), 1)
	for _, tc := range []struct{ input, status string }{
		{row, "alert"},
		{strings.Replace(row, "/checkout", "/elsewhere", 1), "incomplete"},
		{strings.Replace(row, "2000,", `"secret",`, 1), "incomplete"},
		{strings.Replace(row, "2000,", "10,", 1), "recovered"},
	} {
		if err := os.WriteFile(log, []byte(tc.input), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err := Run(context.Background(), args, &out)
		var e incident
		missing := tc.status == "incomplete"
		if (err != nil) != missing || json.Unmarshal(out.Bytes(), &e) != nil || e.Status != tc.status ||
			slices.Contains(e.Missing, "cri") != missing || strings.Contains(out.String(), "secret") || strings.Contains(out.String(), "/checkout") {
			t.Fatal(err, out.String())
		}
		if !missing && (len(e.Samples) != 1 || e.Samples[0].Metrics["unknown"] != 1 || e.Samples[0].Metrics["decidable"] != 0) {
			t.Fatal(e)
		}
	}
	for _, other := range [][]string{base, append(base, "--cri-request-message", "request.other")} {
		var out bytes.Buffer
		if err := Run(context.Background(), other, &out); !errors.Is(err, errJournal) || out.Len() != 0 {
			t.Fatal("history scope was not checked before collection", err)
		}
	}
}

func TestCRIRequestTail(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("tail requires Linux or macOS")
	}
	log := nginxExportPath(t, requestCRIRow)
	cp := filepath.Join(t.TempDir(), "cursor")
	base := []string{"tail", "--source", "cri", "--service", "orders-api", "--file", log,
		"--checkpoint", cp, "--method", "POST", "--route", "/checkout", "--api-p95-ms", "2000"}
	args := slices.Concat(base, []string{"--cri-request-message", "request.done"})
	raw := localOutput(t, args...)
	if !strings.Contains(raw, `"unknown":1`) || !strings.Contains(raw, latencyAtLimit) || strings.Contains(raw, "/checkout") {
		t.Fatal(raw)
	}
	before, err := os.ReadFile(cp)
	if err != nil || bytes.Contains(before, []byte("secret")) || bytes.Contains(before, []byte("/checkout")) {
		t.Fatal("unreadable or unsafe checkpoint", err)
	}
	reject := func(other []string) {
		t.Helper()
		var out bytes.Buffer
		if err := Run(context.Background(), other, &out); err == nil || out.Len() != 0 || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid batch or scope accepted", err)
		}
		if after, err := os.ReadFile(cp); err != nil || !bytes.Equal(before, after) {
			t.Fatal("checkpoint advanced on failure", err)
		}
	}
	// An empty next batch would succeed with any parser unless the cursor is bound to the format.
	reject(base)
	reject(append(base, "--cri-request-message", "request.other"))
	bad := strings.Replace(requestCRIRow, "2000,", `"secret",`, 1)
	if err := os.WriteFile(log, []byte(requestCRIRow+bad), 0600); err != nil {
		t.Fatal(err)
	}
	reject(args)
	if err := os.WriteFile(log, []byte(requestCRIRow+requestCRIRow), 0600); err != nil {
		t.Fatal(err)
	}
	var batch tailReport
	raw = localOutput(t, args...)
	if json.Unmarshal([]byte(raw), &batch) != nil || batch.Start != int64(len(requestCRIRow)) || batch.End != 2*batch.Start {
		t.Fatal(raw)
	}
}

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/sky-bai/opsagent/pkg/correlation"
)

const (
	traceFixture  = "../../examples/incidents/device-command-polling/spans.jsonl"
	traceFixtures = "../../examples/sdk-client/correlation/testdata/"
	traceKey      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func TestExplainTraceSingleRequest(t *testing.T) {
	args := []string{"explain-trace", "--file", traceFixture, "--trace", traceKey, "--service", "orders"}
	text := localOutput(t, args...)
	raw := localOutput(t, append(args, "--json")...)
	for _, hidden := range []string{traceFixture, traceKey, "label-demo", "2222222222222222", "trace_id", "request_id", "redis", "inventory", "轮询", "数据库"} {
		if strings.Contains(text, hidden) || strings.Contains(raw, hidden) {
			t.Fatalf("unexpected field or attribution %q", hidden)
		}
	}
	var r traceExplanation
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	if r.Service != "orders" || r.Duration != 1640 || r.Covered != 30 || r.Uncovered != 1610 || r.GapCount != 3 ||
		len(r.Largest) != 3 || r.Largest[0].Start != 40 || r.Largest[0].End != 840 || r.Largest[0].Duration != 800 ||
		r.Largest[1].Duration != 795 || r.Largest[2].Duration != 15 || !strings.Contains(r.Limit, "无法") ||
		!strings.Contains(r.Next, "[40, 840)") || !strings.Contains(r.Origin, "网关") {
		t.Fatal(raw)
	}
	for _, want := range []string{"orders", "1640 ms", "30 ms", "1610 ms", "[845, 1640)", r.Limit, r.Next, r.Origin} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
}

func TestExplainTraceParallelAndRetries(t *testing.T) {
	// Three overlapping intervals cover [100,4100), then payment covers [4100,4800).
	for _, tc := range []struct {
		file, trace, service               string
		total, covered, uncovered, largest int64
	}{
		{"parallel.jsonl", strings.Repeat("c", 32), "orders", 4900, 4700, 200, 150},
		{"retry.jsonl", traceKey, "gateway", 1100, 1000, 100, 60},
		{"retry.jsonl", strings.Repeat("b", 32), "orders", 470, 0, 470, 470},
	} {
		raw := localOutput(t, "explain-trace", "--file", traceFixtures+tc.file, "--trace", tc.trace, "--service", tc.service, "--json")
		var r traceExplanation
		if json.Unmarshal([]byte(raw), &r) != nil || r.Duration != tc.total || r.Covered != tc.covered || r.Uncovered != tc.uncovered ||
			len(r.Largest) == 0 || r.Largest[0].Duration != tc.largest {
			t.Fatal(raw)
		}
	}
}

func TestExplainTraceGapRanking(t *testing.T) {
	r := explainStep(correlation.Step{Duration: 10, Covered: 10})
	if len(r.Largest) != 0 || r.GapCount != 0 || !strings.Contains(r.Next, "子调用") {
		t.Fatal(r)
	}
	r = explainStep(correlation.Step{Gaps: []correlation.Interval{
		{Start: 1, End: 2}, {Start: 3, End: 8}, {Start: 10, End: 15}, {Start: 17, End: 29},
	}})
	if r.GapCount != 4 || len(r.Largest) != 3 || r.Largest[0].Start != 17 || r.Largest[1].Start != 3 || r.Largest[2].Start != 10 {
		t.Fatal(r)
	}
}

func TestExplainTraceFailsClosed(t *testing.T) {
	data, err := os.ReadFile(traceFixture)
	if err != nil {
		t.Fatal(err)
	}
	bad := nginxExportPath(t, strings.TrimSpace(string(data))+"\n"+`{"request_id":"secret-payload"}`)
	for _, a := range [][]string{
		{"--trace", traceKey, "--service", "orders"},
		{"--file", traceFixture, "--trace", traceKey},
		{"--file", traceFixture, "--service", "orders"},
		{"--file", bad, "--trace", traceKey, "--service", "orders"},
		{"--file", traceFixture, "--trace", traceKey, "--service", "redis"},
		{"--file", traceFixtures + "retry.jsonl", "--trace", traceKey, "--service", "orders"},
		{"--file", traceFixture, "--trace", traceKey, "--service", "secret-service"},
		{"--file", traceFixture, "--trace", traceKey, "--service", "orders", "--file", bad},
		{"--file", traceFixture, "--trace", "secret-invalid", "--service", "orders"},
		{"--file", traceFixture, "--trace", strings.Repeat("b", 32), "--service", "orders"},
		{"--file", bad + ".missing", "--trace", traceKey, "--service", "orders"},
		{"--file", bad, "--trace", traceKey, "--service", "orders", "--live"},
	} {
		var out bytes.Buffer
		err := Run(context.Background(), append([]string{"explain-trace", "--json"}, a...), &out)
		if err == nil || out.Len() != 0 {
			t.Fatalf("invalid input produced a report: %v", a)
		}
		for _, s := range []string{"secret", traceFixture, bad, traceKey, "label-demo"} {
			if strings.Contains(err.Error(), s) {
				t.Fatal("input exposed in error")
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	err = Run(ctx, []string{"explain-trace", "--file", traceFixture, "--trace", traceKey, "--service", "orders"}, &out)
	if !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-h"}, {"explain-trace", "-h"}} {
		out.Reset()
		if err := Run(context.Background(), args, &out); !errors.Is(err, flag.ErrHelp) || !strings.Contains(out.String(), "explain-trace") {
			t.Fatal(err)
		}
	}
}

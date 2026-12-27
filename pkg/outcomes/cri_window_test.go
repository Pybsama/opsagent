package outcomes_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func TestCRIWindowAcrossBatches(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 5, 0, 0, time.UTC)
	const width = 5 * time.Minute
	opts := outcomes.CRIOptions{Options: withMapping(t), Batch: true, Method: "POST", Route: "/orders/:id"}
	opts.Duration = 0
	var w outcomes.CRIWindow
	add := func(data string, at time.Time) {
		t.Helper()
		if err := w.Add(context.Background(), strings.NewReader(data), opts, at, width); err != nil {
			t.Fatal(err)
		}
	}

	// One high outlier in the first batch and 19 fast records in the second
	// leave P95 at 120 and P99 at 2100. Check late arrival and exact bounds.
	later := strings.Replace(criRow, criTime, "2026-01-08T01:04:59.999999999Z", 1)
	slow := strings.NewReplacer("stdout", "stderr", "120", "2100", "OK", "REJECT").Replace(later)
	open := strings.NewReplacer(criTime, "2026-01-08T01:05:00Z", "120", "0", "OK", "STOP").Replace(criRow)
	expired := strings.Replace(criRow, criTime, "2026-01-08T00:59:59.999999999Z", 1)
	filtered := strings.Replace(criRow, "POST", "GET", 1)
	add(strings.Join([]string{slow, open, expired, filtered}, "\n"), end)
	data, err := json.Marshal(w)
	if err != nil || strings.Contains(string(data), "REJECT") || strings.Contains(string(data), "orders") ||
		strings.Contains(string(data), "labels") || strings.Contains(string(data), "2026-01-08") {
		t.Fatalf("unexpected state %s %v", data, err)
	}
	w = outcomes.CRIWindow{}
	if err := json.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	failed := strings.Replace(criRow, "200", "503", 1)
	batch := strings.Repeat(criRow+"\n", 18) + failed
	add(batch, end)
	tail, _ := w.Summary(end, time.Minute, 2100)
	if tail.Matched != 1 || tail.Failure != 1 || tail.P95MS != 2100 {
		t.Fatalf("latest minute %+v", tail)
	}
	got, count := w.Summary(end, width, 2100)
	opts.Batch, opts.End, opts.Duration = false, end, width
	want := readCRI(t, slow+"\n"+batch, opts)
	if count != 1 || got.P95MS != 120 || got.P99MS != 2100 || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v slow %d, want %+v", got, count, want)
	}
	for threshold, expected := range map[int]int{0: 0, 120: 20, 121: 1, 2101: 0} {
		if _, n := w.Summary(end, width, threshold); n != expected {
			t.Fatalf("threshold %d: got %d", threshold, n)
		}
	}
	opts.Batch, opts.End, opts.Duration = true, time.Time{}, 0
	end = end.Add(time.Minute)
	add("", end)
	got, count = w.Summary(end, width, 2100)
	if count != 1 || got.Matched != 2 || got.Cancelled != 1 || got.P50MS != 0 || got.P95MS != 2100 {
		t.Fatalf("advanced window %+v", got)
	}
	end = end.Add(width)
	add("", end)
	got, count = w.Summary(end, width, 2100)
	if got.Matched != 0 || got.FailureRate != nil || count != 0 || got.Start != end.Add(-width) || got.End != end {
		t.Fatalf("expired window %+v", got)
	}
	if raw, _ := json.Marshal(w); string(raw) != "{}" {
		t.Fatalf("stale buckets %s", raw)
	}
}

func TestCRIWindowMixedStreamAndAtomicErrors(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	opts := outcomes.CRIOptions{Options: outcomes.Options{Service: service}, Batch: true,
		Method: "POST", Route: "/checkout", RequestMessage: "request.done"}
	var w outcomes.CRIWindow
	row := criTime + ` stderr F {"message":"request.done","method":"POST","path":"/checkout","duration":2200,"status":503,"ignored":"secret"}`
	input := criTime + " stdout F startup\n" + row + "\n" + strings.Replace(row, "POST", "GET", 1)
	if err := w.Add(context.Background(), strings.NewReader(input), opts, end, time.Minute); err != nil {
		t.Fatal(err)
	}
	copyOf := w
	for _, bad := range []string{"secret", strings.Replace(row, criTime, "2026-01-08T01:02:00Z", 1)} {
		err := w.Add(context.Background(), strings.NewReader(row+"\n"+bad), opts, end, time.Minute)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("bad batch %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.Add(ctx, strings.NewReader(row), opts, end, time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation %v", err)
	}
	if err := w.Add(context.Background(), strings.NewReader(row), opts, end, time.Minute); err != nil {
		t.Fatal(err)
	}
	for i, win := range []outcomes.CRIWindow{copyOf, w} {
		got, count := win.Summary(end, time.Minute, 2200)
		if count != i+1 || got.Unknown != count || got.Errors5xx != count || got.Matched != count || got.FailureRate != nil {
			t.Fatalf("mixed %+v slow %d", got, count)
		}
	}
	for _, invalid := range []time.Time{end.Add(time.Second), {}, end.Add(-2 * time.Minute)} {
		if err := w.Add(context.Background(), strings.NewReader(""), opts, invalid, time.Minute); err == nil {
			t.Fatal("accepted invalid or regressed clock")
		}
	}
}

func TestCRIWindowStateBounds(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	opts := outcomes.CRIOptions{Options: outcomes.Options{Service: service}, Batch: true}
	var w outcomes.CRIWindow
	// Construct the maximum request count without allocating individual events.
	state := fmt.Sprintf(`{"%d":{"Success":0,"Failure":0,"Cancelled":0,"Unknown":20000000,"Errors5xx":0,"HTTP200Failures":0,"Stderr":0,"MS":{"120":20000000}}}`, end.Unix()-60)
	if err := json.Unmarshal([]byte(state), &w); err != nil {
		t.Fatal(err)
	}
	if err := w.Add(context.Background(), strings.NewReader(criRow), opts, end, time.Minute); err == nil {
		t.Fatal("accepted oversized aggregate")
	}
	for _, raw := range []string{"null", `{"0":null}`, `{"0":{}}`,
		strings.Replace(state, `"120"`, `"-1"`, 1),
		strings.Replace(state, "20000000", "19999999", 1),
		strings.ReplaceAll(state, "20000000", "20000001"),
		strings.Replace(state, `"Stderr":0`, `"Stderr":0,"Stderr":0`, 1),
		strings.Replace(state, `"Stderr":0`, `"Stderr":-1`, 1),
	} {
		if json.Unmarshal([]byte(raw), &w) == nil {
			t.Fatalf("accepted invalid state %s", raw)
		}
	}
	got, slow := w.Summary(end, time.Minute, 120)
	if got.Matched != 20000000 || slow != got.Matched || got.P95MS != 120 {
		t.Fatalf("corrupt state changed window %+v", got)
	}
}

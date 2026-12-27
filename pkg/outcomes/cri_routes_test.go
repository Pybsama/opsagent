package outcomes_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

type oneScan struct {
	io.Reader
	eof bool
}

func (r *oneScan) Read(p []byte) (int, error) {
	if r.eof {
		return 0, errors.New("input scanned again")
	}
	n, err := r.Reader.Read(p)
	r.eof = err == io.EOF
	return n, err
}

func TestAddCRIRoutesStandard(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	base := withMapping(t)
	base.Duration = 0
	opts := []outcomes.CRIOptions{
		{Options: base, Batch: true, Method: "POST", Route: "/orders/:id"},
		{Options: base, Batch: true, Method: "GET", Route: "/orders/:id"},
		{Options: base, Batch: true, Method: "POST", Route: "/other"},
	}
	all, separate := make([]outcomes.CRIWindow, len(opts)), make([]outcomes.CRIWindow, len(opts))
	add := func(batch string) {
		t.Helper()
		input := &oneScan{Reader: strings.NewReader(batch)}
		if err := outcomes.AddCRIRoutes(context.Background(), input, opts, all, end, time.Minute); err != nil {
			t.Fatal(err)
		}
		if !input.eof {
			t.Fatal("incomplete scan")
		}
		for i, o := range opts {
			if err := separate[i].Add(context.Background(), strings.NewReader(batch), o, end, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		if !reflect.DeepEqual(all, separate) {
			t.Fatal("shared scan disagrees with single-route windows")
		}
	}
	other := strings.NewReplacer("POST", "GET", "200", "503", "120", "2500", "OK", "REJECT").Replace(criRow)
	third := strings.NewReplacer("/orders/:id", "/other", "OK", "STOP", criTime, "2026-01-08T01:01:00Z").Replace(criRow)
	add(strings.Join([]string{third, criRow, other, strings.Replace(criRow, ":id", ":key", 1)}, "\n"))
	add(criRow)
	for i, want := range []int{2, 3, 4} {
		if got := all[i].OtherRequests(end); got != want {
			t.Fatalf("route %d got %d other requests, want %d", i, got, want)
		}
	}
	got, slow := all[1].Summary(end, time.Minute, 2500)
	if slow != 1 || got.Failure != 1 || got.Errors5xx != 1 || got.P95MS != 2500 {
		t.Fatalf("GET summary %+v, slow %d", got, slow)
	}
	raw, err := json.Marshal(all)
	if err != nil || strings.Contains(string(raw), "orders") || strings.Contains(string(raw), "REJECT") {
		t.Fatalf("unexpected serialized windows %v", err)
	}
	all = nil
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	end = end.Add(time.Minute)
	add("")
	got, _ = all[2].Summary(end, time.Minute, 0)
	if got.Matched != 1 || got.Cancelled != 1 || all[0].OtherRequests(end) != 1 {
		t.Fatalf("open minute after restart %+v", got)
	}
}

func TestAddCRIRoutesMixedRollback(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	opts := make([]outcomes.CRIOptions, 8)
	for i := range opts {
		opts[i] = outcomes.CRIOptions{Options: outcomes.Options{Service: service}, Batch: true,
			Method: "POST", Route: fmt.Sprintf("/route/%d", i), RequestMessage: "request.done"}
	}
	windows := make([]outcomes.CRIWindow, len(opts))
	row := criTime + ` stdout F {"message":"request.done","method":"POST","path":"/route/7","duration":2100,"status":200}`
	other := strings.Replace(row, "POST", "GET", 1)
	future := "2026-01-08T01:02:00Z"
	data := strings.Join([]string{
		criTime + " stdout F startup", strings.Replace(row, "request.done", "job.done", 1),
		strings.Replace(other, criTime, future, 1), other, row,
	}, "\n")
	if err := outcomes.AddCRIRoutes(context.Background(), strings.NewReader(data), opts, windows, end, time.Minute); err != nil {
		t.Fatal(err)
	}
	last, slow := windows[7].Summary(end, time.Minute, 2100)
	if slow != 1 || last.Unknown != 1 || windows[7].OtherRequests(end) != 1 || windows[0].OtherRequests(end) != 2 {
		t.Fatalf("wrong mixed counts %+v, slow %d", last, slow)
	}

	old, err := json.Marshal(windows)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		ctx  context.Context
		tail string
	}{
		{context.Background(), strings.Replace(other, "2100", `"secret"`, 1)},
		{context.Background(), strings.Replace(row, criTime, future, 1)},
		{cancelled, row},
	} {
		input := strings.Replace(row, "/route/7", "/route/0", 1) + "\n" + tc.tail
		err := outcomes.AddCRIRoutes(tc.ctx, strings.NewReader(input), opts, windows, end, time.Minute)
		saved, _ := json.Marshal(windows)
		if err == nil || strings.Contains(err.Error(), "secret") || string(old) != string(saved) {
			t.Fatalf("rejected batch changed windows or leaked input: %v", err)
		}
	}
}

func TestAddCRIRoutesConfig(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	base := outcomes.CRIOptions{Options: outcomes.Options{Service: service}, Method: "POST", Route: "/orders", Batch: true}
	for _, change := range []func(*outcomes.CRIOptions){
		func(o *outcomes.CRIOptions) { o.Method = base.Method },
		func(o *outcomes.CRIOptions) { o.Method = "" },
		func(o *outcomes.CRIOptions) { o.Route = "" },
		func(o *outcomes.CRIOptions) { o.Route = "/.." },
		func(o *outcomes.CRIOptions) { o.Batch = false },
		func(o *outcomes.CRIOptions) { o.Service = "different" },
		func(o *outcomes.CRIOptions) { o.RequestMessage = "request.done" },
		func(o *outcomes.CRIOptions) { o.LatencyThresholdMS = 123 },
	} {
		second := base
		second.Method = "GET"
		change(&second)
		r := strings.NewReader(criRow)
		err := outcomes.AddCRIRoutes(context.Background(), r, []outcomes.CRIOptions{base, second},
			make([]outcomes.CRIWindow, 2), end, time.Minute)
		if err == nil || r.Len() != len(criRow) {
			t.Fatal("invalid options were not rejected before reading")
		}
	}
	for _, size := range [][2]int{{0, 0}, {1, 1}, {2, 1}, {9, 9}} {
		opts := make([]outcomes.CRIOptions, size[0])
		for i := range opts {
			opts[i] = base
			opts[i].Route = fmt.Sprintf("/orders/%d", i)
		}
		err := outcomes.AddCRIRoutes(context.Background(), strings.NewReader(""), opts, make([]outcomes.CRIWindow, size[1]), end, time.Minute)
		if err == nil {
			t.Fatalf("accepted invalid options/window lengths %v", size)
		}
	}
}

func TestAddCRIRoutesSharedLimit(t *testing.T) {
	end := time.Date(2026, 1, 8, 1, 1, 0, 0, time.UTC)
	opts := []outcomes.CRIOptions{
		{Options: outcomes.Options{Service: service}, Batch: true, Method: "POST", Route: "/orders/:id"},
		{Options: outcomes.Options{Service: service}, Batch: true, Method: "GET", Route: "/orders/:id"},
	}
	state := fmt.Sprintf(`{"%d":{"Success":0,"Failure":0,"Cancelled":0,"Unknown":10000000,"Errors5xx":0,"HTTP200Failures":0,"Stderr":0,"MS":{"120":10000000}}}`, end.Unix()-60)
	var windows []outcomes.CRIWindow
	if err := json.Unmarshal([]byte("["+state+","+state+"]"), &windows); err != nil {
		t.Fatal(err)
	}
	if err := outcomes.AddCRIRoutes(context.Background(), strings.NewReader(criRow), opts, windows, end, time.Minute); err == nil {
		t.Fatal("accepted aggregate over the shared request limit")
	}
	for _, w := range windows {
		if got, _ := w.Summary(end, time.Minute, 0); got.Matched != 10000000 || w.OtherRequests(end) != 0 {
			t.Fatal("overflow committed a partial batch")
		}
	}
}

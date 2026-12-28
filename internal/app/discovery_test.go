//go:build linux || darwin

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
	"github.com/sky-bai/opsagent/pkg/outcomes"
	bolt "go.etcd.io/bbolt"
)

func discoveryArgs(dir string) []string {
	return []string{"--live", "--service", "orders-api", "--cri-file", filepath.Join(dir, "orders.log"), "--cri-follow", "--cri-discover", "--history", filepath.Join(dir, "d.db"), "--archive-prefix", "rotated-", "--cri-request-message", "request.done"}
}

func TestDiscoveryOptions(t *testing.T) {
	args := discoveryArgs(t.TempDir())
	parse := func(extra ...string) (monitorConfig, error) {
		return parseMonitor(context.Background(), append(args, extra...), io.Discard)
	}
	c, err := parse()
	if err != nil || c.stream.minRequests != 20 || c.window != 5*time.Minute {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"--method", "GET"}, {"--route", "/x"}, {"--cri-routes", "a=GET /a,b=GET /b"}, {"--window", "7m"}, {"--window", "0s"}, {"--cri-follow=false"}, {"--ai"}, {"--cri-min-requests", "0"}, {"--outcome-map", "a"}} {
		if _, err := parse(bad...); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := parseMonitor(context.Background(), append(streamArgs(t.TempDir()), "--cri-show-templates"), io.Discard); err == nil {
		t.Fatal("templates outside discovery")
	}
	d, err := parse("--cri-show-templates")
	if err != nil || c.criScope() == d.criScope() {
		t.Fatal("template scope")
	}
}

func TestDiscoveryRestartLateRowsAndRecovery(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	c, err := parseMonitor(ctx, append(discoveryArgs(dir), "--cri-show-templates", "--max-bytes", "1024"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	c.notify.Channel = "feishu"
	sent := 0
	at := time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC)
	run := func() incident {
		t.Helper()
		j, err := openJournal(c.history, "scope", false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer j.close()
		m := monitor{cfg: c, journal: j, send: func(_ context.Context, _ notify.Config, text string) error {
			sent++
			if strings.Contains(text, "checkout") {
				t.Fatal("sent template")
			}
			return nil
		}}
		defer m.session.Close()
		for i := 0; i < 10; i++ {
			e, err := m.discoveryRound(ctx, at)
			if err != nil {
				t.Fatal(err)
			}
			if e.Discovery.State != "catching_up" {
				return e
			}
		}
		t.Fatal("reader did not catch up")
		return incident{}
	}
	batch := func(at time.Time, ms, n int) string {
		return strings.Repeat(streamInput(at.Add(-time.Minute), ms, 200), n)
	}
	text := ""
	for i := 1; i <= 3; i++ {
		text += batch(at.Add(-time.Duration(i)*c.window), 100, 20)
	}
	streamWrite(t, dir, text+batch(at, 100, 18)+batch(at, 600, 2), false)
	e := run()
	if e.Status != "alert" || len(e.Discovery.Routes) != 1 || e.Discovery.Routes[0].Template != "/checkout" || e.Discovery.Routes[0].P95MS != 600 || sent != 1 {
		t.Fatal(e, sent)
	}
	if run().Changed || sent != 1 {
		t.Fatal("duplicate after restart")
	}
	streamWrite(t, dir, batch(at, 700, 1), true)
	if got := run().Discovery.Routes[0]; got.Requests != 21 || got.P95MS != 600 {
		t.Fatal(got)
	}
	for i := 0; i < 5; i++ {
		at = at.Add(c.window)
		streamWrite(t, dir, batch(at, 600, 20), true)
		if e = run(); e.Status != "alert" || sent != 1 {
			t.Fatal("learned an outage", e, sent)
		}
	}
	if e.Discovery.Routes[0].BaselineSource != "frozen" {
		t.Fatal(e)
	}
	at = at.Add(c.window)
	if e = run(); e.Status != "incomplete" || len(e.Discovery.Unresolved) != 1 {
		t.Fatal(e)
	}
	streamWrite(t, dir, batch(at, 100, 1), true)
	if e = run(); e.Status != "incomplete" || sent != 1 {
		t.Fatal(e)
	}
	streamWrite(t, dir, batch(at, 100, 19), true)
	if e = run(); e.Status != "recovered" || sent != 2 {
		t.Fatal(e, sent)
	}
	if run().Changed || sent != 2 {
		t.Fatal("repeated recovery")
	}
}

func TestDiscoveryCapacityIntegrityAndExpiry(t *testing.T) {
	j, err := openJournal(filepath.Join(t.TempDir(), "d.db"), "test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	end := time.Now().UTC().Truncate(time.Hour)
	s := discoveryStore{db: j.db, end: end, width: time.Hour}
	key := s.earliest().Unix()
	for i := 0; i <= maxDiscovered; i++ {
		err := s.visit(outcomes.CRIRequestSample{At: s.earliest(), ID: fmt.Sprint(i), DurationMS: i, Method: "GET"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !s.delta[key].Capacity || s.Commit(nil, []byte("a")) != nil {
		t.Fatal("overflow not marked")
	}
	if s.Commit(nil, []byte("b")) == nil {
		t.Fatal("accepted stale cursor")
	}
	s.end = end.Add(time.Hour)
	if s.Commit([]byte("a"), []byte("b")) != nil {
		t.Fatal("expiration failed")
	}
	if err := j.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(discoveryBucket))
		if b.Get(slotKey(key)) != nil {
			t.Fatal("expired slot retained")
		}
		return b.Put(slotKey(end.Unix()), []byte("bad"))
	}); err != nil {
		t.Fatal(err)
	}
	if s.build(&discoveryReport{Start: end}, 0, nil) == nil {
		t.Fatal("corrupt slot used")
	}
}

func TestDiscoveryPartialBadBatchAndRanking(t *testing.T) {
	dir := t.TempDir()
	c, err := parseMonitor(context.Background(), append(discoveryArgs(dir), "--cri-min-requests", "1", "--api-p95-ms", "500"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	j, err := openJournal(c.history, "test", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer j.close()
	m := monitor{cfg: c, journal: j}
	defer m.session.Close()
	at := time.Now().UTC().Truncate(c.window)
	run := func(state string) incident {
		t.Helper()
		e, err := m.discoveryRound(context.Background(), at)
		if err != nil || e.Discovery.State != state {
			t.Fatal(e, err)
		}
		return e
	}
	var text strings.Builder
	for i := 0; i < 80; i++ {
		line := streamInput(at.Add(-time.Minute), 100+i, 200)
		text.WriteString(strings.Replace(line, "/checkout", fmt.Sprintf("/test%d", i), 1))
	}
	streamWrite(t, dir, text.String()+strings.TrimSuffix(streamInput(at.Add(-time.Minute), 900, 503), "\n"), false)
	run("partial")
	streamWrite(t, dir, "\n", true)
	e := run("ready")
	d := e.Discovery
	if d.AlertCount != 1 || d.RouteCount != 81 || len(d.Routes) != 64 || d.Routes[0].P95MS != 900 || d.Routes[1].P95MS != 179 {
		t.Fatal(d)
	}
	raw, _ := json.Marshal(e)
	data, _ := os.ReadFile(c.history)
	if strings.Contains(string(raw)+string(data), "checkout") {
		t.Fatal("template leaked")
	}
	streamWrite(t, dir, streamInput(at.Add(-time.Minute), 1, 200)+"invalid\n", true)
	if e := run("unavailable"); len(e.Discovery.Unresolved) != 1 {
		t.Fatal("bad batch cleared alert")
	}
	if err := j.db.View(func(tx *bolt.Tx) error {
		slot, err := loadSlot(tx.Bucket([]byte(discoveryBucket)), d.Start.Unix())
		if err == nil && slot.Routes[d.Routes[0].ID].Requests != 1 {
			t.Fatal("committed a prefix of failed batch")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

//go:build linux || darwin

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/pkg/notify"
)

func TestCasebookCRIIsolation(t *testing.T) {
	t.Setenv(openAIRank.keyEnv, lessonFakeKey)
	ctx := context.Background()
	end := time.Date(2025, 4, 2, 12, 0, 0, 0, time.UTC)
	file := caseFixture(t, `{"schema":1,"cases":[`+validRecord+`]}`)
	type capture struct {
		notices []string
		bodies  []string
	}
	run := func(enabled bool) capture {
		dir := t.TempDir()
		args := append(discoveryArgs(dir), "--api-p95-ms", "1000", "--discovery-rca", "--ai", "--ai-provider", "openai", "--ai-budget", "1")
		if enabled {
			args = append(args, "--casebook", file, "--casebook-env", "lab")
		}
		cfg, err := parseMonitor(ctx, args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		cfg.notify.Channel = "feishu"
		streamWrite(t, dir, strings.Repeat(streamInput(end.Add(-time.Minute), 1800, 503), 20), false)
		var calls capture
		for i := range 2 {
			j, err := openJournal(cfg.history, cfg.criScope(), false, false)
			if err != nil {
				t.Fatal(err)
			}
			m := monitor{cfg: cfg, journal: j, reg: builtins}
			m.send = func(_ context.Context, _ notify.Config, msg string) error {
				calls.notices = append(calls.notices, msg)
				return nil
			}
			m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Fatal(err)
				}
				calls.bodies = append(calls.bodies, string(raw))
				return cloudResponse(200, responsesFixture(`{"primary":"http","evidence":"errors_5xx","alternative":"latency","incident_id":"","counter":""}`)), nil
			})
			e, err := m.discoveryRound(ctx, end)
			view := j.snapshot()
			stopStream(&m)
			if err != nil || e.Status != "alert" || e.Changed != (i == 0) || e.AIBudget.Attempts != 1-i || len(view.Incidents) != 1 {
				t.Fatal("changed transition or budget", err, e.Status)
			}
			if (enabled && e.Discovery.CasebookStatus != "enabled") || (!enabled && e.Discovery.CasebookStatus != "disabled") {
				t.Fatal("missing report status")
			}
			a := e.Discovery.Routes[0].RCA
			if a.RootCause != "unknown" || (a.Recall != nil) != enabled || (a.Review != nil) != (i == 0) {
				t.Fatal("unexpected review")
			}
			if enabled && (a.Recall.Status != "matched" || len(a.Recall.References) != 1 || a.Recall.References[0].Revision != 1) {
				t.Fatal("missing revision")
			}
			raw, err := json.Marshal(view)
			if err != nil || bytes.Contains(raw, []byte("private-")) || bytes.Contains(raw, []byte("past_cause")) {
				t.Fatal("narrative in journal")
			}
		}
		return calls
	}
	plain, with := run(false), run(true)
	if len(with.notices) != 1 || len(with.bodies) != 1 || !slices.Equal(plain.notices, with.notices) || !slices.Equal(plain.bodies, with.bodies) {
		t.Fatal("casebook changed requests or notices")
	}
}

func TestCasebookAbstention(t *testing.T) {
	book, err := readCasebook(exampleCases)
	if err != nil {
		t.Fatal(err)
	}
	cfg := monitorConfig{book: book, caseEnv: "lab", service: "orders-api"}
	d := aiAlert("r")
	d.End = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := incident{Discovery: d}
	row := &d.Routes[0]
	// An elevated sample with contradictory window evidence is not a clean match.
	cfg.recallCases(&e)
	if row.RCA.Recall.Status != "no_match" {
		t.Fatal("ignored conflicting window")
	}
	row.RCA.Application[0].Dependencies.Disagreement = nil
	cfg.recallCases(&e)
	if len(row.RCA.Recall.References) != 1 || row.RCA.Recall.References[0].ID != "KB-0002" {
		t.Fatal("expected slow MySQL reference")
	}
	row.Requests = 1
	cfg.recallCases(&e)
	if row.RCA.Recall.Status != "insufficient" || len(row.RCA.Recall.References) != 0 {
		t.Fatal("retained an unsupported case")
	}
	row.Requests = 21
	row.Status = "watch"
	cfg.recallCases(&e)
	if row.RCA.Recall.Status != "insufficient" {
		t.Fatal("used watch as alert")
	}
	row.Status = "alert"
	row.RCA.Recall = nil
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	e.Service = strings.Repeat("s", maxDiscoveryBytes-len(raw))
	cfg.recallCases(&e)
	if row.RCA.Recall != nil || row.RCA.RootCause != "unknown" {
		t.Fatal("annotation displaced evidence")
	}
}

func TestCasebookCitationOptions(t *testing.T) {
	t.Setenv(openAIRank.keyEnv, lessonFakeKey)
	base := append(discoveryArgs(t.TempDir()), "--discovery-rca", "--ai-case-references")
	ai := []string{"--ai", "--ai-provider", "openai"}
	local := []string{"--casebook", exampleCases, "--casebook-env", "lab"}
	for _, flags := range [][]string{nil, ai, local} {
		if _, err := parseMonitor(context.Background(), append(base, flags...), io.Discard); err == nil {
			t.Fatal("accepted incomplete opt-in", flags)
		}
	}
	c, err := parseMonitor(context.Background(), append(base, append(ai, local...)...), io.Discard)
	if err != nil || !c.aiCaseReferences {
		t.Fatal("rejected explicit opt-in", err)
	}
}

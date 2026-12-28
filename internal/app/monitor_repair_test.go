package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDiscoveryRepair(t *testing.T) {
	bad := ollamaFixture(strings.Replace(mysqlChoice, "mysql_window_disagreement", "private-marker", 1))
	valid := ollamaFixture(mysqlChoice)
	truncated := strings.Replace(valid, `"stop"`, `"length"`, 1)
	for _, tc := range []struct {
		name, first, second                      string
		limit                                    int
		wantStatus, firstCode, repair, finalCode string
	}{
		{"first pass", valid, "", 2, "selected", "", "", ""},
		{"correct reference", bad, valid, 2, "selected", "counter", "recovered", ""},
		{"length", truncated, valid, 2, "selected", "truncated", "recovered", ""},
		{"budget", bad, "", 1, "fallback", "counter", "budget", "counter"},
		{"no third attempt", bad, truncated, 3, "fallback", "counter", "failed", "truncated"},
		{"network on retry", bad, "timeout", 2, "fallback", "counter", "failed", ""},
		{"provider envelope", "private-marker", "", 2, "fallback", "", "", "envelope"},
		{"tool", strings.Replace(valid, `"role"`, `"tool_calls":[{}],"role"`, 1), "", 2, "fallback", "", "", "tool_call"},
		{"timeout", "timeout", "", 2, "fallback", "", "", ""},
		{"auth", "auth", "", 2, "fallback", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := aiMonitor(t)
			m.cfg.aiProvider, m.cfg.thinking, m.cfg.maxOutput, m.cfg.budget = ollamaCloud.command, "max", 8192, tc.limit
			t.Setenv(ollamaCloud.keyEnv, lessonFakeKey)
			calls := 0
			var prompt, payload string
			m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(req.Body)
				var body struct {
					Messages     []chatMessage
					Think, Model string
					Options      map[string]int
				}
				if err != nil || bytes.Contains(raw, []byte("private-marker")) || json.Unmarshal(raw, &body) != nil || len(body.Messages) != 2 || body.Model != ollamaPinnedModel || body.Think != "max" || body.Options["num_predict"] != 8192 {
					t.Fatal("unsafe request or changed settings")
				}
				if calls > 2 || calls == 2 && tc.second == "" {
					t.Fatal("unexpected request", calls)
				}
				reply := tc.first
				if calls == 1 {
					prompt, payload = body.Messages[0].Content, body.Messages[1].Content
				} else {
					reply = tc.second
					if payload != body.Messages[1].Content || prompt == body.Messages[0].Content || !strings.Contains(body.Messages[0].Content, rankRepairHint(tc.firstCode)) {
						t.Fatal("correction must change only trusted instructions")
					}
					b := m.budget.snapshot(tc.limit, 8192)
					if b.InFlight != 1 || b.Attempts != 2 || b.KnownRequests != 1 {
						t.Fatal(b)
					}
				}
				switch reply {
				case "auth":
					return cloudResponse(401, "private-marker"), nil
				case "timeout":
					return nil, context.DeadlineExceeded
				}
				return cloudResponse(200, reply), nil
			})
			now := time.Now()
			e, err := m.discoveryTransition(context.Background(), now, aiAlert("route"), incident{})
			r := e.Discovery.Routes[0].RCA
			if err != nil || e.AIStatus != tc.wantStatus || e.AIValidation != tc.finalCode || e.Status != "alert" || r.RootCause != "unknown" || (r.Review != nil) != (tc.wantStatus == "selected") {
				t.Fatal(err, e.AIStatus, e.AIValidation, r)
			}
			if e.AIStatus == "selected" && e.AIReason != "" {
				t.Fatal(e.AIReason)
			}
			if tc.repair == "" {
				if e.AIRepair != nil {
					t.Fatal(e.AIRepair)
				}
			} else if e.AIRepair == nil || e.AIRepair.Status != tc.repair || e.AIRepair.FirstValidation != tc.firstCode || (e.AIRepair.FirstUsage != nil) != (calls == 2) {
				t.Fatal(e.AIRepair)
			}
			if tc.second != "" && calls != 2 || e.AIBudget.Attempts != calls || e.AIBudget.InFlight != 0 || e.AIBudget.KnownRequests+e.AIBudget.UnknownRequests != calls {
				t.Fatal(calls, e.AIBudget)
			}
			if calls == 2 && tc.second != "timeout" && (e.Usage == nil || e.AIBudget.TotalTokens != e.AIRepair.FirstUsage.Total+e.Usage.Total) {
				t.Fatal("usage mismatch")
			}
			if tc.second == "timeout" && (e.Usage != nil || e.AIReason != "timeout" || e.AIBudget.UnknownRequests != 1) {
				t.Fatal("stale usage or error")
			}
			raw, _ := json.Marshal(e)
			if bytes.Contains(raw, []byte("private-marker")) {
				t.Fatal("untrusted text in incident")
			}
			dup, err := m.discoveryTransition(context.Background(), now.Add(time.Minute), aiAlert("route"), e)
			if err != nil || dup.Changed || dup.AIRepair != nil || dup.AIBudget.Attempts != calls {
				t.Fatal("duplicated decision", err)
			}
		})
	}
}

func TestMonitorRepair(t *testing.T) {
	m := newTestMonitor(t)
	m.cfg.ai, m.cfg.aiProvider, m.cfg.budget = true, "openai", 2
	t.Setenv(openAIRank.keyEnv, lessonFakeKey)
	calls := 0
	m.transport = cloudTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return cloudResponse(200, responsesFixture("bad-json")), nil
		}
		return cloudResponse(200, responsesFixture(rankFixture)), nil
	})
	e := stepMonitor(t, m, time.Now().UTC(), 0)
	if calls != 2 || e.AIStatus != "selected" || e.AI == nil || e.Alternative == nil || e.AIRepair == nil || e.AIRepair.FirstValidation != "json" || e.AIRepair.Status != "recovered" || e.AIBudget.TotalTokens != 154 {
		t.Fatal(e)
	}
}

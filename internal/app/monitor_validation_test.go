package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMonitorValidation(t *testing.T) {
	t.Setenv(ollamaCloud.keyEnv, lessonFakeKey)
	reply := func(answer string) string {
		return fmt.Sprintf(`{"message":{"role":"assistant","content":%q,"thinking":"private-marker"},"done":true,"done_reason":"stop","prompt_eval_count":55,"eval_count":22}`, answer)
	}
	valid := reply(rankFixture)
	for _, tc := range []struct{ name, raw, want string }{
		{"valid", valid, ""},
		{"bad envelope", "private-marker", "envelope"},
		{"oversized response", strings.Repeat("x", 65537), "response_size"},
		{"wrong role", strings.Replace(valid, "assistant", "private-marker", 1), "envelope"},
		{"truncated", strings.Replace(valid, "stop", "length", 1), "truncated"},
		{"tool", strings.Replace(valid, `"role"`, `"tool_calls":[{"name":"private-marker"}],"role"`, 1), "tool_call"},
		{"tool finish", strings.NewReplacer("stop", "tool_calls", `"role"`, `"tool_calls":[{}],"role"`).Replace(valid), "tool_call"},
		{"empty", reply("  "), "empty"},
		{"tokens", strings.Replace(valid, ":22", ":257", 1), "output_limit"},
		{"oversized answer", reply(strings.Repeat(" ", 2049) + rankFixture), "answer_size"},
		{"syntax", reply("private-marker"), "json"},
		{"trailing object", reply(rankFixture + "{}"), "json"},
		{"missing field", reply(`{"primary":"c2"}`), "fields"},
		{"duplicate", reply(strings.Replace(rankFixture, `"primary"`, `"primary":"c2","primary"`, 1)), "fields"},
		{"wrong type", reply(strings.Replace(rankFixture, `"redis"`, "null", 1)), "fields"},
		{"foreign key", reply(strings.Replace(rankFixture, "counter", "private-marker", 1)), "fields"},
		{"primary", strings.Replace(valid, "c2", "private-marker", 1), "primary"},
		{"evidence", strings.Replace(valid, "redis", "mysql", 1), "evidence"},
		{"counter", reply(strings.Replace(rankFixture, `"counter":""`, `"counter":"private-marker"`, 1)), "counter"},
		{"history", reply(strings.Replace(rankFixture, `"incident_id":""`, `"incident_id":"private-marker"`, 1)), "history"},
		{"alternative", strings.Replace(valid, "c1", "c2", 1), "alternative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestMonitor(t)
			m.cfg.ai, m.cfg.aiProvider = true, ollamaCloud.command
			m.transport = cloudTransport(func(*http.Request) (*http.Response, error) { return cloudResponse(200, tc.raw), nil })
			e := stepMonitor(t, m, time.Now().UTC(), 0)
			raw, err := json.Marshal(e)
			if err != nil || bytes.Contains(raw, []byte("private-marker")) || bytes.Contains(raw, []byte(lessonFakeKey)) {
				t.Fatal("unsafe incident")
			}
			if e.AIValidation != tc.want || bytes.Contains(raw, []byte(`"ai_validation"`)) != (tc.want != "") {
				t.Fatalf("got %s/%s with ai_validation=%q, want %q", e.AIStatus, e.AIReason, e.AIValidation, tc.want)
			}
			if tc.want == "" {
				if e.AIStatus != "selected" || e.AI == nil {
					t.Fatal("unexpected validation for valid choice")
				}
				return
			}
			if e.AIStatus != "fallback" || e.AIReason != "invalid" || e.AI != nil || e.Alternative != nil {
				t.Fatalf("got %s/%s, want fallback/invalid with ai_validation=%s", e.AIStatus, e.AIReason, tc.want)
			}
		})
	}
}

func TestDiscoveryValidation(t *testing.T) {
	missingCounter := strings.Replace(mysqlChoice, "mysql_window_disagreement", "", 1)
	for _, tc := range []struct {
		provider cloudProvider
		reply    string
	}{
		{openAIRank, responsesFixture(missingCounter)},
		{deepSeek, deepSeekFixture(missingCounter)},
	} {
		t.Run(tc.provider.command, func(t *testing.T) {
			m := aiMonitor(t)
			m.cfg.aiProvider = tc.provider.command
			t.Setenv(tc.provider.keyEnv, lessonFakeKey)
			m.transport = cloudTransport(func(*http.Request) (*http.Response, error) { return cloudResponse(200, tc.reply), nil })
			e, err := m.discoveryTransition(context.Background(), time.Now(), aiAlert("first"), incident{})
			if err != nil || e.AIStatus != "fallback" || e.AIReason != "invalid" || e.AIValidation != "counter" || e.Discovery.Routes[0].RCA.Review != nil || e.AIBudget.KnownRequests != 1 {
				t.Fatalf("missing counter accepted or misclassified: %s/%s/%s, err=%v", e.AIStatus, e.AIReason, e.AIValidation, err)
			}
			next, err := m.discoveryTransition(context.Background(), time.Now(), aiAlert("second"), e)
			if err != nil || next.AIReason != "budget" || next.AIValidation != "" {
				t.Fatal("validation leaked into a budget skip", err)
			}
		})
	}
}

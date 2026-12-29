package app

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestMonitorRankPromptWire(t *testing.T) {
	in := rcaInput{
		Facts: map[string]string{"slow_requests": "15", "slow_failed": "1"},
		Candidates: []hypothesis{
			{ID: "slow_candidate", Support: []string{"slow_requests"}, Counter: []string{"slow_failed"}, Verify: "private-check"},
			{ID: "other_candidate", Support: []string{"slow_failed"}},
		},
	}
	for _, entry := range []string{"monitor", "discovery"} {
		in.Entry = entry
		base := rcaPrompt
		if entry == "discovery" {
			base = discoveryRankPrompt
		}
		expected, err := json.Marshal(in.forModel(true))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []cloudProvider{openAIRank, deepSeek, ollamaCloud} {
			t.Run(entry+"/"+p.command, func(t *testing.T) {
				for _, repair := range []string{"", "evidence", "evidence\nprivate-reply"} {
					raw, err := rankBody(p, in, 128, "off", repair)
					if err != nil || bytes.Contains(raw, []byte("private-")) {
						t.Fatal("invalid request or private text in request", err)
					}
					var body struct {
						Instructions, Input string
						Messages            []chatMessage
					}
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Fatal(err)
					}
					prompt, data := body.Instructions, body.Input
					if p.command != openAIRank.command {
						if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Role != "user" {
							t.Fatal("expected only system instructions and user data")
						}
						prompt, data = body.Messages[0].Content, body.Messages[1].Content
					}
					if data != string(expected) || strings.Contains(prompt, "slow_candidate") {
						t.Fatal("changed evidence or candidate leaked into instructions")
					}
					if repair == "evidence" {
						hint, ok := strings.CutPrefix(prompt, base)
						if !ok || !strings.Contains(hint, "evidence") || !strings.Contains(hint, "support") {
							t.Fatal("missing evidence correction")
						}
					} else if prompt != base {
						t.Fatal("unexpected change to initial prompt or unknown repair code")
					}
				}
			})
		}
	}
}

func TestMonitorRankGrounding(t *testing.T) {
	for _, rule := range []string{"多数慢请求", "个别业务失败", "不编造事实", "五个字段", "字符串", "primary", "evidence", "support", "counter", `incident_id 始终填 ""`, "alternative", "不同", "仅一个候选"} {
		if !strings.Contains(discoveryRankPrompt, rule) {
			t.Errorf("missing discovery instruction %q", rule)
		}
	}
	for reason, want := range map[string]string{
		"truncated": "紧凑", "answer_size": "紧凑", "empty": "JSON", "json": "JSON", "fields": "字符串",
		"primary": "primary", "alternative": "另一个", "evidence": "support", "counter": "counter", "history": `incident_id 必须填 ""`,
	} {
		if !strings.Contains(rankRepairHint(reason), want) {
			t.Errorf("missing targeted correction for %s", reason)
		}
	}
}

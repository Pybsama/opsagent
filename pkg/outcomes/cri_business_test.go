package outcomes_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sky-bai/opsagent/pkg/outcomes"
)

func TestBusinessRule(t *testing.T) {
	rule := outcomes.BusinessRule{Field: "response2._code", SuccessCodes: []int{0, -1, 200}}
	if err := rule.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw           string
		known, failed bool
	}{
		{"0", true, false}, {"-1", true, false}, {"200", true, false},
		{"-42", true, true}, {"2147483647", true, true}, {"-2147483648", true, true},
		{"", false, false}, {" 0", false, false}, {"+1", false, false}, {"null", false, false},
		{"1.0", false, false}, {"0e0", false, false}, {"-2147483649", false, false},
		{"2147483648", false, false}, {"secret", false, false},
	} {
		known, failed := rule.Classify(tc.raw)
		if known != tc.known || failed != tc.failed {
			t.Errorf("Classify(%q) = %v, %v", tc.raw, known, failed)
		}
	}
	for _, field := range []string{"", "1code", ".code", "response.", "a.b.c", "a..code", "a.0",
		"response-code", "code,secret", "code | fields secret", "code\n", `a."secret"`, "*", strings.Repeat("a", 129)} {
		rule.Field = field
		if err := rule.Validate(); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("field %q: %v", field, err)
		}
	}
	rule.Field = "code"
	for _, codes := range [][]int{nil, {}, {0, 1, 0}, make([]int, 65)} {
		rule.SuccessCodes = codes
		if rule.Validate() == nil {
			t.Errorf("accepted %v", codes)
		}
	}
}

func TestScanCRIRequestsWithBusiness(t *testing.T) {
	for _, format := range []struct{ message, row string }{
		{"", strings.Replace(criRow, "/orders/:id", "/orders/42?secret", 1)},
		{"request.done", accessLine},
	} {
		for _, tc := range []struct {
			field, data   string
			known, failed bool
		}{
			{"code", `"code":0`, true, false},
			{"code", `"code":"-23"`, true, true},
			{"response.code", `"response":{"code":"-1","body":"secret"}`, true, false},
			{"response.code", `"response":{"code":-23}`, true, true},
			{"response.code", `"response":"{\"code\":0}"`, true, false},
			{"response.code", `"response":"{\"code\":\"-23\"}"`, true, true},
			{"response.code", `"code":0,"response":{"other":0}`, false, false},
			{"response.code", `"response":"secret"`, false, false},
			{"response.code", `"response":"{\"code\":0,\"code\":1}"`, false, false},
			{"response.code", `"response":"{\"code\":0} secret"`, false, false},
			{"response.code", `"response":[{"code":0}]`, false, false},
			{"code", `"code":null`, false, false},
			{"code", `"code":false`, false, false},
			{"code", `"code":0.1`, false, false},
			{"code", `"code":"secret"`, false, false},
		} {
			rule := outcomes.BusinessRule{Field: tc.field, SuccessCodes: []int{0, -1}}
			row := strings.TrimSuffix(format.row, "}") + "," + tc.data + "}"
			want := scanRequests(t, format.message, row)[0]
			if want.BusinessKnown || want.BusinessFailed {
				t.Fatal("unexpected business result without a rule")
			}
			want.BusinessKnown, want.BusinessFailed = tc.known, tc.failed
			var got []outcomes.CRIRequestSample
			err := outcomes.ScanCRIRequestsWithBusiness(context.Background(), strings.NewReader(row), "labels", format.message,
				&rule, func(s outcomes.CRIRequestSample) error {
					got = append(got, s)
					return nil
				})
			if err != nil || len(got) != 1 || got[0] != want {
				t.Errorf("%q %s: got %+v, %v, want %+v", format.message, tc.data, got, err, want)
			}
			data, err := json.Marshal(want)
			if err != nil || strings.Contains(string(data), "secret") || strings.Contains(strings.ToLower(string(data)), "business") {
				t.Fatalf("unexpected output %s, %v", data, err)
			}
		}
	}
}

func TestScanCRIRequestsWithBusinessRejectsAmbiguity(t *testing.T) {
	reject := func(message, row, field string) {
		t.Helper()
		rule := outcomes.BusinessRule{Field: field, SuccessCodes: []int{0}}
		err := outcomes.ScanCRIRequestsWithBusiness(context.Background(), strings.NewReader(row), "labels", message,
			&rule, func(outcomes.CRIRequestSample) error {
				t.Fatal("visited invalid row")
				return nil
			})
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected redacted error, got %v", err)
		}
	}
	reject("", criRow, "code | fields secret")
	reject("", strings.TrimSuffix(criRow, "}")+`,"code":0,"code":"secret"}`, "code")
	reject("request.done", strings.TrimSuffix(accessLine, "}")+`,"response":{"code":0,"code":"secret"}}`, "response.code")
}

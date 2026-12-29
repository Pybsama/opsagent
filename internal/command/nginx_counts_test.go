package command

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNginxExpectedCounts(t *testing.T) {
	const prev, curr = "--expected-previous-count", "--expected-current-count"
	for _, file := range []string{"timed.jsonl", "timed.txt"} {
		t.Run(file, func(t *testing.T) {
			path := filepath.Join("../../examples/nginx", file)
			run := func(path string, wantErr string, flags ...string) string {
				t.Helper()
				args := []string{"diagnose", "--source", "nginx", "--file", path, "--service", "orders-api", "--method", "GET", "--route", "/orders/:id", "--end", "2026-01-08T10:00:00+08:00", "--duration", "30m"}
				var out, diag bytes.Buffer
				code := execute(context.Background(), append(args, flags...), &out, &diag)
				if wantErr == "" {
					if code != 0 || diag.Len() != 0 || out.Len() == 0 {
						t.Fatalf("valid counts rejected: exit %d", code)
					}
				} else if code == 0 || out.Len() != 0 || !strings.Contains(diag.String(), wantErr) || strings.Contains(diag.String(), path) || strings.Contains(diag.String(), "/orders/") {
					t.Fatalf("expected safe failure containing %q, got exit %d and %d stdout bytes", wantErr, code, out.Len())
				}
				return out.String()
			}
			baseline := run(path, "", "--json")
			for _, flags := range [][]string{{prev, "2"}, {curr, "3"}, {prev, "2", curr, "3"}} {
				if run(path, "", append(flags, "--json")...) != baseline {
					t.Fatal("count check changed the report")
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Remove an in-window request while leaving both windows nonempty.
			lines := bytes.Split(raw, []byte("\n"))
			short := filepath.Join(t.TempDir(), "incomplete.log")
			if err := os.WriteFile(short, bytes.Join(append(lines[:5], lines[6:]...), []byte("\n")), 0600); err != nil {
				t.Fatal(err)
			}
			for _, mode := range [][]string{nil, {"--json"}} {
				run(path, "previous window: expected 3 requests, actual 2", append(mode, prev, "3")...)
				run(path, "current window: expected 4 requests, actual 3", append(mode, prev, "2", curr, "4", "--app-log", "absent")...)
				run(short, "current window: expected 3 requests, actual 2", append(mode, curr, "3")...)
			}
		})
	}
}

func TestInvalidExpectedCounts(t *testing.T) {
	for _, name := range []string{"--expected-previous-count", "--expected-current-count"} {
		for _, value := range []string{"0", "-1", "1.5", "invalid", "", "999999999999999999999"} {
			var out, diag bytes.Buffer
			args := []string{"diagnose", "--file", "../../examples/nginx/timed.jsonl", name, value}
			if execute(context.Background(), args, &out, &diag) == 0 || out.Len() != 0 || diag.Len() == 0 {
				t.Errorf("accepted %s=%q", name, value)
			}
		}
		var out, diag bytes.Buffer
		args := []string{"diagnose", "--source", "app", "--service", "orders-api", "--file", "../../examples/incident/app.jsonl", name, "3"}
		if execute(context.Background(), args, &out, &diag) == 0 || out.Len() != 0 || diag.Len() == 0 {
			t.Errorf("accepted %s for app", name)
		}
	}
}

func TestExpectedCountsWithEmptyWindow(t *testing.T) {
	raw, err := os.ReadFile("../../examples/nginx/timed.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(raw, []byte("\n"))
	for _, tc := range []struct {
		name, flag, expected, baseline string
		data                           []byte
	}{
		{"current", "--expected-current-count", "current window: expected 3 requests, actual 0", "previous=2 current=0", bytes.Join(lines[:4], []byte("\n"))},
		{"previous", "--expected-previous-count", "previous window: expected 2 requests, actual 0", "previous=0 current=3", bytes.Join(lines[4:], []byte("\n"))},
		{"neither", "--expected-current-count", "current window: expected 3 requests, actual 0", "no matching requests", []byte{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private.log")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			base := []string{"diagnose", "--source", "nginx", "--file", path, "--method", "GET", "--route", "/orders/:id", "--duration", "30m", "--end", "2026-01-08T10:00:00+08:00"}
			for _, jsonMode := range []bool{false, true} {
				for _, withCount := range []bool{false, true} {
					args := append([]string(nil), base...)
					if jsonMode {
						args = append(args, "--json")
					}
					want := tc.baseline
					if withCount {
						count := "3"
						if tc.name == "previous" {
							count = "2"
						}
						args = append(args, tc.flag, count)
						want = tc.expected
					}
					var out, diag bytes.Buffer
					code := execute(context.Background(), args, &out, &diag)
					if code == 0 || out.Len() != 0 || !strings.Contains(diag.String(), want) || strings.Contains(diag.String(), path) {
						t.Fatalf("json=%t count=%t: exit=%d stdout=%q stderr=%q", jsonMode, withCount, code, out.String(), diag.String())
					}
				}
			}
		})
	}
}

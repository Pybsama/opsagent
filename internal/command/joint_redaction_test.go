package command

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sky-bai/opsagent/internal/app"
	"github.com/sky-bai/opsagent/pkg/applog"
	"github.com/sky-bai/opsagent/pkg/nginxlog"
)

// Exclude access-log accounting: projection drops the health check.
type jointReport struct {
	Previous, Current nginxlog.Window
	Application       applog.Result
	Report            app.Report
}

func TestJointRedaction(t *testing.T) {
	for _, file := range []string{"timed.jsonl", "timed.txt"} {
		t.Run(file, func(t *testing.T) {
			dir := t.TempDir()
			read := func(name string) string {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join("../../examples", name))
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
			write := func(name, raw string) string {
				t.Helper()
				path := filepath.Join(dir, "private-"+name)
				if os.WriteFile(path, []byte(raw), 0600) != nil {
					t.Fatal("cannot write fixture")
				}
				return path
			}
			// Every injected value shares a prefix so even a single leaked field fails.
			access := strings.Replace(read("nginx/"+file), "/orders/5", "/orders/FAKE_path?token=FAKE_query", 1)
			if file == "timed.txt" {
				access = strings.ReplaceAll(access, `"Example"`, `"FAKE_agent"`)
			} else {
				access = strings.ReplaceAll(access, `"status":`, `"http_user_agent":"FAKE_header","status":`)
			}
			events := strings.Replace(read("incident/app.jsonl"), `"user":"example","query":"demo"`, `"cookie":"FAKE_cookie","contact":{"email":"FAKE_contact"},"sql":{"params":["FAKE_param"]}`, 1)
			if !strings.Contains(access, "FAKE_query") || !strings.Contains(events, "FAKE_param") {
				t.Fatal("fixture markers missing")
			}
			nginxPath, appPath := write("nginx", access), write("app", events)
			run := func(wantErr string, args ...string) string {
				t.Helper()
				var out, diag bytes.Buffer
				code := execute(context.Background(), args, &out, &diag)
				for _, s := range []string{out.String(), diag.String()} {
					if strings.Contains(s, "FAKE_") || strings.Contains(s, dir) || strings.Contains(s, "private-") {
						t.Fatal("marker or path in CLI output")
					}
				}
				if wantErr != "" {
					if code == 0 || out.Len() != 0 || !strings.Contains(diag.String(), wantErr) {
						t.Fatalf("%s: expected failure mentioning %s with empty stdout", args[0], wantErr)
					}
				} else if code != 0 || diag.Len() != 0 || out.Len() == 0 {
					t.Fatalf("%s failed or wrote unexpected output", args[0])
				}
				return out.String()
			}
			diagnose := func(nginx, events string, original, db bool, wantErr string) jointReport {
				t.Helper()
				args := []string{"diagnose", "--source", "nginx", "--file", nginx, "--app-log", events,
					"--service", "orders-api", "--method", "GET", "--duration", "30m", "--end", "2026-01-08T10:00:00+08:00",
					"--host-file", "../../examples/incident/host.json", "--json"}
				if original {
					args = append(args, "--route", "/orders/:id")
				}
				if db {
					args = append(args, "--db-snapshot", "../../examples/incident/db.json")
				}
				raw := run(wantErr, args...)
				var r jointReport
				if wantErr == "" && json.Unmarshal([]byte(raw), &r) != nil {
					t.Fatal("invalid joint report")
				}
				return r
			}
			full := diagnose(nginxPath, appPath, true, true, "")
			partial := diagnose(nginxPath, appPath, true, false, "")
			if full.Previous.P95MS != 120 || full.Current.P95MS != 3200 || full.Current.Errors5xx != 1 || full.Application.Matched != 3 || full.Application.PoolTimeouts != 2 {
				t.Fatal("unexpected window metrics")
			}
			var tools []string
			for _, e := range full.Report.Evidence {
				tools = append(tools, e.Tool)
			}
			if !slices.Equal(tools, []string{"api", "host", "logs", "db", "sql"}) || len(full.Report.Missing) != 0 || len(full.Report.Findings) == 0 ||
				!slices.Equal(full.Report.Findings[0].Sources, []string{"db", "sql"}) || full.Report.Findings[0].Verify == "" ||
				!slices.Equal(partial.Report.Missing, []string{"db", "sql"}) {
				t.Fatal("unexpected evidence, missing groups or finding")
			}

			redactNginx := func(path, wantErr string) string {
				return run(wantErr, "redact", "--source", "nginx", "--file", path, "--method", "GET", "--route", "/orders/:id")
			}
			redactApp := func(path, wantErr string) string {
				return run(wantErr, "redact", "--source", "app", "--file", path, "--service", "orders-api")
			}
			n, a := redactNginx(nginxPath, ""), redactApp(appPath, "")
			checkProjection(t, n, 6, "time_iso8601", "request_method", "uri", "status", "request_time")
			checkProjection(t, a, 5, "time", "service", "event")
			cleanN, cleanA := write("clean-nginx", n), write("clean-app", a)
			if !reflect.DeepEqual(full, diagnose(cleanN, cleanA, false, true, "")) || !reflect.DeepEqual(partial, diagnose(cleanN, cleanA, false, false, "")) {
				t.Fatal("redaction changed aggregate metrics or the joint diagnosis")
			}

			badN := write("bad-nginx", access+"FAKE_broken_nginx\n")
			badA := write("bad-app", events+"FAKE_broken_app\n")
			diagnose(badN, appPath, true, true, "nginx: line 8")
			redactNginx(badN, "nginx: line 8")
			diagnose(nginxPath, badA, true, true, "app: line 6")
			redactApp(badA, "app: line 6")
		})
	}
}

func checkProjection(t *testing.T, raw string, count int, keys ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) != count {
		t.Fatalf("projected %d rows, want %d", len(lines), count)
	}
	for _, line := range lines {
		var fields map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &fields) != nil || len(fields) != len(keys) {
			t.Fatal("unexpected projected fields")
		}
		for _, k := range keys {
			if _, ok := fields[k]; !ok {
				t.Fatalf("missing projected field %s", k)
			}
		}
		if uri, ok := fields["uri"]; ok && string(uri) != `"/redacted"` {
			t.Fatal("unexpected projected URI")
		}
	}
}

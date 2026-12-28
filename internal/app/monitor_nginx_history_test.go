package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestNginxMonitorHistory(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Minute)
	orders := strings.NewReplacer(
		"2026-04-02T10:05:10+08:00", end.Add(-7*time.Minute).Format(time.RFC3339),
		"2026-04-02T10:43:00+08:00", end.Add(-2*time.Minute).Format(time.RFC3339),
		`"status":503`, `"status":200`,
	).Replace(nginxExport)
	products := strings.NewReplacer("/orders/", "/products/", "3.200", "0.120").Replace(orders)
	log := nginxExportPath(t, orders+products)
	args := []string{"monitor", "--live", "--once", "--service", "shop", "--nginx-file", log}
	run := func(t *testing.T, path string, flags ...string) (incident, error) {
		t.Helper()
		var out bytes.Buffer
		var e incident
		err := Run(context.Background(), append(append(args, "--history", path), flags...), &out)
		if err != nil {
			if out.Len() != 0 || strings.Contains(err.Error(), "/products") || strings.Contains(err.Error(), "/orders") {
				t.Fatal("history rejection exposed a report or a route")
			}
		} else if json.Unmarshal(out.Bytes(), &e) != nil {
			t.Fatal("expected a monitor result")
		}
		return e, err
	}

	// Inspect fresh journals independently so a file permission error on
	// reopen cannot be mistaken for a successful scope check.
	fresh := func(t *testing.T, status string, flags ...string) (string, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "history.db")
		e, err := run(t, path, flags...)
		if err != nil || e.Status != status {
			t.Fatalf("expected %s, got %s: %v", status, e.Status, err)
		}
		db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var scope string
		err = db.View(func(tx *bolt.Tx) error {
			scope = string(tx.Bucket([]byte("opsagent.monitor.v1")).Get([]byte("scope")))
			return nil
		})
		if err != nil || scope == "" || strings.Contains(scope, "/orders") || strings.Contains(scope, "/products") {
			t.Fatal("missing or unredacted history scope")
		}
		return path, scope
	}
	path, original := fresh(t, "alert", "--route", "/orders/:id")
	_, equivalent := fresh(t, "alert", "--route", "/orders/:id", "--window", "300s")
	if original != equivalent {
		t.Fatal("equivalent durations changed scope")
	}
	t.Run("unfiltered window and ranking", func(t *testing.T) {
		_, all := fresh(t, "alert")
		_, shorter := fresh(t, "alert", "--window", "4m")
		_, ranked := fresh(t, "alert", "--rank-routes", "/orders/:id", "--rank-min-requests", "1")
		if all == shorter || all != ranked {
			t.Fatal("unfiltered history must depend on window length, not ranking options")
		}
	})
	for _, tc := range []struct {
		name, status string
		flags        []string
	}{
		{"other route", "ok", []string{"--route", "/products/:id"}},
		{"all routes", "alert", nil},
		{"other window", "alert", []string{"--route", "/orders/:id", "--window", "4m"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, scope := fresh(t, tc.status, tc.flags...)
			if scope == original || scope == "shop/api" {
				t.Fatal("different monitoring scopes share a history identity")
			}
			if _, err := run(t, path, tc.flags...); !errors.Is(err, errJournal) {
				t.Fatalf("expected incompatible history rejection, got %v", err)
			}
		})
	}
	t.Run("restart and legacy history", func(t *testing.T) {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Skip("filesystem cannot represent a private journal")
		}
		e, err := run(t, path, "--route", "/orders/:id", "--window", "300s")
		if err != nil || e.Status != "alert" || e.Changed {
			t.Fatal("same scope should resume the original alert")
		}
		legacy := filepath.Join(t.TempDir(), "legacy.db")
		j, err := openJournal(legacy, "shop/api", false, false)
		if err != nil {
			t.Fatal(err)
		}
		j.close()
		if _, err := run(t, legacy); !errors.Is(err, errJournal) {
			t.Fatal("legacy history must not be reused for monitoring")
		}
		reader, err := openJournal(legacy, "", false, true)
		if err != nil {
			t.Fatal(err)
		}
		reader.close()
	})
}

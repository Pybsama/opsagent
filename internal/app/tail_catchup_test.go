//go:build linux || darwin

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sky-bai/opsagent/internal/logcursor"
)

const catchupRow = `{"time":"2026-01-08T09:30:00Z","service":"orders-api","status":200}` + "\n"

func TestTailCatchUpRounds(t *testing.T) {
	for _, limit := range []int{1, 2, 8} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			dir := t.TempDir()
			c := tailConfig{source: "outcomes", maxBatches: limit, cursor: logcursor.Options{
				Path: filepath.Join(dir, "events"), Checkpoint: filepath.Join(dir, "cursor"), MaxBytes: len(catchupRow),
			}}
			c.opts.Service = "orders-api"
			// Two full rounds, then a partial record that must wait for a newline.
			if err := os.WriteFile(c.cursor.Path, []byte(strings.Repeat(catchupRow, 2*limit)+catchupRow[:10]), 0600); err != nil {
				t.Fatal(err)
			}
			var offset int64
			for _, count := range []int{limit, limit, 1} {
				var out bytes.Buffer
				if err := c.consumeRound(context.Background(), &out); err != nil {
					t.Fatal(err)
				}
				dec := json.NewDecoder(&out)
				for i := 0; i < count; i++ {
					var b tailReport
					if err := dec.Decode(&b); err != nil {
						t.Fatal(err)
					}
					partial := offset == int64(2*limit*len(catchupRow))
					end := offset
					if !partial {
						end += int64(len(catchupRow))
					}
					if b.Start != offset || b.End != end || b.More == partial || b.Partial != partial || (b.Result == nil) != partial {
						t.Fatalf("unexpected batch at %d: %+v", offset, b)
					}
					want := "catching_up"
					if partial {
						want = "partial"
					} else if i+1 == limit {
						want = "batch_limit"
					}
					if b.Reader.Batch != i+1 || b.Reader.MaxBatches != limit || b.Reader.State != want ||
						b.Reader.BacklogBytes != int64(2*limit*len(catchupRow)+10)-end {
						t.Fatalf("unexpected round progress: %+v", b.Reader)
					}
					offset = end
				}
				if err := dec.Decode(new(tailReport)); err != io.EOF {
					t.Fatal("read past the round limit or polled an incomplete line again")
				}
			}
		})
	}
}

type interruptTailWriter struct {
	writes int
	cancel context.CancelFunc
}

func (w *interruptTailWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 8 {
		if w.cancel == nil {
			return 0, io.ErrClosedPipe
		}
		w.cancel()
	}
	return len(p), nil
}

func TestTailCatchUpInterrupted(t *testing.T) {
	for _, mode := range []string{"cancel", "output error"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "events")
			if err := os.WriteFile(file, []byte(strings.Repeat(catchupRow, 9)), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"tail", "--source", "outcomes", "--service", "orders-api", "--file", file,
				"--checkpoint", filepath.Join(dir, "cursor"), "--max-bytes", strconv.Itoa(len(catchupRow))}
			// The first eight batches must be reached without the five-second wait.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			var w interruptTailWriter
			if mode == "cancel" {
				w.cancel = cancel
			}
			err := Run(ctx, append(args, "--every", "5s"), &w)
			if (err != nil) != (mode == "output error") || w.writes != 8 {
				t.Fatalf("writes=%d err=%v", w.writes, err)
			}
			// Only the first seven successful outputs were committed.
			var next tailReport
			raw := localOutput(t, args...)
			if json.Unmarshal([]byte(raw), &next) != nil || next.Start != int64(7*len(catchupRow)) || !next.More {
				t.Fatal(raw)
			}
		})
	}
}

func TestTailMaxBatchesFlags(t *testing.T) {
	args := []string{"tail", "--source", "outcomes", "--service", "orders-api", "--file", "../../examples/outcomes/orders.jsonl",
		"--checkpoint", filepath.Join(t.TempDir(), "cursor")}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, flags := range [][]string{{"--max-batches", "1"}, {"--every", "5s", "--max-batches", "0"}, {"--every", "5s", "--max-batches", "9"}} {
		if err := Run(ctx, append(args, flags...), io.Discard); err == nil || !strings.Contains(err.Error(), "max-batches") {
			t.Fatal(flags, err)
		}
	}
}

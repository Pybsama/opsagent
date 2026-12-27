//go:build opsagent_soak

package main

import (
	"encoding/json"
	"os"
	"runtime"
	"runtime/metrics"
	"strconv"
	"time"
)

// The soak build writes only to an explicitly inherited descriptor. The
// goroutine count includes this one sampler, including the first observation.
func init() {
	value := os.Getenv("OPSAGENT_SOAK_FD")
	if value == "" {
		return
	}
	fd, err := strconv.ParseUint(value, 10, 31)
	if err != nil || fd < 3 {
		soakFailure()
	}
	out := os.NewFile(uintptr(fd), "soak-metrics")
	if out == nil {
		soakFailure()
	}
	ready := make(chan struct{})
	go func() {
		start := time.Now()
		encoder := json.NewEncoder(out)
		samples := []metrics.Sample{
			{Name: "/memory/classes/heap/objects:bytes"},
			{Name: "/gc/cycles/total:gc-cycles"},
		}
		emit := func() {
			metrics.Read(samples)
			err := encoder.Encode(struct {
				ElapsedMS  int64  `json:"elapsed_ms"`
				Goroutines int    `json:"goroutines"`
				HeapBytes  uint64 `json:"heap_bytes"`
				GCCycles   uint64 `json:"gc_cycles"`
			}{
				ElapsedMS:  time.Since(start).Milliseconds(),
				Goroutines: runtime.NumGoroutine(),
				HeapBytes:  samples[0].Value.Uint64(),
				GCCycles:   samples[1].Value.Uint64(),
			})
			if err != nil {
				soakFailure()
			}
		}
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		emit()
		close(ready)
		for range ticker.C {
			emit()
		}
	}()
	<-ready
}

func soakFailure() {
	_, _ = os.Stderr.WriteString("OpsAgent soak metrics output failed\n")
	os.Exit(1)
}

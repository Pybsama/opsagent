package outcomes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"
)

// CRIWindow keeps exact minute histograms for one stream and filter. The zero
// value is ready for use. Keep the filter and window width fixed across calls
// and persist this state with the corresponding read position. Neither raw
// lines nor individual request timestamps are retained. Use one writer.
type CRIWindow struct {
	minutes map[int64]*criMinute // UTC minute start in Unix seconds
}

// Limits include the open minute. A bin is a distinct (minute, duration_ms)
// pair. Bound the serialized size and keep 100*Matched safe on 32-bit systems.
const (
	maxWindowRequests = 20_000_000
	maxWindowBins     = 1 << 18
	maxWindowBytes    = 8 << 20
)

var errCRIWindow = errors.New("outcomes: invalid or oversized CRI window")

type criMinute struct {
	Success, Failure, Cancelled, Unknown int
	Errors5xx, HTTP200Failures, Stderr   int
	MS                                   map[int32]int
	Others                               int `json:"others,omitempty"`
}

func (m *criMinute) count() int {
	return m.Success + m.Failure + m.Cancelled + m.Unknown
}

func (m *criMinute) merge(old *criMinute) {
	m.Success += old.Success
	m.Failure += old.Failure
	m.Cancelled += old.Cancelled
	m.Unknown += old.Unknown
	m.Errors5xx += old.Errors5xx
	m.HTTP200Failures += old.HTTP200Failures
	m.Stderr += old.Stderr
	for ms, n := range old.MS {
		m.MS[ms] += n
	}
}

func windowBounds(end time.Time, width time.Duration) bool {
	return end.Equal(end.Truncate(time.Minute)) && width >= time.Minute && width <= 24*time.Hour &&
		width%time.Minute == 0 && validWindow(end.Add(-width), end)
}

// Add validates a complete batch with Batch=true and zero End and Duration.
// The UTC window is [end-width,end), aligned to whole minutes. Late records
// in the window count, older ones expire even on empty polls. The open minute
// is saved until it closes. Later matches fail the batch. On error the
// window is unchanged. Limits: 20 million matches and 262144 bins in memory.
func (w *CRIWindow) Add(ctx context.Context, input io.Reader, opts CRIOptions, end time.Time, width time.Duration) error {
	end = end.UTC()
	if !opts.Batch || !windowBounds(end, width) {
		return errCRIWindow
	}
	if err := opts.Validate(); err != nil {
		return err
	}
	start, future := end.Add(-width), end.Add(time.Minute)
	next := make(map[int64]*criMinute)
	bucket := func(at time.Time) *criMinute {
		k := at.Truncate(time.Minute).Unix()
		m := next[k]
		if m == nil {
			m = &criMinute{MS: make(map[int32]int)}
			next[k] = m
		}
		return m
	}
	parse := func(line []byte) (record, bool, error) {
		r, match, err := opts.parseCRI(line)
		// Plain text and unrelated mixed messages have no request status.
		if err != nil || r.status == 0 || r.at.Before(start) {
			return record{}, false, err
		}
		if !match {
			if r.at.Before(future) {
				bucket(r.at).Others++
			}
			return record{}, false, nil
		}
		if !r.at.Before(future) {
			return record{}, false, errors.New("CRI event beyond current minute")
		}
		return r, true, nil
	}
	_, err := opts.Options.read(ctx, input, true, parse, func(r record) {
		m := bucket(r.at)
		m.MS[r.ms]++
		if r.stderr {
			m.Stderr++
		}
		if r.status >= 500 {
			m.Errors5xx++
		}
		switch r.outcome {
		case "success":
			m.Success++
		case "failure":
			m.Failure++
			if r.status == 200 {
				m.HTTP200Failures++
			}
		case "cancelled":
			m.Cancelled++
		default:
			m.Unknown++
		}
	})
	if err != nil {
		return err
	}
	// Merge into the new buckets only. Published buckets stay immutable if a
	// later validation or the caller's checkpoint transaction fails.
	for k, old := range w.minutes {
		if k < start.Unix() {
			continue
		}
		if k >= future.Unix() {
			if old.count() == 0 {
				continue // Ignore clock skew on unrelated requests.
			}
			return errCRIWindow
		}
		if m := next[k]; m != nil {
			m.merge(old)
			m.Others = min(maxWindowRequests, m.Others+old.Others)
		} else {
			next[k] = old
		}
	}
	total, bins := 0, 0
	for _, m := range next {
		total += m.count()
		bins += len(m.MS)
		if total > maxWindowRequests || bins > maxWindowBins {
			return errCRIWindow
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.minutes = next
	return nil
}

// OtherRequests returns the number of validated requests for other methods
// or routes in [end-1m, end). The end must be minute-aligned. This separate
// traffic indicator saturates at 20 million per minute. Earlier checkpoints
// have no such evidence and return zero until new observations arrive.
func (w *CRIWindow) OtherRequests(end time.Time) int {
	if windowBounds(end.UTC(), time.Minute) {
		if m := w.minutes[end.Add(-time.Minute).Unix()]; m != nil {
			return m.Others
		}
	}
	return 0
}

// Summary queries a retained interval without changing the window. Lines counts
// matching requests only. Empty windows return zero counts and no failure rate.
// Slow counts durations >= thresholdMS. A nonpositive threshold disables it.
func (w *CRIWindow) Summary(end time.Time, width time.Duration, thresholdMS int) (result CRIResult, slow int) {
	end = end.UTC()
	if !windowBounds(end, width) {
		return result, 0
	}
	result.Start, result.End = end.Add(-width), end
	acc := criMinute{MS: make(map[int32]int)}
	for k, m := range w.minutes {
		if k >= result.Start.Unix() && k < end.Unix() {
			acc.merge(m)
		}
	}
	n := acc.count()
	result.Lines, result.Matched = n, n
	result.Stderr, result.Stdout = acc.Stderr, n-acc.Stderr
	result.Success, result.Failure = acc.Success, acc.Failure
	result.Cancelled, result.Unknown = acc.Cancelled, acc.Unknown
	result.Errors5xx, result.HTTP200Failures = acc.Errors5xx, acc.HTTP200Failures
	result.Decidable = acc.Success + acc.Failure
	if result.Decidable > 0 {
		rate := float64(result.Failure) / float64(result.Decidable)
		result.FailureRate = &rate
	}
	values := make([]int32, 0, len(acc.MS))
	for ms, count := range acc.MS {
		values = append(values, ms)
		if thresholdMS > 0 && int(ms) >= thresholdMS {
			slow += count
		}
	}
	slices.Sort(values)
	rank := func(p int) int {
		left := (p*n + 99) / 100
		for _, ms := range values {
			left -= acc.MS[ms]
			if left <= 0 {
				return int(ms)
			}
		}
		return 0
	}
	result.P50MS, result.P95MS, result.P99MS = rank(50), rank(95), rank(99)
	return result, slow
}

// MarshalJSON encodes the opaque aggregate state for local checkpoints.
func (w CRIWindow) MarshalJSON() ([]byte, error) {
	if w.minutes == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(w.minutes)
}

// UnmarshalJSON admits only the bounded, canonical state emitted by MarshalJSON.
func (w *CRIWindow) UnmarshalJSON(data []byte) error {
	var next map[int64]*criMinute
	if len(data) > maxWindowBytes || json.Unmarshal(data, &next) != nil || next == nil || len(next) > 1441 {
		return errCRIWindow
	}
	const earliest, latest int64 = -62135596800, 253402300740 // first and last UTC minutes of years 1–9999
	first, last := latest, earliest
	total, bins := 0, 0
	for k, m := range next {
		if m == nil || k%60 != 0 || k < earliest || k > latest {
			return errCRIWindow
		}
		first, last = min(first, k), max(last, k)
		for _, v := range []int{m.Success, m.Failure, m.Cancelled, m.Unknown, m.Stderr, m.Errors5xx, m.HTTP200Failures, m.Others} {
			if v < 0 || v > maxWindowRequests {
				return errCRIWindow
			}
		}
		n := m.count()
		total += n
		bins += len(m.MS)
		if m.MS == nil || (n == 0 && m.Others == 0) || total > maxWindowRequests || bins > maxWindowBins || last-first > 86400 ||
			m.Stderr > n || m.HTTP200Failures > m.Failure || m.Errors5xx+m.HTTP200Failures > n {
			return errCRIWindow
		}
		for ms, count := range m.MS {
			if ms < 0 || ms > 86400000 || count <= 0 || count > n {
				return errCRIWindow
			}
			n -= count
		}
		if n != 0 {
			return errCRIWindow
		}
	}
	// Reject duplicate keys, aliases and extra fields without echoing inputs.
	var compact bytes.Buffer
	canonical, err := json.Marshal(next)
	if err != nil || json.Compact(&compact, data) != nil || !bytes.Equal(canonical, compact.Bytes()) {
		return errCRIWindow
	}
	w.minutes = next
	return nil
}

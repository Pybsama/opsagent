package outcomes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sky-bai/opsagent/pkg/applog"
)

// CRIOptions selects complete CRI records. Nonempty Route and Method filters
// compare exact template and method strings, before applying the time window.
// With zero End, the latest matching timestamp determines the window.
// Batch instead counts every matching record and requires zero End and Duration.
type CRIOptions struct {
	Options
	Route, Method string
	Batch         bool

	// RequestMessage opts into mixed application logs. Match the top-level
	// message, an exact Method and a literal Route against method and path.
	// duration is in milliseconds. Business outcomes are always unknown.
	RequestMessage string

	// LatencyThresholdMS counts matching requests at or above this duration.
	// Zero disables the summary.
	LatencyThresholdMS int
}

// CRILatencyLimit measures a threshold against the same population as P95.
// Rate is AtOrAbove divided by the number of matching requests.
type CRILatencyLimit struct {
	ThresholdMS int     `json:"threshold_ms"`
	AtOrAbove   int     `json:"at_or_above"`
	Rate        float64 `json:"rate"`
}

// CRIResult reports stream counts and nearest-rank latencies for Matched
// records. Lines = Filtered + Outside + Matched. Batch timestamps follow
// ReadBatch, or are zero along with the percentiles if nothing matched.
type CRIResult struct {
	Result
	Filtered     int              `json:"filtered"`
	Stdout       int              `json:"stdout"`
	Stderr       int              `json:"stderr"`
	P50MS        int              `json:"p50_ms"`
	P95MS        int              `json:"p95_ms"`
	P99MS        int              `json:"p99_ms"`
	LatencyLimit *CRILatencyLimit `json:"latency_limit,omitempty"`
}

var (
	requestName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	methodName  = regexp.MustCompile(`^[A-Z]+(-[A-Z]+)*$`)
	routePart   = regexp.MustCompile(`^([A-Za-z0-9_.~-]+|:[A-Za-z_][A-Za-z0-9_]*)$`)
)

// Accept /, literals and named parameters such as /orders/:id. No URL
// decoding or path normalization is performed before comparison.
func validRoute(route string) bool {
	if !strings.HasPrefix(route, "/") || len(route) >= applog.MaxLineBytes {
		return false
	}
	for rest := route[1:]; rest != ""; {
		var part string
		part, rest, _ = strings.Cut(rest, "/")
		if part == "." || part == ".." || !routePart.MatchString(part) {
			return false
		}
	}
	return true
}

// Validate checks the service, mapping, filters and window without reading input.
func (opts CRIOptions) Validate() error {
	if err := opts.Options.validate(opts.Batch); err != nil {
		return err
	}
	return opts.validateFilters()
}

func (opts CRIOptions) validateFilters() error {
	if opts.LatencyThresholdMS < 0 {
		return errors.New("outcomes: negative CRI latency threshold")
	}
	if opts.RequestMessage != "" && (!requestName.MatchString(opts.RequestMessage) ||
		opts.Method == "" || opts.Route == "" || strings.Contains(opts.Route, ":") || opts.Mapping != nil) {
		return errors.New("outcomes: CRI request mode requires a message identifier, method, literal path and no outcome mapping")
	}
	if opts.Method != "" && (len(opts.Method) >= applog.MaxLineBytes || !methodName.MatchString(opts.Method)) {
		return errors.New("outcomes: invalid CRI method filter")
	}
	if opts.Route != "" && !validRoute(opts.Route) {
		return errors.New("outcomes: invalid CRI route template filter")
	}
	return nil
}

// ReadCRI reads an RFC3339Nano timestamp, stdout or stderr, F and one JSON
// object separated by spaces per line. The outer timestamp is authoritative.
// Each object needs service, status, uppercase method, route template and
// integer duration_ms (0..86400000). Business results follow Read.
// With RequestMessage, complete text lines and unrelated JSON objects are
// filtered. The outer timestamp and framing are still checked on every line.
// All selected message objects are validated before method or path filtering.
// Limits are 8 MiB per input and under 16 KiB per line. Any error returns
// a zero result. Cancellation is checked between records and after sorting.
func ReadCRI(ctx context.Context, r io.Reader, opts CRIOptions) (CRIResult, error) {
	if err := ctx.Err(); err != nil {
		return CRIResult{}, err
	}
	if err := opts.validateFilters(); err != nil {
		return CRIResult{}, err
	}

	var result CRIResult
	var durations []int32
	base, err := opts.Options.read(ctx, r, opts.Batch, opts.parseCRI, func(rec record) {
		if rec.stderr {
			result.Stderr++
		} else {
			result.Stdout++
		}
		durations = append(durations, rec.ms)
	})
	if err != nil {
		return CRIResult{}, err
	}
	result.Result = base
	result.Filtered = base.Lines - base.Outside - base.Matched
	if n := len(durations); n > 0 {
		slices.Sort(durations)
		// One-based rank ceil(p*n/100). The export limit bounds p*n.
		nearestRank := func(p int) int { return int(durations[(p*n+99)/100-1]) }
		result.P50MS = nearestRank(50)
		result.P95MS = nearestRank(95)
		result.P99MS = nearestRank(99)
		if limit := opts.LatencyThresholdMS; limit > 0 {
			first := sort.Search(n, func(i int) bool { return int(durations[i]) >= limit })
			result.LatencyLimit = &CRILatencyLimit{
				ThresholdMS: limit, AtOrAbove: n - first, Rate: float64(n-first) / float64(n),
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return CRIResult{}, err
	}
	return result, nil
}

type criRoute struct{ method, route string }

func (r criRoute) matches(opts CRIOptions) bool {
	return (opts.Method == "" || opts.Method == r.method) && (opts.Route == "" || opts.Route == r.route)
}

func (opts CRIOptions) parseCRI(line []byte) (record, bool, error) {
	r, route, err := opts.decodeCRI(line)
	return r, r.status != 0 && route.matches(opts), err
}

// Return the validated method and route separately so an automatic window
// can retain compact records without retaining paths.
func (opts CRIOptions) decodeCRI(line []byte) (record, criRoute, error) {
	parts := bytes.SplitN(line, []byte(" "), 4)
	if len(parts) != 4 || (string(parts[1]) != "stdout" && string(parts[1]) != "stderr") {
		return record{}, criRoute{}, errors.New("invalid CRI header or stream")
	}
	switch string(parts[2]) {
	case "F":
	case "P":
		return record{}, criRoute{}, errors.New("unsupported partial CRI record (P), expected complete F record")
	default:
		return record{}, criRoute{}, errors.New("unknown CRI tag, expected F")
	}

	if opts.RequestMessage != "" {
		return opts.parseRequest(string(parts[0]), string(parts[1]) == "stderr", parts[3])
	}
	obj := object(parts[3])
	rec, ok := opts.classify(string(parts[0]), obj)
	if !ok {
		return record{}, criRoute{}, errors.New("invalid CRI JSON, time, service, status or business result")
	}
	method, _ := obj["method"].(string)
	route, _ := obj["route"].(string)
	duration, _ := obj["duration_ms"].(json.Number)
	ms, err := duration.Int64()
	if !methodName.MatchString(method) || !validRoute(route) || err != nil || ms < 0 || ms > (24*time.Hour).Milliseconds() {
		return record{}, criRoute{}, errors.New("invalid CRI method, route template or duration_ms")
	}
	rec.ms = int32(ms)
	rec.stderr = string(parts[1]) == "stderr"
	return rec, criRoute{method, route}, nil
}

// Mixed logs may include plain startup output. Never search it or nested
// values for a marker. An object-shaped line must decode without ambiguity.
func (opts CRIOptions) parseRequest(ts string, stderr bool, payload []byte) (record, criRoute, error) {
	at, ok := recordTime(ts)
	if !ok || !utf8.Valid(payload) {
		return record{}, criRoute{}, errors.New("invalid CRI time or encoding")
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || payload[0] != '{' {
		return record{}, criRoute{}, nil
	}
	obj := object(payload)
	if obj == nil {
		return record{}, criRoute{}, errors.New("invalid CRI application object")
	}
	if service, present := obj["service"]; present && service != opts.Service {
		return record{}, criRoute{}, errors.New("CRI service mismatch")
	}
	if obj["message"] != opts.RequestMessage {
		return record{}, criRoute{}, nil
	}

	method, _ := obj["method"].(string)
	path, _ := obj["path"].(string)
	status, _ := obj["status"].(json.Number)
	duration, _ := obj["duration"].(json.Number)
	code, codeErr := status.Int64()
	ms, msErr := duration.Int64()
	if !methodName.MatchString(method) || !strings.HasPrefix(path, "/") ||
		codeErr != nil || code < 100 || code > 599 || msErr != nil || ms < 0 || ms > (24*time.Hour).Milliseconds() {
		return record{}, criRoute{}, errors.New("invalid CRI request method, path, status or duration")
	}
	rec := record{at: at, status: int16(code), ms: int32(ms), stderr: stderr, outcome: "unknown"}
	return rec, criRoute{method, path}, nil
}

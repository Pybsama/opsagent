// Package victorialogs reads bounded request samples from VictoriaLogs.
package victorialogs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sky-bai/opsagent/pkg/applog"
	"github.com/sky-bai/opsagent/pkg/outcomes"
)

// Config selects one service. Endpoint is a base URL with an optional path
// prefix. Token is an optional bearer token. Field defaults to service.
// Message selects application logs by the exact value of the message field.
type Config struct {
	Endpoint                  string
	Token                     string `json:"-" yaml:"-"`
	Field, Service, Message   string
	MessageField              string // "message" (default) or "_msg"
	Namespace, NamespaceField string // optional second exact filter, configured as a pair
	UnpackJSON                bool   // read request fields from JSON in _msg after filtering
	Business                  *outcomes.BusinessRule
}

// Stats measures the response body read by this client, including work done
// before an error. It does not measure storage scanned by VictoriaLogs.
type Stats struct {
	Bytes int64
	Rows  int
}

const (
	maxRows = 50_000
	timeout = 10 * time.Second
)

var (
	// ErrLimit means a row count, line or byte limit was exceeded.
	ErrLimit      = errors.New("victorialogs: result exceeds limit, shorten the window")
	errWindow     = errors.New("victorialogs: need a visitor and aligned 1-60 minute window")
	errConfig     = errors.New("victorialogs: invalid base URL, bearer token or field")
	errRead       = errors.New("victorialogs: query failed or incomplete")
	errData       = errors.New("victorialogs: invalid request row or time outside window")
	fieldName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
	namespaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	basePath      = regexp.MustCompile(`^(/[A-Za-z0-9_.~-]+)*/?$`)
)

// Validate checks the base URL and identifiers without making a request.
// Only literal loopback IP addresses may use plain HTTP.
func (c Config) Validate() error {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(c.Endpoint, "?#%") ||
		strings.HasSuffix(u.Host, ":") || !basePath.MatchString(u.Path) {
		return errConfig
	}
	if u.Scheme != "https" {
		ip, err := netip.ParseAddr(u.Hostname())
		if u.Scheme != "http" || err != nil || !ip.IsLoopback() {
			return errConfig
		}
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return errConfig
		}
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return errConfig
		}
	}
	for _, b := range c.Token {
		if b < '!' || b > '~' {
			return errConfig
		}
	}
	if c.MessageField != "" && (c.Message == "" || c.MessageField != "message" && c.MessageField != "_msg") ||
		c.UnpackJSON && (c.MessageField == "_msg" || c.Field == "_msg" || c.NamespaceField == "_msg") ||
		(c.Namespace != "" || c.NamespaceField != "") && (!fieldName.MatchString(c.NamespaceField) || !namespaceName.MatchString(c.Namespace)) ||
		c.Field != "" && !fieldName.MatchString(c.Field) {
		return errConfig
	}
	if c.Business != nil {
		if c.Business.Validate() != nil || strings.EqualFold(c.Business.Field, c.Field) ||
			strings.EqualFold(c.Business.Field, c.NamespaceField) {
			return errConfig
		}
		root, leaf := c.businessFields()
		if strings.EqualFold(root, leaf) || c.reservedField(leaf) || root != "" && c.reservedField(root) {
			return errConfig
		}
		// A container may be unpacked on the server, never returned as a code.
		switch strings.ToLower(leaf) {
		case "request", "response", "body", "headers":
			return errConfig
		}
	}
	// Keep the service and message grammar identical to the scanner's.
	return outcomes.ScanCRIRequests(context.Background(), strings.NewReader(""), c.Service, c.Message,
		func(outcomes.CRIRequestSample) error { return nil })
}

// ValidateTracking checks a request configuration and its top-level join key.
// Restrict the key to application logs and keep it out of all unpack targets.
func (c Config) ValidateTracking(field string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	switch field {
	case "traceid", "trace_id", "request_id":
	default:
		return errConfig
	}
	root, leaf := c.businessFields()
	if c.Message == "" || c.MessageField == "_msg" || c.reservedField(field) ||
		strings.EqualFold(field, root) || strings.EqualFold(field, leaf) {
		return errConfig
	}
	// The event query also projects its scope and level. Require distinct
	// names even when using the implicit service field.
	service := c.Field
	if service == "" {
		service = "service"
	}
	if strings.EqualFold(service, c.NamespaceField) {
		return errConfig
	}
	for _, name := range []string{service, c.NamespaceField} {
		switch strings.ToLower(name) {
		case "", "service":
			continue
		case "level", "traceid", "trace_id", "request_id", "request", "response", "body", "headers":
			return errConfig
		}
		if (Config{}).reservedField(name) {
			return errConfig
		}
	}
	return nil
}

// Reject common sentinels so unrelated rows cannot join on a missing ID.
func validTrace(value string) bool {
	if !namespaceName.MatchString(value) || strings.Trim(value, "0-_.") == "" {
		return false
	}
	switch strings.ToLower(value) {
	case "unknown", "none", "null", "nil", "undefined", "na", "n.a.", "missing", "unset", "false", "true":
		return false
	}
	return true
}

func (c Config) reservedField(name string) bool {
	switch strings.ToLower(name) {
	case "method", "path", "route", "status", "duration", "duration_ms", "message", "service":
		return true
	}
	return strings.HasPrefix(name, "_") || strings.EqualFold(name, c.Field) || strings.EqualFold(name, c.NamespaceField)
}

// A direct field has no root. Only the leaf may be returned by the query.
func (c Config) businessFields() (root, leaf string) {
	if c.Business == nil {
		return "", ""
	}
	if root, leaf, nested := strings.Cut(c.Business.Field, "."); nested {
		return root, leaf
	}
	return "", c.Business.Field
}

func (c Config) requestFields() (path, duration string) {
	if c.Message != "" {
		return "path", "duration"
	}
	return "route", "duration_ms"
}

func (c Config) query(start, end time.Time, traceField string) string {
	trace := ""
	if traceField != "" {
		trace = "," + traceField
	}
	field := c.Field
	if field == "" {
		field = "service"
	}
	q := strconv.Quote(field) + ":=" + strconv.Quote(c.Service)
	if c.Namespace != "" {
		q += " AND " + strconv.Quote(c.NamespaceField) + ":=" + strconv.Quote(c.Namespace)
	}
	if c.Message != "" {
		key := c.MessageField
		if key == "" {
			key = "message"
		}
		q += " AND " + key + ":=" + strconv.Quote(c.Message)
	}
	path, duration := c.requestFields()
	request := "method," + path + ",status," + duration
	root, leaf := c.businessFields()
	if c.UnpackJSON {
		unpack := request
		if root != "" {
			unpack += "," + root
		} else if leaf != "" {
			unpack += "," + leaf
		}
		// Remove unrelated top-level fields first so a missing JSON key
		// cannot inherit an unrelated value with the same name.
		q += " | fields _time,_msg" + trace + " | unpack_json from _msg fields (" + unpack + ")"
	} else if root != "" {
		q += " | delete " + leaf
	}
	if root != "" {
		q += " | unpack_json from " + root + " fields (" + leaf + ")"
	}
	q += " | fields _time," + request
	if leaf != "" {
		q += "," + leaf
	}
	q += trace
	// The HTTP API's end is exclusive. Request one extra row so a capped
	// response can't be mistaken for a complete window.
	args := url.Values{
		"query": {q}, "start": {start.Format(time.RFC3339)}, "end": {end.Format(time.RFC3339)},
		"limit": {strconv.Itoa(maxRows + 1)}, "timeout": {timeout.String()}, "allow_partial_response": {"0"},
	}
	return strings.TrimSuffix(c.Endpoint, "/") + "/select/logsql/query?" + args.Encode()
}

// Read visits requests in response order over [start,end), aligned to whole
// minutes (1 to 60). The query has a 10s deadline and a 50,000 row limit.
// Both the response and converted CRI batch are limited to 8 MiB and lines
// shorter than 16 KiB. Discard all callback results on any error.
func (c Config) Read(ctx context.Context, start, end time.Time, visit func(outcomes.CRIRequestSample) error) error {
	_, err := c.ReadMeasured(ctx, start, end, visit)
	return err
}

// ReadMeasured is Read with response accounting. Bytes includes read-ahead
// and Rows counts lines consumed, including an invalid or excess row.
func (c Config) ReadMeasured(ctx context.Context, start, end time.Time, visit func(outcomes.CRIRequestSample) error) (Stats, error) {
	var stats Stats
	if visit == nil {
		return stats, errWindow
	}
	err := c.read(ctx, start, end, "", func(ctx context.Context, body io.Reader) error {
		return c.scan(ctx, body, start, end, visit, &stats)
	})
	return stats, err
}

// ReadTracked is ReadMeasured with an ephemeral top-level identifier. Missing
// or invalid identifiers arrive as "". Never persist or log the second argument.
// As with ReadMeasured, discard all callback results on any error.
func (c Config) ReadTracked(ctx context.Context, start, end time.Time, field string, visit func(outcomes.CRIRequestSample, string) error) (Stats, error) {
	var stats Stats
	if field == "" {
		return stats, errConfig
	}
	if visit == nil {
		return stats, errWindow
	}
	err := c.read(ctx, start, end, field, func(ctx context.Context, body io.Reader) error {
		return c.scanTracked(ctx, body, start, end, field, visit, &stats)
	})
	return stats, err
}

func (c Config) read(ctx context.Context, start, end time.Time, field string, consume func(context.Context, io.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if field != "" {
		if err := c.ValidateTracking(field); err != nil {
			return err
		}
	} else if err := c.Validate(); err != nil {
		return err
	}
	start, end = start.UTC(), end.UTC()
	if start.IsZero() || start.Year() < 1 || end.Year() > 9999 ||
		start != start.Truncate(time.Minute) || end != end.Truncate(time.Minute) ||
		end.Sub(start) < time.Minute || end.Sub(start) > time.Hour {
		return errWindow
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.fetch(ctx, c.query(start, end, field), func(body io.Reader) error {
		return consume(ctx, body)
	})
}

// fetch sends a query built from a validated config. The caller bounds the
// entire operation with ctx and consumes the response before fetch returns.
func (c Config) fetch(ctx context.Context, endpoint string, consume func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errConfig
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Cache-Control", "no-store")
	client := &http.Client{
		Transport: &http.Transport{
			DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errRead
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errRead
	}
	for _, partial := range resp.Header.Values("VL-Partial-Response") {
		if partial != "false" {
			return errRead
		}
	}
	if resp.ContentLength > applog.MaxBytes {
		return ErrLimit
	}
	limited := &io.LimitedReader{R: resp.Body, N: applog.MaxBytes + 1}
	err = consume(limited)
	if limited.N == 0 {
		return ErrLimit
	}
	return err
}

func (c Config) scan(ctx context.Context, body io.Reader, start, end time.Time, visit func(outcomes.CRIRequestSample) error, stats *Stats) error {
	return c.scanTracked(ctx, body, start, end, "", func(s outcomes.CRIRequestSample, _ string) error {
		return visit(s)
	}, stats)
}

func (c Config) scanTracked(ctx context.Context, body io.Reader, start, end time.Time, traceField string, visit func(outcomes.CRIRequestSample, string) error, stats *Stats) error {
	path, duration := c.requestFields()
	_, leaf := c.businessFields()
	type decision struct {
		known, failed bool
		trace         string
	}
	var decisions []decision
	limited := &io.LimitedReader{R: body, N: applog.MaxBytes + 1}
	defer func() { stats.Bytes = applog.MaxBytes + 1 - limited.N }()
	r := bufio.NewReaderSize(limited, applog.MaxLineBytes)
	var batch bytes.Buffer
	for {
		line, err := r.ReadSlice('\n')
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if limited.N == 0 || err == bufio.ErrBufferFull {
			return ErrLimit
		}
		if err != nil && err != io.EOF {
			return errRead
		}
		if len(line) == 0 {
			break
		}
		stats.Rows++
		if stats.Rows > maxRows {
			return ErrLimit
		}
		fields := decodeRow(line, path, duration, leaf, traceField)
		at, err := time.Parse(time.RFC3339Nano, fields["_time"])
		if err != nil || at.Before(start) || !at.Before(end) || fields["method"] == "" ||
			fields[path] == "" || fields["status"] == "" || fields[duration] == "" {
			return errData
		}
		if c.Business != nil || traceField != "" {
			d := decision{trace: fields[traceField]}
			if c.Business != nil {
				d.known, d.failed = c.Business.Classify(fields[leaf])
			}
			decisions = append(decisions, d)
		}
		route, _, _ := strings.Cut(fields[path], "?")
		payload := map[string]any{
			"service": c.Service, "method": fields["method"], path: route,
			"status": json.Number(fields["status"]), duration: json.Number(fields[duration]),
		}
		if c.Message != "" {
			payload["message"] = c.Message
		}
		prev := batch.Len()
		batch.WriteString(fields["_time"])
		batch.WriteString(" stdout F ")
		if json.NewEncoder(&batch).Encode(payload) != nil {
			return errData
		}
		if batch.Len()-prev > applog.MaxLineBytes || batch.Len() > applog.MaxBytes {
			return ErrLimit
		}
	}
	// Keep join keys and classification flags in row order, outside the
	// generated CRI payload and the sample. Never carry raw business codes.
	apply := func(s outcomes.CRIRequestSample) error {
		if c.Business == nil && traceField == "" {
			return visit(s, "")
		}
		if len(decisions) == 0 {
			return errData
		}
		d := decisions[0]
		decisions = decisions[1:]
		s.BusinessKnown, s.BusinessFailed = d.known, d.failed
		return visit(s, d.trace)
	}
	if err := outcomes.ScanCRIRequests(ctx, &batch, c.Service, c.Message, apply); err != nil {
		return err
	}
	if len(decisions) != 0 {
		return errData
	}
	return nil
}

// VictoriaLogs encodes field values as strings. Also accept JSON numbers for
// numeric fields without rounding or changing their original spelling.
// Reject duplicate fields and anything outside the requested projection.
func decodeRow(line []byte, path, duration, leaf, traceField string) map[string]string {
	if !utf8.Valid(line) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	fields := make(map[string]string, 5)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if _, seen := fields[name]; err != nil || !ok || seen || name == "" {
			return nil
		}
		if name == traceField {
			// A non-string ID is unusable. Consume the entire JSON value so
			// nested keys never become top-level request or tracking fields.
			var value any
			if d.Decode(&value) != nil {
				return nil
			}
			trace, _ := value.(string)
			if !validTrace(trace) {
				trace = ""
			}
			fields[name] = trace
			continue
		}
		switch name {
		case "_time", "method", path, "status", duration, leaf:
		default:
			return nil
		}
		value, err := d.Token()
		if err != nil {
			return nil
		}
		switch v := value.(type) {
		case string:
			fields[name] = v
		case json.Number:
			if name != "status" && name != duration && name != leaf {
				return nil
			}
			fields[name] = v.String()
		default:
			return nil
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil
	}
	if _, err := d.Token(); err != io.EOF {
		return nil
	}
	return fields
}

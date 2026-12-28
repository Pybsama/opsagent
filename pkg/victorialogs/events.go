package victorialogs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sky-bai/opsagent/pkg/applog"
)

const (
	maxEventBytes = 2 << 20
	maxEventRows  = 10_000
	eventTimeout  = 5 * time.Second
)

// ErrScope indicates an event whose timestamp, service or namespace did not
// match the requested scope or could not be verified.
var ErrScope = errors.New("victorialogs: event outside requested scope")

type event struct {
	at         time.Time
	key, level string
}

// ReadEvents visits non-request events in response order for one aligned
// 1–60 minute window [start,end). Keys are transient and empty when unusable.
// Only visit events after validating the full response. Discard results on
// any error, including cancellation or a visitor failure.
func (c Config) ReadEvents(ctx context.Context, start, end time.Time, field string, visit func(time.Time, string, string) error) (Stats, error) {
	var stats Stats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if err := c.ValidateTracking(field); err != nil {
		return stats, err
	}
	start, end = start.UTC(), end.UTC()
	if visit == nil || start.IsZero() || start.Year() < 1 || end.Year() > 9999 ||
		start != start.Truncate(time.Minute) || end != end.Truncate(time.Minute) ||
		end.Sub(start) < time.Minute || end.Sub(start) > time.Hour {
		return stats, errWindow
	}
	if c.Field == "" {
		c.Field = "service"
	}
	ctx, cancel := context.WithTimeout(ctx, eventTimeout)
	defer cancel()
	var events []event
	err := c.fetch(ctx, c.eventQuery(start, end, field), func(body io.Reader) error {
		limited := &io.LimitedReader{R: body, N: maxEventBytes + 1}
		defer func() { stats.Bytes = maxEventBytes + 1 - limited.N }()
		r := bufio.NewReaderSize(limited, applog.MaxLineBytes)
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
				return nil
			}
			stats.Rows++
			if stats.Rows > maxEventRows {
				return ErrLimit
			}
			e, err := c.decodeEvent(line, field, start, end)
			if err != nil {
				return err
			}
			events = append(events, e)
		}
	})
	if err != nil {
		return stats, err
	}
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := visit(e.at, e.key, e.level); err != nil {
			return stats, eventVisitError{err}
		}
	}
	return stats, ctx.Err()
}

type eventVisitError struct{ cause error }

func (eventVisitError) Error() string   { return "victorialogs: event visitor failed" }
func (e eventVisitError) Unwrap() error { return e.cause }

func (c Config) eventQuery(start, end time.Time, field string) string {
	q := strconv.Quote(c.Field) + ":=" + strconv.Quote(c.Service)
	projection := "_time," + field + ",level," + c.Field
	if c.Namespace != "" {
		q += " AND " + strconv.Quote(c.NamespaceField) + ":=" + strconv.Quote(c.Namespace)
		projection += "," + c.NamespaceField
	}
	q += " AND NOT message:=" + strconv.Quote(c.Message) + " | fields " + projection
	// Probe one extra row so a capped response cannot look complete.
	args := url.Values{
		"query": {q}, "start": {start.Format(time.RFC3339)}, "end": {end.Format(time.RFC3339)},
		"limit": {strconv.Itoa(maxEventRows + 1)}, "timeout": {eventTimeout.String()}, "allow_partial_response": {"0"},
	}
	return strings.TrimSuffix(c.Endpoint, "/") + "/select/logsql/query?" + args.Encode()
}

func (c Config) decodeEvent(line []byte, field string, start, end time.Time) (event, error) {
	if !utf8.Valid(line) {
		return event{}, errData
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return event{}, errData
	}
	fields := make(map[string]string, 5)
	for d.More() {
		tok, err := d.Token()
		name, ok := tok.(string)
		if _, seen := fields[name]; err != nil || !ok || seen || name == "" {
			return event{}, errData
		}
		switch name {
		case "_time", field, "level", c.Field, c.NamespaceField:
		default:
			return event{}, errData
		}
		// Consume the whole value. Nested keys cannot supply top-level fields,
		// and non-string values cannot masquerade as correlation keys.
		var value any
		if d.Decode(&value) != nil {
			return event{}, errData
		}
		fields[name], _ = value.(string)
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return event{}, errData
	}
	if _, err := d.Token(); err != io.EOF {
		return event{}, errData
	}
	at, err := time.Parse(time.RFC3339Nano, fields["_time"])
	if err != nil || at.Before(start) || !at.Before(end) ||
		fields[c.Field] != c.Service || fields[c.NamespaceField] != c.Namespace {
		return event{}, ErrScope
	}
	key := fields[field]
	if !validTrace(key) {
		key = ""
	}
	level := strings.ToLower(fields["level"])
	switch level {
	case "error", "warn", "info":
	default:
		level = "other"
	}
	return event{at.UTC(), key, level}, nil
}

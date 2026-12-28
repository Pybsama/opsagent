package outcomes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
)

// CRIRequestSample is transient. Use ID for grouping and persistence. Method
// and Template are for explicitly trusted displays only: short literal path
// segments can still carry private information. IDs are deterministic, not
// secret, and can be guessed from known routes.
type CRIRequestSample struct {
	At             time.Time `json:"at"`
	ID             string    `json:"id"`
	Method         string    `json:"-"`
	Template       string    `json:"-"`
	DurationMS     int       `json:"duration_ms"`
	Status         int       `json:"status"`
	BusinessKnown  bool      `json:"-" yaml:"-"`
	BusinessFailed bool      `json:"-" yaml:"-"`
}

// ScanCRIRequests visits complete requests in input order. With an empty
// message, read standard CRI route and duration_ms. Otherwise read matching
// application messages with path and duration, using ReadCRI's mixed-log
// validation. Limits are 8 MiB per batch and under 16 KiB per line. Empty
// batches succeed. Discard all callback results on any error.
//
// IDs use the first eight bytes of SHA-256(method + " " + template), in
// lowercase hex prefixed with r-. Queries are removed before normalization.
// Discovery limits methods to 16 bytes and paths to 512 bytes, 32 segments
// and 128 bytes per segment. No URL decoding or path cleaning is performed.
func ScanCRIRequests(ctx context.Context, input io.Reader, service, message string, visit func(CRIRequestSample) error) error {
	return ScanCRIRequestsWithBusiness(ctx, input, service, message, nil, visit)
}

// ScanCRIRequestsWithBusiness adds optional business code classification
// to ScanCRIRequests. A nil rule leaves both business flags false.
func ScanCRIRequestsWithBusiness(ctx context.Context, input io.Reader, service, message string, rule *BusinessRule, visit func(CRIRequestSample) error) error {
	if rule != nil {
		if err := rule.Validate(); err != nil {
			return err
		}
	}
	if visit == nil || (message != "" && !requestName.MatchString(message)) {
		return errors.New("outcomes: need a visitor and valid CRI message identifier")
	}
	opts := CRIOptions{Options: Options{Service: service}, RequestMessage: message, Batch: true}
	parse := func(line []byte) (record, bool, error) {
		if message == "" {
			line = discoveryRouteLine(line)
		}
		rec, route, err := opts.decodeCRI(line)
		if err != nil || rec.status == 0 {
			return record{}, false, err
		}
		id, template, err := discoveryRoute(route.method, route.route)
		if err != nil {
			return record{}, false, err
		}
		sample := CRIRequestSample{
			At: rec.at, ID: id,
			Method: route.method, Template: template, DurationMS: int(rec.ms), Status: int(rec.status),
		}
		if rule != nil {
			// decodeCRI has already validated the header and object.
			payload := bytes.SplitN(line, []byte(" "), 4)[3]
			sample.BusinessKnown, sample.BusinessFailed = rule.classifyObject(object(bytes.TrimSpace(payload)))
		}
		if err := visit(sample); err != nil {
			return record{}, false, discoveryVisitError{err}
		}
		return rec, true, nil
	}
	_, err := opts.Options.read(ctx, input, true, parse, nil)
	return err
}

// Keep errors.Is usable without echoing a visitor's potentially private text.
type discoveryVisitError struct{ cause error }

func (discoveryVisitError) Error() string   { return "CRI request visitor failed" }
func (e discoveryVisitError) Unwrap() error { return e.cause }

// Standard CRI's exact-route decoder rejects query strings. Only for discovery,
// strip the top-level route query first, preserving strict JSON validation
// (including duplicate keys and number spellings) and the original CRI header.
func discoveryRouteLine(line []byte) []byte {
	if !bytes.ContainsAny(line, "?\\") {
		return line
	}
	parts := bytes.SplitN(line, []byte(" "), 4)
	if len(parts) != 4 {
		return line
	}
	obj := object(parts[3])
	route, _ := obj["route"].(string)
	path, _, found := strings.Cut(route, "?")
	if !found {
		return line
	}
	obj["route"] = path
	payload, err := json.Marshal(obj)
	if err != nil {
		return line
	}
	header := line[:len(line)-len(parts[3])]
	return append(header[:len(header):len(header)], payload...)
}

// DiscoveryRouteID returns the same ID as ScanCRIRequests for an uppercase
// method and a path or route template. Query strings are ignored.
func DiscoveryRouteID(method, path string) (string, error) {
	id, _, err := discoveryRoute(method, path)
	return id, err
}

func discoveryRoute(method, path string) (id, template string, err error) {
	template = discoveryTemplate(path)
	if len(method) > 16 || !methodName.MatchString(method) || template == "" {
		return "", "", errors.New("invalid or oversized CRI discovery method or path")
	}
	sum := sha256.Sum256([]byte(method + " " + template))
	return "r-" + hex.EncodeToString(sum[:8]), template, nil
}

var discoveryParam = regexp.MustCompile(`^[0-9]+$|^[a-fA-F0-9]{8,}$`)

func discoveryTemplate(raw string) string {
	path, _, _ := strings.Cut(raw, "?")
	if len(path) > 512 || strings.Count(path, "/") > 32 || !validRoute(path) {
		return ""
	}
	parts := strings.Split(path, "/")
	for i, s := range parts {
		if len(s) > 128 {
			return ""
		}
		// Fold named parameters, numbers, hex IDs and opaque tokens
		// (including UUIDs). This heuristic can also merge long literals.
		if strings.HasPrefix(s, ":") || discoveryParam.MatchString(s) ||
			len(s) >= 24 || (len(s) >= 12 && strings.ContainsAny(s, "0123456789")) {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

package outcomes

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// BusinessRule selects a decimal business code independently of HTTP status.
// Field names either a top-level key or a direct child such as response.code.
type BusinessRule struct {
	Field        string `json:"field"`
	SuccessCodes []int  `json:"success_codes"`
}

var businessField = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// Validate accepts up to 128 ASCII bytes of field name and 1..64 distinct
// signed 32-bit success codes.
func (r BusinessRule) Validate() error {
	if len(r.Field) > 128 || !businessField.MatchString(r.Field) {
		return errors.New("outcomes: expected a business field or parent.field identifier")
	}
	if len(r.SuccessCodes) == 0 || len(r.SuccessCodes) > 64 {
		return errors.New("outcomes: expected 1 to 64 business success codes")
	}
	for i, code := range r.SuccessCodes {
		if int(int32(code)) != code || slices.Contains(r.SuccessCodes[:i], code) {
			return errors.New("outcomes: expected distinct signed 32-bit business success codes")
		}
	}
	return nil
}

// Classify takes a decoded field value and a validated rule. Missing,
// malformed and out-of-range values remain unknown.
func (r BusinessRule) Classify(raw string) (known, failed bool) {
	if !integer.MatchString(raw) {
		return false, false
	}
	code, err := strconv.ParseInt(raw, 10, 32)
	if err != nil {
		return false, false
	}
	return true, !slices.Contains(r.SuccessCodes, int(code))
}

func (r BusinessRule) classifyObject(obj map[string]any) (known, failed bool) {
	parent, child, nested := strings.Cut(r.Field, ".")
	value := obj[parent]
	if nested {
		switch v := value.(type) {
		case map[string]any:
			value = v[child]
		case string:
			value = object([]byte(v))[child]
		default:
			return false, false
		}
	}
	switch v := value.(type) {
	case json.Number:
		return r.Classify(v.String())
	case string:
		return r.Classify(v)
	default:
		return false, false
	}
}

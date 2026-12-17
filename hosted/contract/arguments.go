package contract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// The wire contract is the input side of Zod, not generic JSON Schema output.
// Unknown object fields are stripped, strings use UTF-16 length, and clients
// depend on the ordered list of diagnostics before a tool consumes a slot.
// Reject new schema keywords at startup instead of silently skipping a rule.
type Arguments struct {
	Type         string       `json:"type"`
	Schema       string       `json:"$schema"`
	Description  string       `json:"description"`
	Properties   properties   `json:"properties"`
	Required     []string     `json:"required"`
	Additional   *Arguments   `json:"additionalProperties"`
	Names        *Arguments   `json:"propertyNames"`
	Items        *Arguments   `json:"items"`
	Alternatives []*Arguments `json:"anyOf"`
	Default      any          `json:"default"`
	Const        *string      `json:"const"`
	Enum         []string     `json:"enum"`
	Pattern      string       `json:"pattern"`
	Minimum      *float64     `json:"minimum"`
	ExclusiveMin *float64     `json:"exclusiveMinimum"`
	Maximum      *float64     `json:"maximum"`
	MinLength    int          `json:"minLength"`
	MaxLength    *int         `json:"maxLength"`
	MinItems     int          `json:"minItems"`
	MaxItems     *int         `json:"maxItems"`
	match        *regexp.Regexp
}

type properties struct {
	order  []string
	fields map[string]*Arguments
}

func (p *properties) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if _, err := dec.Token(); err != nil {
		return err
	}
	p.fields = make(map[string]*Arguments)
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		name, ok := k.(string)
		if !ok {
			return fmt.Errorf("invalid property name")
		}
		var rule Arguments
		if err := dec.Decode(&rule); err != nil {
			return err
		}
		p.order = append(p.order, name)
		p.fields[name] = &rule
	}
	_, err := dec.Token()
	return err
}
func Compile(raw json.RawMessage) (*Arguments, error) {
	var a Arguments
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, err
	}
	if err := a.prepare(); err != nil {
		return nil, err
	}
	return &a, nil
}
func (a *Arguments) prepare() error {
	if a == nil {
		return nil
	}
	switch a.Type {
	case "string", "object", "boolean", "integer", "number", "array", "null", "":
	default:
		return fmt.Errorf("unexpected schema type: %s", a.Type)
	}
	if a.Pattern != "" {
		p, err := regexp.Compile(a.Pattern)
		if err != nil {
			return err
		}
		a.match = p
	}
	for _, rule := range a.Properties.fields {
		if err := rule.prepare(); err != nil {
			return err
		}
	}
	for _, rule := range a.Alternatives {
		if err := rule.prepare(); err != nil {
			return err
		}
	}
	if err := a.Items.prepare(); err != nil {
		return err
	}
	return a.Additional.prepare()
}

type validation struct {
	issues  []string
	changed bool
}

func (v *validation) issue(path, message string) {
	if path != "" {
		message += " at " + path
	}
	v.issues = append(v.issues, message)
}

func (a *Arguments) Parse(name string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("MCP error -32602: Input validation error: Invalid arguments for tool %s: Invalid input", name)
	}
	var v validation
	a.check(&v, "", obj, true)
	if len(v.issues) > 0 {
		return nil, fmt.Errorf("MCP error -32602: Input validation error: Invalid arguments for tool %s: %s", name, strings.Join(v.issues, "\n"))
	}
	if v.changed {
		return json.Marshal(obj)
	}
	return raw, nil
}
func typeOf(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "null"
	}
}
func (a *Arguments) kind() string {
	if a.Type == "integer" {
		return "number"
	}
	return a.Type
}
func field(parent, key string) string {
	if parent == "" {
		return key
	}
	return parent + "." + key
}
func (a *Arguments) check(v *validation, path string, value any, present bool) {
	got := typeOf(value)
	if !present {
		got = "undefined"
	}
	if len(a.Alternatives) > 0 {
		for _, opt := range a.Alternatives {
			if opt.kind() == got && (opt.Const == nil || value == *opt.Const) {
				opt.check(v, path, value, true)
				return
			}
		}
		v.issue(path, "Invalid input")
		return
	}
	if a.Type == "" {
		return
	}
	if len(a.Enum) > 0 {
		str, ok := value.(string)
		if !ok || !slices.Contains(a.Enum, str) {
			v.issue(path, `Invalid option: expected one of "`+strings.Join(a.Enum, `"|"`)+`"`)
		}
		return
	}
	if got != a.kind() {
		v.issue(path, "Invalid input: expected "+a.kind()+", received "+got)
		// Zod applies a string length check to an array with a length, too.
		// The two diagnostics are part of the same input refusal.
		if xs, ok := value.([]any); ok && a.Type == "string" {
			checkSize(v, path, "array", "items", len(xs), a.MinLength, a.MaxLength)
		}
		return
	}
	switch x := value.(type) {
	case map[string]any:
		for _, name := range a.Properties.order {
			child := a.Properties.fields[name]
			item, ok := x[name]
			if !ok && child.Default != nil {
				x[name] = child.Default
				v.changed = true
				continue
			}
			if !ok && !slices.Contains(a.Required, name) {
				continue
			}
			child.check(v, field(path, name), item, ok)
		}
		for name, item := range x {
			if a.Properties.fields[name] != nil {
				continue
			}
			if a.Additional == nil {
				delete(x, name)
				v.changed = true
			} else {
				a.Additional.check(v, field(path, name), item, true)
			}
		}
	case []any:
		if a.Items != nil {
			for i, elem := range x {
				a.Items.check(v, path+"["+strconv.Itoa(i)+"]", elem, true)
			}
		}
		checkSize(v, path, "array", "items", len(x), a.MinItems, a.MaxItems)
	case string:
		if a.MinLength > 0 || a.MaxLength != nil {
			n := 0
			for _, r := range x {
				n += utf16.RuneLen(r)
			}
			checkSize(v, path, "string", "characters", n, a.MinLength, a.MaxLength)
		}
		if a.match != nil && !a.match.MatchString(x) {
			v.issue(path, a.patternMessage(path))
		}
	case float64:
		const safe = 1<<53 - 1
		if a.Type == "integer" {
			if math.Trunc(x) != x {
				v.issue(path, "Invalid input: expected int, received number")
				return
			}
			if x > safe {
				v.issue(path, "Too big: expected int to be <9007199254740991")
			}
			if x < -safe {
				v.issue(path, "Too small: expected int to be >-9007199254740991")
			}
			// A wire value such as 1.0 or 1e1 is an integer in JavaScript.
			v.changed = true
		}
		number := func(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
		if a.Minimum != nil && x < *a.Minimum && *a.Minimum != -safe {
			v.issue(path, "Too small: expected number to be >="+number(*a.Minimum))
		}
		if a.ExclusiveMin != nil && x <= *a.ExclusiveMin {
			v.issue(path, "Too small: expected number to be >"+number(*a.ExclusiveMin))
		}
		if a.Maximum != nil && x > *a.Maximum && *a.Maximum != safe {
			v.issue(path, "Too big: expected number to be <="+number(*a.Maximum))
		}
	}
}
func checkSize(v *validation, path, kind, unit string, n, min int, max *int) {
	if n < min {
		v.issue(path, fmt.Sprintf("Too small: expected %s to have >=%d %s", kind, min, unit))
	}
	if max != nil && n > *max {
		v.issue(path, fmt.Sprintf("Too big: expected %s to have <=%d %s", kind, *max, unit))
	}
}

// Custom Zod regex messages are not present in draft-07. Keep them here in
// the same place as the response adapter, not in the individual tool handlers.
func (a *Arguments) patternMessage(path string) string {
	switch a.Pattern {
	case `^[0-9a-fA-F]{56}$`:
		return "expected 56 hex characters"
	case `^[0-9a-fA-F]{64}$`:
		return "expected 64 hex characters"
	case `^[0-9a-fA-F]{128}$`:
		if !strings.HasSuffix(path, ".pop") {
			return "expected 128 hex characters"
		}
	case `^[0-9a-fA-F]+$`:
		if path == "txCbor" {
			return "expected the hex CBOR of a transaction"
		}
	case `^(?:[0-9a-fA-F]{64})?$`:
		return `expected 64 hex characters, or ""`
	case `^(?:[0-9a-fA-F]{56}|[0-9a-fA-F]{64})$`:
		return "expected a key hash (56 hex) or an Ed25519 public key (64 hex)"
	case `^(?:[0-9a-fA-F]{56}|[0-9a-fA-F]{64}|[0-9a-fA-F]{66})$`:
		return "expected a public key (64 or 66 hex characters) or a key hash (56)"
	case `^(?:did:vector:[0-9a-f]{64}#[0-9a-f]{56}|[0-9a-fA-F]{56}|[0-9a-fA-F]{64})$`:
		return "expected a verification method id, a key hash (56 hex) or an Ed25519 public key (64 hex)"
	case `^did:vector:[0-9a-f]{64}$`:
		return "expected did:vector:<64 lowercase hex>"
	case `^(?:[0-9a-fA-F]{2})+$`:
		return "expected an even number of hex characters"
	case `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`:
		return "expected YYYY-MM-DDThh:mm:ssZ"
	}
	return "Invalid string: must match pattern /" + a.Pattern + "/"
}

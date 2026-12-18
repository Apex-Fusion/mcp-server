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
	fallback     wireMember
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
	for name, rule := range a.Properties.fields {
		if rule.Default != nil {
			raw, err := json.Marshal(rule.Default)
			if err != nil {
				return err
			}
			key, _ := json.Marshal(name)
			rule.fallback = wireMember{key: key, value: raw}
		}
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
	issues   []string
	scanned  bool
	overflow bool
}

func (v *validation) issue(path, message string) {
	if path != "" {
		message += " at " + path
	}
	v.issues = append(v.issues, message)
}

// Only the outermost walk checks ranges. It visits every number, including
// those in values that the schema will strip or otherwise leave alone.
func (v *validation) reader(raw json.RawMessage) wireReader {
	r := wireReader{raw: raw}
	if !v.scanned {
		v.scanned = true
		r.overflow = &v.overflow
	}
	return r
}

func (a *Arguments) Parse(name string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var v validation
	const invalid = "MCP error -32602: Input validation error: Invalid arguments for tool %s: %s"
	if !json.Valid(raw) {
		return nil, fmt.Errorf(invalid, name, "Invalid input")
	}
	value := bytes.Trim(raw, " \t\r\n")
	normalized := a.check(&v, "", value)
	if !v.scanned && !v.overflow {
		r := v.reader(value)
		r.value()
	}
	if v.overflow {
		return nil, fmt.Errorf(invalid, name, "Invalid input")
	}
	if len(v.issues) > 0 {
		return nil, fmt.Errorf(invalid, name, strings.Join(v.issues, "\n"))
	}
	if normalized != nil {
		return normalized, nil
	}
	return raw, nil
}

func wireType(value json.RawMessage) string {
	if len(value) == 0 {
		return "undefined"
	}
	switch value[0] {
	case '"':
		return "string"
	case 't', 'f':
		return "boolean"
	case '[':
		return "array"
	case '{':
		return "object"
	case 'n':
		return "null"
	default:
		return "number"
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

// A nil result leaves the caller's value unchanged.
func (a *Arguments) check(v *validation, path string, raw json.RawMessage) json.RawMessage {
	got := wireType(raw)
	if len(a.Alternatives) > 0 {
		for _, opt := range a.Alternatives {
			if opt.kind() == got && (opt.Const == nil || got == "string" && wireString(raw) == *opt.Const) {
				return opt.check(v, path, raw)
			}
		}
		v.issue(path, "Invalid input")
		return nil
	}
	if a.Type == "" {
		return nil
	}
	if len(a.Enum) > 0 {
		if got != "string" || !slices.Contains(a.Enum, wireString(raw)) {
			v.issue(path, `Invalid option: expected one of "`+strings.Join(a.Enum, `"|"`)+`"`)
		}
		return nil
	}
	if got != a.kind() {
		v.issue(path, "Invalid input: expected "+a.kind()+", received "+got)
		// Zod also applies string length limits to an array in this position.
		if got == "array" && a.Type == "string" && (a.MinLength > 0 || a.MaxLength != nil) {
			v.array(path, raw, nil, a.MinLength, a.MaxLength)
		}
		return nil
	}
	switch got {
	case "object":
		return a.checkObject(v, path, raw)
	case "array":
		return v.array(path, raw, a.Items, a.MinItems, a.MaxItems)
	case "string":
		a.checkString(v, path, raw)
	case "number":
		return a.checkNumber(v, path, raw)
	}
	return nil
}

func (a *Arguments) checkObject(v *validation, path string, raw json.RawMessage) json.RawMessage {
	if len(a.Properties.order) == 0 && a.Additional != nil && a.Additional.Type == "" && len(a.Additional.Alternatives) == 0 {
		return nil
	}
	values := make(map[string]wireMember)
	changed := false
	r := v.reader(raw)
	r.pos++
	for r.next() != '}' {
		key := r.quoted()
		name := wireString(key)
		r.next() // colon
		r.pos++
		value := r.value()
		if a.Additional == nil && a.Properties.fields[name] == nil {
			changed = true
		} else {
			_, duplicate := values[name]
			changed = changed || duplicate
			values[name] = wireMember{key: key, value: value}
		}
		if r.next() == ',' {
			r.pos++
		}
	}
	for _, name := range a.Properties.order {
		child := a.Properties.fields[name]
		item, ok := values[name]
		if !ok && child.fallback.value != nil {
			values[name] = child.fallback
			changed = true
			continue
		}
		if !ok && !slices.Contains(a.Required, name) {
			continue
		}
		if replacement := child.check(v, field(path, name), item.value); replacement != nil {
			values[name] = wireMember{key: item.key, value: replacement}
			changed = true
		}
	}
	if a.Additional != nil {
		for name, item := range values {
			if a.Properties.fields[name] != nil {
				continue
			}
			if replacement := a.Additional.check(v, field(path, name), item.value); replacement != nil {
				values[name] = wireMember{key: item.key, value: replacement}
				changed = true
			}
		}
	}
	if !changed || len(v.issues) != 0 || v.overflow {
		return nil
	}
	names := make([]string, 0, len(values))
	size := 2 + max(0, len(values)-1)
	for name, item := range values {
		names = append(names, name)
		size += len(item.key) + 1 + len(item.value)
	}
	slices.Sort(names)
	out := append(make(json.RawMessage, 0, size), '{')
	for i, name := range names {
		if i != 0 {
			out = append(out, ',')
		}
		item := values[name]
		out = append(out, item.key...)
		out = append(out, ':')
		out = append(out, item.value...)
	}
	return append(out, '}')
}

func (v *validation) array(path string, raw json.RawMessage, items *Arguments, min int, max *int) json.RawMessage {
	r := v.reader(raw)
	r.pos++
	var out json.RawMessage
	end, count := 0, 0
	for r.next() != ']' {
		start := r.pos
		item := r.value()
		if items != nil {
			if replacement := items.check(v, path+"["+strconv.Itoa(count)+"]", item); replacement != nil {
				if out == nil {
					out = make(json.RawMessage, 0, len(raw))
				}
				out = append(out, raw[end:start]...)
				out = append(out, replacement...)
				end = r.pos
			}
		}
		if r.next() == ',' {
			r.pos++
		}
		count++
	}
	checkSize(v, path, "array", "items", count, min, max)
	if out == nil {
		return nil
	}
	return append(out, raw[end:]...)
}

func (a *Arguments) checkString(v *validation, path string, raw json.RawMessage) {
	if a.MinLength <= 1 && a.MaxLength == nil && a.match == nil {
		if len(raw) == 2 {
			checkSize(v, path, "string", "characters", 0, a.MinLength, nil)
		}
		return
	}
	x := wireString(raw)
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
}

func (a *Arguments) checkNumber(v *validation, path string, raw json.RawMessage) json.RawMessage {
	x, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		v.overflow = true
		return nil
	}
	const safe = 1<<53 - 1
	if a.Type == "integer" {
		if math.Trunc(x) != x {
			v.issue(path, "Invalid input: expected int, received number")
			return nil
		}
		if x > safe {
			v.issue(path, "Too big: expected int to be <9007199254740991")
		}
		if x < -safe {
			v.issue(path, "Too small: expected int to be >-9007199254740991")
		}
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
	// JS treats 1.0 and 1e0 as integers. Go's typed int decoders do not.
	if a.Type == "integer" && len(v.issues) == 0 && bytes.ContainsAny(raw, ".eE") {
		return strconv.AppendFloat(nil, x, 'f', 0, 64)
	}
	return nil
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

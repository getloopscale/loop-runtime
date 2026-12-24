// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package descriptor

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

const schemaURL = "urn:getloopscale:schema:loopscale-yaml:v1"

var (
	compileOnce    sync.Once
	compiledSchema *jsonschema.Schema
	schemaDocument map[string]any
	compileErr     error
)

func compiled() (*jsonschema.Schema, map[string]any, error) {
	compileOnce.Do(func() {
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(SchemaJSON))
		if err != nil {
			compileErr = fmt.Errorf("descriptor: read the schema: %w", err)
			return
		}
		compiler := jsonschema.NewCompiler()
		if err := compiler.AddResource(schemaURL, doc); err != nil {
			compileErr = fmt.Errorf("descriptor: register the schema: %w", err)
			return
		}
		compiledSchema, compileErr = compiler.Compile(schemaURL)
		if compileErr != nil {
			compileErr = fmt.Errorf("descriptor: compile the schema: %w", compileErr)
			return
		}
		schemaDocument = doc.(map[string]any)
	})
	return compiledSchema, schemaDocument, compileErr
}

// violation is one failed keyword, in the terms both readers share: where in the
// document, which keyword, the schema object that holds it, and, under
// propertyNames, the name that failed.
type violation struct {
	at           []string
	keyword      string
	schemaObject map[string]any
	propertyName string
	// isName says the violation is about propertyName, a name of a mapping, and
	// not about a value; the name may be empty.
	isName  bool
	missing []string
	unknown []string
}

func validate(instance any) ([]Problem, error) {
	schema, doc, err := compiled()
	if err != nil {
		return nil, err
	}
	verr := schema.Validate(instance)
	if verr == nil {
		return nil, nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(verr, &ve) {
		return nil, fmt.Errorf("%w: %v", errNotDescriptor, verr)
	}
	var violations []violation
	if err := collect(ve, doc, nil, &violations); err != nil {
		return nil, err
	}
	// A value of the wrong type is named once, by its type: the other keywords of
	// its schema say nothing more about it.
	wrongType := map[string]bool{}
	for _, v := range violations {
		if v.keyword == "type" {
			wrongType[strings.Join(v.at, "\x00")] = true
		}
	}
	problems := make([]Problem, 0, len(violations))
	for _, v := range violations {
		if v.keyword != "type" && !v.isName && wrongType[strings.Join(v.at, "\x00")] {
			continue
		}
		problems = append(problems, render(instance, v)...)
	}
	return problems, nil
}

// nameContext is the mapping whose key a propertyNames error is about.
type nameContext struct {
	owner []string
	name  string
}

// collect walks to the leaves of the error tree. A propertyNames error carries
// the name in its own kind and the failed keyword in its cause.
func collect(ve *jsonschema.ValidationError, doc map[string]any, names *nameContext, out *[]violation) error {
	if pn, ok := ve.ErrorKind.(*kind.PropertyNames); ok {
		names = &nameContext{owner: ve.InstanceLocation, name: pn.Property}
	}
	if len(ve.Causes) > 0 {
		for _, c := range ve.Causes {
			if err := collect(c, doc, names, out); err != nil {
				return err
			}
		}
		return nil
	}
	keywordPath := ve.ErrorKind.KeywordPath()
	if _, ok := ve.ErrorKind.(*kind.Not); ok {
		// The library names no keyword for a failed not.
		keywordPath = []string{"not"}
	}
	if len(keywordPath) == 0 {
		return fmt.Errorf("%w: an error with no keyword at %v: %v", errNotDescriptor, ve.InstanceLocation, ve.ErrorKind)
	}
	object, err := schemaObjectAt(doc, ve.SchemaURL)
	if err != nil {
		return err
	}
	v := violation{at: ve.InstanceLocation, keyword: keywordPath[0], schemaObject: object}
	if names != nil {
		v.propertyName = names.name
		v.isName = true
		v.at = append(append([]string{}, names.owner...), names.name)
	}
	switch k := ve.ErrorKind.(type) {
	case *kind.Required:
		v.missing = k.Missing
	case *kind.AdditionalProperties:
		v.unknown = k.Properties
	}
	*out = append(*out, v)
	return nil
}

// schemaObjectAt finds the schema object a SchemaURL points to.
func schemaObjectAt(doc map[string]any, url string) (map[string]any, error) {
	_, fragment, _ := strings.Cut(url, "#")
	var node any = doc
	if fragment != "" {
		for _, token := range strings.Split(strings.TrimPrefix(fragment, "/"), "/") {
			token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
			m, ok := node.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%w: %s does not point into the schema", errNotDescriptor, url)
			}
			node = m[token]
		}
	}
	m, ok := node.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: %s is not a schema object", errNotDescriptor, url)
	}
	return m, nil
}

func render(instance any, v violation) []Problem {
	at := fieldPathIn(instance, v.at)
	value := valueAt(instance, v.at)
	if v.isName {
		value = v.propertyName
	}
	s := v.schemaObject
	var message string
	switch v.keyword {
	case "required":
		problems := make([]Problem, 0, len(v.missing))
		for _, m := range v.missing {
			problems = append(problems, Problem{fieldPath(append(append([]string{}, v.at...), m)), "missing required field"})
		}
		return problems
	case "additionalProperties":
		known := propertyNames(s)
		problems := make([]Problem, 0, len(v.unknown))
		for _, u := range v.unknown {
			message := "unknown field"
			if suggestion := suggest(u, known); suggestion != "" {
				message += ", did you mean " + quote(suggestion) + "?"
			}
			problems = append(problems, Problem{fieldPath(append(append([]string{}, v.at...), u)), message})
		}
		return problems
	case "type":
		message = "expected " + typeName(s["type"]) + ", got " + describe(value)
	case "enum":
		options := s["enum"].([]any)
		parts := make([]string, len(options))
		for i, o := range options {
			parts[i] = literal(o)
		}
		message = "expected one of " + strings.Join(parts, ", ") + ", got " + describe(value)
	case "minimum":
		message = "must be at least " + literal(s["minimum"]) + ", got " + literal(value)
	case "maximum":
		message = "must be at most " + literal(s["maximum"]) + ", got " + literal(value)
	case "minLength":
		if limit := intOf(s["minLength"]); limit == 1 {
			message = "must not be empty"
		} else {
			message = fmt.Sprintf("must be at least %d characters long, got %d", limit, utf8.RuneCountInString(value.(string)))
		}
	case "maxLength":
		message = fmt.Sprintf("must be at most %d characters long, got %d", intOf(s["maxLength"]), utf8.RuneCountInString(value.(string)))
	case "pattern":
		hint, _ := s["x-pattern-hint"].(string)
		message = hint + ", got " + describe(value)
	case "minProperties":
		if limit := intOf(s["minProperties"]); limit == 1 {
			message = "must not be empty"
		} else {
			message = fmt.Sprintf("must have at least %d entries", limit)
		}
	case "maxItems":
		message = fmt.Sprintf("must have at most %d entries, got %d", intOf(s["maxItems"]), len(value.([]any)))
	case "not":
		hint, _ := s["x-not-hint"].(string)
		message = hint + ", got " + describe(value)
	case "maxProperties":
		message = fmt.Sprintf("must have at most %d entries, got %d", intOf(s["maxProperties"]), len(value.(map[string]any)))
	default:
		message = "is refused by the schema keyword " + v.keyword
	}
	if v.isName {
		message = "invalid name, " + message
		if i := strings.LastIndex(message, ", got "); i >= 0 && v.keyword == "pattern" {
			message = message[:i]
		}
	}
	return []Problem{{at, message}}
}

func propertyNames(s map[string]any) []string {
	props, _ := s["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func valueAt(instance any, at []string) any {
	v := instance
	for _, token := range at {
		switch node := v.(type) {
		case map[string]any:
			v = node[token]
		case []any:
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			v = node[i]
		default:
			return nil
		}
	}
	return v
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	default:
		// jsonschema.UnmarshalJSON keeps numbers as json.Number.
		i, _ := strconv.Atoi(fmt.Sprint(n))
		return i
	}
}

func typeName(t any) string {
	switch fmt.Sprint(t) {
	case "object":
		return "mapping"
	case "array":
		return "list"
	default:
		return fmt.Sprint(t)
	}
}

// describe names a value's YAML kind and, for a scalar, the value itself.
func describe(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean " + strconv.FormatBool(v)
	case string:
		return "string " + quote(v)
	case float64:
		if v == math.Trunc(v) {
			return "integer " + jsNumber(v)
		}
		return "number " + jsNumber(v)
	case map[string]any:
		return "mapping"
	case []any:
		return "list"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// literal writes a schema or document value the way a message quotes it.
func literal(v any) string {
	switch v := v.(type) {
	case string:
		return quote(v)
	case float64:
		return jsNumber(v)
	default:
		return fmt.Sprint(v)
	}
}

// maxQuoted bounds how much of a value a message repeats.
const maxQuoted = 64

// quote writes s between double quotes, escaping what JSON escapes, the same
// way loop-cli does. A value longer than maxQuoted characters is cut.
func quote(s string) string {
	runes := []rune(s)
	cut := len(runes) > maxQuoted
	if cut {
		runes = runes[:maxQuoted]
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range runes {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	if cut {
		b.WriteString("...")
	}
	b.WriteByte('"')
	return b.String()
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// fieldPathIn writes a location of instance as fieldPath does, with an index of a
// list as [1].
func fieldPathIn(instance any, at []string) string {
	var b strings.Builder
	node := instance
	for i, token := range at {
		if list, ok := node.([]any); ok {
			b.WriteString("[" + token + "]")
			n, _ := strconv.Atoi(token)
			if n >= 0 && n < len(list) {
				node = list[n]
			} else {
				node = nil
			}
			continue
		}
		switch {
		case identifier.MatchString(token) && i == 0:
			b.WriteString(token)
		case identifier.MatchString(token):
			b.WriteString("." + token)
		default:
			b.WriteString("[" + quote(token) + "]")
		}
		if m, ok := node.(map[string]any); ok {
			node = m[token]
		} else {
			node = nil
		}
	}
	return b.String()
}

// fieldPath writes a location as apps.web.port, and a key that is not a plain
// name as apps["my app"].
func fieldPath(at []string) string {
	var b strings.Builder
	for i, token := range at {
		switch {
		case identifier.MatchString(token) && i == 0:
			b.WriteString(token)
		case identifier.MatchString(token):
			b.WriteString("." + token)
		default:
			b.WriteString("[" + quote(token) + "]")
		}
	}
	return b.String()
}

// suggest returns the known name closest to an unknown one, compared without
// case, when it is close enough to be a typo: at most a third of the unknown
// name's length in edits, and at least one.
func suggest(unknown string, known []string) string {
	limit := utf8.RuneCountInString(unknown) / 3
	if limit < 1 {
		limit = 1
	}
	best, bestDistance := "", limit+1
	for _, k := range known {
		if d := editDistance(strings.ToLower(unknown), strings.ToLower(k)); d < bestDistance {
			best, bestDistance = k, d
		}
	}
	return best
}

// editDistance is the optimal string alignment distance: insertions, deletions,
// substitutions and swaps of two neighbours each count one.
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := 0; j <= len(rb); j++ {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}

// jsNumber writes a number as JavaScript's Number.prototype.toString does, so
// both readers print the same digits.
func jsNumber(v float64) string {
	if v == 0 {
		return "0"
	}
	if v < 0 {
		return "-" + jsNumber(-v)
	}
	// The shortest digits that read back as v, and the exponent n with
	// v = 0.digits * 10^n.
	e := strconv.FormatFloat(v, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(e, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	x, _ := strconv.Atoi(exp)
	n := x + 1
	k := len(digits)
	switch {
	case k <= n && n <= 21:
		return digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return "0." + strings.Repeat("0", -n) + digits
	}
	sign := "+"
	if n-1 < 0 {
		sign = "-"
	}
	exponent := strconv.Itoa(abs(n - 1))
	if k == 1 {
		return digits + "e" + sign + exponent
	}
	return digits[:1] + "." + digits[1:] + "e" + sign + exponent
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

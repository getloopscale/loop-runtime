// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package descriptor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxDepth bounds how deep a document may nest. The schema needs four levels.
const maxDepth = 64

// decodeYAML reads one YAML document into the values JSON Schema validates:
// map[string]any, []any, string, float64, bool and nil.
//
// Scalars resolve as js-yaml's CORE_SCHEMA resolves them, which is what loop-cli
// reads the same file with: null, true and false, integers in base 10, 0b, 0o and
// 0x, floats, and a string for anything else. So `on`, `yes`, `1_000`, `0123`
// and a date read the same on both sides, and `<<` is a key like any other.
func decodeYAML(content []byte) (any, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("holds more than one document")
	}
	return nodeValue(&document, 0)
}

func nodeValue(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("nests deeper than %d levels", maxDepth)
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return nodeValue(n.Content[0], depth)
	case yaml.AliasNode:
		return nodeValue(n.Alias, depth+1)
	case yaml.SequenceNode:
		items := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := nodeValue(c, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	case yaml.MappingNode:
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, err := mappingKey(n.Content[i])
			if err != nil {
				return nil, err
			}
			if _, dup := m[key]; dup {
				return nil, fmt.Errorf("line %d: duplicated mapping key %q", n.Content[i].Line, key)
			}
			v, err := nodeValue(n.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			m[key] = v
		}
		return m, nil
	case yaml.ScalarNode:
		return scalarValue(n)
	default:
		return nil, fmt.Errorf("line %d: unsupported YAML node", n.Line)
	}
}

// mappingKey is the key as js-yaml stores it: the scalar resolved, then turned
// into a string.
func mappingKey(n *yaml.Node) (string, error) {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("line %d: a mapping key must be a scalar", n.Line)
	}
	v, err := scalarValue(n)
	if err != nil {
		return "", err
	}
	switch v := v.(type) {
	case nil:
		return "null", nil
	case bool:
		return strconv.FormatBool(v), nil
	case float64:
		return jsNumber(v), nil
	default:
		return v.(string), nil
	}
}

const (
	tagString = "!!str"
	tagInt    = "!!int"
	tagFloat  = "!!float"
	tagBool   = "!!bool"
	tagNull   = "!!null"
)

func scalarValue(n *yaml.Node) (any, error) {
	if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return n.Value, nil
	}
	if n.Style&yaml.TaggedStyle != 0 {
		var v any
		var ok bool
		switch n.ShortTag() {
		case tagString:
			return n.Value, nil
		case tagNull:
			ok = isYAMLNull(n.Value)
		case tagBool:
			v, ok = yamlBool(n.Value)
		case tagInt:
			v, ok = yamlInt(n.Value)
		case tagFloat:
			v, ok = yamlFloat(n.Value)
		default:
			return nil, fmt.Errorf("line %d: unknown tag %s", n.Line, n.Tag)
		}
		if !ok {
			return nil, fmt.Errorf("line %d: %q is not a valid %s", n.Line, n.Value, n.ShortTag())
		}
		return v, nil
	}
	if isYAMLNull(n.Value) {
		return nil, nil
	}
	if v, ok := yamlBool(n.Value); ok {
		return v, nil
	}
	if v, ok := yamlInt(n.Value); ok {
		return v, nil
	}
	if v, ok := yamlFloat(n.Value); ok {
		return v, nil
	}
	return n.Value, nil
}

func isYAMLNull(s string) bool {
	return s == "" || s == "~" || s == "null" || s == "Null" || s == "NULL"
}

func yamlBool(s string) (bool, bool) {
	switch s {
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	}
	return false, false
}

var (
	decimalInt = regexp.MustCompile(`^[-+]?[0-9]+$`)
	prefixInt  = regexp.MustCompile(`^[-+]?0(b[01]+|o[0-7]+|x[0-9a-fA-F]+)$`)
	floatText  = regexp.MustCompile(`^(?:[-+]?(?:[0-9]+)(?:\.[0-9]*)?(?:[eE][-+]?[0-9]+)?|\.[0-9]+(?:[eE][-+]?[0-9]+)?|[-+]?\.(?:inf|Inf|INF)|\.(?:nan|NaN|NAN))$`)
)

// yamlInt resolves an integer as js-yaml does, into the float64 a JavaScript
// number holds.
func yamlInt(s string) (float64, bool) {
	if !decimalInt.MatchString(s) && !prefixInt.MatchString(s) {
		return 0, false
	}
	sign := 1.0
	body := s
	if body[0] == '-' || body[0] == '+' {
		if body[0] == '-' {
			sign = -1
		}
		body = body[1:]
	}
	base := 10
	if len(body) > 1 && body[0] == '0' {
		switch body[1] {
		case 'b':
			base, body = 2, body[2:]
		case 'o':
			base, body = 8, body[2:]
		case 'x':
			base, body = 16, body[2:]
		}
	}
	var f float64
	if base == 10 {
		parsed, err := strconv.ParseFloat(body, 64)
		if err != nil {
			return 0, false
		}
		f = parsed
	} else {
		i, ok := new(big.Int).SetString(body, base)
		if !ok {
			return 0, false
		}
		f, _ = new(big.Float).SetInt(i).Float64()
	}
	if math.IsInf(f, 0) {
		return 0, false
	}
	if f == 0 {
		return 0, true
	}
	return sign * f, true
}

func yamlFloat(s string) (float64, bool) {
	if !floatText.MatchString(s) {
		return 0, false
	}
	lower := strings.ToLower(s)
	sign := 1.0
	if lower[0] == '-' || lower[0] == '+' {
		if lower[0] == '-' {
			sign = -1
		}
		lower = lower[1:]
	}
	switch lower {
	case ".inf":
		return math.Inf(int(sign)), true
	case ".nan":
		return math.NaN(), true
	}
	f, err := strconv.ParseFloat(lower, 64)
	if err != nil || math.IsInf(f, 0) {
		// js-yaml keeps a float that overflows as a string.
		return 0, false
	}
	return sign * f, true
}

// nonFiniteNumbers refuses .inf and .nan wherever they are: no field takes them,
// and JSON cannot carry them to the schema.
func nonFiniteNumbers(v any, at []string) []Problem {
	switch v := v.(type) {
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return []Problem{{fieldPath(at), "must be a finite number, got " + yamlSpecialFloat(v)}}
		}
	case []any:
		var problems []Problem
		for i, item := range v {
			problems = append(problems, nonFiniteNumbers(item, append(append([]string{}, at...), strconv.Itoa(i)))...)
		}
		return problems
	case map[string]any:
		var problems []Problem
		for _, k := range sortedKeys(v) {
			problems = append(problems, nonFiniteNumbers(v[k], append(append([]string{}, at...), k))...)
		}
		return problems
	}
	return nil
}

func yamlSpecialFloat(v float64) string {
	switch {
	case math.IsNaN(v):
		return ".nan"
	case v > 0:
		return ".inf"
	default:
		return "-.inf"
	}
}

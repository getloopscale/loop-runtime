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
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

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
	if err := refuseAmbiguousText(content); err != nil {
		return nil, err
	}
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
	if err := refuseNonSpecificTags(&document, newSourceIndex(content)); err != nil {
		return nil, err
	}
	w := walker{}
	return w.nodeValue(&document, 0)
}

// refuseAmbiguousText refuses text the two readers decode differently. yaml.v3
// reads UTF-16 when the file starts with its byte order mark, and js-yaml reads
// the bytes as UTF-8; so only UTF-8 is read. yaml.v3 follows YAML 1.1 and ends a
// line at U+0085, U+2028 and U+2029, where js-yaml follows YAML 1.2 and keeps
// them as text, so a comment or a value would end at different places (#1375).
func refuseAmbiguousText(content []byte) error {
	if !utf8.Valid(content) {
		return errors.New("is not UTF-8 text")
	}
	line := 1
	for _, r := range string(content) {
		switch r {
		case '\n':
			line++
		case '\u0085', '\u2028', '\u2029':
			return fmt.Errorf("line %d: holds U+%04X, which YAML 1.1 reads as a line break and YAML 1.2 as text", line, r)
		}
	}
	return nil
}

// refuseNonSpecificTags refuses the non-specific tag "!" anywhere in the
// document. yaml.v3 drops it and resolves `! 123` as the integer 123, while
// js-yaml keeps the text "123", so the two sides would read different values;
// neither reading is worth a rule of its own in a descriptor (#1375). yaml.v3
// keeps no trace of the tag on the node, so it is found in the source, at the
// position where the node and its properties begin.
func refuseNonSpecificTags(n *yaml.Node, src sourceIndex) error {
	if n.Kind != yaml.DocumentNode && n.Kind != yaml.AliasNode {
		if n.Tag == "!" || (n.Style&yaml.TaggedStyle == 0 && src.nonSpecificTagAt(n.Line, n.Column)) {
			return fmt.Errorf("line %d: the non-specific tag ! is not supported", n.Line)
		}
	}
	for _, c := range n.Content {
		if err := refuseNonSpecificTags(c, src); err != nil {
			return err
		}
	}
	return nil
}

// sourceIndex locates a yaml.v3 position (1-based line and column, counted in
// characters) in the source text.
type sourceIndex struct {
	text  []rune
	lines []int // rune offset where each line starts
}

func newSourceIndex(content []byte) sourceIndex {
	text := []rune(string(content))
	if len(text) > 0 && text[0] == '\ufeff' {
		text = text[1:]
	}
	lines := []int{0}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\r':
			if i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			lines = append(lines, i+1)
		case '\n', '\u0085', '\u2028', '\u2029':
			lines = append(lines, i+1)
		}
	}
	return sourceIndex{text: text, lines: lines}
}

// nonSpecificTagAt reports whether the node written at line and column carries
// the tag "!": its properties are an optional anchor and then "!" on its own.
// A plain scalar cannot begin with "!" or "&", and a quoted one begins with its
// quote, so only node properties match.
func (s sourceIndex) nonSpecificTagAt(line, column int) bool {
	if line < 1 || line > len(s.lines) || column < 1 {
		return false
	}
	i := s.lines[line-1] + column - 1
	if i >= len(s.text) {
		return false
	}
	if s.text[i] == '&' {
		for i < len(s.text) && !isYAMLSeparator(s.text[i]) {
			i++
		}
		for i < len(s.text) {
			if s.text[i] == '#' {
				for i < len(s.text) && s.text[i] != '\n' && s.text[i] != '\r' {
					i++
				}
				continue
			}
			if !isYAMLSeparator(s.text[i]) {
				break
			}
			i++
		}
	}
	if i >= len(s.text) || s.text[i] != '!' {
		return false
	}
	if i+1 == len(s.text) || isYAMLSeparator(s.text[i+1]) {
		return true
	}
	return s.text[i+1] == '<' && verbatimTagIsNonSpecific(s.text[i+2:])
}

// verbatimTagIsNonSpecific reports whether the verbatim tag whose text follows
// "!<" names "!", spelled as is or with its URI escape: yaml.v3 drops `!<!>` and
// `!<%21>` as it drops "!".
func verbatimTagIsNonSpecific(rest []rune) bool {
	end := slices.Index(rest, '>')
	if end < 0 {
		return false
	}
	name, err := url.PathUnescape(string(rest[:end]))
	return err == nil && name == "!"
}

// isYAMLSeparator is a character that ends a tag or an anchor name.
func isYAMLSeparator(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\u0085', '\u2028', '\u2029', ',', '[', ']', '{', '}':
		return true
	}
	return false
}

// maxValues bounds how many values a document may expand to, aliases followed.
// A descriptor has a few hundred; an alias of an alias of a list repeats a value
// exponentially, within the size bound.
const maxValues = 10000

// walker turns a YAML node tree into the value js-yaml would load, counting the
// values as it goes.
type walker struct{ values int }

func (w *walker) nodeValue(n *yaml.Node, depth int) (any, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("nests deeper than %d levels", maxDepth)
	}
	if n.Kind == yaml.SequenceNode || n.Kind == yaml.MappingNode || n.Kind == yaml.ScalarNode {
		if w.values++; w.values > maxValues {
			return nil, fmt.Errorf("expands to more than %d values", maxValues)
		}
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return w.nodeValue(n.Content[0], depth)
	case yaml.AliasNode:
		// js-yaml resolves an alias to the node it names, at the alias's depth.
		return w.nodeValue(n.Alias, depth)
	case yaml.SequenceNode:
		if err := collectionTag(n, "!!seq"); err != nil {
			return nil, err
		}
		items := make([]any, 0, len(n.Content))
		for _, c := range n.Content {
			v, err := w.nodeValue(c, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, v)
		}
		return items, nil
	case yaml.MappingNode:
		if err := collectionTag(n, "!!map"); err != nil {
			return nil, err
		}
		m := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, err := mappingKey(n.Content[i])
			if err != nil {
				return nil, err
			}
			if _, dup := m[key]; dup {
				return nil, fmt.Errorf("line %d: duplicated mapping key %q", n.Content[i].Line, key)
			}
			v, err := w.nodeValue(n.Content[i+1], depth+1)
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
	switch n.Kind {
	case yaml.MappingNode:
		return "[object Object]", nil
	case yaml.SequenceNode:
		// js-yaml joins the entries of a sequence key with commas, a mapping
		// entry written as [object Object] and a null one as nothing.
		parts := make([]string, len(n.Content))
		for i, c := range n.Content {
			if c.Kind == yaml.AliasNode {
				c = c.Alias
			}
			switch c.Kind {
			case yaml.SequenceNode:
				return "", fmt.Errorf("line %d: nested arrays are not supported inside keys", c.Line)
			case yaml.MappingNode:
				parts[i] = "[object Object]"
			case yaml.ScalarNode:
				v, err := scalarValue(c)
				if err != nil {
					return "", err
				}
				if v != nil {
					parts[i] = scalarText(v)
				}
			default:
				return "", fmt.Errorf("line %d: unsupported YAML node", c.Line)
			}
		}
		return strings.Join(parts, ","), nil
	case yaml.ScalarNode:
		v, err := scalarValue(n)
		if err != nil {
			return "", err
		}
		if v == nil {
			return "null", nil
		}
		return scalarText(v), nil
	default:
		return "", fmt.Errorf("line %d: unsupported YAML node", n.Line)
	}
}

// scalarText is a resolved scalar as JavaScript's String writes it.
func scalarText(v any) string {
	switch v := v.(type) {
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return jsNumber(v)
	default:
		return v.(string)
	}
}

const (
	tagString = "!!str"
	tagInt    = "!!int"
	tagFloat  = "!!float"
	tagBool   = "!!bool"
	tagNull   = "!!null"
)

// collectionTag refuses an explicit tag on a mapping or a sequence other than its
// own, as js-yaml does under CORE_SCHEMA. The non-specific tag "!" was refused
// before (refuseNonSpecificTags).
func collectionTag(n *yaml.Node, own string) error {
	if n.Style&yaml.TaggedStyle == 0 || n.ShortTag() == own {
		return nil
	}
	return fmt.Errorf("line %d: unknown tag %s", n.Line, n.Tag)
}

// scalarValue resolves a scalar as js-yaml does under CORE_SCHEMA. An explicit tag
// wins over the quotes: `!!int "8080"` is the integer 8080, `!!str 123` the string
// "123". The non-specific tag "!" was refused before (refuseNonSpecificTags).
func scalarValue(n *yaml.Node) (any, error) {
	quoted := n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0
	if n.Style&yaml.TaggedStyle != 0 {
		var v any
		var ok bool
		switch n.ShortTag() {
		case tagString:
			return n.Value, nil
		case tagNull:
			// js-yaml takes the empty text as null only when nothing is written.
			ok = isYAMLNull(n.Value) && (n.Value != "" || !quoted)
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
	if quoted {
		return n.Value, nil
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

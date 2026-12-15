// Package ruleprog is the edge-side interpreter for rule programs.
//
// The edge used to evaluate rules with CEL (cel-go), compiled by the Hub.
// That design had two consequences that made it fragile:
//
//  1. The Hub and the Worker each carried their own CEL environment, and they
//     disagreed — eight field/operator pairs meant different things on the two
//     sides, so a rule previewed as no-match on the Hub while it fired on the
//     edge.
//  2. A rule that cel-go refused to compile was skipped silently. 974 of 2,000
//     corpus cases never ran at all.
//
// The replacement is a small interpreter over a JSON-encoded program. The
// program is produced by the control plane's AST compiler, so both sides
// evaluate the *same* structure and the divergence class disappears.
//
// The interpreter has two rules that matter more than its size:
//
//   - A missing or ill-typed environment variable makes its leaf **not match**,
//     never an error. A rule that cannot be evaluated must not fire.
//   - An invalid regular expression does not match, rather than panicking.
//
// This file is the edge counterpart of the TypeScript evaluator in
// rivision_app_vision/src/rules/eval.ts. The two must agree case for case;
// rivision_app_vision/tests/golden.test.ts runs the shared corpus through
// both and compares.
//
// Package ruleprog is deliberately dependency-free: it must build for riscv64
// with nothing but the Go standard library.
package ruleprog

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// EnvType is the declared type of one environment field.
type EnvType string

// The environment field types. A field's type is fixed by the program, not
// by the value that happens to be stored: a numeric comparison on a field
// declared `double` compares as a double even when the stored JSON value was
// an int.
const (
	EnvTypeString EnvType = "string"
	EnvTypeInt    EnvType = "int"
	EnvTypeDouble EnvType = "double"
	EnvTypeBool   EnvType = "bool"
)

// Env is the evaluation environment: field name to value. A field that is
// absent from the map is treated as absent, not as zero.
type Env map[string]any

// Node is one node of a rule program.
//
// The representation is a tagged union encoded as JSON:
//
//	{"op":"eq","args":["confidence",0.9]}
//	{"op":"and","args":[<node>,<node>]}
//
// `args` carries the field name and the literals for leaves, and the
// children for the logical operators. Keeping one shape for both makes the
// decoder trivial and keeps the evaluator's switch exhaustive.
type Node struct {
	Op   string `json:"op"`
	Args []any  `json:"args"`
}

// Program is a compiled rule: the condition tree plus the declared types of
// the environment fields it reads.
type Program struct {
	// Root is the condition tree.
	Root Node `json:"root"`
	// EnvTypes maps a field name to its declared type.
	EnvTypes map[string]EnvType `json:"env_types"`
}

// DecodeProgram parses a JSON-encoded program.
//
// @param data - the JSON bytes.
// @return the parsed program, or an error when the bytes are not a program.
func DecodeProgram(data []byte) (*Program, error) {
	var program Program
	if err := json.Unmarshal(data, &program); err != nil {
		return nil, fmt.Errorf("decode rule program: %w", err)
	}
	return &program, nil
}

// evaluator holds the program while it evaluates, so the type map is
// reachable without threading it through every call.
type evaluator struct {
	program *Program
	env     Env
}

// typedValue is a resolved environment value, tagged with its declared type
// so comparisons can respect that type rather than the Go type of the
// stored value.
type typedValue struct {
	envType EnvType
	value   any
}

// asNumber returns the value as a float64 when it is numeric.
//
// @return the numeric value and whether the value is numeric.
func (t typedValue) asNumber() (float64, bool) {
	switch v := t.value.(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	case int:
		return float64(v), true
	default:
		return 0, false
	}
}

// asString returns the value as a string when it is a string.
//
// @return the string value and whether the value is a string.
func (t typedValue) asString() (string, bool) {
	s, ok := t.value.(string)
	return s, ok
}

// scalarEquals compares a resolved field against a literal, respecting the
// field's declared type.
//
// The retired CEL compilers typed the literal by the *field*, not by the
// stored JSON value: a numeric comparison on `confidence` compared as a
// double even when the stored value was an int.
//
// @param actual - the resolved field value.
// @param expected - the literal from the rule.
// @return whether they are equal.
func scalarEquals(actual typedValue, expected any) bool {
	switch actual.envType {
	case EnvTypeInt, EnvTypeDouble:
		number, ok := ToFloat(expected)
		if !ok {
			return false
		}
		other, ok := actual.asNumber()
		return ok && other == number
	case EnvTypeBool:
		b, ok := expected.(bool)
		if !ok {
			return false
		}
		return actual.value == b
	default:
		// A string field compared against a number or a boolean is compared
		// by its textual form, matching the TypeScript evaluator.
		switch v := expected.(type) {
		case string:
			s, _ := actual.asString()
			return s == v
		case bool:
			s, _ := actual.asString()
			return s == strconv.FormatBool(v)
		case float64:
			s, _ := actual.asString()
			return s == FormatNumber(v)
		case int64:
			s, _ := actual.asString()
			return s == strconv.FormatInt(v, 10)
		default:
			return false
		}
	}
}

// ToFloat converts a literal to a float64 when it is numeric.
//
// @param value - the literal.
// @return the numeric value and whether it was numeric.
func ToFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	case int:
		return float64(v), true
	default:
		return 0, false
	}
}

// FormatNumber renders a number the way the TypeScript evaluator does when
// it compares a string field against a numeric literal.
//
// @param value - the number.
// @return its textual form.
func FormatNumber(value float64) string {
	if value == float64(int64(value)) {
		return strconv.FormatInt(int64(value), 10)
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// nodeArg fetches one argument of a node as a string.
//
// @param node - the node.
// @param index - the argument index.
// @return the string argument, and whether it was present and a string.
func nodeArg(node Node, index int) (string, bool) {
	if index >= len(node.Args) {
		return "", false
	}
	s, ok := node.Args[index].(string)
	return s, ok
}

// literal fetches one argument of a node as a raw literal.
//
// @param node - the node.
// @param index - the argument index.
// @return the literal, and whether it was present.
func literal(node Node, index int) (any, bool) {
	if index >= len(node.Args) {
		return nil, false
	}
	return node.Args[index], true
}

// eval evaluates one node against the environment.
//
// @param node - the node.
// @return whether the node matches.
func (e *evaluator) eval(node Node) bool {
	switch node.Op {
	case "always_false":
		return false
	case "and":
		// Vacuous truth would make an empty rule match everything; the
		// compiler never produces an empty `and`, and this guard keeps that
		// property true even for a hand-built program.
		if len(node.Args) == 0 {
			return false
		}
		for _, child := range node.Args {
			childNode, ok := child.(map[string]any)
			if !ok {
				return false
			}
			encoded, err := json.Marshal(childNode)
			if err != nil {
				return false
			}
			var parsed Node
			if err := json.Unmarshal(encoded, &parsed); err != nil {
				return false
			}
			if !e.eval(parsed) {
				return false
			}
		}
		return true
	case "or":
		if len(node.Args) == 0 {
			return false
		}
		for _, child := range node.Args {
			childNode, ok := child.(map[string]any)
			if !ok {
				continue
			}
			encoded, err := json.Marshal(childNode)
			if err != nil {
				continue
			}
			var parsed Node
			if err := json.Unmarshal(encoded, &parsed); err != nil {
				continue
			}
			if e.eval(parsed) {
				return true
			}
		}
		return false
	case "not":
		if len(node.Args) == 0 {
			return false
		}
		childNode, ok := node.Args[0].(map[string]any)
		if !ok {
			return false
		}
		encoded, err := json.Marshal(childNode)
		if err != nil {
			return false
		}
		var parsed Node
		if err := json.Unmarshal(encoded, &parsed); err != nil {
			return false
		}
		return !e.eval(parsed)
	}

	field, ok := nodeArg(node, 0)
	if !ok {
		return false
	}
	declared, known := e.program.EnvTypes[field]
	if !known {
		return false
	}
	raw, present := e.env[field]
	if !present || raw == nil {
		return false
	}
	actual, ok := e.resolveTyped(field, declared, raw)
	if !ok {
		return false
	}

	switch node.Op {
	case "eq":
		expected, _ := literal(node, 1)
		return scalarEquals(actual, expected)
	case "ne":
		expected, _ := literal(node, 1)
		return !scalarEquals(actual, expected)
	case "gt":
		return e.compareNumbers(actual, node, 1, func(a, b float64) bool { return a > b })
	case "ge":
		return e.compareNumbers(actual, node, 1, func(a, b float64) bool { return a >= b })
	case "lt":
		return e.compareNumbers(actual, node, 1, func(a, b float64) bool { return a < b })
	case "le":
		return e.compareNumbers(actual, node, 1, func(a, b float64) bool { return a <= b })
	case "between":
		if len(node.Args) < 3 {
			return false
		}
		lo, okLo := ToFloat(node.Args[1])
		hi, okHi := ToFloat(node.Args[2])
		if !okLo || !okHi {
			return false
		}
		actualNumber, ok := actual.asNumber()
		if !ok {
			return false
		}
		return actualNumber >= lo && actualNumber <= hi
	case "in":
		for _, entry := range node.Args[1:] {
			if scalarEquals(actual, entry) {
				return true
			}
		}
		return false
	case "nin":
		for _, entry := range node.Args[1:] {
			if scalarEquals(actual, entry) {
				return false
			}
		}
		return true
	case "contains":
		return e.compareStrings(actual, node, 1, strings.Contains)
	case "not_contains":
		return e.compareStrings(actual, node, 1, func(s, sub string) bool { return !strings.Contains(s, sub) })
	case "starts_with":
		return e.compareStrings(actual, node, 1, strings.HasPrefix)
	case "ends_with":
		return e.compareStrings(actual, node, 1, strings.HasSuffix)
	case "regex_match":
		pattern, ok := nodeArg(node, 1)
		if !ok {
			return false
		}
		text, ok := actual.asString()
		if !ok {
			return false
		}
		expression, err := regexp.Compile(pattern)
		if err != nil {
			// An invalid pattern cannot match. The retired cel-go raised a
			// compile error, which the caller turned into "no match".
			return false
		}
		return expression.MatchString(text)
	default:
		return false
	}
}

// resolveTyped converts a raw environment value to its declared type.
//
// @param field - the field name.
// @param declared - the declared type.
// @param raw - the raw value.
// @return the typed value, and whether it was well-typed.
func (e *evaluator) resolveTyped(field string, declared EnvType, raw any) (typedValue, bool) {
	switch declared {
	case EnvTypeString:
		s, ok := raw.(string)
		return typedValue{envType: declared, value: s}, ok
	case EnvTypeInt:
		switch v := raw.(type) {
		case float64:
			return typedValue{envType: declared, value: int64(v)}, true
		case int:
			return typedValue{envType: declared, value: int64(v)}, true
		case int64:
			return typedValue{envType: declared, value: v}, true
		default:
			return typedValue{}, false
		}
	case EnvTypeDouble:
		switch v := raw.(type) {
		case float64:
			return typedValue{envType: declared, value: v}, true
		case int:
			return typedValue{envType: declared, value: float64(v)}, true
		case int64:
			return typedValue{envType: declared, value: float64(v)}, true
		default:
			return typedValue{}, false
		}
	case EnvTypeBool:
		b, ok := raw.(bool)
		return typedValue{envType: declared, value: b}, ok
	default:
		return typedValue{}, false
	}
}

// compareNumbers compares a numeric field against a numeric literal.
//
// @param actual - the resolved field value.
// @param node - the node holding the literal.
// @param index - the literal's argument index.
// @param test - the comparison.
// @return whether the comparison holds.
func (e *evaluator) compareNumbers(actual typedValue, node Node, index int, test func(a, b float64) bool) bool {
	actualNumber, ok := actual.asNumber()
	if !ok {
		return false
	}
	expected, ok := literal(node, index)
	if !ok {
		return false
	}
	expectedNumber, ok := ToFloat(expected)
	if !ok {
		return false
	}
	return test(actualNumber, expectedNumber)
}

// compareStrings compares a string field against a string literal.
//
// @param actual - the resolved field value.
// @param node - the node holding the literal.
// @param index - the literal's argument index.
// @param test - the comparison.
// @return whether the comparison holds.
func (e *evaluator) compareStrings(actual typedValue, node Node, index int, test func(s, sub string) bool) bool {
	text, ok := actual.asString()
	if !ok {
		return false
	}
	sub, ok := nodeArg(node, index)
	if !ok {
		return false
	}
	return test(text, sub)
}

// Evaluate runs a program against an environment.
//
// @param program - the compiled rule.
// @param env - the evaluation environment.
// @return whether the rule matches. A rule that cannot be evaluated does not
//   match; it never reports an error.
func Evaluate(program *Program, env Env) bool {
	if program == nil {
		return false
	}
	e := &evaluator{program: program, env: env}
	return e.eval(program.Root)
}

// Package pyx holds the small Python-compatible helpers the manager needs:
// config files, aria2 replies and API bodies are dynamic JSON/YAML, and the
// behaviour users and clients rely on (what counts as "on", how a number is
// written back as text) was defined by the Python manager this replaces.
package pyx

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// Map is a JSON/YAML object.
type Map = map[string]any

// List is a JSON/YAML array.
type List = []any

// Truthy is Python's bool(): "", 0, empty and nil are false; the string
// "false" is true.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case int:
		return x != 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case []string:
		return len(x) > 0
	}
	return true
}

// Str is Python's str() for JSON-ish values.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return FloatRepr(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return strconv.FormatInt(i, 10)
		}
		f, _ := x.Float64()
		return FloatRepr(f)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// FloatRepr writes a float the way Python's repr() does.
func FloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	abs := math.Abs(f)
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		// Go: 1e+16, 1e-05 -> Python the same, but Go writes 1e-05 as 1e-05 too.
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		digits := strings.TrimLeft(exp[1:], "0")
		if len(digits) < 2 {
			digits = strings.Repeat("0", 2-len(digits)) + digits
		}
		return mant + "e" + string(sign) + digits
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// Stringify is config.stringify: aria2 wants strings, or lists of them.
func Stringify(v any) any {
	switch x := v.(type) {
	case bool:
		if x {
			return "true"
		}
		return "false"
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = Stringify(item)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = item
		}
		return out
	}
	return Str(v)
}

// Float converts a JSON number, a numeric string or a bool; ok is false otherwise.
func Float(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// FloatOr is Float with a default.
func FloatOr(v any, def float64) float64 {
	if f, ok := Float(v); ok {
		return f
	}
	return def
}

// Int is Python's int() on a number or a decimal string (floats truncate).
func Int(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int64(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		f, err := x.Float64()
		return int64(f), err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		s := strings.TrimSpace(strings.ReplaceAll(x, "_", ""))
		i, err := strconv.ParseInt(s, 10, 64)
		return i, err == nil
	}
	return 0, false
}

// IntOr is Int with a default.
func IntOr(v any, def int64) int64 {
	if i, ok := Int(v); ok {
		return i
	}
	return def
}

// DeepCopy copies maps and lists; scalars are shared.
func DeepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = DeepCopy(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = DeepCopy(item)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = item
		}
		return out
	}
	return v
}

// CopyMap is DeepCopy for a map.
func CopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return DeepCopy(m).(map[string]any)
}

// DeepMerge is config.deep_merge: over merged into a copy of base.
func DeepMerge(base, over map[string]any) map[string]any {
	out := CopyMap(base)
	for k, v := range over {
		if vm, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = DeepMerge(bm, vm)
				continue
			}
		}
		out[k] = DeepCopy(v)
	}
	return out
}

// Get walks a dotted path through nested maps.
func Get(m map[string]any, dotted string) (any, bool) {
	var node any = m
	for _, part := range strings.Split(dotted, ".") {
		mm, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		node, ok = mm[part]
		if !ok {
			return nil, false
		}
	}
	return node, true
}

// M returns v as a map, or an empty one.
func M(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// L returns v as a list, or nil.
func L(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out
	}
	return nil
}

// S returns v as a string if it is one, else "".
func S(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// StrOr is Str(v) unless v is nil/absent, then def.
func StrOr(v any, def string) string {
	if v == nil {
		return def
	}
	return Str(v)
}

// SortedKeys of a map.
func SortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Normalize turns json.Number and int values into float64/int64 the same
// way encoding/json would decode them into any, so values compare equal
// whatever they were parsed from.
func Normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			x[k] = Normalize(item)
		}
		return x
	case []any:
		for i, item := range x {
			x[i] = Normalize(item)
		}
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return v
}

// Round is Python's round() to n digits (banker's rounding at .5 exactly).
func Round(f float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.RoundToEven(f*p) / p
}

// RoundInt is Python's round(x) -> int.
func RoundInt(f float64) int64 {
	return int64(math.RoundToEven(f))
}

// CopyShallow is dict(m).
func CopyShallow(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Loads is json.loads: integers come back int64, other numbers float64.
func Loads(raw []byte) (any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("Extra data")
	}
	return Plain(v), nil
}

// Plain turns json.Number into int64 (integral literal) or float64.
func Plain(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, item := range x {
			x[k] = Plain(item)
		}
	case []any:
		for i, item := range x {
			x[i] = Plain(item)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

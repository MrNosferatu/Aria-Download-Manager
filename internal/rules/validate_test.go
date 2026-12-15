package rules

import (
	"strings"
	"testing"
)

func with(base map[string]any, k string, v any) map[string]any {
	out := map[string]any{}
	for key, val := range base {
		out[key] = val
	}
	out[k] = v
	return out
}

func has(problems []string, part string) bool {
	for _, p := range problems {
		if strings.Contains(p, part) {
			return true
		}
	}
	return false
}

func TestValidate(t *testing.T) {
	when := map[string]any{"speed_below": int64(100), "for_seconds": int64(3)}
	good := map[string]any{"name": "r", "when": when, "action": "pause_resume"}
	if p := Validate(good); len(p) != 0 {
		t.Errorf("valid rule passes: %v", p)
	}
	if !has(Validate(with(good, "action", "explode")), "unknown action") {
		t.Error("unknown action rejected")
	}
	if !has(Validate(with(good, "name", "")), "name") {
		t.Error("nameless rule rejected")
	}
	if !has(Validate(with(good, "when", map[string]any{})), "at least one") {
		t.Error("condition-less rule rejected")
	}
	if !has(Validate(with(good, "action", "set_option")), "set_option") {
		t.Error("set_option without options rejected")
	}
	if !has(Validate(with(good, "when", with(when, "name_matches", "("))), "regex") {
		t.Error("bad regex rejected")
	}
}

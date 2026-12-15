// Package web is a small request router with FastAPI's answers: the
// manager's clients read {"detail": ...} for 404/405/422 and HTTPException,
// and {"ok": false, "error": ...} from the handlers themselves.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// Request is one call.
type Request struct {
	Method string
	Path   string
	Params map[string]string
	Query  url.Values
	Raw    []byte // JSON body, or nil
}

// Handler answers a request: a value to send with 200, or an error.
type Handler func(ctx context.Context, r *Request) (any, error)

// HTTPError is FastAPI's HTTPException: {"detail": Detail}.
type HTTPError struct {
	Status int
	Detail any
}

func (e *HTTPError) Error() string { return fmt.Sprint(e.Detail) }

// Errorf makes an HTTPError with a string detail.
func Errorf(status int, format string, args ...any) *HTTPError {
	return &HTTPError{Status: status, Detail: fmt.Sprintf(format, args...)}
}

// Reply is a full response with its own status (JSONResponse).
type Reply struct {
	Status int
	Body   any
}

func (r *Reply) Error() string { return fmt.Sprintf("HTTP %d", r.Status) }

// Fail is JSONResponse(status, {"ok": false, "error": msg}).
func Fail(status int, msg string) *Reply {
	return &Reply{Status: status, Body: map[string]any{"ok": false, "error": msg}}
}

// Status returns a value with a non-200 status.
func Status(status int, body any) *Reply { return &Reply{Status: status, Body: body} }

type route struct {
	method string
	parts  []string // literal, "{name}" or "{name:path}"
	h      Handler
}

// Router matches method + path.
type Router struct {
	routes []route
	// MapError turns a handler's error into a reply (exception handlers).
	// Return ok=false to fall back to 500.
	MapError func(err error) (status int, body any, ok bool)
}

// Handle registers a route; path params are {name} or {name:path}.
func (rt *Router) Handle(method, pattern string, h Handler) {
	rt.routes = append(rt.routes, route{method: method, parts: strings.Split(strings.Trim(pattern, "/"), "/"), h: h})
}

// GET, POST, DELETE shorthands.
func (rt *Router) GET(p string, h Handler)    { rt.Handle("GET", p, h) }
func (rt *Router) POST(p string, h Handler)   { rt.Handle("POST", p, h) }
func (rt *Router) DELETE(p string, h Handler) { rt.Handle("DELETE", p, h) }

func match(parts, segs []string) (map[string]string, bool) {
	params := map[string]string{}
	for i, p := range parts {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, ":path}") {
			if i >= len(segs) {
				return nil, false
			}
			params[p[1:len(p)-6]] = strings.Join(segs[i:], "/")
			return params, true
		}
		if i >= len(segs) {
			return nil, false
		}
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			if segs[i] == "" {
				return nil, false
			}
			params[p[1:len(p)-1]] = segs[i]
			continue
		}
		if p != segs[i] {
			return nil, false
		}
	}
	if len(parts) != len(segs) {
		return nil, false
	}
	return params, true
}

// Serve runs one request: (status, body).
func (rt *Router) Serve(ctx context.Context, method, path string, body []byte) (status int, out any) {
	rawPath, query, _ := strings.Cut(path, "?")
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		decoded = rawPath
	}
	segs := strings.Split(strings.Trim(decoded, "/"), "/")
	method = strings.ToUpper(method)
	var found *route
	var params map[string]string
	methodMismatch := false
	for i := range rt.routes {
		r := &rt.routes[i]
		p, ok := match(r.parts, segs)
		if !ok {
			continue
		}
		if r.method != method {
			methodMismatch = true
			continue
		}
		found, params = r, p
		break
	}
	if found == nil {
		if methodMismatch {
			return 405, map[string]any{"detail": "Method Not Allowed"}
		}
		return 404, map[string]any{"detail": "Not Found"}
	}
	q, _ := url.ParseQuery(query)
	req := &Request{Method: method, Path: decoded, Params: params, Query: q, Raw: body}
	defer func() {
		if r := recover(); r != nil {
			status, out = 500, map[string]any{"ok": false, "error": fmt.Sprintf("internal error: %v", r)}
		}
	}()
	value, err := found.h(ctx, req)
	if err != nil {
		return rt.errorReply(err)
	}
	if r, ok := value.(*Reply); ok {
		return r.Status, r.Body
	}
	return 200, value
}

func (rt *Router) errorReply(err error) (int, any) {
	switch e := err.(type) {
	case *HTTPError:
		return e.Status, map[string]any{"detail": e.Detail}
	case *Reply:
		return e.Status, e.Body
	case *ValidationError:
		return 422, map[string]any{"detail": e.Items}
	}
	if rt.MapError != nil {
		if status, body, ok := rt.MapError(err); ok {
			return status, body
		}
	}
	return 500, map[string]any{"ok": false, "error": "internal error: " + err.Error()}
}

// ---- validation (pydantic v2's lax mode) --------------------------------

// ValidationError is a 422 with pydantic's error list.
type ValidationError struct{ Items []any }

func (e *ValidationError) Error() string { return "validation error" }

func verr(typ string, loc []any, msg string, input any) map[string]any {
	return map[string]any{"type": typ, "loc": loc, "msg": msg, "input": input}
}

// Body reads a JSON object body field by field, collecting 422 errors.
type Body struct {
	data  map[string]any
	raw   any
	errs  []any
	where string
}

// ParseBody decodes the request body as a model's input.
func ParseBody(r *Request) *Body {
	b := &Body{where: "body"}
	if len(bytes.TrimSpace(r.Raw)) == 0 {
		b.errs = append(b.errs, verr("missing", []any{"body"}, "Field required", nil))
		b.data = map[string]any{}
		return b
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(r.Raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		b.errs = append(b.errs, map[string]any{"type": "json_invalid", "loc": []any{"body", 0},
			"msg": "JSON decode error", "input": map[string]any{}, "ctx": map[string]any{"error": err.Error()}})
		b.data = map[string]any{}
		return b
	}
	v = Plain(v)
	b.raw = v
	m, ok := v.(map[string]any)
	if !ok {
		if v == nil {
			b.errs = append(b.errs, verr("missing", []any{"body"}, "Field required", nil))
		} else {
			b.errs = append(b.errs, verr("model_attributes_type", []any{"body"},
				"Input should be a valid dictionary or object to extract fields from", v))
		}
		m = map[string]any{}
	}
	b.data = m
	return b
}

// Plain turns json.Number into int64 (integral) or float64.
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

// Err returns the collected validation errors, if any.
func (b *Body) Err() error {
	if len(b.errs) == 0 {
		return nil
	}
	return &ValidationError{Items: b.errs}
}

// Raw is the whole decoded body.
func (b *Body) Raw() map[string]any { return b.data }

// Has reports whether the field was sent (even as null).
func (b *Body) Has(name string) bool { _, ok := b.data[name]; return ok }

func (b *Body) fail(typ, name, msg string, input any) {
	b.errs = append(b.errs, verr(typ, []any{b.where, name}, msg, input))
}

func (b *Body) failAt(typ string, loc []any, msg string, input any) {
	b.errs = append(b.errs, verr(typ, append([]any{b.where}, loc...), msg, input))
}

func (b *Body) missing(name string) {
	b.errs = append(b.errs, verr("missing", []any{b.where, name}, "Field required", b.raw))
}

// Str is a required str field.
func (b *Body) Str(name string) string {
	v, ok := b.data[name]
	if !ok {
		b.missing(name)
		return ""
	}
	s, ok := v.(string)
	if !ok {
		b.fail("string_type", name, "Input should be a valid string", v)
	}
	return s
}

// StrOr is a str field with a default.
func (b *Body) StrOr(name, def string) string {
	v, ok := b.data[name]
	if !ok {
		return def
	}
	s, ok := v.(string)
	if !ok {
		b.fail("string_type", name, "Input should be a valid string", v)
		return def
	}
	return s
}

// OptStr is `str | None = None`: nil when absent or null.
func (b *Body) OptStr(name string) *string {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		b.fail("string_type", name, "Input should be a valid string", v)
		return nil
	}
	return &s
}

// toBool is pydantic's lax bool.
func toBool(v any) (bool, string) {
	switch x := v.(type) {
	case bool:
		return x, ""
	case int64:
		if x == 0 || x == 1 {
			return x == 1, ""
		}
		return false, "bool_parsing"
	case float64:
		if x == 0 || x == 1 {
			return x == 1, ""
		}
		return false, "bool_parsing"
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "0", "off", "f", "false", "n", "no":
			return false, ""
		case "1", "on", "t", "true", "y", "yes":
			return true, ""
		}
		return false, "bool_parsing"
	}
	return false, "bool_type"
}

func (b *Body) boolErr(kind, name string, v any) {
	if kind == "bool_parsing" {
		b.fail(kind, name, "Input should be a valid boolean, unable to interpret input", v)
	} else {
		b.fail(kind, name, "Input should be a valid boolean", v)
	}
}

// Bool is a bool field with a default.
func (b *Body) Bool(name string, def bool) bool {
	v, ok := b.data[name]
	if !ok {
		return def
	}
	out, kind := toBool(v)
	if kind != "" {
		b.boolErr(kind, name, v)
		return def
	}
	return out
}

// ReqBool is a required bool.
func (b *Body) ReqBool(name string) bool {
	if _, ok := b.data[name]; !ok {
		b.missing(name)
		return false
	}
	return b.Bool(name, false)
}

// OptBool is `bool | None = None`.
func (b *Body) OptBool(name string) *bool {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	out, kind := toBool(v)
	if kind != "" {
		b.boolErr(kind, name, v)
		return nil
	}
	return &out
}

// toInt is pydantic's lax int.
func toInt(v any) (int64, string) {
	switch x := v.(type) {
	case int64:
		return x, ""
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return 0, "int_from_float"
		}
		return int64(x), ""
	case bool:
		if x {
			return 1, ""
		}
		return 0, ""
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, ""
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f == math.Trunc(f) {
			return int64(f), ""
		}
		return 0, "int_parsing"
	}
	return 0, "int_type"
}

func intMsg(kind string) string {
	switch kind {
	case "int_from_float":
		return "Input should be a valid integer, got a number with a fractional part"
	case "int_parsing":
		return "Input should be a valid integer, unable to parse string as an integer"
	}
	return "Input should be a valid integer"
}

// Int is an int field with a default.
func (b *Body) Int(name string, def int64) int64 {
	v, ok := b.data[name]
	if !ok {
		return def
	}
	n, kind := toInt(v)
	if kind != "" {
		b.fail(kind, name, intMsg(kind), v)
		return def
	}
	return n
}

// ReqInt is a required int.
func (b *Body) ReqInt(name string) int64 {
	if _, ok := b.data[name]; !ok {
		b.missing(name)
		return 0
	}
	return b.Int(name, 0)
}

// OptInt is `int | None = None`.
func (b *Body) OptInt(name string) *int64 {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	n, kind := toInt(v)
	if kind != "" {
		b.fail(kind, name, intMsg(kind), v)
		return nil
	}
	return &n
}

// StrList is `list[str] = []` (required=true: no default).
func (b *Body) StrList(name string, required bool) []string {
	v, ok := b.data[name]
	if !ok {
		if required {
			b.missing(name)
		}
		return []string{}
	}
	l, ok := v.([]any)
	if !ok {
		b.fail("list_type", name, "Input should be a valid list", v)
		return []string{}
	}
	out := make([]string, 0, len(l))
	for i, item := range l {
		s, ok := item.(string)
		if !ok {
			b.failAt("string_type", []any{name, i}, "Input should be a valid string", item)
			continue
		}
		out = append(out, s)
	}
	return out
}

// OptStrList is `list[str] | None = None`.
func (b *Body) OptStrList(name string) []string {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	return b.StrList(name, false)
}

// IntList is `list[int]`.
func (b *Body) IntList(name string, required bool) []int64 {
	v, ok := b.data[name]
	if !ok {
		if required {
			b.missing(name)
		}
		return []int64{}
	}
	l, ok := v.([]any)
	if !ok {
		b.fail("list_type", name, "Input should be a valid list", v)
		return []int64{}
	}
	out := make([]int64, 0, len(l))
	for i, item := range l {
		n, kind := toInt(item)
		if kind != "" {
			b.failAt(kind, []any{name, i}, intMsg(kind), item)
			continue
		}
		out = append(out, n)
	}
	return out
}

// Dict is `dict[str, Any] = {}` (required=true: no default).
func (b *Body) Dict(name string, required bool) map[string]any {
	v, ok := b.data[name]
	if !ok {
		if required {
			b.missing(name)
		}
		return map[string]any{}
	}
	m, ok := v.(map[string]any)
	if !ok {
		b.fail("dict_type", name, "Input should be a valid dictionary", v)
		return map[string]any{}
	}
	return m
}

// OptDict is `dict | None = None`: nil when absent or null.
func (b *Body) OptDict(name string) map[string]any {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	return b.Dict(name, false)
}

// StrDict is `dict[str, str]`.
func (b *Body) StrDict(name string, required bool) map[string]string {
	m := b.Dict(name, required)
	out := map[string]string{}
	for k, v := range m {
		s, ok := v.(string)
		if !ok {
			b.failAt("string_type", []any{name, k}, "Input should be a valid string", v)
			continue
		}
		out[k] = s
	}
	return out
}

// IntDict is `dict[str, int]`.
func (b *Body) IntDict(name string, required bool) map[string]int64 {
	m := b.Dict(name, required)
	out := map[string]int64{}
	for k, v := range m {
		n, kind := toInt(v)
		if kind != "" {
			b.failAt(kind, []any{name, k}, intMsg(kind), v)
			continue
		}
		out[k] = n
	}
	return out
}

// Any is the raw field value.
func (b *Body) Any(name string) any { return b.data[name] }

// ---- query parameters -----------------------------------------------------

// Query reads query parameters the way FastAPI does.
type Query struct {
	q    url.Values
	errs []any
}

// ParseQuery wraps the request's query.
func ParseQuery(r *Request) *Query { return &Query{q: r.Query} }

// Err is the collected 422.
func (q *Query) Err() error {
	if len(q.errs) == 0 {
		return nil
	}
	return &ValidationError{Items: q.errs}
}

// Str with a default.
func (q *Query) Str(name, def string) string {
	if !q.q.Has(name) {
		return def
	}
	return q.q.Get(name)
}

// OptStr is `str | None = None`.
func (q *Query) OptStr(name string) *string {
	if !q.q.Has(name) {
		return nil
	}
	s := q.q.Get(name)
	return &s
}

// Int with a default.
func (q *Query) Int(name string, def int64) int64 {
	if !q.q.Has(name) {
		return def
	}
	v := q.q.Get(name)
	n, kind := toInt(v)
	if kind != "" {
		q.errs = append(q.errs, verr(kind, []any{"query", name}, intMsg(kind), v))
		return def
	}
	return n
}

// Bool with a default.
func (q *Query) Bool(name string, def bool) bool {
	if !q.q.Has(name) {
		return def
	}
	v := q.q.Get(name)
	out, kind := toBool(v)
	if kind != "" {
		q.errs = append(q.errs, verr("bool_parsing", []any{"query", name},
			"Input should be a valid boolean, unable to interpret input", v))
		return def
	}
	return out
}

// OptDictList is `list[dict[str, Any]] | None = None`: nil when absent or null.
func (b *Body) OptDictList(name string) []map[string]any {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	l, ok := v.([]any)
	if !ok {
		b.fail("list_type", name, "Input should be a valid list", v)
		return nil
	}
	out := make([]map[string]any, 0, len(l))
	for i, item := range l {
		m, ok := item.(map[string]any)
		if !ok {
			b.failAt("dict_type", []any{name, i}, "Input should be a valid dictionary", item)
			continue
		}
		out = append(out, m)
	}
	return out
}

// OptStrListDict is `dict[str, list[str]] | None = None`: nil when absent or null.
func (b *Body) OptStrListDict(name string) map[string][]string {
	v, ok := b.data[name]
	if !ok || v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		b.fail("dict_type", name, "Input should be a valid dictionary", v)
		return nil
	}
	out := map[string][]string{}
	for k, item := range m {
		l, ok := item.([]any)
		if !ok {
			b.failAt("list_type", []any{name, k}, "Input should be a valid list", item)
			continue
		}
		strs := make([]string, 0, len(l))
		for i, s := range l {
			str, ok := s.(string)
			if !ok {
				b.failAt("string_type", []any{name, k, i}, "Input should be a valid string", s)
				continue
			}
			strs = append(strs, str)
		}
		out[k] = strs
	}
	return out
}

// ParseOptionalBody is ParseBody for `Body(default=None, embed=True)` fields:
// no body (or null) is no error.
func ParseOptionalBody(r *Request) *Body {
	t := bytes.TrimSpace(r.Raw)
	if len(t) == 0 || string(t) == "null" {
		return &Body{where: "body", data: map[string]any{}}
	}
	return ParseBody(r)
}

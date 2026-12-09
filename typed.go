package rsckit

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schema is a JSON Schema, the subset the build turns into TypeScript.
type Schema = map[string]any

// Signature is what a typed function takes and returns, as the build reads it
// from rsc-host.json: one schema per positional parameter, in order, and the
// result's.
type Signature struct {
	// Params are the parameters after the context, in order.
	Params []Schema `json:"params"`
	// Optional is how many trailing parameters may be left out: a trailing
	// pointer is nil when the caller passed nothing for it.
	Optional int `json:"optional,omitempty"`
	// Rest is the element schema of a variadic final parameter.
	Rest Schema `json:"rest,omitempty"`
	// Result is what the function returns; absent when it returns only an
	// error.
	Result Schema `json:"result,omitempty"`
}

var (
	contextType = reflect.TypeFor[context.Context]()
	errorType   = reflect.TypeFor[error]()
	timeType    = reflect.TypeFor[time.Time]()
	rawType     = reflect.TypeFor[json.RawMessage]()
	marshaler   = reflect.TypeFor[json.Marshaler]()
	textMarsh   = reflect.TypeFor[encoding.TextMarshaler]()
	describer   = reflect.TypeFor[interface{ JSONSchema() Schema }]()
)

// Handle registers an ordinary Go function under name, typed.
//
//	reg.Handle("Orders.recent", func(ctx context.Context, limit int) ([]Order, error) { … })
//	reg.Handle("Orders.find", func(id int, opts *FindOptions) (Order, error) { … })
//
// Any number of parameters, of any type JSON can carry, bound from rpc()'s
// arguments in order. A leading context.Context is the call's. It returns a
// value and an error, only an error, or only a value. A trailing pointer
// parameter may be left out by the caller and is nil; a variadic one takes
// the rest.
//
// The parameter and result types are written to rsc-host.json, so the app's
// rpc('Orders.recent', 5) is typed as returning Order[] and rejects a string.
// A type with its own MarshalJSON is unknown there unless it has a
// JSONSchema() Schema method, which is then its schema.
// It panics on a value that is not such a function, at startup, where the
// mistake is.
func (r *Registry) Handle(name string, fn any) {
	call, sig := typedFunc(name, fn, r.defs())
	r.Register(name, call)

	r.mu.Lock()
	r.sigs[name] = sig
	if form := formType(reflect.TypeOf(fn)); form != nil {
		r.forms[name] = form
	}
	r.mu.Unlock()
}

// HandleAction is Handle for a server action: "Orders.create" is create in
// the app's server-actions/orders. A form posting to it sends its fields as
// the first parameter.
//
// The standing is who may call it, and it is not optional - an action is a
// public endpoint, reachable without the page that shows its button:
//
//	reg.HandleAction("Orders.create", create, rsckit.Guarded(requireUser))
//	reg.HandleAction("Newsletter.join", join, rsckit.Public)
//
// A guarded action's guards run before its arguments are bound.
func (r *Registry) HandleAction(name string, fn any, standing Standing) {
	call, sig := typedFunc(name, fn, r.defs())
	r.registerAction(name, call, standing)

	r.mu.Lock()
	r.sigs[name] = sig
	if form := formType(reflect.TypeOf(fn)); form != nil {
		r.forms[name] = form
	}
	r.mu.Unlock()
}

func (r *Registry) defs() *defs {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.typeDefs == nil {
		r.typeDefs = &defs{byType: map[reflect.Type]string{}, schemas: map[string]Schema{}}
	}

	return r.typeDefs
}

func typedFunc(name string, fn any, d *defs) (Func, Signature) {
	v := reflect.ValueOf(fn)
	t := v.Type()

	if t.Kind() != reflect.Func {
		panic(fmt.Sprintf("rsckit: %q is a %s, not a function", name, t))
	}

	first := 0
	if t.NumIn() > 0 && t.In(0) == contextType {
		first = 1
	}

	var result reflect.Type

	switch {
	case t.NumOut() == 2 && t.Out(1) == errorType:
		result = t.Out(0)
	case t.NumOut() == 1 && t.Out(0) == errorType:
	case t.NumOut() == 1:
		result = t.Out(0)
	case t.NumOut() == 0:
	default:
		panic(fmt.Sprintf("rsckit: %q returns %d values; return a value and an error, or one of them", name, t.NumOut()))
	}

	params := make([]reflect.Type, 0, t.NumIn()-first)
	for i := first; i < t.NumIn(); i++ {
		params = append(params, t.In(i))
	}

	sig := Signature{Params: []Schema{}}
	fixed := params

	if t.IsVariadic() {
		fixed = params[:len(params)-1]
		sig.Rest = d.of(params[len(params)-1].Elem())
	}

	for _, p := range fixed {
		sig.Params = append(sig.Params, d.of(p))
	}

	for i := len(fixed) - 1; i >= 0 && fixed[i].Kind() == reflect.Pointer; i-- {
		sig.Optional++
	}

	if result != nil {
		sig.Result = d.of(result)
	}

	call := func(ctx context.Context, args Args) (any, error) {
		in := make([]reflect.Value, 0, t.NumIn())

		if first == 1 {
			in = append(in, reflect.ValueOf(ctx))
		}

		required := len(fixed) - sig.Optional

		if len(args) < required {
			return nil, fmt.Errorf("host call %q wants %d argument(s), got %d", name, required, len(args))
		}

		for i, p := range fixed {
			target := reflect.New(p)

			if i < len(args) {
				if err := json.Unmarshal(args[i], target.Interface()); err != nil {
					return nil, fmt.Errorf("argument %d: %w", i, err)
				}
			}

			in = append(in, target.Elem())
		}

		if t.IsVariadic() {
			elem := params[len(params)-1].Elem()

			for i := len(fixed); i < len(args); i++ {
				target := reflect.New(elem)

				if err := json.Unmarshal(args[i], target.Interface()); err != nil {
					return nil, fmt.Errorf("argument %d: %w", i, err)
				}

				in = append(in, target.Elem())
			}
		}

		out := v.Call(in)

		switch {
		case t.NumOut() == 2:
			err, _ := out[1].Interface().(error)

			return emptyNotNil(out[0]).Interface(), err
		case t.NumOut() == 1 && t.Out(0) == errorType:
			err, _ := out[0].Interface().(error)

			return nil, err
		case t.NumOut() == 1:
			return emptyNotNil(out[0]).Interface(), nil
		default:
			return nil, nil
		}
	}

	return call, sig
}

// defs names the struct types a registry's signatures refer to, once each,
// so the build writes one interface per Go type rather than repeating it
// wherever it appears - and a type that refers to itself terminates.
type defs struct {
	byType  map[reflect.Type]string
	schemas map[string]Schema
}

func (d *defs) of(t reflect.Type) Schema {
	// A pointer is its element or null, decided before asking what the type
	// marshals as: *time.Time has time.Time's MarshalJSON too, and was read
	// as a type whose shape is its own - unknown, where it is a string or null.
	if t.Kind() == reflect.Pointer {
		return Schema{"anyOf": []any{d.of(t.Elem()), Schema{"type": "null"}}}
	}

	// A type that says what it writes is taken at its word, before anything
	// else is asked of it - its MarshalJSON included, which says nothing.
	if t.Implements(describer) || reflect.PointerTo(t).Implements(describer) {
		return reflect.New(t).Interface().(interface{ JSONSchema() Schema }).JSONSchema()
	}

	if t == timeType {
		return Schema{"type": "string", "format": "date-time"}
	}

	if t == rawType {
		return Schema{}
	}

	// A type that writes its own JSON says nothing about its shape, unless
	// it has a JSONSchema method.
	if t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
		return Schema{}
	}

	if t.Implements(textMarsh) || reflect.PointerTo(t).Implements(textMarsh) {
		return Schema{"type": "string"}
	}

	switch t.Kind() {
	case reflect.Bool:
		return Schema{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return Schema{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return Schema{"type": "number"}
	case reflect.String:
		return Schema{"type": "string"}
	case reflect.Slice, reflect.Array:
		// []byte is base64 text on the wire.
		if t.Elem().Kind() == reflect.Uint8 {
			return Schema{"type": "string"}
		}

		return Schema{"type": "array", "items": d.of(t.Elem())}
	case reflect.Map:
		return Schema{"type": "object", "additionalProperties": d.of(t.Elem())}
	case reflect.Struct:
		return d.object(t)
	default:
		// any, an interface, a channel: whatever arrives.
		return Schema{}
	}
}

func (d *defs) object(t reflect.Type) Schema {
	if t.Name() == "" {
		return d.fields(t)
	}

	if name, ok := d.byType[t]; ok {
		return Schema{"$ref": "#/defs/" + name}
	}

	name := t.Name()

	// Two packages' Order are two types: the second is qualified.
	if _, taken := d.schemas[name]; taken {
		name = exported(pathTail(t.PkgPath())) + name
	}

	d.byType[t] = name
	d.schemas[name] = Schema{}
	d.schemas[name] = d.fields(t)

	return Schema{"$ref": "#/defs/" + name}
}

func (d *defs) fields(t reflect.Type) Schema {
	properties := Schema{}
	required := []string{}
	order := []string{}
	// Go's field names, which validate's cross-field rules say, to the json
	// names a form knows the fields by.
	jsonNames := map[string]string{}
	conditions := map[string]string{}

	for _, f := range reflect.VisibleFields(t) {
		if !f.IsExported() || f.Anonymous && f.Type.Kind() == reflect.Struct && f.Tag.Get("json") == "" {
			continue
		}

		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}

		name, opts, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}

		schema := d.of(f.Type)
		if strings.Contains(opts, "string") {
			schema = Schema{"type": "string"}
		}

		rules := validateRules(f.Tag.Get("validate"))
		hint(schema, rules)
		properties[name] = schema
		order = append(order, name)
		jsonNames[f.Name] = name

		for _, rule := range rules {
			if value, ok := strings.CutPrefix(rule, "required_if="); ok {
				conditions[name] = value
			}
		}

		optional := strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero")
		if slices.Contains(rules, "omitempty") {
			optional = true
		} else if slices.Contains(rules, "required") {
			optional = false
		}

		if !optional {
			required = append(required, name)
		}
	}

	// required_if=Topic sales: the field is asked only while Topic is sales,
	// and required then - so a form shows it then. Only one field and one
	// value: several pairs must all hold, which a form cannot say as one.
	for name, condition := range conditions {
		pair := strings.Fields(condition)
		when, known := jsonNames[pairField(pair)]

		if len(pair) == 2 && known {
			properties[name].(Schema)["x-visible"] = Schema{"when": when, "is": []any{pair[1]}, "required": true}
		}
	}

	sort.Strings(required)

	// A Schema is a map, which JSON writes sorted, and a form is drawn in the
	// order the struct declares.
	out := Schema{"type": "object", "properties": properties, "x-order": order}
	if len(required) > 0 {
		out["required"] = required
	}

	return out
}

// validateRules is a field's validate tag, up to where it stops describing the
// field: dive's rules are about its elements. A rule with alternatives (a|b)
// says neither for certain, so it is left out.
func validateRules(tag string) []string {
	var rules []string

	for _, rule := range strings.Split(tag, ",") {
		if rule == "dive" {
			break
		}

		if rule != "" && !strings.Contains(rule, "|") {
			rules = append(rules, rule)
		}
	}

	return rules
}

// hint adds what a form can tell a visitor before it is sent, read from the
// validate tag go-playground/validator made the convention. It is a
// description and nothing more: this package does not depend on a validator
// or run one, so the function still checks what it was sent.
func hint(schema Schema, rules []string) {
	if options, ok := schema["anyOf"].([]any); ok && len(options) > 0 {
		if inner, ok := options[0].(Schema); ok {
			hint(inner, rules)
		}

		return
	}

	kind, _ := schema["type"].(string)
	number := kind == "integer" || kind == "number"

	if !number && kind != "string" {
		return
	}

	low, high := "minLength", "maxLength"
	if number {
		low, high = "minimum", "maximum"
	}

	for _, rule := range rules {
		name, value, _ := strings.Cut(rule, "=")

		switch name {
		case "min", "gte":
			setLimit(schema, value, low)
		case "max", "lte":
			setLimit(schema, value, high)
		case "len", "eq":
			if name == "len" || number {
				setLimit(schema, value, low, high)
			}
		case "oneof":
			setEnum(schema, value, number)
		case "email":
			schema["format"] = "email"
		case "url", "http_url", "uri":
			schema["format"] = "uri"
		case "datetime":
			if value == time.DateOnly {
				schema["format"] = "date"
			}
		}
	}
}

func setLimit(schema Schema, value string, keys ...string) {
	limit, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return
	}

	for _, key := range keys {
		schema[key] = limit
	}
}

func pairField(pair []string) string {
	if len(pair) == 0 {
		return ""
	}

	return pair[0]
}

// oneofValue is a word, or several in single quotes, as validator reads them.
var oneofValue = regexp.MustCompile(`'[^']*'|\S+`)

func setEnum(schema Schema, value string, number bool) {
	options := []any{}

	for _, option := range oneofValue.FindAllString(value, -1) {
		option = strings.Trim(option, "'")

		if !number {
			options = append(options, option)

			continue
		}

		n, err := strconv.ParseFloat(option, 64)
		if err != nil {
			return
		}

		options = append(options, n)
	}

	if len(options) > 0 {
		schema["enum"] = options
	}
}

func pathTail(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}

	return path
}

func exported(s string) string {
	if s == "" {
		return s
	}

	return strings.ToUpper(s[:1]) + s[1:]
}

// emptyNotNil returns v with every nil slice made empty and every nil map
// made an empty map, at any depth.
//
// encoding/json writes a nil slice as null, and Go code returns one for "no
// rows" all the time - var out []Order, append nothing, return it. The
// schema says array, the TypeScript says Order[], and the page's .map threw
// on null. So a typed function's result keeps the promise its type makes.
// A nil pointer is left nil: it is typed as T | null.
//
// The value is copied, never changed in place, and only where something was
// nil; a pointer seen twice is not followed twice, so a cycle ends.
func emptyNotNil(v reflect.Value) reflect.Value {
	return fillEmpty(v, map[uintptr]bool{})
}

func fillEmpty(v reflect.Value, seen map[uintptr]bool) reflect.Value {
	switch v.Kind() {
	case reflect.Slice:
		if v.IsNil() {
			return reflect.MakeSlice(v.Type(), 0, 0)
		}

		if v.Type().Elem().Kind() == reflect.Uint8 {
			return v
		}

		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(fillEmpty(v.Index(i), seen))
		}

		return out
	case reflect.Map:
		if v.IsNil() {
			return reflect.MakeMap(v.Type())
		}

		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for _, key := range v.MapKeys() {
			out.SetMapIndex(key, fillEmpty(v.MapIndex(key), seen))
		}

		return out
	case reflect.Pointer:
		if v.IsNil() || seen[v.Pointer()] {
			return v
		}

		seen[v.Pointer()] = true

		out := reflect.New(v.Type().Elem())
		out.Elem().Set(fillEmpty(v.Elem(), seen))

		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)

		for i := 0; i < v.NumField(); i++ {
			if field := out.Field(i); field.CanSet() {
				field.Set(fillEmpty(v.Field(i), seen))
			}
		}

		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}

		inner := fillEmpty(v.Elem(), seen)
		out := reflect.New(v.Type()).Elem()
		out.Set(inner)

		return out
	default:
		return v
	}
}

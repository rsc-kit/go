package rsckit

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Messages are what a form says when a field fails in the browser, by field
// and JSON Schema keyword - the words your function's ValidationError uses:
//
//	rsckit.Messages{"email": {"required": "Tell us your email.", "format": "That is not an email address."}}
//
// A field is its json path joined with dots. A keyword without one gets a
// short English default.
type Messages map[string]map[string]string

// FormSchema is a function's input as the browser checks it - rsc-host.json's
// "schemas".
type FormSchema struct {
	Schema   Schema   `json:"schema"`
	Messages Messages `json:"messages,omitempty"`
}

// CheckInBrowser has a form check the named function's input in the browser,
// on blur and on submit, before anything is sent - from the validate tags on
// the struct it fills:
//
//	reg.HandleAction("Signup.store", store, rsckit.Public)
//	reg.CheckInBrowser("Signup.store", rsckit.Messages{"email": {"required": "Tell us your email."}})
//
// Only what the browser can decide the way go-playground/validator would is
// carried over: required, min, max, len, gte, lte, gt, lt, oneof, email, url,
// http_url and datetime=2006-01-02. Anything else, and every dive, is left to
// the function, which still validates every call - a browser that refused
// what the server accepts would be a form that cannot be sent.
//
// It panics, at startup, on a name not registered yet or a function that
// takes no struct.
func (r *Registry) CheckInBrowser(name string, messages ...Messages) {
	r.mu.Lock()
	defer r.mu.Unlock()

	form, ok := r.forms[name]
	if !ok {
		if _, registered := r.fns[name]; !registered {
			panic(fmt.Sprintf("rsckit: CheckInBrowser(%q) names no registered function; register it with Handle or HandleAction first", name))
		}

		panic(fmt.Sprintf("rsckit: CheckInBrowser(%q): the function takes no struct for a form to fill", name))
	}

	merged := Messages{}
	for _, m := range messages {
		for field, keywords := range m {
			if merged[field] == nil {
				merged[field] = map[string]string{}
			}
			for keyword, message := range keywords {
				merged[field][keyword] = message
			}
		}
	}

	if len(merged) == 0 {
		merged = nil
	}

	r.browser[name] = FormSchema{Schema: browserObject(form, map[reflect.Type]bool{}), Messages: merged}
}

// formType is the struct a form fills: the first struct parameter after the
// context, since a team-scoped action binds what comes before it.
func formType(fn reflect.Type) reflect.Type {
	for i := 0; i < fn.NumIn(); i++ {
		p := fn.In(i)
		if p.Kind() == reflect.Pointer {
			p = p.Elem()
		}

		if p.Kind() == reflect.Struct && p != timeType {
			return p
		}
	}

	return nil
}

func browserObject(t reflect.Type, seen map[reflect.Type]bool) Schema {
	out := Schema{"type": "object"}

	// A struct that holds itself is checked as far as it is drawn once.
	if seen[t] {
		return out
	}
	seen[t] = true
	defer delete(seen, t)

	properties := Schema{}
	required := []string{}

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

		rules := validateRules(f.Tag.Get("validate"))
		properties[name] = browserField(f.Type, strings.Contains(opts, "string"), rules, seen)

		// Only the tag: a field without omitempty may be absent from a
		// form and still decode to its zero value.
		if slices.Contains(rules, "required") {
			required = append(required, name)
		}
	}

	out["properties"] = properties
	if len(required) > 0 {
		out["required"] = required
	}

	return out
}

func browserField(t reflect.Type, quoted bool, rules []string, seen map[reflect.Type]bool) Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	schema := Schema{}

	switch {
	case quoted:
		// A number sent as text: its rules are about the number.
		return Schema{"type": "string"}
	case t.Kind() == reflect.String:
		schema["type"] = "string"
	case t == timeType:
		return schema
	case t.Kind() == reflect.Struct:
		return browserObject(t, seen)
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		schema["type"] = "integer"
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		schema["type"] = "number"
	case t.Kind() == reflect.Slice || t.Kind() == reflect.Array:
		schema["type"] = "array"
	default:
		// A bool's form value is the browser's to say, not a type to check.
		return schema
	}

	kind := schema["type"]
	low, high := "minLength", "maxLength"
	switch kind {
	case "integer", "number":
		low, high = "minimum", "maximum"
	case "array":
		low, high = "minItems", "maxItems"
	}

	for _, rule := range rules {
		rule, value, _ := strings.Cut(rule, "=")
		limit, numeric := parseLimit(value)

		switch {
		case (rule == "min" || rule == "gte") && numeric:
			schema[low] = limit
		case (rule == "max" || rule == "lte") && numeric:
			schema[high] = limit
		case rule == "len" && numeric:
			schema[low], schema[high] = limit, limit
		case rule == "gt" && numeric && (kind == "integer" || kind == "number"):
			schema["exclusiveMinimum"] = limit
		case rule == "lt" && numeric && (kind == "integer" || kind == "number"):
			schema["exclusiveMaximum"] = limit
		case rule == "oneof" && kind != "array":
			setEnum(schema, value, kind != "string")
		case rule == "email" && kind == "string":
			schema["format"] = "email"
		// Not uri: validator takes a bare path, which is no URL to a browser.
		case (rule == "url" || rule == "http_url") && kind == "string":
			schema["format"] = "uri"
		case rule == "datetime" && value == time.DateOnly && kind == "string":
			schema["format"] = "date"
		}
	}

	// omitempty skips a zero value, and a number's is 0, which the browser
	// reads as a value: drop what 0 would fail, rather than refuse it.
	if (kind == "integer" || kind == "number") && slices.Contains(rules, "omitempty") {
		for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "enum"} {
			if !zeroPasses(schema, key) {
				delete(schema, key)
			}
		}
	}

	return schema
}

func zeroPasses(schema Schema, key string) bool {
	switch value := schema[key].(type) {
	case float64:
		switch key {
		case "minimum", "maximum":
			return (key == "minimum") == (value <= 0)
		default:
			return (key == "exclusiveMinimum") == (value < 0)
		}
	case []any:
		return slices.Contains(value, any(float64(0)))
	}

	return true
}

func parseLimit(value string) (float64, bool) {
	limit, err := strconv.ParseFloat(value, 64)

	return limit, err == nil
}

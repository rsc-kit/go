package rsckit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type browserAddress struct {
	City string `json:"city" validate:"required,min=2"`
}

type browserSignup struct {
	Email     string         `json:"email" validate:"required,email,max=255"`
	Name      string         `json:"name" validate:"required,min=2,max=50"`
	Site      *string        `json:"site,omitempty" validate:"omitempty,url"`
	Path      string         `json:"path" validate:"omitempty,uri"`
	Seats     int            `json:"seats" validate:"gte=1,lte=10"`
	Price     float64        `json:"price" validate:"gt=0,lt=100"`
	Topic     string         `json:"topic" validate:"required,oneof=sales 'after hours'"`
	Stars     int            `json:"stars" validate:"oneof=1 2 3"`
	Born      string         `json:"born" validate:"datetime=2006-01-02"`
	Code      string         `json:"code" validate:"len=6"`
	Who       string         `json:"who" validate:"email|uuid"`
	Tags      []string       `json:"tags" validate:"max=3,dive,max=5"`
	Agree     bool           `json:"agree" validate:"required"`
	When      time.Time      `json:"when"`
	Count     int            `json:"count,string" validate:"min=1"`
	Qty       int            `json:"qty" validate:"omitempty,min=1,max=5,oneof=1 5"`
	Address   browserAddress `json:"address"`
	Ignored   string         `json:"-"`
	unexposed string
}

func browserRegistry() *Registry {
	reg := NewRegistry()
	reg.HandleAction("Signup.store", func(ctx context.Context, in browserSignup) error { return nil }, Public)
	reg.HandleAction("Team.invite", func(ctx context.Context, team string, in *browserSignup) error { return nil }, Public)
	reg.Handle("Orders.recent", func(n int) []string { return nil })

	return reg
}

func browserJSON(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func TestCheckInBrowserCarriesWhatTheBrowserCanDecide(t *testing.T) {
	reg := browserRegistry()
	reg.CheckInBrowser("Signup.store")

	schema := reg.Manifest().Schemas["Signup.store"].Schema
	props := schema["properties"].(Schema)

	want := map[string]string{
		"email":   `{"format":"email","maxLength":255,"type":"string"}`,
		"name":    `{"maxLength":50,"minLength":2,"type":"string"}`,
		"site":    `{"format":"uri","type":"string"}`,
		"path":    `{"type":"string"}`,
		"seats":   `{"maximum":10,"minimum":1,"type":"integer"}`,
		"price":   `{"exclusiveMaximum":100,"exclusiveMinimum":0,"type":"number"}`,
		"topic":   `{"enum":["sales","after hours"],"type":"string"}`,
		"stars":   `{"enum":[1,2,3],"type":"integer"}`,
		"born":    `{"format":"date","type":"string"}`,
		"code":    `{"maxLength":6,"minLength":6,"type":"string"}`,
		"who":     `{"type":"string"}`,
		"tags":    `{"maxItems":3,"type":"array"}`,
		"agree":   `{}`,
		"when":    `{}`,
		"count":   `{"type":"string"}`,
		"qty":     `{"maximum":5,"type":"integer"}`,
		"address": `{"properties":{"city":{"minLength":2,"type":"string"}},"required":["city"],"type":"object"}`,
	}

	for field, expected := range want {
		if got := browserJSON(t, props[field]); got != expected {
			t.Errorf("%s: got %s, want %s", field, got, expected)
		}
	}

	if len(props) != len(want) {
		t.Errorf("fields %v", browserJSON(t, props))
	}

	if got := browserJSON(t, schema["required"]); got != `["email","name","topic","agree"]` {
		t.Errorf("required %s: only a required tag makes a field required", got)
	}
}

func TestCheckInBrowserFindsTheStructAfterWhatIsBound(t *testing.T) {
	reg := browserRegistry()
	reg.CheckInBrowser("Team.invite", Messages{"email": {"required": "Tell us your email."}}, Messages{"name": {"minLength": "Longer, please."}})

	got := reg.Manifest().Schemas["Team.invite"]

	if got.Schema["properties"].(Schema)["email"] == nil {
		t.Fatalf("schema %s", browserJSON(t, got.Schema))
	}

	if browserJSON(t, got.Messages) != `{"email":{"required":"Tell us your email."},"name":{"minLength":"Longer, please."}}` {
		t.Errorf("messages %s", browserJSON(t, got.Messages))
	}
}

func TestManifestHasNoSchemasUntilAFunctionIsChecked(t *testing.T) {
	if out := browserJSON(t, browserRegistry().Manifest()); strings.Contains(out, `"schemas"`) {
		t.Errorf("manifest %s", out)
	}
}

func TestCheckInBrowserPanicsAtStartup(t *testing.T) {
	for name, want := range map[string]string{
		"Nope.missing":  "names no registered function",
		"Orders.recent": "takes no struct",
	} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(r.(string), want) {
					t.Errorf("%s: recovered %v, want %q", name, r, want)
				}
			}()

			browserRegistry().CheckInBrowser(name)
		}()
	}
}

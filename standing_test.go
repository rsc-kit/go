package rsckit

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// An app whose Orders.create lets through only a caller with the header, and
// whose Newsletter.join anyone may call. runs counts the bodies.
func standings(t *testing.T, runs *int) *CallbackHandler {
	t.Helper()

	signedIn := func(ctx context.Context) error {
		if HeadersFrom(ctx).Get("Authorization") != "Bearer ok" {
			return Unauthenticated()
		}

		return nil
	}

	return handler(t, func(r *Registry) {
		r.HandleAction("Orders.create", func(name string) string {
			*runs++

			return name
		}, Guarded(signedIn))
		r.HandleAction("Newsletter.join", func() string {
			*runs++

			return "ok"
		}, Public)
	})
}

var signedIn = map[string]string{"Authorization": "Bearer ok"}

func TestAGuardedActionRunsForWhomItsGuardLetsThrough(t *testing.T) {
	runs := 0
	rec := post(standings(t, &runs), `{"function":"Orders.create","args":["Ada"]}`, signedIn)

	if rec.Code != http.StatusOK || decode(t, rec).Result != "Ada" || runs != 1 {
		t.Fatalf("%d %s, runs %d", rec.Code, rec.Body, runs)
	}
}

// Refused before its arguments are bound: a stranger sending the wrong
// shape is told who they are not, not what they sent wrong.
func TestAGuardedActionRefusesAStrangerBeforeReadingTheirArguments(t *testing.T) {
	runs := 0
	rec := post(standings(t, &runs), `{"function":"Orders.create","args":[{"not":"a string"}]}`, nil)

	if rec.Code != http.StatusUnauthorized || !decode(t, rec).Unauthenticated || runs != 0 {
		t.Fatalf("%d %s, runs %d", rec.Code, rec.Body, runs)
	}
}

func TestAPublicActionRunsForAnyone(t *testing.T) {
	runs := 0
	rec := post(standings(t, &runs), `{"function":"Newsletter.join","args":[]}`, nil)

	if rec.Code != http.StatusOK || decode(t, rec).Result != "ok" || runs != 1 {
		t.Fatalf("%d %s, runs %d", rec.Code, rec.Body, runs)
	}
}

// A probe answers by the guards alone: no arguments - the action takes one -
// and no body, whichever way the guard decides.
func TestAProbeRunsTheGuardsAndNothingElse(t *testing.T) {
	runs := 0
	h := standings(t, &runs)

	if rec := post(h, `{"function":"Orders.create","args":[],"probe":true}`, nil); rec.Code != http.StatusUnauthorized || !decode(t, rec).Unauthenticated {
		t.Fatalf("stranger: %d %s", rec.Code, rec.Body)
	}

	for _, body := range []string{
		`{"function":"Orders.create","args":[],"probe":true}`,
		`{"function":"Newsletter.join","args":[],"probe":true}`,
	} {
		rec := post(h, body, signedIn)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"probe":"passed"}` {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}

	if runs != 0 {
		t.Fatalf("a probe ran a body %d times", runs)
	}
}

func TestAProbeIsNeverBatched(t *testing.T) {
	runs := 0
	rec := post(standings(t, &runs), `{"calls":[{"function":"Newsletter.join","args":[],"probe":true}]}`, nil)

	if !strings.Contains(rec.Body.String(), "a probe is sent alone") || runs != 0 {
		t.Fatalf("%d %s, runs %d", rec.Code, rec.Body, runs)
	}
}

func TestGuardedWithNoGuardIsRefusedAtStartup(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "rsckit.Public") {
			t.Fatalf("recover() = %v", r)
		}
	}()

	Guarded()
}

// The zero Standing is neither: an action registered with one, by a
// Standing{} somebody constructed, is not quietly public.
func TestTheZeroStandingIsRefused(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "has no standing") {
			t.Fatalf("recover() = %v", r)
		}
	}()

	NewRegistry().HandleAction("Orders.create", func() {}, Standing{})
}

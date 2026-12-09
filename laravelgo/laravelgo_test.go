package laravelgo_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	rsckit "github.com/rsc-kit/go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"

	"github.com/rsc-kit/go/laravelgo"
)

const secret = "test"

func app(t *testing.T) *laraveltest.Client {
	t.Helper()

	reg := rsckit.NewRegistry()
	reg.Handle("Visits.count", func(ctx context.Context) int {
		n, _ := laravelgo.Request(ctx).Session().Value[int]("visits")

		return n
	})
	reg.HandleAction("Visits.add", func(ctx context.Context) int {
		session := laravelgo.Request(ctx).Session()
		n, _ := session.Value[int]("visits")
		session.Put("visits", n+1)

		return n + 1
	}, rsckit.Public)
	reg.HandleAction("Theme.remember", func(ctx context.Context) error {
		rsckit.SetCookie(ctx, &http.Cookie{Name: "theme", Value: "dark", Path: "/"})

		return nil
	}, rsckit.Public)
	reg.Handle("Orders.missing", func() error { return rsckit.Unauthorized() })
	reg.Handle("Orders.redirect", func() error { return rsckit.Redirect("/login") })
	reg.Handle("Orders.panic", func() error { panic(errors.New("boom")) })

	endpoint, err := rsckit.NewCallbackHandler(reg, secret)
	if err != nil {
		t.Fatal(err)
	}

	return laraveltest.New(t, laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		laravelgo.Mount(route, func(context.Context) http.Handler { return endpoint })
	}}}).WithHeader(rsckit.SecretHeader, secret)
}

func call(function string, args ...any) map[string]any {
	if args == nil {
		args = []any{}
	}

	return map[string]any{"function": function, "args": args}
}

func TestAnActionsSessionWriteIsKept(t *testing.T) {
	client := app(t)

	client.PostJSON(laravelgo.Path, call("Visits.add")).AssertOK().AssertJSONPath("result", 1.0)
	client.PostJSON(laravelgo.Path, call("Visits.add")).AssertOK().AssertJSONPath("result", 2.0)
	client.PostJSON(laravelgo.Path, call("Visits.count")).AssertOK().AssertJSONPath("result", 2.0)
}

func TestTheEndpointNeedsNoCsrfTokenButItsSecret(t *testing.T) {
	client := app(t)

	client.WithHeader(rsckit.SecretHeader, "wrong").PostJSON(laravelgo.Path, call("Visits.count")).AssertForbidden()
}

func TestARefusalKeepsItsStatusAndARedirectIsA200(t *testing.T) {
	client := app(t)

	client.PostJSON(laravelgo.Path, call("Orders.missing")).AssertForbidden()
	client.PostJSON(laravelgo.Path, call("Orders.redirect")).AssertOK().AssertJSONPath("redirect", "/login")
}

func TestACookieSetByACallReachesTheResponse(t *testing.T) {
	app(t).PostJSON(laravelgo.Path, call("Theme.remember")).AssertOK().AssertCookie("theme", "dark")
}

func TestABatchIsAnsweredAsNdjsonAndReadsTheSession(t *testing.T) {
	client := app(t)
	client.PostJSON(laravelgo.Path, call("Visits.add")).AssertOK()

	res := client.PostJSON(laravelgo.Path, map[string]any{"calls": []any{call("Visits.count"), call("Orders.missing")}}).
		AssertOK().
		AssertHeader("Content-Type", "application/x-ndjson")

	lines := strings.Split(strings.TrimSpace(res.Body), "\n")
	if len(lines) != 2 {
		t.Fatalf("want a line per call, got %q", res.Body)
	}
	if !strings.Contains(res.Body, `"index":0`) || !strings.Contains(res.Body, `"result":1`) {
		t.Errorf("the read did not see the session: %q", res.Body)
	}
	if !strings.Contains(res.Body, `"index":1`) || !strings.Contains(res.Body, `"status":403`) {
		t.Errorf("the refusal was not answered in its line: %q", res.Body)
	}
}

func TestAPanickingCallIsAnErrorNotACrash(t *testing.T) {
	app(t).PostJSON(laravelgo.Path, call("Orders.panic")).AssertServerError()
}

func TestRequestIsNilOutsideACall(t *testing.T) {
	if laravelgo.Request(context.Background()) != nil {
		t.Error("want nil")
	}
}

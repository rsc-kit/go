// Package laravelgo mounts rsc-kit's host-call endpoint on a Laravel Go
// router, so the functions a page calls run inside Laravel Go's own request:
// its session, its authenticated user, its cookies.
//
//	// services/services.go
//	endpoint, err := rsckit.NewCallbackHandler(rsc.Registry(), env.String("RSC_HOST_CALL_SECRET", ""))
//
//	// routes/web.go
//	laravelgo.Mount(route, func(ctx context.Context) http.Handler { return services.From(ctx).RSC })
//
// It is its own module so that an app on plain net/http never downloads
// Laravel Go.
package laravelgo

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"

	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// Path is where the renderer sends its host calls.
const Path = "/__rsc/host-call"

type requestKey struct{}

// Request returns the Laravel Go request a call is answering, for what needs
// one rather than a context: auth.Attempt, auth.Logout, r.Session().
//
//	reg.Handle("Auth.login", func(ctx context.Context, in Credentials) error {
//		if err := auth.Attempt(laravelgo.Request(ctx), in.Email, in.Password, false); err != nil { ... }
//	})
//
// It is nil outside a call that came through [Mount] or [Handler].
func Request(ctx context.Context) *web.Request {
	r, _ := ctx.Value(requestKey{}).(*web.Request)

	return r
}

// Mount registers the endpoint at [Path], without CSRF verification: the
// caller holds a shared secret, which a browser cannot be tricked into
// sending. endpoint is asked for the handler on each request, so it can come
// from the app's services, where the secret is read from .env.
func Mount(route *routing.Router, endpoint func(ctx context.Context) http.Handler) *routing.Route {
	return route.Post(Path, Handler(endpoint)).Without(middleware.ValidateCSRFToken{})
}

// Handler adapts the endpoint to a Laravel Go handler, for an app that
// registers the route itself.
//
// Not route.Handle: a standard handler runs after the middleware chain has
// returned, when the session has already been saved, so a login or anything
// else a call wrote to the session was lost. Here the response is handed back
// only once the endpoint has decided its status and headers. A single call
// has finished by then, so what it wrote is saved; a batch of reads decides
// its headers first and streams each answer as it finishes, after the session
// is saved, which a read has no need of.
func Handler(endpoint func(ctx context.Context) http.Handler) web.Handler {
	return func(r *web.Request) *web.Response {
		body, pipe := io.Pipe()
		w := &writer{header: http.Header{}, body: pipe, committed: make(chan struct{})}
		stop := context.AfterFunc(r.Context(), func() { body.CloseWithError(context.Canceled) })

		go func() {
			defer func() {
				if failure := recover(); failure != nil {
					w.fail(fmt.Errorf("rsckit/laravelgo: the endpoint panicked: %v", failure))

					return
				}
				w.commit(http.StatusOK)
				pipe.Close()
			}()

			req := r.Request.WithContext(context.WithValue(r.Context(), requestKey{}, r))
			endpoint(r.Context()).ServeHTTP(w, req)
		}()

		<-w.committed

		res := web.Stream(func(out io.Writer) error {
			defer stop()
			_, err := io.Copy(out, body)

			return err
		})
		res.Status = w.status
		for name, values := range w.header {
			if name != "Set-Cookie" {
				res.Header[name] = values
			}
		}
		// A cookie set with rsckit.SetCookie goes through Laravel Go, which
		// encrypts it and gives it the session cookie's defaults.
		for _, cookie := range (&http.Response{Header: w.header}).Cookies() {
			res.WithCookie(cookie)
		}

		return res
	}
}

// writer is the endpoint's ResponseWriter: its headers are held until the
// status is decided, and its body goes through a pipe to the streamed
// response.
type writer struct {
	header    http.Header
	body      *io.PipeWriter
	status    int
	once      sync.Once
	committed chan struct{}
}

func (w *writer) Header() http.Header { return w.header }

func (w *writer) WriteHeader(status int) { w.commit(status) }

func (w *writer) Write(p []byte) (int, error) {
	w.commit(http.StatusOK)

	return w.body.Write(p)
}

// Flush is a no-op: each write reaches the visitor's connection as it is
// copied, and Laravel Go flushes it there.
func (w *writer) Flush() {}

func (w *writer) commit(status int) {
	w.once.Do(func() {
		w.header = w.header.Clone()
		w.status = status
		close(w.committed)
	})
}

func (w *writer) fail(err error) {
	w.once.Do(func() {
		w.header = http.Header{"Content-Type": {"application/json"}}
		w.status = http.StatusInternalServerError
		close(w.committed)
	})
	w.body.CloseWithError(err)
}

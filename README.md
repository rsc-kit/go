# rsc-kit for Go

Host an rsc-kit application from a Go server.

```sh
go get github.com/rsc-kit/go
```

Go owns the request — sessions, auth, the database. The renderer owns
rendering, because that half is React and there is no way around it. A server
component reaches Go by calling `rpc()`, which arrives here as an ordinary
POST; a `middleware.ts` names guards Go runs before a page renders; a server
action the browser calls is a Go function the build wrote a stub for.

```go
reg := rsckit.NewRegistry()

// A plain Go function. Its parameter and result types are written to
// rsc-host.json, so the app's rpc('Orders.recent', 5) is typed as []Order.
reg.Handle("Orders.recent", func(ctx context.Context, limit int) ([]Order, error) {
    // The visitor's own cookie, forwarded from the page request — so this
    // query runs as them, not as nobody.
    session := rsckit.HeadersFrom(ctx).Get("Cookie")

    return db.RecentOrders(ctx, session, limit)
})

reg.Middleware("auth", func(ctx context.Context, _ string) error {
    if !signedIn(rsckit.HeadersFrom(ctx)) {
        return rsckit.Redirect("/login")
    }
    return nil
})

callback, err := rsckit.NewCallbackHandler(reg, os.Getenv("RSC_HOST_CALL_SECRET"))
if err != nil {
    log.Fatal(err) // refuses to exist without a secret
}
http.Handle("POST /__rsc/host-call", callback)

// The package never builds a server, so its timeouts are yours. Without
// them a client that sends its headers a byte at a time holds a goroutine
// for as long as it likes.
//
// PORT when the platform names one, 8080 otherwise, on every address: a
// host that sends backend urls straight here (backendPaths) reaches it at
// the machine's own address, not loopback. RSC_BACKEND stays
// http://127.0.0.1:8080 - the renderer still calls over loopback.
server := &http.Server{
    Addr:              ":" + cmp.Or(os.Getenv("PORT"), "8080"),
    ReadHeaderTimeout: 5 * time.Second,
    IdleTimeout:       120 * time.Second,
}
log.Fatal(server.ListenAndServe())
```

Every address means the host-call endpoint is reachable from the network as
well as from the renderer. The secret is what guards it, and a proxy in front
should still refuse `/__rsc/host-call` from outside.

The JavaScript side is what `bunx rsc-kit@latest init` writes in the
directory with `go.mod` (or `bun create rsc-kit@latest my-app
--backend=http://127.0.0.1:8080` for a new app): the route tree,
`vite.config.ts`, the scripts, and two lines in `.env`:

```ini
RSC_BACKEND=http://127.0.0.1:8080
RSC_HOST_CALL_SECRET=a-long-random-string
```

The renderer reads them in development (`vite`) and in production (the built
server) and wires `rpc()` to the endpoint. There is no JavaScript to write for
Go; [`examples/go-backend`](https://github.com/rsc-kit/rsc-kit/tree/main/examples/go-backend) in the engine's repository is the whole arrangement, runnable.

To rotate the secret without a refused call, give the backend the new value
with the old one as `RSC_HOST_CALL_SECRET_PREVIOUS` - it answers either - then
the renderer the new value, then remove `RSC_HOST_CALL_SECRET_PREVIOUS`.

## Why there is no frame protocol here

Reimplementing a host used to mean a binary framing over two unix sockets.
That was never the expensive part — the expensive part is everything around
it: partial-navigation depth arithmetic, redirect delivery, cookie forwarding,
prerendered variants, PPR. `@rsc-kit/core` already implements all of that, so
this adapter does not. What a backend implements is one endpoint, and the
contract is written down at
[docs.rsc-kit.dev/hosts/your-own-backend](https://docs.rsc-kit.dev/hosts/your-own-backend).

What it costs: a JS process alongside the Go binary. If you want one static
artifact, that is only reachable when every route is prerendered — then the
renderer is a build-time dependency and Go serves files.

## Two things to get right

**The callback endpoint is not public.** It runs functions by name, with none
of the app's routing or authorization in front of it. `NewCallbackHandler`
refuses to be built without a shared secret, and checks it in constant time.
Restrict the path at the web server as well, or mount it on a separate
listener bound to loopback.

**Register at startup, once.** `Handle`, `Register`, their action forms and
`Middleware` panic on a duplicate name rather than overwriting. A silent
overwrite survives a refactor and then answers the wrong query. `Handle` also
panics on a value that is not a function it can call, and `Register` on the
reserved `__rsc.middleware`.

## What a function can answer

Return a value and it is the result. Return one of these and the render is
told what happened, rather than handed a 500:

| return | the render gets |
| --- | --- |
| `rsckit.Invalid(map)` / `rsckit.InvalidField("name", "…")` | 422, each message under its input on the form that submitted |
| `rsckit.Unauthenticated()` | 401, the engine's own authentication error |
| `rsckit.Unauthorized("…")` | 403 |
| `rsckit.Redirect("/login")` | the browser goes there — sent as a 200 with the destination in the body, because an HTTP client would follow a real 3xx |
| `rsckit.Refuse(429, "slow down")` | that status, kept — a throttle's 429 is not a broken server. An action shows the message to the visitor as written |
| `rsckit.RefuseFor(30*time.Second, "slow down")` | a 429 that says how long to wait. The action answers with `Retry-After`, which a CDN can read (engine 0.56) |
| `rsckit.RefuseWith(409, "still in use", data)` | the same, with data the page can act on — `result.refusal`, checked by the action's `.refusal(schema)` |
| any other `error` | 500, with the message |

Wrapped errors still answer as what they are: `errors.As` finds the refusal
inside `fmt.Errorf("…: %w", err)`.

In development, set `Debug` on the `CallbackHandler`, or run with
`RSC_DEBUG=1`, and a 500 also carries where in Go it failed: the error's type,
and for a panic the frames it unwound. The renderer shows them under its own
stack as the error's cause. Never in production: a trace names your files.
A refusal never carries one.

## Route middleware

```ts
// app/admin/middleware.ts
export const middleware = ['auth', 'can:manage-orders', 'throttle:60,1']
```

The renderer sends that list before anything at or below the directory
renders — including a page it froze at build time, before the file is served.
`Middleware(name, guard)` answers each name; the guard receives what follows
the colon (`"manage-orders"`, `"60,1"`, `""`). Guards run in order and stop at
the first refusal. A name nothing is registered for is a refusal, not a pass:
a declared check that silently does not happen is the failure this exists to
prevent.

A guard is asked about the page, not the call carrying it.
`rsckit.PageFrom(ctx)` is that page: `URL`, what the visitor asked for under
the public host, and `Params`, only what the route's segments bound - never
the query. `rsckit.ClientIP(ctx)` is the visitor's address, so a throttle
counts each visitor; one page load asks once.

```go
reg.Middleware("owns-order", func(ctx context.Context, _ string) error {
	page, _ := rsckit.PageFrom(ctx)
	if !owns(ctx, page.Params["order"]) {
		return rsckit.Unauthorized("not your order")
	}
	return nil
})
```

An action's calls carry the page its form was posted from, and
`rsckit.PageFrom(ctx)` answers it in a handler too (engine 0.44). The caller
picks that page, as the caller of any POST picks its url, and the page's guards
never run for an action: a handler checks who is asking and authorizes the
record it acts on, whatever page it names.

```go
reg.Handle("Orders.cancel", func(ctx context.Context) error {
	page, _ := rsckit.PageFrom(ctx)
	if !owns(ctx, page.Params["order"]) {
		return rsckit.Unauthorized("not your order")
	}
	return cancel(ctx, page.Params["order"])
})
```

## Saying data changed

A section that says what it refreshes on refreshes in every open tab the
moment this side says it changed — from a webhook, a job, anywhere with a
context, with nothing polling:

```ts
// app/t/[team]/repos.section.tsx
export default section('repos', Repos, { refreshOn: ({ params }) => [`team:${params.team}:repos`] })
```

```go
// in the GitHub webhook handler
reg.Changed(ctx, "team:"+teamID+":repos")
```

A name has a version that moves when `Changed` names it; nothing else
travels. The renderer asks `__rsc.changed` for the versions that moved since
the ones a tab holds, and the registry holds that call until one does — woken
at once by a `Changed` in this process, checking the store every
`rsckit.ChangedPoll` (1s) for one made by another instance — or the renderer's
wait runs out.

Versions live in a `VersionStore`. The default is in memory, which is one
instance. With more than one, a webhook lands on whichever instance the
balancer picked, so give every instance the same store:

```go
// CREATE TABLE rsc_versions (name TEXT PRIMARY KEY, version BIGINT NOT NULL)
reg.Versions(&rsckit.SQLVersions{DB: db, Placeholder: rsckit.Dollar})   // Postgres; nil Placeholder is "?"
```

Anything with a `Bump` and a `Versions` fits — Redis, a cache.

A page kept by a CDN (`export const revalidate`) carries the `Cache-Tag` of
every `cache()` answer it used, and the names `Changed` moves are those tags.
With `CDN_PURGE_URL` set, `Changed` posts `{"tags": [...]}` there, so the
edge drops those pages (it is the only name read; `RSC_PURGE_URL` and
`HOMEPORT_PURGE_URL` no longer are): inside a host call, once for every name
the call changed after it has answered; elsewhere, in the background. Call
`Changed` after your transaction commits. Any other CDN is
`reg.SetPurger(func(ctx context.Context, p rsckit.Purge) error { ... })`, and
`reg.SetPurger(nil)` sends none. A purge that fails is logged, never returned.

That shared store is noticed within `ChangedPoll`. The calls held on an
instance share one poller - one read of the store a round, for every name
they hold together - so the reads do not grow with renderers, isolates or
tabs. To hear another instance's change the moment it is made — and not read
the store while nothing changes — have the store announce it and every
instance listen. On Postgres, `Notify` sends a `pg_notify` after each bump,
and `WakeOn` runs your listener; the adapter stays free of a driver, so the
listening is ten lines of yours, here with pgx:

```go
reg.Versions(&rsckit.SQLVersions{DB: db, Placeholder: rsckit.Dollar, Notify: "rsc_versions"})

reg.WakeOn(ctx, func(ctx context.Context, connected, wake func()) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN rsc_versions"); err != nil {
		return err
	}
	connected()
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			return err
		}
		wake()
	}
})
```

The notification carries nothing — it only says "ask". A listener that drops
is run again with backoff, and asks once on its return; while it is down,
the poll is back, so nothing is missed. LISTEN needs a session: through
PgBouncer in transaction mode, connect the listener directly to Postgres.
Redis pub/sub or a broadcast server fit the same way: call `wake` on each
message. One instance needs none of this — its own `Changed` already wakes it.

A version is when the name last changed, in milliseconds — `NextVersion`, the
larger of one past the old value and now — so it never repeats, and old names
can be deleted at any time: a tab still holding one refreshes once. Prune on a
schedule, since a row is kept for every name that ever changed:

```go
store.Prune(ctx, 0) // names not changed in rsckit.KeepVersions (30 days); or any duration
```

`MemoryVersions` forgets old names on its own (`ForgetAfter`). A `VersionStore`
of your own must bump with `rsckit.NextVersion` - never `+ 1`, which repeats
once a name is pruned.

## Typed functions

`Handle` and `HandleAction` take an ordinary Go function: any number of
parameters of any type JSON can carry, bound from `rpc()`'s arguments in
order, with an optional leading `context.Context`. A trailing pointer may be
left out by the caller; a variadic parameter takes the rest. It returns a
value and an error, only an error, or only a value.

The parameter and result types go into `rsc-host.json` as JSON Schema, and
the build turns them into TypeScript: each struct an interface named for its
Go type, by its `json` names. `omitempty` is optional, a pointer is `| null`,
`time.Time` is a date-time string and `*time.Time` a string or `null`. A type
with its own `MarshalJSON` is `unknown`, since its shape is its own, unless it
says what it writes with a `JSONSchema` method:

```go
type Money struct{ cents int64 }

func (m Money) MarshalJSON() ([]byte, error) { … }        // "12.50"
func (Money) JSONSchema() rsckit.Schema      { return rsckit.Schema{"type": "string"} }
```

`Money` is then `string` wherever it appears, `*Money` `string | null`. The
method is called on the zero value, at startup, and may have a value or
pointer receiver. What it returns is used as it stands, so keep to what the
build reads: `type` (one name), `items`, `properties` with `required`,
`additionalProperties`, `enum`, `anyOf`. Anything else is `unknown`. A nil
slice or map in a typed function's result is sent as `[]` or `{}`, as its type
says, never `null`; a nil pointer is `null`. `Register` keeps the untyped
`func(ctx, rsckit.Args) (any, error)` form for an `rpc()` function; an action
is always typed, since its signature is what the browser's input is checked
against.

A public form can be drawn from a typed action, with no schema on the
TypeScript side. Take a struct, and its field order is the form's:

```go
type ContactInput struct {
	Name  string `json:"name" validate:"required,min=2"`
	Email string `json:"email" validate:"required,email"`
	Topic string `json:"topic" validate:"required,oneof=sales support"`
}

reg.HandleAction("Contact.send", func(in ContactInput) (string, error) {
	if taken(in.Email) {
		return "", rsckit.InvalidField("email", "That address is taken.")
	}

	return "sent", nil
}, rsckit.Public)
```

The build generates `send` in `server-actions/contact`, and the form takes it.
`bunx rsc-kit make:form Contact.send` writes this file:

```ts
import { send } from '../server-actions/contact'

export const contact = defineBlueprint({ name: 'contact', actions: { create: send }, theme: shadcn, done: 'Thanks.' })
```

`validate` tags become the browser's hints and nothing more: this package
does not check them, so the function still has to, and its refusal lands under
the field. A tag the browser cannot use is left out. `defineForm` is in
`@rsc-kit/press/forms`; taking the generated action needs 0.30.49.

## Server actions

```go
reg.HandleAction("Orders.cancel", func(ctx context.Context, id int) error { … }, rsckit.Guarded(signedIn))
reg.WriteManifest("rsc-host.json")
```

### Every action says who may call it

An action is a public endpoint: the browser calls it by name, whatever page
shows its button. So `HandleAction` takes a standing, and there is no default:

```go
func signedIn(ctx context.Context) (context.Context, error) {
	user := sessions.User(ctx)
	if user == nil {
		return ctx, rsckit.Unauthenticated()
	}

	return context.WithValue(ctx, userKey{}, user), nil
}

reg.HandleAction("Orders.cancel", cancel, rsckit.Guarded(signedIn))
reg.HandleAction("Newsletter.join", join, rsckit.Public)
```

`rsckit.Guarded(guards...)` runs each `func(ctx) (context.Context, error)` in
order before the action, on every call, before its arguments are bound - a
stranger is turned away before anything they sent is read. The context a guard
returns is the next one's, and the last is the action's: the user `signedIn`
found is `ctx.Value(userKey{})` in `cancel`, not a second session lookup.
Return `ctx` itself when there is nothing to add. A context not derived from
the one given (`context.Background()`, `nil`) fails the call, since it would
drop the session. `Unauthenticated()` answers 401,
`Unauthorized()` 403, and `Redirect` and `Refuse` work as they do anywhere.
`Guarded()` with no guard panics at startup. `rsckit.Public` is for an action
anyone may call on purpose - a contact form, signing in - and the build lists
them on every run.

`WriteManifest` writes each action's standing under `standings`, and an engine
from 0.52 refuses a manifest that leaves one out. A host call with
`"probe": true` runs the guards and nothing else, answering
`{"probe": "passed"}` or the guard's refusal: `createTestApp().anonymous()`
sends one per action, with no session, to list what a stranger gets past.
`Middleware` guards a page and stays as it is; an `rpc()` function
(`Handle`) is called by the renderer with the shared secret, never by a
browser, and has no standing.

Tag the structs a form posts with `json` names. An untagged field goes into the
manifest under Go's name, `Type`, while a form posts `type` and the backend refuses
under `type`, so `error('type')` fails the typecheck on a bound stub. A tag
(`json:"type"`) gives the form, the manifest and the refusal one spelling.

A form can post to an action directly; its fields arrive as the struct
parameter, decoded into the struct: the first, or the one after the arguments
you bound. An action scoped to a team, `func(ctx, team string, in NewApp)`, is
`<Form action={apps.create.bind(null, team)}>`.

`rsc-host.json` has `actions`, `functions`, and the `types` and `defs` of
what `Handle` registered. The build
writes a `"use server"` module per class beside the app: `Orders.cancel` is
`cancel` in `server-actions/orders`, a dotted prefix is a folder
(`Billing.Invoices.send` is `server-actions/billing/invoices`), and a name with
no method, `SendInvite`, is the default export of `server-actions/send-invite`.
A client component imports and calls it, and the call arrives here as
`Orders.cancel`. The function names become the type of `rpc()`'s first
argument, so `rpc('Orders.recnet')` fails the typecheck.

From engine 0.53 the call resolves with an `ActionResult` and does not
reject. A refusal is an answer, and the page reads it from the result:

```tsx
const result = await cancel(order.id)

if (result.serverError) toast.error(result.serverError) // Refuse's message
else if (result.redirected) return                       // Redirect: the router is on its way
else toast.success(result.data)                          // what the action returned
```

`validationErrors` holds the fields a refusal named, and `refusal` holds what
`RefuseWith` carried. `<Form onSuccess>` receives the whole result. A
`useAction` callback receives only `data`.

Have the build write `rsc-host.json`, so it cannot go stale. Give your binary a flag that
writes the manifest and exits, and name it in the Vite config:

```ts
rscKit({
  hostManifest: {
    command: ['go', 'run', '.', '-manifest', '../rsc-host.json'],
    cwd: 'backend',      // where the command runs; default the project root
    watch: ['backend'],  // dev runs it again when the Go source changes
  },
})
```

It runs as `vite` and `vite build` start. A build fails if it fails; dev
reports it and uses the file already there.

## Answered at build time

The build can ask Go for what `rpc()` reads, and store the answer with the page.
Say the flag that does it, and serve the calls when it is given - before the
manifest's own branch, since the build adds the flag to the same command:

```go
calls := flag.Bool("calls", false, "answer a build's calls on stdin and stdout")
// ...register the functions...
reg.BuildCalls("-calls")

if *calls {
	if err := reg.ServeCalls(os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
	return
}
```

A function that reads the visitor is not answered: the page streams it per
request, as it does without any of this. Go reaches a visitor only through the
context, so that is what is watched - `HeadersFrom`, `ClientIP`,
`ClientUserAgent`, `SetCookie`, `Flash`, and any value your own middleware would
have put there, such as a signed-in user. A function that takes no context, or
only hands it to a database, is answered once. The build report names what each
call read.

Three things to know:

- The build runs your functions, so it needs what they need: the database, the
  environment. An error from one fails the build.
- A context key that says nothing about the visitor - a request id, your own
  tracing - keeps a page from being stored. Name its package or its type:
  `reg.ServeCalls(os.Stdin, os.Stdout, rsckit.NotTheVisitor("main.requestIDKey"))`.
  OpenTelemetry, zerolog, pgx and the other usual ones are already known.
- What is read from anywhere but the context is not seen. A page whose answer
  is the same for everyone and must still be fresh says `await connection()`.

`rsckit.Revalidate(ctx, "orders")` inside an action marks a region stale, so
the answer carries it re-rendered instead of the browser being told to ask
again.

`rsckit.SetCookie(ctx, cookie)` puts a cookie on the page's response - how a
login keeps its session:

```go
reg.HandleAction("Auth.login", func(ctx context.Context, in Login) error {
	session, err := sessions.Start(ctx, in)
	if err != nil {
		return rsckit.InvalidField("email", "Those details do not match.")
	}
	rsckit.SetCookie(ctx, &http.Cookie{Name: "session", Value: session.ID, Path: "/", HttpOnly: true, Secure: true})

	return rsckit.Redirect("/dashboard")
}, rsckit.Public)
```

From an action or a guard: a read in a batch has had its headers sent before
it ran, so a cookie set there is logged and dropped.

`rsckit.Flash(ctx, kind, message)` leaves a message for the page the visitor
lands on next, shown once by `useFlash()` from `@rsc-kit/core/useFlash` (0.30.39
or later) - the same message a JavaScript action's `flash()` leaves:

```go
reg.HandleAction("Invoices.send", func(ctx context.Context, id int) error {
	if err := invoices.Send(ctx, id); err != nil {
		return err
	}
	rsckit.Flash(ctx, rsckit.FlashSuccess, "Invoice sent.")

	return rsckit.Redirect("/invoices")
}, rsckit.Guarded(signedIn))
```

The kinds are `FlashSuccess`, `FlashError`, `FlashInfo` and `FlashWarning`.
It is a cookie, so the same rule applies: from an action or a guard. The
browser reads it, so it is not `HttpOnly` - nothing secret goes in a flash. A
message the visitor still carries, and one left earlier in the call, are kept
ahead of it.

### Checked before it is submitted

A form asks whether a changed field would pass before anyone presses the
button. A Go function's validation is inside it, so it opts in: validate as
always, then return before writing when `Checking` says the call is a check,
and name it in `Validates`.

```go
reg.HandleAction("Newsletter.subscribe", func(ctx context.Context, in Subscribe) (any, error) {
	if err := in.validate(); err != nil {
		return nil, err // a *ValidationError: the form keeps the fields it asked about
	}
	if _, checking := rsckit.Checking(ctx); checking {
		return nil, nil
	}
	return subscribe(ctx, in)
}, rsckit.Public)
reg.Validates("Newsletter.subscribe")
```

`WriteManifest` lists those functions under `validates`, and the renderer sends
a check to no other: one that never asks `Checking` would run the call. A check
to an unlisted function, or inside a batch, is answered 400 without running it.

### Checked in the browser

`CheckInBrowser` has a form check a function's input before anything is sent,
on blur and on submit, from the `validate` tags on the struct it fills. It
needs `@rsc-kit/core` 0.48.

```go
reg.HandleAction("Signup.store", store, rsckit.Public)
reg.CheckInBrowser("Signup.store", rsckit.Messages{
	"email": {"required": "Tell us your email.", "format": "That is not an email address."},
})
```

```tsx
<Form action={store}>
```

`WriteManifest` writes the struct as JSON Schema under `schemas`. `Messages`
are your function's words, keyed by field and JSON Schema keyword. A keyword
without one gets a short English default.

- Only rules the browser decides exactly as go-playground/validator does are
  carried over: `required`, `min`, `max`, `len`, `gte`, `lte`, `gt`, `lt`,
  `oneof`, `email`, `url`, `http_url` and `datetime=2006-01-02`. Anything
  else, including `dive`, `uri`, `email|uuid` and `required_if`, stays with the
  function.
- Only a `required` tag makes a field required in the browser.
- On a number with `omitempty`, a limit that `0` would fail is dropped, since
  the validator skips a zero.
- The struct is the function's first struct parameter, after anything a
  team-scoped action binds.

The browser never refuses what the validator accepts. Over 4,000 random
inputs, it caught three quarters of the validator's failures and refused nothing
it passed. The function still validates every call.

## Batches

Calls the renderer issued in one tick of a render — sibling components each
awaiting `rpc()` — arrive as one POST. They run **concurrently**, and each is
answered on its own NDJSON line the moment it finishes, with the status it
would have had alone, so a fast read paints while a slow one is still going.
`CallbackHandler` does this; each call keeps its own `Revalidate` and gets
its own copy of the forwarded headers.

Concurrently is the difference from Laravel, which runs a batch one call at a
time: a function that touches shared state must be safe to run beside itself.
A batch carries at most `rsckit.MaxBatch` (50) calls, the renderer's own
limit; a larger one is refused with 413.

## What a function sees

- `args.Bind(&a, &b)` decodes positional arguments. Too few is an error;
  extra ones are ignored.
- `rsckit.HeadersFrom(ctx)` has the forwarded `Cookie` and `Authorization`.
  Empty during a build-time render, which has no visitor.
- `rsckit.ClientIP(ctx)` is the visitor's address, read from
  `X-Rsc-Client-Ip` only once the secret matched. Empty with no visitor.
  Behind a load balancer or Cloudflare, set `RSC_TRUST_FORWARDED=1` on the
  renderer (`2` for Cloudflare in front of a balancer), or every visitor is
  the balancer.
- `rsckit.Prefetching(ctx)` is true when the call runs for a link the browser
  prefetched, ahead of any click. Check it before a side effect a hover must
  not cause, such as counting a view.
- `rsckit.Drafting(ctx)` is true when the call renders for an editor in draft
  mode (engine 0.51, `draftMode()` from `@rsc-kit/core/draft`), so a handler
  may answer with what is not published yet. A route guard is asked it on the
  same context. Both are believed only past the secret.

  ```go
  if rsckit.Drafting(ctx) {
  	return p.store.Latest(ctx, slug)
  }
  return p.store.Published(ctx, slug)
  ```
- `rsckit.ClientUserAgent(ctx)` is the visitor's browser, from
  `X-Rsc-Client-User-Agent`, for a log or an audit entry. `r.UserAgent()` is
  the renderer's runtime. Empty with no visitor.
- A panic becomes an error for that one call. It does not take down the
  server, and every other render in flight survives it — including a panic
  in a result's own `MarshalJSON`. The panic is logged with its stack
  through `rsckit.Logger` (the standard logger unless you set it).

## Go in front

The renderer can face the internet and forward what it does not own to
`RSC_BACKEND` — a Go route, a webhook, an upload. A dynamic root route in the
app (`[team]/[app]`) does own `/gitlab/connect`, so name the prefixes Go answers
with `rscKit({ backendPaths: ['/auth', '/github', '/gitlab'] })` and they are
forwarded before any page is asked. Or Go faces it:
`NewRenderer(url)` is a streaming reverse proxy (`NewUnixRenderer(path)` for
a renderer on a unix socket), `NewHandler(renderer, callback, path)` routes the
callback path to the endpoint and everything else to it, and both honour the
markers that keep a url neither side owns from bouncing between them.

Your own routes - a form post, an upload, anything that changes state with the
visitor's cookie - need cross-site request forgery protection, and Go 1.25 has
it without a token: wrap them in `http.NewCrossOriginProtection().Handler(mux)`.
It refuses a cross-site browser request by `Sec-Fetch-Site` (or `Origin` against
`Host`) and lets callers that are not browsers through, so a webhook still
arrives. The callback endpoint needs none: it is answered only with the shared
secret, which a browser cannot be made to send.

A Content-Security-Policy for the pages is the renderer's:
`rscKit({ contentSecurityPolicy: {} })` sends one on every page, allowing the
page's own inline code by hash, or by a nonce that React puts on what it
streams. Do not wrap the renderer in a Go middleware that sets its own policy:
React never sees that nonce, so every streamed page is refused, and two
policies are both enforced. Your own routes can carry whatever policy they
like.

## Laravel Go

An app on Laravel Go mounts the endpoint with
`github.com/rsc-kit/go/laravelgo`, a module of its own so that an app on plain
`net/http` never downloads Laravel Go:

```sh
go get github.com/rsc-kit/go/laravelgo
```

Laravel Go reads `.env` into its config, not the process environment, so the
endpoint is built in the app's services, where `env` is:

```go
// services/services.go
type Services struct{ RSC http.Handler }

func New(env *config.Env, app *laravel.App) *Services {
	endpoint, err := rsckit.NewCallbackHandler(rsc.Registry(), env.String("RSC_HOST_CALL_SECRET", ""))
	if err != nil {
		panic(err)
	}

	return &Services{RSC: endpoint}
}

// routes/web.go
laravelgo.Mount(route, func(ctx context.Context) http.Handler { return services.From(ctx).RSC })
```

`Mount` registers `POST /__rsc/host-call` in the web group, so a call runs
with the visitor's session and user, and without CSRF verification, which
would refuse it: the caller holds the shared secret, which a browser cannot be
made to send. A function reads the
user from its context as any Laravel Go handler does, `auth.User[models.User](ctx)`;
what needs the request itself gets it with `laravelgo.Request(ctx)`:

```go
reg.HandleAction("Auth.login", func(ctx context.Context, in Credentials) error {
	if err := auth.Attempt(laravelgo.Request(ctx), in.Email, in.Password, false); err != nil {
		return rsckit.InvalidField("email", "These credentials do not match our records.")
	}

	return rsckit.Redirect("/dashboard")
}, rsckit.Public)

reg.Middleware("auth", func(ctx context.Context, _ string) error {
	if !auth.Check(ctx) {
		return rsckit.Redirect("/login")
	}

	return nil
})
```

Do not mount the endpoint with `route.Handle`. A standard handler runs after
Laravel Go's middleware has returned and the session is saved, so a login, or
anything else an action writes to the session, is lost while the call answers
200. `Mount` hands its response back once the call has decided its status, so
an action's writes are saved, and a batch of reads still streams each answer
as it finishes.

## Conformance

`cmd/conformance` serves the functions rsc-kit's conformance suite calls,
written with this package's ordinary API, and CI runs the suite against it on
every change: empty lists, times, every refusal, not-found, redirects,
revalidation, batches, guards and the secret, with each value checked against
the type the manifest declares. To run it locally:

```sh
go run ./cmd/conformance -manifest /tmp/rsc-host.json &
npx -y -p @rsc-kit/core rsc-kit-conformance \
  --endpoint http://127.0.0.1:8123/__rsc/host-call --secret test --manifest /tmp/rsc-host.json \
  --calls "go run ./cmd/conformance -calls"
```

## Tests

`go test ./...` covers the contract from this side. The end-to-end proof — a
real page rendered by the engine with data, guards, actions and batches from a
Go server — lives with the engine, in
[`packages/core/tests/js/goAdapter*.test.ts`](https://github.com/rsc-kit/rsc-kit/tree/main/packages/core/tests/js),
which build a host server on this module, run it and render against it. A
contract change is released here first, and the engine's fixture follows.

Guides, the contract every backend answers, and a runnable example at
[docs.rsc-kit.dev/hosts/go](https://docs.rsc-kit.dev/hosts/go).

// Package rsckit lets a Go server host an rsc-kit application.
//
// The division of labour is the point. The JS process renders — it owns
// routing, the header protocol, partial navigation, prerendered variants and
// PPR, all of which are subtle and all of which @rsc-kit/core/host already
// implements. Go owns the request: sessions, auth, the database. A server
// component reaches Go by calling rpc(), which arrives here as an ordinary
// POST.
//
// That is the whole adapter. There is no frame protocol to implement, because
// the thing that made one necessary — a callback channel over a raw socket —
// is an HTTP endpoint instead.
//
//	reg := rsckit.NewRegistry()
//	reg.Register("Orders.recent", func(ctx context.Context, args rsckit.Args) (any, error) {
//	    var limit int
//	    if err := args.Bind(&limit); err != nil {
//	        return nil, err
//	    }
//	    return db.RecentOrders(ctx, limit)
//	})
package rsckit

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SecretHeader carries the shared secret on every host call. The JS side sends
// it from httpHostCalls; this side refuses anything without it.
const SecretHeader = "X-Rsc-Host-Secret"

// Args are the arguments a server component passed to rpc(), still encoded.
//
// They stay as raw JSON until a function says what it wants them to be, so a
// registry can hold functions of different shapes without reflection.
type Args []json.RawMessage

// Bind decodes positional arguments into the given pointers.
//
// Extra arguments are ignored — a component passing more than the function
// reads is not an error worth failing a render over. Missing ones are, because
// the alternative is a zero value that looks like data.
func (a Args) Bind(targets ...any) error {
	if len(targets) > len(a) {
		return fmt.Errorf("host call wants %d argument(s), got %d", len(targets), len(a))
	}

	for i, target := range targets {
		if err := json.Unmarshal(a[i], target); err != nil {
			return fmt.Errorf("argument %d: %w", i, err)
		}
	}

	return nil
}

// Len reports how many arguments were passed.
func (a Args) Len() int { return len(a) }

// Func is a function a server component can call.
type Func func(ctx context.Context, args Args) (any, error)

// Guard is a route middleware: something that must hold before anything at
// or below a directory renders.
//
// A route.ts names guards in this host's vocabulary, and the renderer asks
// for them by name before rendering - including before serving a page it
// froze at build time. The param is what follows the colon in the name:
// "can:manage-users" reaches the guard registered as "can" with
// "manage-users"; "throttle:60,1" with "60,1"; "auth" with "".
//
// Return nil to let the render go ahead. Anything else refuses it, and the
// error decides how: Unauthenticated answers 401, Redirect sends the visitor
// to sign in, Refuse(429, ...) keeps a throttle's own status, and an
// ordinary error is a 500. There is no way to refuse quietly, on purpose.
type Guard func(ctx context.Context, param string) error

// MiddlewareFunction is the reserved name the renderer asks route guards on.
// It is answered by the registry itself, never registered by an app.
const MiddlewareFunction = "__rsc.middleware"

// Registry holds the functions this host answers.
//
// Safe for concurrent use: registration usually happens at startup, but a
// render calls into it from whatever goroutine is serving the callback, and
// several renders are in flight at once.
type Registry struct {
	mu      sync.RWMutex
	fns     map[string]Func
	guards  map[string]Guard
	actions map[string]map[string]string
	// standings are who may call each action - see Guarded and Public - and
	// actionGuards the checks a guarded one runs before its arguments are
	// bound.
	standings    map[string]string
	actionGuards map[string][]ActionGuard
	// sigs are the types of what Handle registered; typeDefs the named
	// struct types they refer to.
	sigs     map[string]Signature
	typeDefs *defs
	// validates are the functions that stop before writing when a call is
	// a check - see Validates.
	validates map[string]bool
	// forms are the structs Handle's functions are filled from; browser the
	// ones a form checks before sending - see CheckInBrowser.
	forms   map[string]reflect.Type
	browser map[string]FormSchema
	// buildCalls are the arguments the manifest command answers a build's
	// calls with - see BuildCalls.
	buildCalls []string

	// Versions a page refreshes on - see changed.go. moved is closed by each
	// Changed in this process, waking a ChangedFunction call being held.
	versionsMu sync.Mutex
	versions   VersionStore
	moved      chan struct{}
	// listening is true while a WakeOn listener is connected: a held
	// ChangedFunction call then waits for it rather than reading the store
	// every ChangedPoll.
	listening atomic.Bool
	// waiters are the ChangedFunction calls held here; polling is whether
	// the one poller that answers them all is running.
	waiters map[*waiter]struct{}
	polling bool

	// The purge Changed sends to a CDN - see purge.go. purgerSet is whether
	// SetPurger chose it, nil included, over CDN_PURGE_URL's default.
	purgeMu   sync.Mutex
	purger    Purger
	purgerSet bool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		fns:     make(map[string]Func),
		guards:  make(map[string]Guard),
		actions: make(map[string]map[string]string),
		sigs:    make(map[string]Signature),

		standings:    make(map[string]string),
		actionGuards: make(map[string][]ActionGuard),

		validates: make(map[string]bool),
		forms:     make(map[string]reflect.Type),
		browser:   make(map[string]FormSchema),
	}
}

// Validates says the functions named can answer a check: a form asking
// whether its fields would pass before it is submitted. Such a function
// validates its input as it always does, and then, when Checking says the
// call is a check, returns before it writes anything:
//
//	if err := in.validate(); err != nil {
//		return nil, err
//	}
//	if _, checking := rsckit.Checking(ctx); checking {
//		return nil, nil
//	}
//
// A pass is a nil result; a failure is the ValidationError a submit would
// return, and the renderer keeps only the fields the form asked about.
// The renderer sends a check to no function this does not name, because one
// that never asks Checking would run the call. It panics on a name not
// registered yet, at startup, where the mistake is.
func (r *Registry) Validates(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, name := range names {
		if _, ok := r.fns[name]; !ok {
			panic(fmt.Sprintf("rsckit: Validates(%q) names no registered function; register it first", name))
		}

		r.validates[name] = true
	}
}

// Checking is the fields a check asks about - every field when the list is
// empty - and whether this call is a check at all. A function Validates
// names returns once its input is validated when it is: nothing it would
// write may be written. See Validates.
func Checking(ctx context.Context) (fields []string, ok bool) {
	fields, ok = ctx.Value(checkingKey).([]string)

	return fields, ok
}

// Middleware registers a guard under the name a route.ts uses for it.
//
// Registering a name twice panics, for the reason Register does.
func (r *Registry) Middleware(name string, guard Guard) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.guards[name]; exists {
		panic(fmt.Sprintf("rsckit: middleware %q registered twice", name))
	}

	r.guards[name] = guard
}

// ActionGuard is a check a server action runs before anything else: before
// its arguments are bound, before validation, before its body. Return the
// context and nil to let the call through; Unauthenticated() refuses as not
// signed in (401), Unauthorized() as not allowed (403), Redirect and Refuse as
// they do anywhere. The visitor's session is the context's, as it is the
// action's.
//
// The context a guard returns is the next guard's, and the last one's is the
// action's: a guard that looked the user up hands them on rather than the
// action looking them up again.
//
//	func signedIn(ctx context.Context) (context.Context, error) {
//		user, err := sessions.User(ctx)
//		if err != nil || user == nil {
//			return ctx, rsckit.Unauthenticated()
//		}
//
//		return context.WithValue(ctx, userKey{}, user), nil
//	}
//
// Derive it from the one given - context.WithValue(ctx, ...) - or return ctx
// as it is. One that is not derived from it is refused as a failure, since
// it would drop the session, the revalidations and the call itself.
type ActionGuard func(ctx context.Context) (context.Context, error)

// Standing is who may call a server action, said where it is registered:
// Guarded with the checks that decide, or Public. There is no third: an
// action is a public endpoint whatever the page that shows its button, so
// one nobody decided about does not compile.
type Standing struct {
	public bool
	guards []ActionGuard
}

// Public is the standing of an action anyone may call, on purpose: a contact
// form, a newsletter sign-up, signing in. The build lists them on every run.
var Public = Standing{public: true}

// Guarded is the standing of an action its guards decide about. They run in
// order before the action, on every call, and the first that refuses stops
// it. At least one: Guarded() with none panics at startup, since it would be
// Public without saying so.
func Guarded(guards ...ActionGuard) Standing {
	if len(guards) == 0 {
		panic("rsckit: Guarded needs at least one guard; an action anyone may call is rsckit.Public")
	}

	for i, guard := range guards {
		if guard == nil {
			panic(fmt.Sprintf("rsckit: Guarded's guard %d is nil", i))
		}
	}

	return Standing{guards: append([]ActionGuard(nil), guards...)}
}

// registerAction records name as a server action with its standing.
//
// The build reads it from rsc-host.json and writes a "use server" module per
// class: "Orders.create" is create in server-actions/orders, and a name with
// no method, "SendInvite", is the default export of server-actions/send-invite.
// A client component imports it and calls it, and the call arrives here under
// name. WriteManifest writes that file.
func (r *Registry) registerAction(name string, fn Func, standing Standing) {
	if !standing.public && len(standing.guards) == 0 {
		panic(fmt.Sprintf("rsckit: action %q has no standing; pass rsckit.Guarded(...) or rsckit.Public", name))
	}

	module, export := actionModule(name)

	r.Register(name, fn)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.actions[module] == nil {
		r.actions[module] = map[string]string{}
	}

	if other, exists := r.actions[module][export]; exists {
		panic(fmt.Sprintf("rsckit: %q and %q are both %s in server-actions/%s", other, name, export, module))
	}

	r.actions[module][export] = name

	if standing.public {
		r.standings[name] = "public"
	} else {
		r.standings[name] = "guarded"
		r.actionGuards[name] = standing.guards
	}
}

// guardAction runs the guards of the action registered under name, if it is
// one, and returns the context the last of them handed on: the action's. A
// public action and an rpc() function get ctx back as it was.
func (r *Registry) guardAction(ctx context.Context, name string) (context.Context, error) {
	r.mu.RLock()
	guards := r.actionGuards[name]
	r.mu.RUnlock()

	for i, guard := range guards {
		next, err := guard(ctx)
		if err != nil {
			return ctx, err
		}

		// What the call put on the context must still be there: a guard
		// that returned context.Background() would hand the action a call
		// with no session, and its revalidations would go nowhere.
		if next == nil || next.Value(revalidateKey) != ctx.Value(revalidateKey) {
			return ctx, fmt.Errorf("rsckit: guard %d of %q returned a context not derived from the one it was given; return ctx, or context.WithValue(ctx, ...)", i, name)
		}

		ctx = next
	}

	return ctx, nil
}

// actionModule is where the build puts an action: the class in kebab case,
// a dotted prefix as folders - "Billing.Invoices.create" is create in
// billing/invoices - and a name with no method the module's default. The
// same rule as Laravel's, so an app reads the same import from either.
func actionModule(name string) (module, export string) {
	parts := strings.Split(name, ".")
	export = "default"

	if len(parts) > 1 {
		export = parts[len(parts)-1]
		parts = parts[:len(parts)-1]
	}

	if !jsIdentifier.MatchString(export) {
		panic(fmt.Sprintf("rsckit: action %q: %q is not a name JavaScript can export", name, export))
	}

	for i, part := range parts {
		kebab := strings.Trim(nonModule.ReplaceAllString(strings.ToLower(hyphenBeforeUpper(part)), "-"), "-")

		if kebab == "" {
			panic(fmt.Sprintf("rsckit: action %q has an empty class name", name))
		}

		parts[i] = kebab
	}

	return strings.Join(parts, "/"), export
}

// hyphenBeforeUpper is Laravel's Str::kebab, /(.)(?=[A-Z])/: a hyphen before
// every capital but the first, so CLI is c-l-i on both backends. Go's regexp
// has no lookahead, and (.)([A-Z]) consumed the capital it matched - CLI was
// c-li, an import Laravel never writes.
func hyphenBeforeUpper(s string) string {
	var b strings.Builder

	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte('-')
		}

		b.WriteRune(r)
	}

	return b.String()
}

var (
	jsIdentifier = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
	nonModule    = regexp.MustCompile(`[^a-z0-9]+`)
)

// Manifest is what the build reads from rsc-host.json.
type Manifest struct {
	// Actions maps each module - a class, its path under server-actions/ -
	// to the names it exports, each to the name it is registered under. The
	// build writes a "use server" module for each.
	Actions map[string]map[string]string `json:"actions"`
	// Functions is every name rpc() may call, sorted; the build turns it
	// into a type, so a misspelt name fails the typecheck.
	Functions []string `json:"functions"`
	// Types are the signatures of the functions registered with Handle, by
	// name; the build types rpc() and the action stubs from them. A function
	// registered with Register has none and stays untyped.
	Types map[string]Signature `json:"types,omitempty"`
	// Defs are the named struct types those signatures refer to, by
	// "$ref": "#/defs/Name". One TypeScript interface each.
	Defs map[string]Schema `json:"defs,omitempty"`
	// Validates are the functions that can answer a check without running,
	// sorted - see Registry.Validates.
	Validates []string `json:"validates,omitempty"`
	// Schemas are the inputs a form checks in the browser - see
	// Registry.CheckInBrowser.
	Schemas map[string]FormSchema `json:"schemas,omitempty"`
	// Calls are the arguments that make the command which wrote this answer a
	// build's rpc() calls instead - see Registry.BuildCalls.
	Calls []string `json:"calls,omitempty"`
	// Standings are who may call each action, by name: "guarded" or
	// "public". The build refuses a manifest that leaves an action out.
	Standings map[string]string `json:"standings"`
}

// Manifest lists what this registry offers the app.
func (r *Registry) Manifest() Manifest {
	r.mu.RLock()
	actions := make(map[string]map[string]string, len(r.actions))
	for module, exports := range r.actions {
		actions[module] = make(map[string]string, len(exports))
		for export, name := range exports {
			actions[module][export] = name
		}
	}
	var types map[string]Signature
	if len(r.sigs) > 0 {
		types = make(map[string]Signature, len(r.sigs))
		for name, sig := range r.sigs {
			types[name] = sig
		}
	}

	var named map[string]Schema
	if r.typeDefs != nil && len(r.typeDefs.schemas) > 0 {
		named = make(map[string]Schema, len(r.typeDefs.schemas))
		for name, schema := range r.typeDefs.schemas {
			named[name] = schema
		}
	}
	var validates []string
	for name := range r.validates {
		validates = append(validates, name)
	}
	sort.Strings(validates)
	var schemas map[string]FormSchema
	if len(r.browser) > 0 {
		schemas = make(map[string]FormSchema, len(r.browser))
		for name, schema := range r.browser {
			schemas[name] = schema
		}
	}
	calls := append([]string(nil), r.buildCalls...)
	standings := make(map[string]string, len(r.standings))
	for name, standing := range r.standings {
		standings[name] = standing
	}
	r.mu.RUnlock()

	return Manifest{Actions: actions, Functions: r.Names(), Types: types, Defs: named, Validates: validates, Schemas: schemas, Calls: calls, Standings: standings}
}

// WriteManifest writes rsc-host.json where the build looks for it - the
// project root, beside vite.config.ts.
//
// Run it before each build and dev start - rscKit({ hostManifest }) does - so
// it cannot go stale: a stale one names a function since renamed, and nothing
// fails until the browser calls it. A registry with no actions writes an
// empty object, so a removed action disappears from the generated module.
func (r *Registry) WriteManifest(path string) error {
	data, err := json.MarshalIndent(r.Manifest(), "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// runGuards answers the renderer's reserved call: every guard named, in
// order, outermost first, stopping at the first refusal - an outer guard
// saying no means the inner one should never have been asked.
//
// A name nothing here answers to is a refusal, not a pass. A route that
// declares a guard this host does not have is a check that silently does not
// happen, and the only safe reading of that is no.
func (r *Registry) runGuards(ctx context.Context, args Args) (any, error) {
	var names []string
	if err := args.Bind(&names); err != nil {
		return nil, err
	}

	// The page, sent beside the names since engine 0.30.50.
	if args.Len() > 1 {
		var page Page
		if err := json.Unmarshal(args[1], &page); err == nil {
			if page.Params == nil {
				page.Params = map[string]string{}
			}

			ctx = context.WithValue(ctx, pageKey, page)
		}
	}

	for _, full := range names {
		name, param, _ := strings.Cut(full, ":")

		r.mu.RLock()
		guard, ok := r.guards[name]
		r.mu.RUnlock()

		if !ok {
			return nil, fmt.Errorf("route middleware %q is declared and this host has no guard named %q; registered: %v",
				full, name, r.GuardNames())
		}

		if err := guard(ctx, param); err != nil {
			return nil, err
		}
	}

	return true, nil
}

// GuardNames lists the middleware this host answers to.
func (r *Registry) GuardNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.guards))
	for name := range r.guards {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

// Register adds a function under the name server components call it by.
//
// Registering the same name twice panics rather than overwriting. A silent
// overwrite is the kind of thing that survives a refactor and then answers the
// wrong query in production.
func (r *Registry) Register(name string, fn Func) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if name == MiddlewareFunction {
		panic(fmt.Sprintf("rsckit: %q is reserved; register guards with Middleware", name))
	}

	if name == ChangedFunction {
		panic(fmt.Sprintf("rsckit: %q is reserved; it is answered by the registry, and Changed moves a version", name))
	}

	if _, exists := r.fns[name]; exists {
		panic(fmt.Sprintf("rsckit: host function %q registered twice", name))
	}

	r.fns[name] = fn
}

// Names lists what is registered, sorted: the manifest's functions.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.fns))
	for name := range r.fns {
		names = append(names, name)
	}

	sort.Strings(names)

	return names
}

func (r *Registry) lookup(name string) (Func, bool) {
	if name == MiddlewareFunction {
		return r.runGuards, true
	}

	if name == ChangedFunction {
		return r.runChanged, true
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	fn, ok := r.fns[name]

	return fn, ok
}

type ctxKey int

const (
	headerKey ctxKey = iota
	revalidateKey
	checkingKey
	cookieKey
	clientIPKey
	clientUserAgentKey
	pageKey
	prefetchKey
	draftKey
)

// ClientIPHeader carries the visitor's address on every host call the
// renderer makes for a request: the peer its server saw, or, when
// RSC_TRUST_FORWARDED says N proxies of its own stand in front (1 or true for
// one), the Nth hop of X-Forwarded-For counted from the right - the one the
// outermost of them appended, never what the visitor wrote.
const ClientIPHeader = "X-Rsc-Client-Ip"

// ClientIP is the address of the visitor the call is being made for - what a
// rate limit keys on. The call itself comes from the renderer, so
// r.RemoteAddr is the renderer's own address and the same for everyone; this
// is the one the renderer sent, believed because the call carried the secret.
//
// Empty when the renderer did not know it: a build-time render, or an engine
// before 0.30.50.
func ClientIP(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey).(string)

	return ip
}

// PageHeader carries the page an action was posted from, as JSON
// { url, params }, on every host call the action makes.
const PageHeader = "X-Rsc-Page"

// pageHeader reads PageHeader: a page with a url, or nothing.
func pageHeader(value string) (Page, bool) {
	var page Page
	if value == "" || json.Unmarshal([]byte(value), &page) != nil || page.URL == "" {
		return Page{}, false
	}

	if page.Params == nil {
		page.Params = map[string]string{}
	}

	return page, true
}

// ClientUserAgentHeader carries the visitor's User-Agent on every host call
// the renderer makes for a request.
const ClientUserAgentHeader = "X-Rsc-Client-User-Agent"

// ClientUserAgent is the User-Agent of the visitor the call is being made for
// - what a log, a list of signed-in devices or an audit entry records. The
// call's own, r.UserAgent(), is the renderer's runtime and the same for
// everyone; this is the one the renderer sent, believed because the call
// carried the secret.
//
// Empty when the renderer did not send one: a build-time render, a page
// stored for everyone, or an engine before 0.35.0.
func ClientUserAgent(ctx context.Context) string {
	agent, _ := ctx.Value(clientUserAgentKey).(string)

	return agent
}

// PrefetchHeader marks every host call a prefetch's render makes: a page the
// visitor has not opened yet, fetched as its link came into view or was
// hovered.
const PrefetchHeader = "X-Rsc-Prefetch"

// Prefetching says whether the call is for a prefetch. Its guards still run
// and its reads still answer, but nothing it does should be kept: a sign-in
// guard that remembers where the visitor was going remembered a settings link
// scrolled past after logout, and the next sign-in landed there. A session
// store asks before saving, as does any write of the app's own:
//
//	if !rsckit.Prefetching(ctx) {
//		sess.Put("intended", page.URL)
//	}
//
// A cookie set during one is dropped by the renderer. False outside a host
// call, and believed only past the secret.
func Prefetching(ctx context.Context) bool {
	prefetch, _ := ctx.Value(prefetchKey).(bool)

	return prefetch
}

// DraftHeader marks every host call made for an editor in draft mode: the
// renderer checked their signed cookie before sending it. Since engine 0.51.
const DraftHeader = "X-Rsc-Draft"

// Drafting says whether the call is for an editor in draft mode, who may be
// shown what is not published yet. The renderer keeps the answer for them
// alone, so it is never served to anyone else:
//
//	q := "SELECT * FROM posts WHERE published_at IS NOT NULL"
//	if rsckit.Drafting(ctx) {
//		q = "SELECT * FROM posts"
//	}
//
// A route guard is asked it too. False outside a host call, and believed
// only past the secret.
func Drafting(ctx context.Context) bool {
	draft, _ := ctx.Value(draftKey).(bool)

	return draft
}

// Page is what a route guard is asked about: the url the visitor asked for,
// as they typed it, and the params its route matched.
type Page struct {
	URL    string            `json:"url"`
	Params map[string]string `json:"params"`
}

// PageFrom is the page a guard is running for, or the page the action a
// handler is running for was posted from. The call is a POST from the
// renderer, so the request it arrives on says nothing about the page; this is
// what the renderer sent beside it.
//
// False where there is none - a read, a call from no page, an engine before
// 0.44 for an action - and a check that needs one should refuse rather than
// pass without it. The url is the caller's choice, as a POST's is: authorize
// the record a param names, never take the page as having done it.
func PageFrom(ctx context.Context) (Page, bool) {
	page, ok := ctx.Value(pageKey).(Page)

	return page, ok
}

// HeadersFrom returns the render request's forwarded headers — the cookie and
// authorization of the person the page is being rendered for.
//
// This is what makes a host call run as that visitor rather than as nobody:
// pass these to whatever reads a session and the answer is theirs. Empty
// during a build-time render, which has no visitor and should not have one.
func HeadersFrom(ctx context.Context) http.Header {
	// A copy: the calls in a batch run concurrently and share one set, so a
	// function that set a header on what it was handed raced its siblings.
	if h, ok := ctx.Value(headerKey).(http.Header); ok {
		return h.Clone()
	}

	return http.Header{}
}

// Revalidate marks a region as stale, so the answer to an action can carry the
// re-rendered parts instead of telling the browser to ask again.
func Revalidate(ctx context.Context, targets ...string) {
	if box, ok := ctx.Value(revalidateKey).(*revalidations); ok {
		box.add(targets...)
	}
}

// SetCookie puts a cookie on the answer to this call, and the renderer puts it
// on the page's response - how a login keeps its session:
//
//	rsckit.SetCookie(ctx, &http.Cookie{Name: "session", Value: id, Path: "/", HttpOnly: true})
//
// From a call answered on its own: an action, or a guard. A call in a batch -
// a read - has had its response headers sent before it ran, so a cookie set
// there cannot go anywhere; it is logged, once, rather than dropped silently.
func SetCookie(ctx context.Context, cookie *http.Cookie) {
	box, ok := ctx.Value(cookieKey).(*cookieBox)
	if !ok {
		lateCookie.Do(func() {
			logf("rsckit: SetCookie(%q) in a batched call is dropped: a batch's headers are sent before its calls run. Set cookies from an action.", cookie.Name)
		})

		return
	}

	box.mu.Lock()
	defer box.mu.Unlock()
	box.cookies = append(box.cookies, cookie)
}

var lateCookie sync.Once

type cookieBox struct {
	mu      sync.Mutex
	cookies []*http.Cookie
}

type revalidations struct {
	mu      sync.Mutex
	targets []string
}

func (r *revalidations) add(targets ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.targets = append(r.targets, targets...)
}

func (r *revalidations) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	// A copy, so a Revalidate from a goroutine that outlived its function
	// cannot race the reply being written.
	return append([]string(nil), r.targets...)
}

type callRequest struct {
	Function string            `json:"function"`
	Args     []json.RawMessage `json:"args"`
	// A batch: several calls the renderer issued in one tick of a render,
	// run concurrently and answered as each finishes. Set instead of Function.
	Calls []callRequest `json:"calls"`
	// A check rather than a run: the fields to validate, every one when the
	// list is empty. Absent on an ordinary call - see Registry.Validates.
	Validate *[]string `json:"validate"`
	// A probe: run the action's guards as the request stands and nothing
	// else - no binding, no validation, no body. createTestApp().anonymous()
	// sends one with no cookie, to list the actions a stranger gets past.
	Probe bool `json:"probe"`
}

// batchLine is one answer inside a batch, written the moment its call has
// finished: the call's position in the batch, the status it would have had
// on its own, and the reply. One JSON line each, in order of completion.
type batchLine struct {
	Index  int `json:"index"`
	Status int `json:"status"`
	callReply
}

// callReply is the wire shape, the same one Laravel answers with. Every
// outcome has its own field so the renderer never reads a message to tell an
// invalid form from a broken server, or a redirect from a result.
type callReply struct {
	Result           any                 `json:"result,omitempty"`
	Probe            string              `json:"probe,omitempty"`
	Error            string              `json:"error,omitempty"`
	Revalidate       []string            `json:"revalidate,omitempty"`
	ValidationErrors map[string][]string `json:"validationErrors,omitempty"`
	Unauthenticated  bool                `json:"unauthenticated,omitempty"`
	Unauthorized     bool                `json:"unauthorized,omitempty"`
	Redirect         string              `json:"redirect,omitempty"`
	RedirectStatus   int                 `json:"redirectStatus,omitempty"`
	RefusalStatus    int                 `json:"refusalStatus,omitempty"`
	// RefusalData is what a refusal carries for the page to act on - the
	// records blocking a delete. The renderer raises the call's refusal as
	// the action client's own refuse(), so it reaches the page as
	// result.refusal, checked against the action's .refusal(schema).
	RefusalData any `json:"refusalData,omitempty"`
	// RefusalRetryAfter is a 429's wait in seconds. The renderer answers the
	// action's own 429 with it as Retry-After, for a CDN in front to read.
	RefusalRetryAfter int `json:"refusalRetryAfter,omitempty"`
	// Debug says where an unexpected failure happened, for the renderer to
	// show beside its own stack. Only when the handler's Debug is on.
	Debug *debugInfo `json:"debug,omitempty"`
}

type debugInfo struct {
	Type    string   `json:"type"`
	Message string   `json:"message"`
	Trace   []string `json:"trace"`
}

// ValidationError refuses the input, naming the fields and what is wrong with
// each. Return it from a host function — `return nil, rsckit.Invalid(...)` —
// and the form shows each message under its own input.
//
// It is not the call failing. A failure is a 500 the visitor should never
// cause; this is the ordinary answer to a form that was filled in wrongly, and
// it travels as its own field so the two are never confused.
type ValidationError struct {
	Errors map[string][]string
}

func (e *ValidationError) Error() string {
	fields := make([]string, 0, len(e.Errors))
	for field := range e.Errors {
		fields = append(fields, field)
	}

	sort.Strings(fields)

	return "invalid input: " + strings.Join(fields, ", ")
}

// Invalid builds a refusal from field names to messages.
//
// The shape is deliberately the one every host here already speaks — Laravel's
// own $e->errors(), the socket protocol's validation_errors, and what a
// Standard Schema result is converted into. Dot-joined for a nested field
// ("address.city"), the empty string for a message about the form rather than
// any one field.
func Invalid(errors map[string][]string) error {
	return &ValidationError{Errors: errors}
}

// InvalidField is the single-field case, which is most of them.
func InvalidField(field string, messages ...string) error {
	return &ValidationError{Errors: map[string][]string{field: messages}}
}

// AuthenticationError says the caller has no session. The render answers 401,
// the way it would if a JavaScript guard had thrown ServerAuthenticationError.
type AuthenticationError struct{ Message string }

func (e *AuthenticationError) Error() string { return e.Message }

// Unauthenticated refuses a call from nobody. The message is optional.
func Unauthenticated(message ...string) error {
	return &AuthenticationError{Message: first(message, "Unauthenticated.")}
}

// AuthorizationError says the caller has a session and still may not. 403.
type AuthorizationError struct{ Message string }

func (e *AuthorizationError) Error() string { return e.Message }

// Unauthorized refuses a call from someone who is signed in and not allowed.
func Unauthorized(message ...string) error {
	return &AuthorizationError{Message: first(message, "This action is unauthorized.")}
}

// RedirectError sends the visitor somewhere else - to sign in, usually.
//
// It travels as a 200 with the destination in the body, never as a 3xx: an
// HTTP client follows a redirect transparently, so a real one would send the
// host call itself to the destination and hand whatever it found back to the
// render as the function's result.
type RedirectError struct {
	Location string
	// Status the browser is redirected with. 0 means 307, which keeps the
	// method - a POSTed form stays a POST if it is redirected somewhere that
	// expects one.
	Status int
}

func (e *RedirectError) Error() string { return "redirect to " + e.Location }

// Redirect answers a call by sending the visitor to location instead.
func Redirect(location string, status ...int) error {
	return &RedirectError{Location: location, Status: firstInt(status, 0)}
}

// RefusalError refuses with a status the guard chose - a throttle's 429, a
// signed-url check's 403 - rather than the 500 an ordinary error becomes.
// Collapsing them makes a rate-limited visitor indistinguishable from a broken
// server, in the logs and to the person looking at it.
type RefusalError struct {
	Status  int
	Message string
	// Data is what the page can act on beside the message: the records
	// blocking a delete. Nil for a refusal that says only why. See RefuseWith.
	Data any
	// RetryAfter is how long a rate-limited caller should wait. Sent only
	// with a 429, in whole seconds rounded up; zero sends none. See RefuseFor.
	RetryAfter time.Duration
}

func (e *RefusalError) Error() string { return e.Message }

// Refuse answers with status, and says why.
func Refuse(status int, message string) error {
	if message == "" {
		message = http.StatusText(status)
	}

	return &RefusalError{Status: status, Message: message}
}

// RefuseFor refuses a call that came too often, with a 429 that says how long
// to wait:
//
//	if wait := limiter.Wait(rsckit.ClientIP(ctx)); wait > 0 {
//		return rsckit.RefuseFor(wait, "Too many attempts.")
//	}
//
// The action answers 429 with the wait as Retry-After, which a CDN in front of
// the app can read. It is sent in whole seconds, rounded up so that nobody is
// told to come back early. A wait of zero or less sends none.
func RefuseFor(wait time.Duration, message string) error {
	refusal := Refuse(http.StatusTooManyRequests, message).(*RefusalError)
	refusal.RetryAfter = wait

	return refusal
}

// RefuseWith refuses with a message for the person asking and data the page
// can act on - what is blocking a delete, as links:
//
//	if len(attached) > 0 {
//		return rsckit.RefuseWith(http.StatusConflict, "Still in use", map[string]any{"blockers": attached})
//	}
//
// The message is shown as it is, never replaced by a generic one; the data
// reaches the page as the action's result.refusal, once the action's
// .refusal(schema) has checked it. A status of 0 is 409 Conflict.
func RefuseWith(status int, message string, data any) error {
	if status == 0 {
		status = http.StatusConflict
	}

	refusal := Refuse(status, message).(*RefusalError)
	refusal.Data = data

	return refusal
}

func first(values []string, fallback string) string {
	if len(values) > 0 && values[0] != "" {
		return values[0]
	}

	return fallback
}

func firstInt(values []int, fallback int) int {
	if len(values) > 0 && values[0] != 0 {
		return values[0]
	}

	return fallback
}

// ErrNoSecret is returned by NewCallbackHandler when built without one.
var ErrNoSecret = errors.New("rsckit: a callback handler needs a shared secret")

// CallbackHandler answers host calls from the JS renderer.
//
// Mount it where only the renderer can reach it, and give it the same secret
// httpHostCalls was given. It is not a public endpoint: it runs functions by
// name, and nothing in front of it is doing the app's routing or authorization.
type CallbackHandler struct {
	registry *Registry
	secret   []byte
	// previous is the secret a rotation is moving away from, answered as
	// well while RSC_HOST_CALL_SECRET_PREVIOUS names it: the renderers keep
	// sending it until each has rolled to the new one.
	previous []byte

	// ForwardHeaders are copied from the call onto the context a function
	// sees. Defaults to cookie and authorization, matching the JS side.
	ForwardHeaders []string

	// Debug sends where an unexpected failure happened with its answer: the
	// error's type, and for a panic the frames it unwound, so the renderer's
	// error points at the Go that failed rather than only at the rpc() call.
	// Development only - a trace names files and functions. Defaults to
	// RSC_DEBUG=1 in the environment.
	Debug bool
}

// NewCallbackHandler builds the endpoint the renderer calls back into.
func NewCallbackHandler(registry *Registry, secret string) (*CallbackHandler, error) {
	if secret == "" {
		return nil, ErrNoSecret
	}

	return &CallbackHandler{
		registry:       registry,
		secret:         []byte(secret),
		previous:       []byte(os.Getenv("RSC_HOST_CALL_SECRET_PREVIOUS")),
		ForwardHeaders: []string{"Cookie", "Authorization"},
		Debug:          os.Getenv("RSC_DEBUG") == "1",
	}, nil
}

// holdsSecret is whether given is the secret, or the previous one while it is
// set. Both are compared every time, so how long it takes does not say which.
// An empty secret matches nothing.
func (h *CallbackHandler) holdsSecret(given []byte) bool {
	current := len(h.secret) > 0 && subtle.ConstantTimeCompare(given, h.secret) == 1
	previous := len(h.previous) > 0 && subtle.ConstantTimeCompare(given, h.previous) == 1

	return current || previous
}

func (h *CallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeReply(w, http.StatusMethodNotAllowed, callReply{Error: "host calls are POST"})

		return
	}

	// ConstantTimeCompare rather than ==: this is a secret being checked on a
	// network endpoint, and its length is already known to anyone who looks at
	// the config.
	// Checked before the comparison, not left to it: ConstantTimeCompare of
	// two empty values is a match, so a handler built without
	// NewCallbackHandler would admit a request that carried no secret.
	given := []byte(r.Header.Get(SecretHeader))
	if !h.holdsSecret(given) {
		writeReply(w, http.StatusForbidden, callReply{Error: "bad or missing host secret"})

		return
	}

	var call callRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&call); err != nil {
		writeReply(w, http.StatusBadRequest, callReply{Error: "malformed host call: " + err.Error()})

		return
	}

	forwarded := http.Header{}
	for _, name := range h.ForwardHeaders {
		// Every value, not the first: an HTTP/2 client may split Cookie
		// across several fields, and Get would keep only one of them.
		for _, v := range r.Header.Values(name) {
			forwarded.Add(name, v)
		}
	}

	ctx := context.WithValue(r.Context(), headerKey, forwarded)

	// Past the secret, so the renderer may be believed about who it is
	// calling for.
	if ip := strings.TrimSpace(r.Header.Get(ClientIPHeader)); ip != "" {
		ctx = context.WithValue(ctx, clientIPKey, ip)
	}

	if agent := strings.TrimSpace(r.Header.Get(ClientUserAgentHeader)); agent != "" {
		ctx = context.WithValue(ctx, clientUserAgentKey, agent)
	}

	if r.Header.Get(PrefetchHeader) == "1" {
		ctx = context.WithValue(ctx, prefetchKey, true)
	}

	if r.Header.Get(DraftHeader) == "1" {
		ctx = context.WithValue(ctx, draftKey, true)
	}

	// The page an action was posted from, since engine 0.44: what PageFrom
	// answers in a handler, as it does in a guard. The caller chose it, as
	// the caller of any POST chooses its url - a handler authorizes what it
	// acts on, whatever page it names.
	if page, ok := pageHeader(r.Header.Get(PageHeader)); ok {
		ctx = context.WithValue(ctx, pageKey, page)
	}

	// The names this call changes, purged from the CDN once it has answered:
	// after the version moved, and without the renderer waiting on the edge.
	pending := &pendingPurge{}
	ctx = context.WithValue(ctx, purgeKey, pending)

	defer func() {
		if tags := pending.take(); len(tags) > 0 {
			go h.registry.purgeNow(context.WithoutCancel(ctx), tags)
		}
	}()

	// A batch: one HTTP request for a page's parallel reads rather than one
	// each. The calls run concurrently, and each is answered the moment it
	// finishes - one JSON line, carrying its index - so a component waiting
	// on a fast read paints while a slow sibling's is still running. Every
	// call is answered as it would have been alone: a refusal in the third
	// is that call's answer, not a reason to leave the fourth unanswered.
	if call.Calls != nil {
		if len(call.Calls) == 0 {
			writeReply(w, http.StatusBadRequest, callReply{Error: "a batch needs a non-empty \"calls\" list"})

			return
		}

		// Each call is a goroutine and, often, a database query. The renderer
		// never sends more than MaxBatch; a body that does is not from it.
		if len(call.Calls) > MaxBatch {
			writeReply(w, http.StatusRequestEntityTooLarge, callReply{
				Error: fmt.Sprintf("a batch carries at most %d calls, this one %d", MaxBatch, len(call.Calls)),
			})

			return
		}

		h.serveBatch(ctx, w, call.Calls)

		return
	}

	// A call with no function is malformed, not a function nobody registered:
	// a backend that answered it 404 would read as "no such function" to
	// someone debugging a body that never named one.
	if call.Function == "" {
		writeReply(w, http.StatusBadRequest, callReply{Error: "a host call needs a \"function\" name"})

		return
	}

	// Answered on its own, so its headers are still unsent: a cookie the
	// function sets - a login - rides on this response.
	cookies := &cookieBox{}
	status, reply := h.dispatch(context.WithValue(ctx, cookieKey, cookies), call, false)

	for _, cookie := range cookies.cookies {
		http.SetCookie(w, cookie)
	}

	writeReply(w, status, reply)
}

// serveBatch answers a batch as NDJSON, each line as its call completes.
func (h *CallbackHandler) serveBatch(ctx context.Context, w http.ResponseWriter, calls []callRequest) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	// A proxy that buffers would hold the fast answer behind the slow one,
	// which is the one thing this shape exists to avoid.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	for i, one := range calls {
		wg.Add(1)

		go func(index int, one callRequest) {
			defer wg.Done()

			status, reply := h.dispatch(ctx, one, true)
			line := batchLineFor(index, status, reply)

			mu.Lock()
			defer mu.Unlock()

			_, _ = w.Write(append(line, '\n'))
			if flusher != nil {
				flusher.Flush()
			}
		}(i, one)
	}

	wg.Wait()
}

// dispatch runs one call and decides its answer. Each call gets its own
// revalidation box, so what one marked stale never rides on another's reply.
func (h *CallbackHandler) dispatch(ctx context.Context, call callRequest, batched bool) (int, callReply) {
	fn, ok := h.registry.lookup(call.Function)
	if !ok {
		// Named, because the JS side deliberately cannot say which function is
		// missing — it does not know what this host registered.
		// With Debug on, the alternatives too. Off, the list is the
		// application's whole callable surface, handed to whoever guessed.
		if !h.Debug && ctx.Value(buildKey) == nil {
			return http.StatusNotFound, callReply{Error: fmt.Sprintf("no host function named %q", call.Function)}
		}

		return http.StatusNotFound, callReply{
			Error: fmt.Sprintf("no host function named %q; registered: %v", call.Function, h.registry.Names()),
		}
	}

	// A check goes only to a function that said it stops before writing;
	// any other would run the call. Never in a batch: the renderer sends a
	// check alone, and one that arrives in a batch is not from it.
	if call.Validate != nil {
		if batched {
			return http.StatusBadRequest, callReply{Error: "a check is sent alone, never in a batch"}
		}

		if !h.registry.canCheck(call.Function) {
			return http.StatusBadRequest, callReply{
				Error: fmt.Sprintf("%q cannot be checked without running; name it in Registry.Validates once it returns when Checking says so", call.Function),
			}
		}

		ctx = context.WithValue(ctx, checkingKey, append([]string{}, (*call.Validate)...))
	}

	box := &revalidations{}
	ctx = context.WithValue(ctx, revalidateKey, box)

	// A probe asks whether the guards let this caller through, and is
	// answered by them alone: a body that ran on one would write for a
	// stranger, and look like a pass. Alone, as a check is.
	if call.Probe {
		if batched {
			return http.StatusBadRequest, callReply{Error: "a probe is sent alone, never in a batch"}
		}

		if _, err := h.registry.guardAction(ctx, call.Function); err != nil {
			return replyFor(err)
		}

		return http.StatusOK, callReply{Probe: "passed"}
	}

	// The action's guards, before its arguments are bound: a stranger is
	// turned away before anything they sent is read.
	result, err := func() (any, error) {
		ctx, err := h.registry.guardAction(ctx, call.Function)
		if err != nil {
			return nil, err
		}

		return h.call(ctx, call.Function, fn, call.Args)
	}()
	if err != nil {
		status, reply := replyFor(err)

		// A refusal is an answer and needs no trace; a failure is a bug,
		// and its whereabouts are the whole of the next step.
		if status == http.StatusInternalServerError && reply.RefusalStatus == 0 {
			// Said here, because the reply no longer says it: an error's
			// text is a driver's, with the host and the user it tried, and it
			// went to the renderer whatever Debug was. A panic has been
			// logged already, with its stack.
			var panic *panicked
			if !errors.As(err, &panic) {
				logf("rsckit: host function %q failed: %v", call.Function, err)
			}

			switch {
			case h.Debug:
				reply.Debug = debugFor(call.Function, err)
			case ctx.Value(buildKey) == nil:
				reply.Error = "Server Error"
			}
		}

		// What it marked stale before redirecting goes with the redirect:
		// Revalidate(ctx, "all") then Redirect("/settings") is how an action
		// that changed a layout's data says so, and dropped here the layout
		// kept what it showed. A refusal changed nothing, so carries nothing.
		if reply.Redirect != "" {
			reply.Revalidate = box.all()
		}

		return status, reply
	}

	// A check wrote nothing, so it changed nothing: what a passing one
	// answers is a pass, whatever the function returned.
	if call.Validate != nil {
		return http.StatusOK, callReply{}
	}

	return http.StatusOK, callReply{Result: result, Revalidate: box.all()}
}

func (r *Registry) canCheck(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.validates[name]
}

// replyFor turns what a function returned into the answer on the wire.
//
// A refusal is an answer, not a failure: each kind has its own status and its
// own field, so the renderer can tell them apart without parsing a message.
// Only an error that is none of these is the 500 the visitor did not cause.
func replyFor(err error) (int, callReply) {
	var (
		invalid  *ValidationError
		noone    *AuthenticationError
		mayNot   *AuthorizationError
		redirect *RedirectError
		refused  *RefusalError
	)

	switch {
	case errors.As(err, &invalid):
		// An empty refusal still has to arrive as one. validationErrors is
		// omitted when empty, and a bare 422 reads as a failed call.
		if len(invalid.Errors) == 0 {
			return http.StatusUnprocessableEntity, callReply{ValidationErrors: map[string][]string{"": {"The given data was invalid."}}}
		}

		return http.StatusUnprocessableEntity, callReply{ValidationErrors: invalid.Errors}
	case errors.As(err, &noone):
		return http.StatusUnauthorized, callReply{Unauthenticated: true, Error: noone.Message}
	case errors.As(err, &mayNot):
		return http.StatusForbidden, callReply{Unauthorized: true, Error: mayNot.Message}
	case errors.As(err, &redirect):
		// Nowhere to go is not a redirect. Answered as one it would be a 200
		// with an empty body - a successful null - and a refusal would read as
		// the call succeeding: Redirect(r.URL.Query().Get("next")) with no next.
		if redirect.Location == "" {
			return http.StatusInternalServerError, callReply{Error: "redirect with no location"}
		}

		return http.StatusOK, callReply{Redirect: redirect.Location, RedirectStatus: redirect.Status}
	case errors.As(err, &refused):
		// A refusal is a 4xx or a 5xx. Anything else - Refuse(0, ...) -
		// would reach WriteHeader and panic, losing the reason.
		if refused.Status < 400 || refused.Status > 599 {
			return http.StatusInternalServerError, callReply{Error: fmt.Sprintf("refused with %d, which is not a refusal status: %s", refused.Status, refused.Message)}
		}

		reply := callReply{Error: refused.Message, RefusalStatus: refused.Status, RefusalData: refused.Data}
		if refused.Status == http.StatusTooManyRequests && refused.RetryAfter > 0 {
			reply.RefusalRetryAfter = int(math.Ceil(refused.RetryAfter.Seconds()))
		}

		return refused.Status, reply
	}

	return http.StatusInternalServerError, callReply{Error: err.Error()}
}

// call runs the function, turning a panic into an error.
//
// A panicking host function would otherwise take down the whole server, and
// with it every other render in flight — for what is, from the renderer's
// point of view, one component failing to fetch.
func (h *CallbackHandler) call(ctx context.Context, name string, fn Func, args Args) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			// Logged here, with the stack: the renderer is told only that it
			// panicked, and without this nobody could find out where.
			logf("rsckit: host function %q panicked: %v\n%s", name, r, debug.Stack())
			err = &panicked{value: r, frames: framesHere()}
		}
	}()

	return fn(ctx, args)
}

// MaxBatch is the most calls one batch may carry - the renderer's own limit.
const MaxBatch = 50

// marshal encodes v, turning a failure - an error, or a panic in a result's
// own MarshalJSON - into an error. encoding/json re-panics what it did not
// raise itself, and in a batch that happens on a goroutine net/http never
// started: nothing would recover it, and the whole server would go down.
func marshal(v any) (out []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("encoding the result panicked: %v", r)
		}
	}()

	return json.Marshal(v)
}

// batchLineFor is one batch answer, always a line: a result that cannot be
// encoded is that call's 500, not the end of the batch or the process.
func batchLineFor(index, status int, reply callReply) []byte {
	line, err := marshal(batchLine{Index: index, Status: status, callReply: reply})
	if err != nil {
		logf("rsckit: batch call %d: %v", index, err)
		line, _ = json.Marshal(batchLine{Index: index, Status: http.StatusInternalServerError, callReply: callReply{Error: err.Error()}})
	}

	return line
}

// writeReply encodes before it writes the status. Encoding after meant a
// result that could not be encoded - a NaN, say - went out as a 200 with an
// empty body, and the reason with it went nowhere.
func writeReply(w http.ResponseWriter, status int, reply callReply) {
	body, err := marshal(reply)
	if err != nil {
		logf("rsckit: %v", err)
		status = http.StatusInternalServerError
		body, _ = json.Marshal(callReply{Error: err.Error()})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// Logger receives what the adapter could not answer with: a panic in a host
// function, with its stack, and a result that would not encode. Defaults to
// the standard logger; set it to route these elsewhere.
var Logger = log.Printf

func logf(format string, args ...any) {
	if Logger != nil {
		Logger(format, args...)
	}
}

// panicked is a recovered panic, with the frames it unwound.
type panicked struct {
	value  any
	frames []string
}

func (p *panicked) Error() string { return fmt.Sprintf("host function panicked: %v", p.value) }

// framesHere lists the stack from where a deferred recover runs: the panic
// site and what called it, without the runtime's own frames.
func framesHere() []string {
	pcs := make([]uintptr, 48)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])

	var out []string

	for {
		frame, more := frames.Next()

		if !strings.HasPrefix(frame.Function, "runtime.") {
			out = append(out, fmt.Sprintf("%s:%d %s", frame.File, frame.Line, frame.Function))
		}

		if !more {
			break
		}
	}

	return out
}

// debugFor describes a failure for the renderer: a panic by its frames, an
// error by the chain it wraps - Go errors carry no stack, so the wrapping
// ("loading orders: query: connection refused") is the trace there is.
func debugFor(function string, err error) *debugInfo {
	info := &debugInfo{Type: fmt.Sprintf("%T", err), Message: err.Error()}

	var p *panicked
	if errors.As(err, &p) {
		info.Type = fmt.Sprintf("panic(%T)", p.value)
		info.Trace = p.frames

		return info
	}

	info.Trace = []string{"in host function " + function}

	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		info.Trace = append(info.Trace, fmt.Sprintf("wrapping %T: %v", e, e))
	}

	return info
}

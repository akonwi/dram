# Dram

Dram is an HTTP server framework for [Ard](https://github.com/akonwi/ard).
Current main requires Ard 0.49.1 or newer.

## Current package

The package root provides Dram's HTTP foundation:

- immutable requests carrying Go-compatible contexts and lazily decoded query parameters;
- distinct route handlers and one-shot middleware `Next` capabilities;
- static, `:name`, and final-segment `*name` routes, nested route groups, and customizable 404/405 responses;
- redirects between `/path` and `/path/` to whichever form is registered;
- in-memory `App.handle(Request)` dispatch;
- buffered text and byte responses plus deferred server-sent event streams;
- cookie reading and writing with safe defaults and local-by-default redirects;
- security headers and cross-origin (CSRF) request protection, on by default;
- opt-in CORS for browsers on other origins;
- automatic conditional `GET` (304) for responses with an `ETag`, and opt-in gzip compression;
- case-insensitive, multi-value headers;
- bounded request bodies with a 1 MiB default;
- `net/http.Server` integration through `App.listen(port, host?)`, a `Server` handle from `App.bind`, or a standard `http.Handler` snapshot;
- graceful shutdown that drains in-flight requests and ends event streams;
- panic and request-completion observers for logging.

```ard
use dram

struct Greeter {
  greeting: Str,
}

fn main() {
  let greeter = Greeter{greeting: "Hello"}
  let app = &mut dram::App::new()
  app.use(fn(request: dram::Request, response: &mut dram::Response, next: dram::Next) {
    response.headers.set("X-Powered-By", "Dram")
    next.run(request, response)
  })
  app.get("/", fn(request: dram::Request, response: &mut dram::Response) {
    response.text(200, "{greeter.greeting} from Dram")
  })

  app.listen(port: 8080).expect("Failed to start server")
}
```

Application dependencies belong in closure captures, not request contexts. Middleware short-circuits by completing the response without calling `Next`. Route handlers never receive `Next`.

Examples:

- [`examples/hello/`](./examples/hello/) covers routing, middleware, response helpers, and basic SSE.
- [`examples/ai-chat/`](./examples/ai-chat/) streams OpenAI output through Dram SSE to a Mica-based chat UI.

## Serving

`listen` is the simple blocking entry point. It serves until SIGINT or SIGTERM, then shuts down gracefully: it stops accepting, ends event streams, and gives in-flight requests up to 10 seconds to finish. A second signal closes remaining connections at once. `listen` returns `ok` after a graceful stop.

For control over startup, timeouts, signals, or shutdown, bind a `Server` instead. Binding opens the listener immediately, so address errors surface before serving and port 0 resolves to a real port:

```ard
let server = try app.bind(port: 0, host: "0.0.0.0")
server.set_timeouts(write_ms: 60_000)
fmt::Println("listening on {server.address()}")
async::start(fn() {
  // e.g. after a signal or a test finishes
  server.shutdown(timeout_ms: 5_000)
})
server.serve().expect("server failed")
```

`serve` blocks until the server stops and returns only after a graceful shutdown has finished. `shutdown(timeout_ms?)` closes the listener, cancels every event stream (`stream.done()` fires and `stream.cancelled()` becomes true), sets `request.draining()`, and waits for in-flight requests. Connections still open at the deadline (default 10 seconds) are closed and an error is returned. `close()` stops immediately. Timeouts default to 5s read header, 30s read, 30s write, and 120s idle.

`App` also implements Go's standard `http.Handler` interface, so applications can serve it with their own `http.Server`:

```ard
use go:net/http

let server = &mut http::Server{
  Addr: "0.0.0.0:8080",
  Handler: app.*,
}
server.ListenAndServe()
```

Assign the app by value (`app.*`) as shown to capture its configured state. Passing the `app` pointer itself creates a live handler reference instead; applications using that form must synchronize every registration change with request dispatch. Application-owned servers do not receive Dram's drain signal, so their event streams end only when clients disconnect.

## Observability

Recovered panics are reported with their message and the stack at the panic site. By default Dram writes them to stderr; `on_panic` routes them elsewhere. Clients never see panic details.

```ard
app.on_panic(fn(report: dram::Panic) {
  fmt::Println("{report.method} {report.path}: {report.message}\n{report.stack}")
})
```

`on_complete` observes every request after delivery, including requests rejected before dispatch and responses produced by short-circuiting middleware. Event streams report when they end, so `duration` covers the stream's lifetime and `bytes` counts what was written. Dram writes no access log itself.

```ard
app.on_complete(fn(done: dram::Completion) {
  fmt::Println("{done.method} {done.path} {done.status} {done.bytes}B {done.duration.String()}")
})
```

## Routing

Single-segment path parameters use `:name` patterns:

```ard
app.get("/users/:id", fn(request, response) {
  let id = request.param("id").expect("matched route contains :id")
  response.text(200, id)
})
```

Static segments outrank parameters. Equivalent patterns such as `/users/:id` and `/users/:name` are rejected for the same method. `request.param(name)` returns `Str?`, allowing handlers and middleware to distinguish a missing parameter from an empty value.

A final `*name` parameter captures the remaining path using Gin-compatible semantics:

```ard
app.get("/files/*path", fn(request, response) {
  response.text(200, request.param("path").or("/"))
})
```

The captured value includes its leading slash, so `/files/images/logo.png` produces `"/images/logo.png"`. `/files/*path` matches `/files/` with `"/"`. It does not match `/files`, which redirects to `/files/` (see [trailing slashes](#trailing-slashes)). Catch-all routes reject overlapping same-method static, parameter, and catch-all routes.

Groups compose static path prefixes and middleware:

```ard
let api = &mut app.group("/api")
api.use(authenticate)
api.get("/users/:id", show_user)

let admin = &mut api.group("/admin")
admin.use(require_admin)
admin.delete("/users/:id", delete_user)
```

Group prefixes cannot contain parameters. Parent middleware runs before child middleware, and newly added group middleware applies only to subsequently registered routes. A child snapshots its parent's middleware when the child is created, so later parent additions do not affect that existing child. Group middleware does not run for 404 or 405 responses.

Application-level fallback handlers customize unmatched paths and method mismatches:

```ard
app.not_found(fn(request, response) {
  response.text(404, "Page not found")
})

app.method_not_allowed(fn(request, response) {
  response.text(405, "Method not allowed")
})
```

Global middleware wraps fallback handlers. Group middleware does not run because no group route was selected. The method-not-allowed handler receives a response already set to 405 with its generated `Allow` header.

### Trailing slashes

Paths match exactly, so `/about` and `/about/` are different paths. Register the one you want as canonical. A request for the other form redirects to it:

```ard
app.get("/about", about)    // GET /about/ -> 308, Location: /about
app.get("/posts/", posts)   // GET /posts  -> 308, Location: /posts/
```

A request redirects when no route matches its path for any method and the other form has a route for its method (`HEAD` uses `GET`'s). The redirect is a `308 Permanent Redirect`, which keeps the method and body, and the query string is kept. Global middleware wraps it, like the fallback handlers, and it replaces the not-found handler for that request. Paths registered in both forms are served in both, a path with routes for other methods still gets 405, and `/` never redirects. Paths whose other form wouldn't be a local path, such as `//host`, or that contain `.` or `..` segments, are never redirected.

Groups and parameters follow the same rule: a group's `/` route at `/blog/` redirects `/blog`, and `/users/:id` redirects `/users/42/`. Turn redirects off for exact matching only:

```ard
app.redirect_trailing_slash(enabled: false)
```

## Query parameters

Requests retain the raw query string and decode it only when an accessor is called:

```ard
let search = request.query("q")
let tags = request.query_list("tag")
```

`query(name)` returns the first value as `Str?`; `query_list(name)` returns every repeated value. Missing names return `None` or an empty list, while a present empty value such as `?q=` returns `Some("")`. Decoding follows Go's `net/url` behavior, including percent decoding and converting `+` to a space.

`Request::new` accepts a request target such as `/search?q=ard`, separates its decoded path for routing, retains the raw query for lazy decoding, and uses a background context:

```ard
let request = dram::Request::new("GET", "/search?q=ard")
```

Callers that need custom headers, bodies, or initial contexts may instantiate `Request` directly. Initialize `path_params` as empty; the router replaces it when selecting a parameterized route. `request.host` is the `Host` the client addressed (`Str?`; Go removes it from the headers), set for network requests and none for `Request::new`.

## Context API

Like Go's `net/http`, each `Request` owns a Go `context.Context` interface value:

- `request.context context::Context`
- `request.with_context(context) Request`
- `context::done(context) Receiver<Void>`
- `context::err(context) Str?`
- `context::deadline(context) time::Time?`
- `context::with_value(parent, key, value) context::Context`
- `context::value(context, key) Any?`

Requests created with `Request::new` use `context::background()`. Directly instantiated requests use their supplied context, while network requests wrap `http.Request.Context()`.

Context values follow Go's dynamic key/value model. Keys must be comparable and should use application-owned types rather than strings. Applications should provide typed accessor functions that perform the `Any` cast in one place:

```ard
use ard/unsafe
use dram/context

private struct RequestIdKey {
  marker: Int,
}

let request_id_key = RequestIdKey{marker: 0}
let derived = context::with_value(request.context, request_id_key, "req-123")
let id = match context::value(derived, request_id_key) {
  boxed => unsafe::cast<Str>(boxed),
  _ => Maybe::new(),
}
```

## Responses and headers

`Headers` wraps Go's `http.Header` with Ard-style method names and preserves its case-insensitive, multi-value behavior:

```ard
let content_type = request.headers.get("Content-Type")
let cookies = request.headers.values("Cookie")

response.headers.set("Content-Type", "application/json")
response.headers.add("Set-Cookie", first_cookie)
response.headers.add("Set-Cookie", second_cookie)
response.headers.delete("X-Debug")

let independent = response.headers.clone()
```

`get` returns the first value as `Str?`, `values` returns an independent list of every value, and `clone` creates an independent header map. Header names are case-insensitive and their iteration order is unspecified.

`response.bytes` uses `application/octet-stream`; use `response.data(status, content_type, bytes)` for an explicit media type. `response.json(status, value)` buffers compact JSON with `application/json; charset=utf-8`. Encoding completes before the response changes; unsupported values panic and are replaced by the recovery boundary's generic 500 response. Pre-encoded JSON should use `response.data` to avoid encoding it as a JSON string.

### Cookies

`request.cookie(name)` returns the first cookie with that name as `Str?`. `request.cookies()` returns every cookie as `[Str: Str]`; when a name repeats, the first value wins.

`response.set_cookie(name, value, ...)` adds a `Set-Cookie` header with `Path=/`, `HttpOnly`, and `SameSite=Lax` unless told otherwise. Each call adds a header, so several cookies coexist. `clear_cookie(name, path?, domain?)` removes one; pass the path and domain it was set with.

```ard
response.set_cookie(
  "session",
  token,
  max_age: 86_400,  // seconds; or expires: a time::Time
  secure: true,     // HTTPS only; off by default so plain-http dev works
)
response.set_cookie("theme", "dark", http_only: false, same_site: dram::SameSite::strict)
response.clear_cookie("session")
```

Other options are `path`, `domain`, and `same_site` (`lax`, `strict`, or `none`). `secure` defaults to false; set it in production. Invalid input panics, like invalid header values: names must be HTTP tokens, values printable ASCII without spaces, `"`, `,`, `;`, or `\` (encode arbitrary data as hex or base64), and `max_age` positive. `SameSite=None` and `__Secure-`/`__Host-` names require `secure: true`, and `__Host-` names require path `/` and no domain.

### Redirects

`response.redirect(location, status?)` replaces the response with an empty-bodied redirect, keeping headers such as `Set-Cookie`. The status defaults to 303 See Other, the right answer after a form `POST`, and must be 301, 302, 303, 307, or 308.

Redirects stay on the site unless marked otherwise. `location` must be a same-origin absolute path such as `/settings?tab=2`, or `redirect` panics; pass `external: true` to leave the site. Validate targets that come from the request with `dram::local_path(target) Str?`, which rejects `//host`, `/\host`, schemes, backslashes, and control characters:

```ard
app.post("/login", fn(request, response) {
  // ...check credentials, then:
  response.set_cookie("session", token, secure: true)
  response.redirect(request.query("next").and_then(dram::local_path).or("/"))
})

response.redirect("https://accounts.example.com/oauth", status: 302, external: true)
```

### Security headers

Every response gets defensive headers by default. Each is added only if the response doesn't already have it, so a handler can always send its own:

```
X-Content-Type-Options: nosniff
X-Frame-Options: SAMEORIGIN
Content-Security-Policy: frame-ancestors 'self'
Referrer-Policy: strict-origin-when-cross-origin
```

They are applied at delivery, so they cover every response: handlers, fallbacks, short-circuiting middleware, event streams, gzip and 304 responses, and the 400, 413, and 500 responses Dram creates itself. `app.security_headers(...)` replaces the app's policy:

```ard
app.security_headers(
  frame: dram::Framing::deny,      // DENY / frame-ancestors 'none'; Framing::allow sends neither
  csp: "default-src 'self'",       // frame-ancestors appended unless present
  referrer_policy: "no-referrer",  // "" omits the header
  hsts_max_age: 31_536_000,        // off by default; only meaningful over HTTPS
  hsts_include_subdomains: true,
)
app.security_headers(enabled: false)  // none at all
```

For part of an app, use the `dram::security_headers(...)` middleware, which takes the same options. A response it handles is left alone by the app's policy, and when several apply to one request, the innermost decides:

```ard
let embed = &mut app.group("/embed")
embed.use(dram::security_headers(frame: dram::Framing::allow))  // embeddable pages
```

### Cross-origin request protection

Dram rejects cross-origin browser requests that could change state, the attack known as cross-site request forgery (CSRF), by default. It follows Go's `http.CrossOriginProtection`, using headers browsers send rather than tokens:

- `GET`, `HEAD`, and `OPTIONS` always pass. They must not change state.
- Other methods pass when `Sec-Fetch-Site` is `same-origin` or `none` (typed into the address bar). `cross-site` and `same-site` (a sibling subdomain) are rejected.
- Without `Sec-Fetch-Site`, from older browsers, the `Origin` host must equal `request.host`.
- Requests with neither header pass. They are not from a browser (curl, server-to-server calls, webhooks), and CSRF needs a browser.

A rejected request gets `403 Forbidden: cross-origin request` after route matching, which finds any exemption, and before middleware or handlers run. Allow specific origins, exempt a group, or opt out:

```ard
app.cross_origin_protection(trusted_origins: ["https://accounts.example.com"])  // scheme://host[:port]

let hooks = &mut app.group("/hooks")
hooks.allow_cross_origin()  // routes registered on it afterwards, and groups created from it
hooks.post("/payment", handle_payment)

app.cross_origin_protection(enabled: false)
```

Behind a proxy that rewrites `Host`, browsers without `Sec-Fetch-Site` (pre-2023) are rejected unless their origin is trusted.

Trusted origins are matched the way browsers send them. Scheme and host are lowercased, default ports and leading zeros dropped, and IPv6 addresses shortened, so `https://accounts.example.com:443` matches `https://accounts.example.com`. Use punycode for non-ASCII hosts.

`app.cross_origin_denied(handler)` replaces the rejection, for example with JSON for an API. The response arrives as the default 403, route parameters are set when a route matched, and middleware doesn't run, so state it adds isn't there:

```ard
app.cross_origin_denied(fn(request, response) {
  response.json(403, ["error": "cross-origin request"])
})
```

### CORS

Browsers stop a page on one origin from reading responses from another, and from sending requests with JSON bodies, custom headers, or methods other than `GET`, `HEAD`, and `POST`, unless the server allows it through CORS. `app.cors(...)` allows the origins you list. It is off by default.

```ard
app.cors(origins: ["https://app.example.com", "http://localhost:5173"])

app.cors(
  origins: ["https://app.example.com"],
  credentials: true,                   // cookies and HTTP auth; default false
  methods: ["GET", "POST"],            // default GET, HEAD, POST, PUT, PATCH, DELETE
  headers: ["Content-Type"],           // default: whatever the preflight asks for
  expose_headers: ["ETag", "X-Total"], // response headers JS may read; default none
  max_age: 600,                        // seconds a preflight is cached; default 7200
)

app.cors(origins: ["*"])  // any origin, without credentials, e.g. a public read API
app.cors(origins: [])     // off
```

Origins are exact `scheme://host[:port]` values, matched like trusted origins. Other schemes with a host, such as `chrome-extension://id`, work too. There are no subdomain patterns. `null` (sandboxed frames, `file:` pages) is matched only by `"*"`. `"*"` can't be combined with other origins or with `credentials: true`. Invalid options panic.

- **Preflights.** A preflight is an `OPTIONS` request with `Origin` and `Access-Control-Request-Method`. Dram answers it before routing and middleware. When the origin, method, and requested headers are allowed, the answer is `204` with the `Access-Control-Allow-*` and `Access-Control-Max-Age` headers. Otherwise it is `403 Forbidden: CORS preflight` with no CORS headers. Preflights don't carry cookies, so authentication middleware never sees them. Routes don't need `OPTIONS` handlers or the exact trailing-slash form: the actual request still gets its 404, 405, or 308, with CORS headers. The browser can follow the 308, and may preflight the new URL first. `OPTIONS` requests that aren't preflights are routed as usual.
- **Responses.** Every response to an allowed origin gets `Access-Control-Allow-Origin` with that origin, plus `Access-Control-Allow-Credentials` and `Access-Control-Expose-Headers` when configured. That includes fallbacks, redirects, short-circuiting middleware, event streams, gzip and 304 responses, Dram's own 400, 413, and 500 responses, and the cross-origin 403. Dram owns these three headers: it replaces or removes any a handler sets, so a handler can't widen the policy. Every response varies on `Origin` (`Vary: Origin`) so caches keep them apart. With `"*"`, every response gets `Access-Control-Allow-Origin: *` instead.
- **Cross-origin request protection.** With `credentials: true`, the CORS origins are also trusted origins, so their `POST` requests pass. They can already send credentialed requests, so this grants nothing more. Without credentials they are not trusted, because a plain form on a trusted origin could still post with the user's cookies. A credential-less API that takes cross-origin writes lists its origins in `trusted_origins` or uses `allow_cross_origin()`. `"*"` is never trusted.
- **Cookies.** Cross-site cookies need `same_site: dram::SameSite::none, secure: true`. `http://localhost:5173` and `http://localhost:3000` are the same site, so `Lax` cookies work in development. Browsers that block third-party cookies may still withhold them. `EventSource` sends cookies when created with `{withCredentials: true}`, which needs `credentials: true`.

CORS decides which pages may read responses; it does not authenticate or authorize anyone. `methods` and `headers` only shape preflights, and simple requests (`GET`, `HEAD`, form `POST`) are sent without one. Check permissions in handlers or middleware. CORS doesn't apply to WebSockets.

### Conditional requests and compression

Dram negotiates the representation after all middleware has run, just before delivery, so the final response is what counts.

A `GET` or `HEAD` response with status 200 and an `ETag` header is answered with `304 Not Modified` when the request's `If-None-Match` names that tag (weak comparison; `*` matches). Handlers set the validator and the full body; Dram decides whether to send it:

```ard
app.get("/app.js", fn(request, response) {
  response.headers.set("ETag", "\"{asset_hash}\"")
  response.headers.set("Cache-Control", "no-cache")
  response.data(200, "text/javascript; charset=utf-8", asset_bytes)
})
```

`app.compress(min_bytes?, types?)` opts into gzip for buffered responses whose client accepts it. Eligible responses have a body of at least `min_bytes` (default 1024), no `Content-Encoding`, no `Cache-Control: no-transform`, and a compressible media type. By default that is text (except event streams), JSON, JavaScript, XML, SVG, WebAssembly, and `+json`/`+xml` types. `types` replaces the list, and `type/*` entries match a whole type. Eligible responses get `Vary: Accept-Encoding`. The gzip representation's ETag gains a `-gzip` suffix, and conditional requests are matched against the representation being sent. Compressed bodies are cached per strong ETag. Event streams are never compressed.

```ard
app.compress()                                   // defaults
app.compress(min_bytes: 512, types: ["text/*"])  // custom
```

To negotiate more codings, pass a non-empty, ordered `encodings` list. A
client's higher `q` wins; list order breaks ties. An explicit exclusion takes
precedence over `*`. Identity is the fallback unless explicitly weighted or
excluded. An absent or empty `Accept-Encoding` selects identity. Only eligible
responses can get `406 Not Acceptable`; ranges, streams, already encoded
responses, and `no-transform` are left alone. When a handler supplies an ETag,
compressed variants get strong validators derived from the encoded bytes.

```ard
app.compress(encodings: [dram::ContentCoding::br, dram::ContentCoding::zstd, dram::ContentCoding::gzip])
```

### Public response cache

```ard
app.public_cache(max_entries: 96, max_bytes: 16 * 1024 * 1024, max_body_bytes: 256 * 1024, ttl_seconds: 60)
app.cached_get("/catalog", fn(request, response) {
  response.headers.set("Cache-Control", "public, max-age=0, must-revalidate")
  response.data(200, "text/html; charset=utf-8", render_catalog().bytes())
})
```

Use `cached_get` on an app or group only when the public handler output is
fully determined by host, escaped path, and raw query. Never put authorization,
user-specific data, or required per-request work in a cached handler. Middleware
still runs on hits. A handler that should run for a particular request must be
reached through a cache bypass: for example, middleware can write its response
headers before calling `next`, rather than after.

The cache admits buffered `200` HTML GETs explicitly marked `Cache-Control:
public`. Cookies, authorization, ranges, Datastar requests, request cache
constraints and most HTTP preconditions bypass the cache. Responses with
`Set-Cookie`, pre-encoded bodies, `private`, `no-store`, `no-cache`, or `Vary`
other than `Accept-Encoding` are not stored. HEAD can read but not fill a GET
entry. Entries expire by TTL or least-recently-used eviction. The byte budget
covers keys, headers and retained body variants; the body-size limit applies
to the original body. Cached variants have strong representation ETags.

The cache does not change browser or proxy policy. In particular, don't grant
freshness to a downstream shared cache if the same URL can serve personalized
content; use revalidation or don't opt in. Each process has its own store.

### Server-sent events

`response.sse(handler)` selects a deferred SSE delivery mode. The callback starts only after route and middleware dispatch completes, so outer middleware has a final opportunity to set headers. Dram sets status 200 and manages `Content-Type: text/event-stream`, `Cache-Control: no-cache`, and `X-Content-Type-Options: nosniff` without adding a content length.

```ard
app.get(
  "/events",
  fn(request, response) {
    response.sse(
      fn(stream) {
        while not stream.cancelled() {
          if not stream.send(data: "hello", event: "message", id: "42", retry_ms: 1500) {
            break
          }
        }
      },
    )
  },
)
```

`stream.send` formats multiline data, optional event names, IDs, and non-negative retry milliseconds, then flushes the event. `stream.done()` is a receiver that closes when the client disconnects, the request context is cancelled, or the server begins shutting down; `select` on it while waiting for application events. `stream.comment(text)` writes and flushes an SSE comment for application-managed heartbeats. Both return `false` after cancellation or a transport failure. Event names and IDs reject CR, LF, and NUL characters.

The first event or comment commits the status and headers. A panic before commitment becomes Dram's generic 500 response; a panic after commitment aborts the stream without replacing output already sent. A callback that returns without sending still completes an empty SSE response. `HEAD` sends the corresponding headers without running the callback. Selecting a buffered response helper after `sse` replaces the stream.

`App.handle` performs in-memory dispatch but does not execute deferred delivery callbacks. Exercise SSE behavior through `App`'s standard `http.Handler` implementation, as Dram's tests do with `net/http/httptest`.

Through Go's `http.ResponseController`, Dram clears the ordinary response write deadline before invoking an SSE callback and applies a 30-second deadline around each event write and flush. Deadline control is best-effort for custom response-writer middleware; wrappers should implement Go's `Unwrap() http.ResponseWriter` convention. Applications still own subscription state, replay, event persistence, authorization, and heartbeat policy.

## Concurrency

`net/http` runs handlers concurrently. Each request carries its own immutable context and receives a mutable `Response`, but captured closure data may be shared by every request. Application code must synchronize shared maps, lists, mutable references, database clients, counters, and other dependencies. Request contexts, responses, `Next`, and `EventStream` capabilities are synchronous and request-scoped; they must not be retained or used by detached work after their callback returns.

Complete route and middleware registration before calling `listen` or assigning the app by value as an `http.Handler`. Both capture the configured application value for concurrent reads, and later registration changes do not affect that running server. Passing the `app` pointer as a handler shares live configuration and must not be mutated concurrently with request dispatch. `App.handle` likewise reads the application's current configuration and must not run concurrently with registration changes.

## Development

Run the root checks below. The HTTP smoke test also requires Bun:

```sh
ard format dram.ard context.ard
ard check dram.ard
ard test
./test/api_visibility.sh
./test/http_smoke.sh
ard build examples/hello/main.ard --out /tmp/dram-hello
ard build examples/ai-chat/main.ard --out /tmp/dram-ai-chat
(cd examples/ai-chat && go test ./...)
```

## Current limits

Routing supports static paths, single-segment and catch-all parameters, static-prefix route groups, and trailing-slash redirects. Ordinary responses and all request bodies are buffered; oversized bodies return 413 and other body decoding failures return 400. SSE is the only streaming delivery mode. Informational statuses and successful CONNECT responses are not supported as final buffered responses. Panic recovery uses Ard's `unsafe` boundary and returns a generic 500 before commitment. Generic streams, files, WebSockets, automatic SSE heartbeats, and detached request contexts are not exposed yet.

Architecture decisions live in [`docs/`](./docs/).

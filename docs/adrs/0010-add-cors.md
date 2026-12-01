# 0010: Add CORS

## Status

Accepted. Amends the cross-origin request protection in [0008](./0008-secure-responses-and-requests-by-default.md).

## Context

Browsers stop a page on one origin from reading another origin's responses. They also stop it from sending requests with JSON bodies, custom headers, or methods other than `GET`, `HEAD`, and `POST`. A server lifts these limits with Cross-Origin Resource Sharing (CORS). For a non-simple request, the browser first sends a preflight: an `OPTIONS` request with `Origin` and `Access-Control-Request-Method`. It sends the actual request only if the preflight's `Access-Control-Allow-*` headers allow it, and it lets the page read the response only if that has a matching `Access-Control-Allow-Origin`.

Dram had no CORS, and adding it as middleware didn't work well:

- **Preflights didn't reach CORS middleware.** A preflight to a path with no `OPTIONS` route got 404 or 405 from the router. Global middleware wraps those fallbacks, but group middleware doesn't, and authentication middleware rejected preflights because they carry no cookies. Browsers don't follow redirects on preflights, so a trailing-slash 308 (ADR 0009) also failed them.
- **Some responses missed the headers.** Dram's own 400, 413, and 500 responses and the cross-origin 403 (ADR 0008) never pass through middleware. Without CORS headers the browser hides them, and the page sees an opaque network error instead of the status.
- **Origins had to be listed twice.** A cross-origin `POST` from an allowed origin also had to be listed in `cross_origin_protection(trusted_origins:)`, or it got 403 after a successful preflight. Django has the same split (`CORS_ALLOWED_ORIGINS` and `CSRF_TRUSTED_ORIGINS`), and its documentation tells you to copy the list.

dope needs CORS for its generated RPC. Procedures are `POST /_rpc/<module>.<fn>` with `Content-Type: application/json`, so every cross-origin call is preflighted. Live subscriptions are `GET` `EventSource` streams, which send cookies only with `{withCredentials: true}`.

We compared rs/cors and chi/cors, Echo, gin-contrib/cors, Hono, Express, Fastify, tower-http's `CorsLayer`, ASP.NET Core, rack-cors, django-cors-headers, and Phoenix's cors_plug. Go's standard library has none.

- **Common ground.** Most of them answer preflights with 204 before routing, send `Vary: Origin`, and refuse `*` with credentials (tower-http and ASP.NET at configuration).
- **Defaults differ.** Half allow every origin by default; tower-http, gin, and Django allow none. Several reflect the requested headers. Max-age ranges from none (the browser default is 5 seconds) to rack-cors' 7200 and Django's 86400. Browsers cap it at 2 hours (Chrome) and 24 hours (Firefox).
- **Matching.** Subdomain patterns, regexes, and predicate functions are common. They are also where CORS vulnerabilities usually come from, such as `example.com.evil.net` matching `example.com`, or an origin reflected without checking.
- **Private Network Access.** Chrome shelved its preflights in favor of a permission prompt.

## Decision

`app.cors(...)` configures one app-wide policy. It is off by default.

```ard
app.cors(
  origins: ["https://app.example.com"],  // required; ["*"] for any; [] for off
  credentials: true,                     // default false
  methods: ["GET", "POST"],              // default GET, HEAD, POST, PUT, PATCH, DELETE
  headers: ["Content-Type"],             // default: the headers the preflight asks for
  expose_headers: ["ETag"],              // default none
  max_age: 600,                          // default 7200 seconds
)
```

### Origins

- **Exact matching.** Origins are exact `scheme://host[:port]` values. Configured and request origins are canonicalized the same way, into the form browsers send:
  - scheme and host lowercased;
  - the port without leading zeros, and dropped when it is the default (`:443` for `https`, `:80` for `http`);
  - IPv6 addresses in their shortest form, in brackets.

  Other schemes with a host, such as `chrome-extension://id`, are allowed.
- **Rejected at configuration.** Anything else panics at configuration:
  - surrounding whitespace;
  - paths (including `/`), userinfo, queries, and fragments;
  - percent-escapes;
  - empty or out-of-range ports;
  - IPv6 zones and IPv4-mapped addresses;
  - non-ASCII hosts (use punycode).

  A request origin in any of those forms matches nothing.
- **No patterns.** There are no subdomain patterns or predicates.
- **`"*"`.** It allows any well-formed origin, and `null`. Explicit lists never match `null`, because sandboxed frames and `file:` pages share it. `"*"` can't be combined with other origins or with `credentials: true`; both panic.
- **Validation.** Methods and header names must be HTTP tokens, and `max_age` must not be negative. `0` is sent as `0`.

### Preflights

When CORS is configured, Dram answers every request that is `OPTIONS` with `Origin` and `Access-Control-Request-Method` itself. It answers before routing, middleware, and cross-origin request protection, inside the recovery boundary. One exception: a preflight with an oversized or unreadable body still gets Dram's 413 or 400, with the preflight `Vary` and no CORS headers.

- **Allowed.** A preflight is allowed when it has exactly one allowed `Origin` and exactly one `Access-Control-Request-Method` that is a token in `methods` (methods are case-sensitive). Each requested header must be a token and, if `headers` is set, in it (case-insensitively). The answer is `204` with:
  - `Access-Control-Allow-Origin` (the origin, or `*`);
  - `Access-Control-Allow-Credentials` when configured;
  - `Access-Control-Allow-Methods`, `Access-Control-Allow-Headers`, and `Access-Control-Max-Age`.

  Requested headers are parsed, lowercased, deduplicated, and reserialized, not copied.
- **Not allowed.** Any other preflight gets `403 Forbidden: CORS preflight` with no CORS headers. That shows the reason in logs and developer tools instead of running the app's `OPTIONS` handler or returning a misleading 404.
- **Both answers** send `Vary: Origin, Access-Control-Request-Method, Access-Control-Request-Headers` and the app's security headers.

Because preflights aren't routed, routes need no `OPTIONS` handlers. Auth middleware never sees preflights, and a preflight to the other trailing-slash form succeeds. The actual request then gets its 404, 405, or 308 with CORS headers. The browser can follow the 308, and may preflight the new URL first. Current Chromium does. `OPTIONS` requests without `Access-Control-Request-Method` are routed as before. Without `app.cors`, nothing changes.

### Actual responses

At delivery, after security headers and before representation negotiation (ADR 0006), Dram applies the policy to every response except preflights. That covers handlers, fallbacks, redirects, short-circuiting middleware, event streams, gzip and 304 responses, Dram's 400, 413, and 500 responses (including a stream that fails before committing), and the cross-origin 403.

- **Dram owns three headers.** It removes `Access-Control-Allow-Origin`, `-Allow-Credentials`, and `-Expose-Headers` from the response, then sets them from the policy. Without this, a handler's `Access-Control-Allow-Origin: *` or `Access-Control-Allow-Credentials: true` could quietly widen the policy. This differs from security headers, which handlers may override. An app that needs per-route CORS writes its own middleware instead of calling `app.cors`.
- **Explicit lists.** Every response gets `Vary: Origin`, including responses to requests without `Origin` or from other origins, unless it already varies on `Origin` or `*`. A response for an allowed origin gets `Access-Control-Allow-Origin` with that origin as the request sent it, plus `Access-Control-Allow-Credentials: true` and `Access-Control-Expose-Headers` when configured.
- **`"*"`.** Every response gets `Access-Control-Allow-Origin: *`, with or without `Origin`. It is the same for everyone, so no `Vary` is needed.

### Cross-origin request protection

With `credentials: true`, the CORS origins are trusted by the cross-origin check from ADR 0008. That holds whichever of `cors` and `cross_origin_protection` is called first, and `cross_origin_protection(enabled: false)` still turns the check off. A credentialed origin can already send any request with the user's cookies and read the answer, so trusting it grants nothing more, and the two lists can't drift.

Without credentials, CORS origins are not trusted. A trusted origin's plain `<form>` `POST` carries the user's cookies without a preflight, which is more than a credential-less CORS grant allows. Such origins can read responses and make preflighted calls, but unsafe requests still get 403 unless the origin is in `trusted_origins` or the route is exempted with `allow_cross_origin()`. That 403 carries CORS headers, so the page can read it. `"*"` is never trusted.

Two more changes to ADR 0008:

- **Canonical trusted origins.** `trusted_origins` uses the same canonicalization, so `https://a.example:443` now matches `https://a.example`. Non-ASCII hosts now panic.
- **Custom rejection.** `app.cross_origin_denied(handler)` replaces the rejection, like Go's `CrossOriginProtection.SetDenyHandler`. The handler gets the default `403 Forbidden: cross-origin request` response to modify or replace, and the request with route parameters when a route matched. Like the check, it runs without middleware.

## Consequences

- An app allows cross-origin browsers with one call. dope's RPC and live subscriptions work across origins with `app.cors(origins: [...], credentials: true)` and cookies set with `same_site: dram::SameSite::none, secure: true`. `http://localhost` ports are one site, so `Lax` cookies work in development. Browsers that block third-party cookies may still withhold cross-site cookies.
- Apps without `app.cors` change only in how trusted origins are matched.
- CORS is not access control. `methods` and `headers` only shape preflights, and simple requests are sent without one. Handlers still authorize requests. CORS doesn't cover WebSockets.
- Per-group or per-route policies, origin patterns, and Private Network Access are not supported. A `group.cors(...)` can be added later without changing `app.cors`.
- Preflights are reported to `on_complete` like other requests. Middleware can't observe or change them.

## Related

- [0006: Negotiate Representations at Delivery](./0006-negotiate-representations-at-delivery.md)
- [0008: Secure Responses and Requests by Default](./0008-secure-responses-and-requests-by-default.md)
- [0009: Redirect Trailing Slashes](./0009-redirect-trailing-slashes.md)
- [Fetch Standard: CORS protocol](https://fetch.spec.whatwg.org/#http-cors-protocol)
- [MDN: Cross-Origin Resource Sharing](https://developer.mozilla.org/en-US/docs/Web/HTTP/CORS)
- [Go `http.CrossOriginProtection`](https://pkg.go.dev/net/http#CrossOriginProtection)

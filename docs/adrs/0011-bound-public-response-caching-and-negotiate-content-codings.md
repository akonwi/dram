# 0011: Bound Public Response Caching and Negotiate Content Codings

## Status

Accepted. Amends [0006](./0006-negotiate-representations-at-delivery.md).

## Context

Public catalog pages can repeat the same database reads, rendering, and
compression on every request. Skipping the whole middleware chain to avoid
that work would also skip per-request security and accounting.

## Decision

`App.public_cache(max_entries, max_bytes, max_body_bytes, ttl_seconds)`
configures a process-local store. `App.cached_get` and `Group.cached_get` opt
individual GET routes into reads and fills at the handler boundary, inside
all middleware. Only buffered `200` HTML with explicit `Cache-Control:
public` qualifies, and both the handler snapshot and final middleware
response must qualify for storage. Request credentials, cache directives,
ranges, and Datastar bypass the store; response cookies and unsupported
`Vary` veto storage. HEAD may read but not fill. Automatic security and CORS
headers are applied afresh. Cache keys include matched route, host, escaped
path, and raw query. Share successful fills and retain negotiated
representations lazily within TTL, LRU, and byte limits.

`App.compress(encodings:)` opts into weighted negotiation over gzip, Brotli,
and Zstandard. The order supplied breaks ties. An eligible response with no
acceptable representation receives 406. Requests and responses outside
negotiation eligibility are left alone. Selection precedes conditional
GET/HEAD. Cache-managed variants and negotiated encoded variants with an
application validator get strong ETags derived from the coding and wire
bytes. Omitting `encodings` preserves legacy gzip handling; no call still
means no compression.

## Consequences

A public hit skips the handler, not middleware. A cache entry is not a
browser or proxy policy; applications must declare downstream freshness
safely and must not put authorization or required side effects in the cached
handler. A private or streaming response always uses the normal handler
path when the request is ineligible; a handler whose output otherwise varies
for the same key must not be registered as cached. Dram adds Go dependencies
on `andybalholm/brotli` and `klauspost/compress/zstd`.

## Related

- [0008: Secure Responses and Requests by Default](./0008-secure-responses-and-requests-by-default.md)
- [0010: Add CORS](./0010-add-cors.md)
- [Public response cache](../../README.md#public-response-cache)

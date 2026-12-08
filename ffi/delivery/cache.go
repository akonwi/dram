package delivery

import (
	"bytes"
	"container/list"
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Cache stores immutable handler snapshots; per-request middleware never owns these bytes.
type Cache struct {
	mu                            sync.Mutex
	maxEntries, maxBytes, maxBody int
	ttl                           time.Duration
	bytes                         int
	lru                           list.List
	entries                       map[cacheKey]*list.Element
	fills                         map[cacheKey]chan struct{}
}

type cacheKey struct {
	route             int
	host, path, query string
}
type Entry struct {
	key        cacheKey
	owner      *Cache
	expires    time.Time
	headers    http.Header
	body       []byte
	size       int
	variantsMu sync.Mutex
	variants   map[string]variant // guarded by Cache.mu; only writers take variantsMu first
}
type variant struct {
	body []byte
	etag string
}

func NewCache(maxEntries, maxBytes, maxBody, ttlSeconds int) *Cache {
	if maxEntries <= 0 || maxBytes <= 0 || maxBody <= 0 || ttlSeconds <= 0 || uint64(ttlSeconds) > uint64((1<<63-1)/time.Second) {
		panic("public cache limits and TTL must be positive and in range")
	}
	return &Cache{maxEntries: maxEntries, maxBytes: maxBytes, maxBody: maxBody, ttl: time.Duration(ttlSeconds) * time.Second, entries: make(map[cacheKey]*list.Element), fills: make(map[cacheKey]chan struct{})}
}

// An Attempt belongs to one request. A deferred Abort releases waiters even on panic.
type Attempt struct {
	cache *Cache
	key   cacheKey
	entry *Entry
	fill  chan struct{}
}

func (c *Cache) NewAttempt(route int, host, path, query string) *Attempt {
	return &Attempt{cache: c, key: cacheKey{route, host, path, query}}
}

func (a *Attempt) Begin(ctx context.Context, fill bool) bool {
	c := a.cache
	if a.keySize() >= c.maxBytes || a.keySize() > 8<<10 {
		return false
	}
	c.mu.Lock()
	if a.entry = c.getLocked(a.key); a.entry != nil {
		c.mu.Unlock()
		return true
	}
	if pending := c.fills[a.key]; pending != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-pending:
			c.mu.Lock()
			a.entry = c.getLocked(a.key)
			c.mu.Unlock()
			return a.entry != nil
		}
	}
	if fill && len(c.fills) < c.maxEntries && ctx.Err() == nil {
		a.fill = make(chan struct{})
		a.key = cacheKey{route: a.key.route, host: strings.Clone(a.key.host), path: strings.Clone(a.key.path), query: strings.Clone(a.key.query)}
		c.fills[a.key] = a.fill
	}
	c.mu.Unlock()
	return false
}

func (c *Cache) getLocked(key cacheKey) *Entry {
	e := c.entries[key]
	if e == nil {
		return nil
	}
	entry := e.Value.(*Entry)
	if !time.Now().Before(entry.expires) {
		c.removeLocked(e)
		return nil
	}
	c.lru.MoveToFront(e)
	return entry
}

func (a *Attempt) keySize() int { return len(a.key.host) + len(a.key.path) + len(a.key.query) }

func (a *Attempt) Stage(headers http.Header, body []byte) {
	if a.fill == nil {
		return
	}
	c := a.cache
	size := a.keySize() + len(body)
	if len(body) > c.maxBody || size > c.maxBytes {
		return
	}
	for k, vs := range headers {
		size += len(k)
		for _, v := range vs {
			size += len(v)
		}
		if size > c.maxBytes {
			return
		}
	}
	a.entry = &Entry{key: a.key, owner: c, headers: ownedHeaders(headers), body: ownedBytes(body), size: size}
}

func ownedBytes(body []byte) []byte {
	out := make([]byte, len(body))
	copy(out, body)
	return out
}

func ownedHeaders(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		owned := make([]string, len(values))
		for i, value := range values {
			owned[i] = strings.Clone(value)
		}
		out[strings.Clone(name)] = owned
	}
	return out
}

func (a *Attempt) Finish(allow bool) bool {
	c := a.cache
	if a.fill == nil {
		return allow && a.entry != nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if allow && a.entry != nil {
		for c.lru.Len() >= c.maxEntries || a.entry.size > c.maxBytes-c.bytes {
			c.removeLocked(c.lru.Back())
		}
		a.entry.expires = time.Now().Add(c.ttl)
		c.entries[a.key] = c.lru.PushFront(a.entry)
		c.bytes += a.entry.size
	}
	a.releaseLocked()
	return allow && a.entry != nil
}

func (a *Attempt) Abort() {
	if a.fill != nil {
		a.cache.mu.Lock()
		a.releaseLocked()
		a.cache.mu.Unlock()
	}
}

func (a *Attempt) releaseLocked() {
	delete(a.cache.fills, a.key)
	close(a.fill)
	a.fill = nil
}

func (c *Cache) removeLocked(elem *list.Element) {
	entry := elem.Value.(*Entry)
	delete(c.entries, entry.key)
	c.lru.Remove(elem)
	c.bytes -= entry.size
}

func (a *Attempt) Entry() *Entry           { return a.entry }
func (e *Entry) CopyHeaders() http.Header  { return e.headers.Clone() }
func (e *Entry) CopyBody() []byte          { return bytes.Clone(e.body) }
func (e *Entry) SameBody(body []byte) bool { return bytes.Equal(e.body, body) }

func (e *Entry) Render(coding string, negotiated bool) ([]byte, string) {
	c := e.owner
	c.mu.Lock()
	v, hit := e.variants[coding]
	c.mu.Unlock()
	if !hit {
		e.variantsMu.Lock()
		defer e.variantsMu.Unlock()
		c.mu.Lock()
		v, hit = e.variants[coding]
		c.mu.Unlock()
		if !hit {
			v.body = e.body
			if coding != "identity" {
				if negotiated {
					v.body = ownedBytes(EncodeNegotiated(coding, e.body))
				} else {
					v.body = ownedBytes(Encode(coding, e.body))
				}
			}
			v.etag = RepresentationETag(coding, v.body)
			size := len(v.etag)
			if coding != "identity" {
				size += len(v.body)
			}
			c.mu.Lock()
			current := c.entries[e.key]
			if current != nil && current.Value == e && time.Now().Before(e.expires) && size <= c.maxBytes-e.size {
				c.lru.MoveToFront(current)
				for size > c.maxBytes-c.bytes {
					c.removeLocked(c.lru.Back())
				}
				if c.entries[e.key] == current {
					if e.variants == nil {
						e.variants = make(map[string]variant)
					}
					e.variants[coding] = v
					e.size += size
					c.bytes += size
				}
			}
			c.mu.Unlock()
		}
	}
	return bytes.Clone(v.body), v.etag
}

// Directive names are case insensitive. Honor comma separators outside quoted values.
func directives(values []string, visit func(string, bool) bool) bool {
	for _, value := range values {
		quoted, escaped, at := false, false, 0
		for i := 0; i <= len(value); i++ {
			if i == len(value) || (value[i] == ',' && !quoted) {
				key, _, hasArgument := strings.Cut(value[at:i], "=")
				if visit(strings.ToLower(strings.TrimSpace(key)), hasArgument) {
					return true
				}
				at = i + 1
			} else if escaped {
				escaped = false
			} else if quoted && value[i] == '\\' {
				escaped = true
			} else if value[i] == '"' {
				quoted = !quoted
			}
		}
	}
	return false
}

func RequestEligible(headers http.Header) bool {
	for _, name := range []string{"Cookie", "Authorization", "Range", "Datastar-Request", "If-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
		if len(headers.Values(name)) != 0 {
			return false
		}
	}
	// Conservatively bypass any explicit request freshness constraints.
	if len(headers.Values("Cache-Control")) != 0 {
		return false
	}
	return !directives(headers.Values("Pragma"), func(key string, _ bool) bool { return key == "no-cache" })
}

func ResponseEligible(headers http.Header) bool {
	for _, name := range []string{"Set-Cookie", "Content-Encoding", "Content-Range", "Trailer"} {
		if len(headers.Values(name)) != 0 {
			return false
		}
	}
	for _, value := range headers.Values("Vary") {
		for _, item := range strings.Split(value, ",") {
			name := strings.TrimSpace(item)
			if name != "" && !strings.EqualFold(name, "Accept-Encoding") {
				return false
			}
		}
	}
	public := false
	denied := directives(headers.Values("Cache-Control"), func(key string, hasArgument bool) bool {
		if key == "public" && !hasArgument {
			public = true
		}
		return key == "private" || key == "no-store" || key == "no-cache"
	})
	return public && !denied
}

// EscapedPath includes the otherwise indistinguishable trailing empty query marker.
func EscapedPath(target *url.URL) string {
	path := target.EscapedPath()
	if target.ForceQuery {
		path += "?"
	}
	return path
}

// ResolveEscapedPath ignores metadata left over after an App.handle caller
// directly replaces Request.path.
func ResolveEscapedPath(escaped, path string) string {
	if escaped != "" {
		raw := strings.TrimSuffix(escaped, "?")
		if raw == path {
			return escaped
		}
		if decoded, err := url.PathUnescape(raw); err == nil && decoded == path {
			return escaped
		}
	}
	return (&url.URL{Path: path}).EscapedPath()
}

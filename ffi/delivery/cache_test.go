package delivery

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fill(t *testing.T, c *Cache, path string, size int) *Entry {
	t.Helper()
	a := c.NewAttempt(0, "test", path, "")
	if a.Begin(t.Context(), true) {
		t.Fatalf("%s was already filled", path)
	}
	defer a.Abort()
	a.Stage(http.Header{"Cache-Control": {"public"}}, bytes.Repeat([]byte("a"), size))
	if !a.Finish(true) {
		t.Fatalf("%s did not admit", path)
	}
	return a.Entry()
}

func TestCacheLimitsOwnedDataAndTTL(t *testing.T) {
	c := NewCache(3, 300, 200, 60)
	first := fill(t, c, "/a", 100)
	second := fill(t, c, "/b", 100)
	first.CopyHeaders().Set("Cache-Control", "private")
	modified := first.CopyBody()
	modified[0] = 'x'
	if !first.SameBody(bytes.Repeat([]byte("a"), 100)) || first.CopyHeaders().Get("Cache-Control") != "public" {
		t.Fatal("entry shared mutable state")
	}
	if !c.NewAttempt(0, "test", "/a", "").Begin(t.Context(), false) {
		t.Fatal("expected /a hit")
	}
	raw, identityETag := first.Render("identity", false)
	raw[0] = 'b'
	compressed, gzipETag := first.Render("gzip", false)
	if identityETag == gzipETag || first.CopyBody()[0] != 'a' || len(compressed) == 0 {
		t.Fatal("variant bytes or ETag wrong")
	}
	if got := c.entries[second.key]; got != nil {
		t.Fatal("retained variants did not evict least-recent entry")
	}
	if c.bytes != first.size || c.bytes > c.maxBytes {
		t.Fatalf("invalid byte count %d", c.bytes)
	}
	first.expires = time.Now().Add(-time.Millisecond)
	if c.NewAttempt(0, "test", "/a", "").Begin(t.Context(), false) || c.bytes != 0 {
		t.Fatal("expired entry still retained")
	}
	tooLarge := c.NewAttempt(0, "test", "/too-large", "")
	tooLarge.Begin(t.Context(), true)
	tooLarge.Stage(nil, make([]byte, 201))
	if tooLarge.Finish(true) {
		t.Fatal("oversize body was admitted")
	}
}

func TestCacheConcurrentFillAndVariants(t *testing.T) {
	c := NewCache(4, 1<<20, 4096, 60)
	leader := c.NewAttempt(1, "host", "/page", "q=1")
	leader.Begin(t.Context(), true)
	defer leader.Abort()
	var wg sync.WaitGroup
	var hits atomic.Int32
	for range 32 {
		wg.Go(func() {
			a := c.NewAttempt(1, "host", "/page", "q=1")
			if a.Begin(t.Context(), true) {
				hits.Add(1)
				body, tag := a.Entry().Render("br", true)
				if len(body) == 0 || tag == "" {
					t.Error("lost encoded representation")
				}
			} else {
				a.Abort()
			}
		})
	}
	leader.Stage(nil, bytes.Repeat([]byte("p"), 2048))
	if !leader.Finish(true) {
		t.Fatal("did not fill")
	}
	wg.Wait()
	if hits.Load() != 32 || len(leader.Entry().variants) != 1 || len(c.fills) != 0 || c.bytes != leader.Entry().size {
		t.Fatal("fill/variant was not shared or charged once")
	}
}

func TestCacheRejectedFillAndEntryCount(t *testing.T) {
	c := NewCache(1, 2048, 1024, 60)
	leader := c.NewAttempt(0, "", "/try", "")
	leader.Begin(t.Context(), true)
	leader.Stage(nil, []byte("private"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if c.NewAttempt(0, "", "/try", "").Begin(ctx, false) {
		t.Fatal("cancelled waiter received staged body")
	}
	if leader.Finish(false) || c.NewAttempt(0, "", "/try", "").Begin(t.Context(), false) {
		t.Fatal("rejected snapshot replayed")
	}
	aborted := c.NewAttempt(0, "", "/abort", "")
	aborted.Begin(t.Context(), true)
	aborted.Abort()
	first := fill(t, c, "/first", 12)
	second := fill(t, c, "/second", 12)
	if c.entries[first.key] != nil || c.entries[second.key] == nil {
		t.Fatal("entry cap did not evict old entry")
	}
}

func TestCacheEligibility(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{`public, max-age=0`, true}, {`extension="demo, public, sample"`, false},
		{`public, NO-CACHE="Set-Cookie"`, false}, {`public=unexpected`, false}, {`public, private`, false}, {`no-store, public`, false},
	} {
		if got := ResponseEligible(http.Header{"Cache-Control": {tc.value}}); got != tc.want {
			t.Errorf("%s: %v", tc.value, got)
		}
	}
}

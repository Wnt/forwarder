package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeApp struct {
	asked  atomic.Int64
	header http.Header
	code   int
	body   string
	slow   time.Duration
	seen   http.Header
}

func (a *fakeApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.asked.Add(1)
	a.seen = r.Header.Clone()
	time.Sleep(a.slow)
	copyHeader(w.Header(), a.header)
	if tag := a.header.Get("Etag"); tag != "" && r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(a.body)))
	w.WriteHeader(a.code)
	fmt.Fprint(w, a.body)
}

func newApp(control string) *fakeApp {
	return &fakeApp{code: 200, body: "0123456789", header: http.Header{
		"Cache-Control": {control}, "Etag": {`"one"`}, "Content-Type": {"text/x-hall"}, "Vary": {"Accept-Encoding"}}}
}

func cacheFor(t *testing.T, app *fakeApp, max int64) (*fileCache, func(path string, headers ...string) *httptest.ResponseRecorder) {
	t.Helper()
	c, err := newFileCache(t.TempDir(), max)
	if err != nil {
		t.Fatal(err)
	}
	host := &hostState{policy: HostPolicy{CachePrefixes: []string{"/hall/"}}}
	return c, func(path string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://museum.example"+path, nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		if key := cacheKey(host, r); key == "" || !c.serve(w, r, key, app.ServeHTTP) {
			app.ServeHTTP(w, r)
		}
		return w
	}
}

func TestCacheServesRepeats(t *testing.T) {
	app := newApp("public, max-age=600, immutable")
	c, get := cacheFor(t, app, 1000)
	for range 3 {
		w := get("/hall/a.bin", "Cookie", "secret=1", "Authorization", "x")
		if w.Code != 200 || w.Body.String() != app.body || w.Header().Get("Content-Type") != "text/x-hall" || w.Header().Get("Etag") != `"one"` || w.Header().Get("Content-Length") != "10" {
			t.Fatalf("%d %q %v", w.Code, w.Body, w.Header())
		}
	}
	if app.asked.Load() != 1 || app.seen.Get("Cookie") != "" || app.seen.Get("Authorization") != "" {
		t.Fatalf("asked %d times, with %v", app.asked.Load(), app.seen)
	}
	if w := get("/hall/a.bin", "If-None-Match", `"one"`); w.Code != 304 || w.Body.Len() != 0 {
		t.Fatalf("If-None-Match: %d", w.Code)
	}
	if w := get("/hall/a.bin", "Range", "bytes=2-4"); w.Code != 206 || w.Body.String() != "234" {
		t.Fatalf("Range: %d %q", w.Code, w.Body)
	}
	if v := c.view(); v.Files != 1 || v.Bytes != 10 || v.Misses != 1 || v.Hits != 4 {
		t.Fatalf("%+v", v)
	}
	// Packed and plain are two files.
	app.header.Set("Content-Encoding", "gzip")
	if w := get("/hall/a.bin", "Accept-Encoding", "br, gzip"); w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("the packed answer lost its encoding")
	}
	if w := get("/hall/a.bin", "Accept-Encoding", "gzip;q=0"); w.Header().Get("Content-Encoding") != "" {
		t.Fatal("a packed answer for a visitor who cannot open it")
	}
}

func TestCacheLeavesAlone(t *testing.T) {
	for name, change := range map[string]func(*fakeApp){
		"private":   func(a *fakeApp) { a.header.Set("Cache-Control", "private, max-age=600") },
		"no-store":  func(a *fakeApp) { a.header.Set("Cache-Control", "public, no-store, max-age=600") },
		"no life":   func(a *fakeApp) { a.header.Set("Cache-Control", "public") },
		"no word":   func(a *fakeApp) { a.header.Del("Cache-Control") },
		"cookie":    func(a *fakeApp) { a.header.Set("Set-Cookie", "a=b") },
		"vary":      func(a *fakeApp) { a.header.Set("Vary", "Origin") },
		"not found": func(a *fakeApp) { a.code = 404 },
		"too large": func(a *fakeApp) { a.body = strings.Repeat("x", 2000) },
	} {
		app := newApp("public, max-age=600")
		change(app)
		c, get := cacheFor(t, app, 1000)
		if w := get("/hall/a"); w.Code != app.code || w.Body.String() != app.body {
			t.Errorf("%s: %d", name, w.Code)
		}
		if left, _ := os.ReadDir(c.dir); c.view().Files != 0 || len(left) != 0 {
			t.Errorf("%s was kept", name)
		}
	}
	app := newApp("public, max-age=600")
	c, get := cacheFor(t, app, 1000)
	for _, p := range []string{"/other", "/hall/a?x=1", "/hall/../auth", "/hall/%61", "/hall//a"} {
		get(p)
	}
	if c.view().Misses != 0 {
		t.Error("a request that is not a plain file went through the cache")
	}
}

func TestCacheAsksAgain(t *testing.T) {
	app := newApp("public, max-age=600")
	c, get := cacheFor(t, app, 1000)
	expire := func() {
		for _, at := range c.entries {
			at.Value.(*cachedFile).until = time.Now().Add(-time.Second)
		}
	}
	get("/hall/a")
	expire()
	if w := get("/hall/a"); w.Code != 200 || w.Body.String() != app.body || app.seen.Get("If-None-Match") != `"one"` {
		t.Fatalf("after its time: %d %v", w.Code, app.seen)
	}
	get("/hall/a")
	if app.asked.Load() != 2 {
		t.Fatal("a renewed file was asked for again")
	}
	expire()
	app.header.Set("Etag", `"two"`)
	app.body = "new"
	if w := get("/hall/a"); w.Body.String() != "new" || c.view().Bytes != 3 {
		t.Fatalf("a changed file: %q %+v", w.Body, c.view())
	}
	expire()
	app.header.Del("Etag")
	app.code = 502
	if w := get("/hall/a"); w.Code != 200 || w.Body.String() != "new" || c.view().Stale != 1 {
		t.Fatal("an app that is away takes its files along")
	}
	expire()
	app.code = 404
	if w := get("/hall/a"); w.Code != 404 || c.view().Files != 0 {
		t.Fatal("a file that is gone stays")
	}
}

func TestCacheLimitAndCrowd(t *testing.T) {
	app := newApp("public, max-age=600")
	app.slow = 50 * time.Millisecond
	c, get := cacheFor(t, app, 25)
	var all sync.WaitGroup
	for range 40 {
		all.Add(1)
		go func() {
			defer all.Done()
			if w := get("/hall/a"); w.Body.String() != "0123456789" {
				t.Error("a crowd got ", w.Code)
			}
		}()
	}
	all.Wait()
	if app.asked.Load() != 1 {
		t.Fatalf("a crowd asked %d times", app.asked.Load())
	}
	get("/hall/b")
	get("/hall/a")
	get("/hall/c") // the oldest, b, goes
	left, _ := os.ReadDir(c.dir)
	if v := c.view(); v.Files != 2 || v.Bytes != 20 || len(left) != 2 {
		t.Fatalf("%+v, %d on disk", v, len(left))
	}
	get("/hall/a")
	if app.asked.Load() != 3 {
		t.Fatal("the wrong file went")
	}
}

func TestCachePace(t *testing.T) {
	app := newApp("public, max-age=600")
	app.body = strings.Repeat("x", 100_000)
	c, get := cacheFor(t, app, 1_000_000)
	get("/hall/a")
	c.pace = &pace{perSecond: 1_000_000}
	begun := time.Now()
	var all sync.WaitGroup
	for range 5 {
		all.Add(1)
		go func() { defer all.Done(); get("/hall/a") }()
	}
	all.Wait()
	// Half a megabyte at one a second, less the slack.
	if took := time.Since(begun); took < 350*time.Millisecond || took > 2*time.Second {
		t.Fatalf("took %v", took)
	}
}

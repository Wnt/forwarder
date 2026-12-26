package server

import (
	"container/list"
	"context"
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fileCache keeps an app's public files on this box, so that a crowd fetches each
// of them over the app's own line once. It is off unless a host policy names path
// prefixes (cache_prefixes) and the daemon has a directory for it.
//
// Only what the app itself calls public is kept: a whole 200 answer to a plain GET
// with `Cache-Control: public, max-age=N`, a known length and no cookie. Everything
// else passes through as if this file did not exist. A visitor's own headers never
// reach the app on such a request, and so cannot end up in what others are given.
//
// The index is in memory: a restart begins with an empty directory.
type fileCache struct {
	dir  string
	max  int64
	pace *pace

	mu      sync.Mutex
	entries map[string]*list.Element // of *cachedFile
	recent  *list.List               // the last used first
	used    int64
	flights map[string]chan struct{}
	serial  int64
	hits    int64
	misses  int64
	stale   int64
}

type cachedFile struct {
	key    string
	path   string
	size   int64
	header http.Header
	until  time.Time
}

const (
	maxCachedFile = 64 << 20
	cacheFetch    = 60 * time.Second
)

func newFileCache(dir string, max int64) (*fileCache, error) {
	if dir == "" || max <= 0 {
		return nil, nil
	}
	old, err := filepath.Glob(filepath.Join(dir, "*.cached"))
	if err != nil {
		return nil, err
	}
	for _, name := range old {
		_ = os.Remove(name)
	}
	probe, err := os.CreateTemp(dir, "*.cached")
	if err != nil {
		return nil, err
	}
	probe.Close()
	_ = os.Remove(probe.Name())
	return &fileCache{dir: dir, max: max, entries: map[string]*list.Element{}, recent: list.New(), flights: map[string]chan struct{}{}}, nil
}

// cacheKey is the name a request's answer is kept under, or "" for a request that is not ours.
func cacheKey(host *hostState, r *http.Request) string {
	if host == nil || r.Method != http.MethodGet || isWebSocketUpgrade(r) || r.URL.RawQuery != "" {
		return ""
	}
	p := r.URL.Path
	// One file has one name: no other spelling of a path is kept.
	if r.URL.EscapedPath() != p || path.Clean(p) != p {
		return ""
	}
	if !host.isFile(r) {
		return ""
	}
	return canonHost(r.Host) + "|" + encodingOf(r) + "|" + p
}

// encodingOf is the one thing of a visitor's request that the answer may vary by.
func encodingOf(r *http.Request) string {
	for _, offer := range strings.Split(strings.ToLower(r.Header.Get("Accept-Encoding")), ",") {
		name, weight, _ := strings.Cut(strings.TrimSpace(offer), ";")
		weight = strings.ReplaceAll(weight, " ", "")
		if strings.TrimSpace(name) == "gzip" && strings.Trim(strings.TrimPrefix(weight, "q="), "0.") != "" || name == "gzip" && weight == "" {
			return "gzip"
		}
	}
	return "identity"
}

// serve answers from the cache, filling it first when it must. False: the caller
// proxies the request as usual. fetch sends a request to the app.
func (c *fileCache) serve(w http.ResponseWriter, r *http.Request, key string, fetch http.HandlerFunc) bool {
	for {
		c.mu.Lock()
		have := c.get(key)
		if have != nil && time.Now().Before(have.until) {
			c.hits++
			c.mu.Unlock()
			return c.send(w, r, have)
		}
		if flight, busy := c.flights[key]; busy {
			c.mu.Unlock()
			select {
			case <-flight:
			case <-r.Context().Done():
				return true
			}
			// Whoever fetched it has put it there, or found that it is not to be kept.
			c.mu.Lock()
			have = c.get(key)
			c.mu.Unlock()
			return have != nil && c.send(w, r, have)
		}
		flight := make(chan struct{})
		c.flights[key] = flight
		c.misses++
		c.mu.Unlock()

		got := c.fill(r, key, have, fetch)

		c.mu.Lock()
		delete(c.flights, key)
		c.mu.Unlock()
		close(flight)
		return got != nil && c.send(w, r, got)
	}
}

// fill asks the app, and returns what to send: the new file, the old one if it still
// holds or if the app cannot be reached, or nil.
func (c *fileCache) fill(r *http.Request, key string, have *cachedFile, fetch http.HandlerFunc) *cachedFile {
	// Not the visitor's context: others wait for this file too.
	ctx, cancel := context.WithTimeout(context.Background(), cacheFetch)
	defer cancel()
	ask := r.Clone(ctx)
	ask.Header = http.Header{"Accept-Encoding": {encodingOf(r)}}
	for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host"} {
		if v := r.Header.Values(name); len(v) > 0 {
			ask.Header[name] = v
		}
	}
	if have != nil && have.header.Get("Etag") != "" {
		ask.Header.Set("If-None-Match", have.header.Get("Etag"))
	}
	c.mu.Lock()
	c.serial++
	name := filepath.Join(c.dir, strconv.FormatInt(c.serial, 10)+".cached")
	c.mu.Unlock()
	answer := &recorder{path: name, header: http.Header{}}
	fetch(answer, ask)
	err := answer.close()

	if have != nil && (answer.code == http.StatusNotModified || answer.code >= 500) {
		_ = os.Remove(name)
		life := 10 * time.Second // the app is away: ask again soon
		if answer.code == http.StatusNotModified {
			if life = lifetime(answer.header); life <= 0 {
				return nil
			}
		}
		renewed := *have
		renewed.until = time.Now().Add(life)
		c.mu.Lock()
		defer c.mu.Unlock()
		if answer.code != http.StatusNotModified {
			c.stale++
		}
		if at := c.entries[key]; at != nil {
			at.Value = &renewed
		}
		return &renewed
	}
	size, sizeErr := strconv.ParseInt(answer.header.Get("Content-Length"), 10, 64)
	life := lifetime(answer.header)
	if answer.code != http.StatusOK || err != nil || sizeErr != nil || size != answer.size || life <= 0 || size > c.max {
		_ = os.Remove(name)
		c.mu.Lock()
		c.drop(key)
		c.mu.Unlock()
		return nil
	}
	for _, own := range []string{"Date", "Connection", "Keep-Alive", "Transfer-Encoding", "Traceresponse"} {
		answer.header.Del(own)
	}
	made := &cachedFile{key: key, path: name, size: size, header: answer.header, until: time.Now().Add(life)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop(key)
	c.entries[key] = c.recent.PushFront(made)
	c.used += size
	for c.used > c.max {
		c.drop(c.recent.Back().Value.(*cachedFile).key)
	}
	return made
}

// get and drop are called with the lock held.
func (c *fileCache) get(key string) *cachedFile {
	at := c.entries[key]
	if at == nil {
		return nil
	}
	c.recent.MoveToFront(at)
	return at.Value.(*cachedFile)
}

func (c *fileCache) drop(key string) {
	at := c.entries[key]
	if at == nil {
		return
	}
	file := c.recent.Remove(at).(*cachedFile)
	delete(c.entries, key)
	c.used -= file.size
	_ = os.Remove(file.path) // whoever is reading it reads on
}

// send lets net/http do ranges and If-None-Match. False when the file has just gone.
func (c *fileCache) send(w http.ResponseWriter, r *http.Request, file *cachedFile) bool {
	f, err := os.Open(file.path)
	if err != nil {
		return false
	}
	defer f.Close()
	copyHeader(w.Header(), file.header)
	w.Header().Del("Content-Length")
	http.ServeContent(&pacedWriter{w, r.Context(), c.pace}, r, "", time.Time{}, f)
	return true
}

// pace shares one outgoing rate between all downloads from the cache, so that they
// leave room on the line for what cannot wait: the machines' pictures and sound.
type pace struct {
	perSecond float64 // bytes; 0 for no limit
	mu        sync.Mutex
	free      time.Time // when the line has sent everything promised so far
}

// slack is how much may leave at once after a quiet moment.
const slack = 100 * time.Millisecond

func (p *pace) wait(ctx context.Context, n int) error {
	if p == nil || p.perSecond <= 0 {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	if p.free.Before(now) {
		p.free = now
	}
	p.free = p.free.Add(time.Duration(float64(n) / p.perSecond * float64(time.Second)))
	due := p.free.Sub(now) - slack
	p.mu.Unlock()
	if due <= 0 {
		return nil
	}
	timer := time.NewTimer(due)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type pacedWriter struct {
	http.ResponseWriter
	ctx  context.Context
	pace *pace
}

func (w *pacedWriter) Write(b []byte) (int, error) {
	if err := w.pace.wait(w.ctx, len(b)); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(b)
}

type cacheView struct {
	Files  int   `json:"files"`
	Bytes  int64 `json:"bytes"`
	Limit  int64 `json:"limit"`
	Hits   int64 `json:"hits"`
	Misses int64 `json:"misses"`
	Stale  int64 `json:"stale"`
}

func (c *fileCache) view() *cacheView {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return &cacheView{Files: len(c.entries), Bytes: c.used, Limit: c.max, Hits: c.hits, Misses: c.misses, Stale: c.stale}
}

// lifetime is how long the app lets everybody share an answer; 0 for not at all.
func lifetime(h http.Header) time.Duration {
	if len(h.Values("Set-Cookie")) > 0 {
		return 0
	}
	for _, name := range strings.Split(strings.ToLower(strings.Join(h.Values("Vary"), ",")), ",") {
		if name = strings.TrimSpace(name); name != "" && name != "accept-encoding" {
			return 0
		}
	}
	public, secs := false, 0
	for _, part := range strings.Split(strings.ToLower(strings.Join(h.Values("Cache-Control"), ",")), ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "public":
			public = true
		case part == "private", part == "no-store", part == "no-cache":
			return 0
		case strings.HasPrefix(part, "max-age="):
			secs, _ = strconv.Atoi(strings.TrimPrefix(part, "max-age="))
		}
	}
	if !public || secs <= 0 {
		return 0
	}
	return time.Duration(min(secs, 365*24*3600)) * time.Second
}

// recorder writes a good answer to a file, as the ResponseWriter of an ordinary proxied request.
type recorder struct {
	path   string
	header http.Header
	code   int
	size   int64
	file   *os.File
	err    error
}

var errNotKept = errors.New("not kept")

func (a *recorder) Header() http.Header { return a.header }

func (a *recorder) WriteHeader(code int) {
	if a.code != 0 {
		return
	}
	a.code = code
	if code == http.StatusOK && lifetime(a.header) > 0 {
		a.file, a.err = os.OpenFile(a.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}
}

func (a *recorder) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	if a.file == nil || a.err != nil || a.size+int64(len(p)) > maxCachedFile {
		a.err = errNotKept
		return 0, a.err // ends the copy: the rest need not cross the line
	}
	n, err := a.file.Write(p)
	a.size += int64(n)
	a.err = err
	return n, err
}

// Flush is there because the proxy flushes after each piece, and stops when it cannot.
func (a *recorder) Flush() {}

func (a *recorder) close() error {
	if a.file == nil {
		return errNotKept
	}
	return errors.Join(a.err, a.file.Close())
}

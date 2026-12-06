package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestServer(t testing.TB, tune func(*Config)) (*httptest.Server, *Store) {
	t.Helper()

	cfg := defaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.Quota = 8 << 20
	cfg.MaxSize = 1 << 20
	cfg.MaxText = 64 << 10
	cfg.RatePerMin = 1_000_000
	cfg.Burst = 1_000_000
	cfg.Fsync = false
	if tune != nil {
		tune(&cfg)
	}

	st, err := OpenStore(cfg.DataDir, cfg.Quota, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	srv := httptest.NewServer(NewServer(&cfg, st).Handler())
	t.Cleanup(func() {
		srv.Close()
		st.Close()
	})
	return srv, st
}

// do runs a request and returns status, headers and body.
func do(t *testing.T, method, url string, body io.Reader, hdr map[string]string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res.StatusCode, res.Header, string(b)
}

// createRaw posts a body the way `curl --data-binary @f` does and returns the
// id from the url it echoes back.
func createRaw(t *testing.T, srv *httptest.Server, body, query string, hdr map[string]string) string {
	t.Helper()
	if hdr == nil {
		hdr = map[string]string{"Content-Type": "text/plain"}
	}
	code, _, out := do(t, "POST", srv.URL+"/"+query, strings.NewReader(body), hdr)
	if code != http.StatusCreated {
		t.Fatalf("create: status %d, body %q", code, out)
	}
	link := strings.TrimSpace(out)
	if !strings.HasPrefix(link, srv.URL+"/") {
		t.Fatalf("create: expected a url, got %q", out)
	}
	id := strings.TrimPrefix(link, srv.URL+"/")
	if i := strings.IndexByte(id, '/'); i >= 0 {
		id = id[:i]
	}
	return id
}

// createJSON is the only way to get the delete token back.
func createJSON(t *testing.T, srv *httptest.Server, body, query string) (id, token string) {
	t.Helper()
	u := srv.URL + "/" + query
	if query == "" {
		u += "?meta=1"
	} else {
		u += "&meta=1"
	}
	code, _, out := do(t, "POST", u, strings.NewReader(body),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusCreated {
		t.Fatalf("createJSON: status %d, body %q", code, out)
	}
	var m struct {
		ID          string `json:"id"`
		DeleteToken string `json:"delete_token"`
	}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("createJSON: %v (%q)", err, out)
	}
	return m.ID, m.DeleteToken
}

// ---------------------------------------------------------------------------

func TestRawPostRoundTrip(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	const body = "hello, kami\n"

	id := createRaw(t, srv, body, "", nil)

	code, h, out := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if code != 200 {
		t.Fatalf("get: status %d", code)
	}
	if out != body {
		t.Fatalf("get: body %q, want %q", out, body)
	}
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type %q", ct)
	}
	if h.Get("ETag") == "" {
		t.Fatal("missing ETag")
	}
	if h.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("accept-ranges %q", h.Get("Accept-Ranges"))
	}
}

func TestBrowserGetsHTMLCurlGetsText(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	id := createRaw(t, srv, "<script>alert(1)</script>", "", nil)

	code, _, html := do(t, "GET", srv.URL+"/"+id, nil,
		map[string]string{"Accept": "text/html,application/xhtml+xml"})
	if code != 200 || !strings.Contains(html, "<!doctype html>") {
		t.Fatalf("browser view: status %d", code)
	}
	// The paste must be escaped in the html view.
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatal("paste content was not escaped in the html view")
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Fatal("expected escaped content in the html view")
	}

	_, _, raw := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if raw != "<script>alert(1)</script>" {
		t.Fatalf("raw: %q", raw)
	}

	// ?raw=1 forces raw even for a browser.
	_, _, forced := do(t, "GET", srv.URL+"/"+id+"?raw=1", nil,
		map[string]string{"Accept": "text/html"})
	if forced != "<script>alert(1)</script>" {
		t.Fatalf("?raw=1: %q", forced)
	}
}

func TestRangeAndConditional(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	id := createRaw(t, srv, "0123456789", "", nil)

	code, h, out := do(t, "GET", srv.URL+"/"+id, nil,
		map[string]string{"Accept": "*/*", "Range": "bytes=2-5"})
	if code != http.StatusPartialContent {
		t.Fatalf("range: status %d", code)
	}
	if out != "2345" {
		t.Fatalf("range: body %q", out)
	}
	if cr := h.Get("Content-Range"); cr != "bytes 2-5/10" {
		t.Fatalf("content-range %q", cr)
	}

	etag := h.Get("ETag")
	if etag == "" {
		t.Fatal("no etag on range response")
	}
	code, _, _ = do(t, "GET", srv.URL+"/"+id, nil,
		map[string]string{"Accept": "*/*", "If-None-Match": etag})
	if code != http.StatusNotModified {
		t.Fatalf("if-none-match: status %d, want 304", code)
	}
}

func TestPutIsAFileUpload(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	// curl -T sends PUT with no filename and no Accept header.
	code, _, out := do(t, "PUT", srv.URL+"/", strings.NewReader("binary-ish payload"), nil)
	if code != http.StatusCreated {
		t.Fatalf("put: status %d, body %q", code, out)
	}
	id := strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")
	_, _, got := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if got != "binary-ish payload" {
		t.Fatalf("put round trip: %q", got)
	}
}

func TestWgetPostFile(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	// wget --post-file sends the raw body as x-www-form-urlencoded, with no
	// multipart encoding at all. Treating it as a form would lose the file.
	code, _, out := do(t, "POST", srv.URL+"/", strings.NewReader("line one\nline two\n"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if code != http.StatusCreated {
		t.Fatalf("wget post: status %d", code)
	}
	id := strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")
	_, _, got := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if got != "line one\nline two\n" {
		t.Fatalf("wget round trip: %q", got)
	}
}

func TestMultipartUploadKeepsFilename(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	fw.Write([]byte("from multipart"))
	mw.Close()

	code, _, out := do(t, "POST", srv.URL+"/", &buf,
		map[string]string{"Content-Type": mw.FormDataContentType()})
	if code != http.StatusCreated {
		t.Fatalf("multipart: status %d, body %q", code, out)
	}
	link := strings.TrimSpace(out)
	if !strings.HasSuffix(link, "/notes.txt") {
		t.Fatalf("expected filename in url, got %q", link)
	}

	_, h, got := do(t, "GET", link, nil, map[string]string{"Accept": "*/*"})
	if got != "from multipart" {
		t.Fatalf("multipart round trip: %q", got)
	}
	if cd := h.Get("Content-Disposition"); !strings.Contains(cd, "notes.txt") {
		t.Fatalf("content-disposition %q", cd)
	}
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type %q", ct)
	}
}

func TestExpiry(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	id := createRaw(t, srv, "short lived", "?expire=60ms", nil)
	if code, _, _ := do(t, "GET", srv.URL+"/"+id, nil, nil); code != 200 {
		t.Fatalf("before expiry: status %d", code)
	}

	time.Sleep(120 * time.Millisecond)

	code, _, out := do(t, "GET", srv.URL+"/"+id, nil, nil)
	if code != http.StatusGone {
		t.Fatalf("after expiry: status %d, body %q", code, out)
	}
}

func TestSweepRemovesBlobs(t *testing.T) {
	srv, st := newTestServer(t, nil)
	createRaw(t, srv, "will be swept", "?expire=1ms", nil)
	time.Sleep(20 * time.Millisecond)

	if err := st.sweep(t.Context()); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n := countBlobs(t, st); n != 0 {
		t.Fatalf("blob files after sweep: %d, want 0", n)
	}
}

func TestDedupSharesOneBlob(t *testing.T) {
	srv, st := newTestServer(t, nil)
	const body = "identical content"

	a, tokA := createJSON(t, srv, body, "")
	b, tokB := createJSON(t, srv, body, "")

	if a == b {
		t.Fatal("two uploads must get distinct ids, or you can probe for content")
	}
	if n := countBlobs(t, st); n != 1 {
		t.Fatalf("blob files: %d, want 1", n)
	}

	// Deleting one must keep the other readable.
	code, _, _ := do(t, "DELETE", srv.URL+"/"+a+"?token="+tokA, nil, nil)
	if code != 200 {
		t.Fatalf("delete: status %d", code)
	}
	_, _, got := do(t, "GET", srv.URL+"/"+b, nil, map[string]string{"Accept": "*/*"})
	if got != body {
		t.Fatalf("surviving paste: %q", got)
	}
	if n := countBlobs(t, st); n != 1 {
		t.Fatalf("blob files: %d, want 1 (still referenced)", n)
	}

	do(t, "DELETE", srv.URL+"/"+b+"?token="+tokB, nil, nil)
	if n := countBlobs(t, st); n != 0 {
		t.Fatalf("blob files: %d, want 0 (orphan collected)", n)
	}
}

func TestDeleteAuth(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	id, tok := createJSON(t, srv, "secret", "")

	if code, _, _ := do(t, "DELETE", srv.URL+"/"+id+"?token=wrong", nil, nil); code != http.StatusForbidden {
		t.Fatalf("wrong token: status %d, want 403", code)
	}
	if code, _, _ := do(t, "DELETE", srv.URL+"/"+id, nil, nil); code != http.StatusForbidden {
		t.Fatalf("missing token: status %d, want 403", code)
	}

	if code, _, _ := do(t, "DELETE", srv.URL+"/"+id+"?token="+tok, nil, nil); code != 200 {
		t.Fatalf("right token: status %d", code)
	}
	if code, _, _ := do(t, "GET", srv.URL+"/"+id, nil, nil); code != http.StatusNotFound {
		t.Fatalf("after delete: status %d, want 404", code)
	}
}

func TestLimits(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	t.Run("empty", func(t *testing.T) {
		code, _, _ := do(t, "POST", srv.URL+"/", strings.NewReader(""),
			map[string]string{"Content-Type": "text/plain"})
		if code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", code)
		}
	})

	t.Run("too large paste", func(t *testing.T) {
		big := strings.Repeat("x", 64<<10+10)
		code, _, _ := do(t, "POST", srv.URL+"/", strings.NewReader(big),
			map[string]string{"Content-Type": "text/plain"})
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", code)
		}
	})

	t.Run("too large upload", func(t *testing.T) {
		big := strings.Repeat("x", 1<<20+10)
		code, _, _ := do(t, "PUT", srv.URL+"/", strings.NewReader(big), nil)
		if code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status %d, want 413", code)
		}
	})

	t.Run("quota", func(t *testing.T) {
		srv2, _ := newTestServer(t, func(c *Config) { c.Quota = 100 })
		code, _, out := do(t, "POST", srv2.URL+"/", strings.NewReader(strings.Repeat("y", 200)),
			map[string]string{"Content-Type": "text/plain"})
		if code != http.StatusInsufficientStorage {
			t.Fatalf("status %d, want 507 (body %q)", code, out)
		}
	})

	t.Run("quota counts blobs not pastes", func(t *testing.T) {
		srv2, st := newTestServer(t, func(c *Config) { c.Quota = 100 })
		body := strings.Repeat("z", 50)
		for i := 0; i < 5; i++ {
			// Five pastes, one blob: dedupe must not be charged five times.
			if code, _, _ := do(t, "POST", srv2.URL+"/", strings.NewReader(body),
				map[string]string{"Content-Type": "text/plain"}); code != http.StatusCreated {
				t.Fatalf("paste %d: status %d", i, code)
			}
		}
		if used := st.Used(); used != 50 {
			t.Fatalf("used: %d, want 50", used)
		}
	})
}

func TestHTMLUploadIsNotServedInline(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	code, _, out := do(t, "POST", srv.URL+"/", strings.NewReader("<html><body>hi</body></html>"),
		map[string]string{"Content-Type": "text/html"})
	if code != http.StatusCreated {
		t.Fatalf("status %d", code)
	}
	id := strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")

	_, h, _ := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("html must download, got content-disposition %q", cd)
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("html must be sandboxed, got CSP %q", csp)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff")
	}
}

func TestJSONResponse(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	code, h, out := do(t, "POST", srv.URL+"/?expire=1d&meta=1", strings.NewReader("hi"),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusCreated {
		t.Fatalf("status %d", code)
	}
	if ct := h.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type %q", ct)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json: %v (%q)", err, out)
	}
	for _, k := range []string{"id", "url", "raw", "size", "mime", "expires_at", "delete_token"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("json missing %q: %v", k, got)
		}
	}
	if got["expires_at"] == nil {
		t.Fatal("expires_at should be set for ?expire=1d")
	}
}

func TestSuffixAndNamePaths(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	id := createRaw(t, srv, "extension fallback", "", nil)

	_, _, got := do(t, "GET", srv.URL+"/"+id+"/raw", nil, map[string]string{"Accept": "*/*"})
	if got != "extension fallback" {
		t.Fatalf("/<id>/raw: %q", got)
	}
	_, _, got = do(t, "GET", srv.URL+"/"+id+"/pretty-name.txt", nil, map[string]string{"Accept": "*/*"})
	if got != "extension fallback" {
		t.Fatalf("/<id>/<name>: %q", got)
	}
}

func TestConcurrentUploads(t *testing.T) {
	srv, st := newTestServer(t, func(c *Config) {
		c.MaxText = 8 << 10
	})

	var wg sync.WaitGroup
	ids := make([]string, 40)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf("payload number %d", i)
			res, err := http.Post(srv.URL+"/", "text/plain", strings.NewReader(body))
			if err != nil {
				t.Errorf("upload %d: %v", i, err)
				return
			}
			defer res.Body.Close()
			out, _ := io.ReadAll(res.Body)
			if res.StatusCode != http.StatusCreated {
				t.Errorf("upload %d: status %d, body %q", i, res.StatusCode, out)
				return
			}
			ids[i] = strings.TrimPrefix(strings.TrimSpace(string(out)), srv.URL+"/")
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for i, id := range ids {
		if id == "" {
			t.Fatalf("upload %d produced no id", i)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
		_, _, got := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
		if got != fmt.Sprintf("payload number %d", i) {
			t.Fatalf("upload %d round trip: %q", i, got)
		}
	}
	if n := countBlobs(t, st); n != len(ids) {
		t.Fatalf("blob files: %d, want %d", n, len(ids))
	}
}

func TestParseTTL(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		err  bool
	}{
		{"", 0, false},
		{"never", 0, false},
		{"1h", time.Hour, false},
		{"1d", 24 * time.Hour, false},
		{"1w", 7 * 24 * time.Hour, false},
		{"30d", 30 * 24 * time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{"2d", 48 * time.Hour, false},
		{"-5m", 0, true},
		{"banana", 0, true},
		{"400d", maxTTL, false},
	}
	for _, c := range cases {
		got, err := parseTTL(c.in)
		if c.err {
			if err == nil {
				t.Errorf("parseTTL(%q): expected error, got %v", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseTTL(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseTTL(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd": "passwd",
		"/abs/path.txt":    "path.txt",
		"..":               "",
		"":                 "",
		"normal.txt":       "normal.txt",
		"with space.md":    "with space.md",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// custom links

func TestCustomID(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	code, _, out := do(t, "POST", srv.URL+"/?slug=my-note", strings.NewReader("hi"),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusCreated {
		t.Fatalf("create: status %d, body %q", code, out)
	}
	if got := strings.TrimSpace(out); got != srv.URL+"/my-note" {
		t.Fatalf("url: %q, want %s/my-note", got, srv.URL)
	}

	_, _, body := do(t, "GET", srv.URL+"/my-note", nil, map[string]string{"Accept": "*/*"})
	if body != "hi" {
		t.Fatalf("get: %q", body)
	}
}

func TestCustomIDCollision(t *testing.T) {
	srv, st := newTestServer(t, nil)

	if code, _, out := do(t, "POST", srv.URL+"/?slug=taken", strings.NewReader("first"),
		map[string]string{"Content-Type": "text/plain"}); code != http.StatusCreated {
		t.Fatalf("first: status %d, body %q", code, out)
	}

	code, _, out := do(t, "POST", srv.URL+"/?slug=taken", strings.NewReader("second"),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusConflict {
		t.Fatalf("second: status %d, want 409 (body %q)", code, out)
	}
	// A 409 must not have created a random-id fallback behind our back.
	if n := countFiles(t, st); n != 1 {
		t.Fatalf("files after collision: %d, want 1", n)
	}
	_, _, body := do(t, "GET", srv.URL+"/taken", nil, map[string]string{"Accept": "*/*"})
	if body != "first" {
		t.Fatalf("collision overwrote the original: %q", body)
	}
}

func TestCustomIDValidation(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	bad := map[string]string{
		"slash":      "a/b",
		"space":      "a b",
		"dot":        "a.b",
		"percent":    "%41",
		"question":   "a?b",
		"hash":       "a#b",
		"unicode":    "héllo",
		"reserved":   "raw",
		"reservedUp": "Upload",
		"tooLong":    strings.Repeat("a", maxCustomID+1),
	}
	for name, slug := range bad {
		t.Run(name, func(t *testing.T) {
			u := srv.URL + "/?slug=" + url.QueryEscape(slug)
			code, _, out := do(t, "POST", u, strings.NewReader("x"),
				map[string]string{"Content-Type": "text/plain"})
			if code != http.StatusBadRequest {
				t.Fatalf("slug %q: status %d, want 400 (body %q)", slug, code, out)
			}
		})
	}

	good := []string{"a", "my-note", "my_note", "ABC123", strings.Repeat("z", maxCustomID)}
	for _, slug := range good {
		u := srv.URL + "/?slug=" + url.QueryEscape(slug)
		code, _, out := do(t, "POST", u, strings.NewReader("x"),
			map[string]string{"Content-Type": "text/plain"})
		if code != http.StatusCreated {
			t.Fatalf("slug %q: status %d, want 201 (body %q)", slug, code, out)
		}
	}
}

func TestCustomIDFreedAfterDelete(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	id, tok := createJSON(t, srv, "v1", "?slug=recyclable")
	if id != "recyclable" {
		t.Fatalf("id %q", id)
	}
	if code, _, _ := do(t, "DELETE", srv.URL+"/recyclable?token="+tok, nil, nil); code != 200 {
		t.Fatalf("delete: status %d", code)
	}

	code, _, out := do(t, "POST", srv.URL+"/?slug=recyclable", strings.NewReader("v2"),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusCreated {
		t.Fatalf("reuse: status %d, body %q", code, out)
	}
	_, _, body := do(t, "GET", srv.URL+"/recyclable", nil, map[string]string{"Accept": "*/*"})
	if body != "v2" {
		t.Fatalf("reused slug serves %q", body)
	}
}

func TestCustomIDDoesNotShadowRoutes(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	for _, slug := range []string{"raw", "upload", "healthz", "style", "app"} {
		u := srv.URL + "/?slug=" + url.QueryEscape(slug)
		if code, _, _ := do(t, "POST", u, strings.NewReader("x"),
			map[string]string{"Content-Type": "text/plain"}); code != http.StatusBadRequest {
			t.Fatalf("slug %q was accepted, shadowing a route", slug)
		}
	}

	if code, _, _ := do(t, "GET", srv.URL+"/style.css", nil, nil); code != 200 {
		t.Fatalf("style.css: %d", code)
	}
	if code, _, _ := do(t, "GET", srv.URL+"/healthz", nil, nil); code != 200 {
		t.Fatalf("healthz: %d", code)
	}
}

func TestParseCustomID(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  bool
	}{
		{"", "", false},
		{"  ", "", false},
		{"abc", "abc", false},
		{" a-note ", "a-note", false},
		{"A_z-9", "A_z-9", false},
		{strings.Repeat("a", maxCustomID), strings.Repeat("a", maxCustomID), false},
		{strings.Repeat("a", maxCustomID+1), "", true},
		{"a b", "", true},
		{"a.b", "", true},
		{"a/b", "", true},
		{"a?b", "", true},
		{"héllo", "", true},
		{"raw", "", true},
		{"RAW", "", true},
	}
	for _, c := range cases {
		got, err := parseCustomID(c.in)
		if c.err {
			if err == nil {
				t.Errorf("parseCustomID(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseCustomID(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseCustomID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestCustomIDConcurrentClaim races N uploads at the same slug. Exactly one
// may win, and the winner's content must be what the url serves afterwards.
func TestCustomIDConcurrentClaim(t *testing.T) {
	srv, st := newTestServer(t, nil)

	const n = 20
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf("claimant %d", i)
			res, err := http.Post(srv.URL+"/?slug=contested", "text/plain", strings.NewReader(body))
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
				return
			}
			defer res.Body.Close()
			io.Copy(io.Discard, res.Body)
			codes[i] = res.StatusCode
		}(i)
	}
	wg.Wait()

	created, conflict := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("unexpected status %d", c)
		}
	}
	if created != 1 {
		t.Fatalf("created %d pastes at one slug, want exactly 1", created)
	}
	if conflict != n-1 {
		t.Fatalf("conflicts %d, want %d", conflict, n-1)
	}
	if got := countFiles(t, st); got != 1 {
		t.Fatalf("rows: %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------

func countBlobs(t *testing.T, st *Store) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(st.blobs, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk blobs: %v", err)
	}
	return n
}

func countFiles(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&n); err != nil {
		t.Fatalf("count files: %v", err)
	}
	return n
}

// TestSendfilePathSurvivesWrapping guards the hot path: http.ServeContent only
// reaches sendfile(2) if the ResponseWriter still implements io.ReaderFrom.
// A logging wrapper that hides it turns every download into a userspace copy.
func TestSendfilePathSurvivesWrapping(t *testing.T) {
	var rw http.ResponseWriter = &statusWriter{ResponseWriter: nopResponseWriter{}}
	if _, ok := rw.(io.ReaderFrom); !ok {
		t.Fatal("statusWriter drops io.ReaderFrom, so sendfile is bypassed")
	}
	if _, ok := rw.(http.Flusher); !ok {
		t.Fatal("statusWriter drops http.Flusher")
	}
}

type nopResponseWriter struct{}

func (nopResponseWriter) Header() http.Header         { return http.Header{} }
func (nopResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (nopResponseWriter) WriteHeader(int)             {}

func TestParseSize(t *testing.T) {
	cases := map[string]int64{
		"104857600": 100 << 20,
		"20GiB":     20 << 30,
		"100MiB":    100 << 20,
		"1MiB":      1 << 20,
		"500MB":     500_000_000,
		"1k":        1 << 10,
		"2G":        2 << 30,
		"512b":      512,
		"0":         0,
	}
	for in, want := range cases {
		got, err := parseSize(in)
		if err != nil {
			t.Errorf("parseSize(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseSize(%q) = %d, want %d", in, got, want)
		}
	}
	for _, bad := range []string{"", "-5MiB", "banana", "MiB"} {
		if _, err := parseSize(bad); err == nil {
			t.Errorf("parseSize(%q): expected error", bad)
		}
	}
}

// TestFlagDefaults guards the invariant that bit us once: a zero value for a
// size limit silently rejects every upload.
func TestFlagDefaults(t *testing.T) {
	cfg := defaultConfig()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	bindFlags(fs, &cfg)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cfg.MaxSize <= 0 || cfg.MaxText <= 0 || cfg.Quota <= 0 {
		t.Fatalf("zero size limit: max-size=%d max-text=%d quota=%d",
			cfg.MaxSize, cfg.MaxText, cfg.Quota)
	}
	if cfg.MaxText > cfg.MaxSize {
		t.Fatalf("max-text (%d) exceeds max-size (%d)", cfg.MaxText, cfg.MaxSize)
	}
	if cfg.Quota < cfg.MaxSize {
		t.Fatalf("quota (%d) is smaller than a single upload (%d)", cfg.Quota, cfg.MaxSize)
	}
	if !cfg.Fsync {
		t.Fatal("fsync should default on")
	}

	// And the human-readable forms parse.
	cfg2 := defaultConfig()
	fs2 := flag.NewFlagSet("test", flag.ContinueOnError)
	bindFlags(fs2, &cfg2)
	if err := fs2.Parse([]string{"-quota", "20GiB", "-max-size", "100MiB", "-max-text", "256KB"}); err != nil {
		t.Fatalf("parse sizes: %v", err)
	}
	if cfg2.Quota != 20<<30 || cfg2.MaxSize != 100<<20 || cfg2.MaxText != 256_000 {
		t.Fatalf("size flags: %+v", cfg2)
	}
}

func TestViewCounter(t *testing.T) {
	srv, st := newTestServer(t, nil)
	id := createRaw(t, srv, "counted", "", nil)

	for i := 0; i < 3; i++ {
		do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	}
	st.flushHits(t.Context())

	f, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Hits != 3 {
		t.Fatalf("hits: %d, want 3", f.Hits)
	}
}

// ---------------------------------------------------------------------------
// paste vs upload: how the content arrived decides how it is served back

func TestUploadedTextFileDownloads(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	// The reported case: a .txt dropped into the upload box must download, not
	// render, even though text/plain is perfectly safe to display.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "notes.txt")
	fw.Write([]byte("some notes\n"))
	mw.Close()

	code, _, out := do(t, "POST", srv.URL+"/", &buf,
		map[string]string{"Content-Type": mw.FormDataContentType()})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, out)
	}
	link := strings.TrimSpace(out)

	_, h, body := do(t, "GET", link, nil,
		map[string]string{"Accept": "text/html,application/xhtml+xml"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("uploaded .txt should download, got %q", cd)
	}
	if !strings.Contains(h.Get("Content-Disposition"), "notes.txt") {
		t.Fatalf("filename lost: %q", h.Get("Content-Disposition"))
	}
	// And the bytes are still the bytes, not an html viewer.
	if body != "some notes\n" {
		t.Fatalf("body: %q", body)
	}
}

func TestUploadedTextFileDownloadsViaPut(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	code, _, out := do(t, "PUT", srv.URL+"/?name=report.txt", strings.NewReader("csv,data\n1,2\n"), nil)
	if code != http.StatusCreated {
		t.Fatalf("put: %d %s", code, out)
	}
	id := strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")
	id = strings.SplitN(id, "/", 2)[0]

	_, h, _ := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "text/html"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("PUT upload should download, got %q", cd)
	}
}

func TestPastedCodePreservesWhitespace(t *testing.T) {
	srv, _ := newTestServer(t, nil)
	code := "func main() {\n\tif ready {\n\t\tfmt.Println(\"ok\")\n\t}\n}\n"
	id := createRaw(t, srv, code, "", nil)

	_, _, html := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "text/html"})
	for _, line := range []string{"func main() {", "\tif ready {", "\t\tfmt.Println(", "\t}", "}\n"} {
		if !strings.Contains(html, line) {
			t.Fatalf("viewer lost whitespace sequence %q in %q", line, html)
		}
	}

	_, _, raw := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if raw != code {
		t.Fatalf("raw code changed: got %q, want %q", raw, code)
	}
}

func TestPastedTextRendersInline(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	id := createRaw(t, srv, "just a note", "", nil)

	_, _, body := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "text/html"})
	if !strings.Contains(body, "<!doctype html>") {
		t.Fatal("paste should render the viewer page")
	}

	// And curl still gets the bare bytes.
	_, h, raw := do(t, "GET", srv.URL+"/"+id, nil, map[string]string{"Accept": "*/*"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("paste raw should be inline, got %q", cd)
	}
	if raw != "just a note" {
		t.Fatalf("raw: %q", raw)
	}
}

func TestDispositionOverrides(t *testing.T) {
	srv, _ := newTestServer(t, nil)

	// A paste can be forced to download.
	id := createRaw(t, srv, "text", "", nil)
	_, h, _ := do(t, "GET", srv.URL+"/"+id+"?dl=1", nil, map[string]string{"Accept": "text/html"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("?dl=1 on a paste: %q", cd)
	}

	// A file can be forced inline, which is how you view an uploaded .txt.
	code, _, out := do(t, "PUT", srv.URL+"/?name=x.txt", strings.NewReader("view me"), nil)
	if code != http.StatusCreated {
		t.Fatalf("put: %d", code)
	}
	fid := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/"), "/", 2)[0]

	_, h, body := do(t, "GET", srv.URL+"/"+fid+"?raw=1", nil, map[string]string{"Accept": "text/html"})
	if cd := h.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("?raw=1 on a file: %q", cd)
	}
	if body != "view me" {
		t.Fatalf("?raw=1 body: %q", body)
	}
}

func TestKindIsPersisted(t *testing.T) {
	srv, st := newTestServer(t, nil)

	pasteID := createRaw(t, srv, "paste", "", nil)
	code, _, out := do(t, "PUT", srv.URL+"/?name=f.txt", strings.NewReader("file"), nil)
	if code != http.StatusCreated {
		t.Fatalf("put: %d", code)
	}
	fileID := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/"), "/", 2)[0]

	for id, want := range map[string]Kind{pasteID: KindText, fileID: KindFile} {
		f, err := st.Get(t.Context(), id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if f.Kind != want {
			t.Fatalf("%s: kind %q, want %q", id, f.Kind, want)
		}
	}

	// Kind must survive a cache miss, i.e. come back from sqlite.
	st.cache.del(fileID)
	f, err := st.Get(t.Context(), fileID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if f.Kind != KindFile {
		t.Fatalf("kind after cache eviction: %q", f.Kind)
	}
}

func TestKindOverrideParam(t *testing.T) {
	srv, st := newTestServer(t, nil)

	// POST normally means paste; ?kind=file makes it an upload.
	code, _, out := do(t, "POST", srv.URL+"/?kind=file", strings.NewReader("x"),
		map[string]string{"Content-Type": "text/plain"})
	if code != http.StatusCreated {
		t.Fatalf("status %d: %s", code, out)
	}
	id := strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")
	f, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != KindFile {
		t.Fatalf("?kind=file gave %q", f.Kind)
	}

	// PUT normally means file; ?kind=text makes it a paste.
	code, _, out = do(t, "PUT", srv.URL+"/?kind=text", strings.NewReader("y"), nil)
	if code != http.StatusCreated {
		t.Fatalf("status %d: %s", code, out)
	}
	id = strings.TrimPrefix(strings.TrimSpace(out), srv.URL+"/")
	f, err = st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Kind != KindText {
		t.Fatalf("?kind=text gave %q", f.Kind)
	}
}

// TestMigrationAddsKindColumn opens a database created before the kind column
// existed and checks it still works. CREATE TABLE IF NOT EXISTS would silently
// leave the column missing.
func TestMigrationAddsKindColumn(t *testing.T) {
	dir := t.TempDir()

	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "kami.db"))
	if err != nil {
		t.Fatal(err)
	}
	oldSchema := `
CREATE TABLE blobs (sha256 TEXT PRIMARY KEY, size INTEGER NOT NULL, refs INTEGER NOT NULL) WITHOUT ROWID;
CREATE TABLE files (
	id TEXT PRIMARY KEY, sha256 TEXT NOT NULL, size INTEGER NOT NULL,
	mime TEXT NOT NULL, name TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL, expires_at INTEGER,
	hits INTEGER NOT NULL DEFAULT 0, delete_token TEXT NOT NULL
) WITHOUT ROWID;
INSERT INTO blobs VALUES('abc', 3, 1);
INSERT INTO files VALUES('legacy', 'abc', 3, 'text/plain', 'old.txt', 0, NULL, 0, 'tok');`
	if _, err := db.Exec(oldSchema); err != nil {
		t.Fatalf("old schema: %v", err)
	}
	db.Close()

	st, err := OpenStore(dir, 1<<20, false)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer st.Close()

	f, err := st.Get(t.Context(), "legacy")
	if err != nil {
		t.Fatalf("read legacy row: %v", err)
	}
	// A row that had a filename was an upload in the old code, so the backfill
	// has to mark it as one.
	if f.Kind != KindFile {
		t.Fatalf("legacy kind: %q, want %q", f.Kind, KindFile)
	}

	// And new writes work against the migrated table.
	nf, err := st.Put(t.Context(), strings.NewReader("new"), PutOptions{
		MaxSize: 100, Kind: KindFile,
	})
	if err != nil {
		t.Fatalf("put after migrate: %v", err)
	}
	if nf.Kind != KindFile {
		t.Fatalf("new kind: %q", nf.Kind)
	}

	// Re-running the migration must be a no-op, not an error.
	if err := migrate(st.db); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

func TestMetaCacheOwnsValuesAndBoundsKeyHistory(t *testing.T) {
	cache := newMetaCache(4)
	original := &File{ID: "shared", Hits: 1}
	cache.put(original)

	original.Hits = 99
	if got := cache.hitCount("shared"); got != 1 {
		t.Fatalf("cache shares put value: hits=%d", got)
	}
	if got := cache.get("shared"); got.Hits != 1 {
		t.Fatalf("get returned updated hits: %d", got.Hits)
	} else {
		got.Hits = 100
	}
	if got := cache.hitCount("shared"); got != 1 {
		t.Fatalf("mutating cache result changed hits: %d", got)
	}
	cache.bump("shared", 2)
	if got := cache.hitCount("shared"); got != 3 {
		t.Fatalf("bump hits=%d, want 3", got)
	}

	cache.del("shared")
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("id-%d", i)
		cache.put(&File{ID: id})
		cache.del(id)
	}
	if len(cache.keys) > cache.max*2 {
		t.Fatalf("key history grew to %d for cache max %d", len(cache.keys), cache.max)
	}
	if len(cache.m) != 0 {
		t.Fatalf("cache retains %d deleted entries", len(cache.m))
	}
	for i := 0; i < 100; i++ {
		cache.put(&File{ID: fmt.Sprintf("live-%d", i)})
	}
	if len(cache.m) > cache.max {
		t.Fatalf("cache size %d exceeds max %d", len(cache.m), cache.max)
	}
}

func TestMetaCacheConcurrentHitUpdates(t *testing.T) {
	cache := newMetaCache(8)
	cache.put(&File{ID: "shared", Hits: 1})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				cache.bump("shared", 1)
				cache.hitCount("shared")
			}
		}()
	}
	wg.Wait()
	if got := cache.hitCount("shared"); got != 8001 {
		t.Fatalf("hits=%d, want 8001", got)
	}
}

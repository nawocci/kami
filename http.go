package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Server struct {
	cfg   *Config
	store *Store
	lim   *limiter
	view  *template.Template
	errs  *template.Template
}

func NewServer(cfg *Config, st *Store) *Server {
	return &Server{
		cfg:   cfg,
		store: st,
		lim:   newLimiter(float64(cfg.RatePerMin)/60, float64(cfg.Burst)),
		view:  template.Must(template.New("view").Parse(viewPage)),
		errs:  template.Must(template.New("err").Parse(errorPage)),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Literal patterns outrank wildcards in Go's mux, so /style.css and
	// /app.js are safe next to /{id}.
	mux.HandleFunc("GET /style.css", s.asset("style.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /app.js", s.asset("app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok used=%d quota=%d\n", s.store.Used(), s.cfg.Quota)
	})

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /{$}", s.handleCreate)
	mux.HandleFunc("PUT /{$}", s.handleCreate)
	// `curl -T photo.jpg $HOST` appends the basename to the URL, so the
	// upload arrives as PUT /photo.jpg. Take the last segment as the name.
	mux.HandleFunc("PUT /{name}", s.handleCreate)
	mux.HandleFunc("PUT /{dir}/{name}", s.handleCreate)
	mux.HandleFunc("POST /upload", s.handleCreate)
	mux.HandleFunc("PUT /upload", s.handleCreate)

	mux.HandleFunc("GET /{id}", s.handleView)
	mux.HandleFunc("GET /{id}/raw", s.handleRaw)
	mux.HandleFunc("GET /{id}/{name}", s.handleRaw)
	mux.HandleFunc("DELETE /{id}", s.handleDelete)
	mux.HandleFunc("POST /{id}/delete", s.handleDelete)

	return s.recoverer(s.logger(mux))
}

// ---------------------------------------------------------------------------
// middleware

func (s *Server) logger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		slog.Debug("req",
			"method", r.Method, "path", r.URL.Path, "code", sw.code,
			"bytes", sw.n, "dur", time.Since(start).Round(time.Microsecond),
			"ip", s.clientIP(r))
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				slog.Error("panic", "path", r.URL.Path, "v", v)
				http.Error(w, "internal error", 500)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// statusWriter records the status code and byte count for logging. It has to
// forward the optional interfaces of the wrapped writer: http.ServeContent
// checks for io.ReaderFrom to decide whether it can use sendfile(2), and a
// wrapper that hides it silently turns every download into a userspace copy.
type statusWriter struct {
	http.ResponseWriter
	code int
	n    int64
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

func (w *statusWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.n += int64(n)
	return n, err
}

func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(src)
		w.n += n
		return n, err
	}
	return io.Copy(writerOnly{w}, src)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// writerOnly hides ReadFrom so io.Copy cannot recurse back into it.
type writerOnly struct{ io.Writer }

// ---------------------------------------------------------------------------
// create

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("up:" + s.clientIP(r)) {
		s.fail(w, r, http.StatusTooManyRequests, "rate limited, slow down")
		return
	}

	q := r.URL.Query()

	ttl, err := parseTTL(q.Get("expire"))
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}

	// ?slug= is the canonical name; ?id= is accepted because it is what people
	// guess first.
	customID, err := parseCustomID(firstNonEmpty(q.Get("slug"), q.Get("id")))
	if err != nil {
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}

	name := sanitizeName(q.Get("name"))
	if name == "" {
		name = sanitizeName(r.Header.Get("X-Filename"))
	}
	if name == "" {
		// curl -T photo.jpg $HOST arrives as PUT /photo.jpg.
		name = sanitizeName(r.PathValue("name"))
	}

	kind, limit := s.classify(r, name != "")
	if kind == KindText {
		// A paste has no filename; anything the client sent is noise.
		name = ""
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxSize+1)
	defer r.Body.Close()

	var (
		f    *File
		cerr error
	)
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mt == "multipart/form-data" {
		f, cerr = s.createMultipart(r, ttl, customID)
	} else {
		var hint string
		if name != "" {
			hint = mime.TypeByExtension(filepath.Ext(name))
		}
		f, cerr = s.store.Put(r.Context(), r.Body, PutOptions{
			MaxSize: limit, MIME: hint, Name: name, Kind: kind, TTL: ttl, ID: customID,
		})
	}
	if cerr != nil {
		s.storeError(w, r, cerr)
		return
	}

	s.respond(w, r, f, customID != "")
}

// classify decides whether a create is a paste or a file upload. That single
// answer sets the size limit and how the result is served back, so the two can
// never disagree.
//
// curl -T sends PUT, so PUT means "file". curl --data-binary and
// wget --post-file send POST, so POST means "paste". A filename anywhere means
// a file. ?kind=text or ?kind=file overrides all of it.
func (s *Server) classify(r *http.Request, hasFilename bool) (Kind, int64) {
	switch r.URL.Query().Get("kind") {
	case "text":
		return KindText, s.cfg.MaxText
	case "file":
		return KindFile, s.cfg.MaxSize
	}
	if r.Method == http.MethodPut || hasFilename {
		return KindFile, s.cfg.MaxSize
	}
	return KindText, s.cfg.MaxText
}

// createMultipart picks the first part that looks like a file. Browsers and
// `curl -F` both send one, so the filename comes for free.
func (s *Server) createMultipart(r *http.Request, ttl time.Duration, customID string) (*File, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, fmt.Errorf("bad multipart body")
	}
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return nil, ErrEmpty
		}
		if err != nil {
			return nil, err
		}

		if fn := p.FileName(); fn != "" {
			name := sanitizeName(fn)
			var hint string
			if name != "" {
				hint = mime.TypeByExtension(filepath.Ext(name))
			}
			kind, limit := s.classify(r, true)
			f, err := s.store.Put(r.Context(), p, PutOptions{
				MaxSize: limit, MIME: hint, Name: name, Kind: kind, TTL: ttl, ID: customID,
			})
			p.Close()
			return f, err
		}

		switch p.FormName() {
		case "text", "content", "c", "paste":
			kind, limit := s.classify(r, false)
			f, err := s.store.Put(r.Context(), p, PutOptions{
				MaxSize: limit, MIME: "text/plain; charset=utf-8", Kind: kind, TTL: ttl, ID: customID,
			})
			p.Close()
			return f, err
		}
		p.Close()
	}
}

// respond writes the url as bare text so `URL=$(curl ...)` works, unless the
// caller asked for json. The delete token only ever leaves the server here.
func (s *Server) respond(w http.ResponseWriter, r *http.Request, f *File, custom bool) {
	base := s.baseURL(r)
	link := base + "/" + f.ID
	// Append the filename so `wget <url>` lands on a sensible name. A chosen
	// link is already the url the caller asked for, so leave it alone; the
	// filename still travels in content-disposition.
	if f.Name != "" && !custom {
		link += "/" + url.PathEscape(f.Name)
	}

	q := r.URL.Query()
	if q.Get("meta") == "1" || strings.Contains(r.Header.Get("Accept"), "application/json") {
		out := map[string]any{
			"id":           f.ID,
			"url":          link,
			"raw":          base + "/" + f.ID + "/raw",
			"size":         f.Size,
			"mime":         f.MIME,
			"name":         f.Name,
			"kind":         string(f.Kind),
			"created":      f.Created.UTC().Format(time.RFC3339),
			"delete_token": f.DeleteToken,
		}
		if f.Permanent() {
			out["expires_at"] = nil
		} else {
			out["expires_at"] = f.ExpiresAt.UTC().Format(time.RFC3339)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(out)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	io.WriteString(w, link+"\n")
}

// ---------------------------------------------------------------------------
// read

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("get:" + s.clientIP(r)) {
		s.fail(w, r, http.StatusTooManyRequests, "rate limited, slow down")
		return
	}

	f, err := s.store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.store.RecordHit(f.ID)

	// Only pastes get the rendered page. An uploaded file goes straight to the
	// download path, whatever its mime type says it could be.
	if !wantsHTML(r) || f.Kind == KindFile || !isTextual(f.MIME) {
		s.serveBlob(w, r, f)
		return
	}

	blob, err := s.store.OpenBlob(f)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	defer blob.Close()

	body, err := io.ReadAll(io.LimitReader(blob, s.cfg.MaxText+1))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	// Too big to render comfortably; hand back the bytes instead.
	if int64(len(body)) > s.cfg.MaxText {
		s.serveBlob(w, r, f)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.view.Execute(w, map[string]any{
		"ID":      f.ID,
		"Content": string(body),
		"Size":    humanSize(f.Size),
		"MIME":    f.MIME,
		"Expires": expiryLabel(f),
		"Hits":    s.store.cache.hitCount(f.ID),
		"RawURL":  "/" + f.ID + "/raw",
	})
}

func (s *Server) handleRaw(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("get:" + s.clientIP(r)) {
		s.fail(w, r, http.StatusTooManyRequests, "rate limited, slow down")
		return
	}
	f, err := s.store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.store.RecordHit(f.ID)
	s.serveBlob(w, r, f)
}

// serveBlob is the hot path: one open(2) then http.ServeContent, which hands
// the file to sendfile(2) and takes care of Range and conditional requests.
func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request, f *File) {
	blob, err := s.store.OpenBlob(f)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	defer blob.Close()

	h := w.Header()
	h.Set("Content-Type", f.MIME)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", `"`+f.SHA256+`"`)
	h.Set("Accept-Ranges", "bytes")
	if f.Permanent() {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "public, max-age=300")
	}

	// How the content arrived decides how it goes back: an uploaded file always
	// downloads, a paste renders inline. Mime is only a safety net on top, for
	// pastes whose bytes a browser would execute. ?dl=1 and ?raw=1 override.
	q := r.URL.Query()
	disp := "inline"
	switch {
	case q.Get("dl") == "1":
		disp = "attachment"
	case q.Get("raw") == "1":
		disp = "inline"
	case f.Kind == KindFile || dangerousMIME(f.MIME):
		disp = "attachment"
	}
	if dangerousMIME(f.MIME) {
		h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}

	name := f.Name
	if name == "" {
		name = f.ID
	}
	h.Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"; filename*=UTF-8''%s`,
		disp, asciiName(name), url.PathEscape(name)))

	http.ServeContent(w, r, name, f.Created, blob)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		token = r.Header.Get("X-Delete-Token")
	}
	if err := s.store.Delete(r.Context(), r.PathValue("id"), token); err != nil {
		s.storeError(w, r, err)
		return
	}
	io.WriteString(w, "deleted\n")
}

// ---------------------------------------------------------------------------
// pages

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	io.WriteString(w, indexHTML)
}

func (s *Server) asset(name, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		io.WriteString(w, assets[name])
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if i := strings.IndexByte(xff, ','); i > 0 {
				return strings.TrimSpace(xff[:i])
			}
			return strings.TrimSpace(xff)
		}
		if rip := r.Header.Get("X-Real-IP"); rip != "" {
			return strings.TrimSpace(rip)
		}
	}

	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return strings.TrimSuffix(s.cfg.BaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if s.cfg.TrustProxy {
		if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
			scheme = strings.TrimSpace(p)
		}
	}
	return scheme + "://" + r.Host
}

// ---------------------------------------------------------------------------
// errors

func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		s.fail(w, r, http.StatusNotFound, "no such paste")
	case errors.Is(err, ErrExpired):
		s.fail(w, r, http.StatusGone, "this paste has expired")
	case errors.Is(err, ErrEmpty):
		s.fail(w, r, http.StatusBadRequest, "empty body: nothing to store")
	case errors.Is(err, ErrTooLarge):
		s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
	case errors.Is(err, ErrForbidden):
		s.fail(w, r, http.StatusForbidden, "bad delete token")
	case errors.Is(err, ErrQuota):
		s.fail(w, r, http.StatusInsufficientStorage, "storage quota reached")
	case errors.Is(err, ErrIDTaken):
		s.fail(w, r, http.StatusConflict, "that link is already taken")
	case errors.Is(err, ErrBadID):
		s.fail(w, r, http.StatusBadRequest, err.Error())
	default:
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		s.fail(w, r, http.StatusInternalServerError, "internal error: "+err.Error())
	}
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	if wantsHTML(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		s.errs.Execute(w, map[string]any{"Code": code, "Msg": msg})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}

// ---------------------------------------------------------------------------
// small helpers

// wantsHTML is the whole reason one url can serve both a browser and curl:
// browsers send Accept: text/html, curl sends */*.
func wantsHTML(r *http.Request) bool {
	q := r.URL.Query()
	if q.Get("raw") == "1" || q.Get("dl") == "1" {
		return false
	}
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") {
		return false
	}
	return strings.Contains(accept, "text/html")
}

func isTextual(m string) bool {
	m = strings.ToLower(strings.TrimSpace(strings.SplitN(m, ";", 2)[0]))
	if strings.HasPrefix(m, "text/") {
		return true
	}
	switch m {
	case "application/json", "application/xml", "application/javascript",
		"application/x-yaml", "application/yaml", "application/toml",
		"application/x-sh":
		return true
	}
	return false
}

func dangerousMIME(m string) bool {
	m = strings.ToLower(strings.TrimSpace(strings.SplitN(m, ";", 2)[0]))
	switch m {
	case "text/html", "application/xhtml+xml", "image/svg+xml",
		"application/xml", "text/xml", "application/javascript",
		"text/javascript", "application/x-shockwave-flash":
		return true
	}
	return false
}

func sanitizeName(n string) string {
	n = strings.TrimSpace(strings.ReplaceAll(n, "\\", "/"))
	if n == "" {
		return ""
	}
	n = filepath.Base(n)
	if n == "." || n == ".." || n == "/" {
		return ""
	}
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, n)
	n = strings.TrimLeft(n, ".")
	if rs := []rune(n); len(rs) > 96 {
		n = string(rs[:96])
	}
	return n
}

// asciiName keeps the plain filename= parameter safe; the real name goes in
// filename*= for clients that understand it.
func asciiName(n string) string {
	var b strings.Builder
	for _, r := range n {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "file"
	}
	return b.String()
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func expiryLabel(f *File) string {
	if f.Permanent() {
		return "permanent"
	}
	d := time.Until(f.ExpiresAt)
	switch {
	case d <= 0:
		return "expired"
	case d > 48*time.Hour:
		return fmt.Sprintf("%dd left", int(d.Hours()/24))
	case d > time.Hour:
		return fmt.Sprintf("%dh left", int(d.Hours()))
	case d > time.Minute:
		return fmt.Sprintf("%dm left", int(d.Minutes()))
	default:
		return "expiring"
	}
}

const maxTTL = 365 * 24 * time.Hour

// Custom link limits. The random default is 9 characters; a chosen one may be
// anything from a single character to a long readable phrase.
const (
	minCustomID = 1
	maxCustomID = 64
)

// reservedIDs would shadow a literal route or look like one. Dots are already
// excluded by the charset, so style.css / app.js cannot be formed.
var reservedIDs = map[string]bool{
	"raw": true, "upload": true, "healthz": true, "api": true,
	"static": true, "assets": true, "admin": true, "root": true,
	"index": true, "delete": true, "favicon": true, "robots": true,
	"style": true, "app": true,
}

// parseCustomID validates a user-chosen path segment. An empty input means
// "give me a random one".
//
// The charset is deliberately narrow: no dots, so /<id>.<ext> stays
// unambiguous; no slashes, so the value cannot escape its segment; nothing
// that needs escaping in a url or in a content-disposition header.
func parseCustomID(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) < minCustomID || len(raw) > maxCustomID {
		return "", fmt.Errorf("custom link must be %d to %d characters", minCustomID, maxCustomID)
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := c >= 'a' && c <= 'z' ||
			c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' ||
			c == '-' || c == '_'
		if !ok {
			return "", errors.New("custom link may only contain letters, digits, '-' and '_'")
		}
	}
	if reservedIDs[strings.ToLower(raw)] {
		return "", fmt.Errorf("%q is reserved, pick another link", raw)
	}
	return raw, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// parseTTL accepts the names the UI offers plus anything Go's duration parser
// understands, and a short "30d" form for the common day count.
func parseTTL(v string) (time.Duration, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "never", "0", "perm", "permanent", "forever", "none":
		return 0, nil
	case "hour", "1hour":
		return time.Hour, nil
	case "day":
		return 24 * time.Hour, nil
	case "week":
		return 7 * 24 * time.Hour, nil
	case "month":
		return 30 * 24 * time.Hour, nil
	}

	d, err := time.ParseDuration(v)
	if err == nil {
		if d < 0 {
			return 0, errors.New("expire must be positive")
		}
		if d > maxTTL {
			return maxTTL, nil
		}
		return d, nil
	}

	// 1d / 30d / 2w, which time.ParseDuration does not understand.
	if n := len(v); n > 1 {
		if mult, ok := map[byte]time.Duration{'d': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[v[n-1]]; ok {
			if x, err := strconv.Atoi(v[:n-1]); err == nil && x > 0 {
				if d := time.Duration(x) * mult; d <= maxTTL {
					return d, nil
				}
				return maxTTL, nil
			}
		}
	}
	return 0, fmt.Errorf("bad expire value %q (use 1h, 1d, 1w, 30d, 90m or never)", v)
}

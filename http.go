package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Server struct {
	store   *Store
	lim     *limiter
	maxText int64
	maxSize int64
}

func NewServer(st *Store, maxText, maxSize int64, perMin, burst int) *Server {
	return &Server{
		store:   st,
		lim:     newLimiter(float64(perMin)/60, float64(burst)),
		maxText: maxText,
		maxSize: maxSize,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /{$}", s.handleCreate)
	mux.HandleFunc("PUT /{$}", s.handleCreate)
	// `curl -T photo.jpg $HOST` appends the basename to the URL, so the
	// upload arrives as PUT /photo.jpg. Take the last segment as the name.
	mux.HandleFunc("PUT /{name}", s.handleCreate)
	mux.HandleFunc("PUT /{dir}/{name}", s.handleCreate)
	mux.HandleFunc("GET /{id}", s.handleView)
	mux.HandleFunc("GET /{id}/{name}", s.handleView)
	mux.HandleFunc("DELETE /{id}", s.handleDelete)
	mux.HandleFunc("POST /{id}/delete", s.handleDelete)

	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, "kami\n")
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("up:" + clientIP(r)) {
		http.Error(w, "rate limited, slow down", http.StatusTooManyRequests)
		return
	}

	ttl, err := parseTTL(r.URL.Query().Get("expire"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// curl -T sends PUT, curl --data-binary sends POST. Treat PUT as a file
	// upload so binaries are not capped at the paste limit.
	limit := s.maxText
	if r.Method == http.MethodPut {
		limit = s.maxSize
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.maxSize+1)
	defer r.Body.Close()

	var f *File
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mt == "multipart/form-data" {
		f, err = s.createMultipart(r, ttl)
	} else {
		f, err = s.store.Put(r.Context(), r.Body, PutOptions{MaxSize: limit, TTL: ttl})
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}

	s.respond(w, r, f)
}

// respond writes the url as bare text so `URL=$(curl ...)` works, unless the
// caller asked for json. The delete token only ever leaves the server here.
func (s *Server) respond(w http.ResponseWriter, r *http.Request, f *File) {
	base := s.baseURL(r)
	link := base + "/" + f.ID
	if f.Name != "" {
		link += "/" + url.PathEscape(f.Name)
	}

	if r.URL.Query().Get("meta") == "1" {
		out := map[string]any{
			"id":           f.ID,
			"url":          link,
			"size":         f.Size,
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

// createMultipart picks the first part that looks like a file. Browsers and
// `curl -F` both send one, so the filename comes for free.
func (s *Server) createMultipart(r *http.Request, ttl time.Duration) (*File, error) {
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
			f, err := s.store.Put(r.Context(), p, PutOptions{
				MaxSize: s.maxSize, MIME: hint, Name: name, TTL: ttl,
			})
			p.Close()
			return f, err
		}

		switch p.FormName() {
		case "text", "content", "c", "paste":
			f, err := s.store.Put(r.Context(), p, PutOptions{
				MaxSize: s.maxText, MIME: "text/plain; charset=utf-8", TTL: ttl,
			})
			p.Close()
			return f, err
		}
		p.Close()
	}
}

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	if !s.lim.allow("get:" + clientIP(r)) {
		http.Error(w, "rate limited, slow down", http.StatusTooManyRequests)
		return
	}

	f, err := s.store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}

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
	if f.Permanent() {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "public, max-age=300")
	}

	// Anything a browser would execute on our origin gets forced to a download
	// and sandboxed. Serving user html from the same origin as the app is how
	// pastebins end up hosting phishing.
	disp := "inline"
	if dangerousMIME(f.MIME) {
		disp = "attachment"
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

func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "no such paste", http.StatusNotFound)
	case errors.Is(err, ErrExpired):
		http.Error(w, "this paste has expired", http.StatusGone)
	case errors.Is(err, ErrEmpty):
		http.Error(w, "empty body: nothing to store", http.StatusBadRequest)
	case errors.Is(err, ErrTooLarge):
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrForbidden):
		http.Error(w, "bad delete token", http.StatusForbidden)
	default:
		http.Error(w, "store: "+err.Error(), http.StatusInternalServerError)
	}
}

func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndexByte(host, ':'); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

const maxTTL = 365 * 24 * time.Hour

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

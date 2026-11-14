package main

import (
	"errors"
	"io"
	"net/http"
	"time"
)

type Server struct {
	store   *Store
	maxText int64
	maxSize int64
}

func NewServer(st *Store, maxText, maxSize int64) *Server {
	return &Server{store: st, maxText: maxText, maxSize: maxSize}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /{$}", s.handleCreate)
	mux.HandleFunc("PUT /{$}", s.handleCreate)
	mux.HandleFunc("GET /{id}", s.handleView)

	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, "kami\n")
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	// curl -T sends PUT, curl --data-binary sends POST. Treat PUT as a file
	// upload so binaries are not capped at the paste limit.
	limit := s.maxText
	if r.Method == http.MethodPut {
		limit = s.maxSize
	}

	r.Body = http.MaxBytesReader(w, r.Body, limit+1)
	defer r.Body.Close()

	id, _, err := s.store.Put(r.Body, limit)
	switch {
	case errors.Is(err, ErrEmpty):
		http.Error(w, "empty body: nothing to store", http.StatusBadRequest)
		return
	case errors.Is(err, ErrTooLarge):
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		http.Error(w, "store: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	io.WriteString(w, s.baseURL(r)+"/"+id+"\n")
}

func (s *Server) handleView(w http.ResponseWriter, r *http.Request) {
	f, err := s.store.Open(r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "no such paste", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "store: "+err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	// ServeContent gives us Range, ETag and If-None-Match for free, and hands
	// the *os.File to sendfile.
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (s *Server) baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

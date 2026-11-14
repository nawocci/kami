package main

import (
	"errors"
	"io"
	"net/http"
	"time"
)

type Server struct {
	store *Store
}

func NewServer(st *Store) *Server {
	return &Server{store: st}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /{$}", s.handleCreate)
	mux.HandleFunc("GET /{id}", s.handleView)

	return mux
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, "kami\n")
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	id, _, err := s.store.Put(r.Body)
	if err != nil {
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

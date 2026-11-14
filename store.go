package main

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrNotFound = errors.New("not found")
	ErrEmpty    = errors.New("empty body")
	ErrTooLarge = errors.New("too large")
)

// base58: no 0, O, I or l, so ids survive being read off a screen and retyped
const (
	idAlphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	idLen      = 9 // 58^9 ~ 7.4e15, plenty
)

type Store struct {
	dir string
}

func OpenStore(root string) (*Store, error) {
	dir := filepath.Join(root, "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Put streams the body to disk under a fresh id, refusing anything over max
// bytes. Reading one byte past the limit is how we tell "too large" apart from
// "exactly at the limit".
func (s *Store) Put(r io.Reader, max int64) (string, int64, error) {
	id := randString(idLen)
	path := filepath.Join(s.dir, id)

	f, err := os.Create(path)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, max+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", 0, err
	}
	switch {
	case n == 0:
		os.Remove(path)
		return "", 0, ErrEmpty
	case n > max:
		os.Remove(path)
		return "", 0, ErrTooLarge
	}
	return id, n, nil
}

func (s *Store) Open(id string) (*os.File, error) {
	f, err := os.Open(filepath.Join(s.dir, id))
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	return f, err
}

func randString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = idAlphabet[int(b[i])%len(idAlphabet)]
	}
	return string(b)
}

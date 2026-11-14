package main

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var ErrNotFound = errors.New("not found")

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

// Put streams the body to disk under a fresh id.
func (s *Store) Put(r io.Reader) (string, int64, error) {
	id := randString(idLen)
	path := filepath.Join(s.dir, id)

	f, err := os.Create(path)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return "", 0, err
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

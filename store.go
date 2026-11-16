package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExpired  = errors.New("expired")
	ErrEmpty    = errors.New("empty body")
	ErrTooLarge = errors.New("too large")
)

// base58: no 0, O, I or l, so ids survive being read off a screen and retyped
const (
	idAlphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	idLen      = 9 // 58^9 ~ 7.4e15, plenty
)

type File struct {
	ID        string
	Size      int64
	Created   time.Time
	ExpiresAt time.Time // zero value means permanent
}

func (f *File) Permanent() bool { return f.ExpiresAt.IsZero() }

type PutOptions struct {
	MaxSize int64
	TTL     time.Duration // 0 = permanent
}

type Store struct {
	db  *sql.DB
	dir string
}

func OpenStore(root string) (*Store, error) {
	dir := filepath.Join(root, "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	dsn := "file:" + filepath.Join(root, "kami.db") +
		"?_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(10000)" +
		"&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, dir: dir}, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS files (
	id         TEXT PRIMARY KEY,
	size       INTEGER NOT NULL,
	created    INTEGER NOT NULL,
	expires_at INTEGER          -- unix milliseconds; NULL = permanent
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS files_expires ON files(expires_at) WHERE expires_at IS NOT NULL;
`

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) path(id string) string { return filepath.Join(s.dir, id) }

func (s *Store) Put(ctx context.Context, r io.Reader, o PutOptions) (*File, error) {
	id := randString(idLen)
	path := s.path(id)

	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	n, err := io.Copy(f, io.LimitReader(r, o.MaxSize+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	switch {
	case n == 0:
		os.Remove(path)
		return nil, ErrEmpty
	case n > o.MaxSize:
		os.Remove(path)
		return nil, ErrTooLarge
	}

	now := time.Now()
	var expiresAt *int64
	if o.TTL > 0 {
		e := now.Add(o.TTL).UnixMilli()
		expiresAt = &e
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO files(id, size, created, expires_at) VALUES(?, ?, ?, ?)`,
		id, n, now.Unix(), expiresAt); err != nil {
		os.Remove(path)
		return nil, err
	}

	out := &File{ID: id, Size: n, Created: now}
	if expiresAt != nil {
		out.ExpiresAt = time.UnixMilli(*expiresAt)
	}
	return out, nil
}

func (s *Store) Get(ctx context.Context, id string) (*File, error) {
	var (
		f       File
		created int64
		exp     sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, size, created, expires_at FROM files WHERE id = ?`, id).
		Scan(&f.ID, &f.Size, &created, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.Created = time.Unix(created, 0)
	if exp.Valid {
		f.ExpiresAt = time.UnixMilli(exp.Int64)
		if time.Now().After(f.ExpiresAt) {
			return nil, ErrExpired
		}
	}
	return &f, nil
}

func (s *Store) OpenBlob(f *File) (*os.File, error) {
	return os.Open(s.path(f.ID))
}

func (s *Store) sweep(ctx context.Context) error {
	now := time.Now().UnixMilli()

	rows, err := s.db.QueryContext(ctx, `SELECT id FROM files WHERE expires_at IS NOT NULL AND expires_at <= ?`, now)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE expires_at IS NOT NULL AND expires_at <= ?`, now); err != nil {
		return err
	}
	for _, id := range ids {
		os.Remove(s.path(id))
	}
	slog.Info("swept expired", "files", len(ids))
	return nil
}

// Janitor deletes expired pastes. One goroutine, no external scheduler.
func (s *Store) Janitor(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.sweep(ctx); err != nil {
				slog.Error("sweep", "err", err)
			}
		}
	}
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

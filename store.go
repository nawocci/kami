package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrExpired   = errors.New("expired")
	ErrEmpty     = errors.New("empty body")
	ErrTooLarge  = errors.New("too large")
	ErrForbidden = errors.New("bad delete token")
	ErrQuota     = errors.New("storage quota exceeded")
	ErrBadID     = errors.New("invalid custom id")
	ErrIDTaken   = errors.New("custom id already taken")
)

// Kind records how the content arrived, which decides how it is served back.
// It is deliberately not derived from the mime type: a .txt dropped into the
// upload box and a .txt pasted into the text box are the same bytes, but
// someone who uploads a file expects a download, not a rendered page.
type Kind string

const (
	KindText Kind = "text" // pasted content: render inline, viewable in a browser
	KindFile Kind = "file" // uploaded file: always download
)

// base58: no 0, O, I or l, so ids survive being read off a screen and retyped
const (
	idAlphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	idLen      = 9 // 58^9 ~ 7.4e15, plenty
	tokenLen   = 22
)

type File struct {
	ID          string
	SHA256      string
	Size        int64
	MIME        string
	Name        string
	Kind        Kind // how the client sent it, not what the bytes are
	Created     time.Time
	ExpiresAt   time.Time // zero value means permanent
	Hits        int64
	DeleteToken string
}

func (f *File) Permanent() bool { return f.ExpiresAt.IsZero() }

type PutOptions struct {
	MaxSize int64
	MIME    string // hint; sniffed when empty
	Name    string
	Kind    Kind
	TTL     time.Duration // 0 = permanent
	// ID requests a specific slug instead of a random one. It must already be
	// validated; a collision returns ErrIDTaken rather than silently falling
	// back to a random id, because the caller asked for that exact url.
	ID string
}

type Store struct {
	db    *sql.DB
	root  string
	blobs string
	tmp   string
	quota int64
	sync  bool // fsync blobs before the row is committed
	used  atomic.Int64

	cache *metaCache
	hits  chan string

	// wmu serialises writes: sqlite has one writer and modernc surfaces
	// contention as SQLITE_BUSY rather than queueing it politely.
	wmu sync.Mutex
}

func OpenStore(root string, quota int64, fsync bool) (*Store, error) {
	s := &Store{
		root:  root,
		blobs: filepath.Join(root, "blobs"),
		tmp:   filepath.Join(root, "tmp"),
		quota: quota,
		sync:  fsync,
		cache: newMetaCache(200_000),
		hits:  make(chan string, 8192),
	}
	for _, d := range []string{s.blobs, s.tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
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
	s.db = db

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}

	// CREATE TABLE IF NOT EXISTS leaves an older database without new columns,
	// so add them explicitly.
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	var used sql.NullInt64
	if err := db.QueryRow(`SELECT SUM(size) FROM blobs`).Scan(&used); err != nil {
		db.Close()
		return nil, err
	}
	s.used.Store(used.Int64)

	// Leftovers from a crash mid-upload.
	if ents, err := os.ReadDir(s.tmp); err == nil {
		for _, e := range ents {
			os.Remove(filepath.Join(s.tmp, e.Name()))
		}
	}
	return s, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS blobs (
	sha256 TEXT PRIMARY KEY,
	size   INTEGER NOT NULL,
	refs   INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS files (
	id         TEXT PRIMARY KEY,
	sha256     TEXT NOT NULL,
	size       INTEGER NOT NULL,
	mime       TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	kind       TEXT NOT NULL DEFAULT 'text',
	created      INTEGER NOT NULL,
	expires_at   INTEGER,          -- unix milliseconds; NULL = permanent
	hits         INTEGER NOT NULL DEFAULT 0,
	delete_token TEXT NOT NULL
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS files_expires ON files(expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS files_sha ON files(sha256);
`

func (s *Store) Close() error { return s.db.Close() }

// migrate brings a database created by an older build up to the current
// schema. Every step is idempotent so it can run on every start.
func migrate(db *sql.DB) error {
	have, err := columns(db, "files")
	if err != nil {
		return err
	}
	if !have["kind"] {
		if _, err := db.Exec(`ALTER TABLE files ADD COLUMN kind TEXT NOT NULL DEFAULT 'text'`); err != nil {
			return err
		}
		// Backfill: before this column existed, only uploads ever got a
		// filename, so that is a reliable marker for "this was a file". Runs
		// once, inside the "column missing" branch, so it cannot later
		// overwrite a deliberate ?kind=text.
		if _, err := db.Exec(`UPDATE files SET kind = 'file' WHERE name <> ''`); err != nil {
			return err
		}
	}
	return nil
}

func columns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// BlobPath fans out two levels so a directory never holds more than ~65k
// entries no matter how many uploads pile up.
func (s *Store) BlobPath(sha string) string {
	if len(sha) < 2 {
		return filepath.Join(s.blobs, sha)
	}
	return filepath.Join(s.blobs, sha[:2], sha)
}

func (s *Store) Used() int64 { return s.used.Load() }

func (s *Store) OpenBlob(f *File) (*os.File, error) {
	return os.Open(s.BlobPath(f.SHA256))
}

func (s *Store) Put(ctx context.Context, r io.Reader, o PutOptions) (*File, error) {
	tmp, err := os.CreateTemp(s.tmp, "up-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	moved, newBlob := false, false
	defer func() {
		tmp.Close()
		if !moved {
			os.Remove(tmpPath)
		}
	}()

	// Hash while streaming so dedup costs no second pass over the bytes.
	h := sha256.New()
	buf := make([]byte, 128<<10)
	n, err := io.CopyBuffer(io.MultiWriter(tmp, h), io.LimitReader(r, o.MaxSize+1), buf)
	if err != nil {
		return nil, err
	}
	switch {
	case n == 0:
		return nil, ErrEmpty
	case n > o.MaxSize:
		return nil, ErrTooLarge
	}
	if s.sync {
		if err := tmp.Sync(); err != nil {
			return nil, err
		}
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}

	sha := hex.EncodeToString(h.Sum(nil))
	mimeType := o.MIME
	if mimeType == "" {
		mimeType = sniffFile(tmpPath)
	}

	now := time.Now()
	var expiresAt *int64
	if o.TTL > 0 {
		e := now.Add(o.TTL).UnixMilli()
		expiresAt = &e
	}

	s.wmu.Lock()
	defer s.wmu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var refs int64
	err = tx.QueryRowContext(ctx, `SELECT refs FROM blobs WHERE sha256 = ?`, sha).Scan(&refs)
	switch {
	case err == nil:
		// Already have these exact bytes; just add a reference.
		if _, err := tx.ExecContext(ctx, `UPDATE blobs SET refs = refs + 1 WHERE sha256 = ?`, sha); err != nil {
			return nil, err
		}
	case errors.Is(err, sql.ErrNoRows):
		if s.used.Load()+n > s.quota {
			return nil, ErrQuota
		}
		blobPath := s.BlobPath(sha)
		if err := os.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
			return nil, err
		}
		if err := os.Rename(tmpPath, blobPath); err != nil {
			return nil, err
		}
		moved, newBlob = true, true
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO blobs(sha256, size, refs) VALUES(?, ?, 1)`, sha, n); err != nil {
			os.Remove(blobPath)
			return nil, err
		}
	default:
		return nil, err
	}

	token := randString(tokenLen)
	var id string
	for attempt := 0; ; attempt++ {
		id = o.ID
		if id == "" {
			id = randString(idLen)
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO files(id, sha256, size, mime, name, kind, created, expires_at, delete_token)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, sha, n, mimeType, o.Name, string(o.Kind), now.Unix(), expiresAt, token)
		if err == nil {
			break
		}
		if !isUniqueViolation(err) {
			return nil, err
		}
		if o.ID != "" {
			// The caller asked for this exact url. Handing back a random id
			// would give them a link they never asked for.
			return nil, ErrIDTaken
		}
		if attempt >= 8 {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		if moved {
			os.Remove(s.BlobPath(sha))
		}
		return nil, err
	}

	if newBlob {
		s.used.Add(n)
	}

	f := &File{
		ID: id, SHA256: sha, Size: n, MIME: mimeType, Name: o.Name, Kind: o.Kind,
		Created: now, DeleteToken: token,
	}
	if expiresAt != nil {
		f.ExpiresAt = time.UnixMilli(*expiresAt)
	}
	s.cache.put(f)
	return f, nil
}

func (s *Store) Get(ctx context.Context, id string) (*File, error) {
	now := time.Now()
	if f := s.cache.get(id); f != nil {
		if !f.ExpiresAt.IsZero() && now.After(f.ExpiresAt) {
			return nil, ErrExpired
		}
		return f, nil
	}

	var (
		f       File
		kind    string
		created int64
		exp     sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, sha256, size, mime, name, kind, created, expires_at, hits, delete_token
		 FROM files WHERE id = ?`, id).
		Scan(&f.ID, &f.SHA256, &f.Size, &f.MIME, &f.Name, &kind, &created, &exp, &f.Hits, &f.DeleteToken)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.Kind = Kind(kind)
	f.Created = time.Unix(created, 0)
	if exp.Valid {
		f.ExpiresAt = time.UnixMilli(exp.Int64)
		if now.After(f.ExpiresAt) {
			return nil, ErrExpired
		}
	}
	s.cache.put(&f)
	return &f, nil
}

// Delete removes a paste early. The token is compared in constant time so a
// wrong guess cannot be narrowed down by timing.
func (s *Store) Delete(ctx context.Context, id, token string) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var sha, want string
	err = tx.QueryRowContext(ctx, `SELECT sha256, delete_token FROM files WHERE id = ?`, id).Scan(&sha, &want)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(want), []byte(token)) != 1 {
		return ErrForbidden
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM files WHERE id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE blobs SET refs = refs - 1 WHERE sha256 = ?`, sha); err != nil {
		return err
	}
	orphans, err := dropOrphans(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.cache.del(id)
	s.unlink(orphans)
	return nil
}

// unlink deletes blob files and gives their bytes back to the quota.
func (s *Store) unlink(orphans []orphan) {
	for _, o := range orphans {
		if err := os.Remove(s.BlobPath(o.sha)); err != nil && !os.IsNotExist(err) {
			slog.Warn("unlink blob", "sha", o.sha, "err", err)
			continue
		}
		s.used.Add(-o.size)
	}
}

func (s *Store) sweep(ctx context.Context) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()

	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx,
		`SELECT sha256 FROM files WHERE expires_at IS NOT NULL AND expires_at <= ?`, now)
	if err != nil {
		return err
	}
	var shas []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			rows.Close()
			return err
		}
		shas = append(shas, sha)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(shas) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM files WHERE expires_at IS NOT NULL AND expires_at <= ?`, now); err != nil {
		return err
	}
	for _, sha := range shas {
		if _, err := tx.ExecContext(ctx, `UPDATE blobs SET refs = refs - 1 WHERE sha256 = ?`, sha); err != nil {
			return err
		}
	}

	// Anything left with no references is dead weight.
	orphans, err := dropOrphans(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.unlink(orphans)
	slog.Info("swept expired", "files", len(shas), "blobs", len(orphans))
	return nil
}

type orphan struct {
	sha  string
	size int64
}

func dropOrphans(ctx context.Context, tx *sql.Tx) ([]orphan, error) {
	rows, err := tx.QueryContext(ctx, `SELECT sha256, size FROM blobs WHERE refs <= 0`)
	if err != nil {
		return nil, err
	}
	var out []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.sha, &o.size); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, o := range out {
		if _, err := tx.ExecContext(ctx, `DELETE FROM blobs WHERE sha256 = ?`, o.sha); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// RecordHit queues a view count. Dropped rather than blocking when the queue is
// full: a view counter is never worth adding latency to a download.
func (s *Store) RecordHit(id string) {
	select {
	case s.hits <- id:
	default:
	}
}

func (s *Store) flushHits(ctx context.Context) {
	batch := make(map[string]int64, 256)
	for {
		select {
		case id := <-s.hits:
			batch[id]++
			if len(batch) < 256 {
				continue
			}
		default:
		}
		break
	}
	if len(batch) == 0 {
		return
	}

	s.wmu.Lock()
	defer s.wmu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for id, n := range batch {
		tx.ExecContext(ctx, `UPDATE files SET hits = hits + ? WHERE id = ?`, n, id)
	}
	if err := tx.Commit(); err == nil {
		for id, n := range batch {
			s.cache.bump(id, n)
		}
	}
}

// Janitor deletes expired pastes and their unreferenced blobs. One goroutine,
// no external scheduler.
func (s *Store) Janitor(ctx context.Context) {
	sweep := time.NewTicker(30 * time.Second)
	flush := time.NewTicker(5 * time.Second)
	defer sweep.Stop()
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			s.flushHits(context.Background())
			return
		case <-flush.C:
			s.flushHits(ctx)
		case <-sweep.C:
			if err := s.sweep(ctx); err != nil {
				slog.Error("sweep", "err", err)
			}
			s.cache.purgeExpired()
		}
	}
}

// sniffFile guesses the type from the first bytes, and treats valid utf-8 as
// text even when DetectContentType says octet-stream, which it does for
// anything with an accent or a CJK character in it.
func sniffFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()

	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]

	ct := http.DetectContentType(head)
	if ct == "application/octet-stream" && utf8.Valid(head) {
		ct = "text/plain; charset=utf-8"
	}
	return ct
}

func isUniqueViolation(err error) bool {
	s := err.Error()
	return strings.Contains(s, "UNIQUE constraint failed") ||
		strings.Contains(s, "constraint failed: UNIQUE")
}

// ---------------------------------------------------------------------------
// bounded metadata cache: an id -> File map with random-ish eviction. Hot
// pastes never touch sqlite; cold ones pay one indexed lookup.

type metaCache struct {
	mu   sync.RWMutex
	m    map[string]*File
	max  int
	keys []string
}

func newMetaCache(max int) *metaCache {
	if max < 1 {
		max = 1
	}
	return &metaCache{m: make(map[string]*File, max/4), max: max}
}

// get returns a copy so callers cannot race with cache hit-count updates.
func (c *metaCache) get(id string) *File {
	c.mu.RLock()
	defer c.mu.RUnlock()
	f := c.m[id]
	if f == nil {
		return nil
	}
	copy := *f
	return &copy
}

func (c *metaCache) put(f *File) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[f.ID]; !ok {
		if len(c.keys) >= c.max*2 {
			seen := make(map[string]struct{}, len(c.m))
			keys := c.keys[:0]
			for _, key := range c.keys {
				if _, live := c.m[key]; !live {
					continue
				}
				if _, duplicate := seen[key]; duplicate {
					continue
				}
				seen[key] = struct{}{}
				keys = append(keys, key)
			}
			c.keys = keys
		}
		c.keys = append(c.keys, f.ID)
		if len(c.m) >= c.max {
			evict := c.max / 8
			if evict < 1 {
				evict = 1
			}
			removed, scanned := 0, 0
			for scanned < len(c.keys) && removed < evict {
				if _, live := c.m[c.keys[scanned]]; live {
					delete(c.m, c.keys[scanned])
					removed++
				}
				scanned++
			}
			c.keys = c.keys[scanned:]
		}
	}
	copy := *f
	c.m[f.ID] = &copy
}

func (c *metaCache) bump(id string, n int64) {
	c.mu.Lock()
	if f := c.m[id]; f != nil {
		f.Hits += n
	}
	c.mu.Unlock()
}

func (c *metaCache) hitCount(id string) int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if f := c.m[id]; f != nil {
		return f.Hits
	}
	return 0
}

func (c *metaCache) del(id string) {
	c.mu.Lock()
	delete(c.m, id)
	c.mu.Unlock()
}

func (c *metaCache) purgeExpired() {
	now := time.Now()
	c.mu.Lock()
	for id, f := range c.m {
		if !f.ExpiresAt.IsZero() && now.After(f.ExpiresAt) {
			delete(c.m, id)
		}
	}
	c.mu.Unlock()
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

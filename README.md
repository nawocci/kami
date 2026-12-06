# kami 紙

A pastebin and file host in a single Go binary. No accounts, no JavaScript to
read, no framework, no database server.

```console
$ curl --data-binary @notes.txt kami.example.com
https://kami.example.com/k3RmXvQ8a

$ curl -T photo.jpg kami.example.com
https://kami.example.com/8pQzLmN2v/photo.jpg

$ wget -qO- --post-file=notes.txt kami.example.com
https://kami.example.com/9tHbYwS4e
```

Everything you upload is content-addressed, deduplicated, and served straight
off the disk with `sendfile(2)`.

---

## Why this stack

The whole job is: take bytes off a socket, put them on disk, hand them back.
Both halves are syscall-bound, so the interesting question is not "which
runtime is fastest" but "which one lets the kernel do the work".

Go's `net/http` already answers that. `http.ServeContent` hands an `*os.File`
to `net.sendFile`, which unwraps the range-limited reader and issues a ranged
`sendfile(2)`. You get `Range`, `If-Range`, `ETag`, `If-None-Match`,
`Last-Modified`, `HEAD` and content sniffing in one call, all of it correct.
Every hand-rolled file host gets this wrong and breaks `wget -c`.

So: `net/http` + `database/sql` + a filesystem. Two dependencies:

| Dependency | Why |
|---|---|
| `modernc.org/sqlite` | metadata (expiry, mime, size, hits). Pure Go, so `CGO_ENABLED=0` still gives a static binary. |
| `golang.org/x/crypto/acme/autocert` | Let's Encrypt in-process. No nginx, no certbot timer, no extra hop. |

Dropped deliberately: a web framework (the router is `http.ServeMux`, which has
method-and-wildcard patterns since Go 1.22), a JS build step (one HTML file, one
CSS file, one JS file, all `//go:embed`ed), Redis (the rate limiter is a map of
token buckets), and S3 (blobs are files).

---

## Quick start

```console
$ go build -o kami .
$ ./kami -addr 127.0.0.1:8080 -data ./data
$ curl --data-binary 'hello' http://127.0.0.1:8080
http://127.0.0.1:8080/Rc2xpJ3g3
```

Production:

```console
$ CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o kami .
$ scp kami host:/usr/local/bin/
$ ssh host systemctl restart kami
```

14 MB static binary. No runtime, no `node_modules`, no container needed.

---

## API

One URL, two audiences. Browsers (`Accept: text/html`) get a rendered page;
`curl` and `wget` (`Accept: */*`) get the raw bytes. `curl kami/x | sh` never
sees a byte of HTML.

| Request | Meaning |
|---|---|
| `POST /` | create. Body is the content — raw, no parsing. |
| `PUT /` | create (file semantics: bigger limit). |
| `PUT /<name>` | create, using `<name>` as the filename. This is what `curl -T` sends. |
| `POST /upload` | alias for `POST /`. |
| `GET /<id>` | read. HTML for browsers, raw for everything else. |
| `GET /<id>/raw` | read, always raw. |
| `GET /<id>/<name>` | read, always raw, with `<name>` in `Content-Disposition`. |
| `DELETE /<id>?token=…` | delete early. Also `X-Delete-Token` header. |
| `GET /healthz` | `ok used=<bytes> quota=<bytes>`. |

Response to a create is the URL as `text/plain`, one line, so it drops straight
into a shell variable.

### Query parameters

| Parameter | Values | Default |
|---|---|---|
| `expire` | `1h` `1d` `1w` `30d` `never`, or any Go duration (`90m`, `2h30m`), or `Nd`/`Nw` | `never` |
| `slug` | choose the URL yourself instead of a random id (alias: `id`) | random, 9 chars |
| `name` | filename for the blob | from the multipart part, `X-Filename`, or the URL path |
| `meta=1` | return JSON instead of a bare URL | off |
| `raw=1` | force inline output even for an uploaded file | off |
| `dl=1` | force `Content-Disposition: attachment` | off |
| `kind=text` / `kind=file` | override the POST/PUT heuristic | auto |

### Paste vs upload

The same bytes behave differently depending on how they arrived, and the
decision is recorded at upload time rather than guessed from the MIME type
later:

| Sent as | Stored as | Served as |
|---|---|---|
| `POST` (a paste) | `kind=text` | renders inline; browsers get the viewer page |
| `PUT`, or anything with a filename | `kind=file` | always `Content-Disposition: attachment` |

So a `.txt` dropped into the upload box downloads, while the same `.txt` pasted
into the text box is viewable in the browser. MIME is only a safety net on top:
a *paste* whose bytes a browser would execute (`text/html`, SVG, XML, JS) still
downloads and gets `CSP: sandbox`.

`?raw=1` on an uploaded `.txt` is how you read it in the browser without
downloading it first.

### Custom links

By default a create returns a 9-character base58 id (~52 bits). Pass `slug` to
pick the path yourself:

```console
$ curl --data-binary @recipe.txt 'kami.example.com/?slug=carbonara'
https://kami.example.com/carbonara
```

| | |
|---|---|
| Charset | `A-Z a-z 0-9 - _` |
| Length | 1 to 64 characters |
| Reserved | `raw` `upload` `healthz` `api` `static` `assets` `admin` `root` `index` `delete` `favicon` `robots` `style` `app` |
| Taken | `409 Conflict`, nothing is created |

No dots: `/my-note` has to stay distinguishable from `/my-note.txt`, and the
extension fallback must never resolve to a different slug. A collision is an
error rather than a silent fallback, because handing back a random id would give
you a link you did not ask for and cannot predict.

A link frees up when its paste is deleted or expires. If you want a permanent
one, create it with `expire=never`.

### JSON envelope

```console
$ curl -H 'Accept: application/json' --data-binary @x.txt kami.example.com
{
  "id": "k3RmXvQ8a",
  "url": "https://kami.example.com/k3RmXvQ8a",
  "raw": "https://kami.example.com/k3RmXvQ8a/raw",
  "size": 1234,
  "mime": "text/plain; charset=utf-8",
  "name": "",
  "kind": "text",
  "created": "2026-01-01T12:00:00Z",
  "expires_at": null,
  "delete_token": "meZUj1sSJuAs5Q84R5yrVY"
}
```

The delete token is returned **only** here. Lose it and the paste can only be
removed by expiry.

---

## Cookbook

```bash
HOST=kami.example.com

# paste a file, get a url
curl --data-binary @notes.txt $HOST

# pipe stdin
cat access.log | curl --data-binary @- "$HOST/?expire=1d"

# upload a binary
curl -T backup.tar.zst $HOST

# multipart, keeps the filename
curl -F file=@photo.jpg "$HOST/?expire=1w"

# choose the link yourself
curl --data-binary @notes.txt "$HOST/?slug=my-note"

# wget (no multipart support, uses the raw body)
wget -qO- --post-file=notes.txt $HOST

# grab it back
curl $HOST/k3RmXvQ8a
wget $HOST/k3RmXvQ8a/notes.txt
curl -OJ $HOST/k3RmXvQ8a/raw          # keep the remote filename

# resume a big download
curl -C - -O $HOST/k3RmXvQ8a/raw
wget -c $HOST/k3RmXvQ8a/raw

# delete early
curl -X DELETE "$HOST/k3RmXvQ8a?token=meZUj1sSJuAs5Q84R5yrVY"
```

---

## Configuration

| Flag | Default | |
|---|---|---|
| `-addr` | `:8080` | listen address when `-domain` is unset |
| `-domain` | | public hostname; enables HTTPS on `:443` plus ACME/redirect on `:80` |
| `-acme-email` | | ACME contact address |
| `-acme-cache` | `<data>/acme` | certificate cache |
| `-base-url` | from request | force the origin used in returned links |
| `-data` | `./data` | blobs, sqlite file, temp dir |
| `-quota` | 20GiB | total blob bytes; uploads past it get 507 |
| `-max-size` | 100MiB | per-upload cap |
| `-max-text` | 1MiB | per-paste cap |
| `-rate` | 120/min | per-IP read budget |
| `-burst` | 30 | token bucket capacity |
| `-trust-proxy` | false | honour `X-Forwarded-For` / `X-Forwarded-Proto` |
| `-fsync` | true | fsync uploads before committing |
| `-debug` | false | log every request |

Sizes accept `20GiB`, `500MB` or plain bytes.

`-fsync=false` makes writes about 4x faster at the cost of durability: a hard
power loss between the rename and the commit can leave a row pointing at a
truncated blob. On a UPS or a cloud disk with battery-backed cache, turn it off.

---

## Layout on disk

```
data/
  kami.db              sqlite, WAL, metadata only
  blobs/ab/abcd…       content-addressed payloads, 2-level fanout
  tmp/                 in-flight uploads; same filesystem so rename is atomic
  acme/                certificates
```

A paste is a row in `files`; its bytes are a file named by the SHA-256 of its
content. Two identical uploads share one blob and one refcount, so the same
file posted ten times costs one copy. Deleting a paste decrements the refcount
and only unlinks the blob at zero.

Expiry is a nullable `expires_at` in unix milliseconds, with a partial index for
the sweeper. The janitor runs every 30s: delete expired rows, drop blobs at
refcount zero, evict dead cache entries. Hit counters are batched into one
transaction every 5s rather than one write per view.

---

## Design notes

**Dedup does not leak.** Two uploads of the same bytes get two different ids.
Returning the existing id would turn the service into an oracle for "does this
exact file exist here".

**Nothing user-supplied is served as executable.** A paste whose MIME type a
browser would execute comes back as `Content-Disposition: attachment` with
`Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff`. Plain
text stays inline, which is what makes `curl | sh` and `wget` work, and is why
an uploaded file is tracked separately as `kind=file` instead of being judged by
its MIME type alone. If you expect adversarial use, put blobs on a separate
origin — that is the only real fix, and it is a DNS record, not a code change.

**The hot path never touches SQLite.** A bounded `map[string]*File` cache sits
in front, so a popular paste is `mutex` → `open(2)` → `sendfile`. Cold ids pay
one indexed lookup.

**The logging wrapper must forward `io.ReaderFrom`.** `http.ServeContent` only
reaches `sendfile(2)` if the `ResponseWriter` it is handed implements
`io.ReaderFrom`. A middleware that wraps the writer to count bytes silently
downgrades every download to a 32 KiB userspace copy loop, and nothing in a
functional test notices. `TestSendfilePathSurvivesWrapping` pins it.

**IDs are 9 base58 characters** (~52 bits, no `0`/`O`/`I`/`l` so they survive
being read aloud). Random scanning is infeasible and the rate limiter caps it
anyway. A `?slug=` replaces the random id; uniqueness is the primary key, so
claiming a link is a single atomic insert and two simultaneous requests for the
same slug cannot both win.

**Uploads stream.** The body is copied to a temp file through an
`io.MultiWriter` that also feeds a SHA-256, so dedup costs no second pass. The
file is renamed into place, never rewritten. Nothing is ever `io.ReadAll`'d
except a text paste being rendered for the HTML view, and that is capped.

**No `WriteTimeout`.** It would truncate large downloads. Uploads are bounded
by `http.MaxBytesReader` instead.

---

## Tests

```console
$ go test -race ./...
$ go test -run xxx -bench . -cpu 1,4
```

The suite drives real HTTP requests through `httptest` and covers raw POST, PUT,
multipart, `wget`-style form posts, byte ranges, `If-None-Match`, expiry, sweep,
dedup refcounting, delete auth, both size limits, the quota, HTML-upload
hardening, custom links, the paste/upload split, and the schema migration.

---

## Deploying

```console
$ sudo useradd --system --home /var/lib/kami --shell /usr/sbin/nologin kami
$ sudo install -m755 kami /usr/local/bin/kami
$ sudo install -m644 kami.service /etc/systemd/system/
$ sudo systemctl enable --now kami
```


### Docker Compose

Build and run kami with persistent storage:

```console
$ docker compose up -d --build
$ curl http://localhost:8080/healthz
ok used=0 quota=21474836480
```

The `kami-data` volume stores the SQLite database, blobs, and optional ACME certificates. Stop the service with `docker compose down`; the volume is retained until explicitly removed with `docker compose down -v`.
Set `-domain` and open `:80` and `:443`. Certs are fetched and renewed in
process; there is nothing to schedule. If you would rather terminate TLS at
Caddy or nginx, leave `-domain` empty, listen on `127.0.0.1:8080`, and pass
`-trust-proxy`.

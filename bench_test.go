package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func benchConfig(c *Config) {
	c.MaxText = 8 << 20
	c.MaxSize = 16 << 20
	c.Quota = 8 << 30
}

// BenchmarkGetPaste measures the hot read path: cache hit, open(2), then
// sendfile via http.ServeContent. No userspace copy of the payload.
func BenchmarkGetPaste(b *testing.B) {
	srv, _ := newTestServer(b, benchConfig)
	id := benchCreate(b, srv.URL, []byte("the quick brown fox jumps over the lazy dog\n"))

	client := &http.Client{}
	b.SetBytes(44)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest("GET", srv.URL+"/"+id, nil)
			req.Header.Set("Accept", "*/*")
			res, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	})
}

// BenchmarkGetBigFile measures a 1 MiB read, which is where sendfile actually
// shows up.
func BenchmarkGetBigFile(b *testing.B) {
	srv, _ := newTestServer(b, benchConfig)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB
	id := benchCreate(b, srv.URL, payload)

	client := &http.Client{}
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, _ := http.NewRequest("GET", srv.URL+"/"+id, nil)
			req.Header.Set("Accept", "*/*")
			res, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	})
}

// BenchmarkPutPaste measures the write path: stream to a temp file, hash,
// rename, two sqlite inserts.
func BenchmarkPutPaste(b *testing.B) {
	srv, _ := newTestServer(b, benchConfig)
	body := bytes.Repeat([]byte("x"), 4096)
	client := &http.Client{}
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Vary the payload so dedup does not short-circuit the blob insert.
		p := append([]byte(fmt.Sprint(i, ":")), body...)
		req, _ := http.NewRequest("POST", srv.URL+"/", bytes.NewReader(p))
		req.Header.Set("Content-Type", "text/plain")
		res, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			b.Fatalf("status %d", res.StatusCode)
		}
	}
}

func benchCreate(b *testing.B, base string, body []byte) string {
	b.Helper()
	res, err := http.Post(base+"/", "text/plain", strings.NewReader(string(body)))
	if err != nil {
		b.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusCreated {
		b.Fatalf("create: %d %s", res.StatusCode, out)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), base+"/")
}

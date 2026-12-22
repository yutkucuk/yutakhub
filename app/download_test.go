package main

import (
	"bytes"
	"crypto/tls"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	s := httptest.NewTLSServer(h)
	pool := s.Client().Transport.(*http.Transport).TLSClientConfig
	a, b := partClient, httpClient
	partClient = &http.Client{Transport: &http.Transport{TLSClientConfig: pool.Clone(), ResponseHeaderTimeout: 2 * time.Second,
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}}
	httpClient = s.Client()
	st, gu := dlStall, dlGiveUp
	t.Cleanup(func() { partClient, httpClient, dlStall, dlGiveUp = a, b, st, gu; s.Close() })
	return s
}

func blob(n int) []byte { b := make([]byte, n); rand.New(rand.NewSource(1)).Read(b); return b }

// Connections that break off, go silent or answer 503 now and then: the file still comes out whole.
func TestDownloadBrokenConnections(t *testing.T) {
	want := blob(21<<20 + 137)
	var n, sent atomic.Int64
	addrs := sync.Map{}
	s := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		addrs.Store(r.RemoteAddr, true)
		k := n.Add(1)
		if k%7 == 0 {
			w.WriteHeader(503)
			return
		}
		cw := &cutWriter{ResponseWriter: w, left: -1, sent: &sent}
		if k > 1 && k%3 == 0 {
			cw.left = 300 << 10 // breaks off here
		}
		if k > 1 && k%5 == 0 {
			cw.left, cw.hang = 200<<10, 700*time.Millisecond // goes silent here
		}
		w.Header().Set("ETag", `"x"`)
		http.ServeContent(cw, r, "f", time.Time{}, bytes.NewReader(want))
	})
	dlStall, dlGiveUp = 250*time.Millisecond, 20*time.Second
	var last atomic.Int64
	got, err := download(s.URL, "f", 1<<30, func(p int) { last.Store(int64(p)) })
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the file is not the same")
	}
	st := dlStats()
	if last.Load() != 100 || st.Got != int64(len(want)) || st.Total != int64(len(want)) || st.Speed <= 0 {
		t.Fatalf("progress %d, stats %+v", last.Load(), st)
	}
	c := 0
	addrs.Range(func(any, any) bool { c++; return true })
	if c < dlConns {
		t.Fatalf("only %d connections", c)
	}
}

type cutWriter struct {
	http.ResponseWriter
	left int
	hang time.Duration
	sent *atomic.Int64
}

func (c *cutWriter) Write(b []byte) (int, error) {
	if c.left >= 0 && len(b) >= c.left {
		c.ResponseWriter.Write(b[:c.left])
		c.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(c.hang)
		panic(http.ErrAbortHandler)
	}
	if c.left >= 0 {
		c.left -= len(b)
	}
	c.sent.Add(int64(len(b)))
	return c.ResponseWriter.Write(b)
}

// A server that slows each connection down: several together are faster than one.
func TestDownloadFasterThanOne(t *testing.T) {
	want := blob(12 << 20)
	s := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(slowWriter{w}, r, "f", time.Time{}, bytes.NewReader(want))
	})
	t0 := time.Now()
	got, err := download(s.URL, "f", 1<<30, func(int) {})
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal(err)
	}
	many := time.Since(t0)
	t0 = time.Now()
	if got, err = download(s.URL, "f", 1<<30, nil); err != nil || !bytes.Equal(got, want) {
		t.Fatal(err)
	}
	one := time.Since(t0)
	t.Logf("one connection %v, %d connections %v", one, dlConns, many)
	if many*2 > one {
		t.Fatalf("not faster: %v against %v", many, one)
	}
}

type slowWriter struct{ http.ResponseWriter }

func (s slowWriter) Write(b []byte) (int, error) {
	time.Sleep(time.Duration(len(b)) * time.Second / (6 << 20))
	return s.ResponseWriter.Write(b)
}

func TestDownloadPlain(t *testing.T) {
	small, big := blob(100<<10), blob(9<<20)
	s := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/small":
			http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(small))
		case "/noranges":
			w.Write(big)
		default:
			w.WriteHeader(404)
		}
	})
	if got, err := download(s.URL, "small", 1<<30, func(int) {}); err != nil || !bytes.Equal(got, small) {
		t.Fatal("small", err)
	}
	if got, err := download(s.URL, "noranges", 1<<30, func(int) {}); err != nil || !bytes.Equal(got, big) {
		t.Fatal("noranges", err)
	}
	if _, err := download(s.URL, "missing", 1<<30, func(int) {}); err == nil {
		t.Fatal("missing: no error")
	}
	if _, err := download(s.URL, "noranges", 1<<20, func(int) {}); err == nil {
		t.Fatal("too big: no error")
	}
}

// Nothing arrives any more: it ends with an error instead of waiting for ever.
func TestDownloadGivesUp(t *testing.T) {
	want := blob(10 << 20)
	var n atomic.Int64
	s := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) > 1 {
			time.Sleep(300 * time.Millisecond)
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(want))
	})
	dlStall, dlGiveUp = 200*time.Millisecond, time.Second
	t0 := time.Now()
	if _, err := download(s.URL, "f", 1<<30, func(int) {}); err == nil {
		t.Fatal("no error")
	}
	if d := time.Since(t0); d > 15*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestPickAppRelease(t *testing.T) {
	as := `"assets":[{"name":"yutakhub.exe"},{"name":"version.json"}]`
	j := `[{"tag_name":"lampwarden-x-3.84.0","assets":[{"name":"a.yhx"}]},{"tag_name":"v1.9.0",` + as + `},{"tag_name":"v1.10.0",` + as + `},{"tag_name":"v2.0.0","draft":true,` + as + `},{"tag_name":"v1.11.0","assets":[]}]`
	if got := pickAppRelease([]byte(j), "a/b"); got != "https://github.com/a/b/releases/download/v1.10.0/" {
		t.Fatal(got)
	}
}

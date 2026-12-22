package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Big downloads (1.6.2). A package used to come down over one connection, in one go: a connection that slowed to a
// crawl stayed slow to the end, one that went silent was waited for without end, and a break began it all again.
// Now a big file is fetched in pieces over several connections at once. A piece that goes silent is asked for again
// from the byte it had reached, so nothing that has arrived is ever fetched twice.

const (
	dlConns       = 6
	dlPiece       = 2 << 20
	dlMinParallel = 8 << 20
)

var (
	dlStall  = 15 * time.Second // a connection silent for this long is dropped and opened again
	dlGiveUp = 3 * time.Minute  // nothing at all has arrived for this long: the download has failed
)

// HTTP/2 would put every piece on one and the same connection, which is just what this is here to avoid: the empty
// TLSNextProto turns it off.
var partClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ResponseHeaderTimeout: 15 * time.Second,
	TLSHandshakeTimeout:   15 * time.Second,
	MaxIdleConnsPerHost:   dlConns,
	IdleConnTimeout:       30 * time.Second,
	TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
}}

// How the running download is doing, for the UI (only one runs at a time: App.run).
type dlInfo struct{ Got, Total, Speed int64 }

var dlNow struct {
	sync.Mutex
	dlInfo
}

func dlStats() dlInfo {
	dlNow.Lock()
	defer dlNow.Unlock()
	return dlNow.dlInfo
}

// meter follows the bytes as they come in and reports a few times a second, also while nothing comes.
type meter struct {
	got   atomic.Int64
	total int64
	last  atomic.Int64 // when a byte last arrived (UnixNano)
}

func (m *meter) add(n int) {
	if n > 0 {
		m.got.Add(int64(n))
		m.last.Store(time.Now().UnixNano())
	}
}

// watch reports until stop is closed, and calls cancel when nothing has arrived for dlGiveUp.
func (m *meter) watch(progress func(int), stop <-chan struct{}, cancel func()) {
	type sample struct {
		t time.Time
		n int64
	}
	past := []sample{{time.Now(), 0}}
	report := func() {
		now, got := time.Now(), m.got.Load()
		past = append(past, sample{now, got})
		for len(past) > 2 && now.Sub(past[0].t) > 4*time.Second { // the speed of the last four seconds
			past = past[1:]
		}
		speed := int64(0)
		if dt := now.Sub(past[0].t).Seconds(); dt > 0.05 {
			speed = int64(float64(got-past[0].n) / dt)
		}
		dlNow.Lock()
		dlNow.dlInfo = dlInfo{got, m.total, speed}
		dlNow.Unlock()
		if progress != nil && m.total > 0 {
			progress(int(got * 100 / m.total))
		}
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			report()
			return
		case <-tick.C:
			report()
			if time.Since(time.Unix(0, m.last.Load())) > dlGiveUp {
				cancel()
			}
		}
	}
}

// errGone: asking again will not help.
type errGone struct{ error }

func rangeGet(ctx context.Context, url, etag string, from, to int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, errGone{err}
	}
	req.Header.Set("User-Agent", "yutakhub/"+appVersion())
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
	if etag != "" {
		req.Header.Set("If-Range", etag)
	}
	resp, err := partClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusPartialContent {
		return resp, nil
	}
	resp.Body.Close()
	err = fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	switch resp.StatusCode {
	case 200, 401, 404, 410, 416: // (200: no ranges here, or the file changed on the way)
		return nil, errGone{err}
	}
	return nil, err
}

// contentRange reads the whole size out of "bytes 0-0/12345".
func contentRange(h string) int64 {
	i := strings.LastIndexByte(h, '/')
	if i < 0 {
		return 0
	}
	n, _ := strconv.ParseInt(h[i+1:], 10, 64)
	return n
}

// fetchPiece fills buf[from:to], going on from where it was after every break.
func fetchPiece(ctx context.Context, url, etag string, buf []byte, from, to int64, m *meter) error {
	wait := 300 * time.Millisecond
	for from < to {
		start := from
		err := func() error {
			c, cancel := context.WithCancel(ctx)
			defer cancel()
			resp, err := rangeGet(c, url, etag, from, to)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			quiet := time.AfterFunc(dlStall, cancel)
			defer quiet.Stop()
			for from < to {
				n, err := resp.Body.Read(buf[from:min(to, from+64<<10)])
				from += int64(n)
				m.add(n)
				if n > 0 {
					quiet.Reset(dlStall)
				}
				if err != nil && from < to {
					return err
				}
			}
			return nil
		}()
		if err == nil {
			return nil
		}
		var gone errGone
		if errors.As(err, &gone) {
			return err
		}
		if from > start {
			wait = 300 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait = min(wait*2, 8*time.Second)
	}
	return nil
}

// downloadBig fetches url in pieces. ok is false when the server or the file is not one for that; the caller then
// fetches it the plain way.
func downloadBig(url string, limit int64, progress func(int)) (data []byte, ok bool, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe, err := rangeGet(ctx, url, "", 0, 1)
	if err != nil {
		return nil, false, nil
	}
	total := contentRange(probe.Header.Get("Content-Range"))
	etag := probe.Header.Get("ETag")
	io.Copy(io.Discard, io.LimitReader(probe.Body, 1<<10))
	probe.Body.Close()
	if strings.HasPrefix(etag, "W/") {
		etag = "" // a weak tag may not be used to ask for ranges
	}
	if total < dlMinParallel {
		return nil, false, nil
	}
	if total > limit {
		return nil, true, errors.New("file is larger than expected")
	}

	buf := make([]byte, total)
	m := &meter{total: total}
	m.last.Store(time.Now().UnixNano())
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() { m.watch(progress, stop, cancel); close(watched) }()

	pieces := make(chan int64, total/dlPiece+1)
	for at := int64(0); at < total; at += dlPiece {
		pieces <- at
	}
	close(pieces)
	var wg sync.WaitGroup
	var once sync.Once
	for i := 0; i < dlConns; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for at := range pieces {
				if e := fetchPiece(ctx, url, etag, buf, at, min(at+dlPiece, total), m); e != nil {
					once.Do(func() { err = e; cancel() })
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-watched // (so that nothing reports "download" after the install has begun)
	if err != nil {
		return nil, true, err
	}
	return buf, true, nil
}

func download(base, ref string, limit int64, progress func(pct int)) ([]byte, error) {
	if progress != nil { // (what is fetched without a progress bar is small)
		full := ref
		if !strings.Contains(ref, "://") && strings.HasPrefix(base, "https://") {
			full = strings.TrimSuffix(base, "/") + "/" + strings.ReplaceAll(ref, " ", "%20")
		}
		if strings.HasPrefix(full, "https://") {
			if data, ok, err := downloadBig(full, limit, progress); ok {
				if err != nil {
					return nil, coded("download", err)
				}
				return data, nil
			}
		}
	}
	r, size, err := openRef(base, ref)
	if err != nil {
		return nil, coded("download", err)
	}
	var closing sync.Once
	shut := func() { closing.Do(func() { r.Close() }) }
	defer shut()
	m := &meter{total: size}
	m.last.Store(time.Now().UnixNano())
	if progress != nil {
		stop, watched := make(chan struct{}), make(chan struct{})
		go func() { m.watch(progress, stop, shut); close(watched) }()
		defer func() { close(stop); <-watched }()
	}
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := r.Read(chunk)
		buf.Write(chunk[:n])
		m.add(n)
		if int64(buf.Len()) > limit {
			return nil, coded("download", "file is larger than expected")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, coded("download", err)
		}
	}
	return buf.Bytes(), nil
}

// ---------- where the app's own newest release is ----------

var appTag = regexp.MustCompile(`^v\d+(\.\d+)*$`)

// appReleaseBase finds the newest release of the app itself by its tag. Games are released in the same place, and
// when one of those is marked "latest" by mistake the usual address (releases/latest) leads to a release without the app.
func appReleaseBase() string {
	if repo == "" {
		return ""
	}
	b, err := download("https://api.github.com/repos/"+repo+"/", "releases?per_page=100", 8<<20, nil)
	if err != nil {
		return ""
	}
	return pickAppRelease(b, repo)
}

func pickAppRelease(list []byte, repo string) string {
	var rel []struct {
		Tag    string `json:"tag_name"`
		Draft  bool   `json:"draft"`
		Pre    bool   `json:"prerelease"`
		Assets []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if json.Unmarshal(list, &rel) != nil {
		return ""
	}
	best := ""
	for _, r := range rel {
		if r.Draft || r.Pre || !appTag.MatchString(r.Tag) {
			continue
		}
		has := 0
		for _, as := range r.Assets {
			if as.Name == "version.json" || as.Name == "yutakhub.exe" {
				has++
			}
		}
		if has == 2 && (best == "" || verLess(best, r.Tag[1:])) {
			best = r.Tag[1:]
		}
	}
	if best == "" {
		return ""
	}
	return "https://github.com/" + repo + "/releases/download/v" + best + "/"
}

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGrowingFileIsSharedAcrossDisconnectAndResume(t *testing.T) {
	var calls atomic.Int32
	var once sync.Once
	unblock := make(chan struct{})
	finish := func() { once.Do(func() { close(unblock) }) }
	defer finish()
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Length", "12")
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, "abcdef")
		w.(http.Flusher).Flush()
		select {
		case <-unblock:
			io.WriteString(w, "ghijkl")
		case <-r.Context().Done():
			t.Error("shared origin canceled by a reader")
		}
	})
	openPrefix := func() *http.Response {
		t.Helper()
		resp, err := f.open("GET", asset)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 6)
		if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "abcdef" {
			t.Fatalf("prefix %q, %v", buf, err)
		}
		return resp
	}
	first := openPrefix()
	second := openPrefix()
	first.Body.Close()
	prefix, hdr := f.request(t, "GET", asset, 206, "Range", "bytes=2-4")
	if prefix != "cde" || hdr.Get("Content-Range") != "bytes 2-4/12" {
		t.Fatalf("partial %q %v", prefix, hdr)
	}
	_, hdr = f.request(t, "HEAD", asset, 200)
	if hdr.Get("Content-Length") != "12" || hdr.Get("ETag") != `"v1"` {
		t.Fatal(hdr)
	}
	const readers = 24
	var wg sync.WaitGroup
	for i := range readers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			fields := []string{}
			want := "abcdefghijkl"
			if i%2 != 0 {
				fields = []string{"Range", "bytes=6-", "If-Range", `"v1"`}
				want = "ghijkl"
			}
			resp, err := f.open("GET", asset, fields...)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil || string(got) != want {
				t.Errorf("reader %d got %q, %v", i, got, err)
			}
		}(i)
	}
	finish()
	wg.Wait()
	rest, err := io.ReadAll(second.Body)
	second.Body.Close()
	if err != nil || string(rest) != "ghijkl" || calls.Load() != 1 {
		t.Fatalf("tail %q err %v, origins %d", rest, err, calls.Load())
	}
	body, hdr := f.request(t, "GET", asset, 200)
	if hdr.Get("X-Cache") != hit || body != "abcdefghijkl" {
		t.Fatalf("after fill: %q %v", body, hdr)
	}
}

func TestColdRangeHeadAndValidators(t *testing.T) {
	var calls atomic.Int32
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("ETag", `"asset"`)
		w.Header().Set("Content-Disposition", `attachment; filename="test.zip"`)
		http.ServeContent(w, r, "test.zip", time.Unix(1710000000, 0), strings.NewReader("0123456789"))
	})
	body, h := f.request(t, "HEAD", asset, 200)
	if body != "" || h.Get("Content-Length") != "10" || h.Get("X-Cache") != bypass {
		t.Fatal(h, body)
	}
	body, h = f.request(t, "GET", asset, 206, "Range", "bytes=7-")
	if body != "789" || h.Get("Content-Range") != "bytes 7-9/10" || h.Get("X-Cache") != bypass {
		t.Fatal(h, body)
	}
	if _, n := f.store.Stats(); n != 0 {
		t.Fatal("partial data was published")
	}
	body, h = f.request(t, "GET", asset, 200)
	if body != "0123456789" || h.Get("X-Cache") != miss || h.Get("Accept-Ranges") != "bytes" || h.Get("Last-Modified") == "" || h.Get("Content-Disposition") != `attachment; filename="test.zip"` || h.Get("Age") == "" {
		t.Fatal(h, body)
	}
	body, h = f.request(t, "GET", asset, 206, "Range", "bytes=-3")
	if h.Get("X-Cache") != hit || body != "789" {
		t.Fatal(h, body)
	}
	body, _ = f.request(t, "GET", asset, 200, "Range", "bytes=4-", "If-Range", `"old"`)
	if body != "0123456789" {
		t.Fatal("If-Range mismatch did not return a full entity")
	}
	f.request(t, "GET", asset, 304, "If-None-Match", `"asset"`)
	f.request(t, "GET", asset, 416, "Range", "bytes=999-")
	body, h = f.request(t, "HEAD", asset, 200)
	if body != "" || h.Get("Content-Length") != "10" || h.Get("X-Cache") != hit || calls.Load() != 3 {
		t.Fatal(body, h, calls.Load())
	}
}

func TestTruncatedFillIsNeverCommitted(t *testing.T) {
	cfg := testConfig(t)
	var calls atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "8")
		if calls.Add(1) == 1 {
			io.WriteString(w, "half")
			return
		}
		io.WriteString(w, "complete")
	})
	resp, err := f.open("GET", asset)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || string(partial) != "half" {
		t.Fatalf("expected interrupted transfer, got %q err %v", partial, err)
	}
	if size, n := f.store.Stats(); size != 0 || n != 0 {
		t.Fatalf("partial file registered: %d/%d", size, n)
	}
	body, h := f.request(t, "GET", asset, 200)
	if body != "complete" || h.Get("X-Cache") != miss || calls.Load() != 2 {
		t.Fatal(h, body, calls.Load())
	}
	f.Close()
	restarted := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) { t.Error("restart refetched a complete file") })
	body, h = restarted.request(t, "GET", asset, 206, "Range", "bytes=3-")
	if body != "plete" || h.Get("X-Cache") != hit {
		t.Fatal(h, body)
	}
}

func TestLatestCanonicalCacheAndSignedRedirect(t *testing.T) {
	cfg := testConfig(t)
	t.Setenv(cfg.GitHub.TokenEnv, "service-secret")
	var metadata, files atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/test-org/example/releases/latest" && r.Header.Get("Authorization") != "" {
			t.Error("service credential escaped metadata request")
		}
		switch r.URL.Path {
		case "/repos/test-org/example":
			io.WriteString(w, `{"private":false,"visibility":"public","full_name":"Test-Org/Example"}`)
		case "/repos/test-org/example/releases/latest":
			metadata.Add(1)
			if r.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer service-secret" {
				t.Error("missing service credential")
			}
			io.WriteString(w, `{"tag_name":"v1"}`)
		case "/test-org/example/releases/download/v1/tool.zip":
			http.Redirect(w, r, "https://release-assets.githubusercontent.com/one?sig=private-signature", 302)
		case "/one":
			if r.URL.Query().Get("sig") != "private-signature" {
				t.Error("lost redirect query")
			}
			http.Redirect(w, r, "https://objects.githubusercontent.com/two", 302)
		case "/two":
			files.Add(1)
			if r.Header.Get("Referer") != "" {
				t.Error("signed referrer leaked")
			}
			w.Header().Set("Link", "https://objects.githubusercontent.com/?sig=private-signature")
			io.WriteString(w, "download")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	for i, path := range []string{latestAsset, asset, latestAsset} {
		body, h := f.request(t, "GET", path, 200)
		if body != "download" || i > 0 && h.Get("X-Cache") != hit {
			t.Fatal(h, body)
		}
		if path == latestAsset && h.Get("Cache-Control") != "public, max-age=60" {
			t.Fatal("latest pinned beyond tag TTL", h)
		}
	}
	if files.Load() != 1 || metadata.Load() != 1 {
		t.Fatal("duplicate fetch", files.Load(), metadata.Load())
	}
	assertNoSecrets(t, cfg.Cache.Directory, "service-secret", "private-signature", "objects.githubusercontent.com")
}

func TestUncacheableDownloads(t *testing.T) {
	for _, mode := range []string{"error", "auth", "cookie", "partial", "unknown-length", "size", "disabled", "private"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig(t)
			if mode == "disabled" {
				cfg.Cache.Enabled = false
			}
			if mode == "size" {
				cfg.Cache.MaxFileSize = 3
			}
			var calls atomic.Int32
			f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch mode {
				case "error":
					w.WriteHeader(503)
				case "unknown-length":
					w.(http.Flusher).Flush()
				case "partial":
					w.Header().Set("Content-Range", "bytes 0-3/10")
				case "private":
					w.Header().Set("Cache-Control", "private, max-age=60")
				case "cookie":
					w.Header().Set("Set-Cookie", "id=xyz")
				}
				io.Copy(w, bytes.NewBufferString("data"))
			})
			status := 200
			if mode == "error" {
				status = 503
			}
			var fields []string
			if mode == "auth" {
				fields = []string{"Authorization", "Bearer user"}
			}
			for range 2 {
				body, h := f.request(t, "GET", asset, status, fields...)
				if body != "data" || h.Get("X-Cache") != bypass {
					t.Fatal(h, body)
				}
			}
			if calls.Load() != 2 {
				t.Error("unexpected cache hit")
			}
		})
	}
}

func TestConcurrencyLimit(t *testing.T) {
	cfg := testConfig(t)
	cfg.Upstream.MaxConcurrent = 2
	var running, peak atomic.Int32
	entered := make(chan struct{}, 8)
	unlock := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unlock) }) }
	defer release()
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		n := running.Add(1)
		defer running.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		w.Header().Set("Content-Length", "2")
		io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		entered <- struct{}{}
		<-unlock
		io.WriteString(w, "b")
	})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := f.open("GET", fmt.Sprintf("%s%d", asset, i))
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "ab" {
				t.Errorf("body %q err %v", b, err)
			}
		}()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream slots not occupied")
		}
	}
	release()
	wg.Wait()
	if peak.Load() != 2 {
		t.Fatal(peak.Load())
	}
}

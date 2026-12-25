package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRESTVariantsAndCredentials(t *testing.T) {
	cfg := testConfig(t)
	t.Setenv(cfg.GitHub.TokenEnv, "server-secret")
	var calls atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host != "api.github.com" || r.URL.Path != "/repos/Test-Org/Example/releases/latest" {
			t.Errorf("bad API path/host: %s %s", r.Host, r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "" {
			if auth != "Bearer client-token" {
				t.Error("unexpected API credential")
			}
			io.WriteString(w, "private")
			return
		}
		w.Header().Set("ETag", `"tag"`)
		fmt.Fprintf(w, "%s|%s|%s", r.URL.Query().Get("page"), r.Header.Get("Accept"), r.Header.Get("X-GitHub-Api-Version"))
	})
	for _, tc := range []struct{ query, accept, version, want, state string }{
		{"?page=1", "json", "v1", "1|json|v1", miss},
		{"?page=1", "json", "v1", "1|json|v1", hit},
		{"?page=2", "json", "v1", "2|json|v1", miss},
		{"?page=2", "raw", "v1", "2|raw|v1", miss},
		{"?page=2", "raw", "v2", "2|raw|v2", miss},
	} {
		b, h := f.request(t, "GET", latestAPI+tc.query, 200, "Accept", tc.accept, "X-GitHub-Api-Version", tc.version)
		if b != tc.want || h.Get("X-Cache") != tc.state || h.Get("ETag") != `"tag"` {
			t.Fatal(b, h)
		}
	}
	for range 2 {
		b, h := f.request(t, "GET", latestAPI+"?page=1", 200, "Accept", "json", "X-GitHub-Api-Version", "v1", "Authorization", "Bearer client-token")
		if b != "private" || h.Get("X-Cache") != bypass {
			t.Fatal(b, h)
		}
	}
	b, h := f.request(t, "HEAD", latestAPI+"?page=1", 200, "Accept", "json", "X-GitHub-Api-Version", "v1")
	if b != "" || h.Get("X-Cache") != hit || h.Get("Content-Length") != "9" || calls.Load() != 6 {
		t.Fatal(b, h, calls.Load())
	}
}

func TestStaleOnTransientFailureOnly(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.APITTL, cfg.Cache.ReleaseTTL = time.Nanosecond, time.Nanosecond
	var status atomic.Int32
	status.Store(200)
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		fmt.Fprint(w, status.Load())
	})
	for _, path := range []string{latestAPI, asset} {
		status.Store(200)
		f.request(t, "GET", path, 200)
		status.Store(502)
		b, h := f.request(t, "GET", path, 200)
		if b != "200" || h.Get("X-Cache") != stale || h.Get("Cache-Control") != "no-cache, max-age=0" {
			t.Fatal(b, h)
		}
		status.Store(404)
		b, h = f.request(t, "GET", path, 404)
		if b != "404" || h.Get("X-Cache") != bypass {
			t.Fatal(b, h)
		}
		status.Store(200)
		_, h = f.request(t, "GET", path, 200)
		if h.Get("X-Cache") != miss {
			t.Fatal(h)
		}
	}
}

func TestLatestExpiresSeparatelyAndAdvances(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.LatestTTL = time.Nanosecond
	var version atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "api.github.com" {
			v := version.Add(1)
			if v == 2 {
				w.WriteHeader(503)
				return
			}
			fmt.Fprintf(w, `{"tag_name":"v%d"}`, v)
			return
		}
		io.WriteString(w, r.URL.Path)
	})
	for i, tag := range []string{"v1", "v1", "v3"} {
		body, h := f.request(t, "GET", latestAsset, 200)
		if !strings.Contains(body, "/download/"+tag+"/") || i == 1 && h.Get("X-Cache") != stale {
			t.Fatal(body, h)
		}
	}
	if _, count := f.store.Stats(); count != 2 {
		t.Fatal(count)
	}
}

func TestAPILargeChunkedAndBrokenBodies(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.MemorySize = 1024
	var calls atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "10")
			io.WriteString(w, "abc")
			return
		}
		w.(http.Flusher).Flush()
		io.WriteString(w, strings.Repeat("abc", 2048))
	})
	f.request(t, "GET", latestAPI, 502)
	for range 2 {
		b, h := f.request(t, "GET", latestAPI, 200)
		if b != strings.Repeat("abc", 2048) || h.Get("X-Cache") != bypass {
			t.Fatal(len(b), h)
		}
	}
	if calls.Load() != 3 {
		t.Fatal(calls.Load())
	}
}

func TestMemoryLRUAndCanceledWaiter(t *testing.T) {
	m := newMemory(500, time.Minute)
	for _, key := range []string{"a", "b"} {
		m.put(&entry{key: key, body: []byte(key), ttl: time.Hour, stored: time.Now()})
	}
	ctx := context.Background()
	if e, _, _ := m.acquire(ctx, "a"); e == nil {
		t.Fatal("a evicted too early")
	}
	m.put(&entry{key: "c", body: []byte("c"), ttl: time.Hour, stored: time.Now()})
	if e, _, _ := m.acquire(ctx, "a"); e == nil {
		t.Fatal("recent entry evicted")
	}
	e, done, err := m.acquire(ctx, "b")
	if err != nil || e != nil || done == nil {
		t.Fatal("least recent entry not evicted")
	}
	defer done()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := m.acquire(canceled, "b"); err != context.Canceled {
		t.Fatal("waiter did not exit")
	}
	m.put(&entry{key: "z", stored: time.Now().Add(-2 * time.Hour), ttl: time.Minute})
	m.cleanup()
	if _, ok := m.items["z"]; ok {
		t.Fatal("expired entry retained")
	}
}

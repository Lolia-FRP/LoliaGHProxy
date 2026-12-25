package proxy

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestBodyTimeoutFreesSlot(t *testing.T) {
	cfg := testConfig(t)
	cfg.Upstream.MaxConcurrent = 1
	cfg.Upstream.IdleTimeout = 100 * time.Millisecond
	var calls atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "5")
			io.WriteString(w, "ab")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "fresh")
	})
	resp, err := f.open("GET", asset)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil || string(partial) != "ab" {
		t.Fatalf("stalled download: %q, %v", partial, err)
	}
	body, h := f.request(t, "GET", asset, 200)
	if body != "fresh" || h.Get("X-Cache") != miss || calls.Load() != 2 {
		t.Fatal(body, h, calls.Load())
	}
}

func TestRetryAfterMetadataErrorAndNoRawTagInjection(t *testing.T) {
	var metadata atomic.Int32
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.github.com" {
			t.Error("bad tag used for download")
		}
		switch metadata.Add(1) {
		case 1:
			io.WriteString(w, `{"tag_name":"../secret"}`)
		case 2:
			io.WriteString(w, `{"tag_name":"v1","draft":true}`)
		case 3:
			io.WriteString(w, `{"tag_name":"v1"}junk`)
		case 4:
			w.WriteHeader(206)
		default:
			w.WriteHeader(404)
		}
	})
	for range 4 {
		f.request(t, "GET", latestAsset, 502)
	}
	f.request(t, "GET", latestAsset, 404)
	if metadata.Load() != 5 {
		t.Fatal("cached a failed metadata fetch")
	}
}

package proxy

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestShutdownAbortsDetachedFill(t *testing.T) {
	originStopped := make(chan struct{})
	cfg := testConfig(t)
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(originStopped)
	})
	resp, err := f.open("GET", asset)
	if err != nil {
		t.Fatal(err)
	}
	var buf [5]byte
	if _, err := io.ReadFull(resp.Body, buf[:]); err != nil || string(buf[:]) != "first" {
		t.Fatalf("prefix %q err %v", buf, err)
	}
	resp.Body.Close()
	f.Close()
	select {
	case <-originStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown left upstream open")
	}
	if size, files := f.store.Stats(); size != 0 || files != 0 {
		t.Error("shutdown published a partial file")
	}
	restarted := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "replacement") })
	b, h := restarted.request(t, "GET", asset, 200)
	if b != "replacement" || h.Get("X-Cache") != miss {
		t.Fatal(b, h)
	}
}

func TestBackgroundExpiration(t *testing.T) {
	cfg := testConfig(t)
	cfg.Cache.ReleaseTTL = 10 * time.Millisecond
	cfg.Cache.StaleIfError = 0
	cfg.Cache.CleanupInterval = 5 * time.Millisecond
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "expire") })
	b, h := f.request(t, "GET", asset, 200)
	if b != "expire" || h.Get("X-Cache") != miss {
		t.Fatal(b, h)
	}
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if n, count := f.store.Stats(); n == 0 && count == 0 {
				return
			}
		case <-deadline:
			t.Fatal("background cache cleanup did not run")
		}
	}
}

package proxy

import (
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"loliaghproxy/internal/disk"
)

// A flight owns one reference until its producer exits, plus one per
// attached request. Closing ready publishes immutable response metadata.
type flight struct {
	ready     chan struct{}
	refs      int
	retryFull bool
	state     string
	status    int
	meta      disk.Meta
	file      *os.File
	stream    *progress
}

func (p *Proxy) join(key string) (*flight, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return nil, false
	}
	if f := p.flights[key]; f != nil {
		f.refs++
		return f, false
	}
	f := &flight{ready: make(chan struct{}), refs: 2}
	p.flights[key] = f
	p.workers.Add(1)
	return f, true
}

func (p *Proxy) detach(f *flight) {
	p.mu.Lock()
	f.refs--
	last := f.refs == 0
	p.mu.Unlock()
	if last && f.file != nil {
		f.file.Close()
	}
}

func (p *Proxy) finish(key string, f *flight) {
	p.mu.Lock()
	delete(p.flights, key)
	p.mu.Unlock()
	close(f.ready)
	p.detach(f)
	p.workers.Done()
}

func (p *Proxy) fill(key string, f *flight, pending *disk.Pending, body io.ReadCloser) {
	defer p.workers.Done()
	defer p.detach(f)
	n, err := io.Copy(f.stream, body)
	body.Close()
	if err != nil || n != f.meta.Size {
		pending.Abort()
	} else if err := pending.Commit(f.meta.Header); err != nil {
		// Readers can finish from the open descriptor even on rename failure.
		log.Print("could not publish release cache entry")
	}
	// Remove the flight before waking final readers. A request made after
	// receiving the last byte must see the committed file or start afresh.
	p.mu.Lock()
	delete(p.flights, key)
	p.mu.Unlock()
	f.stream.publish(n, true)
}

func (p *Proxy) direct(w http.ResponseWriter, r *http.Request, u *url.URL) {
	h := headers(r.Header, "Authorization", "Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since")
	resp, err := p.fetch(r.Context(), r.Method, u, h)
	if err != nil {
		badGateway(w)
		return
	}
	defer resp.Body.Close()
	relay(w, r, resp, resp.Body)
}

// Attach readers to a hot file or start one fill. A lone cold HEAD must
// not pull a file; cold 206 responses are never promoted to complete files.
func (p *Proxy) start(key string, f *flight, r *http.Request, u *url.URL, filename string) *http.Response {
	file, meta, expired := p.store.Lookup(key)
	if file != nil && !expired {
		f.file, f.meta, f.state = file, meta, hit
		p.finish(key, f)
		return nil
	}
	f.retryFull = r.Method == http.MethodHead || r.Header.Get("Range") != ""
	if r.Method == http.MethodHead && file == nil {
		f.state = bypass
		p.finish(key, f)
		return nil
	}
	// On a cold resume, ask for only the missing bytes. If the server
	// ignores Range and sends 200, we can still cache the full response.
	h := headers(r.Header, "Range", "If-Range")
	resp, err := p.fetch(p.ctx, r.Method, u, h)
	if file != nil {
		if transient(resp) {
			if resp != nil {
				resp.Body.Close()
			}
			f.file, f.meta, f.state = file, meta, stale
			p.finish(key, f)
			return nil
		}
		file.Close()
	}
	if err != nil {
		f.status = http.StatusBadGateway
		p.finish(key, f)
		return nil
	}
	if r.Method == http.MethodGet && cacheable(resp) && resp.ContentLength > 0 && resp.ContentLength <= p.cfg.Cache.MaxFileSize {
		if pending, err := p.store.Begin(key, resp.ContentLength); err == nil {
			h := headers(resp.Header, entityHeaders...)
			if h.Get("Content-Disposition") == "" {
				h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
			}
			f.file, f.state = pending.File(), miss
			f.meta = disk.Meta{Header: h, Size: resp.ContentLength, Stored: time.Now()}
			f.stream = &progress{file: f.file, size: f.meta.Size}
			close(f.ready)
			go p.fill(key, f, pending, resp.Body)
			return nil
		}
	}
	f.state = bypass
	if resp.StatusCode >= 400 && r.Header.Get("Range") == "" {
		f.status = resp.StatusCode
	}
	p.finish(key, f)
	return resp
}

func (p *Proxy) release(w http.ResponseWriter, r *http.Request, repo, tag, filename string, latest *entry) {
	w.Header().Set("Vary", "Authorization, Cookie")
	if r.Method == http.MethodGet {
		p.metrics.active.Add(1)
		defer p.metrics.active.Add(-1)
	}
	u := &url.URL{Scheme: "https", Host: "github.com", Path: "/" + repo + "/releases/download/" + tag + "/" + filename}
	if p.store == nil || credentialed(r) {
		p.direct(w, r, u)
		return
	}
	key := strings.ToLower(repo) + "/" + tag + "/" + filename
	var f *flight
	for {
		var leader bool
		f, leader = p.join(key)
		if f == nil {
			badGateway(w)
			return
		}
		if leader {
			if resp := p.start(key, f, r, u, filename); resp != nil {
				p.detach(f)
				defer resp.Body.Close()
				relay(w, r, resp, resp.Body)
				return
			}
			break
		}
		select {
		case <-f.ready:
		case <-r.Context().Done():
			p.detach(f)
			return
		}
		// A cold HEAD or 206 cannot satisfy a waiting full GET. Contend for
		// one new fill instead of sending every waiter back to the origin.
		if f.state != bypass || !f.retryFull || r.Method != http.MethodGet || r.Header.Get("Range") != "" {
			break
		}
		p.detach(f)
	}
	defer p.detach(f)
	if f.status != 0 {
		http.Error(w, http.StatusText(f.status), f.status)
		return
	}
	if f.state == bypass {
		p.direct(w, r, u)
		return
	}
	state, stored, ttl := f.state, f.meta.Stored, p.cfg.Cache.ReleaseTTL
	if latest != nil {
		// A long-lived asset must never pin /latest beyond its own TTL.
		ttl = min(latest.ttl, stored.Add(ttl).Sub(latest.stored))
		stored = latest.stored
		if time.Since(stored) >= ttl {
			state = stale
		}
	}
	cacheHeaders(w.Header(), state, stored, ttl)
	if f.stream == nil {
		serveEntity(w, r, f.meta.Header, io.NewSectionReader(f.file, 0, f.meta.Size))
		return
	}
	serveEntity(flushWriter{w}, r, f.meta.Header, &liveReader{ctx: r.Context(), stream: f.stream})
}

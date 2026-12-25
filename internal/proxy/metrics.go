package proxy

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"loliaghproxy/internal/disk"
)

const (
	hit    = "HIT"
	miss   = "MISS"
	bypass = "BYPASS"
	stale  = "STALE"
)

var buckets = [...]float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300}

type metrics struct {
	requests, upstream, errors, in, out atomic.Uint64
	active                              atomic.Int64
	cache                               [4]atomic.Uint64
	latency                             [len(buckets) + 1]atomic.Uint64
	nanos                               atomic.Uint64
}

type countedWriter struct {
	http.ResponseWriter
	out *atomic.Uint64
}

func (w *countedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *countedWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if w.out != nil {
		w.out.Add(uint64(n))
	}
	return n, err
}

var states = [...]string{hit, miss, bypass, stale}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	m := &p.metrics
	m.requests.Add(1)
	cw := &countedWriter{ResponseWriter: w}
	if r.Method != http.MethodHead {
		cw.out = &m.out
	}
	defer func() {
		for i, state := range states {
			if state == w.Header().Get("X-Cache") {
				m.cache[i].Add(1)
				break
			}
		}
		elapsed := time.Since(start)
		m.nanos.Add(uint64(elapsed))
		i := 0
		for i < len(buckets) && elapsed.Seconds() > buckets[i] {
			i++
		}
		m.latency[i].Add(1)
	}()
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", "X-Cache, Age, ETag, Content-Range, Accept-Ranges, Content-Disposition")
	h.Set("X-Cache", bypass)
	h.Set("Age", "0")
	h.Set("Cache-Control", "no-store")
	p.route(cw, r)
}

func (m *metrics) serve(w http.ResponseWriter, r *http.Request, store *disk.Store) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if r.Method == http.MethodHead {
		return
	}
	var size, files int64
	if store != nil {
		size, files = store.Stats()
	}
	// Snapshot before the first write so this scrape cannot count its own
	// partially rendered response in downstream_bytes_total.
	downstream := m.out.Load()
	metric := func(name, kind string, value any) {
		fmt.Fprintf(w, "# TYPE loliaghproxy_%s %s\nloliaghproxy_%s %v\n", name, kind, name, value)
	}
	metric("requests_total", "counter", m.requests.Load())
	metric("upstream_requests_total", "counter", m.upstream.Load())
	metric("upstream_errors_total", "counter", m.errors.Load())
	metric("upstream_bytes_total", "counter", m.in.Load())
	metric("downstream_bytes_total", "counter", downstream)
	metric("active_downloads", "gauge", m.active.Load())
	metric("disk_cache_bytes", "gauge", size)
	metric("disk_cache_files", "gauge", files)
	fmt.Fprintln(w, "# TYPE loliaghproxy_cache_requests_total counter")
	for i, state := range states {
		fmt.Fprintf(w, "loliaghproxy_cache_requests_total{status=%q} %d\n", state, m.cache[i].Load())
	}
	const name = "loliaghproxy_request_duration_seconds"
	fmt.Fprintf(w, "# TYPE %s histogram\n", name)
	var count uint64
	for i, bound := range buckets {
		count += m.latency[i].Load()
		fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", name, bound, count)
	}
	count += m.latency[len(buckets)].Load()
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n", name, count, name, float64(m.nanos.Load())/1e9, name, count)
}

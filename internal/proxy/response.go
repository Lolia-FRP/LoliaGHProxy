package proxy

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Do not persist redirect headers, Set-Cookie or request-specific metadata.
var entityHeaders = []string{"Content-Type", "Content-Disposition", "Content-Encoding", "ETag", "Last-Modified", "Content-Language"}

func headers(src http.Header, names ...string) http.Header {
	dst := make(http.Header)
	for _, k := range names {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
	return dst
}

func copyHeaders(dst, src http.Header) {
	for k, v := range src {
		dst[k] = v
	}
}

func credentialed(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		return true
	}
	if r.URL.RawQuery != "" {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return true
		}
		for k := range q {
			switch strings.ToLower(k) {
			case "access_token", "token", "client_secret", "signature", "sig", "x-amz-signature", "jwt":
				return true
			}
		}
	}
	return false
}

func cacheable(resp *http.Response) bool {
	h := resp.Header
	if resp.StatusCode != http.StatusOK || h.Get("Content-Range") != "" || h.Get("Set-Cookie") != "" || h.Get("WWW-Authenticate") != "" {
		return false
	}
	if enc := h.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return false
	}
	for _, line := range h.Values("Vary") {
		for _, name := range strings.Split(line, ",") {
			if strings.TrimSpace(name) == "*" {
				return false
			}
		}
	}
	for _, line := range h.Values("Cache-Control") {
		for _, directive := range strings.Split(line, ",") {
			name, _, _ := strings.Cut(directive, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "private", "no-store", "no-cache":
				return false
			}
		}
	}
	return true
}

func cacheHeaders(h http.Header, state string, stored time.Time, ttl time.Duration) {
	h.Set("X-Cache", state)
	h.Set("Age", strconv.FormatInt(max(0, int64(time.Since(stored)/time.Second)), 10))
	if state == stale {
		h.Set("Cache-Control", "no-cache, max-age=0")
	} else {
		h.Set("Cache-Control", "public, max-age="+strconv.FormatInt(int64(ttl/time.Second), 10))
	}
}

func serveEntity(w http.ResponseWriter, r *http.Request, hdr http.Header, body io.ReadSeeker) {
	copyHeaders(w.Header(), hdr)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	modified, _ := http.ParseTime(hdr.Get("Last-Modified"))
	http.ServeContent(w, r, "", modified, body)
}

func transient(resp *http.Response) bool {
	return resp == nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
}

func badGateway(w http.ResponseWriter) {
	http.Error(w, "upstream unavailable", http.StatusBadGateway)
}

// For non-cacheable responses, relay only representation/rate-limit headers,
// never a Location (it may contain a temporary asset signature).
func relay(w http.ResponseWriter, r *http.Request, resp *http.Response, body io.Reader) {
	h := w.Header()
	copyHeaders(h, headers(resp.Header, entityHeaders...))
	copyHeaders(h, headers(resp.Header, "Content-Length", "Content-Range", "Accept-Ranges", "Retry-After", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "WWW-Authenticate"))
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, body); err != nil {
			// End a truncated chunked response without a successful final chunk.
			panic(http.ErrAbortHandler)
		}
	}
}

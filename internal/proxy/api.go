package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const apiBufferLimit = 4 << 20

func serveAPI(w http.ResponseWriter, r *http.Request, e *entry, state string) {
	cacheHeaders(w.Header(), state, e.stored, e.ttl)
	serveEntity(w, r, e.header, bytes.NewReader(e.body))
}

func (p *Proxy) api(w http.ResponseWriter, r *http.Request, path string) {
	u := githubAPI(path, r.URL.RawQuery)
	hdr := headers(r.Header, "Accept", "X-GitHub-Api-Version", "Authorization", "Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since")
	w.Header().Set("Vary", "Accept, X-GitHub-Api-Version, Authorization, Cookie")
	var old *entry
	var key string
	useCache := p.cfg.Cache.Enabled && !credentialed(r)
	if useCache {
		key = "api\n" + u.RequestURI() + "\n" + hdr.Get("Accept") + "\n" + hdr.Get("X-GitHub-Api-Version")
		cached, finish, err := p.mem.acquire(r.Context(), key)
		if err != nil {
			return
		}
		if finish == nil {
			serveAPI(w, r, cached, hit)
			return
		}
		defer finish()
		old = cached
	}
	resp, err := p.fetch(r.Context(), r.Method, u, hdr)
	if err == nil {
		defer resp.Body.Close()
	}
	if old != nil && transient(resp) {
		serveAPI(w, r, old, stale)
		return
	}
	if err != nil {
		badGateway(w)
		return
	}
	limit := min(int64(apiBufferLimit), p.cfg.Cache.MemorySize)
	if !useCache || r.Method != http.MethodGet || !cacheable(resp) || resp.ContentLength > limit || resp.Request.URL.Host != "api.github.com" {
		relay(w, r, resp, resp.Body)
		return
	}
	var body []byte
	if resp.ContentLength >= 0 {
		body = make([]byte, resp.ContentLength)
		_, err = io.ReadFull(resp.Body, body)
	} else {
		body, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	}
	if err != nil {
		if old != nil {
			serveAPI(w, r, old, stale)
		} else {
			badGateway(w)
		}
		return
	}
	if int64(len(body)) > limit {
		relay(w, r, resp, io.MultiReader(bytes.NewReader(body), resp.Body))
		return
	}
	e := &entry{key: key, header: headers(resp.Header, entityHeaders...), body: body, stored: time.Now(), ttl: p.cfg.Cache.APITTL}
	if !p.mem.put(e) {
		relay(w, r, resp, bytes.NewReader(body))
		return
	}
	serveAPI(w, r, e, miss)
}

// Verify visibility without credentials. A wildcard on the owner is never
// by itself permission to inspect a private repository with the server token.
func (p *Proxy) publicRepo(ctx context.Context, repo string) bool {
	u := githubAPI("/repos/"+repo, "")
	resp, err := p.fetch(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Request.URL.String() != u.String() {
		return false
	}
	var info struct {
		FullName   string `json:"full_name"`
		Private    *bool  `json:"private"`
		Visibility string `json:"visibility"`
	}
	return decodeJSON(resp.Body, &info) == nil && info.Private != nil && !*info.Private &&
		(info.Visibility == "" || info.Visibility == "public") && (info.FullName == "" || strings.EqualFold(info.FullName, repo))
}

func decodeJSON(body io.Reader, out any) error {
	br := &io.LimitedReader{R: body, N: apiBufferLimit + 1}
	dec := json.NewDecoder(br)
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF || br.N == 0 {
		return errors.New("invalid metadata response")
	}
	return nil
}

func (p *Proxy) latest(ctx context.Context, repo string) (*entry, int) {
	key := "latest\n" + strings.ToLower(repo)
	var old *entry
	if p.cfg.Cache.Enabled {
		e, finish, err := p.mem.acquire(ctx, key)
		if err != nil {
			return nil, http.StatusBadGateway
		}
		if finish == nil {
			return e, http.StatusOK
		}
		defer finish()
		old = e
	}
	h := make(http.Header)
	h.Set("Accept", "application/vnd.github+json")
	if p.token != "" && p.publicRepo(ctx, repo) {
		h.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.fetch(ctx, http.MethodGet, githubAPI("/repos/"+repo+"/releases/latest", ""), h)
	if err == nil {
		defer resp.Body.Close()
	}
	if old != nil && transient(resp) {
		return old, http.StatusOK
	}
	if err != nil {
		return nil, http.StatusBadGateway
	}
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode < 400 {
			return nil, http.StatusBadGateway
		}
		return nil, resp.StatusCode
	}
	var release struct {
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if decodeJSON(resp.Body, &release) != nil || !segment(release.Tag) || release.Draft {
		if old != nil {
			return old, http.StatusOK
		}
		return nil, http.StatusBadGateway
	}
	// Only the published tag is reusable, never the authenticated JSON,
	// download URL, asset list, or response headers.
	e := &entry{key: key, body: []byte(release.Tag), stored: time.Now(), ttl: p.cfg.Cache.LatestTTL}
	if p.cfg.Cache.Enabled && cacheable(resp) {
		p.mem.put(e)
	}
	return e, http.StatusOK
}

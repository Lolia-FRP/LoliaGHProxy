package proxy

import (
	"net/http"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"
)

// Use URL.Path only after rejecting encoded separators. Never clean an
// untrusted path: /repos/allowed/x/../../other/y must not change scope.
func safePath(u *url.URL) bool {
	if u.Path == "/" {
		return true
	}
	escaped := strings.ToLower(u.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(escaped, "%5c") || !strings.HasPrefix(u.Path, "/") {
		return false
	}
	for _, s := range strings.Split(strings.TrimSuffix(u.Path[1:], "/"), "/") {
		if !segment(s) {
			return false
		}
	}
	return true
}

func segment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\%") || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func repoPart(s string) bool {
	if !segment(s) {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (p *Proxy) allowed(owner, repo string) bool {
	if !repoPart(owner) || !repoPart(repo) {
		return false
	}
	name := strings.ToLower(owner + "/" + repo)
	for _, pattern := range p.cfg.GitHub.Whitelist {
		if ok, _ := path.Match(strings.ToLower(pattern), name); ok {
			return true
		}
	}
	return false
}

// Numeric repository aliases and arbitrary search queries cannot be bound
// to an allowlisted owner/repo before sending the request.
func (p *Proxy) apiAllowed(apiPath string) bool {
	parts := strings.SplitN(strings.TrimPrefix(apiPath, "/"), "/", 4)
	switch strings.ToLower(parts[0]) {
	case "repos":
		return len(parts) >= 3 && p.allowed(parts[1], parts[2])
	case "repositories", "search", "legacy":
		return false
	case "user":
		if len(parts) == 4 && (strings.EqualFold(parts[1], "starred") || strings.EqualFold(parts[1], "subscriptions")) {
			repo, _, _ := strings.Cut(parts[3], "/")
			return p.allowed(parts[2], repo)
		}
	case "orgs", "teams":
		// Team permission endpoints can embed /repos/{owner}/{repo}.
		if _, tail, ok := strings.Cut(strings.ToLower(apiPath), "/repos/"); ok {
			return p.apiAllowed("repos/" + tail)
		}
	}
	return true
}

func (p *Proxy) route(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/":
		http.Redirect(w, r, p.cfg.Server.Redirect, http.StatusFound)
		return
	case "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method == http.MethodGet {
			w.Write([]byte("ok\n"))
		}
		return
	case "/metrics":
		p.metrics.serve(w, r, p.store)
		return
	}
	if !safePath(r.URL) || r.URL.IsAbs() || r.URL.Host != "" {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if apiPath, ok := strings.CutPrefix(r.URL.Path, "/ghapi/"); ok {
		if !p.apiAllowed(apiPath) {
			http.Error(w, "repository not allowed", http.StatusForbidden)
			return
		}
		p.api(w, r, "/"+apiPath)
		return
	}
	parts := strings.Split(r.URL.Path[1:], "/")
	if len(parts) != 6 || parts[2] != "releases" || !(parts[3] == "download" || parts[3] == "latest" && parts[4] == "download") || !segment(parts[5]) {
		http.NotFound(w, r)
		return
	}
	if !p.allowed(parts[0], parts[1]) {
		http.Error(w, "repository not allowed", http.StatusForbidden)
		return
	}
	repo := parts[0] + "/" + parts[1]
	tag := parts[4]
	var latest *entry
	if parts[3] == "latest" {
		var status int
		latest, status = p.latest(r.Context(), repo)
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		tag = string(latest.body)
	}
	p.release(w, r, repo, tag, parts[5], latest)
}

package proxy

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"loliaghproxy/internal/config"
)

func TestDefaultPolicyDeniesRepositories(t *testing.T) {
	cfg := config.Defaults()
	cfg.Cache.Directory = t.TempDir()
	cfg.GitHub.TokenEnv = ""
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		t.Error("repository reached GitHub without an explicit allowlist")
	})
	for _, path := range []string{asset, latestAsset, latestAPI} {
		f.request(t, "GET", path, 403)
	}
}

func TestRoutePolicy(t *testing.T) {
	cfg := testConfig(t)
	cfg.GitHub.Whitelist = append(cfg.GitHub.Whitelist, "Org/proj-*")
	var calls atomic.Int32
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, "public")
	})
	_, h := f.request(t, "GET", "/", 302)
	if h.Get("Location") != "https://lolia.link" {
		t.Fatal(h)
	}
	if b, _ := f.request(t, "GET", "/healthz", 200); b != "ok\n" {
		t.Fatal(b)
	}
	for _, method := range []string{"POST", "PUT", "OPTIONS", "DELETE", "TRACE"} {
		_, h = f.request(t, method, asset, 405)
		if h.Get("Allow") != "GET, HEAD" {
			t.Fatal(h)
		}
	}
	for _, path := range []string{
		"/not-allowed/example/releases/download/v1/a", "/org/other/releases/latest/download/x",
		"/ghapi/repos/other/abc", "/ghapi/RePoS/other/abc/releases/latest", "/ghapi/repositories/123/releases", "/ghapi/search/repositories?q=repo:other/x",
		"/ghapi/orgs/team/teams/alpha/repos/other/x", "/ghapi/user/starred/other/x", "/ghapi/user/subscriptions/other/abc",
	} {
		f.request(t, "GET", path, 403)
	}
	for _, path := range []string{
		"/Test-Org/A/releases/download/../file", "/Test-Org/A/releases/download/a/%2e%2E", "/ghapi/repos/Test-Org/A/%252e%252e/secret", "/ghapi/repos/Test-Org/A%2f..%2fb", "/ghapi//169.254.169.254/", "/ghapi/repos/Test-Org/A/%5csecret", "/ghapi/repos/Test-Org/A/%00",
	} {
		f.request(t, "GET", path, 400)
	}
	f.request(t, "GET", "/not-a-route", 404)
	if calls.Load() != 0 {
		t.Fatal("forbidden request reached GitHub")
	}
	for _, path := range []string{"/ghapi/repos/TeSt-OrG/anything", "/ghapi/rate_limit", "/ghapi/", "/TEST-ORG/test/releases/download/V1/a", "/org/PROJ-a/releases/download/t/c%20d"} {
		if body, _ := f.request(t, "GET", path, 200); body != "public" {
			t.Fatal(path, body)
		}
	}
}

func TestRejectUnsafeDestinations(t *testing.T) {
	p := &Proxy{cfg: testConfig(t)}
	for _, raw := range []string{
		"http://github.com/Test-Org/x", "https://github.com:8443/Test-Org/x", "https://github.com.evil.test/Test-Org/x", "https://user@api.github.com/", "https://api.github.com/repos/other/x", "https://github.com/other/x", "https://localhost/x", "https://127.0.0.1/", "https://example.githubusercontent.com/a", "https://api.github.com/repos/Test-Org/A/%2e%2e/z", "https://api.github.com/repos/Test-Org/A/%252f",
	} {
		u, err := url.Parse(raw)
		if err != nil || p.targetAllowed(u) {
			t.Fatal(raw, err)
		}
	}
	for _, address := range []string{"127.0.0.1:443", "10.0.0.1:443", "169.254.169.254:443", "100.64.0.1:443", "[::1]:443", "[::ffff:192.168.0.1]:443", "[fd00::1]:443", "[fe80::1]:443"} {
		if checkAddress("tcp", address, nil) == nil {
			t.Error(address)
		}
	}
	if checkAddress("tcp", "140.82.113.4:443", nil) != nil {
		t.Fatal("blocked public GitHub address")
	}
}

func TestEveryHopIsCheckedAndRedacted(t *testing.T) {
	var calls atomic.Int32
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Host {
		case "api.github.com":
			if r.Header.Get("Authorization") != "Bearer client-secret" {
				t.Error("missing client credential")
			}
			http.Redirect(w, r, "https://release-assets.githubusercontent.com/ok?sig=signature-secret", 302)
		case "release-assets.githubusercontent.com":
			if r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
				t.Error("redirect leaked a credential")
			}
			http.Redirect(w, r, "https://evil.test/asset?sig=signature-secret", 307)
		default:
			t.Error("forbidden redirect executed")
		}
	})
	body, h := f.request(t, "GET", latestAPI, 502, "Authorization", "Bearer client-secret")
	if strings.Contains(body, "secret") || h.Get("Location") != "" || calls.Load() != 2 {
		t.Fatal(body, h, calls.Load())
	}
}

func TestServerTokenIsNotUsedForPrivateRepo(t *testing.T) {
	cfg := testConfig(t)
	t.Setenv(cfg.GitHub.TokenEnv, "secret")
	f := setup(t, cfg, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("unverified repo received token")
		}
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"private":true,"visibility":"private"}`)
	})
	f.request(t, "GET", latestAsset, 404)
	f.request(t, "GET", latestAPI, 404)
}

func TestMetrics(t *testing.T) {
	f := setup(t, testConfig(t), func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "broken") {
			w.WriteHeader(500)
			return
		}
		io.WriteString(w, "data")
	})
	f.request(t, "GET", asset, 200)
	f.request(t, "GET", asset, 200)
	f.request(t, "GET", asset+"broken", 500)
	body, h := f.request(t, "GET", "/metrics", 200)
	if !strings.Contains(h.Get("Content-Type"), "version=0.0.4") {
		t.Fatal(h)
	}
	for _, line := range []string{"requests_total 4", `cache_requests_total{status="HIT"} 1`, `cache_requests_total{status="MISS"} 1`, "upstream_requests_total 2", "upstream_errors_total 1", "upstream_bytes_total 4", "downstream_bytes_total 8", "active_downloads 0", "disk_cache_files 1", "disk_cache_bytes 4", "request_duration_seconds_count 3", `request_duration_seconds_bucket{le="+Inf"} 3`} {
		if !strings.Contains(body, "loliaghproxy_"+line+"\n") {
			t.Errorf("missing %s: %s", line, body)
		}
	}
}

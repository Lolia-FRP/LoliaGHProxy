package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"loliaghproxy/internal/config"
)

const (
	asset       = "/Test-Org/Example/releases/download/v1/tool.zip"
	latestAsset = "/test-org/example/releases/latest/download/tool.zip"
	latestAPI   = "/ghapi/repos/Test-Org/Example/releases/latest"
)

// Redirect validation runs on the real GitHub URL. Only the final transport
// is replaced, so tests never contact GitHub or need a production escape hatch.
type localTransport struct {
	target *url.URL
	client http.RoundTripper
}

func (tr localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.Host = req.URL.Host
	local.URL.Scheme, local.URL.Host = tr.target.Scheme, tr.target.Host
	resp, err := tr.client.RoundTrip(local)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	c := config.Defaults()
	c.Cache.Directory = t.TempDir()
	c.GitHub.TokenEnv = "LOLIAGHPROXY_TEST_TOKEN"
	c.GitHub.Whitelist = []string{"Test-Org/*"}
	t.Setenv(c.GitHub.TokenEnv, "")
	return c
}

type fixture struct {
	*Proxy
	url    string
	client *http.Client
}

func setup(t *testing.T, cfg config.Config, h http.HandlerFunc) *fixture {
	t.Helper()
	origin := httptest.NewServer(h)
	t.Cleanup(origin.Close)
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	target, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport.(*meteredTransport).base = localTransport{target, origin.Client().Transport}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 5 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &fixture{p, server.URL, client}
}

func (f *fixture) open(method, path string, fields ...string) (*http.Response, error) {
	req, err := http.NewRequest(method, f.url+path, nil)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(fields); i += 2 {
		req.Header.Set(fields[i], fields[i+1])
	}
	return f.client.Do(req)
}

func (f *fixture) request(t *testing.T, method, path string, status int, fields ...string) (string, http.Header) {
	t.Helper()
	resp, err := f.open(method, path, fields...)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("%s %s: status %d want %d, headers %v, body %q", method, path, resp.StatusCode, status, resp.Header, b)
	}
	return string(b), resp.Header
}

func assertNoSecrets(t *testing.T, dir string, values ...string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		path := dir + "/" + file.Name()
		if file.IsDir() {
			assertNoSecrets(t, path, values...)
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range values {
			if strings.Contains(string(b), value) || strings.Contains(path, value) {
				t.Fatal("secret leaked to cache")
			}
		}
	}
}

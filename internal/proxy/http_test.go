package proxy

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestHTTP2KeepAlive(t *testing.T) {
	var connects atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Host != "api.github.com" {
			t.Errorf("unexpected transport: %s %s", r.Proto, r.Host)
		}
		io.WriteString(w, "ok")
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	p, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Trust only the httptest certificate, and route this test to its listener.
	tr := p.client.Transport.(*meteredTransport).base.(*http.Transport)
	tr.TLSClientConfig = &tls.Config{RootCAs: upstream.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		connects.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	for range 2 {
		resp, err := p.fetch(t.Context(), http.MethodGet, githubAPI("/rate_limit", ""), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(body) != "ok" {
			t.Fatal(body, err)
		}
	}
	if connects.Load() != 1 {
		t.Fatal("did not reuse HTTP/2 connection")
	}
}

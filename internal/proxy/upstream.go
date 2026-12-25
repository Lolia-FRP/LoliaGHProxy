package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/proxy"
)

var errTarget = errors.New("invalid upstream target")
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// The socket control hook receives the actual resolved address, not the
// hostname. Do not perform a second resolution between validation and dial.
func checkAddress(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errTarget
	}
	if !publicIP(ap.Addr()) {
		return errTarget
	}
	return nil
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !sharedAddressSpace.Contains(ip)
}

// The configured proxy itself may be on localhost. Resolve the GitHub host
// here and send only an approved numeric IP to SOCKS, so a second DNS lookup
// cannot change the destination. net/http still verifies TLS for the hostname.
func socksDial(d proxy.ContextDialer, timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		last := errTarget
		for _, ip := range ips {
			if !publicIP(ip) {
				continue
			}
			conn, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
		}
		return nil, last
	}
}

func (p *Proxy) targetAllowed(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" || !safePath(u) {
		return false
	}
	switch strings.ToLower(u.Host) {
	case "api.github.com":
		return p.apiAllowed(u.Path)
	case "github.com", "codeload.github.com":
		parts := strings.SplitN(u.Path[1:], "/", 3)
		return len(parts) >= 2 && p.allowed(parts[0], parts[1])
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com", "github-production-release-asset-2e65be.s3.amazonaws.com":
		return true
	}
	return false
}

func (p *Proxy) githubClient() (*http.Client, error) {
	c := p.cfg.Upstream
	dialer := &net.Dialer{Timeout: c.ConnectTimeout, KeepAlive: 30 * time.Second}
	dial := dialer.DialContext
	if c.SOCKS5Proxy == nil {
		dialer.Control = checkAddress
	} else {
		d, err := proxy.FromURL(c.SOCKS5Proxy, dialer)
		if err != nil {
			return nil, errors.New("invalid SOCKS5 proxy configuration")
		}
		dial = socksDial(d.(proxy.ContextDialer), c.ConnectTimeout)
	}
	tr := &http.Transport{
		DialContext: dial, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: c.ConnectTimeout, ResponseHeaderTimeout: c.ResponseHeaderTimeout,
		IdleConnTimeout: c.IdleTimeout, MaxIdleConns: c.MaxConcurrent * 2,
		MaxIdleConnsPerHost: c.MaxConcurrent, MaxConnsPerHost: c.MaxConcurrent,
		DisableCompression: true,
	}
	return &http.Client{
		Transport: &meteredTransport{base: tr, metrics: &p.metrics},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !p.targetAllowed(req.URL) {
				return errTarget
			}
			// Neither a credential nor a previous signed URL belongs on a hop.
			req.Header.Del("Authorization")
			req.Header.Del("Referer")
			return nil
		},
	}, nil
}

type meteredTransport struct {
	base    http.RoundTripper
	metrics *metrics
}

func (t *meteredTransport) CloseIdleConnections() {
	if tr, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		tr.CloseIdleConnections()
	}
}

func (t *meteredTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.metrics.upstream.Add(1)
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode >= 400 {
		t.metrics.errors.Add(1)
	}
	if err == nil {
		resp.Body = &meteredBody{ReadCloser: resp.Body, metrics: t.metrics}
	}
	return resp, err
}

type meteredBody struct {
	io.ReadCloser
	metrics *metrics
}

func (b *meteredBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	b.metrics.in.Add(uint64(n))
	if err != nil && err != io.EOF {
		b.metrics.errors.Add(1)
	}
	return n, err
}

type upstreamBody struct {
	io.ReadCloser
	timer   *time.Timer
	idle    time.Duration
	release func()
}

func (b *upstreamBody) Read(buf []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(buf)
	b.timer.Stop()
	return n, err
}

func (b *upstreamBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.release()
	return err
}

// A concurrency slot covers all redirects and the entire response body.
// Never log or return client.Do errors to the caller: they can contain URLs.
func (p *Proxy) fetch(ctx context.Context, method string, u *url.URL, headers http.Header) (*http.Response, error) {
	if !p.targetAllowed(u) {
		return nil, errTarget
	}
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(ctx)
	release := func() { cancel(); <-p.slots }
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		release()
		return nil, errTarget
	}
	for k, vv := range headers {
		req.Header[k] = vv
	}
	req.Header.Set("User-Agent", "LoliaGHProxy")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := p.client.Do(req)
	if err != nil {
		release()
		return nil, err
	}
	idle := p.cfg.Upstream.IdleTimeout
	timer := time.AfterFunc(idle, cancel)
	timer.Stop()
	resp.Body = &upstreamBody{ReadCloser: resp.Body, timer: timer, idle: idle, release: release}
	return resp, nil
}

func githubAPI(path, query string) *url.URL {
	return &url.URL{Scheme: "https", Host: "api.github.com", Path: path, RawQuery: query}
}

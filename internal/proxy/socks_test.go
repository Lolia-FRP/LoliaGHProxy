package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// Accept SOCKS5 over loopback, verify the wire destination, and tunnel TLS
// only to the test origin. Neither DNS nor the public Internet is needed.
func acceptSOCKS(ln net.Listener, origin string, auth bool) error {
	c, err := ln.Accept()
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	expect := func(want []byte) error {
		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			return errors.New("unexpected SOCKS5 handshake or target")
		}
		return nil
	}
	if auth {
		if err := expect([]byte{5, 2, 0, 2}); err != nil {
			return err
		}
		if _, err := c.Write([]byte{5, 2}); err != nil {
			return err
		}
		if err := expect([]byte("\x01\x04user\x04p@ss")); err != nil {
			return err
		}
		if _, err := c.Write([]byte{1, 0}); err != nil {
			return err
		}
	} else {
		if err := expect([]byte{5, 1, 0}); err != nil {
			return err
		}
		if _, err := c.Write([]byte{5, 0}); err != nil {
			return err
		}
	}
	if err := expect([]byte{5, 1, 0, 1, 140, 82, 113, 4, 1, 187}); err != nil {
		return err
	}
	if origin == "" {
		_, err := c.Write([]byte{5, 2, 0, 1, 0, 0, 0, 0, 0, 0})
		return err
	}
	up, err := net.DialTimeout("tcp", origin, time.Second)
	if err != nil {
		return err
	}
	defer up.Close()
	if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return err
	}
	go io.Copy(up, c)
	_, err = io.Copy(c, up)
	return err
}

func TestSOCKS5Outbound(t *testing.T) {
	for _, auth := range []bool{false, true} {
		t.Run(fmt.Sprintf("auth=%t", auth), func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Connection", "close")
				if r.Header.Get("Proxy-Authorization") != "" {
					t.Error("SOCKS credentials reached origin")
				}
				switch r.Host {
				case "api.github.com":
					http.Redirect(w, r, "https://release-assets.githubusercontent.com/asset", http.StatusFound)
				case "release-assets.githubusercontent.com":
					if r.Header.Get("Authorization") != "" {
						t.Error("redirect leaked credentials")
					}
					io.WriteString(w, "through proxy")
				default:
					t.Errorf("unexpected host %q", r.Host)
				}
			}))
			defer origin.Close()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			cfg := testConfig(t)
			u := &url.URL{Scheme: "socks5", Host: ln.Addr().String()}
			if auth {
				u.User = url.UserPassword("user", "p@ss")
			}
			cfg.Upstream.SOCKS5Proxy = u
			cfg.Upstream.ConnectTimeout = 2 * time.Second
			p, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			tr := p.client.Transport.(*meteredTransport).base.(*http.Transport)
			dial := tr.DialContext
			for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "10.1.2.3:443", "169.254.169.254:443"} {
				if _, err := dial(t.Context(), "tcp", addr); !errors.Is(err, errTarget) {
					t.Fatalf("unsafe address %s: %v", addr, err)
				}
			}
			// Substitute only the DNS result and test certificate. The request,
			// redirects, configured SOCKS5 dialer and TLS handshake are real.
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dial(ctx, network, "140.82.113.4:443")
			}
			tr.TLSClientConfig = &tls.Config{RootCAs: origin.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com"}
			result := make(chan error, 1)
			go func() {
				for range 2 {
					if err := acceptSOCKS(ln, origin.Listener.Addr().String(), auth); err != nil {
						result <- err
						return
					}
				}
				result <- acceptSOCKS(ln, "", auth)
			}()
			for _, code := range []int{200, 502} {
				w := httptest.NewRecorder()
				req := httptest.NewRequest("GET", latestAPI, nil)
				req.Header.Set("Authorization", "Bearer client")
				p.ServeHTTP(w, req)
				if w.Code != code || code == 200 && w.Body.String() != "through proxy" {
					t.Fatalf("got %d %q, want %d", w.Code, w.Body.String(), code)
				}
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing SOCKS5 connections")
			}
		})
	}
}

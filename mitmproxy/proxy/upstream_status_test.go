package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

const (
	upstreamUser   = "upstream-user"
	upstreamSecret = "upstream-secret"
	directTarget   = "127.0.0.1:7"
	interceptHost  = "127.0.0.1:9"
)

type upstreamCase struct {
	status     int
	retryAfter string
	closed     bool
}

type upstreamState struct {
	mu   sync.Mutex
	cur  upstreamCase
	errs chan error
}

func (s *upstreamState) set(c upstreamCase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = c
}

func (s *upstreamState) get() upstreamCase {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

type dialErrorAddon struct {
	BaseAddon
	errs chan error
}

func (a *dialErrorAddon) HTTPConnectError(f *Flow, err error) {
	if f.Error == err {
		a.errs <- err
	}
}

func (a *dialErrorAddon) RequestError(f *Flow, err error) {
	if f.Error == err {
		a.errs <- err
	}
}

func closedAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startStatusProxy(t *testing.T, state *upstreamState, opts *Options, configure func(*Proxy)) string {
	t.Helper()
	opts.Addr = "127.0.0.1:0"
	opts.CaRootPath = t.TempDir()
	p, err := NewProxy(opts)
	if err != nil {
		t.Fatal(err)
	}
	p.AddAddon(&dialErrorAddon{errs: state.errs})
	p.SetShouldInterceptRule(func(req *http.Request) bool { return req.Host != directTarget })
	if configure != nil {
		configure(p)
	}
	addr, _, err := p.StartAsync()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return addr.String()
}

func proxyRoundTrip(t *testing.T, proxyAddr, method string) *http.Response {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	var req *http.Request
	switch method {
	case "connect-dial-first", "connect-direct":
		host := interceptHost
		if method == "connect-direct" {
			host = directTarget
		}
		req = &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: host}, Host: host, Header: http.Header{}}
		err = req.Write(conn)
	default:
		req, _ = http.NewRequest(http.MethodGet, "http://"+interceptHost+"/", nil)
		err = req.WriteProxy(conn)
	}
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type upstreamStatusError struct {
	code       int
	retryAfter string
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("proxy CONNECT failed: %d %s", e.code, http.StatusText(e.code))
}

func (e *upstreamStatusError) ProxyStatusCode() int { return e.code }

func (e *upstreamStatusError) ProxyRetryAfter() string { return e.retryAfter }

func TestUpstreamProxyStatusIsForwarded(t *testing.T) {
	cases := []struct {
		name       string
		upstream   upstreamCase
		want       int
		wantHTTP   int
		retryAfter string
	}{
		{name: "429-with-seconds", upstream: upstreamCase{status: 429, retryAfter: "7"}, want: 429, retryAfter: "7"},
		{name: "429-with-zero", upstream: upstreamCase{status: 429, retryAfter: "0"}, want: 429, retryAfter: "0"},
		{name: "429-with-http-date", upstream: upstreamCase{status: 429, retryAfter: "Wed, 21 Oct 2015 07:28:00 GMT"}, want: 429, retryAfter: "Wed, 21 Oct 2015 07:28:00 GMT"},
		{name: "429-with-invalid-retry-after", upstream: upstreamCase{status: 429, retryAfter: "soon"}, want: 429},
		{name: "429-without-retry-after", upstream: upstreamCase{status: 429}, want: 429},
		{name: "403", upstream: upstreamCase{status: 403, retryAfter: "7"}, want: 403},
		{name: "503", upstream: upstreamCase{status: 503, retryAfter: "7"}, want: 502},
		{name: "504", upstream: upstreamCase{status: 504}, want: 502},
		{name: "407", upstream: upstreamCase{status: 407}, want: 502, wantHTTP: 407},
		{name: "connection-refused", upstream: upstreamCase{closed: true}, want: 502},
	}
	sources := []struct {
		name  string
		start func(t *testing.T, state *upstreamState) string
	}{
		{
			name: "upstream-url",
			start: func(t *testing.T, state *upstreamState) string {
				mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					c := state.get()
					if c.retryAfter != "" {
						w.Header().Set("Retry-After", c.retryAfter)
					}
					w.WriteHeader(c.status)
				}))
				t.Cleanup(mock.Close)
				mockAddr := mock.Listener.Addr().String()
				refused := closedAddr(t)
				return startStatusProxy(t, state, &Options{}, func(p *Proxy) {
					p.SetUpstreamProxy(func(*http.Request) (*url.URL, error) {
						host := mockAddr
						if state.get().closed {
							host = refused
						}
						return &url.URL{Scheme: "http", Host: host, User: url.UserPassword(upstreamUser, upstreamSecret)}, nil
					})
				})
			},
		},
		{
			name: "custom-dialer",
			start: func(t *testing.T, state *upstreamState) string {
				refused := closedAddr(t)
				return startStatusProxy(t, state, &Options{Dialer: func(ctx context.Context, network, address string) (net.Conn, error) {
					c := state.get()
					if c.closed {
						return (&net.Dialer{}).DialContext(ctx, network, refused)
					}
					return nil, fmt.Errorf("dial %s: %w", address, &upstreamStatusError{code: c.status, retryAfter: c.retryAfter})
				}}, nil)
			},
		},
	}
	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			state := &upstreamState{errs: make(chan error, 1)}
			proxyAddr := src.start(t, state)
			for _, tc := range cases {
				for _, method := range []string{"connect-dial-first", "connect-direct", "http"} {
					t.Run(tc.name+"/"+method, func(t *testing.T) {
						state.set(tc.upstream)
						resp := proxyRoundTrip(t, proxyAddr, method)
						body, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						if err != nil {
							t.Fatal(err)
						}
						select {
						case err := <-state.errs:
							if err == nil {
								t.Fatal("dial error callback received nil")
							}
						default:
							t.Fatal("dial error callback did not run before the response")
						}
						want := tc.want
						if method == "http" && tc.wantHTTP != 0 {
							want = tc.wantHTTP
						}
						if resp.StatusCode != want {
							t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, want, body)
						}
						proxyErr := resp.Header.Get("X-Proxy-Error")
						switch want {
						case 429:
							if proxyErr != "upstream proxy rate limited" || string(body) != "upstream proxy rate limited (429)\n" {
								t.Fatalf("X-Proxy-Error = %q, body = %q", proxyErr, body)
							}
							if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
								t.Fatalf("Content-Type = %q", got)
							}
							if got := resp.Header.Get("Retry-After"); got != tc.retryAfter {
								t.Fatalf("Retry-After = %q, want %q", got, tc.retryAfter)
							}
						case 403:
							const refused = "upstream proxy refused the tunnel (403), not a response from the target"
							if proxyErr != refused || string(body) != refused+"\n" {
								t.Fatalf("X-Proxy-Error = %q, body = %q", proxyErr, body)
							}
							if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
								t.Fatalf("Content-Type = %q", got)
							}
							if got := resp.Header.Get("Retry-After"); got != "" {
								t.Fatalf("Retry-After = %q, want none", got)
							}
						case 502:
							if proxyErr != "" || len(body) != 0 || resp.Header.Get("Retry-After") != "" {
								t.Fatalf("502 changed: X-Proxy-Error = %q, Retry-After = %q, body = %q", proxyErr, resp.Header.Get("Retry-After"), body)
							}
						}
					})
				}
			}
		})
	}
}

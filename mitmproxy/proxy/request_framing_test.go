package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type requestFramingAddon struct{ BaseAddon }

func (*requestFramingAddon) Requestheaders(f *Flow) { f.Stream = true }

func (*requestFramingAddon) StreamRequestModifier(_ *Flow, in io.Reader) io.Reader {
	// A transparent capture reader hides net/http's recognized reader types.
	return struct{ io.Reader }{in}
}

func TestStreamRequestPreservesFraming(t *testing.T) {
	for _, https := range []bool{false, true} {
		name := "http"
		if https {
			name = "https"
		}
		t.Run(name, func(t *testing.T) {
			type observed struct {
				length  int64
				chunked bool
				body    string
			}
			requests := make(chan observed, 1)
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				requests <- observed{r.ContentLength, len(r.TransferEncoding) != 0, string(body)}
				_, _ = io.WriteString(w, "ok")
			})
			var target *httptest.Server
			if https {
				target = httptest.NewTLSServer(handler)
			} else {
				target = httptest.NewServer(handler)
			}
			defer target.Close()
			p, err := NewProxy(&Options{Addr: "127.0.0.1:0", CaRootPath: t.TempDir(), SslInsecure: true})
			if err != nil {
				t.Fatal(err)
			}
			p.AddAddon(&requestFramingAddon{})
			addr, _, err := p.StartAsync()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Shutdown(context.Background()) }()
			proxyURL, _ := url.Parse("http://" + addr.String())
			pool := x509.NewCertPool()
			ca := p.GetCertificate()
			pool.AddCert(&ca)
			transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: pool}}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			for _, tc := range []struct {
				name, method, body string
				unknown            bool
			}{
				{name: "json", method: "POST", body: `{"message":"中文"}`},
				{name: "empty-post", method: "POST"},
				{name: "bodyless-get", method: "GET"},
				{name: "unknown-stream", method: "POST", body: "streamed body", unknown: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var body io.Reader = strings.NewReader(tc.body)
					wantLength := int64(len(tc.body))
					if tc.unknown {
						body = struct{ io.Reader }{body}
						wantLength = -1
					}
					req, err := http.NewRequest(tc.method, target.URL, body)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != 200 {
						t.Fatalf("status = %d", resp.StatusCode)
					}
					got := <-requests
					if got.length != wantLength || got.chunked != tc.unknown || got.body != tc.body {
						t.Fatalf("forwarded length=%d chunked=%v body=%q; want length=%d chunked=%v body=%q", got.length, got.chunked, got.body, wantLength, tc.unknown, tc.body)
					}
				})
			}
		})
	}
}

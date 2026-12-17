package proxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	log "github.com/sirupsen/logrus"
)

var normalErrMsgs []string = []string{
	"read: connection reset by peer",
	"write: broken pipe",
	"i/o timeout",
	"net/http: TLS handshake timeout",
	"io: read/write on closed pipe",
	"connect: connection refused",
	"connect: connection reset by peer",
	"use of closed network connection",
}

func logErr(log *log.Entry, err error) (loged bool) {
	msg := err.Error()

	for _, str := range normalErrMsgs {
		if strings.Contains(msg, str) {
			log.Debug(err)
			return
		}
	}

	log.Error(err)
	loged = true
	return
}

func transfer(log *log.Entry, server, client io.ReadWriteCloser) {
	done := make(chan struct{})
	defer close(done)

	errChan := make(chan error)
	go func() {
		_, err := io.Copy(server, client)
		log.Debugln("client copy end", err)
		client.Close()
		select {
		case <-done:
			return
		case errChan <- err:
			return
		}
	}()
	go func() {
		_, err := io.Copy(client, server)
		log.Debugln("server copy end", err)
		server.Close()

		if clientConn, ok := client.(*wrapClientConn); ok {
			err := clientConn.Conn.(*net.TCPConn).CloseRead()
			log.Debugln("clientConn.Conn.(*net.TCPConn).CloseRead()", err)
		}

		select {
		case <-done:
			return
		case errChan <- err:
			return
		}
	}()

	for i := 0; i < 2; i++ {
		if err := <-errChan; err != nil {
			logErr(log, err)
			return
		}
	}
}

func httpError(w http.ResponseWriter, error string, code int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Proxy-Authenticate", `Basic realm="proxy"`)
	w.WriteHeader(code)
	fmt.Fprintln(w, error)
}

// upstreamProxyStatus returns the status an upstream proxy returned to a
// failed CONNECT, taken from any error in the chain that exposes
// ProxyStatusCode (and optionally ProxyRetryAfter), such as
// helper.ProxyConnectError. It returns 0 when err carries no status.
func upstreamProxyStatus(err error) (code int, retryAfter string) {
	var statusErr interface{ ProxyStatusCode() int }
	if !errors.As(err, &statusErr) {
		return 0, ""
	}
	if r, ok := statusErr.(interface{ ProxyRetryAfter() string }); ok {
		retryAfter = r.ProxyRetryAfter()
	}
	return statusErr.ProxyStatusCode(), retryAfter
}

// validRetryAfter reports whether v is a Retry-After value as defined by
// RFC 9110: a non-negative integer number of seconds or an HTTP-date.
func validRetryAfter(v string) bool {
	if v == "" {
		return false
	}
	if strings.Trim(v, "0123456789") == "" {
		return true
	}
	_, err := http.ParseTime(v)
	return err == nil
}

const (
	upstreamRateLimitedMessage   = "upstream proxy rate limited"
	upstreamTunnelRefusedMessage = "upstream proxy refused the tunnel (403), not a response from the target"
)

// writeUpstreamDialError answers a request whose upstream dial failed. A 429
// from the upstream proxy is passed through, with its Retry-After when valid,
// so clients can back off. A 403 from the upstream proxy is passed through and
// labelled as the proxy refusing the tunnel, so clients do not mistake it for
// a response from the target. Everything else is an empty 502.
func writeUpstreamDialError(w http.ResponseWriter, err error) {
	code, retryAfter := upstreamProxyStatus(err)
	var proxyError, body string
	switch code {
	case http.StatusTooManyRequests:
		proxyError = upstreamRateLimitedMessage
		body = fmt.Sprintf("%s (%d)", upstreamRateLimitedMessage, code)
		if validRetryAfter(retryAfter) {
			w.Header().Set("Retry-After", retryAfter)
		}
	case http.StatusForbidden:
		proxyError = upstreamTunnelRefusedMessage
		body = upstreamTunnelRefusedMessage
	default:
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Proxy-Error", proxyError)
	w.WriteHeader(code)
	fmt.Fprintln(w, body)
}

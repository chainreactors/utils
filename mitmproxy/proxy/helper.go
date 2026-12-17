package proxy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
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

var proxyConnectFailedStatus = regexp.MustCompile(`(?i)proxy CONNECT failed: (\d{3})`)

// upstreamProxyStatus extracts the status an upstream proxy returned to a
// failed CONNECT, either from a typed error (helper.ProxyConnectError or any
// error exposing ProxyStatusCode) or from the "proxy CONNECT failed: NNN"
// message used by custom dialers. It returns 0 when err carries no status.
func upstreamProxyStatus(err error) (code int, retryAfter string) {
	var statusErr interface{ ProxyStatusCode() int }
	if errors.As(err, &statusErr) {
		if r, ok := statusErr.(interface{ ProxyRetryAfter() string }); ok {
			retryAfter = r.ProxyRetryAfter()
		}
		return statusErr.ProxyStatusCode(), retryAfter
	}
	if m := proxyConnectFailedStatus.FindStringSubmatch(err.Error()); m != nil {
		code, _ = strconv.Atoi(m[1])
	}
	return code, ""
}

var upstreamStatusMessages = map[int]string{
	http.StatusTooManyRequests:    "upstream proxy rate limited",
	http.StatusServiceUnavailable: "upstream proxy unavailable",
	http.StatusGatewayTimeout:     "upstream proxy timed out",
}

// writeUpstreamDialError answers a request whose upstream dial failed. Rate
// limiting and temporary unavailability reported by the upstream proxy are
// passed through so clients can back off and retry; everything else is 502.
func writeUpstreamDialError(w http.ResponseWriter, err error) {
	code, retryAfter := upstreamProxyStatus(err)
	msg, ok := upstreamStatusMessages[code]
	if !ok {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Proxy-Error", msg)
	if code == http.StatusTooManyRequests {
		if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err != nil || seconds <= 0 {
			retryAfter = "1"
		} else {
			retryAfter = strconv.Itoa(seconds)
		}
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(code)
	fmt.Fprintf(w, "%s (%d)\n", msg, code)
}

package aperture

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// h2cUpgradeHeaders are the headers of an HTTP/1.1 request that asks to
// upgrade to h2c. The settings are SETTINGS_MAX_CONCURRENT_STREAMS = 100.
const h2cUpgradeHeaders = "Host: aperture\r\n" +
	"Connection: Upgrade, HTTP2-Settings\r\n" +
	"Upgrade: h2c\r\n" +
	"HTTP2-Settings: AAMAAABk\r\n"

// startH2CHandler serves handler the way aperture serves plaintext
// connections, and returns a connection to it.
func startH2CHandler(t *testing.T, handler http.HandlerFunc) net.Conn {
	cfg := NewConfig()
	cfg.WriteTimeout = 0

	server := httptest.NewServer(newH2CHandler(handler, cfg))
	t.Cleanup(server.Close)

	conn, err := net.Dial(
		"tcp", strings.TrimPrefix(server.URL, "http://"),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	return conn
}

// TestH2CUpgradeWithBodyIsNotBuffered checks that a request that asks to
// upgrade to h2c and has a body reaches the handler before its body has
// arrived, and is served over HTTP/1. The h2c handler would read the whole
// body into memory first.
func TestH2CUpgradeWithBodyIsNotBuffered(t *testing.T) {
	const (
		bodySize  = 1 << 20
		firstPart = 1024
	)

	// chunk encodes n bytes as one chunk of a chunked body.
	chunk := func(n int) string {
		return fmt.Sprintf("%x\r\n%s\r\n", n, strings.Repeat("a", n))
	}

	tests := []struct {
		name    string
		headers string
		first   string
		rest    string
	}{{
		name:    "content length",
		headers: fmt.Sprintf("Content-Length: %d\r\n", bodySize),
		first:   strings.Repeat("a", firstPart),
		rest:    strings.Repeat("a", bodySize-firstPart),
	}, {
		name:    "chunked",
		headers: "Transfer-Encoding: chunked\r\n",
		first:   chunk(firstPart),
		rest:    chunk(bodySize-firstPart) + "0\r\n\r\n",
	}, {
		// The transfer encoding wins over the length.
		name: "zero content length and chunked",
		headers: "Content-Length: 0\r\n" +
			"Transfer-Encoding: chunked\r\n",
		first: chunk(firstPart),
		rest:  chunk(bodySize-firstPart) + "0\r\n\r\n",
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			type seen struct {
				hijackable bool
				upgrade    string
				read       int64
			}
			called := make(chan struct{})
			result := make(chan seen, 1)
			conn := startH2CHandler(t, func(w http.ResponseWriter,
				r *http.Request) {

				close(called)

				n, _ := io.Copy(io.Discard, r.Body)
				_, hijackable := w.(http.Hijacker)
				result <- seen{
					hijackable: hijackable,
					upgrade:    r.Header.Get("Upgrade"),
					read:       n,
				}
				w.WriteHeader(http.StatusOK)
			})

			_, err := conn.Write([]byte("POST / HTTP/1.1\r\n" +
				h2cUpgradeHeaders + test.headers + "\r\n" +
				test.first))
			require.NoError(t, err)

			// Most of the body is still held back.
			select {
			case <-called:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler was not called before " +
					"the body arrived")
			}

			_, err = conn.Write([]byte(test.rest))
			require.NoError(t, err)

			var got seen
			select {
			case got = <-result:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler did not read the body")
			}
			require.True(t, got.hijackable)
			require.Empty(t, got.upgrade)
			require.EqualValues(t, bodySize, got.read)

			resp, err := http.ReadResponse(
				bufio.NewReader(conn), nil,
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, 1, resp.ProtoMajor)
		})
	}
}

// TestH2CUpgradeWithoutBodyUpgrades checks that a request without a body
// still upgrades to h2c and is served over HTTP/2. The upgraded request keeps
// its HTTP/1.1 Proto, so the response writer tells: only the HTTP/1 server's
// writer can be hijacked.
func TestH2CUpgradeWithoutBodyUpgrades(t *testing.T) {
	hijackable := make(chan bool, 1)
	conn := startH2CHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, ok := w.(http.Hijacker)
		hijackable <- ok
	})

	_, err := conn.Write([]byte(
		"GET / HTTP/1.1\r\n" + h2cUpgradeHeaders + "\r\n",
	))
	require.NoError(t, err)

	status, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 101 Switching Protocols\r\n", status)

	// The HTTP/2 server serves the upgraded request as stream 1.
	select {
	case ok := <-hijackable:
		require.False(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("the upgraded request was not served")
	}
}

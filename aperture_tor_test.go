package aperture

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/netutil"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// localHost is the Host the test requests name, the one a local browser
// sends.
const localHost = "localhost"

// TestDirectLoopbackRefusesTor asserts that a request marked by
// netutil.MarkTorRequests never counts as direct loopback, while the same
// request unmarked still does.
func TestDirectLoopbackRefusesTor(t *testing.T) {
	t.Parallel()

	var local []bool
	h := netutil.MarkTorRequests(http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) {
			local = append(local, directLoopback(r))
		},
	))

	for _, peer := range []string{"127.0.0.1:5000", "[::1]:5000"} {
		r := newGuardRequest("/", peer, nil)
		r.Host = localHost
		require.True(t, directLoopback(r), peer)

		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	require.Equal(t, []bool{false, false}, local)
}

// startTorTestListeners builds the real main proxy handler, with the
// dashboard and a backend service at /backend mounted, and serves it the way
// aperture serves its main plaintext listener and its Tor listener. Both
// listen on loopback. It returns the URLs of the main and the Tor listener.
func startTorTestListeners(t *testing.T) (string, string) {
	backend := httptest.NewServer(textHandler("backend"))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	root := t.TempDir()
	err = os.WriteFile(
		filepath.Join(root, "index.html"), []byte("landing"), 0o600,
	)
	require.NoError(t, err)

	cfg := NewConfig()
	cfg.ServeStatic = true
	cfg.StaticRoot = root
	cfg.WriteTimeout = 0

	services := []*proxy.Service{{
		Name:       "backend",
		Address:    backendURL.Host,
		Protocol:   "http",
		HostRegexp: ".*",
		PathRegexp: "^/backend$",
		Auth:       "off",
	}}

	prio, fall, dedicated := dashboardMounts(
		textHandler("admin-api"), textHandler("dashboard"), false,
		false,
	)
	require.Nil(t, dedicated)

	prxy, cleanup, err := createProxy(
		cfg, services, nil, nil, nil, nil, nil, nil, nil, prio, fall,
	)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	handler := http.HandlerFunc(prxy.ServeHTTP)
	mainSrv := httptest.NewServer(newH2CHandler(handler, cfg))
	t.Cleanup(mainSrv.Close)
	torSrv := httptest.NewServer(newTorServer(cfg, handler).Handler)
	t.Cleanup(torSrv.Close)

	return mainSrv.URL, torSrv.URL
}

// TestTorListenerKeepsDashboardLocal asserts that the dashboard and its API
// proxy answer only on the main listener, while the backend answers on both,
// over HTTP/1 and h2c.
func TestTorListenerKeepsDashboardLocal(t *testing.T) {
	t.Parallel()

	mainURL, torURL := startTorTestListeners(t)

	h1 := &http.Transport{}
	t.Cleanup(h1.CloseIdleConnections)

	h2c := &http.Transport{Protocols: new(http.Protocols)}
	h2c.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(h2c.CloseIdleConnections)

	get := func(rt http.RoundTripper, base, path string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.Host = localHost

		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		return resp.StatusCode, string(body)
	}

	for name, rt := range map[string]http.RoundTripper{
		"http/1": h1, "h2c": h2c,
	} {
		// A direct local request on the main listener reaches the
		// dashboard and its API proxy.
		_, body := get(rt, mainURL, "/")
		require.Equal(t, "dashboard", body, name)
		_, body = get(rt, mainURL, dashboardProxyPrefix+"stats")
		require.Equal(t, "admin-api", body, name)

		// The same requests over the Tor listener fall through to
		// the static file server, as for any remote client.
		code, body := get(rt, torURL, "/")
		require.Equal(t, http.StatusOK, code, name)
		require.Contains(t, body, "landing", name)

		code, body = get(rt, torURL, dashboardProxyPrefix+"stats")
		require.Equal(t, http.StatusNotFound, code, name)
		require.NotContains(t, body, "admin-api", name)

		// Backend traffic is served on both listeners.
		for _, base := range []string{mainURL, torURL} {
			code, body := get(rt, base, "/backend")
			require.Equal(t, http.StatusOK, code, name)
			require.Equal(t, "backend", body, name)
		}
	}
}

// TestTorListenerH2CUpgradeKeepsDashboardLocal upgrades an HTTP/1.1 request
// to h2c and sends a second request as a new stream on the upgraded
// connection. On the main listener both reach the dashboard, on the Tor
// listener neither does.
func TestTorListenerH2CUpgradeKeepsDashboardLocal(t *testing.T) {
	t.Parallel()

	mainURL, torURL := startTorTestListeners(t)

	resps := h2cUpgradeGet(t, mainURL, "/", dashboardProxyPrefix+"stats")
	require.Equal(t, []h2cResponse{
		{status: "200", body: "dashboard"},
		{status: "200", body: "admin-api"},
	}, resps)

	resps = h2cUpgradeGet(t, torURL, "/", dashboardProxyPrefix+"stats")
	require.Equal(t, "200", resps[0].status)
	require.Contains(t, resps[0].body, "landing")
	require.Equal(t, "404", resps[1].status)
	require.NotContains(t, resps[1].body, "admin-api")
}

// h2cResponse is one response read off an h2c connection.
type h2cResponse struct {
	status string
	body   string
}

// h2cUpgradeGet sends a GET for first as an HTTP/1.1 request that upgrades to
// h2c, then a GET for second as stream 3 on the upgraded connection, and
// returns both responses. A reset stream fails the test.
func h2cUpgradeGet(t *testing.T, base, first, second string) []h2cResponse {
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err = conn.Write([]byte("GET " + first + " HTTP/1.1\r\n" +
		"Host: " + localHost + "\r\n" +
		"Connection: Upgrade, HTTP2-Settings\r\n" +
		"Upgrade: h2c\r\n" +
		"HTTP2-Settings: AAMAAABk\r\n\r\n"))
	require.NoError(t, err)

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 101 Switching Protocols\r\n", status)
	for {
		line, err := br.ReadString('\n')
		require.NoError(t, err)
		if line == "\r\n" {
			break
		}
	}

	_, err = conn.Write([]byte(http2.ClientPreface))
	require.NoError(t, err)
	fr := http2.NewFramer(conn, br)
	require.NoError(t, fr.WriteSettings())

	var hbuf bytes.Buffer
	enc := hpack.NewEncoder(&hbuf)
	for _, f := range []hpack.HeaderField{
		{Name: ":method", Value: http.MethodGet},
		{Name: ":scheme", Value: "http"},
		{Name: ":authority", Value: localHost},
		{Name: ":path", Value: second},
	} {
		require.NoError(t, enc.WriteField(f))
	}
	require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{
		StreamID:      3,
		BlockFragment: hbuf.Bytes(),
		EndStream:     true,
		EndHeaders:    true,
	}))

	// The upgraded request is stream 1.
	bodies := map[uint32]*bytes.Buffer{1: {}, 3: {}}
	statuses := map[uint32]string{}
	done := map[uint32]bool{}
	dec := hpack.NewDecoder(4096, nil)
	for len(done) < 2 {
		f, err := fr.ReadFrame()
		require.NoError(t, err)

		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				require.NoError(t, fr.WriteSettingsAck())
			}

		case *http2.DataFrame:
			bodies[f.StreamID].Write(f.Data())
			if f.StreamEnded() {
				done[f.StreamID] = true
			}

		case *http2.HeadersFrame:
			require.True(t, f.HeadersEnded(), "headers split "+
				"across frames")
			fields, err := dec.DecodeFull(f.HeaderBlockFragment())
			require.NoError(t, err)
			for _, field := range fields {
				if field.Name == ":status" {
					statuses[f.StreamID] = field.Value
				}
			}
			if f.StreamEnded() {
				done[f.StreamID] = true
			}

		case *http2.RSTStreamFrame:
			t.Fatalf("stream %d reset: %v", f.StreamID, f.ErrCode)

		case *http2.GoAwayFrame:
			t.Fatalf("goaway: %v", f.ErrCode)
		}
	}

	return []h2cResponse{
		{status: statuses[1], body: bodies[1].String()},
		{status: statuses[3], body: bodies[3].String()},
	}
}

// TestTorListenerIgnoresForwardedFor serves a service with one free request
// per client on the Tor listener, with 127.0.0.1 listed as a trusted proxy as
// for a reverse proxy on the same host. Every request on the Tor listener is
// one client, whatever X-Forwarded-For it sends.
func TestTorListenerIgnoresForwardedFor(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(textHandler("backend"))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	trusted, err := netutil.ParseTrustedProxies([]string{"127.0.0.1"})
	require.NoError(t, err)

	// unpaid sends five requests to a fresh proxy on the Tor listener and
	// returns how many reached the backend without payment.
	unpaid := func(forwardedFor bool) int {
		services := []*proxy.Service{{
			Name:       "freebie",
			Address:    backendURL.Host,
			Protocol:   "http",
			HostRegexp: ".*",
			Auth:       auth.Level("freebie 1"),
			Price:      1,
		}}
		p, err := proxy.New(
			auth.NewMockAuthenticator(), services, nil, nil,
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		p.SetTrustedProxies(trusted)

		cfg := NewConfig()
		cfg.WriteTimeout = 0
		srv := httptest.NewServer(
			newTorServer(cfg, http.HandlerFunc(p.ServeHTTP)).Handler,
		)
		t.Cleanup(srv.Close)

		client := srv.Client()
		ok := 0
		for i := range 5 {
			req, err := http.NewRequest(
				http.MethodGet, srv.URL+"/", nil,
			)
			require.NoError(t, err)
			if forwardedFor {
				req.Header.Set("X-Forwarded-For",
					fmt.Sprintf("198.51.%d.1", i+1))
			}

			resp, err := client.Do(req)
			require.NoError(t, err)
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				ok++
			}
		}

		return ok
	}

	require.Equal(t, 1, unpaid(false))
	require.Equal(t, 1, unpaid(true))
}

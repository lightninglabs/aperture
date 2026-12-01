package aperture

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // Serve as aperture does.
	"golang.org/x/net/http2/hpack"
)

// TestWriteTimeoutsConfig checks the defaults of the write timeouts, that
// negative values are refused, and when the HTTP/2 servers get a write byte
// timeout.
func TestWriteTimeoutsConfig(t *testing.T) {
	newCfg := func(write, stall time.Duration) *Config {
		cfg := NewConfig()
		cfg.ListenAddr = "localhost:0"
		cfg.Authenticator.Disable = true
		cfg.WriteTimeout = write
		cfg.WriteStallTimeout = stall

		return cfg
	}

	cfg := NewConfig()
	require.Equal(t, 30*time.Second, cfg.WriteTimeout)
	require.Equal(t, time.Minute, cfg.WriteStallTimeout)

	require.ErrorContains(
		t, newCfg(-time.Second, time.Minute).validate(), "writetimeout",
	)
	require.ErrorContains(
		t, newCfg(0, -time.Second).validate(), "writestalltimeout",
	)
	require.NoError(t, newCfg(0, 0).validate())

	// Only without a write timeout does the stall timeout apply.
	require.Equal(
		t, time.Minute, http2WriteByteTimeout(newCfg(0, time.Minute)),
	)
	require.Zero(t, http2WriteByteTimeout(newCfg(time.Second, time.Minute)))
	require.Zero(t, http2WriteByteTimeout(newCfg(0, 0)))
}

// TestH2CServerEndsUnreadSocket checks that the plaintext HTTP/2 server
// closes a connection whose client opened its receive windows and then
// stopped reading from its socket. The proxy's stall timeout resets the
// stream, but the reset cannot be written to such a connection.
func TestH2CServerEndsUnreadSocket(t *testing.T) {
	t.Parallel()

	const stallTimeout = 200 * time.Millisecond

	// run reports whether a handler that writes as much as it can
	// returns before the wait is over.
	run := func(t *testing.T, cfg *Config, wait time.Duration) bool {
		done := make(chan struct{})
		local := proxy.NewLocalService(
			http.HandlerFunc(func(w http.ResponseWriter,
				_ *http.Request) {

				defer close(done)

				rc := http.NewResponseController(w)
				chunk := make([]byte, 32*1024)
				for {
					_, err := w.Write(chunk)
					if err != nil || rc.Flush() != nil {
						return
					}
				}
			}),
			func(_ *http.Request) bool { return true },
		)

		p, err := proxy.New(
			auth.NewMockAuthenticator(), nil, []string{}, nil,
			local,
		)
		require.NoError(t, err)
		p.SetWriteStallTimeout(cfg.WriteStallTimeout)

		handler := http.HandlerFunc(p.ServeHTTP)
		h2cHandler := h2c.NewHandler( //nolint:staticcheck
			handler, newH2CServer(cfg),
		)
		server := httptest.NewServer(h2cHandler)
		t.Cleanup(server.Close)
		addr := strings.TrimPrefix(server.URL, "http://")

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		// Open the windows wide, ask for the body, then never read.
		_, err = conn.Write([]byte(http2.ClientPreface))
		require.NoError(t, err)
		framer := http2.NewFramer(conn, conn)
		require.NoError(t, framer.WriteSettings(http2.Setting{
			ID: http2.SettingInitialWindowSize, Val: 1 << 30,
		}))
		require.NoError(t, framer.WriteWindowUpdate(0, 1<<30))

		var block bytes.Buffer
		encoder := hpack.NewEncoder(&block)
		for _, field := range []hpack.HeaderField{
			{Name: ":method", Value: http.MethodGet},
			{Name: ":scheme", Value: "http"},
			{Name: ":authority", Value: addr},
			{Name: ":path", Value: "/"},
		} {
			require.NoError(t, encoder.WriteField(field))
		}
		require.NoError(t, framer.WriteHeaders(
			http2.HeadersFrameParam{
				StreamID:      1,
				BlockFragment: block.Bytes(),
				EndStream:     true,
				EndHeaders:    true,
			},
		))

		select {
		case <-done:
			return true
		case <-time.After(wait):
			return false
		}
	}

	cfg := NewConfig()
	cfg.WriteTimeout = 0
	cfg.WriteStallTimeout = stallTimeout
	require.True(t, run(t, cfg, 30*stallTimeout))

	// The control: with a write timeout set, the HTTP/2 server gets no
	// write byte timeout and the handler stays blocked. The proxy's
	// stall timeout is set all the same.
	cfg.WriteTimeout = time.Hour
	require.False(t, run(t, cfg, 10*stallTimeout))
}

package proxy

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/stretchr/testify/require"
)

// TestBackendTransportTLSHandshakeTimeout checks that a request to a backend
// that accepts the connection but never answers the TLS handshake fails once
// the handshake timeout has passed, instead of waiting for the system.
func TestBackendTransportTLSHandshakeTimeout(t *testing.T) {
	t.Parallel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })

	// Accept connections and never write to them.
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	transport := newBackendTransport(
		nil, time.Second, 200*time.Millisecond,
	)
	t.Cleanup(transport.CloseIdleConnections)

	// A deadline of its own, so that without the handshake timeout the
	// test fails instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, "https://"+lis.Addr().String(), nil,
	)
	require.NoError(t, err)

	start := time.Now()
	resp, err := transport.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "TLS handshake timeout")
	require.Less(t, time.Since(start), 5*time.Second)
}

// TestBackendTransportBounds checks that the transport the proxy uses for its
// backends bounds connection setup and sends HTTP/2 pings.
func TestBackendTransportBounds(t *testing.T) {
	t.Parallel()

	require.Equal(
		t, backendDialTimeout, newBackendDialer(backendDialTimeout).Timeout,
	)

	p, err := New(auth.NewMockAuthenticator(), []*Service{{
		Name:       "svc",
		Address:    "127.0.0.1:1",
		Protocol:   "https",
		Auth:       "on",
		HostRegexp: ".*",
		PathRegexp: ".*",
	}}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	fixing, ok := p.proxyBackend.Transport.(*trailerFixingTransport)
	require.True(t, ok)
	transport, ok := fixing.next.(*http.Transport)
	require.True(t, ok)

	require.NotNil(t, transport.DialContext)
	require.Equal(
		t, backendTLSHandshakeTimeout, transport.TLSHandshakeTimeout,
	)
	require.True(t, transport.ForceAttemptHTTP2)
	require.NotNil(t, transport.HTTP2)
	require.Equal(t, backendPingInterval, transport.HTTP2.SendPingTimeout)
	require.Equal(t, backendPingTimeout, transport.HTTP2.PingTimeout)
	require.Equal(
		t, backendWriteByteTimeout, transport.HTTP2.WriteByteTimeout,
	)

	// The values themselves: a gRPC server by default closes the
	// connection after a few pings less than five minutes apart, which
	// would end every quiet stream on it.
	require.Equal(t, 10*time.Second, backendDialTimeout)
	require.Equal(t, 10*time.Second, backendTLSHandshakeTimeout)
	require.Greater(t, transport.HTTP2.SendPingTimeout, 5*time.Minute)
	require.Positive(t, transport.IdleConnTimeout)
	require.Less(
		t, transport.IdleConnTimeout, transport.HTTP2.SendPingTimeout,
	)
	require.Positive(t, transport.HTTP2.PingTimeout)
	require.Positive(t, transport.HTTP2.WriteByteTimeout)
}

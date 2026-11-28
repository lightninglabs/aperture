package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/stretchr/testify/require"
)

// lockedBuffer is a log sink that is safe to read while requests are served.
type lockedBuffer struct {
	sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.Lock()
	defer b.Unlock()

	return b.buf.String()
}

// captureProxyLog redirects the proxy's log, at debug level, into a buffer for
// the duration of the test.
func captureProxyLog(t *testing.T) *lockedBuffer {
	t.Helper()

	oldLog := log
	t.Cleanup(func() { UseLogger(oldLog) })

	output := &lockedBuffer{}
	logger := btclog.NewSLogger(btclog.NewDefaultHandler(output))
	logger.SetLevel(btclog.LevelDebug)
	UseLogger(logger)

	return output
}

// newErrorLogProxy returns a proxy with a single unauthenticated service that
// forwards to the given backend address.
func newErrorLogProxy(t *testing.T, address string) *Proxy {
	t.Helper()

	p, err := New(nil, []*Service{{
		Name:       "test-service",
		HostRegexp: ".*",
		Address:    address,
		Protocol:   "http",
		Auth:       "off",
	}}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	return p
}

// TestProxyErrorLogClientCancel checks that a client that hangs up while the
// backend is still working on its request is not reported as an error. Clients
// of long-lived streams do this routinely, and an error line per hang-up hides
// real backend failures and trips log based alerts.
func TestProxyErrorLogClientCancel(t *testing.T) {
	output := captureProxyLog(t)

	// The backend holds every request open until the test ends, like a
	// streaming RPC that has nothing to send yet.
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			arrived <- struct{}{}
			<-release
		},
	))
	t.Cleanup(backend.Close)
	t.Cleanup(func() { close(release) })

	p := newErrorLogProxy(t, strings.TrimPrefix(backend.URL, "http://"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(
		http.MethodGet, "http://proxy/stream", nil,
	).WithContext(ctx)
	req.RemoteAddr = "192.0.2.10:1234"

	served := make(chan struct{})
	go func() {
		defer close(served)
		p.ServeHTTP(httptest.NewRecorder(), req)
	}()

	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("backend never received the request")
	}

	// The client goes away while the backend is still busy.
	cancel()

	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not return after the client canceled")
	}

	logged := output.String()
	require.NotContains(t, logged, "[ERR]")
	require.NotContains(t, logged, "Error proxying request to backend")
	require.Contains(t, logged, "[DBG]")
	require.Contains(t, logged, "Client canceled request /stream")
}

// TestProxyErrorLogBackendFailure checks that a backend that cannot be reached
// is still reported as an error.
func TestProxyErrorLogBackendFailure(t *testing.T) {
	output := captureProxyLog(t)

	// Take an address and close it again, so nothing listens there.
	backend := httptest.NewServer(http.NotFoundHandler())
	address := strings.TrimPrefix(backend.URL, "http://")
	backend.Close()

	p := newErrorLogProxy(t, address)

	req := httptest.NewRequest(http.MethodGet, "http://proxy/unary", nil)
	req.RemoteAddr = "192.0.2.10:1234"

	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusBadGateway, recorder.Code)

	logged := output.String()
	require.Contains(t, logged, "[ERR]")
	require.Contains(t, logged, "Error proxying request to backend")
	require.NotContains(t, logged, "Client canceled request")
}

// TestClientCanceled checks that only a canceled request context counts as the
// client going away. A deadline that expires is a timeout, and an error that
// merely says "canceled" while the client is still there comes from the proxy
// or the backend.
func TestClientCanceled(t *testing.T) {
	live := httptest.NewRequest(http.MethodGet, "http://proxy/", nil)
	require.False(t, clientCanceled(live))

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	require.True(t, clientCanceled(live.WithContext(canceledCtx)))

	expiredCtx, cancelExpired := context.WithDeadline(
		context.Background(), time.Unix(0, 0),
	)
	defer cancelExpired()
	require.False(t, clientCanceled(live.WithContext(expiredCtx)))

	// The error alone does not decide it.
	output := captureProxyLog(t)
	logProxyError(live, context.Canceled)
	require.Contains(t, output.String(), "[ERR]")
}

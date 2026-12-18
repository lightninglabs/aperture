package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // Serve as aperture does.
)

const (
	// proxyErrText is the start of every error level line for a request
	// the backend did not answer.
	proxyErrText = "Error proxying request to backend"

	// proxyCancelText is part of the debug level line for a request that
	// was canceled before the backend answered.
	proxyCancelText = "canceled before the backend answered"

	// errorLogTimeout bounds every wait in these tests.
	errorLogTimeout = 5 * time.Second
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
//
// It replaces the package's logger, which is not synchronized, so a test that
// uses it must not call t.Parallel.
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

// errorLogHarness is a proxy served by a real HTTP server, in front of a
// backend that never answers.
type errorLogHarness struct {
	// proxy is the proxy under test.
	proxy *Proxy

	// front serves the proxy to clients.
	front *httptest.Server

	// backendAddr is the address the proxy forwards to.
	backendAddr string

	// arrived receives a value for every request the backend gets.
	arrived chan struct{}

	// output is everything the proxy logged.
	output *lockedBuffer
}

// newErrorLogHarness starts a silent backend and a TLS server for the proxy
// in front of it. With http2 the server speaks HTTP/2. A non-zero writeTimeout
// is set on the server and passed to the proxy, as aperture does.
func newErrorLogHarness(t *testing.T, http2 bool,
	writeTimeout time.Duration) *errorLogHarness {

	t.Helper()

	h := &errorLogHarness{
		arrived: make(chan struct{}, 4),
		output:  captureProxyLog(t),
	}

	// The backend holds every request open until its client, the proxy,
	// gives up or the test ends, like a streaming RPC that has nothing
	// to send yet.
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			h.arrived <- struct{}{}

			select {
			case <-release:
			case <-r.Context().Done():
			}
		},
	))
	t.Cleanup(backend.Close)
	t.Cleanup(func() { close(release) })

	h.backendAddr = strings.TrimPrefix(backend.URL, "http://")
	h.proxy = newErrorLogProxy(t, h.backendAddr)
	h.proxy.SetWriteDeadlineWindow(writeTimeout)

	h.front = httptest.NewUnstartedServer(
		http.HandlerFunc(h.proxy.ServeHTTP),
	)
	h.front.EnableHTTP2 = http2
	h.front.Config.WriteTimeout = writeTimeout
	h.front.StartTLS()
	t.Cleanup(h.front.Close)

	return h
}

// get sends a request for the given path through the proxy and returns once
// it has failed, which it always does because the backend never answers.
func (h *errorLogHarness) get(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, h.front.URL+path, nil,
	)
	if err != nil {
		return err
	}

	resp, err := h.front.Client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	return errors.New("the backend answered: " + resp.Status)
}

// waitBackend waits until the backend has received a request.
func (h *errorLogHarness) waitBackend(t *testing.T) {
	t.Helper()

	select {
	case <-h.arrived:
	case <-time.After(errorLogTimeout):
		t.Fatal("backend never received the request")
	}
}

// waitLogged waits until the proxy has logged the given text.
func (h *errorLogHarness) waitLogged(t *testing.T, text string) {
	t.Helper()

	require.Eventually(t, func() bool {
		return strings.Contains(h.output.String(), text)
	}, errorLogTimeout, 10*time.Millisecond, "never logged %q, got:\n%s",
		text, h.output)
}

// TestProxyErrorLogClientCancel checks that a client that hangs up while the
// backend is still working on its request is not reported as an error, over
// HTTP/1.1 and HTTP/2. Clients of long-lived streams do this routinely, and an
// error line per hang-up hides real backend failures and trips log based
// alerts.
func TestProxyErrorLogClientCancel(t *testing.T) {
	tests := []struct {
		name  string
		http2 bool

		// writeTimeout is far longer than the test, so that a client
		// that leaves early is told apart from the timeout.
		writeTimeout time.Duration
	}{
		{name: "HTTP/1.1"},
		{name: "HTTP/2", http2: true},
		{
			name:         "HTTP/2 with write timeout",
			http2:        true,
			writeTimeout: time.Minute,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newErrorLogHarness(
				t, test.http2, test.writeTimeout,
			)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			failed := make(chan error, 1)
			go func() {
				failed <- h.get(ctx, "/stream")
			}()

			// The client goes away while the backend is busy.
			h.waitBackend(t)
			cancel()

			select {
			case err := <-failed:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(errorLogTimeout):
				t.Fatal("client request did not return")
			}

			h.waitLogged(t, proxyCancelText)

			logged := h.output.String()
			require.NotContains(t, logged, proxyErrText)
			require.Contains(
				t, logged, "[DBG]: Request to backend "+
					h.backendAddr+"/stream canceled",
			)
		})
	}
}

// TestProxyErrorLogWriteTimeout checks that a request the proxy's own server
// cut off is reported as an error. On HTTP/2 the server resets a stream whose
// write timeout passes before the backend has sent anything, and that cancels
// the request exactly as a client hanging up does. The client is still
// waiting, so the backend being too slow must not be blamed on it.
func TestProxyErrorLogWriteTimeout(t *testing.T) {
	const writeTimeout = 300 * time.Millisecond

	h := newErrorLogHarness(t, true, writeTimeout)

	// The client is patient: it sets no deadline and never cancels.
	err := h.get(context.Background(), "/slow")
	require.Error(t, err)
	require.NotErrorIs(t, err, context.Canceled)

	h.waitLogged(t, proxyErrText)

	logged := h.output.String()
	require.Contains(
		t, logged, "[ERR]: "+proxyErrText+" "+h.backendAddr+
			"/slow: no answer within the write timeout of 300ms",
	)
	require.NotContains(t, logged, proxyCancelText)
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
	require.Contains(
		t, logged, "[ERR]: "+proxyErrText+" "+address+"/unary: ",
	)
	require.NotContains(t, logged, proxyCancelText)
}

// TestLogProxyErrorStreamReset checks that the error the proxy reads from the
// body of a request whose HTTP/2 stream the client reset counts as a
// cancellation. Whether the proxy fails with that error or with the canceled
// context is a race, so the test reads the body itself. It covers both HTTP/2
// servers aperture uses, as their stream errors can be of different types.
func TestLogProxyErrorStreamReset(t *testing.T) {
	tests := []struct {
		name string
		h2c  bool
	}{
		{name: "TLS"},
		{name: "h2c", h2c: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := captureProxyLog(t)

			p := &Proxy{}
			arrived := make(chan struct{})
			bodyErr := make(chan error, 1)
			handler := http.HandlerFunc(
				func(_ http.ResponseWriter, r *http.Request) {
					close(arrived)
					_, err := io.Copy(io.Discard, r.Body)
					p.logProxyError(r, err)
					bodyErr <- err
				},
			)

			front := httptest.NewUnstartedServer(handler)
			client := &http.Client{}
			if test.h2c {
				front.Config.Handler = h2c.NewHandler( //nolint:staticcheck
					handler, &http2.Server{}, //nolint:staticcheck
				)
				front.Start()

				protocols := new(http.Protocols)
				protocols.SetUnencryptedHTTP2(true)
				client.Transport = &http.Transport{
					Protocols: protocols,
				}
			} else {
				front.EnableHTTP2 = true
				front.StartTLS()
				client = front.Client()
			}
			t.Cleanup(front.Close)
			t.Cleanup(client.CloseIdleConnections)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// The body stays open, like the one of a streaming
			// RPC.
			body, bodyWriter := io.Pipe()
			defer bodyWriter.Close()
			req, err := http.NewRequestWithContext(
				ctx, http.MethodPost, front.URL, body,
			)
			require.NoError(t, err)

			failed := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if err == nil {
					resp.Body.Close()
				}
				failed <- err
			}()

			select {
			case <-arrived:
			case <-time.After(errorLogTimeout):
				t.Fatal("request did not arrive")
			}
			cancel()

			select {
			case err := <-bodyErr:
				require.ErrorContains(t, err, "CANCEL")
				require.NotErrorIs(t, err, context.Canceled)
			case <-time.After(errorLogTimeout):
				t.Fatal("reading the body did not fail")
			}
			require.ErrorIs(t, <-failed, context.Canceled)

			logged := output.String()
			require.Contains(t, logged, proxyCancelText)
			require.NotContains(t, logged, proxyErrText)
		})
	}
}

// TestLogProxyError checks which failures of a proxied request count as a
// cancellation, and that the logged path cannot pass for another log line.
func TestLogProxyError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	expiredCtx, cancelExpired := context.WithDeadline(
		context.Background(), time.Unix(0, 0),
	)
	defer cancelExpired()

	// withStart returns the context of a request that the proxy began
	// serving the given time ago.
	withStart := func(ctx context.Context, ago time.Duration,
		http2 bool) context.Context {

		return context.WithValue(
			ctx, proxiedRequestContextKey{}, proxiedRequest{
				start: time.Now().Add(-ago),
				http2: http2,
			},
		)
	}

	const window = time.Minute
	refused := errors.New("dial tcp 127.0.0.1:1: connection refused")

	tests := []struct {
		name string
		ctx  context.Context
		err  error

		// wantErr is true if the failure must be logged as an error.
		wantErr bool

		// wantText must be part of the logged line.
		wantText string
	}{
		{
			name:     "canceled request",
			ctx:      canceledCtx,
			err:      context.Canceled,
			wantText: proxyCancelText,
		},
		{
			// Only the error says canceled, the request is still
			// wanted.
			name:    "cancel error on a live request",
			ctx:     context.Background(),
			err:     context.Canceled,
			wantErr: true,
		},
		{
			// A real backend failure that coincides with the
			// client leaving.
			name:     "backend error on a canceled request",
			ctx:      canceledCtx,
			err:      refused,
			wantErr:  true,
			wantText: "connection refused",
		},
		{
			name: "stream reset by the client",
			ctx:  canceledCtx,
			err: fmt.Errorf("read: %w", http2.StreamError{
				StreamID: 1,
				Code:     http2.ErrCodeCancel,
			}),
			wantText: proxyCancelText,
		},
		{
			// The backend reset the stream, the request is still
			// wanted.
			name: "stream reset on a live request",
			ctx:  context.Background(),
			err: http2.StreamError{
				StreamID: 1,
				Code:     http2.ErrCodeCancel,
			},
			wantErr: true,
		},
		{
			name: "other stream error on a canceled request",
			ctx:  canceledCtx,
			err: http2.StreamError{
				StreamID: 1,
				Code:     http2.ErrCodeInternal,
			},
			wantErr: true,
		},
		{
			name:    "expired deadline",
			ctx:     expiredCtx,
			err:     context.DeadlineExceeded,
			wantErr: true,
		},
		{
			name:     "HTTP/2 canceled before the write timeout",
			ctx:      withStart(canceledCtx, time.Second, true),
			err:      context.Canceled,
			wantText: proxyCancelText,
		},
		{
			name:     "HTTP/2 canceled at the write timeout",
			ctx:      withStart(canceledCtx, window, true),
			err:      context.Canceled,
			wantErr:  true,
			wantText: "no answer within the write timeout of 1m0s",
		},
		{
			// The write timeout does not cancel HTTP/1 requests,
			// so this is the client leaving late.
			name:     "HTTP/1 canceled after the write timeout",
			ctx:      withStart(canceledCtx, 2*window, false),
			err:      context.Canceled,
			wantText: proxyCancelText,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := captureProxyLog(t)

			p := &Proxy{writeDeadlineWindow: window}
			req := httptest.NewRequest(
				http.MethodGet, "http://backend/a%20b", nil,
			).WithContext(test.ctx)
			p.logProxyError(req, test.err)

			logged := output.String()
			require.Contains(t, logged, "backend/a%20b")
			require.Contains(t, logged, test.wantText)

			if test.wantErr {
				require.Contains(
					t, logged, "[ERR]: "+proxyErrText,
				)

				return
			}

			require.Contains(t, logged, "[DBG]: ")
			require.NotContains(t, logged, proxyErrText)
		})
	}

	// Without a write timeout, as with writetimeout set to 0, no canceled
	// request is blamed on it.
	output := captureProxyLog(t)
	p := &Proxy{}
	req := httptest.NewRequest(
		http.MethodGet, "http://backend/stream", nil,
	).WithContext(withStart(canceledCtx, time.Hour, true))
	p.logProxyError(req, context.Canceled)
	require.Contains(t, output.String(), proxyCancelText)
	require.NotContains(t, output.String(), proxyErrText)
}

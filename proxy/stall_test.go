package proxy_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // Serve as aperture does.
	"golang.org/x/net/http2/hpack"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// stallTimeout is the write stall timeout of these tests.
const stallTimeout = 200 * time.Millisecond

// newH2CProxy serves the proxy over plaintext HTTP/2, the way aperture does
// with insecure set, and returns the server's address.
func newH2CProxy(t *testing.T, p *proxy.Proxy) string {
	t.Helper()

	handler := http.HandlerFunc(p.ServeHTTP)
	server := httptest.NewServer(
		h2c.NewHandler(handler, &http2.Server{}), //nolint:staticcheck
	)
	t.Cleanup(server.Close)

	return strings.TrimPrefix(server.URL, "http://")
}

// rawClient is an HTTP/2 client that writes frames directly, so a test can
// control the receive window and resets.
type rawClient struct {
	t      *testing.T
	addr   string
	conn   net.Conn
	framer *http2.Framer
}

// newRawClient opens a plaintext HTTP/2 connection with the given initial
// stream receive window.
func newRawClient(t *testing.T, addr string, window uint32) *rawClient {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = conn.Write([]byte(http2.ClientPreface))
	require.NoError(t, err)

	framer := http2.NewFramer(conn, conn)
	require.NoError(t, framer.WriteSettings(http2.Setting{
		ID: http2.SettingInitialWindowSize, Val: window,
	}))

	return &rawClient{t: t, addr: addr, conn: conn, framer: framer}
}

// request opens a stream with the given method, path, extra headers and
// body.
func (c *rawClient) request(streamID uint32, method, path string,
	header map[string]string, body []byte) {

	c.t.Helper()

	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	fields := []hpack.HeaderField{
		{Name: ":method", Value: method},
		{Name: ":scheme", Value: "http"},
		{Name: ":authority", Value: c.addr},
		{Name: ":path", Value: path},
	}
	for name, value := range header {
		fields = append(fields, hpack.HeaderField{
			Name: name, Value: value,
		})
	}
	for _, field := range fields {
		require.NoError(c.t, encoder.WriteField(field))
	}

	require.NoError(c.t, c.framer.WriteHeaders(http2.HeadersFrameParam{
		StreamID:      streamID,
		BlockFragment: block.Bytes(),
		EndStream:     body == nil,
		EndHeaders:    true,
	}))
	if body != nil {
		require.NoError(c.t, c.framer.WriteData(streamID, true, body))
	}
}

// readUntil reads frames until done returns true for one or the wait is
// over, and reports whether done returned true. It answers settings.
func (c *rawClient) readUntil(wait time.Duration,
	done func(http2.Frame) bool) bool {

	c.t.Helper()

	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(wait)))
	for {
		frame, err := c.framer.ReadFrame()
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return false
		}
		require.NoError(c.t, err)

		if f, ok := frame.(*http2.SettingsFrame); ok && !f.IsAck() {
			require.NoError(c.t, c.framer.WriteSettingsAck())
		}

		if done(frame) {
			return true
		}
	}
}

// streamReset opens an HTTP/2 connection that never opens its receive
// window, requests the path and reports whether the server resets the
// stream before the wait is over. Such a client lets no response body
// through, so a server that cannot give up on a write keeps the stream open.
func streamReset(t *testing.T, addr, path string, header map[string]string,
	body []byte, wait time.Duration) bool {

	t.Helper()

	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}

	client := newRawClient(t, addr, 0)
	client.request(1, method, path, header, body)

	return client.readUntil(wait, func(frame http2.Frame) bool {
		if f, ok := frame.(*http2.DataFrame); ok && len(f.Data()) > 0 {
			require.Failf(
				t, "data frame", "the receive window is closed",
			)
		}

		f, ok := frame.(*http2.RSTStreamFrame)
		return ok && f.StreamID == 1
	})
}

// TestStallTimeoutEndsUnreadResponse checks that a response the client never
// lets through is ended after the stall timeout, both for a local service
// whose body is written by the server after the handler returns, and for a
// streamed response from a backend whose flush blocks inside the handler.
// Without the stall timeout, the stream stays open.
func TestStallTimeoutEndsUnreadResponse(t *testing.T) {
	t.Parallel()

	// A small body is written by the server after the handler returns,
	// and a large one blocks in the handler's own write.
	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := []byte("static file")
			if r.URL.Path == "/large" {
				body = make([]byte, 64*1024)
			}
			_, _ = w.Write(body)
		}),
		func(r *http.Request) bool {
			return r.URL.Path == "/local" || r.URL.Path == "/large"
		},
	)

	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for {
				_, err := fmt.Fprint(w, "data: tick\n\n")
				if err != nil {
					return
				}
				w.(http.Flusher).Flush()

				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
		},
	))
	t.Cleanup(backend.Close)
	backendURL, err := url.Parse(backend.URL)
	require.NoError(t, err)

	newProxy := func(t *testing.T, timeout time.Duration) string {
		services := []*proxy.Service{{
			Address:    backendURL.Host,
			HostRegexp: ".*",
			PathRegexp: "^/stream.*$",
			Protocol:   "http",
			Auth:       "off",
		}}
		p, err := proxy.New(
			auth.NewMockAuthenticator(), services, []string{}, nil,
			local,
		)
		require.NoError(t, err)
		p.SetWriteStallTimeout(timeout)

		return newH2CProxy(t, p)
	}

	for _, path := range []string{"/local", "/large", "/stream"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			addr := newProxy(t, stallTimeout)
			require.True(t, streamReset(
				t, addr, path, nil, nil, 10*stallTimeout,
			))

			// The control: without the stall timeout, nothing
			// ends the stream.
			addr = newProxy(t, 0)
			require.False(t, streamReset(
				t, addr, path, nil, nil, 10*stallTimeout,
			))
		})
	}
}

// TestStallTimeoutKeepsQuietStream checks that a gRPC stream through the
// proxy may be quiet for longer than the stall timeout: the timeout only
// counts while a write is blocked, not between writes.
func TestStallTimeoutKeepsQuietStream(t *testing.T) {
	t.Parallel()

	const updates = 3

	healthServer := health.NewServer()
	grpcServer := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	local := proxy.NewLocalService(
		grpcServer, func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	server := httptest.NewUnstartedServer(http.HandlerFunc(p.ServeHTTP))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	conn, err := grpc.NewClient(
		strings.TrimPrefix(server.URL, "https://"),
		grpc.WithTransportCredentials(
			credentials.NewClientTLSFromCert(pool, ""),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	stream, err := healthpb.NewHealthClient(conn).Watch(
		ctx, &healthpb.HealthCheckRequest{},
	)
	require.NoError(t, err)

	// The first message is the current status.
	_, err = stream.Recv()
	require.NoError(t, err)

	// Each update follows a gap of three times the stall timeout.
	go func() {
		next := healthpb.HealthCheckResponse_NOT_SERVING
		for i := 0; i < updates; i++ {
			time.Sleep(3 * stallTimeout)
			healthServer.SetServingStatus("", next)
			if next == healthpb.HealthCheckResponse_SERVING {
				next = healthpb.HealthCheckResponse_NOT_SERVING
			} else {
				next = healthpb.HealthCheckResponse_SERVING
			}
		}
	}()

	for i := 0; i < updates; i++ {
		_, err := stream.Recv()
		require.NoError(t, err)
	}
}

// TestStallTimeoutYieldsToWriteWindow checks that the stall timeout is not
// used while the rolling write deadline window is set, which already ends a
// stalled response.
func TestStallTimeoutYieldsToWriteWindow(t *testing.T) {
	t.Parallel()

	// In this test the stall writer is the only writer in the chain with
	// FlushError: httptest.ResponseRecorder only has Flush.
	hasStallWriter := func(w http.ResponseWriter) bool {
		for {
			if _, ok := w.(interface{ FlushError() error }); ok {
				return true
			}

			u, ok := w.(interface{ Unwrap() http.ResponseWriter })
			if !ok {
				return false
			}
			w = u.Unwrap()
		}
	}

	var sawStallWriter bool
	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			sawStallWriter = hasStallWriter(w)
		}),
		func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	p.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/", nil),
	)
	require.True(t, sawStallWriter)

	p.SetWriteDeadlineWindow(time.Second)
	p.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/", nil),
	)
	require.False(t, sawStallWriter)

	// A negative window turns the rolling window off, so the stall
	// timeout applies again.
	p.SetWriteDeadlineWindow(-time.Second)
	p.ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/", nil),
	)
	require.True(t, sawStallWriter)
}

// TestStallTimeoutEndsUnreadGRPCStream checks that a gRPC stream the client
// never lets through is ended after the stall timeout. grpc-go flushes
// through http.Flusher rather than http.ResponseController.
func TestStallTimeoutEndsUnreadGRPCStream(t *testing.T) {
	t.Parallel()

	grpcServer := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcServer, health.NewServer())
	local := proxy.NewLocalService(
		grpcServer, func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)
	addr := newH2CProxy(t, p)

	// An empty, uncompressed gRPC message frame.
	header := map[string]string{
		"content-type": "application/grpc",
		"te":           "trailers",
	}
	require.True(t, streamReset(
		t, addr, "/grpc.health.v1.Health/Watch", header,
		[]byte{0, 0, 0, 0, 0}, 10*stallTimeout,
	))
}

// TestStallTimeoutKeepsHijack checks that a handler can hijack the connection
// through the stall writer the way WebSocket servers do, with a type
// assertion on the writer, and that no deadline is left on the hijacked
// connection.
func TestStallTimeoutKeepsHijack(t *testing.T) {
	t.Parallel()

	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(
					w, "no hijacker",
					http.StatusInternalServerError,
				)
				return
			}

			conn, rw, err := hijacker.Hijack()
			if err != nil {
				return
			}

			_, _ = rw.WriteString("HTTP/1.1 101 Switching " +
				"Protocols\r\n\r\n")
			_ = rw.Flush()

			// Write again after the stall timeout has passed
			// three times over, once the handler has returned.
			go func() {
				defer func() { _ = conn.Close() }()

				time.Sleep(3 * stallTimeout)
				_, _ = conn.Write([]byte("later"))
			}()
		}),
		func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)
	addr := newH2CProxy(t, p)

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	_, err = fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\n"+
		"Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n", addr)
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(
		time.Now().Add(10*stallTimeout),
	))
	reply, err := bufio.NewReader(conn).ReadString(0)
	require.ErrorIs(t, err, io.EOF)
	require.True(
		t, strings.HasPrefix(reply, "HTTP/1.1 101 "), reply,
	)
	require.True(t, strings.HasSuffix(reply, "later"), reply)
}

// TestStallTimeoutLeavesEndedStreams checks that the server does not reset a
// stream after it ended, whether it completed or the client cancelled it. A
// deadline that outlives its stream would do that one timeout later.
func TestStallTimeoutLeavesEndedStreams(t *testing.T) {
	t.Parallel()

	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("hello"))
			if r.URL.Path != "/hold" {
				return
			}

			// Hold the stream open, quiet, until the client
			// cancels it.
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}),
		func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)
	addr := newH2CProxy(t, p)

	client := newRawClient(t, addr, 1<<20)

	// Streams that complete, and streams the client cancels after their
	// first data.
	const streams = 50
	ended := make(map[uint32]bool)
	for i := uint32(0); i < streams; i++ {
		completeID, holdID := 4*i+1, 4*i+3
		client.request(completeID, http.MethodGet, "/", nil, nil)
		client.request(holdID, http.MethodGet, "/hold", nil, nil)

		var completed, held bool
		require.True(t, client.readUntil(
			10*stallTimeout, func(frame http2.Frame) bool {
				r, ok := frame.(*http2.RSTStreamFrame)
				if ok {
					require.Falsef(
						t, ended[r.StreamID],
						"stream %d reset after it "+
							"ended", r.StreamID,
					)
				}

				f, ok := frame.(*http2.DataFrame)
				if !ok {
					return false
				}

				switch f.StreamID {
				case completeID:
					completed = completed ||
						f.StreamEnded()

				case holdID:
					held = true
				}

				return completed && held
			},
		))
		require.NoError(t, client.framer.WriteRSTStream(
			holdID, http2.ErrCodeCancel,
		))
		ended[completeID] = true
		ended[holdID] = true
	}

	// No stream is reset after it ended.
	require.False(t, client.readUntil(
		3*stallTimeout, func(frame http2.Frame) bool {
			f, ok := frame.(*http2.RSTStreamFrame)
			return ok && ended[f.StreamID]
		},
	))
}

// TestStallTimeoutKeepsPausedResponse checks that a response may pause
// between writes for longer than the stall timeout when it does not flush,
// so the deadline of a write must not outlast it.
func TestStallTimeoutKeepsPausedResponse(t *testing.T) {
	t.Parallel()

	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("before "))
			time.Sleep(3 * stallTimeout)
			_, _ = w.Write([]byte("after"))
		}),
		func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	client := newRawClient(t, newH2CProxy(t, p), 1<<20)
	client.request(1, http.MethodGet, "/", nil, nil)

	var body []byte
	require.True(t, client.readUntil(
		10*stallTimeout, func(frame http2.Frame) bool {
			switch f := frame.(type) {
			case *http2.RSTStreamFrame:
				require.Failf(t, "reset", "%v", f.ErrCode)

			case *http2.DataFrame:
				body = append(body, f.Data()...)
				return f.StreamEnded()
			}

			return false
		},
	))
	require.Equal(t, "before after", string(body))
}

// TestStallTimeoutKeepsGRPCChallenge checks that a gRPC client still sees the
// L402 challenge through the stall writer. Aperture sends it as a gRPC reply
// with only a status, which has to end the stream with its headers.
func TestStallTimeoutKeepsGRPCChallenge(t *testing.T) {
	t.Parallel()

	services := []*proxy.Service{{
		Address:    "127.0.0.1:1",
		HostRegexp: ".*",
		PathRegexp: "^/grpc.health.v1.Health/.*$",
		Protocol:   "http",
		Auth:       "on",
	}}
	p, err := proxy.New(
		auth.NewMockAuthenticator(), services, []string{}, nil,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	conn, err := grpc.NewClient(
		newH2CProxy(t, p),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	_, err = healthpb.NewHealthClient(conn).Check(
		ctx, &healthpb.HealthCheckRequest{},
	)
	require.True(t, l402.IsPaymentRequired(err), err)
}

// TestStallTimeoutLeavesPanics checks that a handler that panics before its
// response is sent gets its stream reset with no response, as it would
// without the stall writer.
func TestStallTimeoutLeavesPanics(t *testing.T) {
	t.Parallel()

	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Buffered, not sent yet.
			_, _ = w.Write([]byte("partial"))
			panic(http.ErrAbortHandler)
		}),
		func(_ *http.Request) bool { return true },
	)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	client := newRawClient(t, newH2CProxy(t, p), 1<<20)
	client.request(1, http.MethodGet, "/", nil, nil)

	require.True(t, client.readUntil(
		10*stallTimeout, func(frame http2.Frame) bool {
			switch f := frame.(type) {
			case *http2.HeadersFrame:
				require.Failf(t, "headers", "stream %d",
					f.StreamID)

			case *http2.RSTStreamFrame:
				return f.StreamID == 1
			}

			return false
		},
	))
}

// closeSignalListener reports when the server closes a connection.
type closeSignalListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

// Accept wraps each accepted connection so that its close is reported. Its
// send buffer is kept small, so that a client that does not read blocks the
// server's writes soon, also where the system would grow the buffer.
func (l *closeSignalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		if err := tcp.SetWriteBuffer(4096); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}

	return &closeSignalConn{Conn: conn, l: l}, nil
}

// closeSignalConn signals its listener when it is closed.
type closeSignalConn struct {
	net.Conn
	l *closeSignalListener
}

// Close reports the close to the listener and closes the connection.
func (c *closeSignalConn) Close() error {
	c.l.once.Do(func() { close(c.l.closed) })
	return c.Conn.Close()
}

// TestStallTimeoutEndsUnreadPRIRequests checks that an HTTP/1 request whose
// request line claims HTTP/2.0 is treated as HTTP/1: a client that pipelines
// such requests and never reads gets its connection closed. Such a request
// reaches the handler with ProtoMajor 2 when it has headers.
func TestStallTimeoutEndsUnreadPRIRequests(t *testing.T) {
	t.Parallel()

	// closed reports whether the server closes the connection before the
	// wait is over.
	closed := func(t *testing.T, timeout, wait time.Duration) bool {
		p, err := proxy.New(
			auth.NewMockAuthenticator(), nil, []string{}, nil,
		)
		require.NoError(t, err)
		p.SetWriteStallTimeout(timeout)

		handler := http.HandlerFunc(p.ServeHTTP)
		server := httptest.NewUnstartedServer(
			h2c.NewHandler( //nolint:staticcheck
				handler, &http2.Server{}, //nolint:staticcheck
			),
		)
		listener := &closeSignalListener{
			Listener: server.Listener, closed: make(chan struct{}),
		}
		server.Listener = listener
		server.Start()
		t.Cleanup(server.Close)

		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(4096))

		// Each request gets a gRPC reply with only headers. The
		// client never reads, so the server's writes fill the
		// socket.
		request := []byte("PRI * HTTP/2.0\r\nHost: x\r\n" +
			"Content-Type: application/grpc\r\n\r\n")
		go func() {
			for {
				if _, err := conn.Write(request); err != nil {
					return
				}
			}
		}()

		select {
		case <-listener.closed:
			return true
		case <-time.After(wait):
			return false
		}
	}

	require.True(t, closed(t, stallTimeout, 10*time.Second))

	// The control: without the stall timeout, nothing closes it.
	require.False(t, closed(t, 0, 10*stallTimeout))
}

// TestStallTimeoutRefusedBodyEndsWithHeaders checks that a body the server
// refuses, as for a 204, does not count as written, so the response still
// ends with its headers.
func TestStallTimeoutRefusedBodyEndsWithHeaders(t *testing.T) {
	t.Parallel()

	local := proxy.NewLocalService(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
			_, _ = w.Write([]byte("refused"))
		}),
		func(_ *http.Request) bool { return true },
	)
	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, nil, local,
	)
	require.NoError(t, err)
	p.SetWriteStallTimeout(stallTimeout)

	client := newRawClient(t, newH2CProxy(t, p), 1<<20)
	client.request(1, http.MethodGet, "/", nil, nil)

	require.True(t, client.readUntil(
		10*stallTimeout, func(frame http2.Frame) bool {
			switch f := frame.(type) {
			case *http2.HeadersFrame:
				require.True(t, f.StreamEnded())
				return true

			case *http2.DataFrame:
				require.Fail(t, "data frame after headers")
			}

			return false
		},
	))
}

package aperture

import (
	"context"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	gateway "github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/lightninglabs/aperture/admin"
	"github.com/lightninglabs/aperture/adminrpc"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// countingBody counts the bytes the server reads from a request body.
type countingBody struct {
	io.ReadCloser
	read *atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read.Add(int64(n))

	return n, err
}

// repeatReader returns a prefix, then n copies of a filler byte, then a
// suffix.
type repeatReader struct {
	prefix, suffix string
	filler         byte
	n              int
	stage          int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	switch {
	case r.stage == 0:
		r.stage = 1
		return copy(p, r.prefix), nil

	case r.n > 0:
		k := min(len(p), r.n)
		for i := range k {
			p[i] = r.filler
		}
		r.n -= k

		return k, nil

	case r.stage == 1:
		r.stage = 2
		return copy(p, r.suffix), nil

	default:
		return 0, io.EOF
	}
}

// startAdminREST serves the admin gRPC server with its macaroon interceptors
// and the REST gateway in front of it, wired as createAdminServer does. It
// returns the gateway's URL, the admin macaroon in hex, and a counter of the
// request body bytes the gateway read.
func startAdminREST(t *testing.T) (string, string, *atomic.Int64) {
	t.Helper()

	rootKey := make([]byte, 32)
	for i := range rootKey {
		rootKey[i] = byte(i + 1)
	}
	mac, err := admin.GenerateAdminMacaroon(rootKey)
	require.NoError(t, err)
	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)

	var services []*proxy.Service
	adminServer := admin.NewServer(admin.ServerConfig{
		Network:  "regtest",
		Insecure: true,
		Services: func() []*proxy.Service {
			return services
		},
		UpdateServices: func(s []*proxy.Service) error {
			services = s
			return nil
		},
	})

	grpcServer := grpc.NewServer(
		grpc.ChainUnaryInterceptor(admin.MacaroonInterceptor(rootKey)),
		grpc.ChainStreamInterceptor(
			admin.MacaroonStreamInterceptor(rootKey),
		),
	)
	adminrpc.RegisterAdminServer(grpcServer, adminServer)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	mux := gateway.NewServeMux()
	err = adminrpc.RegisterAdminHandlerFromEndpoint(
		ctx, mux, lis.Addr().String(), []grpc.DialOption{
			grpc.WithTransportCredentials(
				insecure.NewCredentials(),
			),
		},
	)
	require.NoError(t, err)

	var read atomic.Int64
	restHandler := limitAdminRESTBody(mux)
	counted := http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {

		r.Body = &countingBody{ReadCloser: r.Body, read: &read}
		restHandler.ServeHTTP(w, r)
	})

	srv := httptest.NewServer(counted)
	t.Cleanup(srv.Close)

	return srv.URL, hex.EncodeToString(macBytes), &read
}

// postAdmin sends a POST to the admin REST API and returns the status code.
func postAdmin(t *testing.T, url, macHex string, body io.Reader) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, url, body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if macHex != "" {
		req.Header.Set("Grpc-Metadata-Macaroon", macHex)
	}

	resp, err := http.DefaultClient.Do(req)

	// The server may answer and close the connection before the client
	// has sent the whole body, which some clients see as a write error.
	if err != nil {
		require.ErrorContains(t, err, "connection")
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())

	return resp.StatusCode
}

// TestAdminRESTBodyLimit makes sure the admin REST gateway reads no more than
// maxAdminRESTBodySize bytes of a request body before the macaroon is
// checked, and that admin requests of a normal size still work.
func TestAdminRESTBodyLimit(t *testing.T) {
	url, macHex, read := startAdminREST(t)
	servicesURL := url + "/api/admin/services"

	// A large JSON value without a macaroon. Before the limit, the
	// gateway read all of it, decoded it and encoded it again.
	read.Store(0)
	status := postAdmin(t, servicesURL, "", &repeatReader{
		prefix: `{"name":"`, filler: 'a', n: 64 << 20, suffix: `"}`,
	})
	require.NotEqual(t, http.StatusOK, status)
	require.LessOrEqual(t, read.Load(), int64(maxAdminRESTBodySize+1))

	// A small JSON value followed by a large amount of whitespace, which
	// the gateway read and discarded after decoding the value.
	read.Store(0)
	status = postAdmin(t, servicesURL, "", &repeatReader{
		prefix: `{}`, filler: ' ', n: 64 << 20,
	})
	require.NotEqual(t, http.StatusOK, status)
	require.LessOrEqual(t, read.Load(), int64(maxAdminRESTBodySize+1))

	// A body over the limit is refused with the macaroon too.
	status = postAdmin(t, servicesURL, macHex, &repeatReader{
		prefix: `{"name":"`, filler: 'a', n: maxAdminRESTBodySize,
		suffix: `"}`,
	})
	require.NotEqual(t, http.StatusOK, status)

	// A service with a path regexp of the longest allowed length is well
	// within the limit.
	body := `{"name":"svc","address":"127.0.0.1:8080",` +
		`"protocol":"https","price":10,"path_regexp":"^/` +
		strings.Repeat("a", 1000) + `"}`
	status = postAdmin(
		t, servicesURL, macHex, strings.NewReader(body),
	)
	require.Equal(t, http.StatusOK, status)
}

// TestAdminRESTIgnoresHost makes sure the admin REST API decides on the
// macaroon alone, whatever the request's Host is. Only the dashboard, which
// adds the macaroon itself, checks the Host.
func TestAdminRESTIgnoresHost(t *testing.T) {
	url, macHex, _ := startAdminREST(t)

	for _, host := range []string{"localhost", "evil.example:8090"} {
		for _, mac := range []string{"", macHex} {
			req, err := http.NewRequest(
				http.MethodGet, url+"/api/admin/services", nil,
			)
			require.NoError(t, err)
			req.Host = host
			if mac != "" {
				req.Header.Set("Grpc-Metadata-Macaroon", mac)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			require.NoError(t, resp.Body.Close())

			want := http.StatusUnauthorized
			if mac != "" {
				want = http.StatusOK
			}
			require.Equal(t, want, resp.StatusCode, "host %q", host)
		}
	}
}

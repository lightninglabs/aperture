package aperture

import (
	"database/sql"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck // Serve as aperture does.
)

// testAdmin is the admin API served behind the proxy, as aperture serves it.
type testAdmin struct {
	// addr is the main listener's address.
	addr string

	// macHex is the hex encoded admin macaroon.
	macHex string

	// services are the admin local services.
	services []proxy.LocalService

	// handler is the plaintext handler of the main listener.
	handler http.Handler
}

// startAdmin runs the admin API behind the proxy on a plaintext listener, as
// aperture does.
func startAdmin(t *testing.T, loopbackOnly bool) *testAdmin {
	t.Helper()

	db := aperturedb.NewTestDB(t)
	txnStore := aperturedb.NewL402TransactionsStore(
		aperturedb.NewTransactionExecutor(
			db.BaseDB, func(tx *sql.Tx) aperturedb.L402TransactionsDB {
				return db.WithTx(tx)
			},
		),
	)
	svcStore := aperturedb.NewServicesStore(
		aperturedb.NewTransactionExecutor(
			db.BaseDB, func(tx *sql.Tx) aperturedb.ServicesDB {
				return db.WithTx(tx)
			},
		),
	)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	cfg := NewConfig()
	cfg.Insecure = true
	cfg.ListenAddr = lis.Addr().String()
	cfg.Admin = &AdminConfig{
		Enabled:      true,
		MacaroonPath: filepath.Join(t.TempDir(), "admin.macaroon"),
		LoopbackOnly: loopbackOnly,
	}

	var services []*proxy.Service
	priority, _, cleanup, err := createAdminServer(
		cfg, txnStore, nil, svcStore,
		func() []*proxy.Service { return services },
		func(s []*proxy.Service) error {
			services = s
			return nil
		}, nil,
	)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	p, err := proxy.New(
		auth.NewMockAuthenticator(), nil, []string{}, priority,
	)
	require.NoError(t, err)

	handler := h2c.NewHandler( //nolint:staticcheck
		http.HandlerFunc(p.ServeHTTP), newH2CServer(cfg),
	)
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(func() { _ = server.Close() })

	mac, err := os.ReadFile(cfg.Admin.MacaroonPath)
	require.NoError(t, err)

	return &testAdmin{
		addr:     cfg.ListenAddr,
		macHex:   hex.EncodeToString(mac),
		services: priority,
		handler:  handler,
	}
}

// startTor serves the main listener's handler the way aperture's Tor server
// does, on another loopback listener, and returns its address.
func (a *testAdmin) startTor(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := &http.Server{
		Handler:     a.handler,
		ConnContext: markTorConn,
	}
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(func() { _ = server.Close() })

	return lis.Addr().String()
}

// serveFrom sends a GET to the admin local service that handles it, as if it
// came from addr, and returns the status code.
func (a *testAdmin) serveFrom(t *testing.T, addr, path string) int {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = addr
	req.Header.Set("Grpc-Metadata-Macaroon", a.macHex)

	for _, svc := range a.services {
		if svc.IsHandling(req) {
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, req)

			return rec.Code
		}
	}
	t.Fatalf("no admin service handles %s", path)

	return 0
}

// get calls the admin REST API at addr over the network from this machine and
// returns the status code.
func (a *testAdmin) get(t *testing.T, client *http.Client, addr,
	path string) int {

	t.Helper()

	req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
	require.NoError(t, err)
	req.Header.Set("Grpc-Metadata-Macaroon", a.macHex)

	resp, err := client.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())

	return resp.StatusCode
}

// newClients returns an HTTP/1 client and an h2c client with prior knowledge.
func newClients() map[string]*http.Client {
	h2c := new(http.Protocols)
	h2c.SetUnencryptedHTTP2(true)

	return map[string]*http.Client{
		"http1": {Timeout: 10 * time.Second},
		"h2c": {
			Timeout:   10 * time.Second,
			Transport: &http.Transport{Protocols: h2c},
		},
	}
}

// TestAdminLoopbackOnly checks that with admin.loopbackonly the admin API
// refuses requests from other machines and from the Tor listener on both its
// gRPC and REST routes, except for the health check, and that REST calls from
// this machine still work, although the REST gateway passes the client's
// address on to the gRPC route.
func TestAdminLoopbackOnly(t *testing.T) {
	const remote = "203.0.113.7:4242"

	t.Run("loopback only", func(t *testing.T) {
		a := startAdmin(t, true)
		tor := a.startTor(t)

		for name, client := range newClients() {
			require.Equal(t, http.StatusOK, a.get(
				t, client, a.addr, "/api/admin/info",
			), name)

			// Onion clients reach the Tor listener from
			// loopback, but are not local.
			require.Equal(t, http.StatusForbidden, a.get(
				t, client, tor, "/api/admin/info",
			), name)
			require.Equal(t, http.StatusOK, a.get(
				t, client, tor, "/api/admin/health",
			), name)
		}

		for _, path := range []string{
			"/api/admin/info", "/adminrpc.Admin/GetInfo",
		} {
			require.Equal(t, http.StatusForbidden, a.serveFrom(
				t, remote, path,
			), path)
		}
		require.Equal(t, http.StatusForbidden, a.serveFrom(
			t, "[2001:db8::7]:4242", "/api/admin/info",
		))

		// The health check stays open for probes. Over HTTP/1 the
		// gRPC route answers with an error of its own, not 403.
		require.Equal(t, http.StatusOK, a.serveFrom(
			t, remote, "/api/admin/health",
		))
		require.NotEqual(t, http.StatusForbidden, a.serveFrom(
			t, remote, "/adminrpc.Admin/GetHealth",
		))
	})

	t.Run("default", func(t *testing.T) {
		a := startAdmin(t, false)
		tor := a.startTor(t)
		client := newClients()["http1"]

		require.Equal(t, http.StatusOK, a.get(
			t, client, a.addr, "/api/admin/info",
		))
		require.Equal(t, http.StatusOK, a.get(
			t, client, tor, "/api/admin/info",
		))
		require.Equal(t, http.StatusOK, a.serveFrom(
			t, remote, "/api/admin/info",
		))
	})
}

// TestLoopbackPeerRefusesTor checks that a request from the Tor listener is
// not taken as local by either loopback check, although its peer is loopback.
func TestLoopbackPeerRefusesTor(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:4242"
	require.True(t, loopbackPeer(req))
	require.True(t, directLoopback(req))

	req = req.WithContext(markTorConn(req.Context(), nil))
	require.False(t, loopbackPeer(req))
	require.False(t, directLoopback(req))
}

// TestAdminLoopbackOnlyConfig checks the settings admin.loopbackonly refuses.
func TestAdminLoopbackOnlyConfig(t *testing.T) {
	validate := func(listen string, allowNonLoopback bool) error {
		cfg := NewConfig()
		cfg.ListenAddr = listen
		cfg.Authenticator.Disable = true
		cfg.Admin = &AdminConfig{
			Enabled:                   true,
			LoopbackOnly:              true,
			DashboardAllowNonLoopback: allowNonLoopback,
		}

		return cfg.validate()
	}

	for _, listen := range []string{
		"0.0.0.0:11010", "[::]:11010", ":11010", "127.0.0.1:11010",
		"localhost:11010", "aperture.example.com:11010",
	} {
		require.NoError(t, validate(listen, false), listen)
	}

	require.ErrorContains(
		t, validate("10.1.2.3:11010", false), "single other address",
	)
	require.ErrorContains(
		t, validate("0.0.0.0:11010", true), "dashboardallownonloopback",
	)
}

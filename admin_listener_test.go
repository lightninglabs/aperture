package aperture

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/aperture/adminrpc"
	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// freeAddr returns a loopback address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())

	return addr
}

// testAdminServer is the admin API created as aperture creates it.
type testAdminServer struct {
	// services are the admin local services of the main listener.
	services []proxy.LocalService

	// macHex is the hex encoded admin macaroon.
	macHex string

	// start serves the dedicated admin listener, if any.
	start func() error

	// cleanup stops the admin API.
	cleanup func()
}

// createTestAdmin creates the admin API as aperture does.
func createTestAdmin(t *testing.T, cfg *Config, dashFS fs.FS) (
	*testAdminServer, error) {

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

	var services []*proxy.Service
	priority, _, start, cleanup, err := createAdminServer(
		cfg, txnStore, nil, svcStore,
		func() []*proxy.Service { return services },
		func(s []*proxy.Service) error {
			services = s
			return nil
		}, dashFS,
	)
	if err != nil {
		return nil, err
	}
	t.Cleanup(cleanup)

	mac, err := os.ReadFile(cfg.Admin.MacaroonPath)
	require.NoError(t, err)

	return &testAdminServer{
		services: priority,
		macHex:   hex.EncodeToString(mac),
		start:    start,
		cleanup:  cleanup,
	}, nil
}

// adminConfig returns a config with the admin API enabled.
func adminConfig(t *testing.T, insecure bool, adminAddr string) *Config {
	t.Helper()

	cfg := NewConfig()
	cfg.Insecure = insecure
	cfg.BaseDir = t.TempDir()
	cfg.ListenAddr = freeAddr(t)
	cfg.Admin = &AdminConfig{
		Enabled:      true,
		MacaroonPath: filepath.Join(t.TempDir(), "admin.macaroon"),
		ListenAddr:   adminAddr,
	}

	return cfg
}

// getAdmin sends a GET for path to the base URL with the admin macaroon and
// returns the status code and body.
func getAdmin(t *testing.T, client *http.Client, base, path,
	macHex string) (int, string) {

	t.Helper()

	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	require.NoError(t, err)
	req.Header.Set("Grpc-Metadata-Macaroon", macHex)

	resp, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	return resp.StatusCode, string(body)
}

// onMainListener sends a request for path to the admin local service of the
// main listener that handles it, and returns the status code.
func onMainListener(t *testing.T, services []proxy.LocalService, method,
	path string) int {

	t.Helper()

	req := httptest.NewRequest(method, path, nil)
	for _, svc := range services {
		if svc.IsHandling(req) {
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, req)

			return rec.Code
		}
	}
	t.Fatalf("nothing on the main listener handles %s", path)

	return 0
}

// refused reports whether a connection to addr is refused.
func refused(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return true
	}
	_ = conn.Close()

	return false
}

// TestAdminListenAddr checks that with admin.listenaddr the admin gRPC and
// REST API is served on its own listener, once started and until cleaned up,
// over h2c without TLS and over TLS otherwise, and that the main listener
// only keeps the health check and answers the other admin paths itself.
func TestAdminListenAddr(t *testing.T) {
	t.Run("insecure", func(t *testing.T) {
		adminAddr := freeAddr(t)
		a, err := createTestAdmin(
			t, adminConfig(t, true, adminAddr), nil,
		)
		require.NoError(t, err)

		// The port is bound, but nothing answers until the proxy
		// exists and the listener is started.
		quick := &http.Client{Timeout: 300 * time.Millisecond}
		resp, err := quick.Get(
			"http://" + adminAddr + "/api/admin/health",
		)
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
		require.NoError(t, a.start())

		client := &http.Client{Timeout: 10 * time.Second}
		base := "http://" + adminAddr
		code, _ := getAdmin(t, client, base, "/api/admin/info", a.macHex)
		require.Equal(t, http.StatusOK, code)
		code, _ = getAdmin(t, client, base, "/api/admin/health", "")
		require.Equal(t, http.StatusOK, code)
		code, _ = getAdmin(t, client, base, "/api/admin/info", "")
		require.Equal(t, http.StatusUnauthorized, code)
		code, body := getAdmin(t, client, base, "/index.html", a.macHex)
		require.Equal(t, http.StatusNotFound, code)
		require.Equal(t, "404 page not found\n", body)

		// gRPC clients reach it with prior knowledge h2c.
		conn, err := grpc.NewClient(
			adminAddr, grpc.WithTransportCredentials(
				insecure.NewCredentials(),
			),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		ctx, cancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cancel()
		ctx = metadata.AppendToOutgoingContext(
			ctx, "macaroon", a.macHex,
		)
		_, err = adminrpc.NewAdminClient(conn).GetInfo(
			ctx, &adminrpc.GetInfoRequest{},
		)
		require.NoError(t, err)

		// The main listener answers the admin paths itself, so they
		// never reach a proxied service, and keeps the health check.
		require.Equal(t, http.StatusNotFound, onMainListener(
			t, a.services, http.MethodGet, "/api/admin/info",
		))
		require.Equal(t, http.StatusNotFound, onMainListener(
			t, a.services, http.MethodGet, "/adminrpc.Admin/GetInfo",
		))
		require.Equal(t, http.StatusOK, onMainListener(
			t, a.services, http.MethodGet, "/api/admin/health",
		))
		require.Equal(t, http.StatusNotFound, onMainListener(
			t, a.services, http.MethodPost, "/api/admin/health",
		))

		// Cleanup stops the server, which closes the connection the
		// client keeps alive too, not only the listener.
		code, _ = getAdmin(t, client, base, "/api/admin/health", "")
		require.Equal(t, http.StatusOK, code)
		a.cleanup()
		require.True(t, refused(adminAddr))
		resp, err = client.Get(base + "/api/admin/health")
		if err == nil {
			_ = resp.Body.Close()
		}
		require.Error(t, err)
	})

	t.Run("tls", func(t *testing.T) {
		adminAddr := freeAddr(t)
		a, err := createTestAdmin(
			t, adminConfig(t, false, adminAddr), nil,
		)
		require.NoError(t, err)
		require.NoError(t, a.start())

		client := &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: true, //nolint:gosec
				},
			},
		}
		code, _ := getAdmin(
			t, client, "https://"+adminAddr, "/api/admin/info",
			a.macHex,
		)
		require.Equal(t, http.StatusOK, code)

		// Like the main TLS server, the admin server ends HTTP/2
		// connections whose client stops reading.
		cfg := adminConfig(t, false, adminAddr)
		cfg.WriteTimeout = 0
		srv, err := newAdminListenerServer(cfg, http.NotFoundHandler())
		require.NoError(t, err)
		require.Equal(
			t, http2WriteByteTimeout(cfg), srv.HTTP2.WriteByteTimeout,
		)
		require.NotZero(t, srv.HTTP2.WriteByteTimeout)
	})

	t.Run("main listener by default", func(t *testing.T) {
		a, err := createTestAdmin(t, adminConfig(t, true, ""), nil)
		require.NoError(t, err)
		require.NoError(t, a.start())

		for _, path := range []string{
			"/api/admin/info", "/adminrpc.Admin/GetInfo",
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			handled := false
			for _, svc := range a.services {
				handled = handled || svc.IsHandling(req)
			}
			require.True(t, handled, path)
		}
	})

	t.Run("port taken", func(t *testing.T) {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = lis.Close() })

		_, err = createTestAdmin(
			t, adminConfig(t, true, lis.Addr().String()), nil,
		)
		require.ErrorContains(t, err, "unable to listen")
	})

	t.Run("dashboard needs its own listener", func(t *testing.T) {
		dashFS := fstest.MapFS{
			"index.html": &fstest.MapFile{Data: []byte("dash")},
		}
		_, err := createTestAdmin(
			t, adminConfig(t, true, freeAddr(t)), dashFS,
		)
		require.ErrorContains(t, err, "admin.dashboardlisten")
	})
}

// TestAdminListenAddrConfig checks the admin.listenaddr values refused.
func TestAdminListenAddrConfig(t *testing.T) {
	validate := func(main, admin string) error {
		cfg := NewConfig()
		cfg.ListenAddr = main
		cfg.Authenticator.Disable = true
		cfg.Admin = &AdminConfig{Enabled: true, ListenAddr: admin}

		return cfg.validate()
	}

	require.NoError(t, validate("0.0.0.0:11010", "127.0.0.1:11011"))
	require.NoError(t, validate("0.0.0.0:11010", "0.0.0.0:11011"))
	require.ErrorContains(
		t, validate("0.0.0.0:11010", "11011"), "invalid admin.listenaddr",
	)

	// The same port under any spelling of the host or the port.
	for _, admin := range []string{
		"0.0.0.0:11010", "127.0.0.1:11010", "localhost:11010",
		":11010", "[::]:11010", "127.0.0.1:011010",
	} {
		require.ErrorContains(
			t, validate("0.0.0.0:11010", admin), "another port",
			admin,
		)
	}
	require.ErrorContains(t, validate("0.0.0.0:80", ":http"), "another port")

	// A port the system picks never clashes.
	require.NoError(t, validate("0.0.0.0:0", "127.0.0.1:0"))
	require.ErrorContains(
		t, validate("0.0.0.0:11010", "127.0.0.1:nope"),
		"invalid admin.listenaddr",
	)
}

// TestAdminListenAddrStart runs aperture with admin.listenaddr and checks that
// Start serves the admin API on its listener, where a call that changes a
// service reaches the proxy, and that the main listener only keeps the health
// check.
func TestAdminListenAddrStart(t *testing.T) {
	dir := t.TempDir()
	cfg := NewConfig()
	cfg.Insecure = true
	cfg.BaseDir = dir
	cfg.ListenAddr = freeAddr(t)
	cfg.Authenticator.Disable = true
	cfg.DatabaseBackend = sqliteBackend
	cfg.Sqlite.DatabaseFileName = filepath.Join(dir, "aperture.db")
	adminAddr := freeAddr(t)
	cfg.Admin = &AdminConfig{
		Enabled:      true,
		MacaroonPath: filepath.Join(dir, "admin.macaroon"),
		ListenAddr:   adminAddr,
	}
	require.NoError(t, cfg.validate())

	a := NewAperture(cfg)
	require.NoError(t, a.Start(make(chan error, 2), make(chan struct{})))
	t.Cleanup(func() { _ = a.Stop() })

	mac, err := os.ReadFile(cfg.Admin.MacaroonPath)
	require.NoError(t, err)
	macHex := hex.EncodeToString(mac)

	send := func(method, url string) int {
		req, err := http.NewRequest(method, url, strings.NewReader(
			`{"name":"x","address":"127.0.0.1:1","protocol":`+
				`"http","host_regexp":".*","path_regexp":`+
				`"^/x$","auth":"off"}`,
		))
		require.NoError(t, err)
		req.Header.Set("Grpc-Metadata-Macaroon", macHex)
		req.Header.Set("Content-Type", "application/json")

		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())

		return resp.StatusCode
	}

	main := "http://" + cfg.ListenAddr
	require.Eventually(t, func() bool {
		resp, err := http.Get(main + "/api/admin/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()

		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond)

	require.Equal(t, http.StatusNotFound, send(
		http.MethodPost, main+"/api/admin/services",
	))
	require.Equal(t, http.StatusOK, send(
		http.MethodPost, "http://"+adminAddr+"/api/admin/services",
	))
}

// TestAdminListenerLogsRequests checks that the dedicated admin listener logs
// each request, as the proxy logs those to the main listener. The tests in
// this package share the logger, so this one does not run in parallel.
func TestAdminListenerLogsRequests(t *testing.T) {
	var logs bytes.Buffer
	oldLog := log
	log = btclog.NewSLogger(btclog.NewDefaultHandler(&logs))
	t.Cleanup(func() { log = oldLog })

	srv, err := newAdminListenerServer(
		adminConfig(t, true, freeAddr(t)), http.NotFoundHandler(),
	)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/admin/info?x=1", nil)
	req.RemoteAddr = "127.0.0.1:4242"
	srv.Handler.ServeHTTP(httptest.NewRecorder(), req)

	require.Contains(t, logs.String(), "Admin request GET /api/admin/info "+
		"HTTP/1.1 from 127.0.0.1:4242")
	require.NotContains(t, logs.String(), "x=1")

	// An encoded line break stays encoded, so it cannot forge a line.
	req = httptest.NewRequest(
		http.MethodGet, "/api/admin/x%0aFORGED+LINE", nil,
	)
	req.RemoteAddr = "127.0.0.1:4242"
	srv.Handler.ServeHTTP(httptest.NewRecorder(), req)

	require.Contains(t, logs.String(), "Admin request GET "+
		"/api/admin/x%0aFORGED+LINE HTTP/1.1 from 127.0.0.1:4242")
	require.NotContains(t, logs.String(), "\nFORGED")
}

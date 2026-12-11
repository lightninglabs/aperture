package aperture

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lightninglabs/aperture/netutil"
	"github.com/stretchr/testify/require"
)

// newGuardRequest creates a request with the given peer address and headers.
// Its Host is localhost:8090 unless hdrs sets one.
func newGuardRequest(path, remoteAddr string, hdrs map[string]string,
) *http.Request {

	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = remoteAddr
	r.Host = "localhost:8090"
	for k, v := range hdrs {
		if k == "Host" {
			r.Host = v
			continue
		}
		r.Header.Set(k, v)
	}

	return r
}

// allowedDashboardHosts are Host values that name this machine.
var allowedDashboardHosts = []string{
	"localhost", "localhost:8090", "localhost:9000", "LOCALHOST:8090",
	"LocalHost", "127.0.0.1", "127.0.0.1:8090", "127.0.0.2:8090",
	"[::1]", "[::1]:8090",
}

// refusedDashboardHosts are Host values that are not a loopback IP literal
// or localhost.
var refusedDashboardHosts = []string{
	"", "evil.example", "evil.example:8090", "127.0.0.1.evil.example",
	"127.0.0.1.evil.example:8090", "localhost.evil.example:8090",
	"localhost.", "user@127.0.0.1:8090", "user@localhost:8090",
	"localhost@evil.example:8090", "sub.localhost:8090", "127.1:8090",
	"0x7f000001:8090", "[::1%25lo]:8090",
}

// nonLoopbackIPHosts are IP literal Host values that are not loopback.
var nonLoopbackIPHosts = []string{
	"203.0.113.9", "203.0.113.9:8090", "[2001:db8::1]:8090", "0.0.0.0:8090",
}

// TestDashboardHostAllowed checks which Host values the dashboard answers
// to, with and without the non-loopback escape hatch.
func TestDashboardHostAllowed(t *testing.T) {
	t.Parallel()

	for _, anyIP := range []bool{false, true} {
		for _, h := range allowedDashboardHosts {
			require.True(t, dashboardHostAllowed(h, anyIP),
				"host %q anyIP %v", h, anyIP)
		}
		for _, h := range refusedDashboardHosts {
			require.False(t, dashboardHostAllowed(h, anyIP),
				"host %q anyIP %v", h, anyIP)
		}
	}

	for _, h := range nonLoopbackIPHosts {
		require.False(t, dashboardHostAllowed(h, false), "host %q", h)
		require.True(t, dashboardHostAllowed(h, true), "host %q", h)
	}
}

// TestDirectLoopback asserts that a loopback peer alone is not enough, and
// that every header a reverse proxy adds disqualifies the request.
func TestDirectLoopback(t *testing.T) {
	t.Parallel()

	require.True(t, directLoopback(
		newGuardRequest("/", "127.0.0.1:5000", nil),
	))
	require.True(t, directLoopback(
		newGuardRequest("/", "[::1]:5000", nil),
	))

	// A forwarding header disqualifies a loopback peer, whatever its
	// value is and whichever way it is cased on the wire.
	for _, h := range netutil.ForwardingHeaders {
		for _, v := range []string{"203.0.113.9", ""} {
			r := newGuardRequest("/", "127.0.0.1:5000", nil)
			r.Header[http.CanonicalHeaderKey(h)] = []string{v}
			require.False(t, directLoopback(r), "header %s", h)

			r = newGuardRequest("/", "[::1]:5000", nil)
			r.Header[http.CanonicalHeaderKey(h)] = []string{v}
			require.False(t, directLoopback(r), "header %s", h)
		}
	}

	for _, addr := range []string{
		"203.0.113.9:5000", "[2001:db8::1]:5000", "10.0.0.1:1",
		"127.0.0.1", "garbage", "", "localhost:80", "[::1]",
	} {
		require.False(t, directLoopback(
			newGuardRequest("/", addr, nil),
		), "addr %q", addr)
	}
}

// TestValidateDashboardListen checks the loopback requirement on the
// dedicated dashboard address and its escape hatch.
func TestValidateDashboardListen(t *testing.T) {
	t.Parallel()

	for _, addr := range []string{
		"127.0.0.1:8090", "[::1]:8090", "127.0.0.2:8090",
	} {
		require.NoError(t, validateDashboardListen(addr, false), addr)
	}

	bad := []string{
		"0.0.0.0:8090", "8.8.8.8:8090", ":8090", "[::]:8090",
		"example.com:8090", "localhost:8090", "192.168.1.5:8090",
	}
	for _, addr := range bad {
		err := validateDashboardListen(addr, false)
		require.ErrorContains(t, err, "not a loopback", addr)

		require.NoError(t, validateDashboardListen(addr, true), addr)
	}

	// A malformed address is an error even with the escape hatch.
	require.Error(t, validateDashboardListen("8090", false))
	require.Error(t, validateDashboardListen("8090", true))

	// The check runs as part of config validation.
	cfg := NewConfig()
	cfg.Authenticator.Disable = true
	cfg.ListenAddr = "127.0.0.1:8081"
	cfg.Admin = &AdminConfig{DashboardListen: "0.0.0.0:1"}
	require.ErrorContains(t, cfg.validate(), "not a loopback")
	cfg.Admin.DashboardAllowNonLoopback = true
	require.NoError(t, cfg.validate())
}

// TestDashboardMountsDedicated asserts that a dedicated dashboard is not
// mounted on the main listener at all and is guarded on its own listener.
func TestDashboardMountsDedicated(t *testing.T) {
	t.Parallel()

	prio, fall, h := dashboardMounts(
		textHandler("api"), textHandler("dash"), true, false,
	)
	require.Empty(t, prio)
	require.Empty(t, fall)
	require.NotNil(t, h)

	serve := func(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	rec := serve(h, newGuardRequest("/", "127.0.0.1:1", nil))
	require.Equal(t, "dash", rec.Body.String())
	rec = serve(h, newGuardRequest(
		dashboardProxyPrefix+"stats", "127.0.0.1:1", nil,
	))
	require.Equal(t, "api", rec.Body.String())

	// Without the escape hatch a non-loopback peer is refused, and so is
	// a request relayed by a local reverse proxy.
	rec = serve(h, newGuardRequest("/", "203.0.113.9:1", nil))
	require.Equal(t, http.StatusForbidden, rec.Code)
	rec = serve(h, newGuardRequest("/", "127.0.0.1:1", map[string]string{
		"X-Forwarded-For": "203.0.113.9",
	}))
	require.Equal(t, http.StatusForbidden, rec.Code)

	// A loopback peer must also name this machine in the Host, on both
	// paths.
	for _, path := range []string{"/", dashboardProxyPrefix + "stats"} {
		for _, host := range allowedDashboardHosts {
			rec = serve(h, newGuardRequest(path, "127.0.0.1:1",
				map[string]string{"Host": host}))
			require.Equal(t, http.StatusOK, rec.Code,
				"host %q path %s", host, path)
		}

		refused := append(
			[]string{}, refusedDashboardHosts...,
		)
		refused = append(refused, nonLoopbackIPHosts...)
		for _, host := range refused {
			rec = serve(h, newGuardRequest(path, "127.0.0.1:1",
				map[string]string{"Host": host}))
			require.Equal(t, http.StatusForbidden, rec.Code,
				"host %q path %s", host, path)
		}
	}

	// With it, the peer check is dropped and any IP literal Host is
	// accepted, but a Host that is not an IP literal or localhost is
	// still refused.
	_, _, h = dashboardMounts(
		textHandler("api"), textHandler("dash"), true, true,
	)
	rec = serve(h, newGuardRequest("/", "203.0.113.9:1", nil))
	require.Equal(t, "dash", rec.Body.String())

	for _, host := range nonLoopbackIPHosts {
		rec = serve(h, newGuardRequest(dashboardProxyPrefix+"stats",
			"203.0.113.9:1", map[string]string{"Host": host}))
		require.Equal(t, "api", rec.Body.String(), "host %q", host)
	}
	for _, host := range refusedDashboardHosts {
		for _, peer := range []string{"127.0.0.1:1", "203.0.113.9:1"} {
			rec = serve(h, newGuardRequest(
				dashboardProxyPrefix+"stats", peer,
				map[string]string{"Host": host},
			))
			require.Equal(t, http.StatusForbidden, rec.Code,
				"host %q peer %s", host, peer)
		}
	}
}

// TestDashboardMountsMainGuard asserts that the dashboard handlers on the
// main listener check the peer and the Host themselves, and not only through
// their matchers.
func TestDashboardMountsMainGuard(t *testing.T) {
	t.Parallel()

	prio, fall, h := dashboardMounts(
		textHandler("api"), textHandler("dash"), false, false,
	)
	require.Nil(t, h)
	require.Len(t, prio, 1)
	require.Len(t, fall, 1)

	for _, svc := range []http.Handler{prio[0], fall[0]} {
		for _, host := range allowedDashboardHosts {
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, newGuardRequest(
				dashboardProxyPrefix+"stats", "127.0.0.1:1",
				map[string]string{"Host": host},
			))
			require.Equal(t, http.StatusOK, rec.Code, host)
		}

		refused := append([]string{}, refusedDashboardHosts...)
		refused = append(refused, nonLoopbackIPHosts...)
		for _, host := range refused {
			rec := httptest.NewRecorder()
			svc.ServeHTTP(rec, newGuardRequest(
				dashboardProxyPrefix+"stats", "127.0.0.1:1",
				map[string]string{"Host": host},
			))
			require.Equal(t, http.StatusForbidden, rec.Code, host)
		}

		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, newGuardRequest("/", "203.0.113.9:1", nil))
		require.Equal(t, http.StatusForbidden, rec.Code)
	}
}

func textHandler(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	})
}

// TestDashboardFallsThroughToStatic builds the real main proxy handler with
// the dashboard mounted on it and asserts that only direct loopback requests
// reach the dashboard, while every other request gets the static page or a
// 404.
func TestDashboardFallsThroughToStatic(t *testing.T) {
	t.Parallel()

	for _, withStatic := range []bool{true, false} {
		root := t.TempDir()
		err := os.WriteFile(
			filepath.Join(root, "index.html"), []byte("landing"),
			0o600,
		)
		require.NoError(t, err)

		cfg := &Config{
			ServeStatic:   withStatic,
			StaticRoot:    root,
			Authenticator: &AuthConfig{},
			HashMail:      &HashMailConfig{},
		}

		prio, fall, h := dashboardMounts(
			textHandler("admin-api"), textHandler("dashboard"),
			false, false,
		)
		require.Nil(t, h)

		prxy, _, err := createProxy(
			cfg, nil, nil, nil, nil, nil, nil, nil, nil, prio, fall,
		)
		require.NoError(t, err)

		do := func(path, peer string,
			hdrs map[string]string) *httptest.ResponseRecorder {

			rec := httptest.NewRecorder()
			prxy.ServeHTTP(rec, newGuardRequest(path, peer, hdrs))
			return rec
		}

		// A direct local request reaches the dashboard and its API
		// proxy.
		rec := do("/", "127.0.0.1:1", nil)
		require.Equal(t, "dashboard", rec.Body.String())
		rec = do(dashboardProxyPrefix+"stats", "[::1]:1", nil)
		require.Equal(t, "admin-api", rec.Body.String())

		// The same request relayed by a local reverse proxy, for
		// each forwarding header, must not.
		for _, hdr := range netutil.ForwardingHeaders {
			hdrs := map[string]string{hdr: "203.0.113.9"}

			for _, path := range []string{
				"/", "/services/",
				dashboardProxyPrefix + "stats",
			} {
				rec := do(path, "127.0.0.1:1", hdrs)
				require.NotContains(t, rec.Body.String(),
					"dashboard", "%s %s", hdr, path)
				require.NotContains(t, rec.Body.String(),
					"admin-api", "%s %s", hdr, path)
			}

			rec := do("/", "127.0.0.1:1", hdrs)
			if withStatic {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(),
					"landing")
			} else {
				require.Equal(t, http.StatusNotFound, rec.Code)
			}
		}

		// A direct local request that does not name this machine in
		// its Host is treated like any other request.
		for _, host := range append(
			[]string{"evil.example:8081", "127.0.0.1.evil.example",
				"user@127.0.0.1:8081", "", "203.0.113.9:8081"},
			refusedDashboardHosts...,
		) {
			hdrs := map[string]string{"Host": host}
			for _, path := range []string{
				"/", "/services/",
				dashboardProxyPrefix + "stats",
			} {
				rec := do(path, "127.0.0.1:1", hdrs)
				require.NotContains(t, rec.Body.String(),
					"dashboard", "%q %s", host, path)
				require.NotContains(t, rec.Body.String(),
					"admin-api", "%q %s", host, path)

				// It falls through rather than getting a 403.
				require.NotEqual(t, http.StatusForbidden,
					rec.Code, "%q %s", host, path)
			}

			rec := do("/", "127.0.0.1:1", hdrs)
			if withStatic {
				require.Contains(t, rec.Body.String(),
					"landing", host)
			} else {
				require.Equal(t, http.StatusNotFound,
					rec.Code, host)
			}
		}
		for _, host := range allowedDashboardHosts {
			hdrs := map[string]string{"Host": host}
			rec := do(dashboardProxyPrefix+"stats", "[::1]:1", hdrs)
			require.Equal(t, "admin-api", rec.Body.String(), host)
		}

		// A remote peer never reaches it either.
		rec = do("/", "203.0.113.9:1", nil)
		require.NotContains(t, rec.Body.String(), "dashboard")
		rec = do(dashboardProxyPrefix+"stats", "203.0.113.9:1", nil)
		require.NotContains(t, rec.Body.String(), "admin-api")
	}
}

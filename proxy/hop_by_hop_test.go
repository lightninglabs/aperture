package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/netutil"
	"github.com/stretchr/testify/require"
)

// TestConnectionHeadersRemovedFirst checks that the headers the Connection
// header names are removed before a request is handled, so aperture decides
// on the same headers the backend gets. A client that names its credential is
// then not authenticated, and a header the operator configured for the
// service still reaches the backend.
func TestConnectionHeadersRemovedFirst(t *testing.T) {
	t.Parallel()

	received := make(chan *http.Request, 10)
	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			received <- r.Clone(r.Context())
			w.WriteHeader(http.StatusNoContent)
		},
	))
	t.Cleanup(backend.Close)

	address := strings.TrimPrefix(backend.URL, "http://")
	services := []*Service{{
		Name:       "public",
		Address:    address,
		Protocol:   "http",
		Auth:       "off",
		HostRegexp: ".*",
		PathRegexp: "^/public$",
		Headers:    map[string]string{"X-Upstream-Key": "secret"},
	}, {
		Name:       "private",
		Address:    address,
		Protocol:   "http",
		Auth:       "on",
		HostRegexp: ".*",
		PathRegexp: "^/private$",
	}}
	p, err := New(auth.NewMockAuthenticator(), services, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	serve := func(path string, header http.Header) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "192.0.2.1:1234"
		req.Header = header

		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		return rec.Code
	}

	// A credential named in Connection is removed before
	// authentication, also in another case, among other tokens and on a
	// second Connection line.
	for _, tc := range []http.Header{
		{"Authorization": {"cred"}, "Connection": {"Authorization"}},
		{
			"Authorization": {"cred"},
			"Connection":    {"keep-alive, authorization"},
		},
		{
			"Authorization": {"cred"},
			"Connection":    {"keep-alive", "Authorization"},
		},
		{
			"Grpc-Metadata-Macaroon": {"cred"},
			"Connection":             {"Grpc-Metadata-Macaroon"},
		},
		{"Macaroon": {"cred"}, "Connection": {"close, MACAROON"}},
	} {
		require.Equal(
			t, http.StatusPaymentRequired, serve("/private", tc),
			"%v", tc,
		)
	}
	require.Empty(t, received)

	// A name that only contains a credential header's name leaves the
	// credential alone.
	require.Equal(t, http.StatusNoContent, serve("/private", http.Header{
		"Authorization":        {"cred"},
		"X-Authorization-Hint": {"hint"},
		"Connection":           {"X-Authorization-Hint"},
	}))
	backendRequest := <-received
	require.Equal(t, "cred", backendRequest.Header.Get("Authorization"))
	require.Empty(t, backendRequest.Header.Get("X-Authorization-Hint"))

	// Removing a forwarding header would hide that a reverse proxy
	// relayed the request, so naming one is refused, on any path and on
	// any Connection line.
	for _, name := range netutil.ForwardingHeaders {
		for _, path := range []string{"/private", "/public"} {
			for _, connection := range [][]string{
				{"keep-alive, " + strings.ToLower(name)},
				{"keep-alive", strings.ToLower(name)},
			} {
				require.Equal(t, http.StatusBadRequest, serve(
					path, http.Header{
						"Authorization": {"cred"},
						name:            {"198.51.100.7"},
						"Connection":    connection,
					},
				), "%s %s %v", path, name, connection)
			}
		}
	}
	require.Empty(t, received)

	// A header the operator configured for the service is set after the
	// client's Connection header was handled, so it reaches the backend.
	require.Equal(t, http.StatusNoContent, serve("/public", http.Header{
		"Connection": {"X-Upstream-Key"},
	}))
	backendRequest = <-received
	require.Equal(t, "secret", backendRequest.Header.Get("X-Upstream-Key"))
}

// TestRemoveConnectionHeaders checks which headers and Connection tokens are
// removed and which are kept.
func TestRemoveConnectionHeaders(t *testing.T) {
	t.Parallel()

	header := http.Header{
		"Connection": {
			"keep-alive, X-One", " Upgrade ,, x-two", "TE, close",
		},
		"Upgrade":       {"websocket"},
		"X-One":         {"1"},
		"X-Two":         {"2"},
		"X-Three":       {"3"},
		"Authorization": {"cred"},
	}
	removeConnectionHeaders(header)

	require.Equal(t, http.Header{
		"Connection":    {"keep-alive, Upgrade, TE, close"},
		"Upgrade":       {"websocket"},
		"X-Three":       {"3"},
		"Authorization": {"cred"},
	}, header)

	header = http.Header{"Connection": {"X-One"}, "X-One": {"1"}}
	removeConnectionHeaders(header)
	require.Empty(t, header)

	// A repeated standard token is kept once, whatever its case.
	header = http.Header{
		"Connection": {"close, Close, keep-alive", "CLOSE,keep-alive"},
	}
	removeConnectionHeaders(header)
	require.Equal(t, http.Header{
		"Connection": {"close, keep-alive"},
	}, header)
}

// TestConnectionScanAllocations checks that scanning a long Connection header
// doesn't allocate a slice of its tokens. The header is read before the
// request is authenticated, so a client controls its size.
func TestConnectionScanAllocations(t *testing.T) {
	header := http.Header{
		"Connection": {strings.Repeat("x-unknown, close, ", 10_000)},
	}

	allocs := testing.AllocsPerRun(10, func() {
		connectionNamesForwardingHeader(header)
	})
	require.Zero(t, allocs)
}

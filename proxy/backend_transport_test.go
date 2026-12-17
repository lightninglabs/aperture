package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/pricer"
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
		nil, false, time.Second, 200*time.Millisecond,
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
	backend, ok := fixing.next.(*backendRoundTripper)
	require.True(t, ok)
	require.Contains(t, backend.verified, "127.0.0.1:1")
	transport := backend.verified["127.0.0.1:1"].current.Load()

	// Certificates are verified, and no transport exists that would skip
	// it, since no service asked for that.
	require.False(t, transport.TLSClientConfig.InsecureSkipVerify)
	require.False(t, backend.other.TLSClientConfig.InsecureSkipVerify)
	require.Nil(t, backend.unverified)
	require.Empty(t, backend.skipVerify)
	require.Empty(t, transport.TLSClientConfig.ServerName)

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

// TestBackendCertificateVerification checks that a request is only sent to an
// https backend whose certificate verifies, against the system roots or the
// service's tlscertpath, unless the service turned verification off.
func TestBackendCertificateVerification(t *testing.T) {
	t.Parallel()

	const credential = "Bearer upstream-api-key"

	tests := []struct {
		name string

		// trustCert sets the service's tlscertpath to the backend's
		// certificate.
		trustCert bool

		// otherHost gives the backend a certificate that is not valid
		// for the backend's address.
		otherHost bool

		// skipVerify sets the service's tlsskipverify.
		skipVerify bool

		// served is whether the backend's response reaches the client.
		served bool
	}{{
		name: "untrusted certificate is refused",
	}, {
		name:      "certificate in tlscertpath is accepted",
		trustCert: true,
		served:    true,
	}, {
		name:      "certificate in tlscertpath for another host is refused",
		trustCert: true,
		otherHost: true,
	}, {
		name:       "tlsskipverify accepts any certificate",
		skipVerify: true,
		served:     true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// A TLS backend whose certificate no system root has
			// signed.
			var requests atomic.Int32
			backend := httptest.NewUnstartedServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					_, _ = io.WriteString(
						w, r.Header.Get("Authorization"),
					)
				},
			))
			if tc.otherHost {
				backend.TLS = &tls.Config{
					Certificates: []tls.Certificate{
						selfSignedCert(
							t, "other.example",
						),
					},
				}
			}
			backend.StartTLS()
			t.Cleanup(backend.Close)

			service := &Service{
				Name:       "svc",
				Auth:       "off",
				HostRegexp: ".*",
				PathRegexp: ".*",
				Address: strings.TrimPrefix(
					backend.URL, "https://",
				),
				Protocol:      "https",
				TLSSkipVerify: tc.skipVerify,
				Headers: map[string]string{
					"Authorization": credential,
				},
			}
			if tc.trustCert {
				service.TLSCertPath = writeCert(t, backend)
			}

			p, err := New(
				auth.NewMockAuthenticator(), []*Service{service},
				nil, nil,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, p.Close())
			})

			req := httptest.NewRequest(
				http.MethodGet, "http://proxy/path", nil,
			)
			req.RemoteAddr = testRemoteAddr
			recorder := httptest.NewRecorder()
			p.ServeHTTP(recorder, req)

			if !tc.served {
				// The handshake fails, so the request and its
				// configured credential are never sent.
				require.Equal(
					t, http.StatusBadGateway, recorder.Code,
				)
				require.Zero(t, requests.Load())
				require.Empty(t, recorder.Body.String())

				return
			}

			require.Equal(t, http.StatusOK, recorder.Code)
			require.EqualValues(t, 1, requests.Load())
			require.Equal(t, credential, recorder.Body.String())
		})
	}
}

// TestBackendCertificateVerificationUpdate checks that a change of a
// service's tlsskipverify at runtime applies to the next request.
func TestBackendCertificateVerificationUpdate(t *testing.T) {
	t.Parallel()

	backend := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	t.Cleanup(backend.Close)

	services := func(skipVerify bool) []*Service {
		return []*Service{{
			Name:          "svc",
			Auth:          "off",
			HostRegexp:    ".*",
			PathRegexp:    ".*",
			Address:       strings.TrimPrefix(backend.URL, "https://"),
			Protocol:      "https",
			TLSSkipVerify: skipVerify,
		}}
	}

	p, err := New(auth.NewMockAuthenticator(), services(true), nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	get := func() int {
		req := httptest.NewRequest(
			http.MethodGet, "http://proxy/path", nil,
		)
		req.RemoteAddr = testRemoteAddr
		recorder := httptest.NewRecorder()
		p.ServeHTTP(recorder, req)

		return recorder.Code
	}

	require.Equal(t, http.StatusOK, get())

	// The first request left an open connection to the backend that was
	// not verified. It must not be used once verification is on.
	require.NoError(t, p.UpdateServices(services(false)))
	require.Equal(t, http.StatusBadGateway, get())

	require.NoError(t, p.UpdateServices(services(true)))
	require.Equal(t, http.StatusOK, get())
}

// selfSignedCert returns a self-signed certificate that is valid for the given
// host name or IP only.
func selfSignedCert(t *testing.T, host string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, template, &key.PublicKey, key,
	)
	require.NoError(t, err)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

// writeCert writes the certificate of a TLS test server to a PEM file and
// returns its path.
func writeCert(t *testing.T, server *httptest.Server) string {
	t.Helper()

	certPath := filepath.Join(t.TempDir(), "backend.cert")
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: server.Certificate().Raw,
	})
	require.NoError(t, os.WriteFile(certPath, certPEM, 0600))

	return certPath
}

// TestSkipVerifyAddresses checks that a backend address is only left
// unverified if every service that names it turned verification off.
func TestSkipVerifyAddresses(t *testing.T) {
	t.Parallel()

	services := []*Service{{
		Name:          "skipped",
		Address:       "10.0.0.1:443",
		Protocol:      "https",
		TLSSkipVerify: true,
	}, {
		Name:          "shared, skipped",
		Address:       "10.0.0.2:443",
		Protocol:      "https",
		TLSSkipVerify: true,
	}, {
		Name:     "shared, verified",
		Address:  "10.0.0.2:443",
		Protocol: "https",
	}, {
		Name:     "verified",
		Address:  "10.0.0.3:443",
		Protocol: "https",
	}, {
		// A plain http service does not use TLS, so it neither
		// skips nor verifies a certificate.
		Name:          "http, skipped",
		Address:       "10.0.0.4:443",
		Protocol:      "http",
		TLSSkipVerify: true,
	}, {
		Name:     "http, shared with skipped",
		Address:  "10.0.0.1:443",
		Protocol: "http",
	}}

	require.Equal(
		t, map[string]struct{}{"10.0.0.1:443": {}},
		skipVerifyAddresses(services),
	)

	// The other order gives the same answer.
	services[1], services[2] = services[2], services[1]
	require.Equal(
		t, map[string]struct{}{"10.0.0.1:443": {}},
		skipVerifyAddresses(services),
	)
}

// TestCertPoolSystemRoots checks that a backend is verified against the system
// roots and the certificates of its address, and that adding those does not
// change the roots the other addresses use.
func TestCertPoolSystemRoots(t *testing.T) {
	t.Parallel()

	system, err := x509.SystemCertPool()
	require.NoError(t, err)

	roots := systemRoots()
	require.True(t, roots.Equal(system))

	pool, err := certPool(roots, nil)
	require.NoError(t, err)
	require.True(t, pool.Equal(system))

	backend := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	t.Cleanup(backend.Close)

	certs, err := readCertFiles([]string{writeCert(t, backend)})
	require.NoError(t, err)
	pool, err = certPool(roots, certs)
	require.NoError(t, err)
	require.False(t, pool.Equal(system))
	require.True(t, roots.Equal(system))
}

// TestBackendRoundTripperRoots checks that a backend is verified against the
// roots the round tripper is given, which UpdateServices loads once for all
// backend addresses.
func TestBackendRoundTripperRoots(t *testing.T) {
	t.Parallel()

	backend := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	t.Cleanup(backend.Close)

	// The roots have the backend's certificate, and its service names
	// none.
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())

	transport, err := newBackendRoundTripper([]*Service{{
		Name:     "svc",
		Address:  backendAddress(backend),
		Protocol: "https",
	}}, roots, time.Second, time.Second)
	require.NoError(t, err)
	t.Cleanup(transport.CloseIdleConnections)

	req, err := http.NewRequest(http.MethodGet, backend.URL, nil)
	require.NoError(t, err)
	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// TestBackendCertificatePerAddress checks that the certificate named by a
// service is only trusted for the backend at that service's address.
func TestBackendCertificatePerAddress(t *testing.T) {
	t.Parallel()

	// Both backends have the same certificate, which is valid for their
	// IP. Only the first service names it.
	cert := selfSignedCert(t, "127.0.0.1")
	newBackend := func() *httptest.Server {
		backend := httptest.NewUnstartedServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {},
		))
		backend.TLS = &tls.Config{
			Certificates: []tls.Certificate{cert},
		}
		backend.StartTLS()
		t.Cleanup(backend.Close)

		return backend
	}
	first, second := newBackend(), newBackend()

	service := func(name string, backend *httptest.Server,
		certPath string) *Service {

		return &Service{
			Name:        name,
			Auth:        "off",
			HostRegexp:  ".*",
			PathRegexp:  "^/" + name + "$",
			Address:     backendAddress(backend),
			Protocol:    "https",
			TLSCertPath: certPath,
		}
	}

	p, err := New(auth.NewMockAuthenticator(), []*Service{
		service("first", first, writeCert(t, first)),
		service("second", second, ""),
	}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	require.Equal(t, http.StatusOK, proxyGet(p, "/first").Code)
	require.Equal(t, http.StatusBadGateway, proxyGet(p, "/second").Code)
}

// TestUpdateServicesClosesIdleConnections checks that an update closes the
// idle connections of the transports it replaces.
func TestUpdateServicesClosesIdleConnections(t *testing.T) {
	t.Parallel()

	var closed atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	services := []*Service{{
		Name:        "svc",
		Auth:        "off",
		HostRegexp:  ".*",
		PathRegexp:  ".*",
		Address:     backendAddress(backend),
		Protocol:    "https",
		TLSCertPath: writeCert(t, backend),
	}}
	p, err := New(auth.NewMockAuthenticator(), services, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	// The request leaves an idle connection to the backend.
	require.Equal(t, http.StatusOK, proxyGet(p, "/path").Code)
	require.Zero(t, closed.Load())

	require.NoError(t, p.UpdateServices(services))
	require.Eventually(t, func() bool {
		return closed.Load() == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// TestValidateBackendTLSChange checks that a change of the services of a
// running proxy is refused if it leaves services with and without
// tlsskipverify at one address, or takes the tlscertpath or tlsservername of
// an address away from the services still there.
func TestValidateBackendTLSChange(t *testing.T) {
	t.Parallel()

	service := func(name, address, protocol string,
		skipVerify bool) *Service {

		return &Service{
			Name:          name,
			Address:       address,
			Protocol:      protocol,
			TLSSkipVerify: skipVerify,
		}
	}
	skipped := service("skipped", "10.0.0.1:443", "https", true)

	// The config service sets the certificate that the admin service at
	// its address uses too.
	withCert := func(protocol string) *Service {
		return &Service{
			Name:        "config",
			Address:     "10.0.0.3:443",
			Protocol:    protocol,
			TLSCertPath: "config.cert",
		}
	}
	admin := service("admin", "10.0.0.3:443", "https", false)

	tests := []struct {
		name    string
		current []*Service
		updated []*Service
		err     string
	}{{
		name:    "a verified service at a skipped address",
		current: []*Service{skipped},
		updated: []*Service{
			skipped,
			service("added", "10.0.0.1:443", "https", false),
		},
		err: `services ["skipped"] set tlsskipverify for the ` +
			`backend 10.0.0.1:443 and services ["added"] do not: ` +
			`the services of an address must all set it or all not`,
	}, {
		name: "a service moved to a skipped address",
		current: []*Service{
			skipped,
			service("moved", "10.0.0.2:443", "https", false),
		},
		updated: []*Service{
			skipped,
			service("moved", "10.0.0.1:443", "https", false),
		},
		err: `services ["skipped"] set tlsskipverify for the ` +
			`backend 10.0.0.1:443 and services ["moved"] do not: ` +
			`the services of an address must all set it or all not`,
	}, {
		name:    "an http service at a skipped address",
		current: []*Service{skipped},
		updated: []*Service{
			skipped,
			service("added", "10.0.0.1:443", "http", false),
		},
	}, {
		name:    "a verified service at another address",
		current: []*Service{skipped},
		updated: []*Service{
			skipped,
			service("added", "10.0.0.2:443", "https", false),
		},
	}, {
		name: "an address that already mixed them",
		current: []*Service{
			skipped,
			service("verified", "10.0.0.1:443", "https", false),
		},
		updated: []*Service{
			skipped,
			service("verified", "10.0.0.1:443", "https", false),
			service("added", "10.0.0.2:443", "https", false),
		},
	}, {
		name:    "the only tlscertpath of an address deleted",
		current: []*Service{withCert("https"), admin},
		updated: []*Service{admin},
		err: `services ["admin"] at the https backend 10.0.0.3:443 ` +
			`use the tlscertpath of services ["config"]: change ` +
			`or delete them first`,
	}, {
		name:    "the only tlscertpath of an address switched to http",
		current: []*Service{withCert("https"), admin},
		updated: []*Service{withCert("http"), admin},
		err: `services ["admin"] at the https backend 10.0.0.3:443 ` +
			`use the tlscertpath of services ["config"]: change ` +
			`or delete them first`,
	}, {
		name:    "a tlscertpath deleted with its address",
		current: []*Service{withCert("https"), admin},
		updated: []*Service{},
	}, {
		name:    "a tlscertpath deleted after the services using it",
		current: []*Service{withCert("https")},
		updated: []*Service{},
	}, {
		name: "a tlscertpath deleted while another stays",
		current: []*Service{
			withCert("https"), admin,
			{
				Name:        "second",
				Address:     "10.0.0.3:443",
				Protocol:    "https",
				TLSCertPath: "second.cert",
			},
		},
		updated: []*Service{
			admin,
			{
				Name:        "second",
				Address:     "10.0.0.3:443",
				Protocol:    "https",
				TLSCertPath: "second.cert",
			},
		},
	}, {
		name: "the only tlsservername of an address deleted",
		current: []*Service{
			{
				Name:          "named",
				Address:       "10.0.0.4:443",
				Protocol:      "https",
				TLSServerName: "lnd-alice",
			},
			service("admin", "10.0.0.4:443", "https", false),
		},
		updated: []*Service{
			service("admin", "10.0.0.4:443", "https", false),
		},
		err: `services ["admin"] at the https backend 10.0.0.4:443 ` +
			`use the tlsservername of services ["named"]: change ` +
			`or delete them first`,
	}, {
		name:    "the checks UpdateServices makes",
		current: []*Service{skipped},
		updated: []*Service{
			service("skipped", "10.0.0.1:443", "http", true),
		},
		err: `service "skipped": tlsskipverify is only valid with ` +
			`protocol https`,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := ValidateBackendTLSChange(tc.current, tc.updated)
			if tc.err == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.err)
			}
		})
	}
}

// TestSkipVerifyProtocol checks that tlsskipverify is refused on a service that
// is not reached over https, when the services are loaded and on an update.
func TestSkipVerifyProtocol(t *testing.T) {
	t.Parallel()

	const errSkipVerify = `service "plain": tlsskipverify is only ` +
		`valid with protocol https`

	plain := func(protocol string) *Service {
		return &Service{
			Name:          "plain",
			Auth:          "off",
			HostRegexp:    ".*",
			Address:       "10.0.0.1:80",
			Protocol:      protocol,
			TLSSkipVerify: true,
		}
	}

	for _, protocol := range []string{"http", ""} {
		_, err := New(
			auth.NewMockAuthenticator(),
			[]*Service{plain(protocol)}, nil, nil,
		)
		require.EqualError(t, err, errSkipVerify)
	}

	p, err := New(
		auth.NewMockAuthenticator(), []*Service{plain("https")}, nil,
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	require.EqualError(
		t, p.UpdateServices([]*Service{plain("http")}), errSkipVerify,
	)

	// The TLS options are checked before any service is prepared, so a
	// dynamic pricer is not set up for a set that is refused.
	priced := &Service{
		Name:       "priced",
		Auth:       "off",
		HostRegexp: ".*",
		Address:    "10.0.0.2:443",
		Protocol:   "https",
		DynamicPrice: pricer.Config{
			Enabled:     true,
			GRPCAddress: "127.0.0.1:1",
			TLSCertPath: filepath.Join(t.TempDir(), "missing"),
		},
	}
	require.EqualError(
		t, p.UpdateServices([]*Service{priced, plain("http")}),
		errSkipVerify,
	)
}

// newNamedTLSBackend starts a TLS backend whose certificate is valid for the
// given host name only, and returns it with the path of its certificate. The
// backend answers with the TLS server name and HTTP version it was reached
// with.
func newNamedTLSBackend(t *testing.T, host string,
	http2 bool) (*httptest.Server, string) {

	t.Helper()

	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(
				w, r.TLS.ServerName+" "+r.Proto,
			)
		},
	))
	backend.EnableHTTP2 = http2
	backend.TLS = &tls.Config{
		Certificates: []tls.Certificate{selfSignedCert(t, host)},
	}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	return backend, writeCert(t, backend)
}

// backendAddress returns the address of a TLS test server, which is an IP.
func backendAddress(backend *httptest.Server) string {
	return strings.TrimPrefix(backend.URL, "https://")
}

// proxyGet sends a GET request for the given path through the proxy and
// returns the recorded response.
func proxyGet(p *Proxy, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "http://proxy"+path, nil)
	req.RemoteAddr = testRemoteAddr
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	return recorder
}

// TestBackendServerName checks that a backend reached by an IP that its
// certificate does not cover is verified for the service's tlsservername.
func TestBackendServerName(t *testing.T) {
	t.Parallel()

	const certHost = "backend.example"

	tests := []struct {
		name string

		// serverName is the service's tlsservername.
		serverName string

		// http2 lets the backend speak HTTP/2, as a gRPC backend does.
		http2 bool

		// served is whether the backend's response reaches the client.
		served bool
	}{{
		name: "certificate not valid for the address is refused",
	}, {
		name:       "tlsservername the certificate is valid for",
		serverName: certHost,
		served:     true,
	}, {
		name:       "tlsservername over HTTP/2",
		serverName: certHost,
		http2:      true,
		served:     true,
	}, {
		name:       "wrong tlsservername is refused",
		serverName: "other.example",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			backend, certPath := newNamedTLSBackend(
				t, certHost, tc.http2,
			)

			p, err := New(auth.NewMockAuthenticator(), []*Service{{
				Name:          "svc",
				Auth:          "off",
				HostRegexp:    ".*",
				PathRegexp:    ".*",
				Address:       backendAddress(backend),
				Protocol:      "https",
				TLSCertPath:   certPath,
				TLSServerName: tc.serverName,
			}}, nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, p.Close())
			})

			recorder := proxyGet(p, "/path")
			if !tc.served {
				require.Equal(
					t, http.StatusBadGateway, recorder.Code,
				)
				require.Empty(t, recorder.Body.String())

				return
			}

			// The name is also sent to the backend as the TLS
			// server name.
			proto := "HTTP/1.1"
			if tc.http2 {
				proto = "HTTP/2.0"
			}
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(
				t, certHost+" "+proto, recorder.Body.String(),
			)
		})
	}
}

// TestBackendServerNamePerService checks that a service's tlsservername is
// only used for the backend of that service.
func TestBackendServerNamePerService(t *testing.T) {
	t.Parallel()

	const certHost = "backend.example"

	// Two backends with a certificate for the same name, and one with the
	// test server's own certificate, which is valid for its IP.
	named, namedCert := newNamedTLSBackend(t, certHost, false)
	unnamed, unnamedCert := newNamedTLSBackend(t, certHost, false)
	plain := httptest.NewTLSServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	t.Cleanup(plain.Close)

	service := func(name string, backend *httptest.Server,
		certPath, serverName string) *Service {

		return &Service{
			Name:          name,
			Auth:          "off",
			HostRegexp:    ".*",
			PathRegexp:    "^/" + name + "$",
			Address:       backendAddress(backend),
			Protocol:      "https",
			TLSCertPath:   certPath,
			TLSServerName: serverName,
		}
	}

	p, err := New(auth.NewMockAuthenticator(), []*Service{
		service("named", named, namedCert, certHost),
		service("unnamed", unnamed, unnamedCert, ""),
		service("plain", plain, writeCert(t, plain), ""),
	}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	require.Equal(t, http.StatusOK, proxyGet(p, "/named").Code)

	// The name of the first service is not used for the second, so its
	// certificate is still checked for its IP, and refused.
	require.Equal(t, http.StatusBadGateway, proxyGet(p, "/unnamed").Code)

	// A backend that is verified for its address still is.
	require.Equal(t, http.StatusOK, proxyGet(p, "/plain").Code)
}

// TestBackendServerNameInherited checks that a service without TLS options,
// such as one created through the admin API or loaded from the database, is
// verified for the tlsservername of the config service at its address.
func TestBackendServerNameInherited(t *testing.T) {
	t.Parallel()

	const certHost = "backend.example"

	backend, certPath := newNamedTLSBackend(t, certHost, false)

	p, err := New(auth.NewMockAuthenticator(), []*Service{{
		Name:          "config",
		Auth:          "off",
		HostRegexp:    ".*",
		PathRegexp:    "^/config$",
		Address:       backendAddress(backend),
		Protocol:      "https",
		TLSCertPath:   certPath,
		TLSServerName: certHost,
	}, {
		Name:       "database",
		Auth:       "off",
		HostRegexp: ".*",
		PathRegexp: "^/database$",
		Address:    backendAddress(backend),
		Protocol:   "https",
	}}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	for _, path := range []string{"/config", "/database"} {
		recorder := proxyGet(p, path)
		require.Equal(t, http.StatusOK, recorder.Code)
		require.Equal(
			t, certHost+" HTTP/1.1", recorder.Body.String(),
		)
	}
}

// TestBackendServerNameConfig checks that a tlsservername that cannot be used
// is refused when the services are loaded, and on a later update.
func TestBackendServerNameConfig(t *testing.T) {
	t.Parallel()

	service := func(name, address, serverName string,
		skipVerify bool) *Service {

		return &Service{
			Name:          name,
			Auth:          "off",
			HostRegexp:    ".*",
			Address:       address,
			Protocol:      "https",
			TLSServerName: serverName,
			TLSSkipVerify: skipVerify,
		}
	}
	plain := func(service *Service, protocol string) *Service {
		service.Protocol = protocol

		return service
	}

	// A service whose dynamic pricer cannot be set up, to check that the
	// names are checked before any pricer is.
	priced := service("priced", "10.0.0.9:443", "", false)
	priced.DynamicPrice = pricer.Config{
		Enabled:     true,
		GRPCAddress: "127.0.0.1:1",
		TLSCertPath: filepath.Join(t.TempDir(), "missing"),
	}

	tests := []struct {
		name     string
		services []*Service
		err      string
	}{{
		name: "tlsservername on an http service",
		services: []*Service{plain(
			service("a", "10.0.0.1:80", "a.example", false),
			"http",
		)},
		err: `service "a": tlsservername is only valid with ` +
			`protocol https`,
	}, {
		name: "tlsservername without a protocol",
		services: []*Service{plain(
			service("a", "10.0.0.1:80", "a.example", false), "",
		)},
		err: `service "a": tlsservername is only valid with ` +
			`protocol https`,
	}, {
		name: "an http service at a named address",
		services: []*Service{
			plain(service("a", "10.0.0.1:443", "", false), "http"),
			service("b", "10.0.0.1:443", "b.example", false),
		},
	}, {
		name: "names checked before a pricer is set up",
		services: []*Service{
			priced,
			service("a", "10.0.0.1:443", "a.example", false),
			service("b", "10.0.0.1:443", "b.example", false),
		},
		err: `services "a" and "b" have the address 10.0.0.1:443 ` +
			`but a different tlsservername`,
	}, {
		name: "tlsservername with tlsskipverify",
		services: []*Service{
			service("a", "10.0.0.1:443", "a.example", true),
		},
		err: `service "a": tlsservername and tlsskipverify ` +
			`cannot both be set`,
	}, {
		name: "different names for one address",
		services: []*Service{
			service("a", "10.0.0.1:443", "a.example", false),
			service("b", "10.0.0.1:443", "b.example", false),
		},
		err: `services "a" and "b" have the address 10.0.0.1:443 ` +
			`but a different tlsservername`,
	}, {
		name: "a name and no name for one address",
		services: []*Service{
			service("a", "10.0.0.1:443", "", false),
			service("b", "10.0.0.1:443", "b.example", false),
			service("c", "10.0.0.1:443", "", false),
		},
	}, {
		name: "different names and no name for one address",
		services: []*Service{
			service("a", "10.0.0.1:443", "", false),
			service("b", "10.0.0.1:443", "b.example", false),
			service("c", "10.0.0.1:443", "c.example", false),
		},
		err: `services "b" and "c" have the address 10.0.0.1:443 ` +
			`but a different tlsservername`,
	}, {
		name: "the same name for one address",
		services: []*Service{
			service("a", "10.0.0.1:443", "a.example", false),
			service("b", "10.0.0.1:443", "a.example", false),
		},
	}, {
		name: "a name and tlsskipverify for one address",
		services: []*Service{
			service("a", "10.0.0.1:443", "", true),
			service("b", "10.0.0.1:443", "b.example", false),
		},
	}, {
		name: "different names for different addresses",
		services: []*Service{
			service("a", "10.0.0.1:443", "a.example", false),
			service("b", "10.0.0.2:443", "b.example", false),
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			loaded, err := New(
				auth.NewMockAuthenticator(), tc.services, nil,
				nil,
			)
			if tc.err == "" {
				require.NoError(t, err)
				require.NoError(t, loaded.Close())
			} else {
				require.EqualError(t, err, tc.err)
			}

			// The admin API changes the services of a running
			// proxy, which is checked the same way.
			p, err := New(
				auth.NewMockAuthenticator(), []*Service{
					service("c", "10.0.0.3:443", "", false),
				}, nil, nil,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, p.Close())
			})

			err = p.UpdateServices(tc.services)
			if tc.err == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.err)
			}
		})
	}
}

// TestBackendServerNamePool checks that a backend with a tlsservername only
// trusts the certificates of the https services with its address.
func TestBackendServerNamePool(t *testing.T) {
	t.Parallel()

	const certHost = "lnd-alice"

	tests := []struct {
		name string

		// protocol is the protocol of the other service that names
		// the backend's certificate.
		protocol string

		// sameAddress puts the other service at the backend's address.
		sameAddress bool

		// served is whether the backend's response reaches the client.
		served bool
	}{{
		name:     "certificate of a service at another address",
		protocol: "https",
	}, {
		name:        "certificate of an http service at the address",
		protocol:    "http",
		sameAddress: true,
	}, {
		name:        "certificate of an https service at the address",
		protocol:    "https",
		sameAddress: true,
		served:      true,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Both certificates are for the same name. The service
			// trusts the first, and the backend has the second.
			_, firstCert := newNamedTLSBackend(t, certHost, false)
			backend, backendCert := newNamedTLSBackend(
				t, certHost, false,
			)

			named := &Service{
				Name:          "named",
				Auth:          "off",
				HostRegexp:    ".*",
				PathRegexp:    "^/named$",
				Address:       backendAddress(backend),
				Protocol:      "https",
				TLSCertPath:   firstCert,
				TLSServerName: certHost,
			}
			other := &Service{
				Name:        "other",
				Auth:        "off",
				HostRegexp:  ".*",
				PathRegexp:  "^/other$",
				Address:     "127.0.0.1:1",
				Protocol:    tc.protocol,
				TLSCertPath: backendCert,
			}
			if tc.sameAddress {
				other.Address = named.Address
				if tc.protocol == "https" {
					other.TLSServerName = certHost
				}
			}

			p, err := New(
				auth.NewMockAuthenticator(),
				[]*Service{named, other}, nil, nil,
			)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, p.Close())
			})

			code := proxyGet(p, "/named").Code
			if tc.served {
				require.Equal(t, http.StatusOK, code)
			} else {
				require.Equal(t, http.StatusBadGateway, code)
			}
		})
	}
}

// newRotatingTLSBackend starts a TLS backend that presents the certificate
// held by cert at each handshake, so a test can replace it.
func newRotatingTLSBackend(t *testing.T,
	cert *atomic.Pointer[tls.Certificate]) *httptest.Server {

	t.Helper()

	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	backend.TLS = &tls.Config{
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config,
			error) {

			return &tls.Config{
				Certificates: []tls.Certificate{*cert.Load()},
			}, nil
		},
	}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	return backend
}

// writeCertFile writes the given certificate to a PEM file at path.
func writeCertFile(t *testing.T, path string, cert tls.Certificate) {
	t.Helper()

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Certificate[0],
	})
	require.NoError(t, os.WriteFile(path, certPEM, 0600))
}

// TestBackendCertificateRotation checks that a backend that replaced its
// certificate, and the tlscertpath file with it, is trusted again without a
// restart.
func TestBackendCertificateRotation(t *testing.T) {
	t.Parallel()

	first := selfSignedCert(t, "127.0.0.1")
	var current atomic.Pointer[tls.Certificate]
	current.Store(&first)
	backend := newRotatingTLSBackend(t, &current)

	certPath := filepath.Join(t.TempDir(), "tls.cert")
	writeCertFile(t, certPath, first)

	p, err := New(auth.NewMockAuthenticator(), []*Service{{
		Name:        "svc",
		Auth:        "off",
		HostRegexp:  ".*",
		PathRegexp:  ".*",
		Address:     backendAddress(backend),
		Protocol:    "https",
		TLSCertPath: certPath,
	}}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	require.Equal(t, http.StatusOK, proxyGet(p, "/path").Code)

	// The backend replaces its certificate and the file, as lnd does
	// when it regenerates an expired one, and its restart ends the open
	// connection.
	second := selfSignedCert(t, "127.0.0.1")
	current.Store(&second)
	writeCertFile(t, certPath, second)
	backend.CloseClientConnections()

	// The first request after that fails to verify, and the file is read
	// again for the requests that follow.
	require.Equal(t, http.StatusBadGateway, proxyGet(p, "/path").Code)
	require.Equal(t, http.StatusOK, proxyGet(p, "/path").Code)
}

// TestAddressTransportReload checks when the certificate files of a backend
// address are read again, and that files that cannot be used keep the current
// transport.
func TestAddressTransportReload(t *testing.T) {
	t.Parallel()

	first := selfSignedCert(t, "127.0.0.1")
	var current atomic.Pointer[tls.Certificate]
	current.Store(&first)
	backend := newRotatingTLSBackend(t, &current)

	certPath := filepath.Join(t.TempDir(), "tls.cert")
	writeCertFile(t, certPath, first)

	b, err := newBackendRoundTripper([]*Service{{
		Name:        "svc",
		Address:     backendAddress(backend),
		Protocol:    "https",
		TLSCertPath: certPath,
	}}, x509.NewCertPool(), time.Second, time.Second)
	require.NoError(t, err)
	t.Cleanup(b.CloseIdleConnections)
	a := b.verified[backendAddress(backend)]

	get := func() error {
		req, err := http.NewRequest(http.MethodGet, backend.URL, nil)
		require.NoError(t, err)

		resp, err := a.RoundTrip(req)
		if err == nil {
			require.NoError(t, resp.Body.Close())
		}

		return err
	}
	require.NoError(t, get())

	start := a.current.Load()
	now := time.Now()

	// An unchanged file keeps the transport.
	a.reloadCerts(now)
	require.Same(t, start, a.current.Load())

	// So do a file that holds no certificate and a missing file, and
	// requests still go through.
	require.NoError(t, os.WriteFile(certPath, []byte("not a cert"), 0600))
	a.reloadCerts(now.Add(certReloadInterval))
	require.Same(t, start, a.current.Load())
	require.NoError(t, get())

	require.NoError(t, os.Remove(certPath))
	a.reloadCerts(now.Add(2 * certReloadInterval))
	require.Same(t, start, a.current.Load())
	require.NoError(t, get())

	// A changed file is not read again within the interval after the last
	// read.
	second := selfSignedCert(t, "127.0.0.1")
	writeCertFile(t, certPath, second)
	a.reloadCerts(now.Add(3*certReloadInterval - time.Second))
	require.Same(t, start, a.current.Load())

	// After it, it is, and the new transport trusts the new certificate
	// only.
	a.reloadCerts(now.Add(3 * certReloadInterval))
	require.NotSame(t, start, a.current.Load())

	// Reading the new file again keeps the new transport.
	rotated := a.current.Load()
	a.reloadCerts(now.Add(4 * certReloadInterval))
	require.Same(t, rotated, a.current.Load())

	var verifyErr *tls.CertificateVerificationError
	require.ErrorAs(t, get(), &verifyErr)

	current.Store(&second)
	backend.CloseClientConnections()
	require.NoError(t, get())
}

// TestAddressTransportReloadOnVerifyError checks that the certificate files
// are only read again after a request whose backend certificate failed to
// verify, and then not again for each such request.
func TestAddressTransportReloadOnVerifyError(t *testing.T) {
	t.Parallel()

	// Nothing listens at the first address, and the second has a
	// certificate the service does not name.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := lis.Addr().String()
	require.NoError(t, lis.Close())

	untrusted := selfSignedCert(t, "127.0.0.1")
	var current atomic.Pointer[tls.Certificate]
	current.Store(&untrusted)
	backend := newRotatingTLSBackend(t, &current)

	certPath := filepath.Join(t.TempDir(), "tls.cert")
	writeCertFile(t, certPath, selfSignedCert(t, "127.0.0.1"))

	service := func(name, address string) *Service {
		return &Service{
			Name:        name,
			Address:     address,
			Protocol:    "https",
			TLSCertPath: certPath,
		}
	}
	b, err := newBackendRoundTripper([]*Service{
		service("closed", closedAddr),
		service("untrusted", backendAddress(backend)),
	}, x509.NewCertPool(), time.Second, time.Second)
	require.NoError(t, err)
	t.Cleanup(b.CloseIdleConnections)

	lastReload := func(address string) time.Time {
		a := b.verified[address]
		a.mu.Lock()
		defer a.mu.Unlock()

		return a.lastReload
	}
	get := func(address string) {
		req, err := http.NewRequest(
			http.MethodGet, "https://"+address, nil,
		)
		require.NoError(t, err)

		resp, err := b.RoundTrip(req)
		if err == nil {
			require.NoError(t, resp.Body.Close())
		}
		require.Error(t, err)
	}

	get(closedAddr)
	require.True(t, lastReload(closedAddr).IsZero())

	get(backendAddress(backend))
	read := lastReload(backendAddress(backend))
	require.False(t, read.IsZero())

	get(backendAddress(backend))
	require.Equal(t, read, lastReload(backendAddress(backend)))
}

// TestAddressTransportReloadClosesIdleConnections checks that a reload that
// replaces the transport closes the idle connections of the replaced one.
func TestAddressTransportReloadClosesIdleConnections(t *testing.T) {
	t.Parallel()

	first := selfSignedCert(t, "127.0.0.1")
	var closed atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{first}}
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	certPath := filepath.Join(t.TempDir(), "tls.cert")
	writeCertFile(t, certPath, first)

	b, err := newBackendRoundTripper([]*Service{{
		Name:        "svc",
		Address:     backendAddress(backend),
		Protocol:    "https",
		TLSCertPath: certPath,
	}}, x509.NewCertPool(), time.Second, time.Second)
	require.NoError(t, err)
	t.Cleanup(b.CloseIdleConnections)
	a := b.verified[backendAddress(backend)]

	// The request leaves an idle connection on the current transport.
	req, err := http.NewRequest(http.MethodGet, backend.URL, nil)
	require.NoError(t, err)
	resp, err := a.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Zero(t, closed.Load())

	start := a.current.Load()
	writeCertFile(t, certPath, selfSignedCert(t, "127.0.0.1"))
	a.reloadCerts(time.Now())
	require.NotSame(t, start, a.current.Load())

	require.Eventually(t, func() bool {
		return closed.Load() == 1
	}, 5*time.Second, 10*time.Millisecond)
}

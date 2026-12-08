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
	transport := backend.verified

	// Certificates are verified, and no transport exists that would skip
	// it, since no service asked for that.
	require.False(t, transport.TLSClientConfig.InsecureSkipVerify)
	require.Nil(t, backend.unverified)
	require.Empty(t, backend.skipVerify)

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
// host name only.
func selfSignedCert(t *testing.T, host string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
		BasicConstraintsValid: true,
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
		TLSSkipVerify: true,
	}, {
		Name:          "shared, skipped",
		Address:       "10.0.0.2:443",
		TLSSkipVerify: true,
	}, {
		Name:    "shared, verified",
		Address: "10.0.0.2:443",
	}, {
		Name:    "verified",
		Address: "10.0.0.3:443",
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

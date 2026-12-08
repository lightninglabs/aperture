package admin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/adminrpc"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// selfSignedLocalCert returns a self-signed certificate valid for 127.0.0.1.
func selfSignedLocalCert(t *testing.T) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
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

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestUpdateServiceKeepsTLSOptionsAddress checks that the admin API does not
// move a service with a tlscertpath to the address of another service, where
// its certificate would be trusted for that other service too.
func TestUpdateServiceKeepsTLSOptionsAddress(t *testing.T) {
	t.Parallel()

	// The backend at the second address presents the certificate the
	// first service names.
	cert := selfSignedLocalCert(t)
	var header atomic.Value
	header.Store("")
	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			header.Store(r.Header.Get("Authorization"))
		},
	))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	backend.StartTLS()
	t.Cleanup(backend.Close)
	address := strings.TrimPrefix(backend.URL, "https://")

	certPath := filepath.Join(t.TempDir(), "one.cert")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(
		&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]},
	), 0600))

	services := []*proxy.Service{{
		Name:        "one",
		Auth:        "off",
		HostRegexp:  ".*",
		PathRegexp:  "^/one$",
		Address:     "127.0.0.1:1",
		Protocol:    "https",
		TLSCertPath: certPath,
	}, {
		Name:       "two",
		Auth:       "off",
		HostRegexp: ".*",
		PathRegexp: "^/two$",
		Address:    address,
		Protocol:   "https",
		Headers:    map[string]string{"Authorization": "Bearer two"},
	}}
	p, err := proxy.New(
		auth.NewMockAuthenticator(), services, nil, nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	var mu sync.Mutex
	s := NewServer(ServerConfig{
		Services: func() []*proxy.Service {
			mu.Lock()
			defer mu.Unlock()

			return append([]*proxy.Service(nil), services...)
		},
		UpdateServices: func(updated []*proxy.Service) error {
			if err := p.UpdateServices(updated); err != nil {
				return err
			}

			mu.Lock()
			defer mu.Unlock()
			services = updated

			return nil
		},
	})

	getTwo := func() int {
		req := httptest.NewRequest(
			http.MethodGet, "http://proxy/two", nil,
		)
		req.RemoteAddr = "192.0.2.1:1234"
		recorder := httptest.NewRecorder()
		p.ServeHTTP(recorder, req)

		return recorder.Code
	}
	require.Equal(t, http.StatusBadGateway, getTwo())

	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "one",
			Address: address,
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(
		t, err, `service "one" sets TLS options in the config file, `+
			`so its address can only be changed there`,
	)

	// The second service's backend is still not trusted, and was sent
	// nothing.
	require.Equal(t, http.StatusBadGateway, getTwo())
	require.Empty(t, header.Load())
}

// TestDeleteServiceKeepsTLSOptions checks that the admin API refuses to delete
// a service, or switch it to http, while another https service at its address
// uses its tlscertpath, and allows it once that service is gone.
func TestDeleteServiceKeepsTLSOptions(t *testing.T) {
	t.Parallel()

	services := []*proxy.Service{{
		Name:        "config",
		Auth:        "off",
		HostRegexp:  ".*",
		PathRegexp:  "^/config$",
		Address:     "10.0.0.1:443",
		Protocol:    "https",
		TLSCertPath: "config.cert",
	}, {
		Name:       "admin",
		Auth:       "off",
		HostRegexp: ".*",
		PathRegexp: "^/admin$",
		Address:    "10.0.0.1:443",
		Protocol:   "https",
	}}

	var mu sync.Mutex
	s := NewServer(ServerConfig{
		Services: func() []*proxy.Service {
			mu.Lock()
			defer mu.Unlock()

			return append([]*proxy.Service(nil), services...)
		},
		UpdateServices: func(updated []*proxy.Service) error {
			mu.Lock()
			defer mu.Unlock()
			services = updated

			return nil
		},
	})

	const errInUse = `services ["admin"] at the https backend ` +
		`10.0.0.1:443 use the tlscertpath of services ["config"]: ` +
		`change or delete them first`

	ctx := context.Background()
	_, err := s.DeleteService(ctx, &adminrpc.DeleteServiceRequest{
		Name: "config",
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, errInUse)

	_, err = s.UpdateService(ctx, &adminrpc.UpdateServiceRequest{
		Name:     "config",
		Protocol: "http",
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, errInUse)
	require.Len(t, s.cfg.Services(), 2)

	// Once the service using the certificate is gone, the one that sets
	// it can go too.
	_, err = s.DeleteService(ctx, &adminrpc.DeleteServiceRequest{
		Name: "admin",
	})
	require.NoError(t, err)
	_, err = s.DeleteService(ctx, &adminrpc.DeleteServiceRequest{
		Name: "config",
	})
	require.NoError(t, err)
	require.Empty(t, s.cfg.Services())
}

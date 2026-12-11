package proxy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/cert"
	"github.com/stretchr/testify/require"
)

// writeTestCert writes a fresh self-signed certificate to path.
func writeTestCert(t *testing.T, path string) {
	t.Helper()

	certBytes, keyBytes, err := cert.GenCertPair(
		"aperture test cert", nil, nil, false, time.Hour,
	)
	require.NoError(t, err)

	keyPath := filepath.Join(t.TempDir(), "tls.key")
	require.NoError(t, cert.WriteCertPair(path, keyPath, certBytes, keyBytes))
}

// waitResult runs WaitForBackendCerts in the background and returns a channel
// that gets its result.
func waitResult(services []*Service, quit <-chan struct{}) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- WaitForBackendCerts(services, quit)
	}()

	return result
}

// TestWaitForBackendCerts checks that aperture waits for a backend TLS
// certificate that is missing or still being written, and fails at once on
// any other error.
func TestWaitForBackendCerts(t *testing.T) {
	backendCertPollInterval = time.Millisecond
	t.Cleanup(func() {
		backendCertPollInterval = time.Second
	})

	t.Run("no certificate configured", func(t *testing.T) {
		services := []*Service{{Name: "svc"}}
		require.NoError(t, WaitForBackendCerts(services, nil))
	})

	t.Run("missing certificate is waited for", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{{Name: "svc", TLSCertPath: path}}

		result := waitResult(services, nil)
		select {
		case err := <-result:
			t.Fatalf("returned before the certificate exists: %v",
				err)

		case <-time.After(50 * time.Millisecond):
		}

		writeTestCert(t, path)
		require.NoError(t, <-result)
	})

	t.Run("partly written certificate is waited for", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		require.NoError(t, os.WriteFile(
			path, []byte("-----BEGIN CERT"), 0600,
		))
		services := []*Service{{Name: "svc", TLSCertPath: path}}

		result := waitResult(services, nil)
		select {
		case err := <-result:
			t.Fatalf("returned before the certificate is "+
				"complete: %v", err)

		case <-time.After(50 * time.Millisecond):
		}

		writeTestCert(t, path)
		require.NoError(t, <-result)
	})

	t.Run("other read errors are returned", func(t *testing.T) {
		// Reading a directory fails with an error that waiting cannot
		// fix.
		services := []*Service{{Name: "svc", TLSCertPath: t.TempDir()}}

		err := WaitForBackendCerts(services, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrBackendCertWaitStopped)
	})

	t.Run("quit stops the wait", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{{Name: "svc", TLSCertPath: path}}

		quit := make(chan struct{})
		result := waitResult(services, quit)
		close(quit)

		require.ErrorIs(t, <-result, ErrBackendCertWaitStopped)
	})
}

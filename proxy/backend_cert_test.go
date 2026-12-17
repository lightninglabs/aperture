package proxy

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/cert"
	"github.com/stretchr/testify/require"
)

// waitTimeout bounds how long a test waits for WaitForBackendCerts to return.
const waitTimeout = 5 * time.Second

// testCertPEM returns a fresh self-signed certificate in PEM.
func testCertPEM(t *testing.T) []byte {
	t.Helper()

	certBytes, _, err := cert.GenCertPair(
		"aperture test cert", nil, nil, false, time.Hour,
	)
	require.NoError(t, err)

	return certBytes
}

// writeTestCert writes a fresh self-signed certificate to path.
func writeTestCert(t *testing.T, path string) {
	t.Helper()

	require.NoError(t, os.WriteFile(path, testCertPEM(t), 0600))
}

// waitResult runs WaitForBackendCerts in the background and returns a channel
// that gets its result.
func waitResult(services []*Service, timeout time.Duration,
	quit <-chan struct{}) <-chan error {

	result := make(chan error, 1)
	go func() {
		result <- WaitForBackendCerts(services, timeout, quit)
	}()

	return result
}

// requireResult waits for the result of WaitForBackendCerts and fails the test
// if it does not come within waitTimeout.
func requireResult(t *testing.T, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err

	case <-time.After(waitTimeout):
		t.Fatalf("WaitForBackendCerts did not return")
		return nil
	}
}

// requireNoResult fails the test if WaitForBackendCerts returns within a short
// time.
func requireNoResult(t *testing.T, result <-chan error, why string) {
	t.Helper()

	select {
	case err := <-result:
		t.Fatalf("returned %s: %v", why, err)

	case <-time.After(50 * time.Millisecond):
	}
}

// httpsService returns an https service that trusts the certificate at path.
func httpsService(name, path string) *Service {
	return &Service{
		Name:        name,
		Protocol:    protocolHTTPS,
		TLSCertPath: path,
	}
}

// TestWaitForBackendCerts checks that aperture waits for a backend TLS
// certificate that is missing or still being written, up to the timeout, and
// fails at once on any other error.
func TestWaitForBackendCerts(t *testing.T) {
	oldInterval := backendCertPollInterval
	backendCertPollInterval = time.Millisecond
	t.Cleanup(func() {
		backendCertPollInterval = oldInterval
	})

	t.Run("no certificate configured", func(t *testing.T) {
		services := []*Service{{Name: "svc"}}
		err := requireResult(t, waitResult(services, 0, nil))
		require.NoError(t, err)
	})

	t.Run("certificate of a non-https service", func(t *testing.T) {
		// Only an https service uses its certificate, so a missing one
		// on any other service is not waited for.
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{{
			Name:        "svc",
			Protocol:    "http",
			TLSCertPath: path,
		}}

		err := requireResult(t, waitResult(services, 0, nil))
		require.NoError(t, err)
	})

	// The backend addresses of the tests on tlsskipverify.
	const (
		skipAddress  = "10.0.0.1:443"
		otherAddress = "10.0.0.2:443"
	)

	t.Run("certificate at an address that skips verification",
		func(t *testing.T) {
			// Every https service at the address sets
			// tlsskipverify, so the certificate is never read
			// and a missing one is not waited for.
			path := filepath.Join(t.TempDir(), "tls.cert")
			skip := httpsService("skip", path)
			skip.Address = skipAddress
			skip.TLSSkipVerify = true
			other := httpsService("other", "")
			other.Address = skipAddress
			other.TLSSkipVerify = true

			services := []*Service{skip, other}
			err := requireResult(t, waitResult(services, 0, nil))
			require.NoError(t, err)
		})

	t.Run("certificate at an address that partly skips verification",
		func(t *testing.T) {
			// The certificate of the service that sets
			// tlsskipverify is still trusted for the other
			// service at its address, so it is waited for.
			path := filepath.Join(t.TempDir(), "tls.cert")
			skip := httpsService("skip", path)
			skip.Address = skipAddress
			skip.TLSSkipVerify = true
			verified := httpsService("verified", "")
			verified.Address = skipAddress

			services := []*Service{skip, verified}
			result := waitResult(services, 0, nil)
			requireNoResult(
				t, result, "before the certificate exists",
			)

			writeTestCert(t, path)
			require.NoError(t, requireResult(t, result))
		})

	t.Run("certificate next to an address that skips verification",
		func(t *testing.T) {
			// Skipping verification at one address does not
			// skip the certificate of another address.
			dir := t.TempDir()
			skip := httpsService(
				"skip", filepath.Join(dir, "skip.cert"),
			)
			skip.Address = skipAddress
			skip.TLSSkipVerify = true

			path := filepath.Join(dir, "tls.cert")
			verified := httpsService("verified", path)
			verified.Address = otherAddress

			services := []*Service{skip, verified}
			result := waitResult(services, 0, nil)
			requireNoResult(
				t, result, "before the certificate exists",
			)

			writeTestCert(t, path)
			require.NoError(t, requireResult(t, result))
		})

	t.Run("missing certificate is waited for", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{httpsService("svc", path)}

		result := waitResult(services, 0, nil)
		requireNoResult(t, result, "before the certificate exists")

		writeTestCert(t, path)
		require.NoError(t, requireResult(t, result))
	})

	t.Run("partly written certificate is waited for", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		require.NoError(t, os.WriteFile(
			path, []byte("-----BEGIN CERT"), 0600,
		))
		services := []*Service{httpsService("svc", path)}

		result := waitResult(services, 0, nil)
		requireNoResult(t, result, "before the certificate is complete")

		writeTestCert(t, path)
		require.NoError(t, requireResult(t, result))
	})

	t.Run("other read errors are returned", func(t *testing.T) {
		// Reading a directory fails with an error that waiting cannot
		// fix.
		services := []*Service{httpsService("svc", t.TempDir())}

		err := requireResult(t, waitResult(services, 0, nil))
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrBackendCertWaitStopped)

		// A missing certificate before it does not hide the error.
		dir := t.TempDir()
		services = []*Service{
			httpsService("missing", filepath.Join(dir, "tls.cert")),
			httpsService("svc", dir),
		}

		err = requireResult(t, waitResult(services, 0, nil))
		require.Error(t, err)
		require.NotErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, dir)
	})

	t.Run("quit stops the wait", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{httpsService("svc", path)}

		quit := make(chan struct{})
		result := waitResult(services, 0, quit)
		close(quit)

		require.ErrorIs(
			t, requireResult(t, result), ErrBackendCertWaitStopped,
		)
	})

	t.Run("timeout ends the wait", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		services := []*Service{httpsService("svc", path)}

		result := waitResult(services, 20*time.Millisecond, nil)

		err := requireResult(t, result)
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, path)
	})
}

// TestBackendCertCheckStable checks that a certificate that is there at the
// first read is taken at once, and that once a read has failed a file is taken
// only when it reads the same twice in a row, so a file that holds more than
// one certificate is not taken while only the first is written.
func TestBackendCertCheckStable(t *testing.T) {
	leaf, ca := testCertPEM(t), testCertPEM(t)
	bundle := append(append([]byte{}, leaf...), ca...)

	t.Run("first good read is taken", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tls.cert")
		require.NoError(t, os.WriteFile(path, bundle, 0600))

		certs := &backendCertCheck{
			services: []*Service{{Name: "svc", TLSCertPath: path}},
		}
		require.NoError(t, certs.check())
	})

	t.Run("file written in parts", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready.cert")
		path := filepath.Join(dir, "tls.cert")
		require.NoError(t, os.WriteFile(ready, leaf, 0600))

		certs := &backendCertCheck{
			services: []*Service{
				{Name: "ready", TLSCertPath: ready},
				{Name: "svc", TLSCertPath: path},
			},
		}

		// The file is not there yet, so the backend may be about to
		// write it.
		require.ErrorIs(t, certs.check(), fs.ErrNotExist)

		// The first part parses, but nothing says the file is
		// complete yet. The error names the file being waited for.
		require.NoError(t, os.WriteFile(path, leaf, 0600))
		err := certs.check()
		require.ErrorIs(t, err, errBackendCertChanged)
		require.ErrorContains(t, err, path)

		// The rest of the file arrives, so this read differs. The
		// file that did not change is not the one named.
		require.NoError(t, os.WriteFile(path, bundle, 0600))
		err = certs.check()
		require.ErrorIs(t, err, errBackendCertChanged)
		require.ErrorContains(t, err, path)
		require.NotContains(t, err.Error(), ready)

		// The file is unchanged since the last read.
		require.NoError(t, certs.check())

		// A failed read starts over.
		require.NoError(t, os.Remove(path))
		require.ErrorIs(t, certs.check(), fs.ErrNotExist)
		require.NoError(t, os.WriteFile(path, bundle, 0600))
		require.ErrorIs(t, certs.check(), errBackendCertChanged)
		require.NoError(t, certs.check())
	})
}

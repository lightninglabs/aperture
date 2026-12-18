package proxy

import (
	"cmp"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

const (
	// backendCertLogInterval is how often WaitForBackendCerts logs that it
	// is still waiting.
	backendCertLogInterval = 30 * time.Second
)

var (
	// backendCertPollInterval is how often WaitForBackendCerts tries to
	// load the certificates again. A variable so tests can shorten it.
	backendCertPollInterval = time.Second

	// errBadBackendCert is returned when a backend's TLS certificate file
	// holds no certificate that can be parsed.
	errBadBackendCert = errors.New("credentials: failed to append " +
		"certificate")

	// errBackendCertChanged is returned when a backend TLS certificate
	// that is being waited for can be loaded but has not yet read the same
	// twice in a row.
	errBackendCertChanged = errors.New("backend TLS certificate changed " +
		"since the last read")

	// ErrBackendCertWaitStopped is returned by WaitForBackendCerts when
	// quit is closed before every certificate could be loaded.
	ErrBackendCertWaitStopped = errors.New("stopped while waiting for " +
		"backend TLS certificate")
)

// backendCertCheck loads the TLS certificates of the backend services and
// remembers what it read the last time.
type backendCertCheck struct {
	services []*Service

	// waited is set once a read failed. From then on a backend may be in
	// the middle of writing its certificate.
	waited bool

	// last is the hash of each file at the previous read, by path.
	last map[string][sha256.Size]byte
}

// check returns nil once every certificate that a service sets can be loaded.
// If the first read succeeds, that is enough. Once a read has failed, each
// file must also read the same as at the previous call, since a file written
// in parts may already parse while only its first certificate is in it.
func (c *backendCertCheck) check() error {
	var (
		sums     = make(map[string][sha256.Size]byte)
		firstErr error
	)
	for _, service := range c.services {
		path := service.TLSCertPath
		if path == "" {
			continue
		}

		// A file that does not exist yet is waited for. Any other
		// read error is returned at once, whatever came before it.
		b, err := os.ReadFile(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			firstErr = cmp.Or(firstErr, err)
			continue

		case err != nil:
			return err
		}

		// This pool only checks that the file parses. The proxy reads
		// the files again when it is created, to build the pool it
		// uses.
		if !x509.NewCertPool().AppendCertsFromPEM(b) {
			firstErr = cmp.Or(firstErr, fmt.Errorf("%w: %s",
				errBadBackendCert, path))
			continue
		}

		sums[path] = sha256.Sum256(b)
	}

	// A file that failed has no hash, so it must read the same twice
	// once it can be loaded.
	if firstErr != nil {
		c.waited = true
		c.last = sums
		return firstErr
	}

	if !c.waited {
		return nil
	}

	last := c.last
	c.last = sums
	for _, service := range c.services {
		path := service.TLSCertPath
		if path == "" {
			continue
		}

		prev, ok := last[path]
		if !ok || prev != sums[path] {
			return fmt.Errorf("%w: %s", errBackendCertChanged, path)
		}
	}

	return nil
}

// WaitForBackendCerts blocks until the TLS certificate of every https service
// that sets one can be loaded. Other services never use their certificate, and
// neither do services at an address where every https service sets
// tlsskipverify, so theirs is not waited for. A backend may write its certificate only once it is
// up, which can be long after aperture starts. A certificate file that does
// not exist yet, or does not hold a certificate yet because it is still being
// written, is waited for, and once a read has failed a file is taken only when
// it reads the same twice in a row. Any other error is returned at once. A
// zero or negative timeout waits forever. Otherwise, once the timeout has
// passed, the last error is returned.
func WaitForBackendCerts(services []*Service, timeout time.Duration,
	quit <-chan struct{}) error {

	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}

	var (
		unverified = unverifiedAddresses(services)
		verified   []*Service
	)
	for _, service := range httpsServices(services) {
		if _, ok := unverified[service.Address]; !ok {
			verified = append(verified, service)
		}
	}

	var (
		certs   = &backendCertCheck{services: verified}
		lastLog time.Time
	)
	for {
		err := certs.check()
		switch {
		case err == nil:
			return nil

		case !errors.Is(err, fs.ErrNotExist) &&
			!errors.Is(err, errBadBackendCert) &&
			!errors.Is(err, errBackendCertChanged):

			return err
		}

		if time.Since(lastLog) >= backendCertLogInterval {
			log.Warnf("Waiting for backend TLS certificate: %v",
				err)
			lastLog = time.Now()
		}

		select {
		case <-time.After(backendCertPollInterval):

		case <-deadline:
			return fmt.Errorf("gave up waiting for backend TLS "+
				"certificate after %v: %w", timeout, err)

		case <-quit:
			return ErrBackendCertWaitStopped
		}
	}
}

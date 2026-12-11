package proxy

import (
	"errors"
	"io/fs"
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

	// ErrBackendCertWaitStopped is returned by WaitForBackendCerts when
	// quit is closed before every certificate could be loaded.
	ErrBackendCertWaitStopped = errors.New("stopped while waiting for " +
		"backend TLS certificate")
)

// WaitForBackendCerts blocks until the TLS certificate of every service that
// sets one can be loaded. A backend may write its certificate only once it is
// up, which can be long after aperture starts. A certificate file that does
// not exist yet, or does not hold a certificate yet because it is still being
// written, is waited for. Any other error is returned at once.
func WaitForBackendCerts(services []*Service, quit <-chan struct{}) error {
	var lastLog time.Time
	for {
		_, err := certPool(services)
		switch {
		case err == nil:
			return nil

		case !errors.Is(err, fs.ErrNotExist) &&
			!errors.Is(err, errBadBackendCert):

			return err
		}

		if time.Since(lastLog) >= backendCertLogInterval {
			log.Warnf("Waiting for backend TLS certificate: %v", err)
			lastLog = time.Now()
		}

		select {
		case <-time.After(backendCertPollInterval):

		case <-quit:
			return ErrBackendCertWaitStopped
		}
	}
}

package aperture

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// validateAdminListen checks the dedicated admin listen address.
func validateAdminListen(addr, mainAddr string) error {
	_, portName, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid admin.listenaddr %q: %w", addr, err)
	}
	port, err := net.LookupPort("tcp", portName)
	if err != nil {
		return fmt.Errorf("invalid admin.listenaddr %q: %w", addr, err)
	}

	// The same port under another spelling of the host or the port, such
	// as localhost and 127.0.0.1, either fails to bind or splits the
	// traffic for it between the two listeners.
	_, mainPortName, err := net.SplitHostPort(mainAddr)
	if err != nil {
		return nil
	}
	mainPort, err := net.LookupPort("tcp", mainPortName)
	if err == nil && port != 0 && port == mainPort {
		return fmt.Errorf("admin.listenaddr %q must use another port "+
			"than listenaddr %q", addr, mainAddr)
	}

	return nil
}

// adminAccessLog logs each request to the dedicated admin listener, as the
// proxy logs the requests to the main listener. It logs the escaped path, so
// an encoded line break cannot start a forged log line.
func adminAccessLog(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Infof("Admin request %s %s %s from %s", r.Method,
			r.URL.EscapedPath(), r.Proto, r.RemoteAddr)
		h.ServeHTTP(w, r)
	})
}

// isAdminPath reports whether the request is for the admin gRPC or REST API.
func isAdminPath(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, adminGRPCPrefix) ||
		strings.HasPrefix(r.URL.Path, adminRESTPrefix)
}

// adminMux routes the admin gRPC and REST paths of the dedicated admin
// listener, and nothing else.
func adminMux(grpcHandler, restHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, adminGRPCPrefix):
			grpcHandler.ServeHTTP(w, r)

		case strings.HasPrefix(r.URL.Path, adminRESTPrefix):
			restHandler.ServeHTTP(w, r)

		default:
			http.NotFound(w, r)
		}
	})
}

// mainListenerAdminPaths answers the admin paths on the main listener when the
// admin API has its own listener. Without it they would be matched against
// the proxied services, and a client still pointed at the main listener would
// send its admin macaroon to a backend. The REST health check stays, through
// restHandler, so that probes on the main listener keep working.
func mainListenerAdminPaths(restHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet &&
			r.URL.Path == adminRESTPrefix+"health" {

			restHandler.ServeHTTP(w, r)
			return
		}

		http.NotFound(w, r)
	})
}

// newAdminListenerServer prepares the server of the dedicated admin listener,
// with TLS unless aperture runs without it.
func newAdminListenerServer(cfg *Config, h http.Handler) (*http.Server,
	error) {

	h = adminAccessLog(h)
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}

	if cfg.Insecure {
		// gRPC needs HTTP/2, which without TLS means h2c.
		srv.Handler = newH2CHandler(h, cfg)

		return srv, nil
	}

	// The admin listener is not meant for the public, so it uses the
	// self-signed certificate even with autocert, whose challenge
	// listener can only run once.
	tlsCfg, err := getTLSConfig(cfg.ServerName, cfg.BaseDir, false)
	if err != nil {
		return nil, fmt.Errorf("unable to load TLS config for "+
			"admin.listenaddr: %w", err)
	}
	srv.Handler = h
	srv.TLSConfig = tlsCfg
	srv.HTTP2 = &http.HTTP2Config{
		WriteByteTimeout: http2WriteByteTimeout(cfg),
	}

	return srv, nil
}

// serveAdminListener serves srv on lis in the background. The returned
// function stops the server and waits for it to exit.
func serveAdminListener(srv *http.Server, lis net.Listener) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)

		var err error
		if srv.TLSConfig != nil {
			err = srv.ServeTLS(lis, "", "")
		} else {
			err = srv.Serve(lis)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Errorf("Admin server stopped: %v", err)
		}
	}()

	log.Infof("Admin gRPC/REST API serving on dedicated listener %v",
		lis.Addr())

	return func() {
		if err := srv.Close(); err != nil {
			log.Errorf("Error closing admin server: %v", err)
		}
		<-done
	}
}

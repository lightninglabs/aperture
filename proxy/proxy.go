package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/aperture/netutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// receiptContextKey is the context key used to pass Payment-Receipt headers
// from the authentication check to the response modifier.
type receiptContextKey struct{}

// proxiedRequestContextKey is the context key used to pass what the error
// handler of the reverse proxy needs to know about the client's request.
type proxiedRequestContextKey struct{}

// proxiedRequest describes a client request that was handed to a backend.
type proxiedRequest struct {
	// start is when the proxy began serving the request.
	start time.Time

	// http2 is true if the client sent the request over HTTP/2.
	http2 bool
}

// writeTimeoutSlack is how far short of the write timeout a canceled request
// may be and still count as cut off by that timeout. The server arms the
// timeout slightly before the proxy notes the start of the request.
const writeTimeoutSlack = 100 * time.Millisecond

const (
	// formatPattern is the pattern in which the request log will be
	// printed. This is loosely oriented on the apache log format.
	// An example entry would look like this:
	// 2019-11-09 04:07:55.072 [INF] PRXY: 66.249.69.89 - -
	// "GET /availability/v1/btc.json HTTP/1.1" "" "Mozilla/5.0 ..."
	formatPattern  = "- - \"%s %s %s\" \"%s\" \"%s\""
	hdrContentType = "Content-Type"
	hdrGrpcStatus  = "Grpc-Status"
	hdrGrpcMessage = "Grpc-Message"
	hdrTypeGrpc    = "application/grpc"

	// grpcMetadataAuthorization is a client-supplied header that grpc-gateway
	// surfaces to backends as authorization metadata, which Aperture does not
	// validate.
	grpcMetadataAuthorization = "Grpc-Metadata-Authorization"
)

// LocalService is an interface that describes a service that is handled
// internally by aperture and is not proxied to another backend.
type LocalService interface {
	http.Handler

	// IsHandling returns true if the local service is handling the given
	// request. If one of the local services returns true on this method
	// then a request is not forwarded/proxied to any of the remote
	// backends.
	IsHandling(r *http.Request) bool
}

// localService is a struct that represents a service that is local to aperture
// and is not proxied to a remote backend.
type localService struct {
	handler    http.Handler
	isHandling func(r *http.Request) bool
}

// NewLocalService creates a new local service.
func NewLocalService(h http.Handler, f func(r *http.Request) bool) LocalService {
	return &localService{handler: h, isHandling: f}
}

// ServeHTTP is the http.Handler implementation.
func (l *localService) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	l.handler.ServeHTTP(rw, r)
}

// IsHandling returns true if the local service is handling the given
// request.
func (l *localService) IsHandling(r *http.Request) bool {
	return l.isHandling(r)
}

// Proxy is a HTTP, HTTP/2 and gRPC handler that takes an incoming request,
// uses its authenticator to validate the request's headers, and either returns
// a challenge to the client or forwards the request to another server and
// proxies the response back to the client.
type Proxy struct {
	// servicesMtx protects services and proxyBackend from concurrent
	// access during dynamic updates via UpdateServices. Both are replaced
	// as a whole and never modified once set, so a request copies them
	// out and releases the lock rather than holding it while it runs.
	servicesMtx  sync.RWMutex
	proxyBackend *httputil.ReverseProxy

	// backendTransport is the transport of proxyBackend, kept so the idle
	// connections of a replaced one can be closed. servicesMtx protects
	// it too.
	backendTransport *backendRoundTripper

	// challengeLimiter bounds the challenges issued per client network. It
	// is nil when no limit is configured.
	challengeLimiter *RateLimiter

	// challengeSlots bounds how many challenges are minted at once. It is
	// nil when there is no bound.
	challengeSlots chan struct{}

	// challengeTimeout bounds how long one challenge takes. Zero means
	// defaultChallengeTimeout.
	challengeTimeout time.Duration

	// priorityLocalServices are checked before proxy service matching.
	// Use this for local endpoints that must not be intercepted by
	// broad proxy path patterns.
	priorityLocalServices []LocalService

	// localServices are checked after proxy service matching fails.
	// The static file server is typically the catch-all here.
	localServices []LocalService

	authenticator auth.Authenticator
	services      []*Service
	blocklist     map[string]struct{}

	// trustedProxies are the reverse proxies whose X-Forwarded-For header
	// is believed when resolving the client address. It is empty unless
	// SetTrustedProxies is called, which leaves every client address as
	// the TCP peer address.
	trustedProxies []*net.IPNet

	// writeDeadlineWindow, when non-zero, converts the server's absolute
	// write timeout into a rolling idle deadline for proxied responses:
	// each write to the client pushes the connection's write deadline this
	// far into the future. Without it, http.Server.WriteTimeout is a
	// single deadline armed when the response begins, and any streamed
	// response outliving it, an SSE inference stream being the canonical
	// case, is cut off mid-body no matter how healthily it is flowing.
	// With it, the timeout means what an operator almost certainly
	// intended: a stream dies when it stalls, not when it lasts.
	writeDeadlineWindow time.Duration

	// writeStallTimeout is the longest a write to a client may block
	// while writeDeadlineWindow is not set. See stallDeadlineWriter.
	writeStallTimeout time.Duration
}

// SetTrustedProxies installs the networks of the reverse proxies in front of
// this proxy. A request from one of them is attributed to the client address
// the proxy reports in X-Forwarded-For, see netutil.ClientIP, and every
// per-client control (blocklist, rate limits, freebies, logs) then sees that
// address rather than the proxy's. It must be called before the proxy serves
// requests.
func (p *Proxy) SetTrustedProxies(nets []*net.IPNet) {
	p.trustedProxies = nets
}

// clientIP returns the address of the client behind a request.
func (p *Proxy) clientIP(r *http.Request) net.IP {
	return netutil.ClientIP(r, p.trustedProxies)
}

// SetWriteDeadlineWindow installs the rolling write deadline window applied
// to proxied responses. Pass the server's configured write timeout; zero
// disables the rolling extension and leaves whatever absolute deadline the
// server armed, unless a write stall timeout is set.
func (p *Proxy) SetWriteDeadlineWindow(window time.Duration) {
	p.writeDeadlineWindow = window
}

// SetWriteStallTimeout sets the longest a write to a client may block while
// no write deadline window is set. Zero turns it off. It replaces the
// server's WriteTimeout, so it is meant for a server without one.
func (p *Proxy) SetWriteStallTimeout(timeout time.Duration) {
	p.writeStallTimeout = timeout
}

// deadlineBumpingWriter wraps a ResponseWriter so every write pushes the
// connection's write deadline forward by a fixed window. Unwrap keeps
// http.ResponseController able to reach the underlying writer's Flusher and
// deadline hooks, which the reverse proxy relies on for streaming.
type deadlineBumpingWriter struct {
	http.ResponseWriter

	// controller reaches the connection's deadline hooks through however
	// many wrappers sit between here and the real writer.
	controller *http.ResponseController

	// window is how far each write pushes the deadline into the future.
	window time.Duration

	// lastBump is when the deadline was last pushed, so the syscall runs
	// at most every quarter window rather than on every chunk.
	lastBump time.Time

	// unsupported latches once the underlying connection reports it has
	// no deadline support, so the error is not re-made on every write.
	unsupported bool
}

// bump pushes the write deadline forward, but only while the stream is
// healthy: a gap since the last write that is shorter than the window earns
// an extension, and one that exceeds the window does not.
//
// The second half is what makes the timeout still mean something. A write's
// bytes land in the server's buffer without touching the socket, so the
// deadline is only ever enforced by the flush that follows, and the flush
// runs after the write. If a write after a long stall could re-arm the
// deadline, its own flush would find a fresh deadline and succeed, and no
// stall would ever be caught. Refusing the extension leaves the expired
// deadline in force, and the flush tears the connection down exactly as the
// timeout promises.
func (d *deadlineBumpingWriter) bump() {
	if d.unsupported {
		return
	}

	now := time.Now()
	if !d.lastBump.IsZero() {
		sinceLast := now.Sub(d.lastBump)

		// Recently armed: the deadline still holds most of the
		// window, so spare the syscall.
		if sinceLast < d.window/4 {
			return
		}

		// Stalled past the window: the armed deadline has already
		// expired, and it stays expired so the flush that follows
		// this write refuses it.
		if sinceLast >= d.window {
			return
		}
	}

	if err := d.controller.SetWriteDeadline(now.Add(d.window)); err != nil {
		// A connection without deadline support gets the server's
		// absolute timeout behavior, the same as before this wrapper
		// existed.
		d.unsupported = true
		return
	}
	d.lastBump = now
}

func (d *deadlineBumpingWriter) WriteHeader(statusCode int) {
	d.bump()
	d.ResponseWriter.WriteHeader(statusCode)
}

func (d *deadlineBumpingWriter) Write(b []byte) (int, error) {
	d.bump()
	return d.ResponseWriter.Write(b)
}

// Flush implements http.Flusher, which grpc-go's server handler requires of
// its ResponseWriter. A flush is where the write deadline is enforced, so it
// counts as a write for the rolling window.
func (d *deadlineBumpingWriter) Flush() {
	d.bump()
	_ = d.controller.Flush()
}

// Unwrap exposes the wrapped writer to http.ResponseController.
func (d *deadlineBumpingWriter) Unwrap() http.ResponseWriter {
	return d.ResponseWriter
}

// stallDeadlineWriter sets a write deadline only while a write or flush is in
// progress, so a client that stops reading is cut off while a long-lived
// stream may stay quiet between writes. Over HTTP/2, a socket that is not
// read at all also needs the server's WriteByteTimeout.
type stallDeadlineWriter struct {
	http.ResponseWriter

	controller *http.ResponseController
	timeout    time.Duration

	// http1 is decided by the writer, not the request, since an HTTP/1
	// request line can claim HTTP/2.0.
	http1 bool

	// unsupported is set once deadlines cannot be set, or the connection
	// was hijacked.
	unsupported bool

	// wrote is set once body bytes were written.
	wrote bool
}

// newStallDeadlineWriter wraps the server's own response writer.
func newStallDeadlineWriter(w http.ResponseWriter,
	timeout time.Duration) *stallDeadlineWriter {

	// Only the HTTP/1 server's writer can be hijacked.
	_, http1 := w.(http.Hijacker)

	return &stallDeadlineWriter{
		ResponseWriter: w,
		controller:     http.NewResponseController(w),
		http1:          http1,
		timeout:        timeout,
	}
}

// arm sets the write deadline to the timeout from now.
func (s *stallDeadlineWriter) arm() {
	if s.unsupported {
		return
	}

	err := s.controller.SetWriteDeadline(time.Now().Add(s.timeout))
	if err != nil {
		s.unsupported = true
	}
}

// disarm clears the write deadline.
func (s *stallDeadlineWriter) disarm() {
	if s.unsupported {
		return
	}

	_ = s.controller.SetWriteDeadline(time.Time{})
}

// finish bounds the server's last write, after the handler returns normally.
// Over HTTP/2 it flushes a remaining body under the deadline. A response
// without a body is left alone, so the server sends its headers with the end
// of the stream, as gRPC replies with only a status need. Over HTTP/1 the
// deadline is left set; the server clears it after the response.
func (s *stallDeadlineWriter) finish() {
	if s.unsupported {
		return
	}

	if !s.http1 {
		if s.wrote {
			_ = s.FlushError()
		}

		return
	}

	s.arm()
}

// Write writes to the wrapped writer under the deadline.
func (s *stallDeadlineWriter) Write(b []byte) (int, error) {
	s.arm()
	defer s.disarm()

	n, err := s.ResponseWriter.Write(b)
	if n > 0 {
		s.wrote = true
	}

	return n, err
}

// FlushError flushes the wrapped writer under the deadline.
func (s *stallDeadlineWriter) FlushError() error {
	s.arm()
	defer s.disarm()

	return s.controller.Flush()
}

// Flush is FlushError for callers that use http.Flusher, such as grpc-go.
func (s *stallDeadlineWriter) Flush() {
	_ = s.FlushError()
}

// Hijack hands the connection to the caller, for WebSocket servers that check
// for http.Hijacker on the writer itself.
func (s *stallDeadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := s.controller.Hijack()
	if err == nil {
		s.unsupported = true
	}

	return conn, rw, err
}

// Unwrap exposes the wrapped writer to http.ResponseController.
func (s *stallDeadlineWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// rewriteRequestPath rewrites the request path according to service config.
// It prepends the configured prefix to the request path, preserving any
// percent-encoded characters in the original request via url.URL.JoinPath.
//
// NOTE: This does not rewrite Location headers in backend responses. If the
// backend returns redirects containing the prefixed path, clients will see the
// internal prefixed path. This is a known limitation.
func (s *Service) rewriteRequestPath(req *http.Request) {
	prefix := s.Rewrite.Prefix
	if prefix == "" {
		return
	}

	// Build a URL from the prefix so we can use URL.JoinPath, which
	// correctly handles RawPath and percent-encoded characters (e.g.,
	// %2F) that the backend may rely on for routing.
	prefixURL := &url.URL{Path: prefix}

	// Use EscapedPath() to preserve percent-encoded characters from the
	// original request. URL.JoinPath will propagate these into the
	// result's RawPath automatically.
	result := prefixURL.JoinPath(req.URL.EscapedPath())

	req.URL.Path = result.Path
	req.URL.RawPath = result.RawPath
}

// New returns a new Proxy instance that proxies between the services specified,
// using the auth to validate each request's headers and get new challenge
// headers if necessary.
func New(auth auth.Authenticator, services []*Service,
	blocklist []string, priorityLocalServices []LocalService,
	localServices ...LocalService) (*Proxy, error) {

	blMap := make(map[string]struct{})
	for _, ip := range blocklist {
		parsed := net.ParseIP(ip)
		if parsed == nil {
			log.Warnf("Could not parse IP %q in blocklist; skipping", ip)
			continue
		}
		blMap[parsed.String()] = struct{}{}
	}

	proxy := &Proxy{
		priorityLocalServices: priorityLocalServices,
		localServices:         localServices,
		authenticator:         auth,
		services:              services,
		blocklist:             blMap,
	}
	err := proxy.UpdateServices(services)
	if err != nil {
		return nil, err
	}

	return proxy, nil
}

// ServeHTTP checks a client's headers for appropriate authorization and either
// returns a challenge or forwards their request to the target backend service.
// With a stall timeout set, it must get the server's own response writer.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.writeDeadlineWindow <= 0 && p.writeStallTimeout > 0 {
		stallWriter := newStallDeadlineWriter(w, p.writeStallTimeout)
		p.serveHTTP(stallWriter, r)

		// Not deferred, so a panic still only resets the stream.
		stallWriter.finish()

		return
	}

	p.serveHTTP(w, r)
}

// serveHTTP does the work of ServeHTTP.
//
//nolint:gocyclo
func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	// The reverse proxy removes the headers that Connection names, but
	// only after the request was authenticated, priced and rate limited,
	// so the backend could get the request without a header aperture
	// decided on, such as the client's credential. Remove them first.
	//
	// A forwarding header is refused instead: removing it would hide that
	// a reverse proxy relayed the request, from checks that look for it,
	// and from the client IP taken behind a trusted proxy.
	if connectionNamesForwardingHeader(r.Header) {
		sendDirectResponse(
			w, r, http.StatusBadRequest,
			"forwarding headers cannot be hop-by-hop",
		)

		return
	}
	removeConnectionHeaders(r.Header)

	// Note when the request arrived and how, for the error handler of the
	// reverse proxy: see logProxyError.
	proxied := proxiedRequest{
		start: time.Now(),
		http2: r.ProtoMajor == 2,
	}

	// Parse and log the remote IP address. We also need the parsed IP
	// address for the freebie count.
	remoteIP := p.clientIP(r)
	prefixLog := NewIPPrefixLog(log, remoteIP)

	// Log the request target as the client sent it, before canonicalization
	// rewrites it.
	requestURI := r.RequestURI
	var verifiedTokenID string
	logRequest := func() {
		format := formatPattern
		args := []interface{}{
			r.Method, requestURI, r.Proto, r.Referer(), r.UserAgent(),
		}
		if verifiedTokenID != "" {
			format += " l402_id=%s"
			args = append(args, verifiedTokenID)
		}
		prefixLog.Infof(format, args...)
	}
	defer logRequest()

	// Canonicalize the path before any component uses it for routing,
	// authentication, pricing, or rate limiting. This also ensures the
	// backend receives the same path that Aperture authorized.
	if !canonicalizeRequestPath(r) {
		addCorsHeaders(w.Header())
		sendDirectResponse(w, r, http.StatusBadRequest, "invalid path")
		return
	}

	// Blocklist check
	if _, blocked := p.blocklist[remoteIP.String()]; blocked {
		log.Debugf("Blocked request from IP: %s", remoteIP)
		addCorsHeaders(w.Header())
		sendDirectResponse(w, r, http.StatusForbidden, "access denied")
		return
	}

	// For OPTIONS requests we only need to set the CORS headers, not serve
	// any content;
	if r.Method == "OPTIONS" {
		addCorsHeaders(w.Header())
		sendDirectResponse(w, r, http.StatusOK, "")
		return
	}

	// If the request is a gRPC request, we need to set the Content-Type
	// header to application/grpc.
	if strings.HasPrefix(r.Header.Get(hdrContentType), hdrTypeGrpc) {
		w.Header().Set(hdrContentType, hdrTypeGrpc)
	}

	// Roll the write deadline forward as the response flows, so a healthy
	// long-lived stream is not cut off by the server's absolute write
	// timeout while a stalled one still dies.
	if p.writeDeadlineWindow > 0 {
		w = &deadlineBumpingWriter{
			ResponseWriter: w,
			controller:     http.NewResponseController(w),
			window:         p.writeDeadlineWindow,
		}
	}

	// Priority local services are checked before proxy service matching
	// so that endpoints like the admin API are not intercepted by broad
	// proxy path patterns (e.g. "^/api/.*$").
	for _, ls := range p.priorityLocalServices {
		if ls.IsHandling(r) {
			prefixLog.Debugf("Dispatching request %s to "+
				"priority local service.", r.URL.Path)
			ls.ServeHTTP(w, r)
			return
		}
	}

	// Take a consistent snapshot of services and the proxy backend. The
	// lock is not held while the request runs: a long-lived stream would
	// otherwise block UpdateServices, and the waiting update would in turn
	// block every new request.
	p.servicesMtx.RLock()
	services, proxyBackend := p.services, p.proxyBackend
	p.servicesMtx.RUnlock()

	// Requests that can't be matched to a service backend will be
	// dispatched to the static file server. If the file exists in the
	// static file folder it will be served, otherwise the static server
	// will return a 404 for us.
	target, ok := matchService(r, services)
	if !ok {
		// This isn't a request for any configured remote backend that
		// we are proxying for. So we give it to the local service that
		// claims is responsible for it.
		for _, ls := range p.localServices {
			if ls.IsHandling(r) {
				prefixLog.Debugf("Dispatching request %s to "+
					"local service.", r.URL.Path)
				ls.ServeHTTP(w, r)
				return
			}
		}

		// If we get here, something is quite wrong. At least the static
		// file server should have picked up the request and serve a
		// 404 response. So nothing we can do here except returning an
		// error.
		addCorsHeaders(w.Header())
		sendDirectResponse(w, r, http.StatusInternalServerError, "")
		return
	}

	resourceName := target.ResourceName(r.URL.Path)

	// Determine auth level required to access service and dispatch request
	// accordingly.
	authLevel := target.AuthRequired(r)

	// checkRateLimit is a helper that checks rate limits after determining
	// the authentication status. This ensures we only use L402 token IDs
	// for authenticated requests, preventing DoS via garbage tokens.
	checkRateLimit := func(authenticated bool) bool {
		if target.rateLimiter == nil {
			return true
		}
		key := ExtractRateLimitKey(r, remoteIP, authenticated)
		allowed, retryAfter := target.rateLimiter.Allow(r, key)
		if !allowed {
			prefixLog.Infof("Rate limit exceeded for key %s, "+
				"retry after %v", key, retryAfter)
			addCorsHeaders(w.Header())
			sendRateLimitResponse(w, r, retryAfter)
		}

		return allowed
	}

	// Explicit auth off bypasses validation. Whitelisted requests only
	// validate L402 identity, without executing MPP payment actions.
	authEnabled := target.Auth.IsOn() || target.Auth.IsFreebie()

	// A session top-up or close is answered by aperture with a JSON body,
	// which a gRPC call cannot receive, so it is refused before Accept runs
	// it and nothing about the session changes.
	if authEnabled && !authLevel.IsOff() &&
		p.refuseGrpcSessionControl(w, r, target) {

		return
	}

	var acceptAuth, l402Verified bool
	if authEnabled {
		acceptAuth, l402Verified = p.acceptForService(
			&r.Header, resourceName, target, authLevel.IsOff(),
		)
	}

	// A request that one credential authenticated can still carry L402s
	// that nothing verified: beside a Payment credential, or in another
	// header than the L402 that was verified. Remove them before the rate
	// limiter, the metering check and the director read them as the
	// caller's identity.
	if acceptAuth {
		removeUnverifiedL402(r.Header, l402Verified)
		if l402Verified {
			verifiedTokenID, _ = l402TokenID(&r.Header)
		}
	}

	skipInvoiceCreation := target.SkipInvoiceCreation(r)
	switch {
	case authLevel.IsOn():
		if !acceptAuth {
			if skipInvoiceCreation {
				addCorsHeaders(w.Header())
				sendDirectResponse(
					w, r, http.StatusUnauthorized,
					"unauthorized",
				)

				return
			}

			price, err := target.pricer.GetPrice(r.Context(), r)
			if err != nil {
				prefixLog.Errorf("error getting "+
					"resource price: %v", err)
				sendPricerError(
					w, r, err, "failure fetching "+
						"resource price",
				)
				return
			}

			// If the price returned is zero, then break out of the
			// switch statement and allow access to the service.
			if price == 0 {
				if !checkRateLimit(false) {
					return
				}

				break
			}

			prefixLog.Infof("Authentication failed. Sending 402.")
			p.handlePaymentRequired(w, r, target, resourceName, price)
			return
		}

		// User is authenticated, apply rate limit with the L402 token
		// ID if an L402 is what verified, and by IP otherwise.
		// This runs before the metered check on purpose: that check
		// reserves an estimate against the token's balance, and the
		// reservation is only released by the usage report the response
		// observer sends. A request turned away here never reaches the
		// backend, so it would produce no report and leak its
		// reservation, shrinking the buyer's usable balance for nothing.
		if !checkRateLimit(l402Verified) {
			return
		}

		// A session top-up or close has paid for the change to the
		// session and nothing else, so it is answered here rather than
		// served.
		if !l402Verified && p.answerSessionControl(w, r, resourceName) {
			return
		}

		// For metered services, consult the pricer on every
		// authenticated request so prepaid balances are drawn down and
		// exhausted tokens are challenged afresh.
		var proceed bool
		r, proceed = p.checkMeteredAccess(w, r, target, resourceName)
		if !proceed {
			return
		}

		// An MPP session bearer or open request was already charged
		// the challenge's per-unit estimate by the authenticator.
		// Annotate it so the response modifier can reconcile that
		// estimate against what the request turns out to cost. If
		// L402 won authentication, the session authenticator did not
		// make that initial charge, so there is nothing to reconcile.
		if !l402Verified {
			r = p.checkSessionMetering(r, target)
		}

		// Inject receipt headers into the request context for the
		// response modifier to pick up.
		r = p.injectReceiptContext(r, resourceName)

	case authLevel.IsFreebie():
		// We only need to respect the freebie counter if the user
		// is not authenticated at all.
		if !acceptAuth {
			// Check and consume together so concurrent requests
			// cannot claim the same remaining freebie.
			ok, err := target.freebieDB.TakeFreebie(r, remoteIP)
			if err != nil {
				prefixLog.Errorf("Error taking freebie: "+
					"%v", err)
				sendDirectResponse(
					w, r, http.StatusInternalServerError,
					"freebie DB failure",
				)
				return
			}
			if !ok {
				price, err := target.pricer.GetPrice(
					r.Context(), r,
				)
				if err != nil {
					prefixLog.Errorf("error getting "+
						"resource price: %v", err)
					sendPricerError(
						w, r, err, "failure fetching "+
							"resource price",
					)
					return
				}

				// If the price returned is zero, then break
				// out of the switch statement and allow access
				// to the service.
				if price == 0 {
					if !checkRateLimit(false) {
						return
					}

					break
				}

				p.handlePaymentRequired(
					w, r, target, resourceName, price,
				)
				return
			}

			// Unauthenticated freebie user, rate limit by IP.
			if !checkRateLimit(false) {
				return
			}
		} else {
			// Authenticated user on freebie path. Inject receipt
			// headers and apply rate limit by L402 token, if an
			// L402 is what verified.
			r = p.injectReceiptContext(r, resourceName)

			if !checkRateLimit(l402Verified) {
				return
			}

			if !l402Verified &&
				p.answerSessionControl(w, r, resourceName) {

				return
			}
		}

	default:
		// Verified public requests use token limits. Anonymous requests
		// and explicit service-level auth off continue to use IP limits.
		if !checkRateLimit(l402Verified) {
			return
		}
	}

	if authEnabled {
		// grpc-gateway maps this alias to authorization metadata. Always
		// remove the client value because Aperture does not validate it.
		r.Header.Del(grpcMetadataAuthorization)

		// Requests admitted without authentication must not carry an
		// unverified identity to the backend.
		if !acceptAuth {
			r.Header.Del(l402.HeaderAuthorization)
			r.Header.Del(l402.HeaderMacaroon)
			r.Header.Del(l402.HeaderMacaroonMD)
		}
	}

	// If we got here, it means everything is OK to pass the request to the
	// service backend via the reverse proxy.
	proxyBackend.ServeHTTP(w, r.WithContext(context.WithValue(
		r.Context(), proxiedRequestContextKey{}, proxied,
	)))
}

// canonicalizeRequestPath rejects paths that a backend could resolve to another
// resource than the one Aperture matches, and targets that are not an absolute
// path, and removes empty and dot segments from the rest. It cleans the escaped
// path one segment at a time, so the backend receives every remaining segment
// exactly as the client escaped it, and updates the request target to match the
// cleaned path.
func canonicalizeRequestPath(req *http.Request) bool {
	// Some backends normalize a path segment before routing, dropping
	// parameters or treating an alternate character as a separator, and
	// some truncate one at a control character. A path containing any of
	// those characters can name a different resource there than the one
	// Aperture matched, which also lets a control character hide a parent
	// segment from the exact check below. URL.Path is decoded, so this
	// refuses both the literal and the percent-encoded spellings.
	if strings.ContainsAny(req.URL.Path, ";\\") ||
		strings.IndexFunc(req.URL.Path, unicode.IsControl) >= 0 {
		return false
	}

	// Backends resolve parent segments themselves, so a path with one
	// could select a public service or whitelist entry here and reach a
	// protected resource there.
	for segment := range strings.SplitSeq(req.URL.Path, "/") {
		if segment == ".." {
			return false
		}
	}

	// A target that is not an absolute path is matched without one but
	// reaches the backend as sent, and a dynamic-price resource named after
	// it would not be the service name followed by "/". Only "OPTIONS *"
	// may name no path, and an opaque URI such as "http:x" never names one.
	// An empty path, as in "GET http://host", is forwarded as "/", so that
	// is also the path to match.
	if req.URL.Opaque != "" {
		return false
	}
	escaped := req.URL.EscapedPath()
	if escaped != "" && !strings.HasPrefix(escaped, "/") {
		return escaped == "*" && req.Method == http.MethodOptions
	}

	// Drop empty and "." segments, whether plain or escaped, and keep every
	// other segment exactly as the client escaped it: decoding an escaped
	// reserved character, such as an encoded slash, before cleaning would
	// change which resource the backend sees. A trailing slash is kept,
	// since backends and file servers treat it as naming a different
	// resource.
	var clean strings.Builder
	for segment := range strings.SplitSeq(escaped, "/") {
		name, err := url.PathUnescape(segment)
		if err != nil {
			return false
		}
		if name == "" || name == "." {
			continue
		}
		clean.WriteByte('/')
		clean.WriteString(segment)
	}
	cleanEscaped := clean.String()
	switch {
	case cleanEscaped == "":
		cleanEscaped = "/"

	case strings.HasSuffix(escaped, "/"):
		cleanEscaped += "/"
	}
	if cleanEscaped == escaped {
		return true
	}

	cleanPath, err := url.PathUnescape(cleanEscaped)
	if err != nil {
		return false
	}

	// Like net/url, set RawPath only when it differs from the default
	// encoding of Path.
	req.URL.Path = cleanPath
	req.URL.RawPath = ""
	if req.URL.EscapedPath() != cleanEscaped {
		req.URL.RawPath = cleanEscaped
	}

	// The pricer serializes the request target rather than URL.Path, so
	// it has to name the cleaned path too.
	req.RequestURI = req.URL.RequestURI()

	return true
}

// acceptForService checks authentication, respecting the service's per-service
// AuthScheme setting. If the authenticator is a MultiAuthenticator and the
// service has an AuthScheme set, only matching sub-authenticators are tried.
// Public requests only check L402 credentials.
//
// The second result reports whether an L402 is what authenticated the request.
// A request can carry credentials for several schemes, so one that another
// scheme authenticated can still carry an L402 that nothing verified.
func (p *Proxy) acceptForService(header *http.Header, resourceName string,
	target *Service, public bool) (bool, bool) {

	scheme := target.AuthScheme
	if public {
		// Machine Payments Protocol (MPP) authentication can consume a
		// payment or debit a session, so it cannot validate public requests.
		if scheme == auth.AuthSchemeMPP {
			return false, false
		}

		scheme = auth.AuthSchemeL402
		if target.DynamicPrice.Enabled {
			resourceName = publicResourceName(
				header, target.Name, resourceName,
			)
		}

		// A direct authenticator cannot select a different scheme, so
		// public requests require an L402 authenticator.
		tagged, ok := p.authenticator.(auth.SchemeTagged)
		if ok && tagged.Scheme() != auth.AuthSchemeL402 {
			return false, false
		}
	}

	multi, ok := p.authenticator.(*auth.MultiAuthenticator)
	if !ok {
		// A direct authenticator that declares another scheme cannot
		// have verified an L402.
		accepted := p.authenticator.Accept(header, resourceName)
		tagged, ok := p.authenticator.(auth.SchemeTagged)
		isL402 := !ok || tagged.Scheme() == auth.AuthSchemeL402

		return accepted, accepted && isL402
	}

	// Try L402 on its own first, which is the order the authenticators are
	// composed in anyway, so that a success here is known to be an L402.
	if scheme == "" || strings.Contains(scheme, auth.AuthSchemeL402) {
		accepted := multi.AcceptForScheme(
			header, resourceName, auth.AuthSchemeL402,
		)
		if accepted {
			return true, true
		}
	}

	// Public requests stop at L402, as does a service that only takes it.
	if public || (scheme != "" &&
		!strings.Contains(scheme, auth.AuthSchemeMPP)) {

		return false, false
	}

	accepted := multi.AcceptForScheme(
		header, resourceName, auth.AuthSchemeMPP,
	)

	return accepted, false
}

// connectionTokens are the Connection tokens that name no other header to
// remove, and are kept.
var connectionTokens = []string{"close", "keep-alive", "te", "upgrade"}

// connectionNamesForwardingHeader reports whether the Connection header names
// one of the headers a reverse proxy adds.
func connectionNamesForwardingHeader(header http.Header) bool {
	for _, value := range header["Connection"] {
		for token := range strings.SplitSeq(value, ",") {
			token = textproto.TrimString(token)
			for _, name := range netutil.ForwardingHeaders {
				if strings.EqualFold(token, name) {
					return true
				}
			}
		}
	}

	return false
}

// containsFold reports whether list holds s, ignoring case.
func containsFold(list []string, s string) bool {
	return slices.ContainsFunc(list, func(item string) bool {
		return strings.EqualFold(item, s)
	})
}

// removeConnectionHeaders removes the headers that the Connection header names
// as hop-by-hop, as the reverse proxy would when it forwards the request, and
// keeps only the tokens that name no other header. HTTP/2 forbids the
// Connection header, so this only changes HTTP/1 requests.
func removeConnectionHeaders(header http.Header) {
	var kept []string
	for _, value := range header["Connection"] {
		for token := range strings.SplitSeq(value, ",") {
			token = textproto.TrimString(token)
			if token == "" {
				continue
			}

			standard := false
			for _, name := range connectionTokens {
				if strings.EqualFold(token, name) {
					standard = true
					break
				}
			}
			if standard {
				// Keep each standard token once, so a header
				// that repeats it can't grow the kept list.
				if !containsFold(kept, token) {
					kept = append(kept, token)
				}

				continue
			}

			header.Del(token)
		}
	}

	if len(kept) == 0 {
		header.Del("Connection")
		return
	}
	header["Connection"] = []string{strings.Join(kept, ", ")}
}

// removeUnverifiedL402 deletes the L402 credentials that did not authenticate
// the request, so a backend cannot take one for the caller's identity. When an
// L402 authenticated it, only the header field it was read from keeps L402
// values: an L402 macaroon in another macaroon header is removed even if it
// names the same token, since Aperture verified neither its signature nor its
// caveats. Otherwise every Authorization value containing an L402 and every
// L402 macaroon is removed. Values of other kinds stay, such as the Payment
// credential that authenticated the request or an lnd macaroon a backend
// checks itself.
func removeUnverifiedL402(header http.Header, l402Verified bool) {
	verified := ""
	if l402Verified {
		verified = l402.CredentialHeader(&header)
	}

	// An accepted Payment value is a single base64url token after its
	// scheme, so it never contains an L402 itself.
	if verified != l402.HeaderAuthorization {
		removeHeaderValues(
			header, l402.HeaderAuthorization, l402.ContainsCredential,
		)
	}

	for _, name := range []string{
		l402.HeaderMacaroonMD, l402.HeaderMacaroon,
	} {
		if name != verified {
			removeHeaderValues(header, name, l402.IsMacaroonCredential)
		}
	}
}

// removeHeaderValues deletes the values of a header field that match and keeps
// the others in their order.
func removeHeaderValues(header http.Header, name string,
	matches func(string) bool) {

	var kept []string
	for _, value := range header.Values(name) {
		if !matches(value) {
			kept = append(kept, value)
		}
	}

	header.Del(name)
	for _, value := range kept {
		header.Add(name, value)
	}
}

// publicResourceName returns a signed resource candidate from the same service.
// Authentication still verifies the macaroon against the returned resource
// before any identity is trusted.
//
// A dynamic-price resource is named after its service followed by the request
// path. ValidateServiceName keeps slashes out of service names, so a name that
// equals this service's name, or starts with it and a slash, cannot have been
// issued by any other service. Without that rule a token name could be
// ambiguous between this service and another, and neither this check nor the
// fallback, which is the requested resource itself, could tell them apart.
func publicResourceName(header *http.Header, serviceName,
	fallback string) string {

	mac, _, err := l402.FromHeader(header)
	if err != nil {
		return fallback
	}
	services, err := l402.ServicesFromMacaroon(mac)
	if err != nil {
		return fallback
	}

	resourcePrefix := serviceName + "/"
	for _, service := range services {
		if service.Name == serviceName ||
			strings.HasPrefix(service.Name, resourcePrefix) {

			return service.Name
		}
	}

	return fallback
}

// requestCanceled reports whether a proxied request failed for no other reason
// than that it was canceled before the backend answered. Both the request's
// own context and the error must say so: an error that merely mentions a
// cancellation while the request is still wanted comes from the proxy or the
// backend, and a backend error that happens to coincide with a cancellation is
// still a backend error.
func requestCanceled(r *http.Request, err error) bool {
	return errors.Is(r.Context().Err(), context.Canceled) &&
		errors.Is(err, context.Canceled)
}

// cutOffByWriteTimeout reports whether a canceled request was most likely
// canceled by the proxy's own server. An HTTP/2 server resets a stream whose
// write timeout passes before the backend has sent anything, and that cancels
// the request just as a client hanging up does. The client is still waiting in
// that case, so it is the backend that was too slow. HTTP/1 requests are not
// canceled by the write timeout.
func (p *Proxy) cutOffByWriteTimeout(r *http.Request) bool {
	if p.writeDeadlineWindow <= 0 {
		return false
	}

	proxied, ok := r.Context().Value(
		proxiedRequestContextKey{},
	).(proxiedRequest)
	if !ok || !proxied.http2 {
		return false
	}

	return time.Since(proxied.start) >=
		p.writeDeadlineWindow-writeTimeoutSlack
}

// logProxyError logs a request that the backend never answered.
//
// A request that was canceled before the backend answered is only logged at
// debug level. In nearly all cases the client went away: it closed a stream,
// reset the request or dropped its connection. That is not a fault of the
// proxy or the backend, and clients of long-lived streams do it all the time.
// Requests in flight when the proxy shuts down end the same way.
//
// Everything else is an error, including a request the proxy itself cut off
// because the backend did not answer within the write timeout.
func (p *Proxy) logProxyError(r *http.Request, err error) {
	// The request is the one sent to the backend, so its URL names the
	// backend and the path after any rewrite.
	target := r.URL.Host + r.URL.EscapedPath()

	switch {
	case !requestCanceled(r, err):
		log.Errorf("Error proxying request to backend %s: %v", target,
			err)

	case p.cutOffByWriteTimeout(r):
		log.Errorf("Error proxying request to backend %s: no answer "+
			"within the write timeout of %v: %v", target,
			p.writeDeadlineWindow, err)

	default:
		log.Debugf("Request to backend %s canceled before the "+
			"backend answered: %v", target, err)
	}
}

// UpdateServices re-configures the proxy to use a new set of backend services.
func (p *Proxy) UpdateServices(services []*Service) error {
	// Prepare copies rather than the given services. Callers such as the
	// admin API pass back the *Service values that in-flight requests are
	// still reading, and prepareServices rewrites them in place (compiled
	// regexps, rate limiter, pricer, header map).
	prepared := cloneServices(services)
	err := prepareServices(prepared)
	if err != nil {
		return err
	}

	// The admin API lists the caller's services, so report the defaults
	// that preparing filled in back to them. It may be reading them right
	// now, so leave a value that is already normalized untouched.
	for i, service := range services {
		if service.Auth != prepared[i].Auth {
			service.Auth = prepared[i].Auth
		}
		if service.Price != prepared[i].Price {
			service.Price = prepared[i].Price
		}
		if service.AuthScheme != prepared[i].AuthScheme {
			service.AuthScheme = prepared[i].AuthScheme
		}
	}
	services = prepared

	transport, err := newBackendRoundTripper(
		services, systemRoots(), backendDialTimeout,
		backendTLSHandshakeTimeout,
	)
	if err != nil {
		return err
	}

	proxyBackend := &httputil.ReverseProxy{
		Director:  director(services),
		Transport: &trailerFixingTransport{next: transport},
		ModifyResponse: func(res *http.Response) error {
			addCorsHeaders(res.Header)

			// Inject Payment-Receipt headers if present in the
			// request context. Per the MPP spec, responses with
			// Payment-Receipt must include Cache-Control: private
			// to prevent shared caches from storing receipts.
			if res.Request != nil {
				if receiptHdr, ok := res.Request.Context().Value(
					receiptContextKey{},
				).(http.Header); ok {
					for k, vals := range receiptHdr {
						for _, v := range vals {
							res.Header.Add(k, v)
						}
					}
					res.Header.Set(
						"Cache-Control", "private",
					)
				}
			}

			// For metered requests, observe the response body so
			// the resulting usage is reported to the pricer once
			// the response completes.
			attachUsageObserver(res)

			// For MPP session bearer or open requests, observe it
			// so the estimate deducted at request time is
			// reconciled against what the response actually cost.
			attachSessionObserver(res)

			return nil
		},

		// A backend that never produced a response skips
		// ModifyResponse, and with it the usage observer that returns
		// the reservation taken at authorization time. Release it here
		// so a backend outage or a client that hangs up early cannot
		// quietly eat into the buyer's balance.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request,
			err error) {

			p.logProxyError(r, err)

			if info, ok := r.Context().Value(
				meteringContextKey{},
			).(*meteringInfo); ok {
				releaseReservation(
					info, http.StatusBadGateway,
				)
			}

			w.WriteHeader(http.StatusBadGateway)
		},

		// A negative value means to flush immediately after each write
		// to the client.
		FlushInterval: -1,
	}

	p.servicesMtx.Lock()
	replaced := p.backendTransport
	p.services = services
	p.proxyBackend = proxyBackend
	p.backendTransport = transport
	p.servicesMtx.Unlock()

	// Requests still running on the replaced transports finish on them,
	// but their idle connections would otherwise stay open until the idle
	// timeout.
	if replaced != nil {
		replaced.CloseIdleConnections()
	}

	return nil
}

// Close cleans up the Proxy by closing any remaining open connections.
func (p *Proxy) Close() error {
	p.servicesMtx.RLock()
	defer p.servicesMtx.RUnlock()

	var returnErr error
	for _, s := range p.services {
		if err := s.pricer.Close(); err != nil {
			log.Errorf("error while closing the pricer of "+
				"service %s: %v", s.Name, err)
			returnErr = err
		}
	}

	return returnErr
}

// injectReceiptContext checks if the authenticator implements ReceiptProvider
// and stores receipt headers in the request context for the response modifier.
func (p *Proxy) injectReceiptContext(r *http.Request,
	resourceName string) *http.Request {

	rp, ok := p.authenticator.(auth.ReceiptProvider)
	if !ok {
		return r
	}

	receiptHdr := rp.ReceiptHeader(&r.Header, resourceName)
	if receiptHdr == nil {
		return r
	}

	ctx := context.WithValue(r.Context(), receiptContextKey{}, receiptHdr)
	return r.WithContext(ctx)
}

// answerSessionControl answers a request whose credential tops up or closes an
// MPP session, and reports whether it did. Such a credential pays for the
// change to the session and nothing else, so the request is never forwarded to
// the backend. The answer is the one the session spec gives: 200 with the
// authenticator's status body and the Payment-Receipt.
//
// The caller must only ask for a request that a Payment credential
// authenticated. A gRPC request never gets here, see refuseGrpcSessionControl.
func (p *Proxy) answerSessionControl(w http.ResponseWriter, r *http.Request,
	resourceName string) bool {

	controller, ok := p.authenticator.(auth.SessionController)
	if !ok {
		return false
	}

	body, receiptHdr, ok := controller.SessionControlAnswer(
		&r.Header, resourceName,
	)
	if !ok {
		return false
	}

	header := w.Header()
	addCorsHeaders(header)

	// A response with a Payment-Receipt must not be stored by a shared
	// cache, the same as on a proxied response.
	for k, vals := range receiptHdr {
		for _, v := range vals {
			header.Add(k, v)
		}
	}
	if receiptHdr != nil {
		header.Set("Cache-Control", "private")
	}

	header.Set(hdrContentType, "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)

	return true
}

// refuseGrpcSessionControl refuses a gRPC request whose credential would top up
// or close an MPP session, and reports whether it did. Aperture answers those
// itself rather than forwarding them, and a gRPC call that ends without a
// response message fails on the client, so the client would see an error for
// an action that happened. Refusing it before the authenticator runs keeps the
// session as it was.
//
// A service that never runs MPP never runs the action either, so its requests
// go on as any other.
func (p *Proxy) refuseGrpcSessionControl(w http.ResponseWriter,
	r *http.Request, target *Service) bool {

	if !strings.HasPrefix(r.Header.Get(hdrContentType), hdrTypeGrpc) {
		return false
	}

	// acceptForService only asks a MultiAuthenticator for MPP when the
	// service's scheme allows it.
	_, multi := p.authenticator.(*auth.MultiAuthenticator)
	if multi && target.AuthScheme != "" &&
		!strings.Contains(target.AuthScheme, auth.AuthSchemeMPP) {

		return false
	}

	controller, ok := p.authenticator.(auth.SessionController)
	if !ok {
		return false
	}

	if _, ok := controller.SessionControlAction(&r.Header); !ok {
		return false
	}

	addCorsHeaders(w.Header())
	sendDirectResponseCode(
		w, r, http.StatusOK, codes.Unimplemented,
		"MPP session top-up and close are only served over HTTP",
	)

	return true
}

const (
	// backendDialTimeout bounds connecting to a backend, so a backend that
	// does not answer cannot hold a request until the system gives up.
	backendDialTimeout = 10 * time.Second

	// backendTLSHandshakeTimeout bounds the TLS handshake with a backend.
	backendTLSHandshakeTimeout = 10 * time.Second

	// backendPingInterval is how long an HTTP/2 connection to a backend
	// may stay silent before aperture pings it, and backendPingTimeout how
	// long the backend then has to answer before the connection is
	// closed. Requests on a connection to a backend that stops answering
	// would otherwise wait until their clients give up. A gRPC server by
	// default allows one ping per five minutes and closes the connection
	// after a few earlier ones, which would end every quiet stream on it,
	// so the interval stays above that.
	backendPingInterval = 5*time.Minute + 30*time.Second
	backendPingTimeout  = 15 * time.Second

	// backendWriteByteTimeout closes an HTTP/2 connection to a backend
	// that stops reading it while aperture has data to write.
	backendWriteByteTimeout = 30 * time.Second

	// backendIdleConnTimeout closes a connection to a backend that has no
	// requests. It stays below backendPingInterval, so an idle connection
	// is closed before it is pinged: a gRPC backend would otherwise end it
	// for too many pings, and fail a request sent at that moment.
	backendIdleConnTimeout = 90 * time.Second
)

// newBackendDialer returns the dialer for connections to the backends.
func newBackendDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
}

// newBackendTransport returns the transport for requests to the backends. It
// bounds connection setup, and closes an HTTP/2 connection to a backend that
// stops answering pings or reading. It does not otherwise bound the wait for a
// response: a backend may hold the response headers of a stream until it has
// something to send.
//
// A backend's certificate is verified against certPool, unless skipVerify is
// set.
func newBackendTransport(certPool *x509.CertPool, skipVerify bool,
	dialTimeout, tlsHandshakeTimeout time.Duration) *http.Transport {

	return &http.Transport{
		ForceAttemptHTTP2:   true,
		DialContext:         newBackendDialer(dialTimeout).DialContext,
		TLSHandshakeTimeout: tlsHandshakeTimeout,
		IdleConnTimeout:     backendIdleConnTimeout,
		TLSClientConfig: &tls.Config{
			RootCAs:            certPool,
			InsecureSkipVerify: skipVerify, //nolint:gosec
		},
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:  backendPingInterval,
			PingTimeout:      backendPingTimeout,
			WriteByteTimeout: backendWriteByteTimeout,
		},
	}
}

// backendRoundTripper sends a request to its backend over a transport that
// verifies the backend's certificate, unless verification is turned off for
// the backend's address.
type backendRoundTripper struct {
	// verified holds, for each https backend address whose certificate is
	// verified, the transport for that address. It verifies the backend's
	// certificate for the address's tlsservername, or else for the host
	// in the address. It trusts the system roots and the certificates of
	// the https services at that address only, so a certificate named by
	// one service is not trusted for the backend of a service at another
	// address.
	verified map[string]*addressTransport

	// other is the transport for the other backends, which are reached
	// over plain http. It only trusts the system roots, should it ever
	// see an https backend.
	other *http.Transport

	// unverified is the transport that accepts any certificate. It is nil
	// when verification is not turned off for any address.
	unverified *http.Transport

	// skipVerify is the set of backend addresses whose certificate is not
	// verified.
	skipVerify map[string]struct{}
}

// newBackendRoundTripper returns the round tripper for requests to the backends
// of the given services. The certificate of a backend is verified against the
// given roots and the certificates of the https services at its address.
func newBackendRoundTripper(services []*Service, roots *x509.CertPool,
	dialTimeout, tlsHandshakeTimeout time.Duration) (*backendRoundTripper,
	error) {

	b := &backendRoundTripper{
		verified: make(map[string]*addressTransport),
		other: newBackendTransport(
			roots, false, dialTimeout, tlsHandshakeTimeout,
		),
		skipVerify: skipVerifyAddresses(services),
	}
	if len(b.skipVerify) > 0 {
		b.unverified = newBackendTransport(
			nil, true, dialTimeout, tlsHandshakeTimeout,
		)
	}

	// A transport pools its connections by address, and each has one
	// server name, so each address gets its own.
	for address, backend := range verifiedBackends(services, b.skipVerify) {
		certPaths := certPaths(backend.services)
		certs, err := readCertFiles(certPaths)
		if err != nil {
			return nil, err
		}
		pool, err := certPool(roots, certs)
		if err != nil {
			return nil, err
		}

		serverName := backend.serverName
		newTransport := func(pool *x509.CertPool) *http.Transport {
			transport := newBackendTransport(
				pool, false, dialTimeout, tlsHandshakeTimeout,
			)
			transport.TLSClientConfig.ServerName = serverName

			return transport
		}

		b.verified[address] = newAddressTransport(
			address, roots, certPaths, certs, newTransport(pool),
			newTransport,
		)
	}

	return b, nil
}

// verifiedBackend is an https backend address whose certificate is verified.
type verifiedBackend struct {
	// serverName is the name the backend's certificate is verified for.
	// It is empty for the host in the address.
	serverName string

	// services are the https services with the address.
	services []*Service
}

// verifiedBackends returns the https backend addresses whose certificate is
// verified. The name of an address is the one its services set. Services
// without a name take it, and prepareServices refuses services of one address
// that set different names.
func verifiedBackends(services []*Service,
	skipVerify map[string]struct{}) map[string]*verifiedBackend {

	backends := make(map[string]*verifiedBackend)
	for _, service := range httpsServices(services) {
		if _, ok := skipVerify[service.Address]; ok {
			continue
		}

		backend, ok := backends[service.Address]
		if !ok {
			backend = &verifiedBackend{}
			backends[service.Address] = backend
		}

		backend.services = append(backend.services, service)
		if service.TLSServerName != "" {
			backend.serverName = service.TLSServerName
		}
	}

	return backends
}

// skipVerifyAddresses returns the backend addresses whose certificate is not
// verified, as unverifiedAddresses does. Each service that turned verification
// off is logged, with whether the option is in effect.
func skipVerifyAddresses(services []*Service) map[string]struct{} {
	mixed := mixedSkipVerify(services)
	skip := unverifiedAddresses(services)
	for _, service := range httpsServices(services) {
		if !service.TLSSkipVerify {
			continue
		}

		if mix, ok := mixed[service.Address]; ok {
			log.Warnf("Service %v: tlsskipverify is ignored, the "+
				"certificate of the backend %v is verified "+
				"because the services %q with that address "+
				"do not set it", service.Name, service.Address,
				mix.verified)

			continue
		}

		log.Warnf("Service %v: the TLS certificate of the backend "+
			"%v is not verified (tlsskipverify)", service.Name,
			service.Address)
	}

	return skip
}

// unverifiedAddresses returns the https backend addresses whose certificate is
// not verified. A request is sent to an address, not to a service, so an
// address is only in the set if every https service that names it turned
// verification off.
func unverifiedAddresses(services []*Service) map[string]struct{} {
	mixed := mixedSkipVerify(services)

	skip := make(map[string]struct{})
	for _, service := range httpsServices(services) {
		if !service.TLSSkipVerify {
			continue
		}

		if _, ok := mixed[service.Address]; ok {
			continue
		}

		skip[service.Address] = struct{}{}
	}

	return skip
}

// skipVerifyMix holds the names of the services with and without tlsskipverify
// at one https backend address.
type skipVerifyMix struct {
	// skipped are the services that set tlsskipverify.
	skipped []string

	// verified are the services that do not.
	verified []string
}

// mixedSkipVerify returns the https backend addresses that both services with
// and without tlsskipverify name, with the names of those services.
func mixedSkipVerify(services []*Service) map[string]*skipVerifyMix {
	byAddress := make(map[string]*skipVerifyMix)
	for _, service := range httpsServices(services) {
		mix, ok := byAddress[service.Address]
		if !ok {
			mix = &skipVerifyMix{}
			byAddress[service.Address] = mix
		}

		if service.TLSSkipVerify {
			mix.skipped = append(mix.skipped, service.Name)
		} else {
			mix.verified = append(mix.verified, service.Name)
		}
	}

	for address, mix := range byAddress {
		if len(mix.skipped) == 0 || len(mix.verified) == 0 {
			delete(byAddress, address)
		}
	}

	return byAddress
}

// httpsServices returns the services whose backend is reached over TLS. The
// TLS options of the other services have no effect.
func httpsServices(services []*Service) []*Service {
	var https []*Service
	for _, service := range services {
		if service.Protocol == protocolHTTPS {
			https = append(https, service)
		}
	}

	return https
}

// RoundTrip sends the request over the transport for its backend address.
func (b *backendRoundTripper) RoundTrip(req *http.Request) (*http.Response,
	error) {

	if _, ok := b.skipVerify[req.URL.Host]; ok {
		return b.unverified.RoundTrip(req)
	}

	if transport, ok := b.verified[req.URL.Host]; ok {
		return transport.RoundTrip(req)
	}

	return b.other.RoundTrip(req)
}

// CloseIdleConnections closes the idle connections of all its transports.
func (b *backendRoundTripper) CloseIdleConnections() {
	for _, transport := range b.verified {
		transport.current.Load().CloseIdleConnections()
	}
	b.other.CloseIdleConnections()
	if b.unverified != nil {
		b.unverified.CloseIdleConnections()
	}
}

// certReloadInterval is the least time between two reads of the certificate
// files of a backend address after its certificate failed to verify.
const certReloadInterval = 10 * time.Second

// addressTransport is the transport for one https backend address whose
// certificate is verified. When the backend's certificate fails to verify, it
// reads the address's certificate files again, and if they changed, it
// replaces its transport with one that trusts them. A backend that replaced
// its certificate, and the file with it, is then trusted again without a
// restart.
type addressTransport struct {
	// current is the transport requests are sent over.
	current atomic.Pointer[http.Transport]

	// address is the backend address.
	address string

	// roots are the root certificates a new transport trusts, besides
	// the certificate files.
	roots *x509.CertPool

	// certPaths are the tlscertpath files of the https services at the
	// address.
	certPaths []string

	// newTransport returns a transport for the address that trusts the
	// given pool.
	newTransport func(*x509.CertPool) *http.Transport

	// mu guards certs and lastReload.
	mu sync.Mutex

	// certs are the certificate files the current transport trusts.
	certs []certFile

	// lastReload is when the certificate files were last read again. It
	// is zero if they were not.
	lastReload time.Time
}

// newAddressTransport returns the transport for a backend address that sends
// requests over the given one, which trusts the given roots and certificates.
func newAddressTransport(address string, roots *x509.CertPool,
	certPaths []string, certs []certFile, transport *http.Transport,
	newTransport func(*x509.CertPool) *http.Transport) *addressTransport {

	a := &addressTransport{
		address:      address,
		roots:        roots,
		certPaths:    certPaths,
		newTransport: newTransport,
		certs:        certs,
	}
	a.current.Store(transport)

	return a
}

// RoundTrip sends the request over the current transport. If the backend's
// certificate fails to verify, the certificate files are read again for the
// requests that follow. The failed request is not sent again: nothing reached
// the backend, but the request body is already closed.
func (a *addressTransport) RoundTrip(req *http.Request) (*http.Response,
	error) {

	resp, err := a.current.Load().RoundTrip(req)

	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		a.reloadCerts(time.Now())
	}

	return resp, err
}

// reloadCerts reads the certificate files of the address again, and if they
// changed, replaces the transport with one that trusts them. It reads them at
// most once every certReloadInterval, so a backend that keeps failing does not
// cause a read for each request. Files that cannot be read, or hold no
// certificate, leave the current transport in place.
func (a *addressTransport) reloadCerts(now time.Time) {
	if len(a.certPaths) == 0 {
		return
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.lastReload.IsZero() &&
		now.Sub(a.lastReload) < certReloadInterval {

		return
	}
	a.lastReload = now

	certs, err := readCertFiles(a.certPaths)
	if err == nil && slices.EqualFunc(certs, a.certs, sameCertFile) {
		return
	}

	var pool *x509.CertPool
	if err == nil {
		pool, err = certPool(a.roots, certs)
	}
	if err != nil {
		log.Warnf("Backend %v: unable to reload the tlscertpath "+
			"certificates, keeping the current ones: %v",
			a.address, err)

		return
	}

	a.certs = certs
	replaced := a.current.Swap(a.newTransport(pool))
	replaced.CloseIdleConnections()

	log.Infof("Backend %v: the tlscertpath certificates changed, "+
		"using them from now on", a.address)
}

// director returns a function that rewrites an incoming request to be
// forwarded to one of the given backend services.
func director(services []*Service) func(*http.Request) {
	return func(req *http.Request) {
		directRequest(req, services)
	}
}

// directRequest rewrites an incoming request to be forwarded to the backend
// service it matches.
func directRequest(req *http.Request, services []*Service) {
	target, ok := matchService(req, services)
	if ok {
		// Rewrite address and protocol in the request so the
		// real service is called instead.
		req.Host = target.Address
		req.URL.Host = target.Address
		req.URL.Scheme = target.Protocol

		target.rewriteRequestPath(req)

		// Make sure we always forward the authorization in the
		// correct/default format so the backend knows what to do
		// with it. For MPP Payment credentials, the header is
		// already in the correct format and doesn't need rewriting.
		mac, preimage, err := l402.FromHeader(&req.Header)
		if err == nil {
			// It could be that there is no auth information because
			// none is needed for this particular request. So we
			// only continue if no error is set.
			err := l402.SetHeader(&req.Header, mac, preimage)
			if err != nil {
				log.Errorf("could not set header: %v", err)
			}
		}

		// Now overwrite header fields of the client request with the
		// fields from the configuration file. This must replace rather
		// than append: the client's own Authorization (the L402 header
		// itself) would otherwise ride ahead of a configured upstream
		// credential, and backends that read only the first value
		// would reject the request.
		for name, value := range target.Headers {
			req.Header.Set(name, value)
		}
	}
}

// systemRoots returns the system root certificates. If they cannot be loaded,
// it logs a warning and returns an empty pool, so backends are only verified
// against their tlscertpath.
func systemRoots() *x509.CertPool {
	roots, err := x509.SystemCertPool()
	if err != nil {
		log.Warnf("Unable to load the system root certificates, "+
			"backends are verified against their tlscertpath "+
			"only: %v", err)

		return x509.NewCertPool()
	}

	return roots
}

// certFile is a certificate file named by a tlscertpath.
type certFile struct {
	// path is the file's path.
	path string

	// pem is the file's content.
	pem []byte
}

// sameCertFile reports whether two reads of certificate files are the same.
func sameCertFile(a, b certFile) bool {
	return a.path == b.path && bytes.Equal(a.pem, b.pem)
}

// certPaths returns the tlscertpath of each given service that has one.
func certPaths(services []*Service) []string {
	var paths []string
	for _, service := range services {
		if service.TLSCertPath != "" {
			paths = append(paths, service.TLSCertPath)
		}
	}

	return paths
}

// readCertFiles reads the certificate files at the given paths.
func readCertFiles(paths []string) ([]certFile, error) {
	certs := make([]certFile, 0, len(paths))
	for _, path := range paths {
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}

		certs = append(certs, certFile{path: path, pem: pem})
	}

	return certs, nil
}

// certPool returns the certificates the certificate of a backend address is
// verified against: the given roots, and the given certificate files. The
// roots are not changed.
func certPool(roots *x509.CertPool, certs []certFile) (*x509.CertPool,
	error) {

	cp := roots.Clone()
	for _, cert := range certs {
		if !cp.AppendCertsFromPEM(cert.pem) {
			return nil, fmt.Errorf("%w: %s", errBadBackendCert,
				cert.path)
		}
	}

	return cp, nil
}

// matchService tries to match a backend service to an HTTP request by regular
// expression matching the host and path.
func matchService(req *http.Request, services []*Service) (*Service, bool) {
	for _, service := range services {
		hostRegexp := service.compiledHostRegexp
		if !hostRegexp.MatchString(req.Host) {
			log.Tracef("Req host [%s] doesn't match [%s].",
				req.Host, hostRegexp)
			continue
		}

		if service.compiledPathRegexp == nil {
			log.Debugf("Host [%s] matched pattern [%s] and path "+
				"expression is empty. Using service [%s].",
				req.Host, hostRegexp, service.Address)
			return service, true
		}

		pathRegexp := service.compiledPathRegexp
		if !pathRegexp.MatchString(req.URL.Path) {
			log.Tracef("Req path [%s] doesn't match [%s].",
				req.URL.Path, pathRegexp)
			continue
		}

		log.Debugf("Host [%s] matched pattern [%s] and path [%s] "+
			"matched [%s]. Using service [%s].",
			req.Host, hostRegexp, req.URL.Path, pathRegexp,
			service.Address)
		return service, true
	}
	log.Debugf("No backend service matched request [%s%s].", req.Host,
		req.URL.Path)
	return nil, false
}

// addCorsHeaders adds HTTP header fields that are required for Cross Origin
// Resource Sharing. These header fields are needed to signal to the browser
// that it's ok to allow requests to sub domains, even if the JS was served from
// the top level domain.
//
// This runs over the backend's own response headers on the way out, and a
// backend that sets its own CORS headers, which any service that can also be
// reached directly will do, would otherwise end up with two of each. What that
// duplication means depends on the field, so the two kinds are handled
// differently.
//
// Access-Control-Allow-Origin is single-valued. Two of them is not a more
// emphatic "*", it is invalid per the fetch standard and the browser rejects
// the response outright, so aperture's view replaces whatever was there.
//
// The other three are list-based fields. Per RFC 9110 repeated field lines are
// combined with ", " and the fetch standard's "get, decode, and split" reads
// them as one list, so a duplicate there was never invalid: it merged. Which
// means replacing them would silently drop the backend's own entries, and a
// backend exposing Access-Control-Expose-Headers: X-Request-Id would find that
// header unreadable from JS the moment it moved behind aperture. So aperture's
// entries are merged into whatever the backend already asked for.
func addCorsHeaders(header http.Header) {
	log.Debugf("Adding CORS headers to response.")

	header.Set("Access-Control-Allow-Origin", "*")

	mergeCorsList(header, "Access-Control-Allow-Methods",
		"GET", "POST", "OPTIONS")
	mergeCorsList(header, "Access-Control-Expose-Headers",
		"WWW-Authenticate", "Payment-Receipt", "Retry-After")

	// Content-Type has to be allowed for any JSON API behind the proxy. A
	// POST carrying application/json is not a simple request, so the
	// browser preflights it, and we answer that preflight ourselves
	// without ever consulting the backend.
	mergeCorsList(
		header, "Access-Control-Allow-Headers",
		"Content-Type", "Authorization", "Grpc-Metadata-macaroon",
		"WWW-Authenticate", "Payment-Receipt",
	)
}

// mergeCorsList adds the given entries to a list-based CORS header field,
// keeping whatever the backend already put there and skipping any entry it had
// already named. The result is written as a single field line, which is the
// unambiguous form: repeated lines are legal here but only because every
// reader has to join them first, and there is no reason to make them.
//
// Matching is case-insensitive because header names are, and a backend that
// wrote "content-type" means the same thing we do.
func mergeCorsList(header http.Header, field string, entries ...string) {
	var (
		merged []string
		seen   = make(map[string]struct{})
	)

	add := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}

		key := strings.ToLower(entry)
		if _, ok := seen[key]; ok {
			return
		}

		seen[key] = struct{}{}
		merged = append(merged, entry)
	}

	// The backend's own entries come first, so a browser reading the list
	// sees them in the order that service published them.
	for _, line := range header.Values(field) {
		for _, entry := range strings.Split(line, ",") {
			add(entry)
		}
	}

	for _, entry := range entries {
		add(entry)
	}

	header.Set(field, strings.Join(merged, ", "))
}

// freshChallengeHeader mints a challenge quoting the given set of prices,
// falling back to the single-price interface for an authenticator that has no
// use for more than the one-shot charge price. A MultiAuthenticator only offers
// the schemes the service accepts.
func (p *Proxy) freshChallengeHeader(ctx context.Context, target *Service,
	serviceName string, prices auth.ChallengePrices) (http.Header, error) {

	if multi, ok := p.authenticator.(*auth.MultiAuthenticator); ok {
		return multi.FreshChallengeHeaderForScheme(
			ctx, serviceName, prices, target.AuthScheme,
		)
	}

	if priced, ok := p.authenticator.(auth.PricedChallenger); ok {
		return priced.FreshChallengeHeaderWithPrices(
			ctx, serviceName, prices,
		)
	}

	return p.authenticator.FreshChallengeHeader(
		ctx, serviceName, prices.Charge,
	)
}

// defaultChallengeTimeout bounds how long one challenge holds its slot,
// including its invoices, the secret and transaction writes and the pricer
// calls. Revoking the secret of a failed mint or recording a minted one can
// add up to 5s. It is above lnd's 10s AddInvoice deadline and below the
// default 30s write timeout. A Wavelength wallet's own 30s bound is cut to it.
const defaultChallengeTimeout = 25 * time.Second

// abortIfRequestDone aborts a request whose challenge failed because its
// client left, instead of logging an error and writing a response nobody
// reads.
func abortIfRequestDone(r *http.Request, err error) {
	if r.Context().Err() == nil {
		return
	}

	log.Debugf("Request context done while minting challenge: %v", err)
	panic(http.ErrAbortHandler)
}

// handlePaymentRequired returns fresh challenge header fields and status code
// to the client signaling that a payment is required to fulfil the request.
func (p *Proxy) handlePaymentRequired(w http.ResponseWriter, r *http.Request,
	target *Service, serviceName string, servicePrice int64) {

	// A request whose context is already done gets no challenge, so no
	// invoice is minted for a client that is gone. A client that leaves
	// during the mint cancels the calls still in flight, but invoices
	// already added stay. Go's HTTP/1.x server also ends the context
	// when a client closes only its sending side after its request.
	// Such a client can therefore get no response instead of a 402.
	// Aborting, instead of returning, prevents an empty 200 response.
	if r.Context().Err() != nil {
		log.Debugf("Request context done, minting no challenge")
		panic(http.ErrAbortHandler)
	}

	remoteIP := p.clientIP(r)
	prefixLog := NewIPPrefixLog(log, remoteIP)

	// Bound how many challenges are minted at once, so challenges from
	// many networks cannot pile up work on the invoice backend. This comes
	// before the per-network limit, so a refused request does not use up
	// its network's challenges, and it writes nothing.
	if slots := p.challengeSlots; slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()

		default:
			prefixLog.Debugf("Too many challenges in progress, " +
				"refusing a new one")
			addCorsHeaders(w.Header())
			sendRetryAfterResponse(
				w, r, time.Second,
				"too many challenges in progress",
			)

			return
		}
	}

	// Give the challenge one deadline, so a store, pricer or invoice
	// backend that does not answer cannot hold its slot for long.
	timeout := p.challengeTimeout
	if timeout <= 0 {
		timeout = defaultChallengeTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	// Every challenge mints invoices before anyone has paid, so bound how
	// many one client network can request before touching the invoice
	// backend. Some backends cap their unpaid invoices, and a flood of
	// challenges would then fail for every client until the invoices
	// expire.
	if p.challengeLimiter != nil {
		key := ExtractRateLimitKey(r, remoteIP, false)
		allowed, retryAfter := p.challengeLimiter.Allow(r, key)
		if !allowed {
			prefixLog.Infof("Challenge limit exceeded for key %s, "+
				"retry after %v", key, retryAfter)
			addCorsHeaders(w.Header())
			sendRateLimitResponse(w, r, retryAfter)

			return
		}
	}

	// The intents a challenge can carry ask different questions of the
	// pricer. L402 and the MPP charge intent quote a one-shot purchase,
	// which on a metered service is a whole token bundle, while the MPP
	// session intent quotes what one request drawn against a prepaid
	// balance costs. Quote both, so a session's per-unit amount is not the
	// price of a bundle.
	prices := quoteSessionPrices(ctx, r, target, servicePrice)

	header, err := p.freshChallengeHeader(ctx, target, serviceName, prices)
	if err != nil {
		abortIfRequestDone(r, err)
		log.Errorf("Error creating new challenge header: %v", err)
		sendDirectResponse(
			w, r, http.StatusInternalServerError,
			"challenge failure",
		)
		return
	}

	// For metered services, the pricer must learn about the minted token
	// before the challenge goes out: once the client pays, the pricer is
	// the one honoring the purchased balance. If it cannot be notified,
	// the challenge must not be sent, as the client would pay for a
	// bundle the pricer will not honor.
	err = notifyChallengeMinted(ctx, r, target, header, servicePrice)
	if err != nil {
		abortIfRequestDone(r, err)
		log.Errorf("Error notifying pricer of minted challenge: %v",
			err)
		sendPricerError(w, r, err, "challenge failure")
		return
	}

	addCorsHeaders(header)

	// Set Cache-Control: no-store per the Payment HTTP Authentication
	// Scheme spec to prevent caching of challenge responses.
	header.Set("Cache-Control", "no-store")

	for name, value := range header {
		w.Header().Set(name, value[0])
		for i := 1; i < len(value); i++ {
			w.Header().Add(name, value[i])
		}
	}

	// Check if a Payment scheme challenge is present. If so, use RFC
	// 9457 Problem Details JSON in the response body per the MPP spec.
	//
	// The header is parsed rather than prefix-matched, because a Payment
	// challenge need not open its field value: RFC 9110 Section 5.3 lets
	// anything on the path fold repeated header lines into one
	// comma-joined value, which leaves the challenge sitting behind
	// another scheme's. The auth-scheme token is also case-insensitive
	// per RFC 9110 Section 11.1, which a prefix match does not honor.
	challenges, parseErr := mpp.ParseChallengeHeaders(header)
	hasMPP := parseErr == nil && len(challenges) > 0

	if hasMPP {
		w.Header().Set("Content-Type", mpp.ProblemContentType)
		w.WriteHeader(http.StatusPaymentRequired)
		w.Write(mpp.PaymentRequiredProblem()) //nolint:errcheck
	} else {
		sendDirectResponse(
			w, r, http.StatusPaymentRequired,
			"payment required",
		)
	}
}

// sendDirectResponse sends a response directly to the client without proxying
// anything to a backend. The given error is transported in a way the client can
// understand. This means, for a gRPC client it is sent as specific header
// fields.
func sendDirectResponse(w http.ResponseWriter, r *http.Request,
	statusCode int, errInfo string) {

	sendDirectResponseCode(w, r, statusCode, codes.Internal, errInfo)
}

// sendPricerError answers a request the price server could not price. A price
// server that rejects the request itself with InvalidArgument, for example
// because it names a model the server does not price, gets a 400 with the
// server's reason, so the client can tell a bad request from a broken server.
// The reason is the price server's own message, cut to maxPricerMessage bytes,
// even when err wraps the status. Any other failure stays a 500 with errInfo.
func sendPricerError(w http.ResponseWriter, r *http.Request, err error,
	errInfo string) {

	var withStatus interface{ GRPCStatus() *status.Status }
	if errors.As(err, &withStatus) {
		st := withStatus.GRPCStatus()
		if st.Code() == codes.InvalidArgument {
			addCorsHeaders(w.Header())
			sendDirectResponseCode(
				w, r, http.StatusBadRequest,
				codes.InvalidArgument, "invalid request: "+
					truncateMessage(st.Message()),
			)

			return
		}
	}

	sendDirectResponse(w, r, http.StatusInternalServerError, errInfo)
}

// maxPricerMessage bounds the price server's reason that is passed on to a
// client. meterd's reason quotes the model the client sent, which can be as
// long as the request body.
const maxPricerMessage = 256

// truncateMessage cuts msg to at most maxPricerMessage bytes, dropping a
// character the cut splits, and marks a cut message with "...".
func truncateMessage(msg string) string {
	if len(msg) <= maxPricerMessage {
		return msg
	}

	return strings.ToValidUTF8(msg[:maxPricerMessage], "") + "..."
}

// encodeGrpcMessage percent-encodes msg for the Grpc-Message header field, as
// the gRPC spec requires: every byte outside printable ASCII, and the percent
// sign itself, becomes %XX. The message can quote a model name the client
// sent, which may hold any of those bytes.
func encodeGrpcMessage(msg string) string {
	var sb strings.Builder
	for i := 0; i < len(msg); i++ {
		c := msg[i]
		if c >= ' ' && c <= '~' && c != '%' {
			sb.WriteByte(c)
			continue
		}

		fmt.Fprintf(&sb, "%%%02X", c)
	}

	return sb.String()
}

// sendDirectResponseCode sends an error to the client: statusCode to an HTTP
// client, and grpcCode in the Grpc-Status header field to a gRPC client.
func sendDirectResponseCode(w http.ResponseWriter, r *http.Request,
	statusCode int, grpcCode codes.Code, errInfo string) {

	// Find out if the client is a normal HTTP or a gRPC client. Every gRPC
	// request should have the Content-Type header field set accordingly
	// so we can use that.
	switch {
	case strings.HasPrefix(r.Header.Get(hdrContentType), hdrTypeGrpc):
		w.Header().Set(hdrGrpcStatus, strconv.Itoa(int(grpcCode)))
		w.Header().Set(hdrGrpcMessage, encodeGrpcMessage(errInfo))

		// As per the gRPC spec, we need to send a 200 OK status code
		// even if the request failed. The Grpc-Status and Grpc-Message
		// header fields are enough to inform any gRPC compliant client
		// about the error. See:
		// https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md#responses
		w.WriteHeader(http.StatusOK)

	default:
		http.Error(w, errInfo, statusCode)
	}
}

// sendRateLimitResponse sends a rate limit exceeded response to the client.
// For HTTP clients, it returns 429 Too Many Requests with Retry-After header.
// For gRPC clients, it returns a ResourceExhausted status.
func sendRateLimitResponse(w http.ResponseWriter, r *http.Request,
	retryAfter time.Duration) {

	sendRetryAfterResponse(w, r, retryAfter, "rate limit exceeded")
}

// sendRetryAfterResponse sends 429 with Retry-After and the given message, or
// ResourceExhausted to gRPC clients.
func sendRetryAfterResponse(w http.ResponseWriter, r *http.Request,
	retryAfter time.Duration, msg string) {

	// Round up to ensure clients don't retry before the limit resets.
	retrySeconds := int(math.Ceil(retryAfter.Seconds()))
	if retrySeconds < 1 {
		retrySeconds = 1
	}

	// Set Retry-After header for both HTTP and gRPC.
	w.Header().Set("Retry-After", strconv.Itoa(retrySeconds))

	// Check if this is a gRPC request.
	if strings.HasPrefix(r.Header.Get(hdrContentType), hdrTypeGrpc) {
		w.Header().Set(
			hdrGrpcStatus,
			strconv.Itoa(int(codes.ResourceExhausted)),
		)
		w.Header().Set(hdrGrpcMessage, msg)

		// gRPC requires 200 OK even for errors.
		w.WriteHeader(http.StatusOK)
	} else {
		http.Error(w, msg, http.StatusTooManyRequests)
	}
}

type trailerFixingTransport struct {
	next http.RoundTripper
}

// RoundTrip is a transport round tripper implementation that fixes an issue
// in the official httputil.ReverseProxy implementation. Apparently the HTTP/2
// trailers aren't properly forwarded in some cases. We fix this by always
// copying the Grpc-Status and Grpc-Message fields to the trailers, as those are
// usually expected to be in the trailer fields.
// Inspired by https://github.com/elazarl/goproxy/issues/408.
func (l *trailerFixingTransport) RoundTrip(req *http.Request) (*http.Response,
	error) {

	resp, err := l.next.RoundTrip(req)
	if resp != nil && len(resp.Trailer) == 0 {
		if len(resp.Header.Values(hdrGrpcStatus)) > 0 {
			resp.Trailer = make(http.Header)
			grpcStatus := resp.Header.Get(hdrGrpcStatus)
			grpcMessage := resp.Header.Get(hdrGrpcMessage)
			resp.Trailer.Add(hdrGrpcStatus, grpcStatus)
			resp.Trailer.Add(hdrGrpcMessage, grpcMessage)
		}
	}
	return resp, err
}

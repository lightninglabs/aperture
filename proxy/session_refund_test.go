package proxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/stretchr/testify/require"
)

const (
	// refundTestFreebie grants one free request per client.
	refundTestFreebie auth.Level = "freebie 1"

	// refundTestPublicPath whitelists the /public path.
	refundTestPublicPath = "^/public$"
)

// oneRequestPerDay allows a single request, so the next one is rate limited.
var oneRequestPerDay = []*RateLimitConfig{{
	Requests: 1,
	Per:      24 * time.Hour,
	Burst:    1,
}}

// refundingSettler returns a session settler that records every settlement,
// so a test can count the returned charges.
func refundingSettler() *fakeSessionSettler {
	settler := newFakeSessionSettler()
	settler.settlements = make(chan settlement, 4)

	return settler
}

// requireChargeReturned asserts the settler got back exactly one charge, in
// full, and nothing else.
func requireChargeReturned(t *testing.T, settler *fakeSessionSettler) {
	t.Helper()

	require.Len(t, settler.settlements, 1)
	require.Equal(t, settlement{
		sessionID: settler.sessionID,
		charged:   settler.charged,
		actual:    0,
	}, <-settler.settlements)
}

// TestRateLimitedSessionRequestGetsChargeBack checks that a session request
// the rate limiter refuses gets back what the authenticator charged it.
func TestRateLimitedSessionRequestGetsChargeBack(t *testing.T) {
	for _, authLevel := range []auth.Level{"on", refundTestFreebie} {
		t.Run(string(authLevel), func(t *testing.T) {
			settler := refundingSettler()
			service := &Service{
				Auth:       authLevel,
				RateLimits: oneRequestPerDay,
			}
			p, received := newPublicAuthProxy(t, service, settler)

			// The first request is served, so its charge stands.
			response := servePublicAuthRequest(
				p, "/", "192.0.2.1", nil,
			)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
			require.Empty(t, settler.settlements)

			response = servePublicAuthRequest(
				p, "/", "192.0.2.1", nil,
			)
			require.Equal(
				t, http.StatusTooManyRequests, response.Code,
			)
			requireChargeReturned(t, settler)
			require.Empty(t, received)
		})
	}
}

// TestUnansweredSessionRequestGetsChargeBack checks that a session request the
// backend never answers gets back what the authenticator charged it.
func TestUnansweredSessionRequestGetsChargeBack(t *testing.T) {
	settler := refundingSettler()
	service := &Service{Auth: "on"}
	p, _ := newPublicAuthProxy(t, service, settler)

	// Take an address and close it again, so nothing listens there.
	backend := httptest.NewServer(http.NotFoundHandler())
	service.Address = strings.TrimPrefix(backend.URL, "http://")
	backend.Close()

	response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusBadGateway, response.Code)
	requireChargeReturned(t, settler)
}

// TestWhitelistedSessionRequestIsNotRefunded checks that a request on a
// whitelisted path, which no payment action charged, gets nothing back when the
// rate limiter refuses it.
func TestWhitelistedSessionRequestIsNotRefunded(t *testing.T) {
	settler := refundingSettler()
	service := &Service{
		Auth:               "on",
		AuthWhitelistPaths: []string{refundTestPublicPath},
		RateLimits:         oneRequestPerDay,
	}
	p, received := newPublicAuthProxy(t, service, settler)

	response := servePublicAuthRequest(p, "/public", "192.0.2.1", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	response = servePublicAuthRequest(p, "/public", "192.0.2.1", nil)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	require.Empty(t, settler.settlements)
	require.Zero(t, settler.checks)
}

// TestHungUpSessionRequestKeepsCharge checks that a session request whose
// client hangs up after the backend got it keeps its charge, since the backend
// may already have done the work.
func TestHungUpSessionRequestKeepsCharge(t *testing.T) {
	settler := refundingSettler()
	service := &Service{Auth: "on"}
	p, _ := newPublicAuthProxy(t, service, settler)
	arrived := holdingBackend(t, service)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(
		ctx, http.MethodGet, "http://proxy/", nil,
	)
	recorder := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		p.ServeHTTP(recorder, req)
	}()

	<-arrived
	cancel()
	<-served

	require.Equal(t, http.StatusBadGateway, recorder.Code)
	require.Empty(t, settler.settlements)
}

// TestSlowBackendSessionRequestGetsChargeBack checks that a session request
// the proxy cuts off because the backend did not answer within the write
// timeout gets its charge back. The HTTP/2 server cancels such a request just
// as a client hanging up does, but the client was still waiting.
func TestSlowBackendSessionRequestGetsChargeBack(t *testing.T) {
	const writeTimeout = 300 * time.Millisecond

	settler := refundingSettler()
	service := &Service{Auth: "on"}
	p, _ := newPublicAuthProxy(t, service, settler)
	holdingBackend(t, service)
	p.SetWriteDeadlineWindow(writeTimeout)

	front := httptest.NewUnstartedServer(http.HandlerFunc(p.ServeHTTP))
	front.EnableHTTP2 = true
	front.Config.WriteTimeout = writeTimeout
	front.StartTLS()
	t.Cleanup(front.Close)

	// The backend never answers, so the request fails once the write
	// timeout passes.
	get := func() error {
		resp, err := front.Client().Get(front.URL + "/")
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		return nil
	}
	require.Error(t, get())

	select {
	case got := <-settler.settlements:
		require.Equal(t, settlement{
			sessionID: settler.sessionID,
			charged:   settler.charged,
			actual:    0,
		}, got)
	case <-time.After(5 * time.Second):
		t.Fatal("charge was not returned")
	}
}

// TestTorHungUpSessionRequestKeepsCharge checks that a session request whose
// HTTP/2 client hangs up keeps its charge on a server without a write timeout,
// such as the Tor listener, however long the request ran. That server never
// cuts a request off, even though it shares the proxy and its write deadline
// window with the main server.
func TestTorHungUpSessionRequestKeepsCharge(t *testing.T) {
	const window = 100 * time.Millisecond

	settler := refundingSettler()
	service := &Service{Auth: "on"}
	p, _ := newPublicAuthProxy(t, service, settler)
	arrived := holdingBackend(t, service)
	p.SetWriteDeadlineWindow(window)

	// Serve the proxy as the Tor listener does: plaintext HTTP/2 on a
	// server with no write timeout.
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{
		Handler:           http.HandlerFunc(p.ServeHTTP),
		Protocols:         &h2c,
		ReadHeaderTimeout: time.Minute,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	client := &http.Client{Transport: &http.Transport{Protocols: &h2c}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(
			ctx, http.MethodGet,
			"http://"+listener.Addr().String()+"/", nil,
		)
		if err != nil {
			failed <- err
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			failed <- err
			return
		}
		defer resp.Body.Close()
		failed <- nil
	}()

	// Hang up well after the window has passed.
	<-arrived
	time.Sleep(3 * window)
	cancel()
	require.ErrorIs(t, <-failed, context.Canceled)

	require.Never(t, func() bool {
		return len(settler.settlements) > 0
	}, 500*time.Millisecond, 10*time.Millisecond)
}

// TestCanceledRateLimitedSessionRequestGetsChargeBack checks that a session
// request the rate limiter refuses gets its charge back even if its client has
// already gone.
func TestCanceledRateLimitedSessionRequestGetsChargeBack(t *testing.T) {
	settler := refundingSettler()
	service := &Service{Auth: "on", RateLimits: oneRequestPerDay}
	p, received := newPublicAuthProxy(t, service, settler)

	response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(
		ctx, http.MethodGet, "http://proxy/", nil,
	)
	req.RemoteAddr = "192.0.2.1:1"
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusTooManyRequests, recorder.Code)
	requireChargeReturned(t, settler)
}

// TestL402SessionRequestOnFreebieIsNotRefunded checks that a request L402
// authenticated on a freebie service gets no session refund when it is rate
// limited, even if it also presents a session credential the settler
// recognizes. No session was charged for it.
func TestL402SessionRequestOnFreebieIsNotRefunded(t *testing.T) {
	settler := refundingSettler()
	service := &Service{
		Auth:       refundTestFreebie,
		AuthScheme: auth.AuthSchemeL402MPP,
		RateLimits: oneRequestPerDay,
	}
	multi := auth.NewMultiAuthenticator(
		acceptingL402Authenticator{}, settler,
	)
	p, received := newPublicAuthProxy(t, service, multi)

	response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	response = servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	require.Empty(t, settler.settlements)
	require.Zero(t, settler.checks)
}

// TestSessionChargeIsClaimedOnce checks that a charge is either returned or
// settled by the response observer, never both and never twice.
func TestSessionChargeIsClaimedOnce(t *testing.T) {
	settler := refundingSettler()
	p := &Proxy{authenticator: settler}
	r, recorded := p.withSessionCharge(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/", nil),
	)
	require.True(t, recorded)

	returnSessionCharge(r)
	returnSessionCharge(r)
	requireChargeReturned(t, settler)

	// The observer leaves a returned charge alone.
	info := sessionInfo(newFakeSessionPricer(), settler)
	info.charge = sessionChargeFrom(r)
	res := sessionResponse(t, info, http.StatusOK, "{}")
	body := res.Body
	attachSessionObserver(res)
	require.Equal(t, body, res.Body)
	require.NoError(t, res.Body.Close())
}

// TestSessionUpgradeLeavesChargeUnclaimed checks that the response observer
// does not claim the charge of a protocol upgrade, which it does not settle, so
// the charge can still be returned if the upgrade fails.
func TestSessionUpgradeLeavesChargeUnclaimed(t *testing.T) {
	settler := refundingSettler()
	p := &Proxy{authenticator: settler}
	r, recorded := p.withSessionCharge(
		httptest.NewRecorder(),
		httptest.NewRequest(http.MethodGet, "/", nil),
	)
	require.True(t, recorded)

	info := sessionInfo(newFakeSessionPricer(), settler)
	info.charge = sessionChargeFrom(r)
	res := sessionResponse(t, info, http.StatusSwitchingProtocols, "")
	attachSessionObserver(res)
	require.NoError(t, res.Body.Close())

	returnSessionCharge(r)
	requireChargeReturned(t, settler)
}

// holdingBackend points the service at a backend that holds every request open
// until the proxy gives up on it or the test ends. It returns a channel that
// receives a value for each request the backend gets.
func holdingBackend(t *testing.T, service *Service) <-chan struct{} {
	t.Helper()

	arrived := make(chan struct{}, 4)
	testDone := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			arrived <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-testDone:
			}
		},
	))
	t.Cleanup(backend.Close)
	t.Cleanup(func() { close(testDone) })
	service.Address = strings.TrimPrefix(backend.URL, "http://")

	return arrived
}

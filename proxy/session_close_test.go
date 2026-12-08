package proxy

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/stretchr/testify/require"
)

// trackingSettler is a session settler whose close waits for the requests it
// charged. A test closes stop to start a close of the session.
type trackingSettler struct {
	*fakeSessionSettler

	stop chan struct{}
	ends chan string
}

func newTrackingSettler() *trackingSettler {
	return &trackingSettler{
		fakeSessionSettler: refundingSettler(),
		stop:               make(chan struct{}),
		ends:               make(chan string, 4),
	}
}

func (s *trackingSettler) SessionStopped(_ string) <-chan struct{} {
	return s.stop
}

func (s *trackingSettler) BearerSessionRequest(_ *http.Header) (string,
	bool) {

	return s.sessionID, true
}

func (s *trackingSettler) EndSessionRequest(sessionID string) {
	s.ends <- sessionID
}

// requireEndedOnce asserts the request was reported done exactly once.
func requireEndedOnce(t *testing.T, settler *trackingSettler) {
	t.Helper()

	select {
	case sessionID := <-settler.ends:
		require.Equal(t, settler.sessionID, sessionID)
	case <-time.After(5 * time.Second):
		t.Fatal("request was not reported done")
	}
	require.Never(t, func() bool {
		return len(settler.ends) > 0
	}, 50*time.Millisecond, 10*time.Millisecond)
}

// blockingSessionPricer holds every settlement until release is closed.
type blockingSessionPricer struct {
	*fakeSessionPricer

	release chan struct{}
}

func (b *blockingSessionPricer) SettleSession(ctx context.Context,
	usage *pricer.SessionUsage) (int64, error) {

	<-b.release

	return b.fakeSessionPricer.SettleSession(ctx, usage)
}

// TestServedSessionRequestEnds checks that a served session request is
// reported done once, so a close of the session does not wait for it.
func TestServedSessionRequestEnds(t *testing.T) {
	for _, authLevel := range []auth.Level{"on", refundTestFreebie} {
		t.Run(string(authLevel), func(t *testing.T) {
			settler := newTrackingSettler()
			service := &Service{Auth: authLevel}
			p, received := newPublicAuthProxy(t, service, settler)

			response := servePublicAuthRequest(
				p, "/", "192.0.2.1", nil,
			)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
			requireEndedOnce(t, settler)
		})
	}
}

// TestRefusedSessionRequestEnds checks that a session request the rate limiter
// refuses gets its charge back and is then reported done once.
func TestRefusedSessionRequestEnds(t *testing.T) {
	settler := newTrackingSettler()
	service := &Service{Auth: "on", RateLimits: oneRequestPerDay}
	p, received := newPublicAuthProxy(t, service, settler)

	response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received
	requireEndedOnce(t, settler)

	response = servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusTooManyRequests, response.Code)
	requireChargeReturned(t, settler.fakeSessionSettler)
	requireEndedOnce(t, settler)
}

// TestSessionRequestEndsAfterSettlement checks that a metered session request
// is only reported done once its settlement has landed, which is after the
// handler returns. A close that went ahead earlier would lose the settlement.
func TestSessionRequestEndsAfterSettlement(t *testing.T) {
	settler := newTrackingSettler()
	service := &Service{Auth: "on"}
	p, received := newPublicAuthProxy(t, service, settler)

	sessionPricer := &blockingSessionPricer{
		fakeSessionPricer: newFakeSessionPricer(),
		release:           make(chan struct{}),
	}
	sessionPricer.cost = 9
	service.DynamicPrice.Enabled = true
	service.pricer = sessionPricer

	response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	// The handler has returned, but the settlement has not landed.
	require.Never(t, func() bool {
		return len(settler.ends) > 0
	}, 100*time.Millisecond, 10*time.Millisecond)

	close(sessionPricer.release)
	requireEndedOnce(t, settler)
	require.Equal(t, settlement{
		sessionID: settler.sessionID,
		charged:   settler.charged,
		actual:    9,
	}, <-settler.settlements)
}

// TestSessionCloseStopsRequest checks that a close of the session ends a
// request that is still waiting on the backend and reports it done, instead of
// leaving the close to wait for it. The request keeps its charge, as one whose
// client hung up does, since the backend may already be doing the work.
func TestSessionCloseStopsRequest(t *testing.T) {
	settler := newTrackingSettler()
	service := &Service{Auth: "on"}
	p, _ := newPublicAuthProxy(t, service, settler)
	arrived := holdingBackend(t, service)

	served := make(chan int, 1)
	go func() {
		response := servePublicAuthRequest(p, "/", "192.0.2.1", nil)
		served <- response.Code
	}()
	<-arrived

	close(settler.stop)
	select {
	case code := <-served:
		require.Equal(t, http.StatusBadGateway, code)
	case <-time.After(5 * time.Second):
		t.Fatal("close did not end the request")
	}
	requireEndedOnce(t, settler)
	require.Empty(t, settler.settlements)
}

// TestUnrecordedSessionRequestIsRefused checks that a request the
// authenticator accepted, but whose charge cannot be looked up, is refused
// before it reaches the backend, and is reported done at once so a close of
// its session does not wait for it. Served, it would never be settled.
func TestUnrecordedSessionRequestIsRefused(t *testing.T) {
	for _, authLevel := range []auth.Level{"on", refundTestFreebie} {
		t.Run(string(authLevel), func(t *testing.T) {
			settler := newTrackingSettler()
			settler.lookupErr = errors.New("session store down")
			service := &Service{Auth: authLevel}
			p, received := newPublicAuthProxy(t, service, settler)

			response := servePublicAuthRequest(
				p, "/", "192.0.2.1", nil,
			)
			require.Equal(
				t, http.StatusServiceUnavailable, response.Code,
			)
			requireEndedOnce(t, settler)
			require.Empty(t, received)
			require.Empty(t, settler.settlements)
		})
	}
}

package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// sessionAction builds the credential for an action on an open session.
func sessionAction(t *testing.T, challenge mpp.ChallengeEcho,
	action mpp.SessionAction, sessionID string,
	preimage lntypes.Preimage) http.Header {

	t.Helper()

	return buildSessionCredential(t, challenge, &mpp.SessionPayload{
		Action:    action,
		SessionID: sessionID,
		Preimage:  hex.EncodeToString(preimage[:]),
	})
}

// startClose runs a close of the session in the background and returns a
// channel with its outcome.
func startClose(close func() bool) <-chan bool {
	closed := make(chan bool, 1)
	go func() {
		closed <- close()
	}()

	return closed
}

// TestSessionCloseWaitsForRequest checks that a close waits for a charged
// request of the session to settle, so the refund counts what it cost. The
// proxy reaches the authenticator directly or through a MultiAuthenticator.
func TestSessionCloseWaitsForRequest(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "direct"
		if multi {
			name = "multi"
		}
		t.Run(name, func(t *testing.T) {
			testSessionCloseWaitsForRequest(t, multi)
		})
	}
}

func testSessionCloseWaitsForRequest(t *testing.T, multi bool) {
	sessionAuth, store, sender, hmacSecret := newTestSessionAuth(t)
	sessionAuth.closeWait = time.Minute
	sessionID, challenge, preimage := openTestSession(
		t, sessionAuth, hmacSecret, 300,
	)

	var auth interface {
		Authenticator
		SessionSettler
		SessionRequestTracker
	} = sessionAuth
	if multi {
		auth = NewMultiAuthenticator(sessionAuth)
	}

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	require.True(t, auth.Accept(&bearer, "test-service"))
	stopped := auth.SessionStopped(sessionID)
	require.NotNil(t, stopped)

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	closed := startClose(func() bool {
		return auth.Accept(&closeH, "test-service")
	})

	// The close tells the request to stop, then waits for it.
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not stop the request")
	}
	select {
	case <-closed:
		t.Fatal("close did not wait for the request")
	case <-time.After(100 * time.Millisecond):
	}

	// The request turns out to cost 50 sats more than the 2 it was
	// charged, and that lands before the refund is worked out.
	require.NoError(t, auth.SettleSessionRequest(
		context.Background(), sessionID, 2, 52,
	))
	auth.EndSessionRequest(sessionID)

	// The close goes ahead as soon as the request is done, well within
	// the close wait.
	select {
	case ok := <-closed:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("close did not go ahead once the request was done")
	}

	session, err := store.GetSession(context.Background(), sessionID)
	require.NoError(t, err)
	require.Equal(t, "closed", session.Status)
	require.Eventually(t, func() bool {
		sender.mu.Lock()
		defer sender.mu.Unlock()

		return len(sender.payments) == 1
	}, 5*time.Second, 10*time.Millisecond)
	sender.mu.Lock()
	require.EqualValues(t, 300-52, sender.payments[0].amtSats)
	sender.mu.Unlock()
}

// TestSessionBearerRefusedWhileClosing checks that a session takes no new
// charged request once a close has started.
func TestSessionBearerRefusedWhileClosing(t *testing.T) {
	auth, store, _, hmacSecret := newTestSessionAuth(t)
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	first := bearer.Clone()
	require.True(t, auth.Accept(&first, "test-service"))
	stopped := auth.SessionStopped(sessionID)

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	closed := startClose(func() bool {
		return auth.Accept(&closeH, "test-service")
	})
	<-stopped

	second := bearer.Clone()
	require.False(t, auth.Accept(&second, "test-service"))

	session, err := store.GetSession(context.Background(), sessionID)
	require.NoError(t, err)
	require.EqualValues(t, 2, session.SpentSats)

	// Only the first request holds up the close.
	auth.EndSessionRequest(sessionID)
	require.True(t, <-closed)
}

// TestSessionCloseWaitIsBounded checks that a request that never reports done
// cannot hold a close up for longer than the close wait.
func TestSessionCloseWaitIsBounded(t *testing.T) {
	auth, store, _, hmacSecret := newTestSessionAuth(t)
	auth.closeWait = 50 * time.Millisecond
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	require.True(t, auth.Accept(&bearer, "test-service"))

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	require.True(t, auth.Accept(&closeH, "test-service"))

	session, err := store.GetSession(context.Background(), sessionID)
	require.NoError(t, err)
	require.Equal(t, "closed", session.Status)

	// The closed session is forgotten, although its request never ended.
	requireNoneTracked(t, auth)
}

// TestSessionRefusedBearerDoesNotHoldClose checks that a bearer the
// authenticator refuses is not counted, so a close does not wait for it.
func TestSessionRefusedBearerDoesNotHoldClose(t *testing.T) {
	auth, _, _, hmacSecret := newTestSessionAuth(t)
	auth.closeWait = time.Minute

	// A deposit of 1 sat cannot cover the 2 sat bearer charge.
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 1,
	)
	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	require.False(t, auth.Accept(&bearer, "test-service"))

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	closed := startClose(func() bool {
		return auth.Accept(&closeH, "test-service")
	})
	select {
	case ok := <-closed:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("close waited for a refused bearer")
	}
}

// requireNoneTracked asserts the authenticator tracks no session, so nothing
// it counted is left behind.
func requireNoneTracked(t *testing.T, auth *MPPSessionAuthenticator) {
	t.Helper()

	auth.requests.mu.Lock()
	defer auth.requests.mu.Unlock()

	require.Empty(t, auth.requests.sessions)
}

// requireStillWaiting asserts a close has not returned yet.
func requireStillWaiting(t *testing.T, closed <-chan bool) {
	t.Helper()

	select {
	case <-closed:
		t.Fatal("close did not wait for the requests in flight")
	case <-time.After(100 * time.Millisecond):
	}
}

// requireClosed asserts a close returns with the given outcome.
func requireClosed(t *testing.T, closed <-chan bool, want bool) {
	t.Helper()

	select {
	case ok := <-closed:
		require.Equal(t, want, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return")
	}
}

// TestSessionCloseWaitsForEveryRequest checks that a close waits for all of the
// session's requests in flight, not only the first to end, and leaves nothing
// tracked once it is done.
func TestSessionCloseWaitsForEveryRequest(t *testing.T) {
	auth, _, _, hmacSecret := newTestSessionAuth(t)
	auth.closeWait = time.Minute
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)

	for range 2 {
		bearer := sessionAction(
			t, challenge, mpp.SessionActionBearer, sessionID,
			preimage,
		)
		require.True(t, auth.Accept(&bearer, "test-service"))
	}

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	closed := startClose(func() bool {
		return auth.Accept(&closeH, "test-service")
	})
	requireStillWaiting(t, closed)

	auth.EndSessionRequest(sessionID)
	requireStillWaiting(t, closed)

	auth.EndSessionRequest(sessionID)
	requireClosed(t, closed, true)
	requireNoneTracked(t, auth)
}

// TestSessionServedRequestIsForgotten checks that a session whose requests have
// all ended is not tracked any more.
func TestSessionServedRequestIsForgotten(t *testing.T) {
	auth, _, _, hmacSecret := newTestSessionAuth(t)
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	require.True(t, auth.Accept(&bearer, "test-service"))
	auth.EndSessionRequest(sessionID)
	requireNoneTracked(t, auth)
}

// TestSessionSecondCloseIsRefused checks that a close is refused while another
// close of the same session is under way.
func TestSessionSecondCloseIsRefused(t *testing.T) {
	auth, _, _, hmacSecret := newTestSessionAuth(t)
	auth.closeWait = time.Minute
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	require.True(t, auth.Accept(&bearer, "test-service"))

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	first := closeH.Clone()
	closed := startClose(func() bool {
		return auth.Accept(&first, "test-service")
	})
	requireStillWaiting(t, closed)

	second := closeH.Clone()
	requireClosed(t, startClose(func() bool {
		return auth.Accept(&second, "test-service")
	}), false)

	auth.EndSessionRequest(sessionID)
	requireClosed(t, closed, true)
}

// TestSessionFailedCloseKeepsCount checks that a request still counted when a
// close fails stays counted against the session, so its late end cannot take
// a newer request off the count and let the next close go ahead too early.
func TestSessionFailedCloseKeepsCount(t *testing.T) {
	auth, store, _, hmacSecret := newTestSessionAuth(t)
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)
	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)

	// The first request outlives the close wait, and the close then fails
	// to write.
	first := bearer.Clone()
	require.True(t, auth.Accept(&first, "test-service"))
	auth.closeWait = 50 * time.Millisecond
	store.mu.Lock()
	store.closeErr = errors.New("store unavailable")
	store.mu.Unlock()
	failed := closeH.Clone()
	require.False(t, auth.Accept(&failed, "test-service"))
	store.mu.Lock()
	store.closeErr = nil
	store.mu.Unlock()

	// The session takes requests again. A second one is counted, then the
	// first ends late.
	second := bearer.Clone()
	require.True(t, auth.Accept(&second, "test-service"))
	auth.EndSessionRequest(sessionID)

	// The next close still waits for the second request.
	auth.closeWait = time.Minute
	retry := closeH.Clone()
	closed := startClose(func() bool {
		return auth.Accept(&retry, "test-service")
	})
	requireStillWaiting(t, closed)

	auth.EndSessionRequest(sessionID)
	requireClosed(t, closed, true)
	requireNoneTracked(t, auth)
}

// TestSessionBearerRequestNamesSession checks that the session a bearer was
// counted against is read from the credential alone, directly and through a
// MultiAuthenticator, and that no other action is taken for a bearer.
func TestSessionBearerRequestNamesSession(t *testing.T) {
	auth, _, _, hmacSecret := newTestSessionAuth(t)
	sessionID, challenge, preimage := openTestSession(
		t, auth, hmacSecret, 300,
	)
	multi := NewMultiAuthenticator(auth)

	bearer := sessionAction(
		t, challenge, mpp.SessionActionBearer, sessionID, preimage,
	)
	for _, tracker := range []SessionRequestTracker{auth, multi} {
		got, ok := tracker.BearerSessionRequest(&bearer)
		require.True(t, ok)
		require.Equal(t, sessionID, got)
	}

	closeH := sessionAction(
		t, challenge, mpp.SessionActionClose, sessionID, preimage,
	)
	_, ok := auth.BearerSessionRequest(&closeH)
	require.False(t, ok)

	// A challenge this server did not mint names no session.
	forged := challenge
	forged.ID = "forged"
	forgedH := sessionAction(
		t, forged, mpp.SessionActionBearer, sessionID, preimage,
	)
	_, ok = auth.BearerSessionRequest(&forgedH)
	require.False(t, ok)
}

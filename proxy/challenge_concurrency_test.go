package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/mint"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// blockingAuthenticator counts the challenges it mints, and holds each one
// until released.
type blockingAuthenticator struct {
	auth.MockAuthenticator

	minted  atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (b *blockingAuthenticator) FreshChallengeHeader(context.Context, string,
	int64) (http.Header, error) {

	b.minted.Add(1)
	b.started <- struct{}{}
	<-b.release

	return http.Header{"Www-Authenticate": {"L402 test"}}, nil
}

// TestChallengeConcurrency checks that once as many challenges as allowed are
// being minted, another request gets 429 with Retry-After, mints nothing and
// does not use up its network's challenges, that a slot frees once a challenge
// is done, and that a request whose client is already gone is aborted without
// minting.
func TestChallengeConcurrency(t *testing.T) {
	t.Parallel()

	authenticator := &blockingAuthenticator{
		started: make(chan struct{}, 10),
		release: make(chan struct{}),
	}
	services := []*Service{{
		Name:       "private",
		Address:    "127.0.0.1:1",
		Protocol:   "http",
		Auth:       "on",
		HostRegexp: ".*",
		PathRegexp: "^/private$",
	}}
	p, err := New(authenticator, services, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})
	p.SetMaxConcurrentChallenges(1)

	// The network may mint two challenges, so a refusal that used one up
	// would get the last request below refused too.
	require.NoError(t, p.SetChallengeRateLimit(&ChallengeRateLimitConfig{
		Requests: 2,
		Per:      time.Hour,
	}))

	serve := func(ctx context.Context,
		header http.Header) *httptest.ResponseRecorder {

		req := httptest.NewRequest(http.MethodGet, "/private", nil)
		req = req.WithContext(ctx)
		req.RemoteAddr = testClientAddr
		for name, values := range header {
			req.Header[name] = values
		}

		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		return rec
	}
	serveAsync := func(
		header http.Header) chan *httptest.ResponseRecorder {

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- serve(context.Background(), header) }()

		return done
	}
	waitFor := func(c <-chan *httptest.ResponseRecorder,
		what string) *httptest.ResponseRecorder {

		select {
		case rec := <-c:
			return rec
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not return", what)
			return nil
		}
	}
	waitStarted := func() {
		select {
		case <-authenticator.started:
		case <-time.After(5 * time.Second):
			t.Fatal("no challenge was minted")
		}
	}

	// The first challenge takes the only slot and is held while it is
	// minted.
	first := serveAsync(nil)
	waitStarted()

	// Another one is refused without minting, over HTTP and gRPC.
	rec := waitFor(serveAsync(nil), "the refused request")
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "1", rec.Header().Get("Retry-After"))

	rec = waitFor(serveAsync(http.Header{
		"Content-Type": {"application/grpc"},
	}), "the refused gRPC request")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(
		t, strconv.Itoa(int(codes.ResourceExhausted)),
		rec.Header().Get("Grpc-Status"),
	)
	require.EqualValues(t, 1, authenticator.minted.Load())

	// Once the first is done, its slot is free again, and the network
	// still has its second challenge.
	authenticator.release <- struct{}{}
	require.Equal(
		t, http.StatusPaymentRequired, waitFor(first, "the first").Code,
	)

	second := serveAsync(nil)
	waitStarted()
	authenticator.release <- struct{}{}
	require.Equal(
		t, http.StatusPaymentRequired,
		waitFor(second, "the second").Code,
	)
	require.EqualValues(t, 2, authenticator.minted.Load())

	// A client that is already gone is aborted and gets no challenge.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.PanicsWithValue(t, http.ErrAbortHandler, func() {
		serve(ctx, nil)
	})
	require.EqualValues(t, 2, authenticator.minted.Load())
}

// fixedChallenger mints the same invoice for every challenge.
type fixedChallenger struct{}

func (fixedChallenger) NewChallenge(context.Context, int64) (string,
	lntypes.Hash, error) {

	return "lnbcrt1test", lntypes.Hash{1}, nil
}

func (fixedChallenger) Stop() {}

// noCaveats is a service limiter that adds no caveats.
type noCaveats struct{}

func (noCaveats) ServiceCapabilities(context.Context, ...l402.Service) (
	[]l402.Caveat, error) {

	return nil, nil
}

func (noCaveats) ServiceConstraints(context.Context, ...l402.Service) (
	[]l402.Caveat, error) {

	return nil, nil
}

func (noCaveats) ServiceTimeouts(context.Context, ...l402.Service) (
	[]l402.Caveat, error) {

	return nil, nil
}

// hangingSecretStore is a secret store that, while hang is set, does not
// answer NewSecret until the call's context ends.
type hangingSecretStore struct {
	mint.SecretStore

	hang    atomic.Bool
	started chan struct{}
	ended   chan error
	quit    chan struct{}
}

func (s *hangingSecretStore) NewSecret(ctx context.Context,
	_ [sha256.Size]byte) ([l402.SecretSize]byte, error) {

	if !s.hang.Load() {
		return [l402.SecretSize]byte{1}, nil
	}

	s.started <- struct{}{}
	select {
	case <-ctx.Done():
		s.ended <- ctx.Err()
		return [l402.SecretSize]byte{}, ctx.Err()

	// Only the test's cleanup gets here, so a store that was never
	// given a deadline does not outlive the test.
	case <-s.quit:
		return [l402.SecretSize]byte{}, errors.New("test done")
	}
}

// newHangingStoreProxy returns a proxy that mints L402 challenges one at a
// time, with secrets from a store that hangs while told to.
func newHangingStoreProxy(t *testing.T) (*Proxy, *hangingSecretStore) {
	t.Helper()

	store := &hangingSecretStore{
		started: make(chan struct{}, 1),
		ended:   make(chan error, 1),
		quit:    make(chan struct{}),
	}
	t.Cleanup(func() { close(store.quit) })

	minter := mint.New(&mint.Config{
		Secrets:        store,
		Challenger:     fixedChallenger{},
		ServiceLimiter: noCaveats{},
		Now:            time.Now,
	})
	services := []*Service{{
		Name:       "private",
		Address:    "127.0.0.1:1",
		Protocol:   "http",
		Auth:       "on",
		HostRegexp: ".*",
		PathRegexp: "^/private$",
	}}
	p, err := New(
		auth.NewL402Authenticator(minter, nil), services, nil, nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})
	p.SetMaxConcurrentChallenges(1)

	return p, store
}

// serveChallenge serves one request for a challenge, failing the test if it
// does not return in time.
// testClientAddr is the remote address of the test requests.
const testClientAddr = "192.0.2.1:1234"

// serveChallenge serves a request for a challenge with the given context. It
// returns nil if the proxy aborted the request.
func serveChallenge(t *testing.T, p *Proxy,
	ctx context.Context) *httptest.ResponseRecorder {

	t.Helper()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				if r != http.ErrAbortHandler {
					panic(r)
				}
				done <- nil
			}
		}()

		req := httptest.NewRequest(http.MethodGet, "/private", nil)
		req = req.WithContext(ctx)
		req.RemoteAddr = testClientAddr

		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		done <- rec
	}()

	select {
	case rec := <-done:
		return rec
	case <-time.After(5 * time.Second):
		t.Fatal("the challenge did not return")
		return nil
	}
}

// TestChallengeDeadlineFreesSlot checks that a challenge whose secret store
// does not answer fails at the challenge deadline, and that its slot is then
// free for the next challenge.
func TestChallengeDeadlineFreesSlot(t *testing.T) {
	t.Parallel()

	p, store := newHangingStoreProxy(t)
	p.challengeTimeout = 100 * time.Millisecond

	store.hang.Store(true)
	rec := serveChallenge(t, p, context.Background())
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.ErrorIs(t, <-store.ended, context.DeadlineExceeded)

	store.hang.Store(false)
	rec = serveChallenge(t, p, context.Background())
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
}

// TestChallengeCancelledWithRequest checks that a client that leaves while
// its challenge is minted cancels the secret write, and that the request is
// aborted instead of answered with an error.
func TestChallengeCancelledWithRequest(t *testing.T) {
	t.Parallel()

	p, store := newHangingStoreProxy(t)
	store.hang.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-store.started
		cancel()
	}()

	rec := serveChallenge(t, p, ctx)
	require.Nil(t, rec)
	require.ErrorIs(t, <-store.ended, context.Canceled)
}

// hangingPricer is a metered session pricer whose session quotes and minted
// challenge bookings do not answer until the call's context ends.
type hangingPricer struct {
	*fakeMeteredPricer
	*fakeSessionPricer

	ended chan error
	quit  chan struct{}
}

func (h *hangingPricer) GetPrice(ctx context.Context,
	r *http.Request) (int64, error) {

	return h.fakeMeteredPricer.GetPrice(ctx, r)
}

func (h *hangingPricer) Close() error {
	return nil
}

func (h *hangingPricer) hang(ctx context.Context) error {
	select {
	case <-ctx.Done():
		h.ended <- ctx.Err()
		return ctx.Err()

	// Only the test's cleanup gets here, so a call that was never given
	// a deadline does not outlive the test.
	case <-h.quit:
		return errors.New("test done")
	}
}

func (h *hangingPricer) QuoteSession(ctx context.Context, _ *http.Request,
	_ string, _ string) (*pricer.SessionQuote, error) {

	return nil, h.hang(ctx)
}

func (h *hangingPricer) ChallengeMinted(ctx context.Context, _ *http.Request,
	_ string, _ string, _ int64) error {

	return h.hang(ctx)
}

// TestChallengePricerCallsEndAtDeadline checks that the pricer calls made
// while a challenge is minted end at the challenge deadline.
func TestChallengePricerCallsEndAtDeadline(t *testing.T) {
	t.Parallel()

	p, _ := newHangingStoreProxy(t)
	p.challengeTimeout = 100 * time.Millisecond

	hp := &hangingPricer{
		fakeMeteredPricer: newFakeMeteredPricer(),
		fakeSessionPricer: newFakeSessionPricer(),
		ended:             make(chan error, 2),
		quit:              make(chan struct{}),
	}
	t.Cleanup(func() { close(hp.quit) })

	target := p.services[0]
	target.DynamicPrice.Enabled = true
	target.DynamicPrice.Metered = true
	target.pricer = hp

	// The quote falls back to the charge price at the deadline, and the
	// booking then fails, so no challenge is sent.
	rec := serveChallenge(t, p, context.Background())
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.ErrorIs(t, <-hp.ended, context.DeadlineExceeded)
	require.ErrorIs(t, <-hp.ended, context.DeadlineExceeded)
}

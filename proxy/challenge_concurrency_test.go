package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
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

func (b *blockingAuthenticator) FreshChallengeHeader(string, int64) (
	http.Header, error) {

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
		req.RemoteAddr = "192.0.2.1:1234"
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

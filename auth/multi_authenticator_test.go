package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// mockAuthenticator is a simple mock for testing MultiAuthenticator.
type mockAuthenticator struct {
	acceptResult    bool
	challengeHeader http.Header
	challengeErr    error
}

var _ Authenticator = (*mockAuthenticator)(nil)

func (m *mockAuthenticator) Accept(_ *http.Header, _ string) bool {
	return m.acceptResult
}

func (m *mockAuthenticator) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	return m.challengeHeader, m.challengeErr
}

// mockAuthWithReceipt is a mock that also implements ReceiptProvider.
type mockAuthWithReceipt struct {
	mockAuthenticator
	receipt http.Header
}

var _ ReceiptProvider = (*mockAuthWithReceipt)(nil)

func (m *mockAuthWithReceipt) ReceiptHeader(_ *http.Header,
	_ string) http.Header {

	return m.receipt
}

// TestMultiAuthenticatorAcceptFirstMatch verifies that Accept returns true on
// the first matching authenticator.
func TestMultiAuthenticatorAcceptFirstMatch(t *testing.T) {
	auth1 := &mockAuthenticator{acceptResult: false}
	auth2 := &mockAuthenticator{acceptResult: true}
	auth3 := &mockAuthenticator{acceptResult: true}

	multi := NewMultiAuthenticator(auth1, auth2, auth3)
	h := make(http.Header)

	result := multi.Accept(&h, "test-service")
	require.True(t, result)
}

// TestMultiAuthenticatorAcceptNoneMatch verifies that Accept returns false
// when no authenticator matches.
func TestMultiAuthenticatorAcceptNoneMatch(t *testing.T) {
	auth1 := &mockAuthenticator{acceptResult: false}
	auth2 := &mockAuthenticator{acceptResult: false}

	multi := NewMultiAuthenticator(auth1, auth2)
	h := make(http.Header)

	result := multi.Accept(&h, "test-service")
	require.False(t, result)
}

// TestMultiAuthenticatorChallengeHeaderMerge verifies that challenge headers
// from all authenticators are merged into the response.
func TestMultiAuthenticatorChallengeHeaderMerge(t *testing.T) {
	auth1 := &mockAuthenticator{
		challengeHeader: http.Header{
			"WWW-Authenticate": []string{
				`LSAT macaroon="abc", invoice="lnbc..."`,
				`L402 macaroon="abc", invoice="lnbc..."`,
			},
		},
	}
	auth2 := &mockAuthenticator{
		challengeHeader: http.Header{
			"WWW-Authenticate": []string{
				`Payment id="xyz", realm="example.com", method="lightning", intent="charge", request="abc"`,
			},
		},
	}

	multi := NewMultiAuthenticator(auth1, auth2)

	header, err := multi.FreshChallengeHeader(
		context.Background(), "test-service", 100,
	)
	require.NoError(t, err)

	// Should have all 3 WWW-Authenticate values.
	values := header.Values("WWW-Authenticate")
	require.Len(t, values, 3)
	require.Contains(t, values[0], "LSAT")
	require.Contains(t, values[1], "L402")
	require.Contains(t, values[2], "Payment")
}

// TestMultiAuthenticatorReceiptDelegation verifies that ReceiptHeader
// delegates to the authenticator that provides a receipt for the credential.
func TestMultiAuthenticatorReceiptDelegation(t *testing.T) {
	receiptHdr := http.Header{
		"Payment-Receipt": []string{"encoded-receipt-data"},
	}

	auth1 := &mockAuthenticator{acceptResult: false}
	auth2 := &mockAuthWithReceipt{
		mockAuthenticator: mockAuthenticator{acceptResult: true},
		receipt:           receiptHdr,
	}

	multi := NewMultiAuthenticator(auth1, auth2)
	h := make(http.Header)

	// Accept should select auth2.
	require.True(t, multi.Accept(&h, "test-service"))

	// ReceiptHeader should find auth2's receipt by trying each provider.
	receipt := multi.ReceiptHeader(&h, "test-service")
	require.NotNil(t, receipt)
	require.Equal(t, "encoded-receipt-data",
		receipt.Get("Payment-Receipt"))
}

// TestMultiAuthenticatorReceiptNoProvider verifies that ReceiptHeader returns
// nil when no authenticator implements ReceiptProvider.
func TestMultiAuthenticatorReceiptNoProvider(t *testing.T) {
	auth1 := &mockAuthenticator{acceptResult: true}
	multi := NewMultiAuthenticator(auth1)
	h := make(http.Header)

	require.True(t, multi.Accept(&h, "test-service"))

	// mockAuthenticator doesn't implement ReceiptProvider, so nil.
	receipt := multi.ReceiptHeader(&h, "test-service")
	require.Nil(t, receipt)
}

// TestMultiAuthenticatorReceiptNilFromProvider verifies that ReceiptHeader
// returns nil when the ReceiptProvider returns nil (e.g., the credential
// type doesn't match what that provider handles).
func TestMultiAuthenticatorReceiptNilFromProvider(t *testing.T) {
	auth1 := &mockAuthWithReceipt{
		mockAuthenticator: mockAuthenticator{acceptResult: true},
		receipt:           nil, // Provider returns nil.
	}

	multi := NewMultiAuthenticator(auth1)
	h := make(http.Header)

	receipt := multi.ReceiptHeader(&h, "test-service")
	require.Nil(t, receipt)
}

// mockPricedAuth is a mock authenticator that knows the difference between the
// one-shot charge price and a session's per-unit price.
type mockPricedAuth struct {
	mockAuthenticator

	gotPrices ChallengePrices
}

var _ PricedChallenger = (*mockPricedAuth)(nil)

func (m *mockPricedAuth) FreshChallengeHeaderWithPrices(_ context.Context,
	_ string, prices ChallengePrices) (http.Header, error) {

	m.gotPrices = prices

	return m.challengeHeader, m.challengeErr
}

// mockSettlerAuth is a mock authenticator holding one session balance.
type mockSettlerAuth struct {
	mockAuthenticator

	sessionID string
	charged   int64
	knows     bool
	lookupErr error

	settledFor string
	chargedFor string
}

var _ SessionSettler = (*mockSettlerAuth)(nil)

func (m *mockSettlerAuth) BearerSessionID(_ context.Context,
	_ *http.Header) (string, int64, error) {

	if m.lookupErr != nil {
		return "", 0, m.lookupErr
	}
	if !m.knows {
		return "", 0, ErrNoSessionBearer
	}

	return m.sessionID, m.charged, nil
}

func (m *mockSettlerAuth) SettleSessionRequest(_ context.Context,
	sessionID string, _, _ int64) error {

	if sessionID != m.sessionID {
		return fmt.Errorf("unknown session %s", sessionID)
	}

	m.settledFor = sessionID

	return nil
}

// TestMultiAuthenticatorPriceFanOut verifies that each sub-authenticator is
// asked its own pricing question: one that only knows a single price keeps
// receiving the charge price, and one that distinguishes the intents receives
// the whole set.
func TestMultiAuthenticatorPriceFanOut(t *testing.T) {
	plainHeader := make(http.Header)
	plainHeader.Set("WWW-Authenticate", "L402 macaroon=\"abc\"")

	pricedHeader := make(http.Header)
	pricedHeader.Set("WWW-Authenticate", "Payment id=\"xyz\"")

	plain := &mockAuthenticator{challengeHeader: plainHeader}
	priced := &mockPricedAuth{
		mockAuthenticator: mockAuthenticator{
			challengeHeader: pricedHeader,
		},
	}

	multi := NewMultiAuthenticator(plain, priced)

	prices := ChallengePrices{
		Charge:         11_500,
		SessionUnit:    7,
		SessionDeposit: 400,
	}

	merged, err := multi.FreshChallengeHeaderWithPrices(
		context.Background(), "svc", prices,
	)
	require.NoError(t, err)
	require.Len(t, merged.Values("WWW-Authenticate"), 2)
	require.Equal(t, prices, priced.gotPrices)

	// The single-price entry point still reaches the priced authenticator,
	// carrying only the charge price.
	_, err = multi.FreshChallengeHeader(context.Background(), "svc", 900)
	require.NoError(t, err)
	require.Equal(t, ChallengePrices{Charge: 900}, priced.gotPrices)
}

func (m *mockSettlerAuth) ChargeSessionRequest(_ context.Context,
	sessionID string, _ int64) error {

	if !m.knows || sessionID != m.sessionID {
		return ErrSessionBalanceShort
	}
	m.chargedFor = sessionID

	return nil
}

func (m *mockSettlerAuth) SessionChallenge(_ context.Context,
	serviceName string, _ int64) (http.Header, error) {

	header := make(http.Header)
	header.Set("WWW-Authenticate", "session "+m.sessionID+" "+serviceName)

	return header, nil
}

// TestMultiAuthenticatorSessionFanOut verifies that the session seam finds the
// one authenticator holding the balance and ignores the rest.
func TestMultiAuthenticatorSessionFanOut(t *testing.T) {
	plain := &mockAuthenticator{}
	stranger := &mockSettlerAuth{sessionID: "other", knows: false}
	owner := &mockSettlerAuth{
		sessionID: "session-abc",
		charged:   7,
		knows:     true,
	}

	multi := NewMultiAuthenticator(plain, stranger, owner)

	header := make(http.Header)
	sessionID, charged, err := multi.BearerSessionID(
		context.Background(), &header,
	)
	require.NoError(t, err)
	require.Equal(t, "session-abc", sessionID)
	require.EqualValues(t, 7, charged)

	// The settlement has to reach the holder even though an earlier settler
	// rejects it, so the first success wins rather than the first attempt.
	require.NoError(t, multi.SettleSessionRequest(
		context.Background(), "session-abc", 7, 19,
	))
	require.Equal(t, "session-abc", owner.settledFor)
	require.Empty(t, stranger.settledFor)

	// A session nobody holds is an error rather than a silent no-op.
	require.Error(t, multi.SettleSessionRequest(
		context.Background(), "nobody", 7, 19,
	))

	// An extra charge reaches the holder in the same way, and a session
	// nobody holds is reported as one that cannot cover it.
	require.NoError(t, multi.ChargeSessionRequest(
		context.Background(), "session-abc", 5,
	))
	require.Equal(t, "session-abc", owner.chargedFor)
	require.Empty(t, stranger.chargedFor)
	require.ErrorIs(t, multi.ChargeSessionRequest(
		context.Background(), "nobody", 5,
	), ErrSessionBalanceShort)

	// The session challenge comes from the first session authenticator.
	challenge, err := multi.SessionChallenge(context.Background(), "svc", 9)
	require.NoError(t, err)
	require.Equal(
		t, "session other svc", challenge.Get("WWW-Authenticate"),
	)
}

// TestMultiAuthenticatorSessionLookupFailure verifies that a credential one
// settler minted but could not check is reported as a failure, not as no
// credential, so the proxy refuses the request rather than serving it with no
// record of its charge.
func TestMultiAuthenticatorSessionLookupFailure(t *testing.T) {
	storeDown := errors.New("session store down")
	stranger := &mockSettlerAuth{sessionID: "other", knows: false}
	failing := &mockSettlerAuth{lookupErr: storeDown}

	header := make(http.Header)
	for _, multi := range []*MultiAuthenticator{
		NewMultiAuthenticator(failing, stranger),
		NewMultiAuthenticator(stranger, failing),
	} {
		_, _, err := multi.BearerSessionID(
			context.Background(), &header,
		)
		require.ErrorIs(t, err, storeDown)
	}

	// A settler that does recognize the credential still wins.
	owner := &mockSettlerAuth{sessionID: "session-abc", knows: true}
	multi := NewMultiAuthenticator(failing, owner)
	sessionID, _, err := multi.BearerSessionID(
		context.Background(), &header,
	)
	require.NoError(t, err)
	require.Equal(t, "session-abc", sessionID)
}

// TestMultiAuthenticatorNoSettlers verifies that a stack with no session
// authenticator reports no session rather than pretending to hold one.
func TestMultiAuthenticatorNoSettlers(t *testing.T) {
	multi := NewMultiAuthenticator(&mockAuthenticator{})

	header := make(http.Header)
	_, _, err := multi.BearerSessionID(context.Background(), &header)
	require.ErrorIs(t, err, ErrNoSessionBearer)

	require.Error(t, multi.SettleSessionRequest(
		context.Background(), "session-abc", 7, 19,
	))
	require.Error(t, multi.ChargeSessionRequest(
		context.Background(), "session-abc", 5,
	))
	_, err = multi.SessionChallenge(context.Background(), "svc", 9)
	require.Error(t, err)
}

// challengeCtxKey marks the context a challenge is minted with.
type challengeCtxKey struct{}

// ctxChallenger records the context value each invoice is requested with.
type ctxChallenger struct {
	mockChallenger

	mu   sync.Mutex
	seen []any
}

func (c *ctxChallenger) NewChallenge(ctx context.Context,
	price int64) (string, lntypes.Hash, error) {

	c.mu.Lock()
	c.seen = append(c.seen, ctx.Value(challengeCtxKey{}))
	c.mu.Unlock()

	return c.mockChallenger.NewChallenge(ctx, price)
}

// TestChallengeContextReachesInvoice checks that the context a challenge is
// minted with reaches the invoice request of the charge and session
// authenticators, directly and through a MultiAuthenticator.
func TestChallengeContextReachesInvoice(t *testing.T) {
	t.Parallel()

	challenger := &ctxChallenger{}
	charge, _ := newTestChargeAuth(t, challenger, newMockInvoiceChecker())
	session, _, _, _ := newTestSessionAuth(t)
	session.challenger = challenger

	ctx := context.WithValue(
		context.Background(), challengeCtxKey{}, "challenge",
	)

	_, err := session.FreshChallengeHeader(ctx, "svc", 10)
	require.NoError(t, err)

	multi := NewMultiAuthenticator(charge, session)
	_, err = multi.FreshChallengeHeader(ctx, "svc", 10)
	require.NoError(t, err)

	challenger.mu.Lock()
	defer challenger.mu.Unlock()
	require.Equal(
		t, []any{"challenge", "challenge", "challenge"},
		challenger.seen,
	)
}

// cancellingChallenger is a challenger whose invoice request ends the
// challenge context, as a client that leaves mid-mint does.
type cancellingChallenger struct {
	mockChallenger

	cancel context.CancelFunc
	calls  atomic.Int32
}

func (c *cancellingChallenger) NewChallenge(ctx context.Context,
	_ int64) (string, lntypes.Hash, error) {

	c.calls.Add(1)
	c.cancel()

	return "", lntypes.ZeroHash, ctx.Err()
}

// TestMultiAuthenticatorStopsWhenCancelled checks that a MultiAuthenticator
// mints no further scheme's challenge once its context is cancelled.
func TestMultiAuthenticatorStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	challenger := &cancellingChallenger{cancel: cancel}
	charge, _ := newTestChargeAuth(t, challenger, newMockInvoiceChecker())
	session, _, _, _ := newTestSessionAuth(t)
	session.challenger = challenger

	multi := NewMultiAuthenticator(charge, session)
	_, err := multi.FreshChallengeHeader(ctx, "svc", 10)
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 1, challenger.calls.Load())
}

// timeoutChallenger is a challenger whose invoice backend does not answer
// within the call's own deadline, as a hung lnd does.
type timeoutChallenger struct {
	mockChallenger

	calls atomic.Int32
}

func (c *timeoutChallenger) NewChallenge(_ context.Context,
	_ int64) (string, lntypes.Hash, error) {

	c.calls.Add(1)

	return "", lntypes.ZeroHash, fmt.Errorf("no invoice within 10s: %w",
		context.DeadlineExceeded)
}

// TestMultiAuthenticatorStopsOnInvoiceTimeout checks that a MultiAuthenticator
// mints no further scheme's challenge once the invoice backend has timed out,
// while its context is still live.
func TestMultiAuthenticatorStopsOnInvoiceTimeout(t *testing.T) {
	t.Parallel()

	challenger := &timeoutChallenger{}
	charge, _ := newTestChargeAuth(t, challenger, newMockInvoiceChecker())
	session, _, _, _ := newTestSessionAuth(t)
	session.challenger = challenger

	multi := NewMultiAuthenticator(charge, session)
	_, err := multi.FreshChallengeHeader(context.Background(), "svc", 10)
	require.Error(t, err)
	require.EqualValues(t, 1, challenger.calls.Load())
}

// taggedAuthenticator is a mock authenticator that declares a scheme.
type taggedAuthenticator struct {
	mockAuthenticator

	scheme string
}

func (a *taggedAuthenticator) Scheme() string {
	return a.scheme
}

// TestMultiAuthenticatorChallengeForScheme checks that a challenge for a
// scheme only has the offers of the authenticators AcceptForScheme tries for
// it.
func TestMultiAuthenticatorChallengeForScheme(t *testing.T) {
	t.Parallel()

	newAuth := func(scheme string) *taggedAuthenticator {
		return &taggedAuthenticator{
			mockAuthenticator: mockAuthenticator{
				challengeHeader: http.Header{
					"X-Offer": {scheme},
				},
			},
			scheme: scheme,
		}
	}
	multi := NewMultiAuthenticator(
		newAuth(AuthSchemeL402), newAuth(AuthSchemeMPP),
	)

	for scheme, offers := range map[string][]string{
		AuthSchemeL402:    {AuthSchemeL402},
		AuthSchemeMPP:     {AuthSchemeMPP},
		AuthSchemeL402MPP: {AuthSchemeL402, AuthSchemeMPP},
		"":                {AuthSchemeL402, AuthSchemeMPP},
	} {
		header, err := multi.FreshChallengeHeaderForScheme(
			context.Background(), "svc", ChallengePrices{
				Charge: 10,
			}, scheme,
		)
		require.NoError(t, err, scheme)
		require.Equal(t, offers, header.Values("X-Offer"), scheme)
	}
}

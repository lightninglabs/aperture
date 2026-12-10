package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeSessionPricer is a SessionPricer capturing the calls the proxy makes.
type fakeSessionPricer struct {
	quote    *pricer.SessionQuote
	quoteErr error

	// price, if set, is the GetPrice answer in place of the default.
	price int64

	// quotedFields are the request fields of the last quote.
	quotedFields *pricer.RequestFields

	// onQuote, if set, runs as each quote is given.
	onQuote func()

	cost      int64
	settleErr error

	settlements chan *pricer.SessionUsage
}

func newFakeSessionPricer() *fakeSessionPricer {
	return &fakeSessionPricer{
		quote: &pricer.SessionQuote{
			UnitPriceSats: 7,
		},
		settlements: make(chan *pricer.SessionUsage, 1),
	}
}

func (f *fakeSessionPricer) GetPrice(_ context.Context,
	_ *http.Request) (int64, error) {

	if f.price != 0 {
		return f.price, nil
	}

	return 11_500, nil
}

func (f *fakeSessionPricer) Close() error {
	return nil
}

func (f *fakeSessionPricer) QuoteSession(_ context.Context, _ *http.Request,
	_ string, _ string, fields *pricer.RequestFields) (*pricer.SessionQuote,
	error) {

	f.quotedFields = fields
	if f.onQuote != nil {
		f.onQuote()
	}

	if f.quoteErr != nil {
		return nil, f.quoteErr
	}

	return f.quote, nil
}

func (f *fakeSessionPricer) SettleSession(_ context.Context,
	usage *pricer.SessionUsage) (int64, error) {

	select {
	case f.settlements <- usage:
	default:
	}

	if f.settleErr != nil {
		return 0, f.settleErr
	}

	return f.cost, nil
}

// settlement is one reconciliation the fake settler recorded.
type settlement struct {
	sessionID string
	charged   int64
	actual    int64
}

// fakeSessionSettler stands in for the authenticator that owns the session
// balances.
type fakeSessionSettler struct {
	sessionID string
	charged   int64
	present   bool
	checks    int

	// lookupErr, if set, is what looking up a bearer credential the
	// authenticator minted fails with, as on a store failure.
	lookupErr error

	// balance is what ChargeSessionRequest can still deduct, and
	// chargeErr, if set, is what it fails with instead.
	balance   int64
	chargeErr error

	// extraCharges records each extra charge that went through, and
	// challenges each session challenge asked for, by service and price.
	extraCharges []int64
	challenges   []string

	err error

	mu          sync.Mutex
	settlements chan settlement
}

func newFakeSessionSettler() *fakeSessionSettler {
	return &fakeSessionSettler{
		sessionID:   "session-abc",
		charged:     7,
		present:     true,
		balance:     1_000,
		settlements: make(chan settlement, 1),
	}
}

func (f *fakeSessionSettler) Accept(_ *http.Header, _ string) bool {
	return true
}

func (f *fakeSessionSettler) Scheme() string {
	return auth.AuthSchemeMPP
}

func (f *fakeSessionSettler) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	return make(http.Header), nil
}

func (f *fakeSessionSettler) BearerSessionID(ctx context.Context,
	_ *http.Header) (string, int64, error) {

	f.checks++

	if !f.present {
		return "", 0, auth.ErrNoSessionBearer
	}
	if f.lookupErr != nil {
		return "", 0, f.lookupErr
	}

	// The real lookup reads the session store, which fails on a canceled
	// context.
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}

	return f.sessionID, f.charged, nil
}

func (f *fakeSessionSettler) SettleSessionRequest(ctx context.Context,
	sessionID string, chargedSats, actualSats int64) error {

	// The session store runs every write in a transaction, which a
	// canceled context cannot begin.
	if err := ctx.Err(); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	select {
	case f.settlements <- settlement{
		sessionID: sessionID,
		charged:   chargedSats,
		actual:    actualSats,
	}:
	default:
	}

	return f.err
}

func (f *fakeSessionSettler) ChargeSessionRequest(ctx context.Context,
	_ string, amountSats int64) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.chargeErr != nil {
		return f.chargeErr
	}
	if amountSats > f.balance {
		return auth.ErrSessionBalanceShort
	}
	f.balance -= amountSats
	f.extraCharges = append(f.extraCharges, amountSats)

	return nil
}

func (f *fakeSessionSettler) SessionChallenge(_ context.Context,
	serviceName string, unitSats int64) (http.Header, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	challenge := fmt.Sprintf("%s %d", serviceName, unitSats)
	f.challenges = append(f.challenges, challenge)

	header := make(http.Header)
	header.Set("WWW-Authenticate", "Payment session "+challenge)

	return header, nil
}

// acceptingL402Authenticator stands in for an L402 credential that wins
// authentication before the MPP session authenticator is tried.
type acceptingL402Authenticator struct{}

func (acceptingL402Authenticator) Accept(_ *http.Header, _ string) bool {
	return true
}

func (acceptingL402Authenticator) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	return make(http.Header), nil
}

func (acceptingL402Authenticator) Scheme() string {
	return auth.AuthSchemeL402
}

// newSessionService builds a service whose pricer is the given fake.
func newSessionService(fake *fakeSessionPricer) *Service {
	svc := &Service{Name: "inference"}
	svc.DynamicPrice.Enabled = true
	svc.pricer = fake

	return svc
}

// TestQuoteSessionPricesFoldsInTheQuote asserts the session-aware quote reaches
// the challenge alongside, not instead of, the one-shot charge price. Both
// intents can appear in one 402, and each has to be quoted its own question.
func TestQuoteSessionPricesFoldsInTheQuote(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.quote = &pricer.SessionQuote{UnitPriceSats: 7, DepositSats: 400}

	target := newSessionService(fake)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	prices := quoteSessionPrices(context.Background(), r, target, 11_500)
	require.Equal(t, auth.ChallengePrices{
		Charge:         11_500,
		SessionUnit:    7,
		SessionDeposit: 400,
	}, prices)
}

// TestQuoteSessionPricesSkipsL402Service checks that a service that does not
// take Payment is not quoted a session, as it mints no session challenge.
func TestQuoteSessionPricesSkipsL402Service(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.quote = &pricer.SessionQuote{UnitPriceSats: 7, DepositSats: 400}

	target := newSessionService(fake)
	target.AuthScheme = auth.AuthSchemeL402
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	prices := quoteSessionPrices(context.Background(), r, target, 11_500)
	require.Equal(t, auth.ChallengePrices{Charge: 11_500}, prices)
}

// TestQuoteSessionPricesFallsBack asserts a pricer that cannot answer the
// session question leaves the challenge quoting the charge price, which is what
// it quoted before this seam existed. A price server that predates the session
// RPCs must keep working.
func TestQuoteSessionPricesFallsBack(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(*Service, *fakeSessionPricer)
	}{{
		name: "pricer does not implement the session RPCs",
		setup: func(_ *Service, f *fakeSessionPricer) {
			f.quoteErr = status.Error(
				codes.Unimplemented, "not implemented",
			)
		},
	}, {
		name: "pricer failed",
		setup: func(_ *Service, f *fakeSessionPricer) {
			f.quoteErr = status.Error(
				codes.Unavailable, "pricer is down",
			)
		},
	}, {
		name: "service has no dynamic pricer",
		setup: func(s *Service, _ *fakeSessionPricer) {
			s.DynamicPrice.Enabled = false
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeSessionPricer()
			target := newSessionService(fake)
			tc.setup(target, fake)

			r := httptest.NewRequest(
				http.MethodPost, "/v1/chat/completions", nil,
			)

			prices := quoteSessionPrices(
				context.Background(), r, target, 11_500,
			)
			require.Equal(t, auth.ChallengePrices{
				Charge: 11_500,
			}, prices)
		})
	}
}

// TestCheckSessionMeteringAnnotates asserts a bearer request is annotated with
// what the settlement will need, and that the request body survives the
// serialization the annotation performs.
func TestCheckSessionMeteringAnnotates(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	settler := newFakeSessionSettler()

	p := &Proxy{authenticator: settler}
	target := newSessionService(fake)

	r := httptest.NewRequest(
		http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-test"}`),
	)
	r.Header.Set("Accept-Encoding", "gzip")

	charged, recorded := p.withSessionCharge(httptest.NewRecorder(), r)
	require.True(t, recorded)
	annotated, proceed := p.checkSessionMetering(
		httptest.NewRecorder(), charged, target, "svc",
	)
	require.True(t, proceed)

	info, ok := annotated.Context().Value(
		sessionMeteringContextKey{},
	).(*sessionMeteringInfo)
	require.True(t, ok)
	require.Equal(t, "session-abc", info.sessionID)
	require.EqualValues(t, 7, info.chargedSats)
	require.Equal(t, "inference", info.serviceName)
	require.Contains(t, info.requestText, `{"model":"gpt-test"}`)

	// A gzip response would leave the captured tail unparseable, so the
	// client's encoding preference is dropped exactly as it is on the L402
	// metered path.
	require.Empty(t, annotated.Header.Get("Accept-Encoding"))

	// The backend still gets the whole body, which the serializer buffered
	// and put back.
	body, err := io.ReadAll(annotated.Body)
	require.NoError(t, err)
	require.Equal(t, `{"model":"gpt-test"}`, string(body))
}

// TestCheckSessionMeteringRequestsStreamUsage asserts a streaming bearer request
// asks the upstream to end the stream with its usage, as the L402 metered path
// does. OpenAI-compatible clients leave that out by default, and a stream
// without usage settles at its charge whatever it cost.
func TestCheckSessionMeteringRequestsStreamUsage(t *testing.T) {
	t.Parallel()

	p := &Proxy{authenticator: newFakeSessionSettler()}
	target := newSessionService(newFakeSessionPricer())

	r := httptest.NewRequest(
		http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-test","stream":true}`),
	)
	r.Header.Set("Content-Type", "application/json")

	r, recorded := p.withSessionCharge(httptest.NewRecorder(), r)
	require.True(t, recorded)
	annotated, proceed := p.checkSessionMetering(
		httptest.NewRecorder(), r, target, "svc",
	)
	require.True(t, proceed)

	const want = `{"model":"gpt-test","stream":true,` +
		`"stream_options":{"include_usage":true}}`

	body, err := io.ReadAll(annotated.Body)
	require.NoError(t, err)
	require.JSONEq(t, want, string(body))
	require.EqualValues(t, len(body), annotated.ContentLength)

	// The settlement prices the request the backend received.
	info, ok := annotated.Context().Value(
		sessionMeteringContextKey{},
	).(*sessionMeteringInfo)
	require.True(t, ok)
	require.Contains(t, info.requestText, `"include_usage":true`)
}

// failingBody is a request body whose read fails.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) {
	return 0, errors.New("connection reset")
}

// TestCheckSessionMeteringUnreadableBody asserts a bearer request whose body
// cannot be read is refused with 400 and gets its charge back, since the
// backend never serves it, even after the client has gone away.
func TestCheckSessionMeteringUnreadableBody(t *testing.T) {
	t.Parallel()

	settler := newFakeSessionSettler()
	p := &Proxy{authenticator: settler}
	target := newSessionService(newFakeSessionPricer())

	r := httptest.NewRequest(
		http.MethodPost, "/v1/chat/completions", io.NopCloser(
			failingBody{},
		),
	)
	r.Header.Set("Content-Type", "application/json")

	// A body usually fails to read because the client went away, and the
	// server has canceled the request context by then.
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	r = r.WithContext(ctx)

	r, recorded := p.withSessionCharge(httptest.NewRecorder(), r)
	require.True(t, recorded)
	w := httptest.NewRecorder()
	_, proceed := p.checkSessionMetering(w, r, target, "svc")
	require.False(t, proceed)
	require.Equal(t, http.StatusBadRequest, w.Code)

	select {
	case got := <-settler.settlements:
		require.Equal(t, settlement{
			sessionID: settler.sessionID,
			charged:   settler.charged,
			actual:    0,
		}, got)

	default:
		t.Fatal("charge was not returned")
	}
}

// failOnceBody is a request body whose first read fails and which then reads
// as empty, so a request forwarded after the failure would still reach the
// backend.
type failOnceBody struct {
	failed bool
}

func (b *failOnceBody) Read([]byte) (int, error) {
	if b.failed {
		return 0, io.EOF
	}
	b.failed = true

	return 0, errors.New("connection reset")
}

// TestUnreadableSessionBodyIsNotForwarded asserts a session request refused for
// an unreadable body never reaches the backend after its charge is returned.
func TestUnreadableSessionBodyIsNotForwarded(t *testing.T) {
	// Room for a second settlement, so a refund made twice shows.
	settler := newFakeSessionSettler()
	settler.settlements = make(chan settlement, 2)
	target := &Service{
		Auth:       "on",
		AuthScheme: auth.AuthSchemeMPP,
	}
	p, received := newPublicAuthProxy(t, target, settler)
	target.DynamicPrice.Enabled = true
	target.pricer = newFakeSessionPricer()

	req := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		io.NopCloser(&failOnceBody{}),
	)
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	select {
	case <-received:
		t.Fatal("refused request reached the backend")
	default:
	}
	require.Len(t, settler.settlements, 1)
}

// TestL402AuthenticationSkipsSessionMetering verifies that an attached MPP
// session credential cannot reach reconciliation when L402 authenticated the
// request. The session authenticator did not deduct an estimate in that case.
func TestL402AuthenticationSkipsSessionMetering(t *testing.T) {
	fake := newFakeSessionPricer()
	settler := newFakeSessionSettler()
	target := &Service{
		Auth:       "on",
		AuthScheme: auth.AuthSchemeL402MPP,
	}

	multi := auth.NewMultiAuthenticator(
		acceptingL402Authenticator{}, settler,
	)
	p, received := newPublicAuthProxy(t, target, multi)
	target.DynamicPrice.Enabled = true
	target.pricer = fake

	response := servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", nil,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received
	require.Zero(t, settler.checks)
}

// TestCheckSessionMeteringSkips asserts nothing is annotated when there is no
// session to settle against, so a plain L402 or unauthenticated request is left
// exactly as it was.
func TestCheckSessionMeteringSkips(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(*Proxy, *Service, *fakeSessionSettler)
	}{{
		name: "not a bearer credential",
		setup: func(_ *Proxy, _ *Service, s *fakeSessionSettler) {
			s.present = false
		},
	}, {
		name: "service has no dynamic pricer",
		setup: func(_ *Proxy, svc *Service, _ *fakeSessionSettler) {
			svc.DynamicPrice.Enabled = false
		},
	}, {
		name: "authenticator holds no sessions",
		setup: func(p *Proxy, _ *Service, _ *fakeSessionSettler) {
			p.authenticator = &noSessionAuthenticator{}
		},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			settler := newFakeSessionSettler()
			p := &Proxy{authenticator: settler}
			target := newSessionService(newFakeSessionPricer())
			tc.setup(p, target, settler)

			const streaming = `{"model":"m","stream":true}`
			r := httptest.NewRequest(
				http.MethodPost, "/v1/chat/completions",
				strings.NewReader(streaming),
			)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept-Encoding", "gzip")

			charged, recorded := p.withSessionCharge(
				httptest.NewRecorder(), r,
			)
			require.True(t, recorded)
			annotated, proceed := p.checkSessionMetering(
				httptest.NewRecorder(), charged, target, "svc",
			)
			require.True(t, proceed)

			_, ok := annotated.Context().Value(
				sessionMeteringContextKey{},
			).(*sessionMeteringInfo)
			require.False(t, ok)

			// An untouched request keeps its encoding preference
			// and its body.
			require.Equal(
				t, "gzip",
				annotated.Header.Get("Accept-Encoding"),
			)
			body, err := io.ReadAll(annotated.Body)
			require.NoError(t, err)
			require.Equal(t, streaming, string(body))
		})
	}
}

// noSessionAuthenticator is an Authenticator that holds no session balances.
type noSessionAuthenticator struct{}

func (n *noSessionAuthenticator) Accept(_ *http.Header, _ string) bool {
	return true
}

func (n *noSessionAuthenticator) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	return make(http.Header), nil
}

// sessionResponse builds a proxied response carrying the session metering
// annotation, ready to be handed to attachSessionObserver.
func sessionResponse(t *testing.T, info *sessionMeteringInfo, status int,
	body string) *http.Response {

	t.Helper()

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx := context.WithValue(r.Context(), sessionMeteringContextKey{}, info)

	res := &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r.WithContext(ctx),
	}
	res.Header.Set("Content-Type", "text/event-stream")

	return res
}

// sessionInfo builds the annotation the response observer settles against.
func sessionInfo(fake *fakeSessionPricer,
	settler *fakeSessionSettler) *sessionMeteringInfo {

	return &sessionMeteringInfo{
		sessionID:   settler.sessionID,
		chargedSats: settler.charged,
		serviceName: "inference",
		path:        "/v1/chat/completions",
		pricer:      fake,
		settler:     settler,
		tailBytes:   pricer.DefaultUsageTailBytes,
		requestText: "POST /v1/chat/completions HTTP/1.1\r\n\r\n{}",
	}
}

// TestSessionSettlementOnCompletedResponse asserts the whole reconciliation
// loop: the response tail is captured, handed to the pricer to cost, and the
// difference between the estimate and the true cost is handed back to whoever
// owns the balance.
func TestSessionSettlementOnCompletedResponse(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.cost = 4

	settler := newFakeSessionSettler()
	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusOK,
		"data: {\"usage\":{\"total_tokens\":40}}\n\ndata: [DONE]\n\n",
	)

	attachSessionObserver(res)

	drained, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Contains(t, string(drained), "[DONE]")
	require.NoError(t, res.Body.Close())

	usage := requireSettlement(t, fake)
	require.Equal(t, "session-abc", usage.SessionID)
	require.True(t, usage.Complete)
	require.EqualValues(t, 7, usage.EstimateSats)
	require.Contains(t, string(usage.ResponseTail), "[DONE]")
	require.Contains(t, usage.RequestText, "/v1/chat/completions")

	got := requireReconciliation(t, settler)
	require.Equal(t, settlement{
		sessionID: "session-abc",
		charged:   7,
		actual:    4,
	}, got)
}

// TestSessionSettlementAboveCharge asserts a request that cost more than it was
// charged before it was served is settled at its cost. The charge is the most
// the quote could bound, and the rest comes out of the session's free balance,
// since the store adds a shortfall only up to the deposit.
func TestSessionSettlementAboveCharge(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.cost = 19

	settler := newFakeSessionSettler()
	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusOK,
		"data: {\"usage\":{\"total_tokens\":40}}\n\ndata: [DONE]\n\n",
	)

	attachSessionObserver(res)
	_, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	requireSettlement(t, fake)
	require.Equal(t, settlement{
		sessionID: "session-abc",
		charged:   7,
		actual:    19,
	}, requireReconciliation(t, settler))
}

// TestSessionSettlementNegativeCost asserts a pricer that costs a request below
// zero leaves its charge standing, as one that cannot cost it does, so it
// never gets back more than it was charged.
func TestSessionSettlementNegativeCost(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.cost = -5

	settler := newFakeSessionSettler()
	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusOK,
		"data: {\"usage\":{\"total_tokens\":40}}\n\ndata: [DONE]\n\n",
	)

	attachSessionObserver(res)
	_, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	requireSettlement(t, fake)
	require.Never(t, func() bool {
		return len(settler.settlements) > 0
	}, 100*time.Millisecond, 10*time.Millisecond)
}

// TestSessionSettlementOnAbortedResponse asserts a client that hangs up
// mid-stream still settles, marked incomplete. Without it the request would be
// billed its estimate forever no matter how much inference the backend had
// already produced.
func TestSessionSettlementOnAbortedResponse(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.cost = 3

	settler := newFakeSessionSettler()
	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusOK,
		"data: {\"choices\":[]}\n\n",
	)

	attachSessionObserver(res)

	// Close without draining, which is what a client disconnect looks like.
	require.NoError(t, res.Body.Close())

	usage := requireSettlement(t, fake)
	require.False(t, usage.Complete)

	got := requireReconciliation(t, settler)
	require.EqualValues(t, 3, got.actual)
}

// TestSessionSettlementIsExactlyOnce asserts a body that is both drained and
// closed settles once. Settling twice would apply the same reconciliation to
// the balance a second time.
func TestSessionSettlementIsExactlyOnce(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	fake.cost = 5

	settler := newFakeSessionSettler()
	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusOK, "data: [DONE]\n\n",
	)

	attachSessionObserver(res)

	_, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	requireSettlement(t, fake)
	requireReconciliation(t, settler)

	// Nothing further may arrive.
	select {
	case extra := <-settler.settlements:
		t.Fatalf("session settled twice: %+v", extra)

	case <-time.After(200 * time.Millisecond):
	}
}

// TestSessionSettlementLeavesEstimateOnPricerFailure asserts that a pricer that
// cannot cost the response leaves the estimate standing rather than guessing.
// Charging what the challenge quoted is the honest answer when nothing better
// is known, and it is what a session with no pricer at all does.
func TestSessionSettlementLeavesEstimateOnPricerFailure(t *testing.T) {
	t.Parallel()

	for _, code := range []codes.Code{
		codes.Unimplemented, codes.Unavailable,
	} {
		t.Run(code.String(), func(t *testing.T) {
			t.Parallel()

			fake := newFakeSessionPricer()
			fake.settleErr = status.Error(code, "no")

			settler := newFakeSessionSettler()
			res := sessionResponse(
				t, sessionInfo(fake, settler), http.StatusOK,
				"data: [DONE]\n\n",
			)

			attachSessionObserver(res)
			_, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.NoError(t, res.Body.Close())

			requireSettlement(t, fake)

			select {
			case got := <-settler.settlements:
				t.Fatalf("balance moved on a failed cost: %+v",
					got)

			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// TestSessionObserverSkipsProtocolUpgrade asserts a hijacked upgrade is left
// alone. Its body never flows through the copy, so there is nothing to cost,
// and the estimate already deducted stands.
func TestSessionObserverSkipsProtocolUpgrade(t *testing.T) {
	t.Parallel()

	fake := newFakeSessionPricer()
	settler := newFakeSessionSettler()

	res := sessionResponse(
		t, sessionInfo(fake, settler), http.StatusSwitchingProtocols, "",
	)
	t.Cleanup(func() {
		require.NoError(t, res.Body.Close())
	})

	attachSessionObserver(res)

	_, wrapped := res.Body.(*sessionObservingBody)
	require.False(t, wrapped)

	// A response with no annotation at all is likewise untouched.
	plain := &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("body")),
		Request: httptest.NewRequest(
			http.MethodPost, "/v1/chat/completions", nil,
		),
	}
	attachSessionObserver(plain)

	_, wrapped = plain.Body.(*sessionObservingBody)
	require.False(t, wrapped)
}

// requireSettlement waits for the pricer to be asked to cost a response.
func requireSettlement(t *testing.T,
	fake *fakeSessionPricer) *pricer.SessionUsage {

	t.Helper()

	select {
	case usage := <-fake.settlements:
		return usage

	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the response to be costed")

		return nil
	}
}

// requireReconciliation waits for the balance owner to be handed the
// difference.
func requireReconciliation(t *testing.T,
	settler *fakeSessionSettler) settlement {

	t.Helper()

	select {
	case got := <-settler.settlements:
		return got

	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the session to be reconciled")

		return settlement{}
	}
}

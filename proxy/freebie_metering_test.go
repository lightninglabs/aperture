package proxy

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/stretchr/testify/require"
)

// meteredChallengeAuth verifies the configured L402 tokens like
// publicAuthRecorder, but mints challenges with a real L402 identifier so a
// metered service can book them.
type meteredChallengeAuth struct {
	*publicAuthRecorder
	challenge *fakeChallengeAuth
}

func (a *meteredChallengeAuth) FreshChallengeHeader(ctx context.Context,
	service string, price int64) (http.Header, error) {

	return a.challenge.FreshChallengeHeader(ctx, service, price)
}

// bundlePricer is a metered pricer whose bundles either all have balance
// left or are all exhausted. It records what the proxy asks of it.
type bundlePricer struct {
	*fakeMeteredPricer
	allowed bool

	mu         sync.Mutex
	authorized []string
	minted     int
	reports    int
}

func (b *bundlePricer) AuthorizeRequest(_ context.Context, _ *http.Request,
	tokenID, _ string) (*pricer.AuthorizeResult, error) {

	b.mu.Lock()
	defer b.mu.Unlock()

	b.authorized = append(b.authorized, tokenID)
	if b.allowed {
		return &pricer.AuthorizeResult{Allowed: true}, nil
	}

	return &pricer.AuthorizeResult{
		PriceSats: 1000,
		Reason:    "token balance exhausted",
	}, nil
}

func (b *bundlePricer) ChallengeMinted(context.Context, *http.Request,
	string, string, int64) error {

	b.mu.Lock()
	defer b.mu.Unlock()

	b.minted++

	return nil
}

func (b *bundlePricer) ReportUsage(context.Context, *pricer.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.reports++

	return nil
}

// newBundleProxy serves a metered service with the given auth level that
// accepts the given L402 token and any Payment charge credential.
func newBundleProxy(t *testing.T, level auth.Level, token l402.TokenID,
	allowed bool) (*Proxy, <-chan *http.Request, *bundlePricer) {

	t.Helper()

	mac, _ := newTestMacaroon(t)
	l402Auth := &meteredChallengeAuth{
		publicAuthRecorder: &publicAuthRecorder{
			scheme:   auth.AuthSchemeL402,
			accepted: map[l402.TokenID]bool{token: true},
		},
		challenge: &fakeChallengeAuth{t: t, mac: mac},
	}
	service := &Service{
		Auth:       level,
		AuthScheme: auth.AuthSchemeL402MPP,
	}
	p, received := newPublicAuthProxy(
		t, service,
		auth.NewMultiAuthenticator(l402Auth, paymentAuthenticator{}),
	)
	bundles := &bundlePricer{
		fakeMeteredPricer: newFakeMeteredPricer(),
		allowed:           allowed,
	}
	service.pricer = bundles
	service.DynamicPrice.Enabled = true
	service.DynamicPrice.Metered = true

	return p, received, bundles
}

// TestFreebieServiceMetersCredentials checks that a paid credential on a
// metered "freebie N" service draws down its bundle exactly as it does on an
// "auth: on" service: an exhausted bundle gets a fresh challenge instead of
// the backend, and an admitted request is reported to the pricer. This holds
// for an L402 token and for a Payment charge credential.
func TestFreebieServiceMetersCredentials(t *testing.T) {
	token := newPublicAuthToken(t, 9)
	payment, paymentTokenID := newPaymentCredential(t)

	credentials := []struct {
		name    string
		header  http.Header
		tokenID string
	}{
		{
			name:    "L402",
			header:  token.header,
			tokenID: token.id.String(),
		},
		{
			name:    "Payment charge",
			header:  http.Header{"Authorization": {payment}},
			tokenID: paymentTokenID,
		},
	}

	for _, level := range []auth.Level{"on", "freebie 1"} {
		for _, cred := range credentials {
			name := string(level) + "/" + cred.name

			t.Run(name+"/exhausted", func(t *testing.T) {
				p, received, bundles := newBundleProxy(
					t, level, token.id, false,
				)

				const requests = 3
				for range requests {
					response := servePublicAuthRequest(
						p, "/v1/chat/completions",
						"192.0.2.1", cred.header,
					)
					require.Equal(
						t, http.StatusPaymentRequired,
						response.Code,
					)
				}
				require.Empty(t, received)

				bundles.mu.Lock()
				defer bundles.mu.Unlock()
				require.Len(t, bundles.authorized, requests)
				for _, id := range bundles.authorized {
					require.Equal(t, cred.tokenID, id)
				}
				require.Equal(t, requests, bundles.minted)
			})

			t.Run(name+"/balance left", func(t *testing.T) {
				p, received, bundles := newBundleProxy(
					t, level, token.id, true,
				)

				response := servePublicAuthRequest(
					p, "/v1/chat/completions", "192.0.2.1",
					cred.header,
				)
				require.Equal(
					t, http.StatusNoContent, response.Code,
				)
				<-received

				bundles.mu.Lock()
				defer bundles.mu.Unlock()
				require.Equal(
					t, []string{cred.tokenID},
					bundles.authorized,
				)
				require.Equal(t, 1, bundles.reports)
			})
		}
	}
}

// TestFreebieServiceAnonymousRequests checks that the free requests of a
// metered "freebie N" service stay free and unmetered, and that once they are
// used up an anonymous client is offered a bundle.
func TestFreebieServiceAnonymousRequests(t *testing.T) {
	token := newPublicAuthToken(t, 9)
	p, received, bundles := newBundleProxy(t, "freebie 1", token.id, false)

	response := servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", nil,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	response = servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", nil,
	)
	require.Equal(t, http.StatusPaymentRequired, response.Code)
	require.Empty(t, received)

	bundles.mu.Lock()
	defer bundles.mu.Unlock()
	require.Empty(t, bundles.authorized)
	require.Zero(t, bundles.reports)
	require.Equal(t, 1, bundles.minted)
}

// TestFreebieServiceReconcilesSessions checks that an MPP session bearer
// request on a "freebie N" service has its estimate reconciled against the
// cost of the response, as it does on an "auth: on" service.
func TestFreebieServiceReconcilesSessions(t *testing.T) {
	fake := newFakeSessionPricer()
	fake.cost = 19
	settler := newFakeSessionSettler()
	target := &Service{Auth: "freebie 1"}

	p, received := newPublicAuthProxy(t, target, settler)
	target.DynamicPrice.Enabled = true
	target.pricer = fake

	response := servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", nil,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	requireSettlement(t, fake)
	require.Equal(t, settlement{
		sessionID: "session-abc",
		charged:   7,
		actual:    19,
	}, requireReconciliation(t, settler))
}

// TestFreebieServiceTokenKeepsFreeRequest checks that an exhausted token is
// challenged even while the address has free requests left, and does not use
// one up: the same client without the token is still served free.
func TestFreebieServiceTokenKeepsFreeRequest(t *testing.T) {
	token := newPublicAuthToken(t, 9)
	p, received, _ := newBundleProxy(t, "freebie 1", token.id, false)

	response := servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", token.header,
	)
	require.Equal(t, http.StatusPaymentRequired, response.Code)
	require.Empty(t, received)

	response = servePublicAuthRequest(
		p, "/v1/chat/completions", "192.0.2.1", nil,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received
}

// TestRateLimitBeforeMetering checks that an authenticated request turned
// away by the rate limiter never reaches the pricer, so it takes no
// reservation.
func TestRateLimitBeforeMetering(t *testing.T) {
	for _, level := range []auth.Level{"on", "freebie 1"} {
		t.Run(string(level), func(t *testing.T) {
			token := newPublicAuthToken(t, 9)
			mac, _ := newTestMacaroon(t)
			l402Auth := &meteredChallengeAuth{
				publicAuthRecorder: &publicAuthRecorder{
					scheme: auth.AuthSchemeL402,
					accepted: map[l402.TokenID]bool{
						token.id: true,
					},
				},
				challenge: &fakeChallengeAuth{t: t, mac: mac},
			}
			service := &Service{
				Auth:       level,
				AuthScheme: auth.AuthSchemeL402MPP,
				RateLimits: []*RateLimitConfig{{
					Requests: 1,
					Per:      time.Hour,
					Burst:    1,
				}},
			}
			p, received := newPublicAuthProxy(
				t, service, auth.NewMultiAuthenticator(
					l402Auth, paymentAuthenticator{},
				),
			)
			bundles := &bundlePricer{
				fakeMeteredPricer: newFakeMeteredPricer(),
				allowed:           true,
			}
			service.pricer = bundles
			service.DynamicPrice.Enabled = true
			service.DynamicPrice.Metered = true

			response := servePublicAuthRequest(
				p, "/v1/chat/completions", "192.0.2.1",
				token.header,
			)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received

			response = servePublicAuthRequest(
				p, "/v1/chat/completions", "192.0.2.1",
				token.header,
			)
			require.Equal(
				t, http.StatusTooManyRequests, response.Code,
			)

			bundles.mu.Lock()
			defer bundles.mu.Unlock()
			require.Len(t, bundles.authorized, 1)
		})
	}
}

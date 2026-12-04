package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// schemeAuthenticator is an authenticator of one scheme that refuses every
// credential and offers a challenge naming its scheme.
type schemeAuthenticator struct {
	scheme string
}

func (s schemeAuthenticator) Scheme() string {
	return s.scheme
}

func (s schemeAuthenticator) Accept(_ *http.Header, _ string) bool {
	return false
}

func (s schemeAuthenticator) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	return http.Header{"X-Offer": {s.scheme}}, nil
}

// TestChallengeOffersServiceSchemes checks that a 402 only offers the payment
// schemes the service accepts, so a client cannot pay for a scheme that is then
// refused. A service without a scheme offers every enabled one.
func TestChallengeOffersServiceSchemes(t *testing.T) {
	t.Parallel()

	multi := auth.NewMultiAuthenticator(
		schemeAuthenticator{scheme: auth.AuthSchemeL402},
		schemeAuthenticator{scheme: auth.AuthSchemeMPP},
	)

	cases := map[string][]string{
		auth.AuthSchemeL402:    {auth.AuthSchemeL402},
		auth.AuthSchemeMPP:     {auth.AuthSchemeMPP},
		auth.AuthSchemeL402MPP: {auth.AuthSchemeL402, auth.AuthSchemeMPP},
		"":                     {auth.AuthSchemeL402, auth.AuthSchemeMPP},
	}

	services := make([]*Service, 0, len(cases))
	for scheme := range cases {
		services = append(services, &Service{
			Name:       "svc-" + scheme,
			Address:    "127.0.0.1:1",
			Protocol:   "http",
			Auth:       "on",
			AuthScheme: scheme,
			Price:      100,
			HostRegexp: ".*",
			PathRegexp: "^/" + regexp.QuoteMeta(scheme) + "$",
		})
	}
	p, err := New(multi, services, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	for scheme, offers := range cases {
		req := httptest.NewRequest(http.MethodGet, "/"+scheme, nil)
		req.RemoteAddr = testClientAddr

		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)

		require.Equal(t, http.StatusPaymentRequired, rec.Code, scheme)
		require.Equal(t, offers, rec.Header().Values("X-Offer"), scheme)
	}
}

// chargeAuthenticator offers a Payment charge challenge for a fixed invoice.
type chargeAuthenticator struct {
	t    *testing.T
	hash lntypes.Hash
}

func (chargeAuthenticator) Scheme() string {
	return auth.AuthSchemeMPP
}

func (chargeAuthenticator) Accept(_ *http.Header, _ string) bool {
	return false
}

func (a chargeAuthenticator) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	request, err := mpp.EncodeRequest(&mpp.ChargeRequest{
		Amount:   "100",
		Currency: mpp.CurrencySat,
		MethodDetails: mpp.ChargeMethodDetails{
			Invoice:     "lnbcrt1invoice",
			PaymentHash: a.hash.String(),
			Network:     "regtest",
		},
	})
	require.NoError(a.t, err)

	header := make(http.Header)
	mpp.SetChallengeHeader(header, &mpp.ChallengeParams{
		ID:      "id",
		Realm:   "realm",
		Method:  mpp.MethodLightning,
		Intent:  mpp.IntentCharge,
		Request: request,
	})

	return header, nil
}

// TestMeteredChallengeForPaymentOnlyService checks that a metered service
// that only takes Payment gets its challenge, which offers no L402, booked by
// the invoice's payment hash. A session offer alone goes out unbooked, while a
// challenge with nothing to offer, or with a malformed L402 offer, is still
// refused.
func TestMeteredChallengeForPaymentOnlyService(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)
	preimage := lntypes.Preimage{3}
	hash := preimage.Hash()
	multi := auth.NewMultiAuthenticator(
		&fakeChallengeAuthL402{fakeChallengeAuth{t: t, mac: mac}},
		chargeAuthenticator{t: t, hash: hash},
	)

	p, err := New(multi, []*Service{{
		Name:       "inference",
		Address:    "127.0.0.1:1",
		Protocol:   "http",
		Auth:       "on",
		AuthScheme: auth.AuthSchemeMPP,
		Price:      100,
		HostRegexp: ".*",
	}}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	fake := newFakeMeteredPricer()
	fake.mintedTokens = make(chan string, 2)
	svc := p.services[0]
	svc.pricer = fake
	svc.DynamicPrice.Enabled = true
	svc.DynamicPrice.Metered = true

	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.RemoteAddr = testClientAddr
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	require.Len(t, fake.mintedTokens, 1)
	require.Equal(t, hash.String(), <-fake.mintedTokens)

	// A challenge that offers nothing to book is still refused.
	err = notifyChallengeMinted(
		context.Background(), req, svc, http.Header{}, 100,
	)
	require.ErrorIs(t, err, errNoChallengeMacaroon)

	// So is one whose L402 offer is malformed, even next to a charge,
	// and nothing is booked.
	header, err := chargeAuthenticator{t: t, hash: hash}.
		FreshChallengeHeader(context.Background(), "inference", 100)
	require.NoError(t, err)
	header.Add("WWW-Authenticate", `L402 macaroon="!!", invoice="lnbc"`)
	err = notifyChallengeMinted(context.Background(), req, svc, header, 100)
	require.Error(t, err)
	require.NotErrorIs(t, err, errNoChallengeMacaroon)
	require.Empty(t, fake.mintedTokens)

	// A session offer alone, as when only the charge mint failed, goes
	// out unbooked, as a session keeps its own balance.
	header = make(http.Header)
	mpp.SetChallengeHeader(header, &mpp.ChallengeParams{
		ID:      "id",
		Realm:   "realm",
		Method:  mpp.MethodLightning,
		Intent:  mpp.IntentSession,
		Request: "e30",
	})
	err = notifyChallengeMinted(context.Background(), req, svc, header, 100)
	require.NoError(t, err)
	require.Empty(t, fake.mintedTokens)
}

// fakeChallengeAuthL402 is fakeChallengeAuth declaring the L402 scheme.
type fakeChallengeAuthL402 struct {
	fakeChallengeAuth
}

func (fakeChallengeAuthL402) Scheme() string {
	return auth.AuthSchemeL402
}

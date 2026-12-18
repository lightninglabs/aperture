package meterd

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// paidTestServer returns a server persisting to a state file, so it keeps
// used bundles, whose store reads the time from the returned clock.
func paidTestServer(t *testing.T, cfg *Config) (*Server, *JSONStore,
	*atomic.Int64) {

	t.Helper()

	if cfg.StatePath == "" {
		cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	}

	server, err := NewServer(cfg)
	require.NoError(t, err)

	store, ok := server.store.(*JSONStore)
	require.True(t, ok)

	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	store.now = func() time.Time {
		return time.Unix(0, clock.Load())
	}

	return server, store, &clock
}

// mintChallenge books a bundle for paidTokenID as aperture does when it mints
// a challenge for a request naming the given model.
func mintChallenge(t *testing.T, server *Server, model string,
	priceSats int64) {

	t.Helper()

	_, err := server.ChallengeMinted(
		t.Context(), &pricesrpc.ChallengeMintedRequest{
			Path:            "/v1/chat/completions",
			HttpRequestText: chatRequestText(model),
			TokenId:         paidTokenID,
			PriceSats:       priceSats,
			ServiceName:     "llm",
		},
	)
	require.NoError(t, err)
}

// paidTokenID is the token the tests pay for.
const paidTokenID = "1a7e"

// authorizePaid runs one AuthorizeRequest for paidTokenID with a request naming
// the given model and the given paid amount.
func authorizePaid(t *testing.T, server *Server, model string,
	paidSats int64) *pricesrpc.AuthorizeRequestResponse {

	t.Helper()

	resp, err := server.AuthorizeRequest(
		t.Context(), &pricesrpc.AuthorizeRequestRequest{
			Path:            "/v1/chat/completions",
			HttpRequestText: chatRequestText(model),
			TokenId:         paidTokenID,
			ServiceName:     "llm",
			PaidSats:        paidSats,
		},
	)
	require.NoError(t, err)

	return resp
}

// advance moves the clock forward by d.
func advance(clock *atomic.Int64, d time.Duration) {
	clock.Add(int64(d))
}

// TestServerBooksPaidBundleAfterReap verifies that a paid token whose booking
// the janitor reaped before its first request gets the bundle it paid for,
// and that this happens only once: a known bundle is never booked afresh.
func TestServerBooksPaidBundleAfterReap(t *testing.T) {
	t.Parallel()

	cfg := testConfig("")
	server, store, clock := paidTestServer(t, cfg)

	// The challenge is minted, and the payment or the first request
	// comes after the janitor reaped the unused booking.
	mintChallenge(t, server, "gpt-test", 1500)
	advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
	require.Equal(t, 1, store.ExpireStale(server.unauthorizedBundleTTL()))
	_, ok := store.Get(paidTokenID)
	require.False(t, ok)

	// A request that names no paid amount is refused as before.
	resp := authorizePaid(t, server, "gpt-test", 0)
	require.False(t, resp.Allowed)
	require.Equal(t, "unknown L402 token", resp.Reason)

	// With the paid amount the token gets the bundle it paid for.
	resp = authorizePaid(t, server, "gpt-test", 1500)
	require.True(t, resp.Allowed, resp.Reason)

	booked, ok := store.Get(paidTokenID)
	require.True(t, ok)
	require.Equal(t, "gpt-test", booked.Model)
	require.EqualValues(t, 1500, booked.PriceSats)
	require.EqualValues(t, 1000, booked.RemainingTokens)
	require.True(t, booked.Authorized)

	// Draw the bundle down. The same credential, presented again with
	// its paid amount, finds the bundle and does not refill it.
	_, err := server.ReportUsage(
		t.Context(), &pricesrpc.ReportUsageRequest{
			TokenId:          paidTokenID,
			HttpStatus:       200,
			ContentType:      "application/json",
			Complete:         true,
			ResponseTail:     []byte(`{"usage":{"total_tokens":400}}`),
			ReservedEstimate: resp.ReservedEstimate,
		},
	)
	require.NoError(t, err)

	resp = authorizePaid(t, server, "gpt-test", 1500)
	require.True(t, resp.Allowed, resp.Reason)

	booked, ok = store.Get(paidTokenID)
	require.True(t, ok)
	require.EqualValues(t, 600, booked.RemainingTokens)

	// The used bundle outlives the janitor and a restart, so the
	// credential cannot buy a fresh balance later.
	advance(clock, 24*time.Hour)
	require.Zero(t, store.ExpireStale(server.unauthorizedBundleTTL()))
	require.NoError(t, store.Flush())

	restarted, err := NewServer(cfg)
	require.NoError(t, err)
	booked, ok = restarted.store.Get(paidTokenID)
	require.True(t, ok)
	require.EqualValues(t, 600, booked.RemainingTokens)
}

// TestServerPaidBundleSurvivesEvictionBurst verifies that a paid token whose
// booking a burst of challenges evicted over the cap still gets its bundle,
// while the burst goes on, and that the bundle is then safe from eviction.
func TestServerPaidBundleSurvivesEvictionBurst(t *testing.T) {
	t.Parallel()

	cfg := testConfig("")
	cfg.MaxUnauthorizedBundles = 5
	server, store, clock := paidTestServer(t, cfg)

	mintChallenge(t, server, "gpt-test", 1500)

	// Past the eviction age floor, a burst of unpaid challenges pushes
	// the booking out before its first request arrives.
	advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)

	// The goroutines only assert, since require must not stop a test
	// from another goroutine.
	burst := func(round int) {
		var wg sync.WaitGroup
		for i := range 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()

				_, err := server.ChallengeMinted(
					t.Context(),
					&pricesrpc.ChallengeMintedRequest{
						HttpRequestText: chatRequestText(
							"gpt-test",
						),
						TokenId: fmt.Sprintf(
							"spam-%d-%d", round, i,
						),
						PriceSats: 1500,
					},
				)
				assert.NoError(t, err)
			}()
		}
		wg.Wait()
	}
	burst(0)

	_, ok := store.Get(paidTokenID)
	require.False(t, ok)

	// The paid request arrives during the next burst.
	var (
		wg      sync.WaitGroup
		resp    *pricesrpc.AuthorizeRequestResponse
		authErr error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()

		resp, authErr = server.AuthorizeRequest(
			t.Context(), &pricesrpc.AuthorizeRequestRequest{
				HttpRequestText: chatRequestText("gpt-test"),
				TokenId:         paidTokenID,
				PaidSats:        1500,
			},
		)
	}()
	burst(1)
	wg.Wait()
	require.NoError(t, authErr)
	require.True(t, resp.Allowed, resp.Reason)

	// Once used, later bursts cannot evict it.
	advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
	burst(2)

	booked, ok := store.Get(paidTokenID)
	require.True(t, ok)
	require.True(t, booked.Authorized)
	require.EqualValues(t, 1500, booked.PriceSats)
}

// TestServerPaidBundleKeepsPaidValue verifies that booking a paid token's
// bundle cannot buy more than the payment: the bundle is booked at the paid
// amount and holds only what that amount buys of the model the request names,
// and an existing booking is never changed by the paid amount.
func TestServerPaidBundleKeepsPaidValue(t *testing.T) {
	t.Parallel()

	newConfig := func() *Config {
		cfg := testConfig("")
		cfg.Models["gpt-big"] = &ModelConfig{
			InputMsatPerToken:  10_000,
			OutputMsatPerToken: 20_000,
		}

		return cfg
	}

	// A bundle of the dear model costs ten times the cheap one.
	// A payment that does not cover a bundle of the model the request
	// names is refused with a quote for that model, as a model mismatch
	// on a live booking is, and books nothing. A small bundle of the dear
	// model would admit its first request at any size.
	t.Run("a cheap payment used on a dear model", func(t *testing.T) {
		t.Parallel()

		server, store, clock := paidTestServer(t, newConfig())
		mintChallenge(t, server, "gpt-test", 1500)
		advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
		store.ExpireStale(server.unauthorizedBundleTTL())

		resp := authorizePaid(t, server, "gpt-big", 1500)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not cover")
		require.EqualValues(t, 15_000, resp.PriceSats)

		_, ok := store.Get(paidTokenID)
		require.False(t, ok)

		// The payment still buys the model it was quoted for.
		resp = authorizePaid(t, server, "gpt-test", 1500)
		require.True(t, resp.Allowed, resp.Reason)

		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.Equal(t, "gpt-test", booked.Model)
		require.EqualValues(t, 1000, booked.RemainingTokens)
	})

	// A payment a little under today's quote, as when the rates moved
	// since the challenge, books what it buys, down to the tolerance.
	t.Run("rates moved since the challenge", func(t *testing.T) {
		t.Parallel()

		server, store, _ := paidTestServer(t, newConfig())

		// 90% of the 15000 sat quote is the least that books.
		resp := authorizePaid(t, server, "gpt-big", 13_499)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not cover")

		resp = authorizePaid(t, server, "gpt-big", 13_500)
		require.True(t, resp.Allowed, resp.Reason)

		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.EqualValues(t, 13_500, booked.PriceSats)
		require.EqualValues(t, 900, booked.RemainingTokens)
	})

	// The other way round the buyer keeps the value it paid for.
	t.Run("a dear payment used on a cheap model", func(t *testing.T) {
		t.Parallel()

		server, store, clock := paidTestServer(t, newConfig())
		mintChallenge(t, server, "gpt-big", 15_000)
		advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
		store.ExpireStale(server.unauthorizedBundleTTL())

		resp := authorizePaid(t, server, "gpt-test", 15_000)
		require.True(t, resp.Allowed, resp.Reason)

		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.Equal(t, "gpt-test", booked.Model)
		require.EqualValues(t, 15_000, booked.PriceSats)
		require.EqualValues(t, 10_000, booked.RemainingTokens)
	})

	// The paid amount never touches a bundle that is still booked.
	t.Run("an existing booking is kept", func(t *testing.T) {
		t.Parallel()

		server, store, _ := paidTestServer(t, newConfig())
		mintChallenge(t, server, "gpt-test", 1500)

		resp := authorizePaid(t, server, "gpt-big", 15_000)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not match")

		resp = authorizePaid(t, server, "gpt-test", 15_000)
		require.True(t, resp.Allowed, resp.Reason)

		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.Equal(t, "gpt-test", booked.Model)
		require.EqualValues(t, 1500, booked.PriceSats)
		require.EqualValues(t, 1000, booked.RemainingTokens)
	})

	// A paid amount only matters for a token with no bundle. On a live
	// booking an unpriced model is the usual denial, not an error.
	t.Run("a live booking ignores the paid amount", func(t *testing.T) {
		t.Parallel()

		server, _, _ := paidTestServer(t, newConfig())
		mintChallenge(t, server, "gpt-test", 1500)

		resp := authorizePaid(t, server, "gpt-unknown", 1500)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "unknown request model")
	})

	// Without a paid amount nothing is booked, so an unpriced model is
	// the usual unknown token denial rather than an error.
	t.Run("no paid amount books nothing", func(t *testing.T) {
		t.Parallel()

		server, store, _ := paidTestServer(t, newConfig())

		resp := authorizePaid(t, server, "gpt-unknown", 0)
		require.False(t, resp.Allowed)
		require.Equal(t, "unknown L402 token", resp.Reason)

		_, ok := store.Get(paidTokenID)
		require.False(t, ok)
	})

	// Within the tolerance a payment can cover a one-token bundle yet be
	// worth less than the token: 9 sats against a quote of 10 for a token
	// worth 9.5. It books nothing.
	t.Run("a payment worth no tokens books nothing", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig()
		cfg.BundleTokens = 1
		cfg.Models["gpt-token"] = &ModelConfig{
			InputMsatPerToken:  9500,
			OutputMsatPerToken: 9500,
		}
		server, store, _ := paidTestServer(t, cfg)

		resp := authorizePaid(t, server, "gpt-token", 9)
		require.False(t, resp.Allowed)
		require.Equal(t, "unknown L402 token", resp.Reason)

		_, ok := store.Get(paidTokenID)
		require.False(t, ok)
	})

	// A paid request whose model cannot be read or priced is an error,
	// not a denial that would mint a new challenge, and books nothing.
	t.Run("an unpriced model books nothing", func(t *testing.T) {
		t.Parallel()

		server, store, _ := paidTestServer(t, newConfig())
		for _, text := range []string{
			chatRequestText("gpt-unknown"),
			chatRequestTextRaw(`{"model":`),
		} {
			_, err := server.AuthorizeRequest(
				t.Context(), &pricesrpc.AuthorizeRequestRequest{
					HttpRequestText: text,
					TokenId:         paidTokenID,
					PaidSats:        1500,
				},
			)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
			)

			_, ok := store.Get(paidTokenID)
			require.False(t, ok)
		}
	})
}

// TestServerNoPaidBundleWithoutKeeper verifies that a store that does not keep
// used bundles is never booked a bundle for a paid token, since after a
// restart it cannot tell a spent credential from a new one.
func TestServerNoPaidBundleWithoutKeeper(t *testing.T) {
	t.Parallel()

	server, err := NewServer(testConfig(""))
	require.NoError(t, err)

	resp := authorizePaid(t, server, "gpt-test", 1500)
	require.False(t, resp.Allowed)
	require.Equal(t, "unknown L402 token", resp.Reason)

	_, ok := server.store.Get(paidTokenID)
	require.False(t, ok)
}

// TestPaidBundleTokens verifies that the tokens a payment buys are never
// worth more than the payment, and one token more would be.
func TestPaidBundleTokens(t *testing.T) {
	t.Parallel()

	for _, rates := range []*ModelConfig{
		{InputMsatPerToken: 1000, OutputMsatPerToken: 2000},
		{InputMsatPerThousandTokens: 7, OutputMsatPerThousandTokens: 13},
		{InputMsatPerThousandTokens: 333, OutputMsatPerToken: 1},
	} {
		for _, paid := range []int64{1, 2, 1499, 1500, 1_000_003} {
			tokens := paidBundleTokens(paid, rates, 1000)
			require.LessOrEqual(
				t, bundleQuoteSats(tokens, rates), paid,
			)
			require.Greater(
				t, bundleQuoteSats(tokens+1, rates), paid,
			)
		}
	}

	// A model with no price gets the standard bundle.
	require.EqualValues(t, 1000, paidBundleTokens(1500, &ModelConfig{}, 1000))
}

// swappingStore runs a hook inside the first Authorize call, before the
// reservation is taken, standing in for whatever else happens to the token
// between a request reading its bundle and reserving against it. Calls the
// hook makes pass straight through.
type swappingStore struct {
	*JSONStore

	swapped atomic.Bool
	swap    func()
}

func (s *swappingStore) Authorize(tokenID string,
	estimate int64) (Authorization, bool, error) {

	if s.swapped.CompareAndSwap(false, true) {
		s.swap()
	}

	return s.JSONStore.Authorize(tokenID, estimate)
}

// newSwapServer returns a server over a swappingStore that persists to a
// state file, with the store's clock under test control, and gpt-big priced at
// ten times gpt-test and gpt-low. gpt-low has a name as long as gpt-big's, so
// requests for the two reserve the same estimate. When wrap is set, the server
// uses the store it returns.
func newSwapServer(t *testing.T, wrap func(*swappingStore) Store) (*Server,
	*swappingStore, *atomic.Int64) {

	t.Helper()

	cfg := testConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.Models["gpt-big"] = &ModelConfig{
		InputMsatPerToken:  10_000,
		OutputMsatPerToken: 20_000,
	}
	cfg.Models["gpt-low"] = cfg.Models["gpt-test"]

	inner, err := NewJSONStore(JSONStoreConfig{StatePath: cfg.StatePath})
	require.NoError(t, err)

	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	inner.now = func() time.Time {
		return time.Unix(0, clock.Load())
	}

	store := &swappingStore{JSONStore: inner, swap: func() {}}
	var served Store = store
	if wrap != nil {
		served = wrap(store)
	}

	server, err := NewServer(cfg, WithStore(served))
	require.NoError(t, err)

	return server, store, &clock
}

// ledgerSwappingStore is a swappingStore that keeps a usage ledger. A store
// that keeps one is never sent Debit, so a call to it fails the test.
type ledgerSwappingStore struct {
	*swappingStore

	t       *testing.T
	records []UsageRecord
}

func (l *ledgerSwappingStore) RecordPayment(string, lntypes.Hash) error {
	return nil
}

func (l *ledgerSwappingStore) DebitUsage(tokenID string, releaseEstimate int64,
	usage UsageRecord) (Bundle, bool, error) {

	l.records = append(l.records, usage)

	return l.JSONStore.Debit(tokenID, usage.Tokens, releaseEstimate)
}

func (l *ledgerSwappingStore) Debit(string, int64, int64) (Bundle, bool,
	error) {

	l.t.Error("Debit called on a store that keeps a usage ledger")

	return Bundle{}, false, nil
}

// TestServerAuthorizesTheBundleItChecked verifies that a request reserves
// against the bundle its model was checked against, when the token's bundle
// changes after the request read it and before it reserves. The request must
// then be decided against the bundle now in place, and any reservation it took
// on that bundle released.
func TestServerAuthorizesTheBundleItChecked(t *testing.T) {
	t.Parallel()

	// The buyer paid for a bundle of the dear model. The booking expires
	// after the request read it, and a concurrent request with the same
	// credential books it again for the cheap model, which the payment
	// also covers.
	t.Run("rebooked for another model", func(t *testing.T) {
		t.Parallel()

		server, store, clock := newSwapServer(t, nil)
		mintChallenge(t, server, "gpt-big", 15_000)

		store.swap = func() {
			advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
			require.Equal(t, 1, store.ExpireStale(
				server.unauthorizedBundleTTL(),
			))

			resp := authorizePaid(t, server, "gpt-test", 15_000)
			require.True(t, resp.Allowed, resp.Reason)
		}

		resp := authorizePaid(t, server, "gpt-big", 15_000)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not match")

		// Only the cheap model's request holds a reservation.
		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.Equal(t, "gpt-test", booked.Model)
		require.Len(
			t, store.bundles[paidTokenID].reservations, 1,
		)
	})

	// A request that found no bundle and names no paid amount is not
	// admitted on one booked meanwhile without its model being checked.
	t.Run("booked after an unknown read", func(t *testing.T) {
		t.Parallel()

		server, store, _ := newSwapServer(t, nil)
		store.swap = func() {
			mintChallenge(t, server, "gpt-big", 15_000)
		}

		resp := authorizePaid(t, server, "gpt-test", 0)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not match")
		require.Empty(t, store.bundles[paidTokenID].reservations)
	})

	// The janitor reaps the booking after the request read it, and
	// nothing books it again before the request reserves. The paid
	// request is decided again and books its bundle, rather than being
	// refused as an unknown token.
	t.Run("reaped before reserving", func(t *testing.T) {
		t.Parallel()

		server, store, clock := newSwapServer(t, nil)
		mintChallenge(t, server, "gpt-test", 1500)

		store.swap = func() {
			advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
			require.Equal(t, 1, store.ExpireStale(
				server.unauthorizedBundleTTL(),
			))
		}

		resp := authorizePaid(t, server, "gpt-test", 1500)
		require.True(t, resp.Allowed, resp.Reason)

		booked, ok := store.Get(paidTokenID)
		require.True(t, ok)
		require.True(t, booked.Authorized)
		require.Len(t, store.bundles[paidTokenID].reservations, 1)
	})

	// A request that was not admitted on the bundle that replaced the one
	// it checked took no reservation, so it releases none of the other
	// requests' reservations.
	t.Run("not admitted releases nothing", func(t *testing.T) {
		t.Parallel()

		server, store, clock := newSwapServer(t, nil)
		mintChallenge(t, server, "gpt-big", 15_000)

		var held int
		store.swap = func() {
			advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
			require.Equal(t, 1, store.ExpireStale(
				server.unauthorizedBundleTTL(),
			))

			// Requests for the cheap model book the bundle again
			// and hold all of it in flight, each reserving what
			// the request for gpt-big would.
			for {
				resp := authorizePaid(
					t, server, "gpt-low", 15_000,
				)
				if !resp.Allowed {
					break
				}
				held++
			}
		}

		resp := authorizePaid(t, server, "gpt-big", 15_000)
		require.False(t, resp.Allowed)
		require.Positive(t, held)
		require.Len(t, store.bundles[paidTokenID].reservations, held)
	})

	// A store that keeps a usage ledger has the reservation released
	// through DebitUsage with a record of no usage, never through Debit.
	t.Run("released through the ledger", func(t *testing.T) {
		t.Parallel()

		var ledger *ledgerSwappingStore
		server, store, clock := newSwapServer(
			t, func(s *swappingStore) Store {
				ledger = &ledgerSwappingStore{
					swappingStore: s,
					t:             t,
				}

				return ledger
			},
		)
		mintChallenge(t, server, "gpt-big", 15_000)

		store.swap = func() {
			advance(clock, DefaultUnauthorizedBundleTTL+time.Minute)
			require.Equal(t, 1, store.ExpireStale(
				server.unauthorizedBundleTTL(),
			))

			resp := authorizePaid(t, server, "gpt-test", 15_000)
			require.True(t, resp.Allowed, resp.Reason)
		}

		resp := authorizePaid(t, server, "gpt-big", 15_000)
		require.False(t, resp.Allowed)
		require.Contains(t, resp.Reason, "does not match")

		require.Equal(
			t, []UsageRecord{{Source: UsageNone}}, ledger.records,
		)
		require.Len(t, store.bundles[paidTokenID].reservations, 1)
	})
}

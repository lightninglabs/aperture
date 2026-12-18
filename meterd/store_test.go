package meterd

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStoreBookDebitExhaust walks a bundle through its life cycle: booking,
// authorization, draw-down and exhaustion.
func TestStoreBookDebitExhaust(t *testing.T) {
	t.Parallel()

	s, err := newStore("")
	require.NoError(t, err)

	// An unknown token is neither authorized nor debitable.
	_, found, err := s.Authorize("unknown", 0)
	require.NoError(t, err)
	require.False(t, found)

	_, found, err = s.Debit("unknown", 10, 0)
	require.NoError(t, err)
	require.False(t, found)

	// Book a fresh bundle and verify its balance.
	booked, err := s.Book("token1", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	require.True(t, booked)

	auth, found, err := s.Authorize("token1", 0)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, auth.Admitted)
	require.EqualValues(t, 1000, auth.Available)

	// Draw the bundle down.
	after, found, err := s.Debit("token1", 600, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 400, after.RemainingTokens)
	require.Equal(t, "gpt-test", after.Model)
	require.EqualValues(t, 1500, after.PriceSats)

	// A zero debit must not change the balance.
	after, found, err = s.Debit("token1", 0, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 400, after.RemainingTokens)

	// Over-debiting leaves the overrun on record as a negative balance
	// rather than dropping it at zero.
	after, found, err = s.Debit("token1", 600, 0)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, -200, after.RemainingTokens)

	// The exhausted bundle is still known, but admits nothing.
	auth, found, err = s.Authorize("token1", 0)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, auth.Admitted)
	require.EqualValues(t, -200, auth.Available)

	// The balance stops at the smallest int64 rather than wrapping.
	after, _, err = s.Debit("token1", math.MaxInt64, 0)
	require.NoError(t, err)
	after, _, err = s.Debit("token1", math.MaxInt64, 0)
	require.NoError(t, err)
	require.EqualValues(t, int64(math.MinInt64), after.RemainingTokens)
}

// TestStoreIdempotentBooking verifies that booking the same token twice does
// not reset its balance.
func TestStoreIdempotentBooking(t *testing.T) {
	t.Parallel()

	s, err := newStore("")
	require.NoError(t, err)

	booked, err := s.Book("token1", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	require.True(t, booked)

	_, _, err = s.Debit("token1", 999, 0)
	require.NoError(t, err)

	// The second booking must be a no-op that leaves the drawn-down
	// balance untouched.
	booked, err = s.Book("token1", "other-model", 1000, 9999)
	require.NoError(t, err)
	require.False(t, booked)

	b, ok := s.Get("token1")
	require.True(t, ok)
	require.EqualValues(t, 1, b.RemainingTokens)
	require.Equal(t, "gpt-test", b.Model)
	require.EqualValues(t, 1500, b.PriceSats)
}

// TestStorePersistence verifies that balances written to the state file
// survive a store reload intact.
func TestStorePersistence(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "meterd-state.json")

	s, err := newStore(statePath)
	require.NoError(t, err)

	// Book two bundles, authorize one and draw it down partially.
	_, err = s.Book("token1", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	_, err = s.Book("token2", "claude-test", 2000, 3000)
	require.NoError(t, err)

	_, _, err = s.Authorize("token1", 0)
	require.NoError(t, err)
	_, _, err = s.Debit("token1", 250, 0)
	require.NoError(t, err)

	// The state file must exist after the mutations above.
	_, err = os.Stat(statePath)
	require.NoError(t, err)

	// Reload the store from disk and verify all balances are intact.
	reloaded, err := newStore(statePath)
	require.NoError(t, err)

	b1, ok := reloaded.Get("token1")
	require.True(t, ok)
	require.EqualValues(t, 750, b1.RemainingTokens)
	require.Equal(t, "gpt-test", b1.Model)
	require.EqualValues(t, 1500, b1.PriceSats)
	require.True(t, b1.Authorized)

	b2, ok := reloaded.Get("token2")
	require.True(t, ok)
	require.EqualValues(t, 2000, b2.RemainingTokens)
	require.Equal(t, "claude-test", b2.Model)
	require.EqualValues(t, 3000, b2.PriceSats)
	require.False(t, b2.Authorized)
}

// TestStoreCorruptStateFile verifies that a corrupt state file is reported
// as an error instead of silently starting fresh.
func TestStoreCorruptStateFile(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "meterd-state.json")
	require.NoError(t, os.WriteFile(statePath, []byte("not json"), 0644))

	_, err := newStore(statePath)
	require.ErrorContains(t, err, "unable to parse state file")
}

// TestStoreUnauthorizedBundleCap verifies that never-authorized bundles are
// evicted oldest-first once their count exceeds the configured cap, bounding
// challenge-mint spam.
func TestStoreUnauthorizedBundleCap(t *testing.T) {
	t.Parallel()

	s, err := NewJSONStore(JSONStoreConfig{MaxUnauthorized: 3})
	require.NoError(t, err)

	// Pre-populate the map directly with un-authorized bundles carrying
	// strictly increasing creation times, so the eviction order is
	// deterministic. The final booking triggers the cap enforcement.
	base := time.Now().UTC()
	for i := 0; i < 4; i++ {
		s.bundles[fmt.Sprintf("token%d", i)] = &Bundle{
			Model:           "gpt-test",
			RemainingTokens: 1000,
			CreatedAt:       base.Add(time.Duration(i) * time.Second),
		}
	}

	// token4 is the newest and booking it pushes the count to five, over
	// the cap of three, evicting the two oldest un-paid bundles.
	s.bundles["token4"] = &Bundle{
		Model:           "gpt-test",
		RemainingTokens: 1000,
		CreatedAt:       base.Add(4 * time.Second),
	}
	require.Equal(t, 2, s.evictOldestUnauthorizedLocked())

	require.Len(t, s.bundles, 3)
	_, ok := s.Get("token0")
	require.False(t, ok)
	_, ok = s.Get("token1")
	require.False(t, ok)
	_, ok = s.Get("token2")
	require.True(t, ok)
	_, ok = s.Get("token4")
	require.True(t, ok)

	// An authorized bundle is never a candidate for eviction, even when it
	// is the oldest. Mark the oldest survivor authorized and age it, then
	// fill up with fresh un-paid bundles.
	s.bundles["token2"].Authorized = true
	s.bundles["token2"].CreatedAt = base.Add(-time.Hour)

	for i := 5; i < 9; i++ {
		s.bundles[fmt.Sprintf("token%d", i)] = &Bundle{
			Model:           "gpt-test",
			RemainingTokens: 1000,
			CreatedAt:       base.Add(time.Duration(i) * time.Second),
		}
	}
	s.evictOldestUnauthorizedLocked()

	// token2 is authorized, so it survives despite being the oldest.
	_, ok = s.Get("token2")
	require.True(t, ok)

	// Booking through the public path also enforces the cap.
	for i := 9; i < 12; i++ {
		_, err := s.Book(
			fmt.Sprintf("live%d", i), "gpt-test", 1000, 1500,
		)
		require.NoError(t, err)
	}

	// The authorized token2 plus at most maxUnauthorized un-paid bundles
	// remain.
	var unauthorized int
	for _, b := range s.bundles {
		if !b.Authorized {
			unauthorized++
		}
	}
	require.LessOrEqual(t, unauthorized, 3)
}

// TestStoreEvictionAgeFloor verifies that never-authorized bundles younger
// than the eviction age floor are immune to count-based eviction, so a
// mint-spam burst cannot push out a just-paid bundle before its first
// authorized request.
func TestStoreEvictionAgeFloor(t *testing.T) {
	t.Parallel()

	s, err := NewJSONStore(JSONStoreConfig{
		MaxUnauthorized: 2,
		MinEvictionAge:  10 * time.Minute,
	})
	require.NoError(t, err)

	// Four fresh un-paid bundles exceed the cap, but all are younger
	// than the floor, so none is evicted.
	for i := 0; i < 4; i++ {
		_, err := s.Book(
			fmt.Sprintf("fresh%d", i), "gpt-test", 1000, 1500,
		)
		require.NoError(t, err)
	}
	require.Len(t, s.bundles, 4)

	// Age two of them past the floor. The next booking finds an excess
	// of three over the cap, but only the two aged bundles are
	// candidates, so exactly those are evicted.
	old := time.Now().Add(-time.Hour)
	s.bundles["fresh0"].CreatedAt = old
	s.bundles["fresh1"].CreatedAt = old.Add(time.Second)

	_, err = s.Book("fresh4", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	_, ok := s.Get("fresh0")
	require.False(t, ok)
	_, ok = s.Get("fresh1")
	require.False(t, ok)
	_, ok = s.Get("fresh2")
	require.True(t, ok)
	_, ok = s.Get("fresh4")
	require.True(t, ok)
}

// TestStoreReservation verifies that the per-request reservation bounds how far
// concurrent authorizations can overdraw a near-empty bundle.
func TestStoreReservation(t *testing.T) {
	t.Parallel()

	s, err := newStore("")
	require.NoError(t, err)

	_, err = s.Book("token", "gpt-test", 100, 1500)
	require.NoError(t, err)

	// First authorization sees the full balance and reserves 100.
	auth, found, err := s.Authorize("token", 100)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, auth.Admitted)
	require.EqualValues(t, 100, auth.Available)

	// The bundle now has 100 tokens all reserved, so a second concurrent
	// authorization sees zero available and is denied.
	auth, found, err = s.Authorize("token", 100)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, auth.Admitted)
	require.EqualValues(t, 0, auth.Available)

	// Reporting the first request releases its reservation and debits the
	// actual usage, freeing the balance again.
	after, found, err := s.Debit("token", 40, 100)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 60, after.RemainingTokens)
	require.EqualValues(t, 0, after.Reserved)

	// With the reservation released, a fresh authorization sees the
	// remaining balance. Sixty tokens can't cover 100, but a lone
	// request is admitted.
	auth, _, err = s.Authorize("token", 100)
	require.NoError(t, err)
	require.True(t, auth.Admitted)
	require.EqualValues(t, 60, auth.Available)
}

// TestStoreReservationMustCoverEstimate checks that with another request in
// flight, only a covered estimate is admitted, and a denial reserves nothing.
func TestStoreReservationMustCoverEstimate(t *testing.T) {
	t.Parallel()

	s, err := newStore("")
	require.NoError(t, err)

	_, err = s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	// 600 of 1000 reserved, 400 left.
	auth, _, err := s.Authorize("token", 600)
	require.NoError(t, err)
	require.True(t, auth.Admitted)

	// 401 does not fit in the 400 left.
	auth, _, err = s.Authorize("token", 401)
	require.NoError(t, err)
	require.False(t, auth.Admitted)
	require.EqualValues(t, 400, auth.Available)

	b, ok := s.Get("token")
	require.True(t, ok)
	require.EqualValues(t, 600, b.Reserved)

	// Exactly 400 fits.
	auth, _, err = s.Authorize("token", 400)
	require.NoError(t, err)
	require.True(t, auth.Admitted)

	b, _ = s.Get("token")
	require.EqualValues(t, 1000, b.Reserved)
}

// TestAdmitReservation pins the admission rule every Store implementation
// shares.
func TestAdmitReservation(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                          string
		remaining, reserved, estimate int64
		want                          bool
	}{{
		name:      "covered",
		remaining: 1000, reserved: 0, estimate: 1000,
		want: true,
	}, {
		name:      "covered alongside in-flight",
		remaining: 1000, reserved: 500, estimate: 500,
		want: true,
	}, {
		name:      "uncovered alongside in-flight",
		remaining: 1000, reserved: 500, estimate: 501,
		want: false,
	}, {
		name:      "lone request on a short balance",
		remaining: 10, reserved: 0, estimate: 5000,
		want: true,
	}, {
		name:      "exhausted",
		remaining: 0, reserved: 0, estimate: 1,
		want: false,
	}, {
		name:      "fully reserved",
		remaining: 100, reserved: 100, estimate: 1,
		want: false,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, AdmitReservation(
				tc.remaining, tc.reserved, tc.estimate,
			))
		})
	}
}

// newClockedStore returns a store with the given reservation TTL and a clock
// the test controls.
func newClockedStore(t *testing.T, ttl time.Duration) (*JSONStore,
	*time.Time) {

	t.Helper()

	s, err := NewJSONStore(JSONStoreConfig{ReservationTTL: ttl})
	require.NoError(t, err)

	clock := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }

	return s, &clock
}

// TestStoreReservationExpiry checks that a leaked reservation expires on its own
// age despite traffic, and younger ones stay.
func TestStoreReservationExpiry(t *testing.T) {
	t.Parallel()

	const ttl = 30 * time.Minute
	s, clock := newClockedStore(t, ttl)

	_, err := s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	// A request reserves 400 and its report never arrives.
	_, _, err = s.Authorize("token", 400)
	require.NoError(t, err)

	// Short requests keep coming, and one long one stays in flight.
	for i := 0; i < 2; i++ {
		*clock = clock.Add(10 * time.Minute)
		_, _, err = s.Authorize("token", 100)
		require.NoError(t, err)
		_, _, err = s.Debit("token", 0, 100)
		require.NoError(t, err)
	}
	_, _, err = s.Authorize("token", 200)
	require.NoError(t, err)

	// Just inside the TTL the leak still holds its share.
	*clock = clock.Add(10*time.Minute - time.Second)
	auth, _, err := s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 1000-400-200, auth.Available)

	// At the TTL the leak goes; the live reservation stays.
	*clock = clock.Add(time.Second)
	auth, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 1000-200, auth.Available)

	b, ok := s.Get("token")
	require.True(t, ok)
	require.EqualValues(t, 200, b.Reserved)
}

// TestStoreLateReleaseChangesNothing checks that a report arriving after its
// reservation expired releases nothing.
func TestStoreLateReleaseChangesNothing(t *testing.T) {
	t.Parallel()

	const ttl = 30 * time.Minute
	s, clock := newClockedStore(t, ttl)

	_, err := s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	// A slow request reserves 300 and outlives the TTL.
	_, _, err = s.Authorize("token", 300)
	require.NoError(t, err)

	*clock = clock.Add(ttl)
	_, _, err = s.Authorize("token", 250)
	require.NoError(t, err)
	_, _, err = s.Authorize("token", 250)
	require.NoError(t, err)

	// Its late report debits but releases nothing.
	after, _, err := s.Debit("token", 300, 300)
	require.NoError(t, err)
	require.EqualValues(t, 700, after.RemainingTokens)
	require.EqualValues(t, 500, after.Reserved)

	// A duplicate release of a live estimate releases one, not both.
	after, _, err = s.Debit("token", 0, 250)
	require.NoError(t, err)
	require.EqualValues(t, 250, after.Reserved)
	after, _, err = s.Debit("token", 0, 250)
	require.NoError(t, err)
	require.EqualValues(t, 0, after.Reserved)
	after, _, err = s.Debit("token", 0, 250)
	require.NoError(t, err)
	require.EqualValues(t, 0, after.Reserved)
}

// TestStoreEqualEstimateReleasesOldest checks that a release matching several
// reservations of the same size releases the oldest.
func TestStoreEqualEstimateReleasesOldest(t *testing.T) {
	t.Parallel()

	const ttl = 30 * time.Minute
	s, clock := newClockedStore(t, ttl)

	_, err := s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	_, _, err = s.Authorize("token", 100)
	require.NoError(t, err)

	*clock = clock.Add(20 * time.Minute)
	_, _, err = s.Authorize("token", 100)
	require.NoError(t, err)

	// One of the two reports, releasing the older entry.
	_, _, err = s.Debit("token", 0, 100)
	require.NoError(t, err)

	// The younger survivor outlives the older one's expiry.
	*clock = clock.Add(10 * time.Minute)
	auth, _, err := s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 900, auth.Available)

	*clock = clock.Add(20 * time.Minute)
	auth, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	require.EqualValues(t, 1000, auth.Available)
}

// TestStoreExpireStaleSweepsReservations checks that the janitor drops expired
// reservations on an idle bundle.
func TestStoreExpireStaleSweepsReservations(t *testing.T) {
	t.Parallel()

	const ttl = 30 * time.Minute
	s, clock := newClockedStore(t, ttl)

	_, err := s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	_, _, err = s.Authorize("token", 400)
	require.NoError(t, err)

	*clock = clock.Add(ttl)
	require.Zero(t, s.ExpireStale(time.Hour))

	b, ok := s.Get("token")
	require.True(t, ok)
	require.Zero(t, b.Reserved)
}

// TestStoreReservationExpiryDisabled checks that a non-positive TTL keeps
// reservations until released.
func TestStoreReservationExpiryDisabled(t *testing.T) {
	t.Parallel()

	s, clock := newClockedStore(t, 0)

	_, err := s.Book("token", "gpt-test", 100, 1500)
	require.NoError(t, err)
	_, _, err = s.Authorize("token", 100)
	require.NoError(t, err)

	*clock = clock.Add(24 * time.Hour)
	require.Zero(t, s.ExpireStale(time.Hour))

	auth, _, err := s.Authorize("token", 100)
	require.NoError(t, err)
	require.EqualValues(t, 0, auth.Available)
}

// TestStoreCoalescedPersistence verifies that bookings do not rewrite the state
// file synchronously, that a debit flushes immediately, and that an explicit
// flush drains pending state.
func TestStoreCoalescedPersistence(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "state.json")
	s, err := newStore(statePath)
	require.NoError(t, err)

	// A booking only marks the store dirty; it does not write the file.
	_, err = s.Book("token", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	require.True(t, s.dirty)
	_, statErr := os.Stat(statePath)
	require.True(t, os.IsNotExist(statErr))

	// An explicit flush drains the pending state to disk and clears the
	// dirty flag.
	require.NoError(t, s.Flush())
	require.False(t, s.dirty)
	_, err = os.Stat(statePath)
	require.NoError(t, err)

	// A real debit flushes immediately, without waiting for a flush.
	_, _, err = s.Authorize("token", 0)
	require.NoError(t, err)
	_, _, err = s.Debit("token", 100, 0)
	require.NoError(t, err)
	require.False(t, s.dirty)

	reloaded, err := newStore(statePath)
	require.NoError(t, err)
	b, ok := reloaded.Get("token")
	require.True(t, ok)
	require.EqualValues(t, 900, b.RemainingTokens)
}

// TestStoreExpireStale verifies that only bundles that were never authorized
// and are older than the TTL are expired.
func TestStoreExpireStale(t *testing.T) {
	t.Parallel()

	s, err := newStore("")
	require.NoError(t, err)

	_, err = s.Book("stale", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	_, err = s.Book("fresh", "gpt-test", 1000, 1500)
	require.NoError(t, err)
	_, err = s.Book("used", "gpt-test", 1000, 1500)
	require.NoError(t, err)

	// Age two of the bundles beyond the TTL and mark one of them as
	// authorized.
	old := time.Now().Add(-25 * time.Hour)
	s.bundles["stale"].CreatedAt = old
	s.bundles["used"].CreatedAt = old

	_, _, err = s.Authorize("used", 0)
	require.NoError(t, err)

	// Only the stale, never-authorized bundle must be removed.
	require.Equal(t, 1, s.ExpireStale(24*time.Hour))

	_, ok := s.Get("stale")
	require.False(t, ok)
	_, ok = s.Get("fresh")
	require.True(t, ok)
	_, ok = s.Get("used")
	require.True(t, ok)
}

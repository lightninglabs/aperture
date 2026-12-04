package mint

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/l402"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"gopkg.in/macaroon.v2"
)

var (
	testService = l402.Service{
		Name: "lightning_loop",
		Tier: l402.BaseTier,
	}
)

// TestBasicL402 ensures that an L402 can only access the services it's
// authorized to.
func TestBasicL402(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	// Mint a basic L402 which is only able to access the given service.
	macaroon, _, err := mint.MintL402(ctx, testService)
	if err != nil {
		t.Fatalf("unable to mint L402: %v", err)
	}

	params := VerificationParams{
		Macaroon:      macaroon,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}
	if err := mint.VerifyL402(ctx, &params); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}

	// It should not be able to access an unknown service.
	unknownParams := params
	unknownParams.TargetService = "unknown"
	err = mint.VerifyL402(ctx, &unknownParams)
	if !strings.Contains(err.Error(), "not authorized") {
		t.Fatal("expected L402 to not be authorized")
	}

	// A wrong preimage is refused, and the error, which is logged, does
	// not repeat it.
	wrongParams := params
	wrongParams.Preimage = lntypes.Preimage{9, 9, 9}
	err = mint.VerifyL402(ctx, &wrongParams)
	require.ErrorContains(t, err, "invalid preimage")
	require.NotContains(t, err.Error(), wrongParams.Preimage.String())
}

// TestAdminL402 ensures that an admin L402 (one without a services caveat) is
// authorized to access any service.
func TestAdminL402(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	// Mint an admin L402 by not including any services.
	macaroon, _, err := mint.MintL402(ctx)
	if err != nil {
		t.Fatalf("unable to mint L402: %v", err)
	}

	// It should be able to access any service as it doesn't have a services
	// caveat.
	params := &VerificationParams{
		Macaroon:      macaroon,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}
	if err := mint.VerifyL402(ctx, params); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}
}

// TestRevokedL402 ensures that we can no longer verify a revoked L402.
func TestRevokedL402(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	// Mint an L402 and verify it.
	l402, _, err := mint.MintL402(ctx)
	if err != nil {
		t.Fatalf("unable to mint L402: %v", err)
	}
	params := &VerificationParams{
		Macaroon:      l402,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}
	if err := mint.VerifyL402(ctx, params); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}

	// Proceed to revoke it. We should no longer be able to verify it after.
	idHash := sha256.Sum256(l402.Id())
	if err := mint.cfg.Secrets.RevokeSecret(ctx, idHash); err != nil {
		t.Fatalf("unable to revoke L402: %v", err)
	}
	if err := mint.VerifyL402(ctx, params); err != ErrSecretNotFound {
		t.Fatalf("expected ErrSecretNotFound, got %v", err)
	}
}

// TestTamperedL402 ensures that an L402 that has been tampered with by
// modifying its signature results in its verification failing.
func TestTamperedL402(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	// Mint a new L402 and verify it is valid.
	mac, _, err := mint.MintL402(ctx, testService)
	if err != nil {
		t.Fatalf("unable to mint L402: %v", err)
	}
	params := VerificationParams{
		Macaroon:      mac,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}
	if err := mint.VerifyL402(ctx, &params); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}

	// Create a tampered L402 from the valid one. Flip the last byte of
	// the signature rather than overwriting it with a fixed value: the
	// signature is effectively random, so a fixed overwrite has a 1/256
	// chance of writing back the same byte it started with, making the
	// tamper a no-op and this test flaky. XOR guarantees the byte always
	// changes regardless of its original value.
	macBytes, err := mac.MarshalBinary()
	if err != nil {
		t.Fatalf("unable to serialize macaroon: %v", err)
	}
	macBytes[len(macBytes)-1] ^= 0xFF
	var tampered macaroon.Macaroon
	if err := tampered.UnmarshalBinary(macBytes); err != nil {
		t.Fatalf("unable to deserialize macaroon: %v", err)
	}

	// Attempting to verify the tampered L402 should fail.
	tamperedParams := params
	tamperedParams.Macaroon = &tampered
	err = mint.VerifyL402(ctx, &tamperedParams)
	if !strings.Contains(err.Error(), "signature mismatch") {
		t.Fatal("expected tampered L402 to be invalid")
	}
}

// TestDemotedServicesL402 ensures that an L402 which originally was authorized
// to access a service, but was then demoted to no longer be the case, is no
// longer authorized.
func TestDemotedServicesL402(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	unauthorizedService := testService
	unauthorizedService.Name = "unauthorized"

	// Mint an L402 that is able to access two services, one of which will
	// be denied later on.
	mac, _, err := mint.MintL402(ctx, testService, unauthorizedService)
	if err != nil {
		t.Fatalf("unable to mint L402: %v", err)
	}

	// It should be able to access both services.
	authorizedParams := VerificationParams{
		Macaroon:      mac,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}
	if err := mint.VerifyL402(ctx, &authorizedParams); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}
	unauthorizedParams := VerificationParams{
		Macaroon:      mac,
		Preimage:      testPreimage,
		TargetService: unauthorizedService.Name,
	}
	if err := mint.VerifyL402(ctx, &unauthorizedParams); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}

	// Demote the second service by including an additional services caveat
	// that only includes the first service.
	services, err := l402.NewServicesCaveat(testService)
	if err != nil {
		t.Fatalf("unable to create services caveat: %v", err)
	}
	err = l402.AddFirstPartyCaveats(mac, services)
	if err != nil {
		t.Fatalf("unable to demote L402: %v", err)
	}

	// It should now only be able to access the first, but not the second.
	if err := mint.VerifyL402(ctx, &authorizedParams); err != nil {
		t.Fatalf("unable to verify L402: %v", err)
	}
	err = mint.VerifyL402(ctx, &unauthorizedParams)
	if !strings.Contains(err.Error(), "not authorized") {
		t.Fatal("expected macaroon to be invalid")
	}
}

// TestExpiredServicesL402 asserts the behavior of the Timeout caveat.
func TestExpiredServicesL402(t *testing.T) {
	t.Parallel()

	initialTime := int64(1000)
	mockTime := newMockTime(initialTime)

	ctx := context.Background()
	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            mockTime.now,
	})

	// Mint a new l402 for accessing a test service.
	mac, _, err := mint.MintL402(ctx, testService)
	require.NoError(t, err)

	authorizedParams := VerificationParams{
		Macaroon:      mac,
		Preimage:      testPreimage,
		TargetService: testService.Name,
	}

	// It should be able to access the service if no timeout caveat added.
	require.NoError(t, mint.VerifyL402(ctx, &authorizedParams))

	// Add a timeout caveat that expires in the future.
	timeout := l402.NewTimeoutCaveat(testService.Name, 1000, mockTime.now)
	require.NoError(t, l402.AddFirstPartyCaveats(mac, timeout))

	// Make sure that the L402 is still valid after timeout is added since
	// the timeout has not yet been reached.
	require.NoError(t, mint.VerifyL402(ctx, &authorizedParams))

	// Force time to pass such that the L402 should no longer be valid.
	mockTime.setTime(initialTime + 1001)

	// Assert that the L402 is no longer valid due to the timeout being
	// reached.
	err = mint.VerifyL402(ctx, &authorizedParams)
	require.Contains(t, err.Error(), "not authorized")
}

func TestMintL402IgnoresTransactionStoreErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	txStore := &mockTransactionStore{
		err: errors.New("transaction store unavailable"),
	}
	mint := New(&Config{
		Secrets:          newMockSecretStore(),
		Challenger:       newMockChallenger(),
		ServiceLimiter:   newMockServiceLimiter(),
		Now:              time.Now,
		TransactionStore: txStore,
	})

	mac, _, err := mint.MintL402(ctx, testService)
	require.NoError(t, err)
	require.NotNil(t, mac)
	require.True(t, txStore.called)
}

// TestMintL402RejectsSeparatorNames ensures that no L402 is minted for a name
// the services caveat cannot represent, and that its secret is not kept.
func TestMintL402RejectsSeparatorNames(t *testing.T) {
	t.Parallel()

	secrets := newMockSecretStore()
	mint := New(&Config{
		Secrets:        secrets,
		Challenger:     newMockChallenger(),
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	// A dynamic-price resource name ends in the client's request path.
	// This one would otherwise grant access to the service "other" too.
	service := l402.Service{
		Name:  "svc/x:0,other",
		Tier:  l402.BaseTier,
		Price: 1,
	}
	_, _, err := mint.MintL402(context.Background(), service)
	require.ErrorIs(t, err, l402.ErrInvalidService)
	require.Empty(t, secrets.secrets)
}

type mockTime struct {
	time time.Time
}

func newMockTime(initialTime int64) *mockTime {
	return &mockTime{
		time: time.Unix(initialTime, 0),
	}
}

func (mt *mockTime) now() time.Time {
	return mt.time
}

func (mt *mockTime) setTime(timestamp int64) {
	mt.time = time.Unix(timestamp, 0)
}

// hangingChallenger is a challenger that does not answer until the call's
// context ends.
type hangingChallenger struct {
	mockChallenger

	quit chan struct{}
}

func (h *hangingChallenger) NewChallenge(ctx context.Context,
	_ int64) (string, lntypes.Hash, error) {

	select {
	case <-ctx.Done():
		return "", lntypes.ZeroHash, ctx.Err()

	// Only the test's cleanup gets here, so a call that was never given
	// a deadline does not outlive the test.
	case <-h.quit:
		return "", lntypes.ZeroHash, errors.New("test done")
	}
}

// TestMintL402ChallengeHasDeadline checks that the invoice for an L402 is
// requested with the context the mint is given, so it ends with it.
func TestMintL402ChallengeHasDeadline(t *testing.T) {
	t.Parallel()

	challenger := &hangingChallenger{quit: make(chan struct{})}
	t.Cleanup(func() { close(challenger.quit) })

	mint := New(&Config{
		Secrets:        newMockSecretStore(),
		Challenger:     challenger,
		ServiceLimiter: newMockServiceLimiter(),
		Now:            time.Now,
	})

	ctx, cancel := context.WithTimeout(
		context.Background(), 100*time.Millisecond,
	)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := mint.MintL402(ctx, testService)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("the mint waited for the invoice past its deadline")
	}
}

// ctxSecretStore is a secret store that, like a database, fails a call whose
// context is done.
type ctxSecretStore struct {
	*mockSecretStore
}

func (s *ctxSecretStore) RevokeSecret(ctx context.Context,
	id [sha256.Size]byte) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	return s.mockSecretStore.RevokeSecret(ctx, id)
}

// cancellingLimiter is a service limiter that ends the mint's context while
// it looks up the capabilities, then returns err.
type cancellingLimiter struct {
	*mockServiceLimiter

	cancel context.CancelFunc
	err    error
}

func (l *cancellingLimiter) ServiceCapabilities(ctx context.Context,
	services ...l402.Service) ([]l402.Caveat, error) {

	l.cancel()

	return nil, l.err
}

// ctxTransactionStore is a transaction store that, like a database, fails a
// call whose context is done.
type ctxTransactionStore struct {
	recorded int
}

func (s *ctxTransactionStore) RecordTransaction(ctx context.Context, _,
	_ []byte, _ string, _ int64, _ []byte) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	s.recorded++

	return nil
}

// TestMintL402CleanupAfterContextEnds checks that the writes a mint makes once
// its context may have ended still happen: a failed mint revokes its secret,
// and a minted L402 is recorded.
func TestMintL402CleanupAfterContextEnds(t *testing.T) {
	t.Parallel()

	newMint := func(limiterErr error) (*Mint, *ctxSecretStore,
		*ctxTransactionStore, context.Context) {

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		secrets := &ctxSecretStore{newMockSecretStore()}
		transactions := &ctxTransactionStore{}
		mint := New(&Config{
			Secrets:    secrets,
			Challenger: newMockChallenger(),
			ServiceLimiter: &cancellingLimiter{
				mockServiceLimiter: newMockServiceLimiter(),
				cancel:             cancel,
				err:                limiterErr,
			},
			TransactionStore: transactions,
			Now:              time.Now,
		})

		return mint, secrets, transactions, ctx
	}

	// The context ends and the caveat lookup fails, so the mint fails and
	// revokes the secret it stored.
	mint, secrets, transactions, ctx := newMint(context.Canceled)
	_, _, err := mint.MintL402(ctx, testService)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, secrets.secrets)
	require.Zero(t, transactions.recorded)

	// The context ends but the lookup succeeds, so the L402 is minted and
	// recorded.
	mint, secrets, transactions, ctx = newMint(nil)
	_, _, err = mint.MintL402(ctx, testService)
	require.NoError(t, err)
	require.Len(t, secrets.secrets, 1)
	require.Equal(t, 1, transactions.recorded)
}

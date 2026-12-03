package aperture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/challenger"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// The transaction states the tests expect.
const (
	txnPending = "pending"
	txnSettled = "settled"
)

// countingListedClient is a listedClient that counts the calls reading its
// invoices.
type countingListedClient struct {
	*listedClient

	reads atomic.Int32
}

func (c *countingListedClient) ListInvoices(ctx context.Context,
	r *lnrpc.ListInvoiceRequest, opts ...grpc.CallOption) (
	*lnrpc.ListInvoiceResponse, error) {

	c.reads.Add(1)

	return c.listedClient.ListInvoices(ctx, r, opts...)
}

func (c *countingListedClient) SubscribeInvoices(ctx context.Context,
	r *lnrpc.InvoiceSubscription, opts ...grpc.CallOption) (
	lnrpc.Lightning_SubscribeInvoicesClient, error) {

	c.reads.Add(1)

	return c.listedClient.SubscribeInvoices(ctx, r, opts...)
}

// TestSkipInvoiceTrackingSettlesOnUse wires the real transaction store into a
// challenger with the options aperture builds for admin.skipinvoicetracking,
// and checks
// that lnd's invoices are never read, so an invoice lnd lists as settled leaves
// its transaction pending, and that using the paid credential settles it.
func TestSkipInvoiceTrackingSettlesOnUse(t *testing.T) {
	t.Parallel()

	db := aperturedb.NewTestDB(t)
	store := aperturedb.NewL402TransactionsStore(
		aperturedb.NewTransactionExecutor(
			db.BaseDB, func(tx *sql.Tx) aperturedb.L402TransactionsDB {
				return db.WithTx(tx)
			},
		),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	paid := sha256.Sum256([]byte("paid"))
	tokenID := sha256.Sum256([]byte("token"))
	require.NoError(t, store.RecordTransaction(
		ctx, tokenID[:], paid[:], "svc", 100, nil,
	))

	client := &countingListedClient{listedClient: &listedClient{
		invoices: []*lnrpc.Invoice{{
			RHash:       paid[:],
			State:       lnrpc.Invoice_SETTLED,
			AddIndex:    1,
			SettleIndex: 1,
		}},
	}}

	cfg := NewConfig()
	cfg.Admin = &AdminConfig{Enabled: true, SkipInvoiceTracking: true}
	opts := challengerOptions(cfg, store)
	c, err := challenger.NewLndChallenger(
		client, 100, func(int64) (*lnrpc.Invoice, error) {
			return &lnrpc.Invoice{Value: 100}, nil
		}, context.Background, make(chan error), false, opts...,
	)
	require.NoError(t, err)
	defer c.Stop()

	state := func() string {
		txns, err := store.ListTransactions(ctx, 10, 0)
		require.NoError(t, err)
		require.Len(t, txns, 1)

		return txns[0].State
	}

	// Without tracking, nothing reads lnd, so the payment lnd knows
	// about is not recorded.
	time.Sleep(200 * time.Millisecond)
	require.Zero(t, client.reads.Load())
	require.Equal(t, txnPending, state())

	// The paid credential is verified when it is used.
	require.NoError(t, c.VerifyInvoiceStatus(
		lntypes.Hash(paid), lnrpc.Invoice_SETTLED, time.Second,
	))
	require.Eventually(t, func() bool {
		return state() == txnSettled
	}, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, client.reads.Load())
}

// TestSkipInvoiceTrackingKeepsDefault checks that without the option, the
// options aperture builds for the admin API still track lnd's invoices, so the
// invoice lnd lists as settled is recorded without the credential being used.
func TestSkipInvoiceTrackingKeepsDefault(t *testing.T) {
	t.Parallel()

	db := aperturedb.NewTestDB(t)
	store := aperturedb.NewL402TransactionsStore(
		aperturedb.NewTransactionExecutor(
			db.BaseDB, func(tx *sql.Tx) aperturedb.L402TransactionsDB {
				return db.WithTx(tx)
			},
		),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	paid := sha256.Sum256([]byte("paid"))
	tokenID := sha256.Sum256([]byte("token"))
	require.NoError(t, store.RecordTransaction(
		ctx, tokenID[:], paid[:], "svc", 100, nil,
	))

	client := &countingListedClient{listedClient: &listedClient{
		invoices: []*lnrpc.Invoice{{
			RHash:       paid[:],
			State:       lnrpc.Invoice_SETTLED,
			AddIndex:    1,
			SettleIndex: 1,
		}},
	}}

	cfg := NewConfig()
	cfg.Admin = &AdminConfig{Enabled: true}
	c, err := challenger.NewLndChallenger(
		client, 100, func(int64) (*lnrpc.Invoice, error) {
			return &lnrpc.Invoice{Value: 100}, nil
		}, context.Background, make(chan error), false,
		challengerOptions(cfg, store)...,
	)
	require.NoError(t, err)
	defer c.Stop()

	require.Eventually(t, func() bool {
		txns, err := store.ListTransactions(ctx, 10, 0)
		require.NoError(t, err)

		return len(txns) == 1 && txns[0].State == txnSettled
	}, 5*time.Second, 10*time.Millisecond)
	require.NotZero(t, client.reads.Load())
}

// TestSkipInvoiceTrackingConfig checks that admin.skipinvoicetracking is
// refused with strictverify, which needs invoice tracking, while the admin API
// it applies to is enabled.
func TestSkipInvoiceTrackingConfig(t *testing.T) {
	validate := func(admin, strict bool) error {
		cfg := NewConfig()
		cfg.ListenAddr = "localhost:0"
		cfg.Authenticator.Disable = true
		cfg.StrictVerify = strict
		cfg.Admin = &AdminConfig{
			Enabled:             admin,
			SkipInvoiceTracking: true,
		}

		return cfg.validate()
	}

	require.NoError(t, validate(true, false))
	require.ErrorContains(t, validate(true, true), "strictverify")

	// Without the admin API the option has no effect.
	require.NoError(t, validate(false, true))

	// Nor are there challenger options: invoices are only tracked for
	// the admin API.
	cfg := NewConfig()
	cfg.Admin = &AdminConfig{SkipInvoiceTracking: true}
	require.Empty(t, challengerOptions(cfg, nil))
}

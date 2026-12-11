package aperture

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/challenger"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// untrackedClient mints invoices but cannot track them, like the Wavelength
// client.
type untrackedClient struct{}

var _ challenger.InvoiceClient = (*untrackedClient)(nil)
var _ challenger.InvoiceTracker = (*untrackedClient)(nil)

func (untrackedClient) TracksInvoices() bool { return false }

func (untrackedClient) ListInvoices(context.Context,
	*lnrpc.ListInvoiceRequest, ...grpc.CallOption) (
	*lnrpc.ListInvoiceResponse, error) {

	return nil, fmt.Errorf("unsupported")
}

func (untrackedClient) SubscribeInvoices(context.Context,
	*lnrpc.InvoiceSubscription, ...grpc.CallOption) (
	lnrpc.Lightning_SubscribeInvoicesClient, error) {

	return nil, fmt.Errorf("unsupported")
}

func (untrackedClient) AddInvoice(context.Context, *lnrpc.Invoice,
	...grpc.CallOption) (*lnrpc.AddInvoiceResponse, error) {

	return nil, fmt.Errorf("unsupported")
}

// TestWavelengthPaidCredentialSettlesTransaction wires the real transaction
// store into the challenger the way the Wavelength authenticator branch does,
// and checks that verifying a paid credential settles exactly its row while
// an unpaid challenge, minted at the same time, stays pending.
func TestWavelengthPaidCredentialSettlesTransaction(t *testing.T) {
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

	paidHash := sha256.Sum256([]byte("paid"))
	unpaidHash := sha256.Sum256([]byte("unpaid"))
	for i, h := range [][32]byte{paidHash, unpaidHash} {
		tokenID := sha256.Sum256([]byte{byte(i)})
		require.NoError(t, store.RecordTransaction(
			ctx, tokenID[:], h[:], "svc", 100, nil,
		))
	}

	c, err := challenger.NewLndChallenger(
		untrackedClient{}, 10, func(int64) (*lnrpc.Invoice, error) {
			return &lnrpc.Invoice{Value: 100}, nil
		}, context.Background, make(chan error), false,
		buildChallengerOpts(store)...,
	)
	require.NoError(t, err)

	// Verifying twice must be harmless.
	for i := 0; i < 2; i++ {
		require.NoError(t, c.VerifyInvoiceStatus(
			lntypes.Hash(paidHash), lnrpc.Invoice_SETTLED,
			time.Second,
		))
	}

	state := func(h [32]byte) string {
		txns, err := store.ListTransactions(ctx, 10, 0)
		require.NoError(t, err)
		for _, txn := range txns {
			if string(txn.PaymentHash) == string(h[:]) {
				return txn.State
			}
		}
		t.Fatalf("transaction not found")

		return ""
	}

	// The write happens on the challenger's settlement worker.
	require.Eventually(t, func() bool {
		return state(paidHash) == "settled"
	}, 5*time.Second, 10*time.Millisecond)
	c.Stop()

	require.Equal(t, "pending", state(unpaidHash))
}

// listedClient is an lnd client with a fixed list of invoices and a
// subscription that delivers nothing.
type listedClient struct {
	invoices []*lnrpc.Invoice
}

var _ challenger.InvoiceClient = (*listedClient)(nil)

func (c *listedClient) ListInvoices(_ context.Context,
	r *lnrpc.ListInvoiceRequest, _ ...grpc.CallOption) (
	*lnrpc.ListInvoiceResponse, error) {

	// All invoices fit on the newest page.
	if r.IndexOffset != 0 {
		return &lnrpc.ListInvoiceResponse{}, nil
	}

	return &lnrpc.ListInvoiceResponse{
		Invoices:         c.invoices,
		FirstIndexOffset: 1,
		LastIndexOffset:  uint64(len(c.invoices)),
	}, nil
}

func (c *listedClient) SubscribeInvoices(ctx context.Context,
	_ *lnrpc.InvoiceSubscription, _ ...grpc.CallOption) (
	lnrpc.Lightning_SubscribeInvoicesClient, error) {

	return &idleStream{ctx: ctx}, nil
}

func (c *listedClient) AddInvoice(context.Context, *lnrpc.Invoice,
	...grpc.CallOption) (*lnrpc.AddInvoiceResponse, error) {

	return nil, fmt.Errorf("unsupported")
}

// idleStream is an invoice subscription that delivers nothing until its
// context is canceled.
type idleStream struct {
	lnrpc.Lightning_SubscribeInvoicesClient

	ctx context.Context
}

func (s *idleStream) Recv() (*lnrpc.Invoice, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

// TestStartupSettlesOnlyPendingTransactions wires the real transaction store
// into a challenger that tracks lnd's invoices, and checks that of the
// invoices lnd lists as settled when aperture starts, only those with a
// pending transaction are handed to the settlement callback.
func TestStartupSettlesOnlyPendingTransactions(t *testing.T) {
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

	// One payment was recorded as settled before the restart, one was
	// paid while aperture was down, and one invoice is not aperture's.
	recorded := sha256.Sum256([]byte("recorded"))
	paidWhileDown := sha256.Sum256([]byte("paid while down"))
	foreign := sha256.Sum256([]byte("foreign"))
	for i, h := range [][32]byte{recorded, paidWhileDown} {
		tokenID := sha256.Sum256([]byte{byte(i)})
		require.NoError(t, store.RecordTransaction(
			ctx, tokenID[:], h[:], "svc", 100, nil,
		))
	}
	require.NoError(t, store.SettleTransaction(ctx, recorded[:]))

	pending, err := pendingPaymentHashes(ctx, store, []lntypes.Hash{
		recorded, paidWhileDown, foreign,
	})
	require.NoError(t, err)
	require.Equal(t, []lntypes.Hash{paidWhileDown}, pending)

	hashes := [][32]byte{recorded, paidWhileDown, foreign}
	invoices := make([]*lnrpc.Invoice, 0, len(hashes))
	for i, h := range hashes {
		invoices = append(invoices, &lnrpc.Invoice{
			RHash:       h[:],
			State:       lnrpc.Invoice_SETTLED,
			AddIndex:    uint64(i + 1),
			SettleIndex: uint64(i + 1),
		})
	}

	// Count the settlement callbacks through a second callback option,
	// which replaces the store's, after the store's filter.
	var calls []lntypes.Hash
	var callsMu sync.Mutex
	opts := append(
		buildChallengerOpts(store),
		challenger.WithSettlementCallback(
			func(hash lntypes.Hash) error {
				callsMu.Lock()
				defer callsMu.Unlock()
				calls = append(calls, hash)

				return nil
			},
		),
	)

	c, err := challenger.NewLndChallenger(
		&listedClient{invoices: invoices}, 100,
		func(int64) (*lnrpc.Invoice, error) {
			return &lnrpc.Invoice{Value: 100}, nil
		}, context.Background, make(chan error), false, opts...,
	)
	require.NoError(t, err)
	defer c.Stop()

	require.Eventually(t, func() bool {
		callsMu.Lock()
		defer callsMu.Unlock()

		return len(calls) == 1
	}, 5*time.Second, 10*time.Millisecond)

	// Nothing else follows.
	time.Sleep(100 * time.Millisecond)
	callsMu.Lock()
	defer callsMu.Unlock()
	require.Equal(t, []lntypes.Hash{paidWhileDown}, calls)
}

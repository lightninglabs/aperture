package challenger

import (
	"context"
	"encoding/binary"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// errLndDown is what the fake lnd returns while it is made to fail.
var errLndDown = errors.New("lnd is down")

// fakeLndStream is an invoice subscription of fakeLnd.
type fakeLndStream struct {
	lnrpc.Lightning_SubscribeInvoicesClient

	ctx context.Context

	// events holds the invoices to deliver. It is buffered so that the
	// fake never blocks on a subscription nobody reads.
	events chan *lnrpc.Invoice

	// broken is closed when the fake cuts the subscription.
	broken chan struct{}
}

func (s *fakeLndStream) Recv() (*lnrpc.Invoice, error) {
	// Deliver what is there before reporting a cut, as a real stream
	// would.
	select {
	case invoice := <-s.events:
		return invoice, nil
	default:
	}

	select {
	case invoice := <-s.events:
		return invoice, nil

	case <-s.broken:
		return nil, errLndDown

	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// fakeLnd is an invoice client that follows lnd's rules for invoice
// subscriptions: a subscription first replays the invoices added after the
// requested add index, in their current state, then the invoices settled
// after the requested settle index, and then delivers new events. It replays
// nothing for an index of zero. The settled invoices are replayed in the
// order they were settled, as lnd's key-value store does, or in the order
// they were added, as its SQL store does.
type fakeLnd struct {
	InvoiceClient

	mu sync.Mutex

	// invoices holds all invoices, ordered by add index.
	invoices []*lnrpc.Invoice

	// settleIndex is the last settle index handed out.
	settleIndex uint64

	// stream is the subscription that is currently open, if any.
	stream *fakeLndStream

	// streams holds every subscription that was handed out.
	streams []*fakeLndStream

	// subscriptions holds the request of every subscription made.
	subscriptions []*lnrpc.InvoiceSubscription

	// calls records the order of the list and subscribe calls.
	calls []string

	// listSizes records the page size asked for by each list call.
	listSizes []uint64

	// listFails makes ListInvoices fail.
	listFails bool

	// laterPagesFail makes ListInvoices fail for every page but the first
	// of a list.
	laterPagesFail bool

	// listFailsWhileSubscribed makes ListInvoices fail while a
	// subscription is open.
	listFailsWhileSubscribed bool

	// backlogByID makes a subscription replay settled invoices in the
	// order they were added, as lnd's SQL store does, and not in the
	// order they were settled.
	backlogByID bool

	// cutBacklogAfter, if not zero, makes the next subscription with a
	// backlog fail after that many replayed invoices.
	cutBacklogAfter int

	// settleOrderAfterCut makes the subscriptions after the one cut by
	// cutBacklogAfter replay in the order the invoices were settled.
	settleOrderAfterCut bool

	// cutAfterBacklog makes every subscription with a backlog fail after
	// replaying it.
	cutAfterBacklog bool

	// listBlocks makes ListInvoices block until its context is canceled.
	listBlocks bool

	// subscribeFails makes SubscribeInvoices fail.
	subscribeFails bool

	// recvFails makes every new subscription fail on its first read.
	recvFails bool

	// addThenFails makes every new subscription deliver one added invoice
	// and then fail.
	addThenFails bool

	// onList, if set, is called with the lock held each time a page is
	// listed, before the page is read.
	onList func()
}

func (f *fakeLnd) ListInvoices(ctx context.Context,
	r *lnrpc.ListInvoiceRequest,
	_ ...grpc.CallOption) (*lnrpc.ListInvoiceResponse, error) {

	f.mu.Lock()
	f.calls = append(f.calls, "list")
	f.listSizes = append(f.listSizes, r.NumMaxInvoices)
	blocks := f.listBlocks
	f.mu.Unlock()

	if blocks {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listFails || (f.laterPagesFail && r.IndexOffset != 0) ||
		(f.listFailsWhileSubscribed && f.numOpenLocked() > 0) {

		return nil, errLndDown
	}

	if f.onList != nil {
		f.onList()
	}

	// Like lnd, return the page that ends before the index offset, or
	// the newest page for an offset of zero, with its invoices in the
	// order they were added.
	if !r.Reversed {
		return nil, errors.New("fake lnd only lists newest first")
	}

	end := uint64(len(f.invoices))
	if r.IndexOffset != 0 {
		end = min(r.IndexOffset-1, end)
	}
	if end == 0 {
		return &lnrpc.ListInvoiceResponse{}, nil
	}

	start := uint64(0)
	if end > r.NumMaxInvoices {
		start = end - r.NumMaxInvoices
	}

	resp := &lnrpc.ListInvoiceResponse{
		FirstIndexOffset: start + 1,
		LastIndexOffset:  end,
	}
	for _, invoice := range f.invoices[start:end] {
		resp.Invoices = append(resp.Invoices, cloneInvoice(invoice))
	}

	return resp, nil
}

func (f *fakeLnd) SubscribeInvoices(ctx context.Context,
	in *lnrpc.InvoiceSubscription, _ ...grpc.CallOption) (
	lnrpc.Lightning_SubscribeInvoicesClient, error) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, "subscribe")
	f.subscriptions = append(f.subscriptions, in)

	if f.subscribeFails {
		return nil, errLndDown
	}

	stream := &fakeLndStream{
		ctx:    ctx,
		events: make(chan *lnrpc.Invoice, 1024),
		broken: make(chan struct{}),
	}
	f.streams = append(f.streams, stream)

	if f.addThenFails {
		stream.events <- newInvoice(
			lntypes.Hash{0xaa}, 1, lnrpc.Invoice_OPEN,
		)
	}
	if f.recvFails || f.addThenFails {
		close(stream.broken)
		return stream, nil
	}

	if in.AddIndex > 0 {
		for _, invoice := range f.invoices {
			if invoice.AddIndex > in.AddIndex {
				stream.events <- cloneInvoice(invoice)
			}
		}
	}

	if in.SettleIndex > 0 {
		var settled []*lnrpc.Invoice
		for _, invoice := range f.invoices {
			if fakeSettleIndex(invoice) > in.SettleIndex {
				settled = append(settled, invoice)
			}
		}
		if !f.backlogByID {
			sort.Slice(settled, func(i, j int) bool {
				return fakeSettleIndex(settled[i]) <
					fakeSettleIndex(settled[j])
			})
		}

		if f.cutBacklogAfter != 0 && len(settled) > 0 {
			settled = settled[:f.cutBacklogAfter]
			f.cutBacklogAfter = 0
			close(stream.broken)

			if f.settleOrderAfterCut {
				f.backlogByID = false
			}
		}

		for _, invoice := range settled {
			stream.events <- cloneInvoice(invoice)
		}

		if f.cutAfterBacklog && len(settled) > 0 {
			close(stream.broken)
		}

		select {
		case <-stream.broken:
			return stream, nil
		default:
		}
	}

	f.stream = stream

	return stream, nil
}

// cloneInvoice returns a copy of the invoice in its current state.
func cloneInvoice(invoice *lnrpc.Invoice) *lnrpc.Invoice {
	return proto.Clone(invoice).(*lnrpc.Invoice)
}

// add adds an open invoice and reports it to the open subscription.
func (f *fakeLnd) add(hash lntypes.Hash) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.addLocked(hash)
}

func (f *fakeLnd) addLocked(hash lntypes.Hash) {
	invoice := newInvoice(
		hash, uint64(len(f.invoices)+1), lnrpc.Invoice_OPEN,
	)
	f.invoices = append(f.invoices, invoice)
	f.notifyLocked(invoice)
}

// settle settles the invoice with the given hash, adding it first if needed,
// and reports it to the open subscription.
func (f *fakeLnd) settle(hash lntypes.Hash) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.settleLocked(hash)
}

func (f *fakeLnd) settleLocked(hash lntypes.Hash) {
	var invoice *lnrpc.Invoice
	for _, candidate := range f.invoices {
		if string(candidate.RHash) == string(hash[:]) {
			invoice = candidate
		}
	}
	if invoice == nil {
		f.addLocked(hash)
		invoice = f.invoices[len(f.invoices)-1]
	}

	f.settleIndex++
	invoice.State = lnrpc.Invoice_SETTLED
	invoice.SettleIndex = f.settleIndex
	f.notifyLocked(invoice)
}

// fakeSettleIndex returns the settle index the fake replays an invoice by:
// its own, or for an AMP invoice that of its settled payment.
func fakeSettleIndex(invoice *lnrpc.Invoice) uint64 {
	if amp, ok := invoice.AmpInvoiceState["set"]; ok {
		return amp.SettleIndex
	}

	return invoice.SettleIndex
}

// settleAmp adds an AMP invoice with one settled payment and reports it to
// the open subscription. As in lnd, the payment takes a settle index of its
// own, the invoice is reported as settled without one, and it is replayed
// by the payment's settle index.
func (f *fakeLnd) settleAmp() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.settleAmpLocked()
}

func (f *fakeLnd) settleAmpLocked() {
	f.settleIndex++
	invoice := &lnrpc.Invoice{
		IsAmp:    true,
		State:    lnrpc.Invoice_SETTLED,
		AddIndex: uint64(len(f.invoices) + 1),
		AmpInvoiceState: map[string]*lnrpc.AMPInvoiceState{
			"set": {
				State:       lnrpc.InvoiceHTLCState_SETTLED,
				SettleIndex: f.settleIndex,
			},
		},
	}
	f.invoices = append(f.invoices, invoice)
	f.notifyLocked(invoice)
}

// notifyLocked delivers the invoice to the open subscription.
func (f *fakeLnd) notifyLocked(invoice *lnrpc.Invoice) {
	if f.stream != nil {
		f.stream.events <- cloneInvoice(invoice)
	}
}

// send delivers an arbitrary invoice message to the open subscription.
func (f *fakeLnd) send(invoice *lnrpc.Invoice) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stream.events <- invoice
}

// cut ends the open subscription with an error, as an lnd restart does.
func (f *fakeLnd) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()

	close(f.stream.broken)
	f.stream = nil
}

// set changes the fake's settings under its lock.
func (f *fakeLnd) set(change func(f *fakeLnd)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	change(f)
}

// numCalls returns how many list or subscribe calls were made.
func (f *fakeLnd) numCalls(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0
	for _, call := range f.calls {
		if call == name {
			n++
		}
	}

	return n
}

// numOpenStreams returns how many subscriptions the client has not closed by
// canceling their context.
func (f *fakeLnd) numOpenStreams() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.numOpenLocked()
}

func (f *fakeLnd) numOpenLocked() int {
	n := 0
	for _, stream := range f.streams {
		if stream.ctx.Err() == nil {
			n++
		}
	}

	return n
}

// subscription waits until n subscriptions were made, the n-th of which is
// open, and returns its request.
func (f *fakeLnd) subscription(t *testing.T,
	n int) *lnrpc.InvoiceSubscription {

	t.Helper()

	var req *lnrpc.InvoiceSubscription
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()

		if len(f.subscriptions) != n || f.stream == nil {
			return false
		}
		req = f.subscriptions[n-1]

		return true
	}, 5*time.Second, time.Millisecond)

	return req
}

// settlementHarness is a challenger that tracks invoices for settlements
// only, on top of a fake lnd.
type settlementHarness struct {
	t *testing.T

	lnd        *fakeLnd
	challenger *LndChallenger
	mainErr    chan error

	mu      sync.Mutex
	settled []lntypes.Hash

	stopOnce sync.Once
}

// newSettlementHarness creates the harness and starts its challenger.
func newSettlementHarness(t *testing.T, lnd *fakeLnd, retry time.Duration,
	opts ...func(*LndChallenger)) *settlementHarness {

	h := &settlementHarness{
		t:       t,
		lnd:     lnd,
		mainErr: make(chan error, 16),
	}

	invoicesMtx := &sync.Mutex{}
	h.challenger = &LndChallenger{
		client:    lnd,
		batchSize: 2,
		clientCtx: context.Background,
		genInvoiceReq: func(int64) (*lnrpc.Invoice, error) {
			return nil, nil
		},
		invoiceStates: make(
			map[lntypes.Hash]lnrpc.Invoice_InvoiceState,
		),
		quit:            make(chan struct{}),
		invoicesMtx:     invoicesMtx,
		invoicesCond:    sync.NewCond(invoicesMtx),
		errChan:         h.mainErr,
		strictVerify:    false,
		settlementRetry: retry,
		onSettled: func(hash lntypes.Hash) error {
			h.mu.Lock()
			defer h.mu.Unlock()

			h.settled = append(h.settled, hash)

			return nil
		},
		settlementQueue: newSettlementQueue(),
	}

	for _, opt := range opts {
		opt(h.challenger)
	}

	// The start must not wait for lnd or fail because of it.
	require.NoError(t, h.challenger.Start())

	t.Cleanup(func() {
		h.stop()

		// Whatever lnd did, the main error channel, which stops
		// aperture, must not have been used.
		select {
		case err := <-h.mainErr:
			t.Errorf("error sent to the main error channel: %v",
				err)
		default:
		}
	})

	return h
}

// stop stops the challenger and fails the test if that takes long.
func (h *settlementHarness) stop() {
	h.t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.stopOnce.Do(h.challenger.Stop)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		h.t.Fatal("challenger did not stop")
	}
}

// numSettled returns how often the settlement callback ran.
func (h *settlementHarness) numSettled() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return len(h.settled)
}

// assertSettled waits until the callback ran for exactly the given hashes,
// each once.
func (h *settlementHarness) assertSettled(want ...lntypes.Hash) {
	h.t.Helper()

	require.Eventually(h.t, func() bool {
		return h.numSettled() >= len(want)
	}, 5*time.Second, time.Millisecond)

	h.mu.Lock()
	defer h.mu.Unlock()
	require.ElementsMatch(h.t, want, h.settled)
}

// assertSettledSet waits until the callback ran for each of the given hashes
// at least once, and for no other hash.
func (h *settlementHarness) assertSettledSet(want ...lntypes.Hash) {
	h.t.Helper()

	seen := func() map[lntypes.Hash]struct{} {
		h.mu.Lock()
		defer h.mu.Unlock()

		set := make(map[lntypes.Hash]struct{})
		for _, hash := range h.settled {
			set[hash] = struct{}{}
		}

		return set
	}

	require.Eventually(h.t, func() bool {
		return len(seen()) >= len(want)
	}, 5*time.Second, time.Millisecond)

	wantSet := make(map[lntypes.Hash]struct{})
	for _, hash := range want {
		wantSet[hash] = struct{}{}
	}
	require.Equal(h.t, wantSet, seen())
}

const testRetry = 5 * time.Millisecond

// TestSettlementTrackingStartsWithoutLnd makes sure that a challenger that
// tracks invoices only to record settlements starts while lnd cannot list
// its invoices, and catches up once lnd can.
func TestSettlementTrackingStartsWithoutLnd(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{listFails: true}
	lnd.add(lntypes.Hash{2})
	lnd.settle(lntypes.Hash{1})
	lnd.add(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry)

	// The list is tried again while lnd is down.
	require.Eventually(t, func() bool {
		return lnd.numCalls("list") >= 3
	}, 5*time.Second, time.Millisecond)
	require.Zero(t, h.numSettled())

	// Once lnd is back, the settled invoice is reported.
	lnd.set(func(f *fakeLnd) { f.listFails = false })
	h.assertSettled(lntypes.Hash{1})
}

// TestSettlementTrackingSubscribeFails makes sure a failing subscribe call is
// tried again, without listing the invoices again.
func TestSettlementTrackingSubscribeFails(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{subscribeFails: true}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)

	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") >= 3
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, lnd.numCalls("list"))

	lnd.set(func(f *fakeLnd) { f.subscribeFails = false })
	lnd.settle(lntypes.Hash{2})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{2})
}

// TestSettlementTrackingResumes makes sure that after a failed subscription
// the next one continues after the last settlement that was read, so that
// invoices settled in between are reported without listing all invoices
// again.
func TestSettlementTrackingResumes(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)

	// The list was read first, and the subscription continues after the
	// settle index found there. It asks for no added invoices, which lnd
	// would replay in their current state before the settlements.
	req := lnd.subscription(t, 1)
	require.Zero(t, req.AddIndex)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettled(lntypes.Hash{1})
	lnd.set(func(f *fakeLnd) {
		require.Equal(t, []string{"list", "subscribe"}, f.calls)
	})

	// An invoice is added and one is settled while the subscription is
	// up.
	lnd.add(lntypes.Hash{9})
	lnd.settle(lntypes.Hash{2})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{2})

	// lnd restarts. In the meantime an old invoice is settled, and a new
	// one is added and settled.
	lnd.cut()
	lnd.settle(lntypes.Hash{9})
	lnd.settle(lntypes.Hash{3})

	// The new subscription continues after the settle index of the last
	// settlement read.
	req = lnd.subscription(t, 2)
	require.Zero(t, req.AddIndex)
	require.EqualValues(t, 2, req.SettleIndex)

	h.assertSettled(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{9},
		lntypes.Hash{3},
	)

	// And it goes on from there.
	lnd.cut()
	lnd.settle(lntypes.Hash{4})
	req = lnd.subscription(t, 3)
	require.EqualValues(t, 4, req.SettleIndex)
	h.assertSettled(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{9},
		lntypes.Hash{3}, lntypes.Hash{4},
	)
	require.Equal(t, 1, lnd.numCalls("list"))
}

// TestSettlementTrackingBacklogOutOfOrder makes sure the settle index to
// continue from does not move past a settlement that was not read yet. lnd's
// SQL store replays settled invoices in the order they were added, so a
// subscription that fails halfway can have delivered a higher settle index
// before a lower one.
func TestSettlementTrackingBacklogOutOfOrder(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{backlogByID: true}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)
	req := lnd.subscription(t, 1)
	require.EqualValues(t, 1, req.SettleIndex)

	// While lnd is away, the invoice added last is settled first. The
	// next subscription fails after it replayed the other one, which has
	// the higher settle index.
	lnd.cut()
	lnd.add(lntypes.Hash{2})
	lnd.add(lntypes.Hash{3})
	lnd.settle(lntypes.Hash{3})
	lnd.settle(lntypes.Hash{2})
	lnd.set(func(f *fakeLnd) { f.cutBacklogAfter = 1 })

	// The subscription after that must start from the same settle index
	// again to get the one that is still missing.
	req = lnd.subscription(t, 3)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettledSet(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3},
	)

	// With both read, the index has moved past them.
	lnd.cut()
	lnd.settle(lntypes.Hash{4})
	req = lnd.subscription(t, 4)
	require.EqualValues(t, 3, req.SettleIndex)
	h.assertSettledSet(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3},
		lntypes.Hash{4},
	)
	require.Equal(t, 1, lnd.numCalls("list"))
}

// TestSettlementTrackingWithoutIndex makes sure that as long as no invoice
// was settled, so that there is no settle index to subscribe with, the
// invoices are listed again after subscribing and again on the next attempt.
// lnd replays nothing for a settle index of zero, so an invoice settled in
// between would otherwise be missed.
func TestSettlementTrackingWithoutIndex(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.add(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)

	req := lnd.subscription(t, 1)
	require.Zero(t, req.SettleIndex)
	require.Eventually(t, func() bool {
		return lnd.numCalls("list") == 2
	}, 5*time.Second, time.Millisecond)
	lnd.set(func(f *fakeLnd) {
		require.Equal(
			t, []string{"list", "subscribe", "list"}, f.calls,
		)
	})

	// The invoice is settled while lnd is away. The next attempt finds
	// it in its list, and has a settle index from then on.
	lnd.cut()
	lnd.settle(lntypes.Hash{1})

	req = lnd.subscription(t, 2)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettled(lntypes.Hash{1})
}

// TestSettlementTrackingSettledWhileListing makes sure an invoice that is
// settled after its page of the list was read is not missed.
func TestSettlementTrackingSettledWhileListing(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string

		// settledBefore is whether another invoice is settled
		// already, so that the list finds a settle index.
		settledBefore bool

		// olderSettledAfter is whether an invoice on the second page
		// is settled right after the one on the first page, so that
		// the list sees a settle index above the one it missed.
		olderSettledAfter bool
	}{{
		name:          "with a settle index",
		settledBefore: true,
	}, {
		name:              "with a higher settle index listed",
		settledBefore:     true,
		olderSettledAfter: true,
	}, {
		name: "without a settle index",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// With a page size of two, the first page read has
			// the two newest invoices.
			lnd := &fakeLnd{}
			lnd.add(lntypes.Hash{1})
			lnd.add(lntypes.Hash{2})
			lnd.add(lntypes.Hash{3})

			want := []lntypes.Hash{{3}}
			if tc.settledBefore {
				lnd.settle(lntypes.Hash{2})
				want = append(want, lntypes.Hash{2})
			}
			if tc.olderSettledAfter {
				want = append(want, lntypes.Hash{1})
			}

			// The newest invoice is settled when the second page
			// of the first list is read.
			pages := 0
			lnd.onList = func() {
				pages++
				if pages != 2 {
					return
				}

				lnd.settleLocked(lntypes.Hash{3})
				if tc.olderSettledAfter {
					lnd.settleLocked(lntypes.Hash{1})
				}
			}

			// An invoice can be found by the list and replayed by
			// the subscription.
			h := newSettlementHarness(t, lnd, testRetry)
			h.assertSettledSet(want...)
		})
	}
}

// TestSettlementTrackingFailingList makes sure that a list that fails on a
// later page does not queue the settlements of the earlier pages on every
// attempt.
func TestSettlementTrackingFailingList(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{laterPagesFail: true}
	lnd.settle(lntypes.Hash{1})
	lnd.settle(lntypes.Hash{2})
	lnd.settle(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry)

	// Each attempt reads the first page and fails on the second.
	require.Eventually(t, func() bool {
		return lnd.numCalls("list") >= 8
	}, 5*time.Second, time.Millisecond)
	require.Zero(t, h.numSettled())
	require.Zero(t, lnd.numCalls("subscribe"))

	lnd.set(func(f *fakeLnd) { f.laterPagesFail = false })
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3})
}

// TestSettlementTrackingBacksOff makes sure the wait between attempts grows
// while no settlement is read: when lnd accepts the subscription but fails it
// on the first read, which is how lnd reports that it is locked or still
// starting, and when it delivers an added invoice first, which anyone can
// cause by asking for a challenge.
func TestSettlementTrackingBacksOff(t *testing.T) {
	t.Parallel()

	testCases := map[string]*fakeLnd{
		"first read fails":          {recvFails: true},
		"added invoice, then fails": {addThenFails: true},
	}

	for name, lnd := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			newSettlementHarness(t, lnd, 10*time.Millisecond)

			// With waits of 10, 20, 40, 80 and 160 ms there is
			// room for six attempts. Without a growing wait there
			// would be about thirty. The bound can only be
			// exceeded by attempts that come too fast, so a slow
			// machine does not fail it.
			time.Sleep(300 * time.Millisecond)
			require.LessOrEqual(t, lnd.numCalls("subscribe"), 10)
		})
	}
}

// TestSettlementTrackingBackoffResets makes sure the wait starts from the
// shortest one again once a settlement was read from a subscription.
func TestSettlementTrackingBackoffResets(t *testing.T) {
	t.Parallel()

	const retry = 20 * time.Millisecond

	lnd := &fakeLnd{subscribeFails: true}
	lnd.settle(lntypes.Hash{1})
	h := newSettlementHarness(t, lnd, retry)

	// After seven failed attempts the wait has grown to more than a
	// second.
	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") >= 7
	}, 10*time.Second, time.Millisecond)

	lnd.set(func(f *fakeLnd) { f.subscribeFails = false })
	lnd.subscription(t, lnd.numCalls("subscribe")+1)

	// A settlement is read, then lnd goes away.
	lnd.settle(lntypes.Hash{2})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{2})
	subscriptions := lnd.numCalls("subscribe")
	lnd.cut()

	// The next attempt comes after the shortest wait, not after the
	// grown one.
	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") > subscriptions
	}, 600*time.Millisecond, time.Millisecond)
}

// TestSettlementTrackingClosesSubscription makes sure the subscription of an
// attempt is closed when the attempt fails, also when it fails in the list
// that follows the subscription. lnd keeps queueing invoices for a
// subscription that is left open.
func TestSettlementTrackingClosesSubscription(t *testing.T) {
	t.Parallel()

	// Nothing is settled, so each attempt lists, subscribes and lists
	// again, and that second list fails.
	lnd := &fakeLnd{listFailsWhileSubscribed: true}
	lnd.add(lntypes.Hash{1})
	h := newSettlementHarness(t, lnd, testRetry)

	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") >= 5
	}, 5*time.Second, time.Millisecond)

	// Only the attempt that is running can have a subscription open.
	require.LessOrEqual(t, lnd.numOpenStreams(), 1)

	h.stop()
	require.Zero(t, lnd.numOpenStreams())
}

// TestSettlementTrackingStops makes sure the challenger stops while lnd does
// not answer a list call, and while it waits for the next attempt.
func TestSettlementTrackingStops(t *testing.T) {
	t.Parallel()

	t.Run("while listing", func(t *testing.T) {
		t.Parallel()

		lnd := &fakeLnd{listBlocks: true}
		h := newSettlementHarness(t, lnd, testRetry)

		require.Eventually(t, func() bool {
			return lnd.numCalls("list") == 1
		}, 5*time.Second, time.Millisecond)

		h.stop()
	})

	t.Run("while waiting", func(t *testing.T) {
		t.Parallel()

		lnd := &fakeLnd{subscribeFails: true}
		h := newSettlementHarness(t, lnd, time.Hour)

		require.Eventually(t, func() bool {
			return lnd.numCalls("subscribe") == 1
		}, 5*time.Second, time.Millisecond)

		h.stop()
	})
}

// TestSettlementTrackingSkipsUnusableInvoices makes sure an invoice without a
// payment hash, or with a malformed one, is skipped and does not end the
// tracking.
func TestSettlementTrackingSkipsUnusableInvoices(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	h := newSettlementHarness(t, lnd, testRetry)
	lnd.subscription(t, 1)

	lnd.send(&lnrpc.Invoice{State: lnrpc.Invoice_SETTLED})
	lnd.send(&lnrpc.Invoice{
		State: lnrpc.Invoice_SETTLED,
		RHash: []byte{1, 2, 3},
	})
	lnd.settle(lntypes.Hash{1})

	h.assertSettledSet(lntypes.Hash{1})
	require.Equal(t, 1, lnd.numCalls("subscribe"))
}

// TestSettlementTrackingKeepsNoInvoiceState makes sure that the invoice state
// cache, which only strict verification reads, is not filled when invoices are
// tracked for settlements only.
func TestSettlementTrackingKeepsNoInvoiceState(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)
	lnd.subscription(t, 1)

	lnd.add(lntypes.Hash{2})
	lnd.settle(lntypes.Hash{3})
	h.assertSettledSet(lntypes.Hash{1}, lntypes.Hash{3})

	h.challenger.invoicesMtx.Lock()
	defer h.challenger.invoicesMtx.Unlock()
	require.Empty(t, h.challenger.invoiceStates)
}

// TestStrictVerifyWithSettlementCallback makes sure that with strict
// verification a settlement callback changes nothing about the invoice
// tracking: the invoices are listed before Start returns, their states are
// kept, and a failing subscription is reported to the main error channel.
func TestStrictVerifyWithSettlementCallback(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		settled []lntypes.Hash
	)

	listed := lntypes.Hash{1}
	mockClient := &mockInvoiceClient{
		invoices: []*lnrpc.Invoice{
			newInvoice(listed, 1, lnrpc.Invoice_SETTLED),
		},
		updateChan: make(chan *lnrpc.Invoice),
		errChan:    make(chan error, 1),
		quit:       make(chan struct{}),
	}
	mainErr := make(chan error, 1)
	invoicesMtx := &sync.Mutex{}
	c := &LndChallenger{
		client:    mockClient,
		batchSize: 10,
		clientCtx: context.Background,
		genInvoiceReq: func(int64) (*lnrpc.Invoice, error) {
			return nil, nil
		},
		invoiceStates: make(
			map[lntypes.Hash]lnrpc.Invoice_InvoiceState,
		),
		quit:         make(chan struct{}),
		invoicesMtx:  invoicesMtx,
		invoicesCond: sync.NewCond(invoicesMtx),
		errChan:      mainErr,
		strictVerify: true,
		onSettled: func(hash lntypes.Hash) error {
			mu.Lock()
			defer mu.Unlock()

			settled = append(settled, hash)

			return nil
		},
		settlementQueue: newSettlementQueue(),
	}

	require.NoError(t, c.Start())
	defer c.Stop()
	defer mockClient.stop()

	// The listed invoice is known as soon as Start returns.
	require.NoError(t, c.VerifyInvoiceStatus(
		listed, lnrpc.Invoice_SETTLED, defaultTimeout,
	))

	live := lntypes.Hash{2}
	mockClient.updateChan <- newInvoice(live, 2, lnrpc.Invoice_SETTLED)
	require.NoError(t, c.VerifyInvoiceStatus(
		live, lnrpc.Invoice_SETTLED, defaultTimeout,
	))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()

		return len(settled) == 2
	}, 5*time.Second, time.Millisecond)

	mockClient.errChan <- errLndDown
	select {
	case err := <-mainErr:
		require.ErrorIs(t, err, errLndDown)

	case <-time.After(5 * time.Second):
		t.Fatal("stream error not sent to the main error channel")
	}
}

// TestSettlementCursor checks that the settle index to continue from only
// moves over settle indices without a gap.
func TestSettlementCursor(t *testing.T) {
	t.Parallel()

	t.Run("gaps", func(t *testing.T) {
		t.Parallel()

		c := newSettlementCursor(3)

		// Without an index, the first settlement sets it.
		c.read(5)
		require.EqualValues(t, 5, c.index)

		// Settle indices that were passed change nothing.
		c.read(4)
		c.read(5)
		require.EqualValues(t, 5, c.index)

		// Indices above a missing one wait for it.
		c.read(7)
		c.read(8)
		require.EqualValues(t, 5, c.index)
		c.read(6)
		require.EqualValues(t, 8, c.index)

		// More than three ahead of a missing one, and the cursor
		// stops remembering them until the next subscription.
		for _, index := range []uint64{10, 11, 12, 13} {
			c.read(index)
		}
		require.True(t, c.frozen)
		c.read(9)
		require.EqualValues(t, 9, c.index)

		// Only the missing settle index itself moves a frozen cursor.
		c.read(11)
		require.EqualValues(t, 9, c.index)

		c.newSubscription()
		require.False(t, c.frozen)
		c.read(11)
		c.read(10)
		require.EqualValues(t, 11, c.index)
	})

	t.Run("missing index", func(t *testing.T) {
		t.Parallel()

		// However long a settle index is missing, the cursor does not
		// move past it.
		c := newSettlementCursor(0)
		c.read(1)
		c.read(3)
		c.read(4)
		require.EqualValues(t, 1, c.index)

		c.newSubscription()
		c.read(3)
		c.read(2)
		require.EqualValues(t, 3, c.index)
	})
}

// TestSettlementTrackingAmpSettlement makes sure a settled AMP payment, which
// takes a settle index but is reported on an invoice without one, does not
// keep the settle index to continue from behind.
func TestSettlementTrackingAmpSettlement(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)
	lnd.subscription(t, 1)
	h.assertSettled(lntypes.Hash{1})

	lnd.settleAmp()
	lnd.settle(lntypes.Hash{3})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{3})

	lnd.cut()
	lnd.settle(lntypes.Hash{4})

	req := lnd.subscription(t, 2)
	require.EqualValues(t, 3, req.SettleIndex)
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{3}, lntypes.Hash{4})
}

// TestSettlementTrackingUnreportedIndex makes sure a settle index that lnd
// never reports keeps the settle index to continue from behind, so each new
// subscription replays the settlements after it.
func TestSettlementTrackingUnreportedIndex(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)
	lnd.subscription(t, 1)

	// A settle index is lost and an invoice is settled.
	lnd.set(func(f *fakeLnd) {
		f.settleIndex++
		f.settleLocked(lntypes.Hash{3})
	})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{3})

	for n := 2; n <= 3; n++ {
		lnd.cut()
		req := lnd.subscription(t, n)
		require.EqualValues(t, 1, req.SettleIndex)
	}
	h.assertSettledSet(lntypes.Hash{1}, lntypes.Hash{3})
	require.Equal(t, 1, lnd.numCalls("list"))
}

// TestSettlementTrackingFrozenReplay makes sure a replay that has more
// settlements ahead of the next settle index than the cursor remembers, as
// lnd's SQL store can deliver them, does not keep the settle index to continue
// from behind for good.
func TestSettlementTrackingFrozenReplay(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{backlogByID: true}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(
		t, lnd, testRetry, func(c *LndChallenger) {
			c.settlementsAheadLimit = 2
		},
	)
	lnd.subscription(t, 1)

	// While lnd is away, the newest invoice is settled first, then the
	// four before it, so the replay in the order the invoices were added
	// delivers settle index 2 last.
	var n int
	lnd.set(func(f *fakeLnd) {
		f.subscribeFails = true
		close(f.stream.broken)
		f.stream = nil
		for i := byte(2); i <= 6; i++ {
			f.addLocked(lntypes.Hash{i})
		}
		f.settleLocked(lntypes.Hash{6})
		for i := byte(2); i <= 5; i++ {
			f.settleLocked(lntypes.Hash{i})
		}
	})
	lnd.set(func(f *fakeLnd) {
		f.subscribeFails = false
		n = len(f.subscriptions)
	})

	wantIndex := []uint64{1, 2, 6}
	for i, want := range wantIndex {
		req := lnd.subscription(t, n+i+1)
		require.EqualValues(t, want, req.SettleIndex)
		h.assertSettledSet(
			lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3},
			lntypes.Hash{4}, lntypes.Hash{5}, lntypes.Hash{6},
		)
		lnd.cut()
	}
}

// TestSettlementTrackingLateIndexAfterStall makes sure a settlement that the
// stream has not delivered yet when it drops, after a higher one was read, is
// replayed by the next subscription.
func TestSettlementTrackingLateIndexAfterStall(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(t, lnd, testRetry)
	lnd.subscription(t, 1)
	h.assertSettled(lntypes.Hash{1})

	// Invoice 2 is settled, but the stream delivers invoice 3 first, then
	// stalls and drops.
	lnd.set(func(f *fakeLnd) {
		stream := f.stream
		f.stream = nil
		f.settleLocked(lntypes.Hash{2})
		f.stream = stream
		f.settleLocked(lntypes.Hash{3})
	})
	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{3})
	lnd.cut()

	req := lnd.subscription(t, 2)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettledSet(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3},
	)
}

// TestSettlementTrackingSettledOnOlderPage makes sure that if no invoice on
// the newest page is settled but older ones are, the subscription continues
// after the highest settle index of the whole list, and the invoices are
// listed once more after subscribing.
func TestSettlementTrackingSettledOnOlderPage(t *testing.T) {
	t.Parallel()

	// With a page size of two, the newest page has two open invoices.
	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	lnd.add(lntypes.Hash{2})
	lnd.add(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry)

	// Each list reads two pages.
	req := lnd.subscription(t, 1)
	require.EqualValues(t, 1, req.SettleIndex)
	require.Eventually(t, func() bool {
		return lnd.numCalls("list") == 4
	}, 5*time.Second, time.Millisecond)
	h.assertSettledSet(lntypes.Hash{1})

	// From then on the subscription continues without listing.
	lnd.cut()
	lnd.settle(lntypes.Hash{2})

	req = lnd.subscription(t, 2)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettledSet(lntypes.Hash{1}, lntypes.Hash{2})
	require.Equal(t, 4, lnd.numCalls("list"))
}

// TestSettlementTrackingBackoffResetsAfterLongSubscription makes sure the
// wait starts from the shortest one again once a subscription was up for
// longer than the wait, also if no invoice was settled.
func TestSettlementTrackingBackoffResetsAfterLongSubscription(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{subscribeFails: true}
	lnd.add(lntypes.Hash{1})
	newSettlementHarness(t, lnd, 20*time.Millisecond)

	// After four failed attempts the wait has grown to 320 ms or more.
	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") >= 4
	}, 10*time.Second, time.Millisecond)

	var subscriptions int
	lnd.set(func(f *fakeLnd) {
		f.subscribeFails = false
		subscriptions = len(f.subscriptions)
	})
	lnd.subscription(t, subscriptions+1)

	// The subscription stays up for longer than any wait so far, then
	// lnd goes away.
	time.Sleep(1500 * time.Millisecond)
	lnd.cut()

	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") > subscriptions+1
	}, 200*time.Millisecond, time.Millisecond)
}

// TestSettlementTrackingNewSubscriptionUnfreezes makes sure a cursor that
// stopped remembering settle indices ahead of a missing one on one
// subscription starts afresh on the next.
func TestSettlementTrackingNewSubscriptionUnfreezes(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{backlogByID: true}
	lnd.settle(lntypes.Hash{1})

	h := newSettlementHarness(
		t, lnd, testRetry, func(c *LndChallenger) {
			c.settlementsAheadLimit = 2
		},
	)
	lnd.subscription(t, 1)

	// While lnd is away, four invoices are settled newest first, so the
	// replay in the order they were added comes in reverse. The second
	// subscription fails after three of them, which is more than the
	// cursor remembers ahead of the missing settle index 2. The third
	// replays all four in the order they were settled.
	lnd.set(func(f *fakeLnd) {
		close(f.stream.broken)
		f.stream = nil

		for i := byte(2); i <= 5; i++ {
			f.addLocked(lntypes.Hash{i})
		}
		for i := byte(5); i >= 2; i-- {
			f.settleLocked(lntypes.Hash{i})
		}
		f.cutBacklogAfter = 3
		f.settleOrderAfterCut = true
	})

	req := lnd.subscription(t, 3)
	require.EqualValues(t, 1, req.SettleIndex)
	h.assertSettledSet(
		lntypes.Hash{1}, lntypes.Hash{2}, lntypes.Hash{3},
		lntypes.Hash{4}, lntypes.Hash{5},
	)

	lnd.cut()
	req = lnd.subscription(t, 4)
	require.EqualValues(t, 5, req.SettleIndex)
}

// TestSettledHashSkipsAmp makes sure a settled AMP invoice is not taken for
// one of aperture's invoices.
func TestSettledHashSkipsAmp(t *testing.T) {
	t.Parallel()

	invoice := newInvoice(lntypes.Hash{1}, 1, lnrpc.Invoice_SETTLED)
	_, ok := settledHash(invoice)
	require.True(t, ok)

	invoice.IsAmp = true
	_, ok = settledHash(invoice)
	require.False(t, ok)
}

// TestSettlementTrackingOlderPageListAgainFails makes sure the settle index
// from the whole list is only used once the second list was read. If that
// list fails, the next attempt lists again.
func TestSettlementTrackingOlderPageListAgainFails(t *testing.T) {
	t.Parallel()

	// The newest page has two open invoices, and each list reads two
	// pages.
	lnd := &fakeLnd{listFailsWhileSubscribed: true}
	lnd.settle(lntypes.Hash{1})
	lnd.add(lntypes.Hash{2})
	lnd.add(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry)

	// Each attempt reads the whole list and fails on the second.
	require.Eventually(t, func() bool {
		return lnd.numCalls("subscribe") >= 3 &&
			lnd.numCalls("list") >= 9
	}, 5*time.Second, time.Millisecond)
	require.Zero(t, h.numSettled())

	lnd.set(func(f *fakeLnd) { f.listFailsWhileSubscribed = false })
	h.assertSettledSet(lntypes.Hash{1})
}

// TestSettlementTrackingReplayAboveGapBacksOff makes sure settlements that
// are replayed above a missing settle index do not reset the retry wait.
func TestSettlementTrackingReplayAboveGapBacksOff(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	h := newSettlementHarness(t, lnd, 10*time.Millisecond)
	lnd.subscription(t, 1)

	// A lost settle index, then a settlement that is replayed by every
	// subscription, each of which fails after its replay.
	lnd.set(func(f *fakeLnd) {
		close(f.stream.broken)
		f.stream = nil
		f.settleIndex++
		f.settleLocked(lntypes.Hash{3})
		f.cutAfterBacklog = true
	})
	h.assertSettledSet(lntypes.Hash{1}, lntypes.Hash{3})

	// With waits of 10, 20, 40, 80 and 160 ms there is room for six
	// attempts. Without a growing wait there would be about thirty.
	time.Sleep(300 * time.Millisecond)
	require.LessOrEqual(t, lnd.numCalls("subscribe"), 10)
}

// TestSettlementTrackingAmpOnFirstPage makes sure a settled AMP payment on
// the newest page gives the settle index to continue from, so the invoices
// are listed only once.
func TestSettlementTrackingAmpOnFirstPage(t *testing.T) {
	t.Parallel()

	// With a page size of two, the newest page has the AMP invoice and an
	// open one.
	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	lnd.settleAmp()
	lnd.add(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry)

	req := lnd.subscription(t, 1)
	require.EqualValues(t, 2, req.SettleIndex)
	h.assertSettled(lntypes.Hash{1})

	time.Sleep(50 * time.Millisecond)
	lnd.set(func(f *fakeLnd) {
		require.Equal(
			t, []string{"list", "list", "subscribe"}, f.calls,
		)
	})
}

// TestSettlementTrackingFiltersListed makes sure the settlement callback only
// runs for the listed invoices the unsettled filter returns, while every
// settlement read from the subscription is passed on.
func TestSettlementTrackingFiltersListed(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	lnd.settle(lntypes.Hash{2})
	lnd.settle(lntypes.Hash{3})

	var asked []lntypes.Hash
	var askedMu sync.Mutex
	h := newSettlementHarness(t, lnd, testRetry, func(l *LndChallenger) {
		l.unsettled = func(_ context.Context,
			hashes []lntypes.Hash) ([]lntypes.Hash, error) {

			askedMu.Lock()
			defer askedMu.Unlock()
			asked = append(asked, hashes...)

			return []lntypes.Hash{{2}}, nil
		}
	})

	lnd.subscription(t, 1)
	h.assertSettled(lntypes.Hash{2})

	askedMu.Lock()
	require.ElementsMatch(t, []lntypes.Hash{{1}, {2}, {3}}, asked)
	askedMu.Unlock()

	lnd.settle(lntypes.Hash{4})
	h.assertSettled(lntypes.Hash{2}, lntypes.Hash{4})
}

// TestSettlementTrackingFilterFails makes sure that the settlement callback
// runs for every listed settled invoice if the unsettled filter fails.
func TestSettlementTrackingFilterFails(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	lnd.settle(lntypes.Hash{2})
	lnd.add(lntypes.Hash{3})

	h := newSettlementHarness(t, lnd, testRetry, func(l *LndChallenger) {
		l.unsettled = func(context.Context,
			[]lntypes.Hash) ([]lntypes.Hash, error) {

			return nil, errors.New("database down")
		}
	})

	h.assertSettled(lntypes.Hash{1}, lntypes.Hash{2})
}

// TestSettlementTrackingPageSize makes sure invoices are listed in pages of
// at most maxSettlementListPage invoices whatever the batch size, and that
// the unsettled filter is asked about as many at a time.
func TestSettlementTrackingPageSize(t *testing.T) {
	t.Parallel()

	const numSettled = 2*maxSettlementListPage + 500

	lnd := &fakeLnd{}
	want := make([]lntypes.Hash, 0, numSettled)
	for i := range numSettled {
		var hash lntypes.Hash
		binary.BigEndian.PutUint32(hash[:], uint32(i+1))
		lnd.settle(hash)
		want = append(want, hash)
	}

	var chunks []int
	var chunksMu sync.Mutex
	h := newSettlementHarness(t, lnd, testRetry, func(l *LndChallenger) {
		l.batchSize = 100_000
		l.unsettled = func(_ context.Context,
			hashes []lntypes.Hash) ([]lntypes.Hash, error) {

			chunksMu.Lock()
			defer chunksMu.Unlock()
			chunks = append(chunks, len(hashes))

			return hashes, nil
		}
	})

	h.assertSettled(want...)

	lnd.set(func(f *fakeLnd) {
		require.NotEmpty(t, f.listSizes)
		for _, size := range f.listSizes {
			require.EqualValues(t, maxSettlementListPage, size)
		}
	})

	chunksMu.Lock()
	defer chunksMu.Unlock()
	require.Equal(
		t, []int{maxSettlementListPage, maxSettlementListPage, 500},
		chunks,
	)
}

// TestSettlementTrackingSlowFilter makes sure a slow unsettled filter does
// not hold up the subscription, so a settlement read from it is recorded
// while the listed ones are still being filtered, and that the challenger
// stops while the filter is still running.
func TestSettlementTrackingSlowFilter(t *testing.T) {
	t.Parallel()

	lnd := &fakeLnd{}
	lnd.settle(lntypes.Hash{1})
	lnd.settle(lntypes.Hash{2})

	release := make(chan struct{})
	h := newSettlementHarness(t, lnd, testRetry, func(l *LndChallenger) {
		l.unsettled = func(ctx context.Context,
			hashes []lntypes.Hash) ([]lntypes.Hash, error) {

			select {
			case <-release:
				return hashes, nil

			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	})

	lnd.subscription(t, 1)
	lnd.settle(lntypes.Hash{3})
	h.assertSettled(lntypes.Hash{3})

	close(release)
	h.assertSettled(lntypes.Hash{3}, lntypes.Hash{1}, lntypes.Hash{2})

	// A second challenger whose filter never returns stops.
	lnd2 := &fakeLnd{}
	lnd2.settle(lntypes.Hash{1})
	lnd2.settle(lntypes.Hash{2})
	h2 := newSettlementHarness(t, lnd2, testRetry, func(l *LndChallenger) {
		l.unsettled = func(ctx context.Context,
			_ []lntypes.Hash) ([]lntypes.Hash, error) {

			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	lnd2.subscription(t, 1)
	h2.stop()
	require.Zero(t, h2.numSettled())
}

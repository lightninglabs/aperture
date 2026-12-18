package challenger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/queue"
	"google.golang.org/grpc/metadata"
)

// LndChallengerOption is a functional option that can be used to modify the
// behavior of the LndChallenger.
type LndChallengerOption func(*LndChallenger)

// WithSettlementCallback sets a callback that will be invoked when an invoice
// is settled. This can be used to trigger side effects such as recording
// transaction settlements. If it returns an error for a hash that was settled
// by a verified credential, the next use of that credential invokes it again.
func WithSettlementCallback(
	fn func(hash lntypes.Hash) error) LndChallengerOption {

	return func(l *LndChallenger) {
		l.onSettled = fn
	}
}

// WithoutInvoiceTracking stops the challenger from listing or subscribing to
// the client's invoices, as for a client that cannot. A settlement callback
// then fires when a paid credential is first presented, not when the invoice
// settles. It cannot be combined with strict verification.
func WithoutInvoiceTracking() LndChallengerOption {
	return func(l *LndChallenger) {
		l.untracked = true
	}
}

// WithUnsettledFilter sets a function that, given the payment hashes of
// invoices found settled when lnd's invoices are listed, returns those that
// still need the settlement callback. Without it, the callback runs for every
// settled invoice on every listing, which happens each time aperture starts.
// If the function fails, the callback runs for all of them.
func WithUnsettledFilter(fn func(context.Context,
	[]lntypes.Hash) ([]lntypes.Hash, error)) LndChallengerOption {

	return func(l *LndChallenger) {
		l.unsettled = fn
	}
}

// LndChallenger is a challenger that uses an lnd backend to create new L402
// payment challenges.
type LndChallenger struct {
	client        InvoiceClient
	batchSize     int
	clientCtx     func() context.Context
	genInvoiceReq InvoiceRequestGenerator

	invoiceStates  map[lntypes.Hash]lnrpc.Invoice_InvoiceState
	invoicesMtx    *sync.Mutex
	invoicesCancel func()
	invoicesCond   *sync.Cond

	// strictVerify indicates whether we should verify the invoice states,
	// or rely on the higher level preimage verification.
	strictVerify bool

	// onSettled is an optional callback that is invoked when an invoice
	// transitions to the settled state. For a client that cannot track
	// invoices it is instead invoked the first time a credential for the
	// payment hash passes verification, and again on a later use if it
	// returned an error.
	onSettled func(hash lntypes.Hash) error

	// unsettled is an optional filter for the settled invoices found by a
	// listing. See WithUnsettledFilter.
	unsettled func(context.Context, []lntypes.Hash) ([]lntypes.Hash,
		error)

	// untracked is true when the client cannot list or subscribe to its
	// invoices, or WithoutInvoiceTracking is set. Settlement is then
	// inferred from verified credentials rather than observed from an
	// invoice stream.
	untracked bool

	// invoiceTimeout bounds how long NewChallenge waits for lnd. Zero means
	// the client's own bound, or defaultAddInvoiceTimeout.
	invoiceTimeout time.Duration

	// verifiedMtx guards verified.
	verifiedMtx sync.Mutex

	// verified holds the payment hashes already handed to onSettled by
	// the credential path, so a long-lived credential presented on every
	// request does not queue a database write each time. It is bounded:
	// once full, one hash is forgotten for each new one, which at worst
	// repeats an idempotent write. A hash whose callback failed is
	// forgotten too, so the next use of its credential tries again.
	verified map[lntypes.Hash]struct{}

	// verifiedLimit is the most hashes verified holds.
	verifiedLimit int

	// verifiedEvictions counts the hashes forgotten since verified was
	// last copied into a new map.
	verifiedEvictions int

	// settlementQueue is an unbounded concurrent queue used to serialize
	// settlement callbacks without blocking the invoice stream reader.
	settlementQueue *queue.ConcurrentQueue

	// settlementRetry is the first wait before invoice tracking for
	// settlements is tried again after lnd failed. Zero means
	// settlementRetryMin.
	settlementRetry time.Duration

	// settlementsAheadLimit is the limit of the settlement cursor. Zero
	// means maxSettlementsAhead.
	settlementsAheadLimit int

	errChan chan<- error

	quit chan struct{}
	wg   sync.WaitGroup
}

// A compile time flag to ensure the LndChallenger satisfies the Challenger
// interface.
var _ Challenger = (*LndChallenger)(nil)

// NewLndChallenger creates a new challenger that uses the given connection to
// an lnd backend to create payment challenges.
func NewLndChallenger(client InvoiceClient, batchSize int,
	genInvoiceReq InvoiceRequestGenerator, ctxFunc func() context.Context,
	errChan chan<- error, strictVerification bool,
	opts ...LndChallengerOption) (*LndChallenger, error) {

	// Make sure we have a valid context function. This will be called to
	// create a new context for each call to the lnd client.
	if ctxFunc == nil {
		ctxFunc = context.Background
	}

	if genInvoiceReq == nil {
		return nil, fmt.Errorf("genInvoiceReq cannot be nil")
	}

	invoicesMtx := &sync.Mutex{}
	challenger := &LndChallenger{
		client:        client,
		batchSize:     batchSize,
		clientCtx:     ctxFunc,
		genInvoiceReq: genInvoiceReq,
		invoiceStates: make(map[lntypes.Hash]lnrpc.Invoice_InvoiceState),
		invoicesMtx:   invoicesMtx,
		invoicesCond:  sync.NewCond(invoicesMtx),
		quit:          make(chan struct{}),
		errChan:       errChan,
		strictVerify:  strictVerification,
		untracked:     !tracksInvoices(client),
		verified:      make(map[lntypes.Hash]struct{}),
		verifiedLimit: maxVerifiedCache,
	}

	// Apply functional options.
	for _, opt := range opts {
		opt(challenger)
	}

	// A client that cannot enumerate its own invoices has no invoice state
	// to track, and both of the paths that would track it reach for
	// ListInvoices and SubscribeInvoices, which such a client can only
	// fail. Settle that here, once, rather than leaving every call site to
	// remember which backend it wired up: the admin dashboard turns on a
	// settlement callback without knowing or caring what is minting the
	// invoices.
	if challenger.untracked {
		// Strict verification is refused rather than downgraded. It
		// means the challenger honours a token only once it has seen
		// that token's invoice settle, so quietly skipping the
		// tracking would leave aperture believing it was verifying
		// settlement while honouring tokens for invoices nobody paid.
		if strictVerification {
			return nil, fmt.Errorf("strict verification needs " +
				"invoice tracking, with an invoice client " +
				"that can list and subscribe to its invoices")
		}

		// The settlement callback is kept: it fires from
		// VerifyInvoiceStatus once a credential has proven payment.
		if challenger.onSettled != nil {
			reason := "Invoice tracking is turned off"
			if !tracksInvoices(client) {
				reason = "Invoice client cannot track invoice " +
					"state"
			}
			log.Infof("%s, so settlements will be recorded when a "+
				"paid credential is first presented", reason)
		}
	}

	// If a settlement callback is set, create an unbounded concurrent
	// queue for settlement processing.
	if challenger.onSettled != nil {
		challenger.settlementQueue = queue.NewConcurrentQueue(100)
		challenger.settlementQueue.Start()
	}

	err := challenger.Start()
	if err != nil {
		if challenger.settlementQueue != nil {
			challenger.settlementQueue.Stop()
		}

		return nil, fmt.Errorf("unable to start challenger: %w", err)
	}

	return challenger, nil
}

// Start starts the challenger's main work which is to keep track of all
// invoices and their states. For that the backing lnd node is queried for all
// invoices on startup and a subscription to all subsequent invoice updates
// is created.
//
// Without strict verification, invoices are tracked only if there is a
// settlement callback, and then in the background: Start does not wait for
// lnd and does not fail because of it.
func (l *LndChallenger) Start() error {
	// A client that cannot track invoices has no stream to read and no
	// history to reconcile. All it needs is the worker that drains
	// settlements queued by verified credentials.
	if l.untracked {
		if l.onSettled != nil {
			l.startSettlementWorker(nil)
		}

		return nil
	}

	// If we aren't doing strict verification and have no settlement
	// callback, we can skip invoice tracking entirely.
	if !l.strictVerify && l.onSettled == nil {
		log.Infof("Skipping invoice state tracking strict_verify=%v",
			l.strictVerify)
		return nil
	}

	// Without strict verification, invoices are only tracked to record
	// settlements. Nothing on the request path needs that, so it runs in
	// the background and is retried when lnd fails, instead of holding up
	// the start or stopping the proxy.
	if !l.strictVerify {
		l.startSettlementWorker(nil)

		ctxc, cancel := context.WithCancel(l.clientCtx())
		l.invoicesCancel = cancel

		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			defer cancel()

			l.trackSettlements(ctxc)
		}()

		return nil
	}

	// These are the default values for the subscription. In case there are
	// no invoices yet, this will instruct lnd to just send us all updates.
	// If there are existing invoices, these indices will be updated to
	// reflect the latest known invoices.
	addIndex := uint64(0)
	settleIndex := uint64(0)
	var startupSettled []lntypes.Hash

	log.Debugf("Starting LND challenger")

	// With strict verification, paginate through all existing invoices on
	// startup. This lets us seed the state cache and reconcile any
	// invoices that were settled while we were offline.
	ctx := l.clientCtx()
	indexOffset := uint64(0)
	for {
		log.Debugf("Querying invoices from index %d", indexOffset)
		invoiceResp, err := l.client.ListInvoices(
			ctx, &lnrpc.ListInvoiceRequest{
				IndexOffset:    indexOffset,
				NumMaxInvoices: uint64(l.batchSize),
			},
		)
		if err != nil {
			return err
		}

		// If there are no more invoices, stop pagination.
		if len(invoiceResp.Invoices) == 0 {
			break
		}

		for _, invoice := range invoiceResp.Invoices {
			// Skip invoices that do not have a payment hash
			// populated.
			if invoice.RHash == nil {
				continue
			}

			if invoice.AddIndex > addIndex {
				addIndex = invoice.AddIndex
			}
			if invoice.SettleIndex > settleIndex {
				settleIndex = invoice.SettleIndex
			}
			hash, err := lntypes.MakeHash(invoice.RHash)
			if err != nil {
				return fmt.Errorf("error parsing invoice "+
					"hash: %v", err)
			}

			if invoice.State == lnrpc.Invoice_SETTLED &&
				l.onSettled != nil {

				startupSettled = append(startupSettled, hash)
			}

			// Skip tracking the state of canceled or expired
			// invoices.
			if invoiceIrrelevant(invoice) {
				continue
			}
			l.invoicesMtx.Lock()
			l.invoiceStates[hash] = invoice.State
			l.invoicesMtx.Unlock()
		}

		// Update the index offset for the next batch.
		indexOffset = invoiceResp.LastIndexOffset
	}
	log.Debugf("Finished querying invoices")

	// We need to be able to cancel any subscription we make.
	ctxc, cancel := context.WithCancel(l.clientCtx())
	l.invoicesCancel = cancel

	subscriptionResp, err := l.client.SubscribeInvoices(
		ctxc, &lnrpc.InvoiceSubscription{
			AddIndex:    addIndex,
			SettleIndex: settleIndex,
		},
	)
	if err != nil {
		cancel()
		return err
	}

	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer cancel()

		l.readInvoiceStream(subscriptionResp)
	}()

	// If a settlement callback is registered, start a worker goroutine
	// that processes settlements sequentially from the unbounded queue,
	// then enqueue any startup-settled invoices for reconciliation.
	if l.onSettled != nil {
		l.startSettlementWorker(startupSettled)
	}

	return nil
}

const (
	// settlementRetryMin is the first wait before invoice tracking for
	// settlements is tried again after lnd failed.
	settlementRetryMin = time.Second

	// settlementRetryMax is the longest wait between two such attempts.
	settlementRetryMax = 15 * time.Second

	// maxSettlementListPage is the most invoices asked for in one call
	// when the invoices are listed to record settlements. Only the
	// payment hashes of the settled ones are kept once a page is read,
	// so this bounds the invoices held in memory at a time, which the
	// invoice batch size, by default 100,000 invoices or more than 100
	// MiB decoded, does not. It is also how many invoices the unsettled
	// filter is asked about at a time.
	maxSettlementListPage = 1000
)

// maxSettlementsAhead is how many settlements read ahead of a missing one the
// settlement cursor remembers before it stops remembering them for the
// subscription at hand.
const maxSettlementsAhead = 100_000

// settlementCursor knows up to which settle index every settlement was seen,
// which is the index a new invoice subscription can continue from.
//
// It never moves past a missing settle index, however long it is missing: it
// may only be late, and a new subscription replays it. lnd replays every
// settle index, those of AMP payments included, so one that stays missing is
// not expected. If lnd ever fails to report one, each new subscription
// replays the settlements after it again, which the callback tolerates.
type settlementCursor struct {
	// index is the settle index up to which every settlement was seen.
	// It is zero as long as there is nothing to continue from.
	index uint64

	// ahead holds the settle indices above index that were read while a
	// lower one was still missing.
	ahead map[uint64]struct{}

	// frozen is true if too many settlements were read ahead of a missing
	// one. Until the next subscription, the cursor then only moves over
	// the missing settle index itself.
	frozen bool

	// maxAhead is the most settle indices ahead remembers.
	maxAhead int
}

// newSettlementCursor returns a cursor without an index. A zero limit means
// the default.
func newSettlementCursor(maxAhead int) *settlementCursor {
	if maxAhead <= 0 {
		maxAhead = maxSettlementsAhead
	}

	return &settlementCursor{
		maxAhead: maxAhead,
	}
}

// newSubscription forgets what was read ahead on the last subscription. The
// new one replays everything after the index.
func (c *settlementCursor) newSubscription() {
	c.ahead = nil
	c.frozen = false
}

// read notes that a settlement with the given settle index was read from a
// subscription. The index only moves over a run of settle indices without a
// gap: lnd does not always replay settlements in the order they were settled,
// so if the subscription ends halfway, a lower index than the highest one
// read can still be outstanding.
func (c *settlementCursor) read(settleIndex uint64) {
	switch {
	case settleIndex <= c.index:
		return

	// Without an index lnd replays nothing, so this settlement just
	// happened, and what was settled before it was listed.
	case c.index == 0:
		c.index = settleIndex
		return
	}

	// A frozen cursor still moves over the missing settle index itself,
	// so that a replay with more settlements ahead of it than the cursor
	// remembers gets it a step further on each subscription.
	if c.frozen {
		if settleIndex == c.index+1 {
			c.index++
		}

		return
	}

	if c.ahead == nil {
		c.ahead = make(map[uint64]struct{})
	}
	c.ahead[settleIndex] = struct{}{}

	for {
		if _, ok := c.ahead[c.index+1]; !ok {
			break
		}
		delete(c.ahead, c.index+1)
		c.index++
	}

	if len(c.ahead) > c.maxAhead {
		log.Debugf("Settle index %d was not reported by lnd, keeping "+
			"settle index %d for now", c.index+1, c.index)

		c.ahead = nil
		c.frozen = true
	}
}

// settleIndices returns the settle indices of the settlements the invoice
// reports, lowest first: its own, and those of its settled AMP payments,
// which take settle indices from the same sequence.
func settleIndices(invoice *lnrpc.Invoice) []uint64 {
	var indices []uint64
	if invoice.State == lnrpc.Invoice_SETTLED && invoice.SettleIndex > 0 {
		indices = append(indices, invoice.SettleIndex)
	}

	for _, amp := range invoice.AmpInvoiceState {
		if amp.State == lnrpc.InvoiceHTLCState_SETTLED &&
			amp.SettleIndex > 0 {

			indices = append(indices, amp.SettleIndex)
		}
	}
	slices.Sort(indices)

	return indices
}

// trackSettlements reports settled invoices to the settlement callback until
// the challenger is stopped. It is used when invoices are tracked for that
// purpose only, so a failing lnd is logged and tried again later, and never
// reported to the main error channel.
func (l *LndChallenger) trackSettlements(ctx context.Context) {
	cursor := newSettlementCursor(l.settlementsAheadLimit)

	// The retry wait can be shortened by tests. In that case the longest
	// wait must not be below the first one.
	minWait := l.settlementRetry
	if minWait <= 0 {
		minWait = settlementRetryMin
	}
	maxWait := max(settlementRetryMax, minWait)

	wait := minWait
	for {
		moved, subscribedFor, err := l.followSettlements(ctx, cursor)

		// Stop cancels the context first, so a canceled context means
		// the challenger is shutting down.
		if ctx.Err() != nil {
			return
		}

		// lnd reports most errors on the first read of a
		// subscription, anyone can make lnd deliver an added invoice
		// by asking for a challenge, and settlements replayed above a
		// missing one show nothing new. So the next attempt only
		// starts with the shortest wait again if the cursor moved, or
		// if the subscription was up for longer than the wait.
		if moved || subscribedFor >= wait {
			wait = minWait
		}

		// Settlements are not recorded while this fails, so say it
		// louder once it has failed for a while.
		logFn := log.Warnf
		if wait >= maxWait {
			logFn = log.Errorf
		}
		logFn("Tracking invoices for settlements failed, trying "+
			"again in %v: %v", wait, err)

		select {
		case <-time.After(wait):
		case <-l.quit:
			return
		}

		wait = min(wait*2, maxWait)
	}
}

// followSettlements queues the settlement callback for every settled invoice
// until lnd fails. It returns whether the cursor's index moved, and for how
// long the subscription was up.
//
// A subscription with a settle index replays the invoices settled after that
// index, so the cursor is all that is needed to continue after a failure.
// Without one, all invoices are listed first, see listSettled.
//
// A settlement may be queued more than once, which the callback has to
// tolerate.
func (l *LndChallenger) followSettlements(ctx context.Context,
	cursor *settlementCursor) (bool, time.Duration, error) {

	// The listed settlements are recorded in the background, which can
	// outlast this attempt, so it uses the context of the tracking.
	trackCtx := ctx

	// Close the subscription when this attempt is over, however it ends.
	// lnd keeps queueing invoices for a subscription that stays open and
	// is not read.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		subIndex  = cursor.index
		resumed   = subIndex != 0
		listAgain bool
	)
	if !resumed {
		// The settled invoices are only kept if the newest page has
		// one, see below.
		settled, firstPage, whole, err := l.listSettled(
			ctx, func(firstPage uint64) bool {
				return firstPage != 0
			},
		)
		if err != nil {
			return false, 0, err
		}

		switch {
		// The settled invoices are all found by this list.
		case firstPage != 0:
			l.recordSettledLater(trackCtx, settled)
			cursor.index = firstPage
			subIndex = firstPage

		// No invoice on the newest page is settled, for example after
		// many challenges that were not paid. An invoice on a page
		// that was read early can have been settled with an index
		// below the highest one of the whole list, so that index is
		// only safe once the invoices are listed again: what is
		// settled at or below it was settled before that second list
		// starts.
		default:
			subIndex = whole
			listAgain = true
		}
	}

	// The add index stays zero: invoices added while there was no
	// subscription are of no interest, and lnd would replay them.
	stream, err := l.client.SubscribeInvoices(
		ctx, &lnrpc.InvoiceSubscription{
			SettleIndex: subIndex,
		},
	)
	if err != nil {
		return false, 0, fmt.Errorf("unable to subscribe to "+
			"invoices: %w", err)
	}
	cursor.newSubscription()

	if resumed {
		log.Infof("Tracking invoices for settlements again, after "+
			"settle index %d", cursor.index)
	}

	// If no invoice was settled at all, the subscription has a settle
	// index of zero, for which lnd replays nothing. lnd may serve this
	// list before it has registered the subscription, so the first
	// invoice ever settled can be missed if it is settled in just that
	// moment. It then stays unrecorded until aperture restarts.
	if listAgain {
		settled, _, _, err := l.listSettled(
			ctx, func(uint64) bool {
				return true
			},
		)
		if err != nil {
			return false, 0, err
		}
		l.recordSettledLater(trackCtx, settled)
		cursor.index = subIndex
	}

	start := cursor.index
	subscribedAt := time.Now()
	for {
		invoice, err := stream.Recv()
		if err != nil {
			return cursor.index > start, time.Since(subscribedAt),
				fmt.Errorf("invoice subscription ended: %w", err)
		}

		if hash, ok := settledHash(invoice); ok {
			if !l.enqueueSettlements([]lntypes.Hash{hash}) {
				return false, 0, context.Canceled
			}
		}

		for _, settleIndex := range settleIndices(invoice) {
			cursor.read(settleIndex)
		}
	}
}

// listSettled reads all invoices from lnd, newest first, a page at a time. It
// returns the highest settle index among the invoices on the first page, the
// highest one of the whole list, and, if keep returns true for the first
// page's index, the payment hashes of the settled invoices. Only those hashes
// are kept from one page to the next, never the invoices.
//
// The index from the first page is safe to subscribe with: an invoice with a
// lower or equal settle index was settled before the first page was read, so
// the list finds it settled whichever page it is on, and one with a higher
// settle index is replayed by the subscription. The highest settle index of
// the whole list is not, since an invoice on a page that was already read can
// be settled before one on a page that is read later.
func (l *LndChallenger) listSettled(ctx context.Context,
	keep func(firstPage uint64) bool) ([]lntypes.Hash, uint64, uint64,
	error) {

	pageSize := maxSettlementListPage
	if l.batchSize > 0 {
		pageSize = min(l.batchSize, maxSettlementListPage)
	}

	var (
		settled     []lntypes.Hash
		firstPage   uint64
		whole       uint64
		numInvoices int
		numSettled  int
		indexOffset uint64
	)
	for page := 0; ; page++ {
		log.Debugf("Querying invoices before index %d", indexOffset)

		resp, err := l.client.ListInvoices(
			ctx, &lnrpc.ListInvoiceRequest{
				IndexOffset:    indexOffset,
				NumMaxInvoices: uint64(pageSize),
				Reversed:       true,
			},
		)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("unable to list "+
				"invoices: %w", err)
		}

		if len(resp.Invoices) == 0 {
			break
		}
		numInvoices += len(resp.Invoices)

		var pageSettled []lntypes.Hash
		for _, invoice := range resp.Invoices {
			for _, settleIndex := range settleIndices(invoice) {
				whole = max(whole, settleIndex)
				if page == 0 {
					firstPage = max(firstPage, settleIndex)
				}
			}

			if hash, ok := settledHash(invoice); ok {
				pageSettled = append(pageSettled, hash)
			}
		}
		numSettled += len(pageSettled)

		// The first page is read first, so once it is read the answer
		// is the same for every page.
		if keep(firstPage) {
			settled = append(settled, pageSettled...)
		}

		// The next page ends before the first invoice of this one.
		indexOffset = resp.FirstIndexOffset
		if indexOffset <= 1 {
			break
		}
	}

	log.Infof("Read %d invoices from lnd, %d of them settled",
		numInvoices, numSettled)

	return settled, firstPage, whole, nil
}

// recordSettledLater records the given settled invoices with recordSettled
// in the background. Asking the unsettled filter takes a database read per
// invoice, and a payment made after aperture started is not held up behind
// that: the subscription is opened and read while this runs. A settlement
// that is recorded both ways is harmless, since the callback has to
// tolerate one it already saw.
func (l *LndChallenger) recordSettledLater(ctx context.Context,
	settled []lntypes.Hash) {

	if len(settled) == 0 {
		return
	}

	// The tracking goroutine is counted in the wait group while it calls
	// this, so Stop cannot be waiting on a count of zero.
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()

		// It only fails when the challenger stops.
		_ = l.recordSettled(ctx, settled)
	}()
}

// recordSettled queues the settlement callback for those of the given
// settled invoices that the unsettled filter, if there is one, says still
// need it. The filter is asked about maxSettlementListPage invoices at a
// time. If it fails, the callback is queued for all of those: the callback
// has to tolerate a settlement it already saw, and missing one is worse.
func (l *LndChallenger) recordSettled(ctx context.Context,
	settled []lntypes.Hash) error {

	for chunk := range slices.Chunk(settled, maxSettlementListPage) {
		hashes := chunk
		if l.unsettled != nil {
			unsettled, err := l.unsettled(ctx, chunk)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()

			case err != nil:
				log.Warnf("Unable to tell which of %d settled "+
					"invoices are already recorded, "+
					"recording all of them: %v",
					len(chunk), err)

			default:
				hashes = unsettled
			}
		}

		if !l.enqueueSettlements(hashes) {
			return context.Canceled
		}
	}

	return nil
}

// enqueueSettlements queues the settlement callback for the given payment
// hashes. It returns false if the challenger is shutting down.
func (l *LndChallenger) enqueueSettlements(hashes []lntypes.Hash) bool {
	for _, hash := range hashes {
		select {
		case l.settlementQueue.ChanIn() <- hash:
		case <-l.quit:
			return false
		}
	}

	return true
}

// settledHash returns the payment hash of the invoice if it is settled and
// has one.
func settledHash(invoice *lnrpc.Invoice) (lntypes.Hash, bool) {
	// Aperture creates no AMP invoices, and some invoices like AMP
	// invoices may not have a payment hash populated.
	if invoice.State != lnrpc.Invoice_SETTLED || invoice.IsAmp ||
		invoice.RHash == nil {

		return lntypes.Hash{}, false
	}

	hash, err := lntypes.MakeHash(invoice.RHash)
	if err != nil {
		log.Errorf("Error parsing invoice hash: %v", err)
		return lntypes.Hash{}, false
	}

	return hash, true
}

// startSettlementWorker starts the goroutine that runs the settlement callback
// for each hash on the settlement queue, and enqueues the given hashes through
// it so they are processed asynchronously rather than blocking startup.
func (l *LndChallenger) startSettlementWorker(initial []lntypes.Hash) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		for {
			select {
			case item, ok := <-l.settlementQueue.ChanOut():
				if !ok {
					return
				}

				hash, valid := item.(lntypes.Hash)
				if !valid {
					continue
				}

				// A hash that could not be recorded is
				// forgotten, so the next use of its credential
				// queues it again. Without that it would stay
				// unrecorded for as long as it is remembered.
				if err := l.onSettled(hash); err != nil {
					l.forgetVerified(hash)
				}

			case <-l.quit:
				return
			}
		}
	}()

	for _, hash := range initial {
		l.settlementQueue.ChanIn() <- hash
	}
}

// maxVerifiedCache bounds the set of payment hashes remembered by the
// credential settlement path, about 5 MB when full.
const maxVerifiedCache = 65536

// settleVerified queues the settlement callback for a payment hash whose
// credential has just passed verification, at most once per hash while it is
// remembered. The write happens on the settlement worker, so a slow or failing
// database never delays the request being authenticated. A write that fails
// is queued again by the next use of the credential, see forgetVerified.
func (l *LndChallenger) settleVerified(hash lntypes.Hash) {
	l.verifiedMtx.Lock()
	if _, ok := l.verified[hash]; ok {
		l.verifiedMtx.Unlock()
		return
	}

	// Forget one hash to make room. Emptying the whole set instead would
	// queue a write for every request once more credentials than fit are
	// in use.
	if len(l.verified) >= l.verifiedLimit {
		for old := range l.verified {
			delete(l.verified, old)
			break
		}

		// A Go map does not shrink as entries are deleted, so copy
		// the set into a new map once it has turned over, to keep
		// its memory bounded.
		l.verifiedEvictions++
		if l.verifiedEvictions >= l.verifiedLimit {
			fresh := make(map[lntypes.Hash]struct{}, l.verifiedLimit)
			for h := range l.verified {
				fresh[h] = struct{}{}
			}
			l.verified = fresh
			l.verifiedEvictions = 0
		}
	}
	l.verified[hash] = struct{}{}
	l.verifiedMtx.Unlock()

	select {
	case l.settlementQueue.ChanIn() <- hash:
	case <-l.quit:
	}
}

// forgetVerified forgets a payment hash whose settlement callback failed, so
// that settleVerified queues the callback again the next time its credential
// is used. If the hash was evicted and queued again in the meantime, this
// drops the newer entry and at worst repeats an idempotent write.
func (l *LndChallenger) forgetVerified(hash lntypes.Hash) {
	l.verifiedMtx.Lock()
	delete(l.verified, hash)
	l.verifiedMtx.Unlock()
}

// readInvoiceStream reads the invoice update messages sent on the stream until
// the stream is aborted or the challenger is shutting down.
func (l *LndChallenger) readInvoiceStream(
	stream lnrpc.Lightning_SubscribeInvoicesClient) {

	for {
		// In case we receive the shutdown signal right after receiving
		// an update, we can exit early.
		select {
		case <-l.quit:
			return
		default:
		}

		// Wait for an update to arrive. This will block until either a
		// message receives, an error occurs or the underlying context
		// is canceled (which will also result in an error).
		invoice, err := stream.Recv()
		switch {

		case err == io.EOF:
			// The connection is shutting down, we can't continue
			// to function properly. Signal the error to the main
			// goroutine to force a shutdown/restart.
			select {
			case l.errChan <- err:
			case <-l.quit:
			default:
			}

			return

		case err != nil && strings.Contains(
			err.Error(), context.Canceled.Error(),
		):

			// The context has been canceled, we are shutting down.
			// So no need to forward the error to the main
			// goroutine.
			return

		case err != nil:
			log.Errorf("Received error from invoice subscription: "+
				"%v", err)

			// The connection is faulty, we can't continue to
			// function properly. Signal the error to the main
			// goroutine to force a shutdown/restart.
			select {
			case l.errChan <- err:
			case <-l.quit:
			default:
			}

			return

		default:
		}

		// Some invoices like AMP invoices may not have a payment hash
		// populated.
		if invoice.RHash == nil {
			continue
		}

		hash, err := lntypes.MakeHash(invoice.RHash)
		if err != nil {
			log.Errorf("Error parsing invoice hash: %v", err)
			return
		}

		l.invoicesMtx.Lock()
		if invoiceIrrelevant(invoice) {
			// Don't keep the state of canceled or expired invoices.
			delete(l.invoiceStates, hash)
		} else {
			l.invoiceStates[hash] = invoice.State
		}

		// Determine if we need to enqueue a settlement callback
		// before releasing the lock.
		shouldEnqueue := invoice.State == lnrpc.Invoice_SETTLED &&
			l.onSettled != nil

		// Notify conditions that listen for invoice state updates,
		// then release the lock before enqueuing to avoid blocking
		// the invoice stream reader.
		l.invoicesCond.Broadcast()
		l.invoicesMtx.Unlock()

		// Enqueue settlement outside the mutex. The
		// ConcurrentQueue is unbounded, so this send will never
		// block.
		if shouldEnqueue {
			select {
			case l.settlementQueue.ChanIn() <- hash:
			case <-l.quit:
				return
			}
		}
	}
}

// Stop shuts down the challenger.
func (l *LndChallenger) Stop() {
	if l.invoicesCancel != nil {
		l.invoicesCancel()
	}
	close(l.quit)
	l.wg.Wait()

	// Stop the settlement queue after all goroutines have exited so
	// that any pending items are drained.
	if l.settlementQueue != nil {
		l.settlementQueue.Stop()
	}
}

// defaultAddInvoiceTimeout bounds how long a challenge waits for lnd to add
// its invoice.
const defaultAddInvoiceTimeout = 10 * time.Second

// boundedInvoiceClient is an invoice client that bounds its own invoice
// requests. Its bound replaces defaultAddInvoiceTimeout, so a backend that
// needs longer to mint, such as a Wavelength wallet, keeps it, unless the
// context given to NewChallenge ends first.
type boundedInvoiceClient interface {
	// AddInvoiceTimeout returns how long the client waits for an invoice.
	AddInvoiceTimeout() time.Duration
}

// NewChallenge creates a new L402 payment challenge, returning a payment
// request (invoice) and the corresponding payment hash.
//
// NOTE: This is part of the mint.Challenger interface.
func (l *LndChallenger) NewChallenge(ctx context.Context,
	price int64) (string, lntypes.Hash, error) {

	if err := checkAmount(price); err != nil {
		log.Errorf("Refusing to create an invoice: invalid price: %v",
			err)

		return "", lntypes.ZeroHash, fmt.Errorf("invalid price: %w",
			err)
	}

	// Obtain a new invoice from lnd first. We need to know the payment hash
	// so we can add it as a caveat to the macaroon.
	invoice, err := l.genInvoiceReq(price)
	if err != nil {
		log.Errorf("Error generating invoice request: %v", err)
		return "", lntypes.ZeroHash, err
	}

	// Bound the wait for lnd, so a challenge fails instead of holding its
	// request while lnd does not answer.
	timeout := l.invoiceTimeout
	if timeout <= 0 {
		timeout = defaultAddInvoiceTimeout

		bounded, ok := l.client.(boundedInvoiceClient)
		if ok && bounded.AddInvoiceTimeout() > 0 {
			timeout = bounded.AddInvoiceTimeout()
		}
	}
	invoiceCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Keep the metadata the client sends with each call, such as the LNC
	// macaroon.
	if md, ok := metadata.FromOutgoingContext(l.clientCtx()); ok {
		invoiceCtx = metadata.NewOutgoingContext(invoiceCtx, md)
	}

	response, err := l.client.AddInvoice(invoiceCtx, invoice)
	if err != nil {
		// A requester that left is not an lnd failure.
		if errors.Is(ctx.Err(), context.Canceled) {
			log.Debugf("Invoice request cancelled: %v", err)
		} else {
			log.Errorf("Error adding invoice: %v", err)
		}

		// lnd reports its deadline as a gRPC status, which does not
		// match context.DeadlineExceeded. Say so, so a caller minting
		// several schemes does not wait on the same backend again.
		if errors.Is(invoiceCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("no invoice within %v: %w (%v)",
				timeout, context.DeadlineExceeded, err)
		}

		return "", lntypes.ZeroHash, err
	}

	paymentHash, err := lntypes.MakeHash(response.RHash)
	if err != nil {
		log.Errorf("Error parsing payment hash: %v", err)
		return "", lntypes.ZeroHash, err
	}

	return response.PaymentRequest, paymentHash, nil
}

// VerifyInvoiceStatus checks that an invoice identified by a payment
// hash has the desired status. To make sure we don't fail while the
// invoice update is still on its way, we try several times until either
// the desired status is set or the given timeout is reached.
//
// NOTE: This is part of the auth.InvoiceChecker interface.
func (l *LndChallenger) VerifyInvoiceStatus(hash lntypes.Hash,
	state lnrpc.Invoice_InvoiceState, timeout time.Duration) error {

	// If we're not doing strict verification, we can skip this check.
	if !l.strictVerify {
		// Without invoice tracking the settlement callback never
		// fires from lnd. Every caller reaches this point only after
		// checking that the presented preimage hashes to this payment
		// hash, and a preimage is normally released only by paying, so
		// record the settlement from here. Someone who can read
		// invoices on the node directly can also read the preimage of
		// an open one, so this records that a valid preimage was
		// presented, not that lnd saw the invoice paid.
		if l.untracked && state == lnrpc.Invoice_SETTLED &&
			l.onSettled != nil {

			l.settleVerified(hash)
		}

		log.Tracef("Skipping invoice state check, pay_hash=%v", hash)
		return nil
	}

	// Prevent the challenger to be shut down while we're still waiting for
	// status updates.
	l.wg.Add(1)
	defer l.wg.Done()

	var (
		condWg         sync.WaitGroup
		doneChan       = make(chan struct{})
		timeoutReached bool
		hasInvoice     bool
		invoiceState   lnrpc.Invoice_InvoiceState
	)

	// First of all, spawn a goroutine that will signal us on timeout.
	// Otherwise if a client subscribes to an update on an invoice that
	// never arrives, and there is no other activity, it would block
	// forever in the condition.
	condWg.Add(1)
	go func() {
		defer condWg.Done()

		select {
		case <-doneChan:
		case <-time.After(timeout):
		case <-l.quit:
		}

		l.invoicesCond.L.Lock()
		timeoutReached = true
		l.invoicesCond.Broadcast()
		l.invoicesCond.L.Unlock()
	}()

	// Now create the main goroutine that blocks until an update is received
	// on the condition.
	condWg.Add(1)
	go func() {
		defer condWg.Done()
		l.invoicesCond.L.Lock()

		// Block here until our condition is met or the allowed time is
		// up. The Wait() will return whenever a signal is broadcast.
		invoiceState, hasInvoice = l.invoiceStates[hash]
		//nolint:staticcheck
		for !(hasInvoice && invoiceState == state) && !timeoutReached {
			l.invoicesCond.Wait()

			// The Wait() above has re-acquired the lock so we can
			// safely access the states map.
			invoiceState, hasInvoice = l.invoiceStates[hash]
		}

		// We're now done.
		l.invoicesCond.L.Unlock()
		close(doneChan)
	}()

	// Wait until we're either done or timed out.
	condWg.Wait()

	// Interpret the result so we can return a more descriptive error than
	// just "failed".
	switch {
	case !hasInvoice:
		return fmt.Errorf("no active or settled invoice found for "+
			"hash=%v", hash)

	case invoiceState != state:
		return fmt.Errorf("invoice status not correct before timeout, "+
			"hash=%v, status=%v", hash, invoiceState)

	default:
		return nil
	}
}

// invoiceIrrelevant returns true if an invoice is nil, canceled or non-settled
// and expired.
func invoiceIrrelevant(invoice *lnrpc.Invoice) bool {
	if invoice == nil || invoice.State == lnrpc.Invoice_CANCELED {
		return true
	}

	creation := time.Unix(invoice.CreationDate, 0)
	expiration := creation.Add(time.Duration(invoice.Expiry) * time.Second)
	expired := time.Now().After(expiration)

	notSettled := invoice.State == lnrpc.Invoice_OPEN ||
		invoice.State == lnrpc.Invoice_ACCEPTED

	return expired && notSettled
}

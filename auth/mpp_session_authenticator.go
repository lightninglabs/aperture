package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/aperture/mint"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/neutrino/cache/lru"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
)

const (
	// defaultDepositMultiplier is the default number of service units per
	// deposit.
	defaultDepositMultiplier = 20

	// defaultIdleTimeout is the default idle timeout for sessions.
	defaultIdleTimeout = 5 * time.Minute

	// defaultCloseWait bounds how long a close waits for the session's
	// requests to settle.
	defaultCloseWait = 5 * time.Second

	// closeWriteTimeout bounds the store write that closes a session once
	// the close has waited for its requests.
	closeWriteTimeout = 10 * time.Second

	// sessionStatusOpen is the status string for an open session.
	sessionStatusOpen = "open"
)

// MPPSessionAuthenticator is an authenticator that implements the Payment HTTP
// Authentication Scheme for the Lightning "session" intent. It manages prepaid
// sessions with deposit, bearer, top-up, and close operations.
type MPPSessionAuthenticator struct {
	// challenger creates new Lightning invoices for deposit challenges.
	challenger mint.Challenger

	// checker verifies that invoices have been settled.
	checker InvoiceChecker

	// sessionStore persists session state.
	sessionStore SessionStore

	// paymentSender sends Lightning payments for session refunds.
	paymentSender PaymentSender

	// realm is the protection space identifier used in challenges.
	realm string

	// hmacSecret is the server secret for HMAC-SHA256 challenge binding.
	hmacSecret []byte

	// network identifies the Lightning Network.
	network string

	// depositMultiplier is the number of service units per deposit.
	depositMultiplier int

	// idleTimeout is the idle timeout for open sessions.
	idleTimeout time.Duration

	// chainParams identifies the Bitcoin network for BOLT11 decoding.
	chainParams *chaincfg.Params

	// closeResults caches refund outcomes from close actions keyed by
	// sessionID so ReceiptHeader can include the correct refund data.
	// The LRU cache bounds memory usage — old entries are evicted when
	// capacity is reached, preventing leaks if ReceiptHeader is never
	// called (e.g., connection drops).
	closeResults *lru.Cache[string, *closeResult]

	// requests counts each session's charged requests that are still in
	// flight, so a close can wait for them to settle.
	requests *sessionRequests

	// closeWait bounds how long a close waits for the session's requests
	// to settle.
	closeWait time.Duration
}

// A close waits for the session's charged requests to settle.
var _ SessionRequestTracker = (*MPPSessionAuthenticator)(nil)

// closeResult stores the outcome of a session close for receipt generation.
type closeResult struct {
	sessionID    string
	refundSats   int64
	refundStatus string
}

// Size returns the size of the close result for the LRU cache. Each entry
// counts as 1 unit since we bound by count, not bytes.
//
// NOTE: This implements the cache.Value interface.
func (c *closeResult) Size() (uint64, error) {
	return 1, nil
}

const (
	// maxCloseResults is the maximum number of close results to cache.
	// This bounds memory usage in case ReceiptHeader is never called.
	maxCloseResults = 1000
)

// Compile-time interface checks.
var _ Authenticator = (*MPPSessionAuthenticator)(nil)
var _ ReceiptProvider = (*MPPSessionAuthenticator)(nil)
var _ PricedChallenger = (*MPPSessionAuthenticator)(nil)
var _ SessionSettler = (*MPPSessionAuthenticator)(nil)

// MPPSessionConfig holds the configuration for the session authenticator.
type MPPSessionConfig struct {
	Challenger        mint.Challenger
	Checker           InvoiceChecker
	SessionStore      SessionStore
	PaymentSender     PaymentSender
	Realm             string
	HMACSecret        []byte
	Network           string
	DepositMultiplier int
	IdleTimeout       time.Duration
}

// NewMPPSessionAuthenticator creates a new session intent authenticator.
func NewMPPSessionAuthenticator(
	cfg *MPPSessionConfig) *MPPSessionAuthenticator {

	multiplier := cfg.DepositMultiplier
	if multiplier <= 0 {
		multiplier = defaultDepositMultiplier
	}

	timeout := cfg.IdleTimeout
	if timeout <= 0 {
		timeout = defaultIdleTimeout
	}

	return &MPPSessionAuthenticator{
		challenger:        cfg.Challenger,
		checker:           cfg.Checker,
		sessionStore:      cfg.SessionStore,
		paymentSender:     cfg.PaymentSender,
		realm:             cfg.Realm,
		hmacSecret:        cfg.HMACSecret,
		network:           cfg.Network,
		depositMultiplier: multiplier,
		idleTimeout:       timeout,
		chainParams:       networkToChainParams(cfg.Network),
		closeResults: lru.NewCache[string, *closeResult](
			maxCloseResults,
		),
		requests:  newSessionRequests(),
		closeWait: defaultCloseWait,
	}
}

// Scheme returns the authentication scheme identifier for the MPP session
// authenticator.
//
// NOTE: This implements the SchemeTagged interface.
func (a *MPPSessionAuthenticator) Scheme() string {
	return AuthSchemeMPP
}

// Accept returns whether the header contains a valid Payment credential for
// the Lightning session intent.
//
// NOTE: This is part of the Authenticator interface.
func (a *MPPSessionAuthenticator) Accept(header *http.Header,
	serviceName string) bool {

	cred, err := mpp.ParseCredential(header)
	if err != nil {
		return false
	}

	// Only handle Lightning session intent.
	if cred.Challenge.Method != mpp.MethodLightning ||
		cred.Challenge.Intent != mpp.IntentSession {

		return false
	}

	// Every action verifies the challenge HMAC in its handler. Check the
	// resource it covers here first so a challenge priced for one resource
	// cannot be spent on another.
	if err := verifyMPPChallengeBinding(
		cred.Challenge.Opaque, serviceName,
	); err != nil {
		log.Debugf("MPP Session: Challenge resource verification failed: %v",
			err)
		return false
	}

	// Decode the session payload to determine the action.
	var payload mpp.SessionPayload
	if err := json.Unmarshal(cred.Payload, &payload); err != nil {
		log.Debugf("MPP Session: Failed to decode payload: %v", err)
		return false
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), 10*time.Second,
	)
	defer cancel()

	switch payload.Action {
	case mpp.SessionActionOpen:
		return a.handleOpen(ctx, cred, &payload)

	case mpp.SessionActionBearer:
		return a.handleBearer(ctx, cred, &payload)

	case mpp.SessionActionTopUp:
		return a.handleTopUp(ctx, cred, &payload)

	case mpp.SessionActionClose:
		return a.handleClose(ctx, cred, &payload)

	default:
		log.Debugf("MPP Session: Unknown action: %s", payload.Action)
		return false
	}
}

// handleOpen verifies an open action credential and creates a new session.
func (a *MPPSessionAuthenticator) handleOpen(ctx context.Context,
	cred *mpp.Credential, payload *mpp.SessionPayload) bool {

	// Verify challenge HMAC binding.
	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		log.Debugf("MPP Session: Challenge ID verification failed " +
			"for open")
		return false
	}

	// Check expiry.
	if cred.Challenge.Expires != "" {
		expiresAt, err := time.Parse(
			time.RFC3339, cred.Challenge.Expires,
		)
		if err != nil || time.Now().After(expiresAt) {
			log.Debugf("MPP Session: Challenge expired for open")
			return false
		}
	}

	// Parse preimage.
	preimage, err := lntypes.MakePreimageFromStr(payload.Preimage)
	if err != nil {
		log.Debugf("MPP Session: Invalid preimage hex: %v", err)
		return false
	}

	// Decode the session request to get the payment hash.
	var sessReq mpp.SessionRequest
	if err := mpp.DecodeRequest(
		cred.Challenge.Request, &sessReq,
	); err != nil {
		log.Debugf("MPP Session: Failed to decode request: %v", err)
		return false
	}

	paymentHash, err := lntypes.MakeHashFromStr(sessReq.PaymentHash)
	if err != nil {
		log.Debugf("MPP Session: Invalid payment hash: %v", err)
		return false
	}

	// Verify SHA256(preimage) == paymentHash.
	if !preimage.Matches(paymentHash) {
		log.Debugf("MPP Session: Preimage mismatch for open")
		return false
	}

	// Verify invoice settled.
	err = a.checker.VerifyInvoiceStatus(
		paymentHash, lnrpc.Invoice_SETTLED,
		DefaultInvoiceLookupTimeout,
	)
	if err != nil {
		log.Debugf("MPP Session: Invoice not settled for open: %v",
			err)
		return false
	}

	// Validate return invoice is a valid BOLT11 invoice with no
	// encoded amount per the spec.
	if payload.ReturnInvoice == "" {
		log.Debugf("MPP Session: Missing return invoice for open")
		return false
	}
	inv, err := zpay32.Decode(
		payload.ReturnInvoice, a.chainParams,
	)
	if err != nil {
		log.Debugf("MPP Session: Invalid return invoice: %v", err)
		return false
	}
	if inv.MilliSat != nil {
		log.Debugf("MPP Session: Return invoice must not have " +
			"an encoded amount")
		return false
	}

	// Reject already-expired return invoices so the refund on close has
	// a chance of succeeding.
	invoiceExpiry := inv.Timestamp.Add(inv.Expiry())
	if time.Now().After(invoiceExpiry) {
		log.Debugf("MPP Session: Return invoice already expired "+
			"at %v", invoiceExpiry)
		return false
	}

	// Parse deposit amount from the request.
	var depositSats int64
	if sessReq.DepositAmount != "" {
		depositSats, err = strconv.ParseInt(
			sessReq.DepositAmount, 10, 64,
		)
		if err != nil {
			log.Debugf("MPP Session: Invalid deposit amount: %v",
				err)
			return false
		}
	}

	// Create the session. The store claims the deposit payment hash as part
	// of the same write, which is what keeps this deposit from being
	// re-presented later as a top-up: the session ID colliding on a
	// repeated open is not on its own enough, since the action a credential
	// names lives in the payload the challenge HMAC does not cover.
	sessionID := hex.EncodeToString(paymentHash[:])
	session := &Session{
		SessionID:     sessionID,
		PaymentHash:   paymentHash,
		DepositSats:   depositSats,
		ReturnInvoice: payload.ReturnInvoice,
		Status:        "open",
	}

	if err := a.sessionStore.CreateSession(ctx, session); err != nil {
		log.Errorf("MPP Session: Failed to create session: %v", err)
		return false
	}

	log.Infof("MPP Session: Opened session %s with deposit %d sats",
		sessionID, depositSats)
	return true
}

// handleBearer verifies a bearer action credential against an existing
// session.
func (a *MPPSessionAuthenticator) handleBearer(ctx context.Context,
	cred *mpp.Credential, payload *mpp.SessionPayload) bool {

	// Verify challenge HMAC binding.
	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		log.Debugf("MPP Session: Challenge ID verification " +
			"failed for bearer")
		return false
	}

	// Check expiry.
	if cred.Challenge.Expires != "" {
		expiresAt, err := time.Parse(
			time.RFC3339, cred.Challenge.Expires,
		)
		if err != nil || time.Now().After(expiresAt) {
			log.Debugf("MPP Session: Challenge expired " +
				"for bearer")
			return false
		}
	}

	if payload.SessionID == "" || payload.Preimage == "" {
		log.Debugf("MPP Session: Missing sessionId or preimage " +
			"for bearer")
		return false
	}

	// Look up session.
	session, err := a.sessionStore.GetSession(ctx, payload.SessionID)
	if err != nil {
		log.Debugf("MPP Session: Session not found: %v", err)
		return false
	}

	if session.Status != sessionStatusOpen {
		log.Debugf("MPP Session: Session %s is closed",
			payload.SessionID)
		return false
	}

	// Verify preimage matches session payment hash.
	preimage, err := lntypes.MakePreimageFromStr(payload.Preimage)
	if err != nil {
		log.Debugf("MPP Session: Invalid preimage: %v", err)
		return false
	}

	if !preimage.Matches(session.PaymentHash) {
		log.Debugf("MPP Session: Preimage mismatch for bearer")
		return false
	}

	// Deduct the service price from the session balance. The price is
	// embedded in the challenge request's amount field.
	var sessReq mpp.SessionRequest
	if err := mpp.DecodeRequest(
		cred.Challenge.Request, &sessReq,
	); err != nil {
		log.Debugf("MPP Session: Failed to decode bearer "+
			"request: %v", err)
		return false
	}

	price, err := strconv.ParseInt(sessReq.Amount, 10, 64)
	if err != nil || price <= 0 {
		log.Debugf("MPP Session: Invalid price in bearer "+
			"request: %v", err)
		return false
	}

	// Count the request before charging it. A close that starts later
	// waits for it to settle. One that started earlier refuses it here, or
	// has closed the session already, and the store charges only open
	// sessions.
	if !a.requests.begin(payload.SessionID) {
		log.Debugf("MPP Session: Session %s is closing",
			payload.SessionID)
		return false
	}
	charged := false
	defer func() {
		if !charged {
			a.requests.end(payload.SessionID)
		}
	}()

	if err := a.sessionStore.DeductSessionBalance(
		ctx, payload.SessionID, price,
	); err != nil {
		log.Debugf("MPP Session: Insufficient balance for "+
			"session %s: %v", payload.SessionID, err)
		return false
	}

	log.Tracef("MPP Session: Bearer accepted for session %s "+
		"(deducted %d sats)", payload.SessionID, price)

	// The request stays counted until the proxy reports it done through
	// EndSessionRequest.
	charged = true

	return true
}

// handleTopUp verifies a top-up action credential and adds funds to the
// session.
func (a *MPPSessionAuthenticator) handleTopUp(ctx context.Context,
	cred *mpp.Credential, payload *mpp.SessionPayload) bool {

	// Verify challenge HMAC binding for the top-up challenge.
	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		log.Debugf("MPP Session: Challenge ID verification failed " +
			"for topUp")
		return false
	}

	// Check expiry.
	if cred.Challenge.Expires != "" {
		expiresAt, err := time.Parse(
			time.RFC3339, cred.Challenge.Expires,
		)
		if err != nil || time.Now().After(expiresAt) {
			log.Debugf("MPP Session: Challenge expired for topUp")
			return false
		}
	}

	if payload.SessionID == "" || payload.TopUpPreimage == "" {
		log.Debugf("MPP Session: Missing sessionId or " +
			"topUpPreimage for topUp")
		return false
	}

	// Verify session exists and is open.
	session, err := a.sessionStore.GetSession(ctx, payload.SessionID)
	if err != nil {
		log.Debugf("MPP Session: Session not found for topUp: %v",
			err)
		return false
	}
	if session.Status != sessionStatusOpen {
		log.Debugf("MPP Session: Session %s is closed for topUp",
			payload.SessionID)
		return false
	}

	// Verify the top-up preimage against the challenge's payment hash.
	topUpPreimage, err := lntypes.MakePreimageFromStr(
		payload.TopUpPreimage,
	)
	if err != nil {
		log.Debugf("MPP Session: Invalid topUp preimage: %v", err)
		return false
	}

	var sessReq mpp.SessionRequest
	if err := mpp.DecodeRequest(
		cred.Challenge.Request, &sessReq,
	); err != nil {
		log.Debugf("MPP Session: Failed to decode topUp request: %v",
			err)
		return false
	}

	topUpHash, err := lntypes.MakeHashFromStr(sessReq.PaymentHash)
	if err != nil {
		log.Debugf("MPP Session: Invalid topUp payment hash: %v",
			err)
		return false
	}

	if !topUpPreimage.Matches(topUpHash) {
		log.Debugf("MPP Session: TopUp preimage mismatch")
		return false
	}

	// Verify top-up invoice settled.
	err = a.checker.VerifyInvoiceStatus(
		topUpHash, lnrpc.Invoice_SETTLED,
		DefaultInvoiceLookupTimeout,
	)
	if err != nil {
		log.Debugf("MPP Session: TopUp invoice not settled: %v", err)
		return false
	}

	// Parse top-up amount.
	var topUpSats int64
	if sessReq.DepositAmount != "" {
		topUpSats, err = strconv.ParseInt(
			sessReq.DepositAmount, 10, 64,
		)
		if err != nil {
			log.Debugf("MPP Session: Invalid topUp amount: %v",
				err)
			return false
		}
	}

	// Credit the balance, but only if this payment has not been credited
	// already. Everything checked so far is a property of the payment
	// rather than of this request: the preimage hashes to the payment hash
	// forever, the challenge HMAC is stateless by design, and a settled
	// invoice stays settled. None of it can tell a first presentation of a
	// credential from its thousandth, so the store is where the once-only
	// property has to live, in the same transaction as the balance change.
	outcome, err := a.sessionStore.CreditSession(
		ctx, payload.SessionID, topUpHash, topUpSats,
	)
	if err != nil {
		log.Errorf("MPP Session: Failed to credit topUp: %v", err)
		return false
	}

	switch outcome {
	case CreditApplied:
		log.Infof("MPP Session: TopUp %d sats to session %s",
			topUpSats, payload.SessionID)

		return true

	case CreditReplayed:
		// This payment already funded this session. An honest client
		// whose top-up response was lost resends the identical
		// credential, and the balance it is asking for is already
		// there, so the request proceeds: refusing it would push the
		// client towards paying a second invoice for a top-up it has
		// had all along. It is also what a deliberate replay looks
		// like, which costs the seller nothing, because no satoshis
		// move either way.
		log.Infof("MPP Session: TopUp payment %v was already credited "+
			"to session %s, treating as a retry and crediting "+
			"nothing further", topUpHash, payload.SessionID)

		return true

	case CreditForeign:
		// The payment behind this credential funded some other
		// session. No honest client does that, so it is refused rather
		// than waved through.
		log.Warnf("MPP Session: Refusing topUp of session %s: payment "+
			"%v has already been credited to a different session",
			payload.SessionID, topUpHash)

		return false

	default:
		log.Errorf("MPP Session: Unknown credit outcome %d for "+
			"session %s", outcome, payload.SessionID)

		return false
	}
}

// handleClose verifies a close action credential and initiates the refund.
func (a *MPPSessionAuthenticator) handleClose(ctx context.Context,
	cred *mpp.Credential, payload *mpp.SessionPayload) bool {

	// Verify challenge HMAC binding.
	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		log.Debugf("MPP Session: Challenge ID verification " +
			"failed for close")
		return false
	}

	// Check expiry.
	if cred.Challenge.Expires != "" {
		expiresAt, err := time.Parse(
			time.RFC3339, cred.Challenge.Expires,
		)
		if err != nil || time.Now().After(expiresAt) {
			log.Debugf("MPP Session: Challenge expired " +
				"for close")
			return false
		}
	}

	if payload.SessionID == "" || payload.Preimage == "" {
		log.Debugf("MPP Session: Missing sessionId or preimage " +
			"for close")
		return false
	}

	// Look up session to verify preimage before closing.
	session, err := a.sessionStore.GetSession(ctx, payload.SessionID)
	if err != nil {
		log.Debugf("MPP Session: Session not found for close: %v",
			err)
		return false
	}

	if session.Status != sessionStatusOpen {
		log.Debugf("MPP Session: Session %s already closed",
			payload.SessionID)
		return false
	}

	// Verify preimage.
	preimage, err := lntypes.MakePreimageFromStr(payload.Preimage)
	if err != nil {
		log.Debugf("MPP Session: Invalid preimage for close: %v",
			err)
		return false
	}

	if !preimage.Matches(session.PaymentHash) {
		log.Debugf("MPP Session: Preimage mismatch for close")
		return false
	}

	// The session store only settles open sessions, so the cost of a
	// request still in flight when the session closes would never count
	// toward the refund. Stop the session's requests, refuse new ones, and
	// wait a bounded time for the stopped ones to settle.
	drained, ok := a.requests.startClose(payload.SessionID)
	if !ok {
		log.Debugf("MPP Session: Session %s is already closing",
			payload.SessionID)
		return false
	}
	closed := false
	defer func() {
		a.requests.finishClose(payload.SessionID, closed)
	}()

	wait := time.NewTimer(a.closeWait)
	select {
	case <-drained:
	case <-wait.C:
		log.Warnf("MPP Session: Closing session %s with requests "+
			"that did not settle within %v, their settlements "+
			"will not count", payload.SessionID, a.closeWait)
	}
	wait.Stop()

	// Atomically close the session and get the remaining balance. This
	// prevents the TOCTOU race where a concurrent bearer request could
	// deduct balance between a separate GetSession and CloseSession. The
	// wait may have used up most of Accept's context, so the close gets
	// its own deadline.
	closeCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), closeWriteTimeout,
	)
	defer cancel()
	refundSats, err := a.sessionStore.CloseSessionAndGetBalance(
		closeCtx, payload.SessionID,
	)
	if err != nil {
		log.Errorf("MPP Session: Failed to close session: %v", err)
		return false
	}
	closed = true

	// A session closed with nothing left needs no refund and gets no
	// attempt, which the spec spells "skipped". Caching it up front also
	// means the common case never reads the in-flight status below.
	if refundSats == 0 {
		_, _ = a.closeResults.Put(payload.SessionID, &closeResult{
			sessionID:    payload.SessionID,
			refundSats:   0,
			refundStatus: mpp.RefundStatusSkipped,
		})

		log.Infof("MPP Session: Closed session %s with nothing to "+
			"refund", payload.SessionID)

		return true
	}

	// Cache an initial close result for ReceiptHeader immediately so the
	// HTTP response can proceed. The refund runs asynchronously, so this is
	// the status a receipt written before the payment resolves carries.
	//
	// It is deliberately the pessimistic one. The spec admits only three
	// values, none of which means "still trying", and of those only
	// "failed" is safe to be wrong about: a receipt that claimed success
	// for a payment still in flight would tell the buyer their money is
	// back when it may never arrive. The buyer keeps the return invoice
	// either way, so a refund that lands after the receipt costs them
	// nothing, while a receipt that lies costs them the ability to notice.
	_, _ = a.closeResults.Put(payload.SessionID, &closeResult{
		sessionID:    payload.SessionID,
		refundSats:   refundSats,
		refundStatus: mpp.RefundStatusFailed,
	})

	// Fire the refund asynchronously so the close response isn't blocked
	// by LN payment routing (which can take many seconds).
	if a.paymentSender != nil {
		go func() {
			// Use a dedicated context with a generous timeout
			// for payment routing, independent of the HTTP
			// handler's context.
			refundCtx, cancel := context.WithTimeout(
				context.Background(), 60*time.Second,
			)
			defer cancel()

			_, err := a.paymentSender.SendPayment(
				refundCtx, session.ReturnInvoice,
				refundSats,
			)

			status := mpp.RefundStatusSucceeded
			if err != nil {
				log.Errorf("MPP Session: Refund failed "+
					"for session %s (%d sats): %v",
					payload.SessionID, refundSats,
					err)
				status = mpp.RefundStatusFailed
			} else {
				log.Infof("MPP Session: Refunded %d "+
					"sats to session %s",
					refundSats, payload.SessionID)
			}

			// Update the cached result with the final status.
			_, _ = a.closeResults.Put(
				payload.SessionID, &closeResult{
					sessionID:    payload.SessionID,
					refundSats:   refundSats,
					refundStatus: status,
				},
			)
		}()
	} else {
		// PaymentSender not configured, can't refund. The cached
		// status is already "failed", which is the truthful answer: the
		// buyer's balance is held by the server with no way out.
		log.Warnf("MPP Session: No payment sender configured, "+
			"cannot refund %d sats for session %s",
			refundSats, payload.SessionID)
	}

	log.Infof("MPP Session: Closed session %s (refund=%d sats)",
		payload.SessionID, refundSats)
	return true
}

// FreshChallengeHeader returns a WWW-Authenticate: Payment header containing a
// session challenge with a fresh deposit invoice.
//
// NOTE: This is part of the Authenticator interface.
func (a *MPPSessionAuthenticator) FreshChallengeHeader(ctx context.Context,
	serviceName string, servicePrice int64) (http.Header, error) {

	return a.FreshChallengeHeaderWithPrices(
		ctx, serviceName, ChallengePrices{Charge: servicePrice},
	)
}

// FreshChallengeHeaderWithPrices returns a WWW-Authenticate: Payment header
// containing a session challenge priced with the session-aware quote when one
// is available.
//
// The unit price a session advertises is the estimated cost of one request, not
// the price of a one-shot purchase. On a metered service those differ by orders
// of magnitude, since a one-shot purchase buys a whole token bundle, so quoting
// the charge price here would make every bearer request cost a bundle and empty
// the deposit on its first call.
//
// NOTE: This is part of the PricedChallenger interface.
func (a *MPPSessionAuthenticator) FreshChallengeHeaderWithPrices(
	ctx context.Context, serviceName string,
	prices ChallengePrices) (http.Header, error) {

	servicePrice := prices.SessionUnit
	if servicePrice <= 0 {
		servicePrice = prices.Charge
	}

	// Compute deposit amount with overflow check.
	mult := int64(a.depositMultiplier)
	if servicePrice > 0 && mult > math.MaxInt64/servicePrice {
		return nil, fmt.Errorf("MPP Session: deposit overflow: "+
			"price=%d multiplier=%d", servicePrice, mult)
	}
	depositSats := servicePrice * mult

	// A pricer that has an opinion about the deposit overrides the
	// multiplier, since it is the one that knows how many requests a
	// session needs to hold to be worth opening.
	if prices.SessionDeposit > 0 {
		depositSats = prices.SessionDeposit
	}

	// Create a deposit invoice.
	paymentRequest, paymentHash, err := a.challenger.NewChallenge(
		ctx, depositSats,
	)
	if err != nil {
		return nil, fmt.Errorf("MPP Session: failed to create "+
			"deposit invoice: %w", err)
	}

	// Build the session request.
	sessReq := &mpp.SessionRequest{
		Amount:         strconv.FormatInt(servicePrice, 10),
		Currency:       mpp.CurrencySat,
		DepositInvoice: paymentRequest,
		PaymentHash:    hex.EncodeToString(paymentHash[:]),
		DepositAmount:  strconv.FormatInt(depositSats, 10),
		IdleTimeout: strconv.FormatInt(
			int64(a.idleTimeout.Seconds()), 10,
		),
	}

	encodedRequest, err := mpp.EncodeRequest(sessReq)
	if err != nil {
		return nil, fmt.Errorf("MPP Session: failed to encode "+
			"request: %w", err)
	}

	opaque, err := encodeMPPChallengeBinding(serviceName)
	if err != nil {
		return nil, err
	}

	expires := time.Now().Add(DefaultChallengeExpiry).UTC().Format(
		time.RFC3339,
	)
	params := &mpp.ChallengeParams{
		Realm:   a.realm,
		Method:  mpp.MethodLightning,
		Intent:  mpp.IntentSession,
		Request: encodedRequest,
		Expires: expires,
		Opaque:  opaque,
	}
	params.ID = mpp.ComputeChallengeID(a.hmacSecret, params)

	header := make(http.Header)
	mpp.SetChallengeHeader(header, params)

	log.Debugf("MPP Session: Created session challenge with deposit "+
		"%d sats, payment hash %x", depositSats, paymentHash[:])

	return header, nil
}

// ReceiptHeader returns a Payment-Receipt header for a successfully
// authenticated session request.
//
// NOTE: This is part of the ReceiptProvider interface.
func (a *MPPSessionAuthenticator) ReceiptHeader(header *http.Header,
	serviceName string) http.Header {

	cred, err := mpp.ParseCredential(header)
	if err != nil {
		return nil
	}

	// Only produce receipts for session credentials, mirroring the guard
	// in Accept. A charge credential would otherwise decode into an empty
	// session payload and yield a receipt with no reference.
	if cred.Challenge.Method != mpp.MethodLightning ||
		cred.Challenge.Intent != mpp.IntentSession {

		return nil
	}

	var payload mpp.SessionPayload
	if err := json.Unmarshal(cred.Payload, &payload); err != nil {
		return nil
	}

	// Only attest to a credential that actually authenticated this request.
	// See verifyReceiptCredential for what that means per action.
	if !a.verifyReceiptCredential(cred, &payload, serviceName) {
		return nil
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// For close actions, include refund information in a SessionReceipt.
	if payload.Action == mpp.SessionActionClose {
		sessReceipt := &mpp.SessionReceipt{
			Method:    mpp.MethodLightning,
			Reference: payload.SessionID,
			Status:    mpp.ReceiptStatusSuccess,
			Timestamp: now,
		}

		// Retrieve the cached close result for this session. The
		// LRU cache naturally evicts old entries, so there is no
		// need for explicit deletion.
		cr, err := a.closeResults.Get(payload.SessionID)
		if err == nil {
			sessReceipt.RefundSats = cr.refundSats
			sessReceipt.RefundStatus = cr.refundStatus
		}

		receiptHeader := make(http.Header)
		data, err := json.Marshal(sessReceipt)
		if err != nil {
			log.Errorf("MPP Session: Failed to marshal "+
				"session receipt: %v", err)
			return nil
		}
		receiptHeader.Set(
			mpp.HeaderPaymentReceipt,
			mpp.Base64URLEncode(data),
		)
		return receiptHeader
	}

	// For non-close actions, use a standard receipt.
	receipt := &mpp.Receipt{
		Status:      mpp.ReceiptStatusSuccess,
		Method:      mpp.MethodLightning,
		Timestamp:   now,
		ChallengeID: cred.Challenge.ID,
	}

	switch payload.Action {
	case mpp.SessionActionOpen:
		var sessReq mpp.SessionRequest
		if err := mpp.DecodeRequest(
			cred.Challenge.Request, &sessReq,
		); err == nil {
			receipt.Reference = sessReq.PaymentHash
		}
	case mpp.SessionActionBearer, mpp.SessionActionTopUp:
		receipt.Reference = payload.SessionID
	}

	receiptHeader := make(http.Header)
	if err := mpp.SetReceiptHeader(receiptHeader, receipt); err != nil {
		log.Errorf("MPP Session: Failed to set receipt header: %v",
			err)
		return nil
	}

	return receiptHeader
}

// verifyReceiptCredential reports whether a session credential carries the
// proofs Accept demanded for its action, without repeating any state change.
// A request can carry credentials for several schemes, and only one of them
// needs to have authenticated it, so a receipt must not be stamped from a
// credential that merely parses. The challenge must be one this server minted
// for this resource, and the preimage must match the payment hash it is tied
// to: the challenge's own hash for open and topUp, the session's deposit hash
// for bearer and close. A closed session still verifies, since a close
// credential is only receipted after the close has run.
func (a *MPPSessionAuthenticator) verifyReceiptCredential(cred *mpp.Credential,
	payload *mpp.SessionPayload, serviceName string) bool {

	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		return false
	}
	if err := verifyMPPChallengeBinding(
		cred.Challenge.Opaque, serviceName,
	); err != nil {
		return false
	}

	switch payload.Action {
	case mpp.SessionActionOpen, mpp.SessionActionTopUp:
		preimageStr := payload.Preimage
		if payload.Action == mpp.SessionActionTopUp {
			preimageStr = payload.TopUpPreimage
		}

		var sessReq mpp.SessionRequest
		if err := mpp.DecodeRequest(
			cred.Challenge.Request, &sessReq,
		); err != nil {
			return false
		}

		hash, err := lntypes.MakeHashFromStr(sessReq.PaymentHash)
		if err != nil {
			return false
		}
		preimage, err := lntypes.MakePreimageFromStr(preimageStr)

		return err == nil && preimage.Matches(hash)

	case mpp.SessionActionBearer, mpp.SessionActionClose:
		if payload.SessionID == "" {
			return false
		}

		ctx, cancel := context.WithTimeout(
			context.Background(), 10*time.Second,
		)
		defer cancel()

		session, err := a.sessionStore.GetSession(
			ctx, payload.SessionID,
		)
		if err != nil {
			return false
		}
		preimage, err := lntypes.MakePreimageFromStr(payload.Preimage)

		return err == nil && preimage.Matches(session.PaymentHash)

	default:
		return false
	}
}

// BearerSessionID returns the session a bearer credential in the header draws
// against, along with the per-unit amount its challenge quoted, which is what
// handleBearer has already deducted from the balance.
//
// The credential is verified here rather than assumed good, even though Accept
// has already run. A request can carry credentials for several schemes at once
// and only one of them needs to have been the one that authenticated it, so a
// caller holding a valid L402 token could otherwise attach an unverified
// session credential naming somebody else's session and have this request's
// cost settled against that stranger's balance. Re-running the checks costs one
// HMAC and one session read, which is cheap next to being able to spend another
// buyer's deposit.
//
// NOTE: This is part of the SessionSettler interface.
func (a *MPPSessionAuthenticator) BearerSessionID(ctx context.Context,
	header *http.Header) (string, int64, error) {

	payload, charged, ok := a.parseBearer(header)
	if !ok {
		return "", 0, ErrNoSessionBearer
	}

	// The session ID rides in the payload, which the challenge HMAC does
	// not cover, so possession of the deposit preimage is what ties this
	// credential to that session. It is the same proof handleBearer
	// demands.
	session, err := a.sessionStore.GetSession(ctx, payload.SessionID)
	if err != nil {
		return "", 0, fmt.Errorf("unable to look up session %s: %w",
			payload.SessionID, err)
	}
	if session.Status != sessionStatusOpen {
		return "", 0, fmt.Errorf("session %s is %s", payload.SessionID,
			session.Status)
	}

	preimage, err := lntypes.MakePreimageFromStr(payload.Preimage)
	if err != nil || !preimage.Matches(session.PaymentHash) {
		return "", 0, fmt.Errorf("bearer preimage does not match "+
			"session %s", payload.SessionID)
	}

	return payload.SessionID, charged, nil
}

// parseBearer parses a bearer credential this server minted the challenge for,
// and returns its payload and the amount its challenge quoted. It reads no
// state, so it does not prove the credential belongs to the session it names.
func (a *MPPSessionAuthenticator) parseBearer(
	header *http.Header) (*mpp.SessionPayload, int64, bool) {

	cred, err := mpp.ParseCredential(header)
	if err != nil {
		return nil, 0, false
	}

	if cred.Challenge.Method != mpp.MethodLightning ||
		cred.Challenge.Intent != mpp.IntentSession {

		return nil, 0, false
	}

	// The challenge has to be one this server minted, since the amount that
	// was deducted is read out of it.
	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.hmacSecret, params, cred.Challenge.ID) {
		return nil, 0, false
	}

	var payload mpp.SessionPayload
	if err := json.Unmarshal(cred.Payload, &payload); err != nil {
		return nil, 0, false
	}

	if payload.Action != mpp.SessionActionBearer ||
		payload.SessionID == "" || payload.Preimage == "" {

		return nil, 0, false
	}

	var sessReq mpp.SessionRequest
	if err := mpp.DecodeRequest(cred.Challenge.Request, &sessReq); err != nil {
		return nil, 0, false
	}

	charged, err := strconv.ParseInt(sessReq.Amount, 10, 64)
	if err != nil || charged < 0 {
		return nil, 0, false
	}

	return &payload, charged, true
}

// BearerSessionRequest returns the session a bearer credential names, without
// reading the session store. It is meant for a request the authenticator has
// accepted, and so counted against that session, so the request can be
// reported done even if BearerSessionID cannot look the session up.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (a *MPPSessionAuthenticator) BearerSessionRequest(
	header *http.Header) (string, bool) {

	payload, _, ok := a.parseBearer(header)
	if !ok {
		return "", false
	}

	return payload.SessionID, true
}

// SessionStopped returns a channel that is closed when a close of the session
// starts.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (a *MPPSessionAuthenticator) SessionStopped(
	sessionID string) <-chan struct{} {

	return a.requests.stopped(sessionID)
}

// EndSessionRequest reports that a charged request of the session is done.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (a *MPPSessionAuthenticator) EndSessionRequest(sessionID string) {
	a.requests.end(sessionID)
}

// SettleSessionRequest reconciles a request that was charged chargedSats
// against the actualSats its completed response turned out to cost.
//
// The proxy charges a metered request the most it can cost before forwarding
// it, so a settlement only gives back what the request did not use. A
// settlement above the charge is clamped to the deposit by the store.
//
// NOTE: This is part of the SessionSettler interface.
func (a *MPPSessionAuthenticator) SettleSessionRequest(ctx context.Context,
	sessionID string, chargedSats, actualSats int64) error {

	delta := actualSats - chargedSats
	if delta == 0 {
		return nil
	}

	spent, err := a.sessionStore.SettleSessionBalance(ctx, sessionID, delta)
	if err != nil {
		return fmt.Errorf("unable to settle session %s: %w", sessionID,
			err)
	}

	log.Debugf("MPP Session: Settled session %s by %d sats (charged %d, "+
		"cost %d), spend now %d", sessionID, delta, chargedSats,
		actualSats, spent)

	return nil
}

// ChargeSessionRequest deducts amountSats more from the session balance for a
// request its bearer credential already charged, atomically and only if the
// balance covers it. The proxy calls it when the request costs more than the
// challenge the credential echoed.
//
// NOTE: This is part of the SessionSettler interface.
func (a *MPPSessionAuthenticator) ChargeSessionRequest(ctx context.Context,
	sessionID string, amountSats int64) error {

	err := a.sessionStore.DeductSessionBalance(ctx, sessionID, amountSats)
	if err != nil {
		return fmt.Errorf("unable to charge session %s %d sats: %w",
			sessionID, amountSats, err)
	}

	log.Debugf("MPP Session: Charged session %s %d sats more for a "+
		"request", sessionID, amountSats)

	return nil
}

// SessionChallenge returns a challenge header holding only a session challenge
// that quotes unitSats per request. It is what a client whose session cannot
// cover a request gets, to top the session up with.
//
// NOTE: This is part of the SessionSettler interface.
func (a *MPPSessionAuthenticator) SessionChallenge(ctx context.Context,
	serviceName string, unitSats int64) (http.Header, error) {

	return a.FreshChallengeHeaderWithPrices(
		ctx, serviceName, ChallengePrices{
			Charge:      unitSats,
			SessionUnit: unitSats,
		},
	)
}

// networkToChainParams converts a network name string to the corresponding
// btcd chain parameters for BOLT11 invoice decoding.
func networkToChainParams(network string) *chaincfg.Params {
	switch network {
	case "mainnet":
		return &chaincfg.MainNetParams
	case "testnet":
		return &chaincfg.TestNet3Params
	case "regtest":
		return &chaincfg.RegressionNetParams
	case "signet":
		return &chaincfg.SigNetParams
	default:
		return &chaincfg.MainNetParams
	}
}

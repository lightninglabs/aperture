package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/aperture/pricer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// sessionChargeContextKey is the request context key under which the charge
// the session authenticator made for a request is stored.
type sessionChargeContextKey struct{}

// sessionCharge is what the session authenticator deducted from a session
// balance when it accepted the request's credential.
type sessionCharge struct {
	// sessionID is the session the request drew against.
	sessionID string

	// chargedSats is the amount deducted from the session balance.
	chargedSats int64

	// settler owns the session balance.
	settler auth.SessionSettler

	// claimed is set once the charge is returned or handed to the response
	// observer to settle, so it is never both.
	claimed atomic.Bool

	// holds counts what still works on the request: the proxy handler and,
	// for a metered response, its settlement. The request is done when it
	// drops to zero.
	holds atomic.Int32

	// done tells the authenticator the request is done, so a close of the
	// session waiting for it can go ahead. It is nil if the authenticator
	// does not track requests.
	done func()
}

// claim reports whether the caller may return or settle the charge, which only
// one caller may. A nil charge has nothing to guard.
func (c *sessionCharge) claim() bool {
	return c == nil || c.claimed.CompareAndSwap(false, true)
}

// hold adds a holder of the request.
func (c *sessionCharge) hold() {
	if c != nil {
		c.holds.Add(1)
	}
}

// release drops a holder of the request, and reports the request done once
// none is left.
func (c *sessionCharge) release() {
	if c == nil {
		return
	}

	if c.holds.Add(-1) == 0 && c.done != nil {
		c.done()
	}
}

// sessionChargeFrom returns the charge recorded for a request, or nil.
func sessionChargeFrom(r *http.Request) *sessionCharge {
	charge, _ := r.Context().Value(
		sessionChargeContextKey{},
	).(*sessionCharge)

	return charge
}

// withSessionCharge records what the session authenticator charged the request,
// if a session credential is what it accepted, so the charge can be reconciled
// against the response or given back if the request is never served.
//
// It reports false, having answered the request, if the request holds a
// session credential whose charge cannot be looked up. The authenticator may
// have charged it, and a request served with no record of its charge would
// never be settled, which leaves it at whatever its challenge quoted.
//
// Only call it for a request the authenticator charged: one that L402 did not
// authenticate, on a path where payment actions run. The handler holds the
// charge from here on, and must call releaseSessionCharge when it is done.
func (p *Proxy) withSessionCharge(w http.ResponseWriter,
	r *http.Request) (*http.Request, bool) {

	settler, ok := p.sessionSettler()
	if !ok {
		return r, true
	}

	// The authenticator has made the charge already, so look it up even if
	// the client has gone and canceled the request context.
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(r.Context()), reportTimeout,
	)
	sessionID, chargedSats, err := settler.BearerSessionID(ctx, &r.Header)
	cancel()
	switch {
	case errors.Is(err, auth.ErrNoSessionBearer):
		return r, true

	case err != nil:
		endUnrecordedRequest(settler, &r.Header)

		log.Errorf("Refusing a session request whose charge cannot "+
			"be looked up: %v", err)
		sendDirectResponseCode(
			w, r, http.StatusServiceUnavailable, codes.Unavailable,
			"session accounting unavailable",
		)

		return r, false
	}

	charge := &sessionCharge{
		sessionID:   sessionID,
		chargedSats: chargedSats,
		settler:     settler,
	}
	charge.holds.Store(1)

	ctx = r.Context()
	if tracker, ok := settler.(auth.SessionRequestTracker); ok {
		// A close of the session waits for this request to be done.
		// End the request when the close starts, so the close does not
		// wait out a long stream.
		stopCtx, cancel := context.WithCancel(ctx)
		stop := tracker.SessionStopped(sessionID)
		go func() {
			select {
			case <-stop:
				cancel()
			case <-stopCtx.Done():
			}
		}()
		ctx = stopCtx

		charge.done = func() {
			cancel()
			tracker.EndSessionRequest(sessionID)
		}
	}
	ctx = context.WithValue(ctx, sessionChargeContextKey{}, charge)

	return r.WithContext(ctx), true
}

// endUnrecordedRequest reports a request done whose charge could not be looked
// up, and which is refused for it. The authenticator counted the accepted
// bearer against its session even so, and a close of the session would wait
// for it.
func endUnrecordedRequest(settler auth.SessionSettler, header *http.Header) {
	tracker, ok := settler.(auth.SessionRequestTracker)
	if !ok {
		return
	}

	if sessionID, ok := tracker.BearerSessionRequest(header); ok {
		tracker.EndSessionRequest(sessionID)
	}
}

// releaseSessionCharge drops the handler's hold on the charge of a request.
func releaseSessionCharge(r *http.Request) {
	sessionChargeFrom(r).release()
}

// returnSessionCharge gives back what the session authenticator charged a
// request that was never served: aperture refused it after the charge, or the
// backend failed to answer it. A request with no recorded charge, or one whose
// charge was already returned or handed to the response observer, is left
// alone.
func returnSessionCharge(r *http.Request) {
	charge := sessionChargeFrom(r)
	if charge == nil || !charge.claim() {
		return
	}

	// The client may already have gone, which cancels the request context,
	// and the charge has to be returned all the same.
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(r.Context()), reportTimeout,
	)
	defer cancel()

	err := charge.settler.SettleSessionRequest(
		ctx, charge.sessionID, charge.chargedSats, 0,
	)
	if err != nil {
		log.Errorf("Unable to return the %d sat charge of an unserved "+
			"request to session %s: %v", charge.chargedSats,
			charge.sessionID, err)

		return
	}

	log.Debugf("Returned the %d sat charge of an unserved request to "+
		"session %s", charge.chargedSats, charge.sessionID)
}

// sessionMeteringContextKey is the request context key under which the session
// metering information for a bearer request is stored, so the response
// modifier can reconcile the request once its response has completed.
type sessionMeteringContextKey struct{}

// sessionMeteringInfo carries what the response modifier needs to settle a
// bearer request against its session balance.
type sessionMeteringInfo struct {
	// sessionID is the session the request drew against.
	sessionID string

	// chargedSats is the amount already deducted from the session balance
	// for the request: the challenge amount the authenticator deducted, or
	// the request's quote if the proxy charged more. It is what the
	// settlement reconciles against.
	chargedSats int64

	// serviceName is the name of the aperture service.
	serviceName string

	// path is the URL path of the request.
	path string

	// pricer costs the completed response.
	pricer pricer.SessionPricer

	// settler owns the session balance the reconciliation lands on.
	settler auth.SessionSettler

	// tailBytes is the maximum number of trailing response body bytes to
	// capture for the settlement.
	tailBytes int

	// charge is the request's charge. The settlement claims it, and holds
	// it so a close of the session waits for the settlement.
	charge *sessionCharge

	// requestText is the serialized request, held until the response
	// completes so the settlement can tell the pricer which model to cost
	// the response at. A session books no model the way an L402 bundle
	// does, so this is the only place that information survives.
	requestText string

	// fields are the pricing fields read from the whole request body, or
	// nil if the body is not a JSON object or is a form.
	fields *pricer.RequestFields
}

// sessionPricer returns the service's pricer as a SessionPricer if the service
// has a dynamic pricer that speaks the session RPCs.
//
// Metering is not required here the way it is for L402 draw-down. An L402
// bundle only exists because a metered pricer holds it, but a session balance
// exists in aperture regardless, so any pricer able to quote a per-request cost
// is worth asking.
func (s *Service) sessionPricer() (pricer.SessionPricer, bool) {
	if !s.DynamicPrice.Enabled {
		return nil, false
	}

	sp, ok := s.pricer.(pricer.SessionPricer)

	return sp, ok
}

// sessionSettler returns the proxy's authenticator as a SessionSettler if it
// holds prepaid session balances.
func (p *Proxy) sessionSettler() (auth.SessionSettler, bool) {
	settler, ok := p.authenticator.(auth.SessionSettler)

	return settler, ok
}

// quoteSessionPrices asks the service's pricer what one request against a
// session should cost, and folds the answer into the set of prices a fresh
// challenge quotes.
//
// A pricer that does not implement the session RPCs is not an error. Aperture
// ships the session intent against price servers that predate it, and the
// documented fallback is the one-shot charge price, which is what a session
// challenge quoted before this seam existed. Only a real failure is worth
// logging loudly; an Unimplemented reply is the expected shape of an older
// pricer and is left at debug.
func quoteSessionPrices(ctx context.Context, r *http.Request, target *Service,
	charge int64) auth.ChallengePrices {

	prices := auth.ChallengePrices{Charge: charge}

	// A service that does not take Payment mints no session challenge, so
	// its quote would go unused.
	scheme := target.AuthScheme
	if scheme != "" && !strings.Contains(scheme, auth.AuthSchemeMPP) {
		return prices
	}

	sp, ok := target.sessionPricer()
	if !ok {
		return prices
	}

	quote, err := sp.QuoteSession(ctx, r, "", target.Name, nil)
	switch {
	case status.Code(err) == codes.Unimplemented:
		log.Debugf("Pricer for service %s does not quote sessions, "+
			"falling back to the charge price of %d sats",
			target.Name, charge)

		return prices

	case err != nil:
		log.Errorf("Error quoting session price for service %s, "+
			"falling back to the charge price of %d sats: %v",
			target.Name, charge, err)

		return prices
	}

	prices.SessionUnit = quote.UnitPriceSats
	prices.SessionDeposit = quote.DepositSats

	return prices
}

// checkSessionMetering prices an MPP session bearer request at the most it can
// cost, charges the session the rest of that before the request goes on, and
// annotates the request so the response modifier can settle it down to what it
// did cost. It works from the charge withSessionCharge recorded, so a request
// without one, such as one L402 authenticated, is left as it was.
//
// The authenticator charged the amount of the challenge the credential echoed,
// which is not a price for this request, so the request is quoted here.
//
// It reports whether the request may go on to the backend. A request it stops
// gets its charge back, since nothing was served.
func (p *Proxy) checkSessionMetering(w http.ResponseWriter, r *http.Request,
	target *Service, resourceName string) (*http.Request, bool) {

	sp, ok := target.sessionPricer()
	if !ok {
		return r, true
	}

	charge := sessionChargeFrom(r)
	if charge == nil {
		return r, true
	}
	sessionID := charge.sessionID

	refuse := func(statusCode int, grpcCode codes.Code, errInfo string) {
		returnSessionCharge(r)
		sendDirectResponseCode(w, r, statusCode, grpcCode, errInfo)
	}

	// The pricer only gets a prefix of the body, so read the fields the
	// cost depends on from the whole body here. This also asks a streaming
	// upstream to end with its usage, which OpenAI-compatible clients do
	// not do by default, so there is usage to settle against.
	fields, body, err := readSessionBody(r)
	switch {
	case errors.Is(err, errSessionBodyEncoded):
		w.Header().Set("Accept-Encoding", "identity")
		refuse(
			http.StatusUnsupportedMediaType, codes.InvalidArgument,
			"content-encoded request body cannot be priced",
		)

		return r, false

	case errors.Is(err, errSessionBodyTooLarge):
		refuse(
			http.StatusRequestEntityTooLarge, codes.ResourceExhausted,
			"request body too large",
		)

		return r, false

	case errors.Is(err, errSessionBodyInvalid):
		refuse(http.StatusBadRequest, codes.InvalidArgument, err.Error())

		return r, false

	case err != nil:
		// A body usually fails to read because the client went away.
		log.Errorf("Error reading session %s request body: %v",
			sessionID, err)
		refuse(
			http.StatusBadRequest, codes.InvalidArgument,
			"failure reading request body",
		)

		return r, false
	}

	maxSats, quotedLimit, err := quoteSessionRequest(
		r, target, sp, sessionID, fields,
	)
	if err != nil {
		log.Errorf("Unable to price session %s request: %v", sessionID,
			err)
		returnSessionCharge(r)
		sendPricerError(w, r, err, "unable to price request")

		return r, false
	}

	if !p.chargeSessionRequest(w, r, charge, resourceName, maxSats) {
		return r, false
	}

	// The backend must not generate more than was charged for, so the
	// field it reads its output limit from has to hold one.
	limitSessionOutput(r, target, fields, body, quotedLimit)

	// Serializing the request also buffers and restores its body, so this
	// has to happen before the request is handed to the backend. A failure
	// here is not fatal: the settlement falls back to the charge.
	requestText, err := pricer.SerializeRequest(r)
	if err != nil {
		log.Errorf("Unable to serialize session %s request for "+
			"settlement, it will settle at its %d sat charge: %v",
			sessionID, charge.chargedSats, err)
	}

	// Strip the client's Accept-Encoding for the same reason the L402
	// metered path does: a gzip response body would leave the captured tail
	// unparseable, the request would never settle, and the session would be
	// billed the charge regardless of what it actually consumed.
	r.Header.Del("Accept-Encoding")

	info := &sessionMeteringInfo{
		sessionID:   sessionID,
		chargedSats: charge.chargedSats,
		serviceName: target.Name,
		path:        r.URL.Path,
		pricer:      sp,
		settler:     charge.settler,
		charge:      charge,
		tailBytes:   target.usageTailBytes(),
		requestText: requestText,
		fields:      fields,
	}

	ctx := context.WithValue(r.Context(), sessionMeteringContextKey{}, info)

	return r.WithContext(ctx), true
}

// quoteSessionRequest asks the pricer the most a session request can cost, and
// the output limit per choice that covers when the request sets none. A pricer
// without the session RPCs is asked its price for the request instead, which
// is what it charges for that request as a one-shot purchase, with no limit.
func quoteSessionRequest(r *http.Request, target *Service,
	sp pricer.SessionPricer, sessionID string,
	fields *pricer.RequestFields) (int64, int64, error) {

	ctx, cancel := context.WithTimeout(r.Context(), sessionQuoteTimeout)
	defer cancel()

	var price, limit int64
	quote, err := sp.QuoteSession(ctx, r, sessionID, target.Name, fields)
	switch {
	case status.Code(err) == codes.Unimplemented:
		price, err = target.pricer.GetPrice(ctx, r)
		if err != nil {
			return 0, 0, err
		}

	case err != nil:
		return 0, 0, err

	default:
		price, limit = quote.UnitPriceSats, quote.MaxTokens
	}

	if price < 0 {
		return 0, 0, fmt.Errorf("pricer quoted a negative price of %d "+
			"sats", price)
	}

	return price, max(limit, 0), nil
}

// chargeSessionRequest charges the session whatever the most a request can
// cost exceeds what its credential already charged, and reports whether the
// request may go on. A session that cannot cover it gets its charge back and a
// 402 with a fresh session challenge to top up with. A request its credential
// charged more than it can cost keeps that charge, which its settlement then
// lowers.
func (p *Proxy) chargeSessionRequest(w http.ResponseWriter, r *http.Request,
	charge *sessionCharge, resourceName string, maxSats int64) bool {

	extra := maxSats - charge.chargedSats
	if extra <= 0 {
		return true
	}

	// A charge that went through on a request the client then dropped
	// would otherwise be reported as failed, and never be given back.
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(r.Context()), reportTimeout,
	)
	err := charge.settler.ChargeSessionRequest(ctx, charge.sessionID, extra)
	cancel()
	switch {
	case err == nil:
		charge.chargedSats = maxSats

		return true

	case errors.Is(err, auth.ErrSessionBalanceShort):
		log.Debugf("Session %s cannot cover a request costing up to %d "+
			"sats: %v", charge.sessionID, maxSats, err)
		returnSessionCharge(r)
		p.sessionTopUpRequired(w, r, charge.settler, resourceName, maxSats)

		return false

	default:
		log.Errorf("Unable to charge session %s for a request costing "+
			"up to %d sats: %v", charge.sessionID, maxSats, err)
		returnSessionCharge(r)
		sendDirectResponseCode(
			w, r, http.StatusServiceUnavailable, codes.Unavailable,
			"session accounting unavailable",
		)

		return false
	}
}

// sessionTopUpRequired answers a session request the session balance cannot
// cover with a 402 that holds only a fresh session challenge, quoting what the
// request costs at most, for the client to top the session up with.
//
// It deliberately does not go through handlePaymentRequired. That quotes every
// intent at one price, and a session quote is the price of one request, not of
// the one-shot purchase the other intents sell.
func (p *Proxy) sessionTopUpRequired(w http.ResponseWriter, r *http.Request,
	settler auth.SessionSettler, resourceName string, unitSats int64) {

	ctx, done, ok := p.startChallenge(w, r)
	if !ok {
		return
	}
	defer done()

	header, err := settler.SessionChallenge(ctx, resourceName, unitSats)
	if err != nil {
		abortIfRequestDone(r, err)
		log.Errorf("Error creating session challenge header: %v", err)
		sendDirectResponse(
			w, r, http.StatusInternalServerError,
			"challenge failure",
		)

		return
	}

	addCorsHeaders(header)
	header.Set("Cache-Control", "no-store")
	for name, value := range header {
		w.Header()[name] = append([]string(nil), value...)
	}

	w.Header().Set("Content-Type", mpp.ProblemContentType)
	w.WriteHeader(http.StatusPaymentRequired)
	w.Write(mpp.InsufficientBalanceProblem()) //nolint:errcheck
}

// attachSessionObserver wraps the response body of a bearer request so its true
// cost is settled against the session balance once the body has been copied to
// the client.
func attachSessionObserver(res *http.Response) {
	if res.Request == nil {
		return
	}

	info, ok := res.Request.Context().Value(
		sessionMeteringContextKey{},
	).(*sessionMeteringInfo)
	if !ok {
		return
	}

	// A hijacked protocol upgrade never flows through the body copy, so
	// there is nothing to cost. The charge already deducted stands, which
	// is the right outcome for a request whose usage aperture cannot see.
	if res.StatusCode == http.StatusSwitchingProtocols {
		return
	}

	// A charge that was already returned must not also be settled.
	if !info.charge.claim() {
		return
	}

	// The settlement runs after the handler returns, and the request is
	// not done until it has.
	info.charge.hold()

	res.Body = &sessionObservingBody{
		inner: res.Body,
		info:  info,
		tail:  newTailBuffer(info.tailBytes),
		usage: pricer.SessionUsage{
			SessionID:       info.sessionID,
			Path:            info.path,
			ServiceName:     info.serviceName,
			HTTPStatus:      res.StatusCode,
			ContentType:     res.Header.Get("Content-Type"),
			ContentEncoding: res.Header.Get("Content-Encoding"),
			EstimateSats:    info.chargedSats,
			RequestText:     info.requestText,
			Fields:          info.fields,
		},
	}
}

// sessionObservingBody wraps a response body, captures a bounded tail of the
// bytes flowing through it, and settles the request against its session balance
// exactly once, when the body is exhausted or closed.
type sessionObservingBody struct {
	inner io.ReadCloser
	info  *sessionMeteringInfo
	tail  *tailBuffer
	usage pricer.SessionUsage

	settleOnce sync.Once
}

// Read passes through to the wrapped body while capturing the tail. On EOF the
// request is settled as complete.
func (b *sessionObservingBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		b.tail.Write(p[:n])
	}

	if err == io.EOF {
		b.settle(true)
	}

	return n, err
}

// Close closes the wrapped body. If the body was not read to EOF first, the
// request is settled as incomplete, for example when the client disconnected
// mid-stream.
func (b *sessionObservingBody) Close() error {
	err := b.inner.Close()

	b.settle(false)

	return err
}

// settle costs the captured response and reconciles it against the session
// balance exactly once, detached from the request context.
func (b *sessionObservingBody) settle(complete bool) {
	b.settleOnce.Do(func() {
		usage := b.usage
		usage.Complete = complete
		usage.ResponseTail = b.tail.Bytes()

		go func() {
			defer b.info.charge.release()

			settleSession(b.info, &usage)
		}()
	})
}

// settleSession costs a completed response and applies the difference to the
// session balance.
//
// A settlement that cannot be costed leaves the charge standing rather than
// guessing. That is the most the request could cost, which the buyer paid
// before it was served, and it is exactly the behaviour of a session with no
// pricer at all.
func settleSession(info *sessionMeteringInfo, usage *pricer.SessionUsage) {
	ctx, cancel := context.WithTimeout(context.Background(), reportTimeout)
	defer cancel()

	actual, err := info.pricer.SettleSession(ctx, usage)
	switch {
	case status.Code(err) == codes.Unimplemented:
		log.Debugf("Pricer for service %s does not settle sessions, "+
			"leaving session %s charged %d sats",
			info.serviceName, info.sessionID, info.chargedSats)

		return

	case err != nil:
		log.Errorf("Error costing session %s request against service "+
			"%s, leaving it charged %d sats: %v",
			info.sessionID, info.serviceName, info.chargedSats,
			err)

		return
	}

	// A cost below zero would give back more than this request was
	// charged, so it is treated as a pricer that could not cost it.
	if actual < 0 {
		log.Errorf("Pricer for service %s costed a session %s request "+
			"at %d sats, leaving it charged %d sats",
			info.serviceName, info.sessionID, actual,
			info.chargedSats)

		return
	}

	// The request was charged the most the quote could bound before it
	// was served, so a cost above that means it used something the quote
	// did not see. It is settled all the same, but the store adds the
	// shortfall only up to the session's deposit, and every other
	// request's charge is already counted against it, so only what is
	// free of the deposit is collected.
	if actual > info.chargedSats {
		log.Warnf("Session %s request cost %d sats, more than the %d "+
			"sats it was charged before it was served",
			info.sessionID, actual, info.chargedSats)
	}

	err = info.settler.SettleSessionRequest(
		ctx, info.sessionID, info.chargedSats, actual,
	)
	if err != nil {
		log.Errorf("Unable to settle session %s against a cost of %d "+
			"sats: %v", info.sessionID, actual, err)
	}
}

package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const (
	// AuthSchemeL402 is the L402 (macaroon + preimage) authentication
	// scheme identifier.
	AuthSchemeL402 = "l402"

	// AuthSchemeMPP is the Payment HTTP Authentication Scheme identifier.
	AuthSchemeMPP = "mpp"

	// AuthSchemeL402MPP enables both L402 and MPP simultaneously.
	AuthSchemeL402MPP = "l402+mpp"
)

// SchemeTagged is an optional interface that authenticators can implement to
// declare which authentication scheme they handle. This is used by
// MultiAuthenticator to filter sub-authenticators based on the per-service
// auth scheme setting.
type SchemeTagged interface {
	// Scheme returns the authentication scheme identifier (e.g., "l402"
	// or "mpp") that this authenticator handles.
	Scheme() string
}

// MultiAuthenticator wraps multiple Authenticator implementations and tries
// each in order. It supports both the Authenticator and ReceiptProvider
// interfaces, delegating receipt generation to whichever sub-authenticator
// handles the credential type.
type MultiAuthenticator struct {
	authenticators []Authenticator
}

// Compile-time interface checks.
var _ Authenticator = (*MultiAuthenticator)(nil)
var _ ReceiptProvider = (*MultiAuthenticator)(nil)
var _ PricedChallenger = (*MultiAuthenticator)(nil)
var _ SessionSettler = (*MultiAuthenticator)(nil)

// NewMultiAuthenticator creates a new MultiAuthenticator that tries each
// authenticator in order.
func NewMultiAuthenticator(auths ...Authenticator) *MultiAuthenticator {
	return &MultiAuthenticator{
		authenticators: auths,
	}
}

// Accept returns whether any of the wrapped authenticators accept the request.
// The first authenticator that returns true wins. This delegates to
// AcceptForScheme with an empty scheme, which tries all authenticators.
//
// NOTE: This is part of the Authenticator interface.
func (m *MultiAuthenticator) Accept(header *http.Header,
	serviceName string) bool {

	return m.AcceptForScheme(header, serviceName, "")
}

// AcceptForScheme returns whether any of the wrapped authenticators that match
// the given auth scheme accept the request. An empty scheme tries all
// authenticators (backwards compatible). The scheme string can be "l402",
// "mpp", or "l402+mpp".
func (m *MultiAuthenticator) AcceptForScheme(header *http.Header,
	serviceName string, scheme string) bool {

	for _, a := range m.authenticators {
		if !schemeMatches(a, scheme) {
			continue
		}

		if a.Accept(header, serviceName) {
			return true
		}
	}

	return false
}

// schemeMatches returns true if the authenticator should be used for the given
// scheme. An empty scheme matches everything. If the authenticator implements
// SchemeTagged, its declared scheme must be contained in the service's scheme
// string (e.g., "l402+mpp" contains both "l402" and "mpp").
func schemeMatches(a Authenticator, scheme string) bool {
	if scheme == "" {
		return true
	}

	tagged, ok := a.(SchemeTagged)
	if !ok {
		// Authenticators that don't declare a scheme are always
		// included (backwards compatible).
		return true
	}

	return strings.Contains(scheme, tagged.Scheme())
}

// FreshChallengeHeader returns merged challenge headers from all wrapped
// authenticators. This allows a 402 response to include challenges for
// multiple authentication schemes (e.g., both L402 and Payment), letting the
// client choose which scheme to use.
//
// NOTE: This is part of the Authenticator interface.
func (m *MultiAuthenticator) FreshChallengeHeader(ctx context.Context,
	serviceName string, servicePrice int64) (http.Header, error) {

	return m.FreshChallengeHeaderWithPrices(
		ctx, serviceName, ChallengePrices{Charge: servicePrice},
	)
}

// FreshChallengeHeaderWithPrices returns merged challenge headers from all
// wrapped authenticators, giving each the price for the question it actually
// asks. An authenticator that only knows the one-shot charge price receives it
// through the plain FreshChallengeHeader, exactly as before.
//
// NOTE: This is part of the PricedChallenger interface.
func (m *MultiAuthenticator) FreshChallengeHeaderWithPrices(
	ctx context.Context, serviceName string,
	prices ChallengePrices) (http.Header, error) {

	return m.FreshChallengeHeaderForScheme(ctx, serviceName, prices, "")
}

// FreshChallengeHeaderForScheme returns merged challenge headers from the
// wrapped authenticators that match the given auth scheme, the same ones
// AcceptForScheme tries, so a client is only offered a scheme the service
// accepts. An empty scheme uses all authenticators.
func (m *MultiAuthenticator) FreshChallengeHeaderForScheme(
	ctx context.Context, serviceName string, prices ChallengePrices,
	scheme string) (http.Header, error) {

	merged := make(http.Header)
	var numErrors, numAuthenticators int

	for _, auth := range m.authenticators {
		if !schemeMatches(auth, scheme) {
			continue
		}
		numAuthenticators++

		var (
			header http.Header
			err    error
		)

		if priced, ok := auth.(PricedChallenger); ok {
			header, err = priced.FreshChallengeHeaderWithPrices(
				ctx, serviceName, prices,
			)
		} else {
			header, err = auth.FreshChallengeHeader(
				ctx, serviceName, prices.Charge,
			)
		}
		if err != nil {
			// A requester that left needs no other scheme's
			// challenge either.
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, err
			}

			log.Errorf("MultiAuth: challenge generation "+
				"failed for authenticator: %v", err)
			numErrors++

			// The schemes share one invoice backend, so the next
			// one would only wait on it as long again.
			if errors.Is(err, context.DeadlineExceeded) {
				break
			}

			continue
		}

		// Merge all header values from this authenticator.
		for key, values := range header {
			for _, v := range values {
				merged.Add(key, v)
			}
		}
	}

	if len(merged) == 0 {
		return nil, fmt.Errorf("no authenticator produced a " +
			"challenge header")
	}

	// If some authenticators failed but at least one succeeded, log a
	// warning so operators notice the degraded multi-scheme state.
	if numErrors > 0 {
		log.Warnf("MultiAuth: %d of %d authenticators failed "+
			"to produce challenge headers — response will "+
			"contain partial scheme set", numErrors,
			numAuthenticators)
	}

	return merged, nil
}

// ReceiptHeader tries each sub-authenticator that implements ReceiptProvider
// and returns the first non-nil receipt. This avoids the race condition of
// storing a per-request index on the shared struct; instead, each provider
// inspects the credential and only produces a receipt if it handles that
// credential type.
//
// NOTE: This is part of the ReceiptProvider interface.
func (m *MultiAuthenticator) ReceiptHeader(header *http.Header,
	serviceName string) http.Header {

	for _, auth := range m.authenticators {
		rp, ok := auth.(ReceiptProvider)
		if !ok {
			continue
		}

		receiptHdr := rp.ReceiptHeader(header, serviceName)
		if receiptHdr != nil {
			return receiptHdr
		}
	}

	return nil
}

// BearerSessionID asks each wrapped authenticator that holds session balances
// whether the header is a bearer credential it recognizes, and returns the
// first answer. If none recognizes it, it returns the last error other than
// ErrNoSessionBearer, so a credential one of them minted but could not check
// is not mistaken for no credential at all.
//
// NOTE: This is part of the SessionSettler interface.
func (m *MultiAuthenticator) BearerSessionID(ctx context.Context,
	header *http.Header) (string, int64, error) {

	lastErr := ErrNoSessionBearer
	for _, auth := range m.authenticators {
		settler, ok := auth.(SessionSettler)
		if !ok {
			continue
		}

		sessionID, charged, err := settler.BearerSessionID(ctx, header)
		switch {
		case err == nil:
			return sessionID, charged, nil

		case !errors.Is(err, ErrNoSessionBearer):
			lastErr = err
		}
	}

	return "", 0, lastErr
}

// SettleSessionRequest hands the reconciliation to every wrapped authenticator
// that holds session balances. A settler that does not know the session
// reports an error, which is why the first success wins rather than the first
// attempt.
//
// NOTE: This is part of the SessionSettler interface.
func (m *MultiAuthenticator) SettleSessionRequest(ctx context.Context,
	sessionID string, chargedSats, actualSats int64) error {

	var lastErr error
	for _, auth := range m.authenticators {
		settler, ok := auth.(SessionSettler)
		if !ok {
			continue
		}

		err := settler.SettleSessionRequest(
			ctx, sessionID, chargedSats, actualSats,
		)
		if err == nil {
			return nil
		}

		lastErr = err
	}

	if lastErr != nil {
		return lastErr
	}

	return fmt.Errorf("no authenticator holds session %s", sessionID)
}

// ChargeSessionRequest hands the deduction to every wrapped authenticator that
// holds session balances until one makes it. If none does, it returns the
// last error. That is ErrSessionBalanceShort when the last one either does not
// hold the session or cannot cover the deduction, and may be another error
// even if an earlier one was short, which the caller then treats as a failure
// to charge rather than a reason to ask for a top-up.
//
// NOTE: This is part of the SessionSettler interface.
func (m *MultiAuthenticator) ChargeSessionRequest(ctx context.Context,
	sessionID string, amountSats int64) error {

	lastErr := fmt.Errorf("no authenticator holds session %s", sessionID)
	for _, auth := range m.authenticators {
		settler, ok := auth.(SessionSettler)
		if !ok {
			continue
		}

		err := settler.ChargeSessionRequest(ctx, sessionID, amountSats)
		if err == nil {
			return nil
		}
		lastErr = err
	}

	return lastErr
}

// SessionChallenge asks the first wrapped authenticator that holds session
// balances for a session-only challenge.
//
// NOTE: This is part of the SessionSettler interface.
func (m *MultiAuthenticator) SessionChallenge(ctx context.Context,
	serviceName string, unitSats int64) (http.Header, error) {

	for _, auth := range m.authenticators {
		settler, ok := auth.(SessionSettler)
		if ok {
			return settler.SessionChallenge(
				ctx, serviceName, unitSats,
			)
		}
	}

	return nil, errors.New("no authenticator holds sessions")
}

// The proxy reaches the session authenticator's request tracking through the
// MultiAuthenticator that wraps it.
var _ SessionRequestTracker = (*MultiAuthenticator)(nil)

// SessionStopped returns the stop channel of the first wrapped authenticator
// that tracks the session's requests.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (m *MultiAuthenticator) SessionStopped(sessionID string) <-chan struct{} {
	for _, auth := range m.authenticators {
		tracker, ok := auth.(SessionRequestTracker)
		if !ok {
			continue
		}

		if stop := tracker.SessionStopped(sessionID); stop != nil {
			return stop
		}
	}

	return nil
}

// BearerSessionRequest asks each wrapped authenticator that tracks session
// requests for the session the bearer credential was counted against.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (m *MultiAuthenticator) BearerSessionRequest(
	header *http.Header) (string, bool) {

	for _, auth := range m.authenticators {
		tracker, ok := auth.(SessionRequestTracker)
		if !ok {
			continue
		}

		if sessionID, ok := tracker.BearerSessionRequest(header); ok {
			return sessionID, true
		}
	}

	return "", false
}

// EndSessionRequest reports the end of a request to every wrapped authenticator
// that tracks session requests. Only the one that charged the request counts
// it, and the others ignore a session they do not know.
//
// NOTE: This is part of the SessionRequestTracker interface.
func (m *MultiAuthenticator) EndSessionRequest(sessionID string) {
	for _, auth := range m.authenticators {
		if tracker, ok := auth.(SessionRequestTracker); ok {
			tracker.EndSessionRequest(sessionID)
		}
	}
}

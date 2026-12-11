package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

// sessionTestPrice is the service price, which a session challenge quotes as
// its per-request amount.
const sessionTestPrice = 10

// sessionTestFreebie lets one request from an address through for free.
const sessionTestFreebie auth.Level = "freebie 1"

// sessionTestChallenger mints deposit invoices whose preimages the test keeps,
// standing in for the buyer having paid them.
type sessionTestChallenger struct {
	mu        sync.Mutex
	preimages map[lntypes.Hash]lntypes.Preimage
}

func (c *sessionTestChallenger) NewChallenge(_ int64) (string, lntypes.Hash,
	error) {

	var preimage lntypes.Preimage
	c.mu.Lock()
	preimage[0] = byte(len(c.preimages) + 1)
	hash := preimage.Hash()
	c.preimages[hash] = preimage
	c.mu.Unlock()

	return "lnbcrt-test-deposit", hash, nil
}

func (c *sessionTestChallenger) Stop() {}

// settledInvoiceChecker reports every invoice settled. The authenticator only
// asks after checking the preimage, so the buyer still needs the real one.
type settledInvoiceChecker struct{}

func (settledInvoiceChecker) VerifyInvoiceStatus(lntypes.Hash,
	lnrpc.Invoice_InvoiceState, time.Duration) error {

	return nil
}

// noopPaymentSender accepts the refund on close.
type noopPaymentSender struct{}

func (noopPaymentSender) SendPayment(context.Context, string, int64) (string,
	error) {

	return "", nil
}

// sessionControlHarness is a proxy in front of a recording backend, with the
// real session authenticator and session store behind it.
type sessionControlHarness struct {
	t          *testing.T
	proxy      *Proxy
	received   <-chan *http.Request
	challenger *sessionTestChallenger
	store      *aperturedb.MPPSessionsStore
}

func newSessionControlHarness(t *testing.T,
	authLevel auth.Level) *sessionControlHarness {

	t.Helper()

	db := aperturedb.NewTestDB(t)
	store := aperturedb.NewMPPSessionsStore(
		aperturedb.NewTransactionExecutor(db,
			func(tx *sql.Tx) aperturedb.MPPSessionsDB {
				return db.WithTx(tx)
			},
		),
	)

	challenger := &sessionTestChallenger{
		preimages: make(map[lntypes.Hash]lntypes.Preimage),
	}
	sessionAuth := auth.NewMPPSessionAuthenticator(&auth.MPPSessionConfig{
		Challenger:    challenger,
		Checker:       settledInvoiceChecker{},
		SessionStore:  store,
		PaymentSender: noopPaymentSender{},
		Realm:         "session-control-test",
		HMACSecret:    []byte("session-control-test-hmac-secret"),
		Network:       chaincfg.RegressionNetParams.Name,
	})

	service := &Service{
		Auth:       authLevel,
		AuthScheme: auth.AuthSchemeMPP,
		Price:      sessionTestPrice,
	}
	// Aperture always serves sessions through a MultiAuthenticator, beside
	// the L402 and charge authenticators.
	p, received := newPublicAuthProxy(
		t, service, auth.NewMultiAuthenticator(sessionAuth),
	)

	return &sessionControlHarness{
		t:          t,
		proxy:      p,
		received:   received,
		challenger: challenger,
		store:      store,
	}
}

// challenge asks the proxy for a session challenge, the way a buyer without a
// credential gets one, and returns it with the preimage of its invoice.
func (h *sessionControlHarness) challenge() (mpp.ChallengeEcho,
	lntypes.Preimage) {

	h.t.Helper()

	// On a freebie service the first request without a credential is
	// served for free, and only the next one is challenged.
	res := servePublicAuthRequest(h.proxy, "/resource", "192.0.2.1", nil)
	if res.Code != http.StatusPaymentRequired {
		h.requireForwarded()
		res = servePublicAuthRequest(
			h.proxy, "/resource", "192.0.2.1", nil,
		)
	}
	require.Equal(h.t, http.StatusPaymentRequired, res.Code)

	challenges, err := mpp.ParseChallengeHeaders(res.Header())
	require.NoError(h.t, err)
	for _, c := range challenges {
		if c.Intent != mpp.IntentSession {
			continue
		}

		var req mpp.SessionRequest
		require.NoError(h.t, mpp.DecodeRequest(c.Request, &req))
		hash, err := lntypes.MakeHashFromStr(req.PaymentHash)
		require.NoError(h.t, err)

		h.challenger.mu.Lock()
		preimage := h.challenger.preimages[hash]
		h.challenger.mu.Unlock()

		return mpp.ChallengeEcho{
			ID:      c.ID,
			Realm:   c.Realm,
			Method:  c.Method,
			Intent:  c.Intent,
			Request: c.Request,
			Expires: c.Expires,
			Opaque:  c.Opaque,
		}, preimage
	}

	h.t.Fatal("no session challenge offered")

	return mpp.ChallengeEcho{}, lntypes.Preimage{}
}

// send presents a session credential to the proxy.
func (h *sessionControlHarness) send(challenge mpp.ChallengeEcho,
	payload *mpp.SessionPayload) *httptest.ResponseRecorder {

	h.t.Helper()

	return h.sendWith(challenge, payload, nil)
}

// sendWith presents a session credential to the proxy, with extra headers.
func (h *sessionControlHarness) sendWith(challenge mpp.ChallengeEcho,
	payload *mpp.SessionPayload,
	extra http.Header) *httptest.ResponseRecorder {

	h.t.Helper()

	payloadJSON, err := json.Marshal(payload)
	require.NoError(h.t, err)
	encoded, err := mpp.EncodeCredential(&mpp.Credential{
		Challenge: challenge,
		Payload:   payloadJSON,
	})
	require.NoError(h.t, err)

	header := extra.Clone()
	if header == nil {
		header = make(http.Header)
	}
	header.Set("Authorization", mpp.AuthScheme+" "+encoded)

	return servePublicAuthRequest(h.proxy, "/resource", "192.0.2.1", header)
}

// requireForwarded asserts the last request reached the backend.
func (h *sessionControlHarness) requireForwarded() {
	h.t.Helper()

	select {
	case <-h.received:
	default:
		h.t.Fatal("request did not reach the backend")
	}
}

// requireAnswered asserts the proxy answered a session control request itself
// with the spec's status body, and that nothing reached the backend. A close's
// body must report the same refund as its receipt. It returns the body.
func (h *sessionControlHarness) requireAnswered(
	res *httptest.ResponseRecorder, status string) map[string]any {

	h.t.Helper()

	require.Equal(h.t, http.StatusOK, res.Code, res.Body.String())
	require.Equal(
		h.t, "application/json", res.Header().Get(hdrContentType),
	)
	var body map[string]any
	require.NoError(h.t, json.Unmarshal(res.Body.Bytes(), &body))
	require.Equal(h.t, status, body["status"])

	if status == "closed" {
		raw, err := mpp.Base64URLDecode(
			res.Header().Get(mpp.HeaderPaymentReceipt),
		)
		require.NoError(h.t, err)
		var receipt mpp.SessionReceipt
		require.NoError(h.t, json.Unmarshal(raw, &receipt))
		require.EqualValues(h.t, receipt.RefundSats, body["refundSats"])
		require.Equal(h.t, receipt.RefundStatus, body["refundStatus"])
	}
	require.NotEmpty(h.t, res.Header().Get(mpp.HeaderPaymentReceipt))
	require.Equal(h.t, "private", res.Header().Get("Cache-Control"))

	h.requireNotForwarded()

	return body
}

// requireNotForwarded asserts nothing reached the backend.
func (h *sessionControlHarness) requireNotForwarded() {
	h.t.Helper()

	select {
	case <-h.received:
		h.t.Fatal("session control request reached the backend")
	default:
	}
}

// returnInvoice is a zero-amount regtest invoice for the refund on close.
func returnInvoice(t *testing.T) string {
	t.Helper()

	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	inv, err := zpay32.NewInvoice(
		&chaincfg.RegressionNetParams, lntypes.Hash{1}, time.Now(),
		zpay32.Description("return invoice"),
	)
	require.NoError(t, err)

	encoded, err := inv.Encode(zpay32.MessageSigner{
		SignCompact: func(msg []byte) ([]byte, error) {
			return ecdsa.SignCompact(privKey, msg, true), nil
		},
	})
	require.NoError(t, err)

	return encoded
}

// TestSessionControlIsNotForwarded asserts that a session top-up or close is
// answered by the proxy and never reaches the backend, whether the credential
// is new or replayed. Neither pays for anything beyond the change to the
// session, so serving one would hand out the backend for free.
func TestSessionControlIsNotForwarded(t *testing.T) {
	for _, level := range []auth.Level{"on", sessionTestFreebie} {
		t.Run(string(level), func(t *testing.T) {
			testSessionControlIsNotForwarded(t, level)
		})
	}
}

func testSessionControlIsNotForwarded(t *testing.T, authLevel auth.Level) {
	h := newSessionControlHarness(t, authLevel)
	ctx := context.Background()

	deposit, depositPreimage := h.challenge()
	res := h.send(deposit, &mpp.SessionPayload{
		Action:        mpp.SessionActionOpen,
		Preimage:      depositPreimage.String(),
		ReturnInvoice: returnInvoice(t),
	})
	require.Equal(t, http.StatusNoContent, res.Code)
	h.requireForwarded()

	// The opening request is served, so it pays the challenge's amount,
	// the service price, out of the deposit.
	sessionID := depositPreimage.Hash().String()
	session, err := h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.EqualValues(t, sessionTestPrice, session.SpentSats)
	depositSats := session.DepositSats

	// A top-up paid with a new invoice credits the session and is answered
	// here.
	topUp, topUpPreimage := h.challenge()
	topUpPayload := &mpp.SessionPayload{
		Action:        mpp.SessionActionTopUp,
		SessionID:     sessionID,
		TopUpPreimage: topUpPreimage.String(),
	}
	body := h.requireAnswered(h.send(topUp, topUpPayload), "ok")
	require.Equal(t, map[string]any{"status": "ok"}, body)

	session, err = h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.Greater(t, session.DepositSats, depositSats)
	toppedUp := session.DepositSats

	// Sending the same top-up again, or the deposit presented as a top-up,
	// is accepted as a retry. It credits nothing and is still answered
	// here, every time.
	depositAsTopUp := &mpp.SessionPayload{
		Action:        mpp.SessionActionTopUp,
		SessionID:     sessionID,
		TopUpPreimage: depositPreimage.String(),
	}
	for range 3 {
		h.requireAnswered(h.send(topUp, topUpPayload), "ok")
		h.requireAnswered(h.send(deposit, depositAsTopUp), "ok")
	}

	session, err = h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, toppedUp, session.DepositSats)
	require.EqualValues(t, sessionTestPrice, session.SpentSats)

	// A bearer request pays for itself and is served.
	res = h.send(deposit, &mpp.SessionPayload{
		Action:    mpp.SessionActionBearer,
		SessionID: sessionID,
		Preimage:  depositPreimage.String(),
	})
	require.Equal(t, http.StatusNoContent, res.Code)
	h.requireForwarded()

	session, err = h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	remaining := session.DepositSats - session.SpentSats

	// Closing is answered here too, with the refund the spec has the body
	// report.
	body = h.requireAnswered(h.send(deposit, &mpp.SessionPayload{
		Action:    mpp.SessionActionClose,
		SessionID: sessionID,
		Preimage:  depositPreimage.String(),
	}), "closed")
	require.EqualValues(t, remaining, body["refundSats"])
	require.Contains(
		t, []any{mpp.RefundStatusFailed, mpp.RefundStatusSucceeded},
		body["refundStatus"],
	)

	session, err = h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, "closed", session.Status)
}

// TestGrpcSessionControlIsRefused asserts a session top-up or close sent as a
// gRPC call is refused before it changes anything. Aperture answers those
// itself, and a gRPC call that ends without a response message fails on the
// client even when the action went through.
func TestGrpcSessionControlIsRefused(t *testing.T) {
	for _, level := range []auth.Level{"on", sessionTestFreebie} {
		t.Run(string(level), func(t *testing.T) {
			testGrpcSessionControlIsRefused(t, level)
		})
	}
}

func testGrpcSessionControlIsRefused(t *testing.T, authLevel auth.Level) {
	h := newSessionControlHarness(t, authLevel)
	ctx := context.Background()

	deposit, depositPreimage := h.challenge()
	res := h.send(deposit, &mpp.SessionPayload{
		Action:        mpp.SessionActionOpen,
		Preimage:      depositPreimage.String(),
		ReturnInvoice: returnInvoice(t),
	})
	require.Equal(t, http.StatusNoContent, res.Code)
	h.requireForwarded()

	sessionID := depositPreimage.Hash().String()
	before, err := h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)

	grpcHeader := http.Header{}
	grpcHeader.Set(hdrContentType, hdrTypeGrpc)

	topUp, topUpPreimage := h.challenge()
	for _, call := range []struct {
		challenge mpp.ChallengeEcho
		payload   *mpp.SessionPayload
	}{{
		challenge: topUp,
		payload: &mpp.SessionPayload{
			Action:        mpp.SessionActionTopUp,
			SessionID:     sessionID,
			TopUpPreimage: topUpPreimage.String(),
		},
	}, {
		challenge: deposit,
		payload: &mpp.SessionPayload{
			Action:    mpp.SessionActionClose,
			SessionID: sessionID,
			Preimage:  depositPreimage.String(),
		},
	}} {
		res := h.sendWith(call.challenge, call.payload, grpcHeader)
		require.Equal(t, http.StatusOK, res.Code)
		require.Equal(
			t, strconv.Itoa(int(codes.Unimplemented)),
			res.Header().Get(hdrGrpcStatus), call.payload.Action,
		)
		h.requireNotForwarded()
	}

	// Neither the top-up nor the close ran.
	after, err := h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, before.DepositSats, after.DepositSats)
	require.Equal(t, "open", after.Status)
}

// TestSessionCloseWithNothingLeft asserts a close with nothing left to refund
// still reports its refund, as zero and skipped.
func TestSessionCloseWithNothingLeft(t *testing.T) {
	h := newSessionControlHarness(t, "on")
	ctx := context.Background()

	deposit, depositPreimage := h.challenge()
	res := h.send(deposit, &mpp.SessionPayload{
		Action:        mpp.SessionActionOpen,
		Preimage:      depositPreimage.String(),
		ReturnInvoice: returnInvoice(t),
	})
	require.Equal(t, http.StatusNoContent, res.Code)
	h.requireForwarded()

	sessionID := depositPreimage.Hash().String()
	session, err := h.store.GetSession(ctx, sessionID)
	require.NoError(t, err)
	require.NoError(t, h.store.DeductSessionBalance(
		ctx, sessionID, session.DepositSats-session.SpentSats,
	))

	body := h.requireAnswered(h.send(deposit, &mpp.SessionPayload{
		Action:    mpp.SessionActionClose,
		SessionID: sessionID,
		Preimage:  depositPreimage.String(),
	}), "closed")
	require.Equal(t, map[string]any{
		"status":       "closed",
		"refundSats":   float64(0),
		"refundStatus": mpp.RefundStatusSkipped,
	}, body)
}

// TestGrpcSessionControlOnL402OnlyService asserts a gRPC request with a session
// credential is not refused by a service that never runs MPP. It is challenged
// like any other request without a valid L402.
func TestGrpcSessionControlOnL402OnlyService(t *testing.T) {
	h := newSessionControlHarness(t, "on")
	challenge, preimage := h.challenge()
	h.proxy.services[0].AuthScheme = auth.AuthSchemeL402

	grpcHeader := http.Header{}
	grpcHeader.Set(hdrContentType, hdrTypeGrpc)
	res := h.sendWith(challenge, &mpp.SessionPayload{
		Action:    mpp.SessionActionClose,
		SessionID: preimage.Hash().String(),
		Preimage:  preimage.String(),
	}, grpcHeader)
	require.NotEqual(
		t, strconv.Itoa(int(codes.Unimplemented)),
		res.Header().Get(hdrGrpcStatus),
	)
	h.requireNotForwarded()
}

// TestSessionControlActionReportsOnlyControl asserts which credentials the
// proxy treats as session control. Open and bearer pay for the request they
// arrive with and must still be served.
func TestSessionControlActionReportsOnlyControl(t *testing.T) {
	h := newSessionControlHarness(t, "on")
	controller, ok := h.proxy.authenticator.(auth.SessionController)
	require.True(t, ok)

	challenge, _ := h.challenge()
	header := func(action mpp.SessionAction) http.Header {
		payloadJSON, err := json.Marshal(&mpp.SessionPayload{
			Action: action,
		})
		require.NoError(t, err)
		encoded, err := mpp.EncodeCredential(&mpp.Credential{
			Challenge: challenge,
			Payload:   payloadJSON,
		})
		require.NoError(t, err)

		hdr := make(http.Header)
		hdr.Set("Authorization", mpp.AuthScheme+" "+encoded)

		return hdr
	}

	tests := []struct {
		action  mpp.SessionAction
		control bool
	}{
		{mpp.SessionActionOpen, false},
		{mpp.SessionActionBearer, false},
		{mpp.SessionActionTopUp, true},
		{mpp.SessionActionClose, true},
	}
	for _, tc := range tests {
		hdr := header(tc.action)
		action, ok := controller.SessionControlAction(&hdr)
		require.Equal(t, tc.control, ok, tc.action)
		if tc.control {
			require.Equal(t, tc.action, action)
		}
	}

	// A top-up payload under a challenge for another intent is not session
	// control.
	chargeChallenge := challenge
	chargeChallenge.Intent = mpp.IntentCharge
	payloadJSON, err := json.Marshal(&mpp.SessionPayload{
		Action: mpp.SessionActionTopUp,
	})
	require.NoError(t, err)
	encoded, err := mpp.EncodeCredential(&mpp.Credential{
		Challenge: chargeChallenge,
		Payload:   payloadJSON,
	})
	require.NoError(t, err)
	otherIntent := make(http.Header)
	otherIntent.Set("Authorization", mpp.AuthScheme+" "+encoded)
	_, ok = controller.SessionControlAction(&otherIntent)
	require.False(t, ok)

	// A charge credential, or no Payment credential at all, is not session
	// control.
	charge, _ := paymentCredentialHeader(t, mpp.IntentCharge)
	_, ok = controller.SessionControlAction(&charge)
	require.False(t, ok)

	empty := make(http.Header)
	_, ok = controller.SessionControlAction(&empty)
	require.False(t, ok)
}

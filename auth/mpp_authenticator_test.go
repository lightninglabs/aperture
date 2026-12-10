package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/mint"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// testRealm is the protection space every charge test issues challenges in.
const testRealm = "api.example.com"

// testHMACSecret is the server secret the charge tests bind challenges with.
var testHMACSecret = []byte("test-hmac-secret-key-32-bytes!!")

// mockChallenger implements mint.Challenger for testing.
type mockChallenger struct {
	paymentRequest string
	paymentHash    lntypes.Hash
	err            error
}

func (m *mockChallenger) NewChallenge(_ context.Context,
	price int64) (string, lntypes.Hash, error) {

	return m.paymentRequest, m.paymentHash, m.err
}

func (m *mockChallenger) Stop() {}

// mockInvoiceChecker implements InvoiceChecker for testing.
type mockInvoiceChecker struct {
	settledHashes map[lntypes.Hash]bool
}

func newMockInvoiceChecker() *mockInvoiceChecker {
	return &mockInvoiceChecker{
		settledHashes: make(map[lntypes.Hash]bool),
	}
}

func (m *mockInvoiceChecker) VerifyInvoiceStatus(hash lntypes.Hash,
	state lnrpc.Invoice_InvoiceState, _ time.Duration) error {

	if state == lnrpc.Invoice_SETTLED && m.settledHashes[hash] {
		return nil
	}
	return fmt.Errorf("invoice not settled")
}

// mockChargeStore is an in-memory ChargeStore. The claim is taken under a
// mutex, which stands in for the unique index the real store claims against:
// what matters to the authenticator is that exactly one of any number of
// simultaneous claims on a hash comes back true.
type mockChargeStore struct {
	mu sync.Mutex

	// consumed maps a spent payment hash to the expiry of the challenge
	// that named it.
	consumed map[lntypes.Hash]time.Time

	// failWith, when set, is returned by every call, standing in for a
	// database the proxy cannot reach.
	failWith error
}

var _ ChargeStore = (*mockChargeStore)(nil)

func newMockChargeStore() *mockChargeStore {
	return &mockChargeStore{
		consumed: make(map[lntypes.Hash]time.Time),
	}
}

// ConsumeCharge claims the hash for the caller, reporting false to everyone
// after the first.
func (m *mockChargeStore) ConsumeCharge(_ context.Context,
	paymentHash lntypes.Hash, _ string, expiresAt time.Time) (bool, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.failWith != nil {
		return false, m.failWith
	}

	if _, ok := m.consumed[paymentHash]; ok {
		return false, nil
	}

	m.consumed[paymentHash] = expiresAt

	return true, nil
}

// PruneConsumedCharges drops the records of challenges that expired before the
// given instant.
func (m *mockChargeStore) PruneConsumedCharges(_ context.Context,
	expiredBefore time.Time) (int64, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.failWith != nil {
		return 0, m.failWith
	}

	var pruned int64
	for hash, expiresAt := range m.consumed {
		if expiresAt.Before(expiredBefore) {
			delete(m.consumed, hash)
			pruned++
		}
	}

	return pruned, nil
}

// isConsumed reports whether the store still remembers the hash.
func (m *mockChargeStore) isConsumed(paymentHash lntypes.Hash) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, ok := m.consumed[paymentHash]

	return ok
}

// newTestChargeAuth builds a charge authenticator over a fresh in-memory
// consumption store, and returns both.
func newTestChargeAuth(t *testing.T, challenger mint.Challenger,
	checker InvoiceChecker) (*MPPAuthenticator, *mockChargeStore) {

	t.Helper()

	store := newMockChargeStore()
	auth, err := NewMPPAuthenticator(
		challenger, checker, testRealm, testHMACSecret, "regtest", nil,
		store,
	)
	require.NoError(t, err)

	return auth, store
}

// testPreimageAndHash generates a random preimage and its hash for testing.
func testPreimageAndHash(t require.TestingT) (lntypes.Preimage, lntypes.Hash) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}

	var preimage lntypes.Preimage
	_, err := rand.Read(preimage[:])
	require.NoError(t, err)
	return preimage, sha256.Sum256(preimage[:])
}

// testExpiry returns an expiry far enough ahead that a challenge carrying it is
// still live.
func testExpiry() string {
	return time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339)
}

// testChargeChallenge builds the challenge the server would have issued for the
// given payment hash, bound with the test HMAC secret and carrying the given
// expiry.
func testChargeChallenge(t require.TestingT, paymentHash lntypes.Hash,
	expires string) mpp.ChallengeEcho {

	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}

	chargeReq := &mpp.ChargeRequest{
		Amount:   "100",
		Currency: mpp.CurrencySat,
		MethodDetails: mpp.ChargeMethodDetails{
			Invoice:     "lnbcrt1000n1...",
			PaymentHash: hex.EncodeToString(paymentHash[:]),
			Network:     "regtest",
		},
	}
	encodedReq, err := mpp.EncodeRequest(chargeReq)
	require.NoError(t, err)

	params := &mpp.ChallengeParams{
		Realm:   testRealm,
		Method:  mpp.MethodLightning,
		Intent:  mpp.IntentCharge,
		Request: encodedReq,
		Expires: expires,
	}
	params.Opaque, err = encodeMPPChallengeBinding("test-service")
	require.NoError(t, err)
	params.ID = mpp.ComputeChallengeID(testHMACSecret, params)

	return mpp.ChallengeEcho{
		ID:      params.ID,
		Realm:   params.Realm,
		Method:  params.Method,
		Intent:  params.Intent,
		Request: params.Request,
		Expires: params.Expires,
		Opaque:  params.Opaque,
	}
}

// buildTestCredential creates a properly encoded MPP credential for testing.
func buildTestCredential(t require.TestingT, challenge mpp.ChallengeEcho,
	preimage lntypes.Preimage) http.Header {

	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}

	payload := mpp.ChargePayload{
		Preimage: hex.EncodeToString(preimage[:]),
	}
	payloadJSON, err := json.Marshal(payload)
	require.NoError(t, err)

	cred := &mpp.Credential{
		Challenge: challenge,
		Payload:   json.RawMessage(payloadJSON),
	}
	credJSON, err := json.Marshal(cred)
	require.NoError(t, err)

	h := make(http.Header)
	h.Set("Authorization", mpp.AuthScheme+" "+mpp.Base64URLEncode(credJSON))
	return h
}

// TestMPPAuthenticatorBindsChargeToService verifies that a payment made for
// one service cannot authorize a request to another. Refusing the wrong target
// must not consume the credential, so the service that minted it can still
// accept it afterward.
func TestMPPAuthenticatorBindsChargeToService(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)
	challenger := &mockChallenger{
		paymentRequest: "lnbcrt1n1...",
		paymentHash:    paymentHash,
	}
	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true
	auth, store := newTestChargeAuth(t, challenger, checker)

	header, err := auth.FreshChallengeHeader(
		context.Background(), "premium", 1,
	)
	require.NoError(t, err)
	params, err := mpp.ParseChallengeHeader(
		header.Get("WWW-Authenticate"),
	)
	require.NoError(t, err)

	credential := buildTestCredential(t, mpp.ChallengeEcho{
		ID:          params.ID,
		Realm:       params.Realm,
		Method:      params.Method,
		Intent:      params.Intent,
		Request:     params.Request,
		Expires:     params.Expires,
		Description: params.Description,
		Opaque:      params.Opaque,
		Digest:      params.Digest,
	}, preimage)

	require.False(t, auth.Accept(&credential, "vip"))
	require.False(t, store.isConsumed(paymentHash))
	require.True(t, auth.Accept(&credential, "premium"))
	require.True(t, store.isConsumed(paymentHash))
}

// paidCredential mints a settled payment and returns a credential for it, which
// is what an honest buyer holds after paying a 402.
func paidCredential(t require.TestingT,
	checker *mockInvoiceChecker) (http.Header, lntypes.Hash) {

	return paidCredentialForService(t, checker, "test-service")
}

// paidCredentialForService mints a settled payment credential bound to the
// named service.
func paidCredentialForService(t require.TestingT, checker *mockInvoiceChecker,
	serviceName string) (http.Header, lntypes.Hash) {

	preimage, paymentHash := testPreimageAndHash(t)
	checker.settledHashes[paymentHash] = true

	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	opaque, err := encodeMPPChallengeBinding(serviceName)
	require.NoError(t, err)
	challenge.Opaque = opaque
	params := challenge.ToChallengeParams()
	challenge.ID = mpp.ComputeChallengeID(testHMACSecret, params)

	return buildTestCredential(t, challenge, preimage), paymentHash
}

// TestMPPAuthenticatorAcceptValid verifies that a valid charge credential is
// accepted.
func TestMPPAuthenticatorAcceptValid(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)

	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	h := buildTestCredential(t, challenge, preimage)

	result := auth.Accept(&h, "test-service")
	require.True(t, result)
}

// TestMPPAuthenticatorAcceptInvalidPreimage verifies that a credential with a
// wrong preimage is rejected.
func TestMPPAuthenticatorAcceptInvalidPreimage(t *testing.T) {
	_, paymentHash := testPreimageAndHash(t)

	// Use a different preimage that doesn't match.
	var wrongPreimage lntypes.Preimage
	_, err := rand.Read(wrongPreimage[:])
	require.NoError(t, err)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	h := buildTestCredential(t, challenge, wrongPreimage)

	result := auth.Accept(&h, "test-service")
	require.False(t, result)

	// A credential that never proved the payment must not spend it either,
	// or anyone could burn a challenge they had not paid for.
	require.False(t, store.isConsumed(paymentHash))
}

// TestMPPAuthenticatorAcceptInvalidHMAC verifies that a credential with a
// tampered challenge ID is rejected.
func TestMPPAuthenticatorAcceptInvalidHMAC(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	// Use a fake challenge ID.
	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	challenge.ID = "tampered-challenge-id"
	h := buildTestCredential(t, challenge, preimage)

	result := auth.Accept(&h, "test-service")
	require.False(t, result)
	require.False(t, store.isConsumed(paymentHash))
}

// TestMPPAuthenticatorAcceptExpired verifies that an expired challenge is
// rejected.
func TestMPPAuthenticatorAcceptExpired(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	// Set expires to the past.
	pastExpiry := time.Now().Add(-1 * time.Hour).UTC().Format(time.RFC3339)

	challenge := testChargeChallenge(t, paymentHash, pastExpiry)
	h := buildTestCredential(t, challenge, preimage)

	result := auth.Accept(&h, "test-service")
	require.False(t, result)

	// An expired challenge is turned away before the store is reached,
	// which is what lets a consumption record be dropped once its expiry is
	// far enough in the past.
	require.False(t, store.isConsumed(paymentHash))
}

// TestMPPAuthenticatorAcceptMissingExpiry asserts that a challenge carrying no
// expiry at all is refused rather than being honoured forever.
//
// The server this code runs always stamps an expiry, and the expiry is covered
// by the challenge HMAC, so such a credential describes a challenge it never
// issued. Accepting it would also leave a consumption record that could never
// safely be pruned, since there would be no moment after which the credential
// was certain to be refused on its own.
func TestMPPAuthenticatorAcceptMissingExpiry(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	challenge := testChargeChallenge(t, paymentHash, "")
	h := buildTestCredential(t, challenge, preimage)

	require.False(t, auth.Accept(&h, "test-service"))
	require.False(t, store.isConsumed(paymentHash))
}

// TestMPPAuthenticatorAcceptUnsettled verifies that a credential for an
// unsettled invoice is rejected.
func TestMPPAuthenticatorAcceptUnsettled(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	// Don't mark the invoice as settled.
	checker := newMockInvoiceChecker()

	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	h := buildTestCredential(t, challenge, preimage)

	result := auth.Accept(&h, "test-service")
	require.False(t, result)

	// The payment is not spent, so a buyer answered while its HTLC was
	// still settling can present the very same credential again once the
	// invoice shows up as settled.
	require.False(t, store.isConsumed(paymentHash))

	checker.settledHashes[paymentHash] = true
	require.True(t, auth.Accept(&h, "test-service"))
}

// TestMPPAuthenticatorAcceptNonPayment verifies that non-Payment auth headers
// are silently ignored.
func TestMPPAuthenticatorAcceptNonPayment(t *testing.T) {
	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	// L402 header should be silently rejected.
	h := make(http.Header)
	h.Set("Authorization", "L402 abc123:deadbeef")
	require.False(t, auth.Accept(&h, "test-service"))

	// No header at all.
	h2 := make(http.Header)
	require.False(t, auth.Accept(&h2, "test-service"))
}

// TestMPPAuthenticatorAcceptWithProblem asserts that each refusal names the
// problem type the status code table of draft-httpauth-payment-00 assigns to
// it, and that a header carrying no charge credential names none, so another
// authenticator's reason is not overwritten.
func TestMPPAuthenticatorAcceptWithProblem(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	var wrongPreimage lntypes.Preimage
	_, err := rand.Read(wrongPreimage[:])
	require.NoError(t, err)

	pastExpiry := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	header := func(value string) http.Header {
		h := make(http.Header)
		if value != "" {
			h.Set("Authorization", value)
		}
		return h
	}

	tampered := testChargeChallenge(t, paymentHash, testExpiry())
	tampered.ID = "tampered-challenge-id"

	session := testChargeChallenge(t, paymentHash, testExpiry())
	session.Intent = mpp.IntentSession

	noPreimageJSON, err := json.Marshal(&mpp.Credential{
		Challenge: testChargeChallenge(t, paymentHash, testExpiry()),
		Payload:   json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	noPreimage := header(
		mpp.AuthScheme + " " + mpp.Base64URLEncode(noPreimageJSON),
	)

	tests := []struct {
		name    string
		header  http.Header
		problem string
	}{{
		name:   "no authorization header",
		header: header(""),
	}, {
		name:   "l402 credential",
		header: header("L402 abc123:deadbeef"),
	}, {
		name:   "session intent",
		header: buildTestCredential(t, session, preimage),
	}, {
		name:    "not base64url",
		header:  header(mpp.AuthScheme + " %%%"),
		problem: mpp.ProblemMalformedCredential,
	}, {
		name:    "empty token",
		header:  header(mpp.AuthScheme),
		problem: mpp.ProblemMalformedCredential,
	}, {
		name:    "payload without preimage",
		header:  noPreimage,
		problem: mpp.ProblemMalformedCredential,
	}, {
		name:    "unknown challenge",
		header:  buildTestCredential(t, tampered, preimage),
		problem: mpp.ProblemInvalidChallenge,
	}, {
		name: "expired challenge",
		header: buildTestCredential(
			t, testChargeChallenge(t, paymentHash, pastExpiry),
			preimage,
		),
		problem: mpp.ProblemPaymentExpired,
	}, {
		name: "wrong preimage",
		header: buildTestCredential(
			t, testChargeChallenge(t, paymentHash, testExpiry()),
			wrongPreimage,
		),
		problem: mpp.ProblemVerificationFailed,
	}, {
		name: "unsettled invoice",
		header: buildTestCredential(
			t, testChargeChallenge(t, paymentHash, testExpiry()),
			preimage,
		),
		problem: mpp.ProblemVerificationFailed,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			auth, _ := newTestChargeAuth(
				t, &mockChallenger{}, newMockInvoiceChecker(),
			)

			accepted, problem := auth.AcceptWithProblem(
				&tc.header, "test-service",
			)
			require.False(t, accepted)
			require.Equal(t, tc.problem, problem)
		})
	}

	// A paid credential is accepted with no problem, and presenting it
	// again names the challenge as already used.
	checker := newMockInvoiceChecker()
	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)
	paid, _ := paidCredential(t, checker)

	accepted, problem := auth.AcceptWithProblem(&paid, "test-service")
	require.True(t, accepted)
	require.Empty(t, problem)

	accepted, problem = auth.AcceptWithProblem(&paid, "test-service")
	require.False(t, accepted)
	require.Equal(t, mpp.ProblemInvalidChallenge, problem)
}

// TestMPPAuthenticatorRequiresChargeStore asserts that the authenticator
// refuses to exist without somewhere to record spent payments. Everything else
// it checks is a property of the payment rather than of the request carrying
// it, so an authenticator with nowhere to write could not tell a first
// presentation from a replay, and one payment would buy unlimited service.
func TestMPPAuthenticatorRequiresChargeStore(t *testing.T) {
	auth, err := NewMPPAuthenticator(
		&mockChallenger{}, newMockInvoiceChecker(), testRealm,
		testHMACSecret, "regtest", nil, nil,
	)
	require.Error(t, err)
	require.Nil(t, auth)
}

// TestMPPAuthenticatorFreshChallengeHeader verifies that a valid challenge
// header is generated.
func TestMPPAuthenticatorFreshChallengeHeader(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)
	_ = preimage

	auth, _ := newTestChargeAuth(
		t,
		&mockChallenger{
			paymentRequest: "lnbcrt1000n1ptest...",
			paymentHash:    paymentHash,
		},
		newMockInvoiceChecker(),
	)

	header, err := auth.FreshChallengeHeader(
		context.Background(), "test-service", 100,
	)
	require.NoError(t, err)

	// Should have a WWW-Authenticate: Payment header.
	values := header.Values("WWW-Authenticate")
	require.Len(t, values, 1)
	require.Contains(t, values[0], "Payment ")

	// Parse the challenge header.
	params, err := mpp.ParseChallengeHeader(values[0])
	require.NoError(t, err)
	require.Equal(t, testRealm, params.Realm)
	require.Equal(t, mpp.MethodLightning, params.Method)
	require.Equal(t, mpp.IntentCharge, params.Intent)
	require.NotEmpty(t, params.ID)
	require.NotEmpty(t, params.Request)
	require.NoError(t, verifyMPPChallengeBinding(
		params.Opaque, "test-service",
	))

	// Every challenge carries an expiry, which is what bounds how long a
	// record of its consumption has to be kept.
	require.NotEmpty(t, params.Expires)
	expiresAt, err := time.Parse(time.RFC3339, params.Expires)
	require.NoError(t, err)
	require.WithinDuration(
		t, time.Now().Add(DefaultChallengeExpiry), expiresAt,
		time.Minute,
	)

	// Verify the HMAC ID is valid.
	require.True(
		t, mpp.VerifyChallengeID(testHMACSecret, params, params.ID),
	)

	// Decode the request and verify contents.
	var chargeReq mpp.ChargeRequest
	err = mpp.DecodeRequest(params.Request, &chargeReq)
	require.NoError(t, err)
	require.Equal(t, "100", chargeReq.Amount)
	require.Equal(t, mpp.CurrencySat, chargeReq.Currency)
	require.Equal(t, "lnbcrt1000n1ptest...",
		chargeReq.MethodDetails.Invoice)
	require.Equal(t, hex.EncodeToString(paymentHash[:]),
		chargeReq.MethodDetails.PaymentHash)
	require.Equal(t, "regtest", chargeReq.MethodDetails.Network)
}

// TestMPPAuthenticatorReceiptHeader verifies that a receipt header is
// generated for a valid credential.
func TestMPPAuthenticatorReceiptHeader(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)

	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	challenge := testChargeChallenge(t, paymentHash, testExpiry())
	h := buildTestCredential(t, challenge, preimage)

	receiptHdr := auth.ReceiptHeader(&h, "test-service")
	require.NotNil(t, receiptHdr)

	// Parse the receipt.
	receipt, err := mpp.ParseReceiptHeader(receiptHdr)
	require.NoError(t, err)
	require.Equal(t, mpp.ReceiptStatusSuccess, receipt.Status)
	require.Equal(t, mpp.MethodLightning, receipt.Method)
	require.Equal(t, hex.EncodeToString(paymentHash[:]),
		receipt.Reference)
	require.NotEmpty(t, receipt.Timestamp)
	require.Equal(t, challenge.ID, receipt.ChallengeID)
}

// TestMPPAuthenticatorAcceptWrongIntent verifies that a session intent
// credential is not accepted by the charge authenticator.
func TestMPPAuthenticatorAcceptWrongIntent(t *testing.T) {
	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	// Build a credential with session intent.
	cred := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{
			ID:      "some-id",
			Realm:   testRealm,
			Method:  mpp.MethodLightning,
			Intent:  mpp.IntentSession,
			Request: "eyJ0ZXN0IjoiMSJ9",
		},
		Payload: json.RawMessage(`{"action":"bearer","sessionId":"abc","preimage":"deadbeef"}`),
	}

	credJSON, err := json.Marshal(cred)
	require.NoError(t, err)

	h := make(http.Header)
	h.Set("Authorization", mpp.AuthScheme+" "+mpp.Base64URLEncode(credJSON))

	result := auth.Accept(&h, "test-service")
	require.False(t, result)
}

// TestMPPAuthenticatorEndToEnd tests the full flow: generate challenge, then
// verify a credential built from it.
func TestMPPAuthenticatorEndToEnd(t *testing.T) {
	// Generate a preimage and hash.
	preimage, paymentHash := testPreimageAndHash(t)

	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, _ := newTestChargeAuth(
		t,
		&mockChallenger{
			paymentRequest: "lnbcrt1000n1ptest...",
			paymentHash:    paymentHash,
		},
		checker,
	)

	// Step 1: Generate a challenge.
	challengeHeader, err := auth.FreshChallengeHeader(
		context.Background(), "test-service", 100,
	)
	require.NoError(t, err)

	// Step 2: Parse the challenge.
	wwwAuth := challengeHeader.Get("WWW-Authenticate")
	params, err := mpp.ParseChallengeHeader(wwwAuth)
	require.NoError(t, err)

	// Step 3: Build a credential (client side).
	challenge := mpp.ChallengeEcho{
		ID:      params.ID,
		Realm:   params.Realm,
		Method:  params.Method,
		Intent:  params.Intent,
		Request: params.Request,
		Expires: params.Expires,
		Opaque:  params.Opaque,
	}
	credHeader := buildTestCredential(t, challenge, preimage)

	// Step 4: Verify the credential.
	result := auth.Accept(&credHeader, "test-service")
	require.True(t, result)

	// Step 5: Generate receipt.
	receiptHdr := auth.ReceiptHeader(&credHeader, "test-service")
	require.NotNil(t, receiptHdr)

	receipt, err := mpp.ParseReceiptHeader(receiptHdr)
	require.NoError(t, err)
	require.Equal(t, mpp.ReceiptStatusSuccess, receipt.Status)
}

// TestMPPAuthenticatorRefusesReplay asserts the property the whole store exists
// for: one paid invoice authorizes exactly one request. Nothing in the
// credential distinguishes its first presentation from its thousandth, so
// without a record of what has been spent the same bytes buy service forever.
func TestMPPAuthenticatorRefusesReplay(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	credHeader, paymentHash := paidCredential(t, checker)

	require.True(t, auth.Accept(&credHeader, "test-service"))
	require.True(t, store.isConsumed(paymentHash))

	// Every later presentation of the identical credential is refused, on
	// this service and on any other.
	for i := 0; i < 10; i++ {
		require.False(t, auth.Accept(&credHeader, "test-service"))
		require.False(t, auth.Accept(&credHeader, "other-service"))
	}
}

// TestMPPAuthenticatorDistinctPaymentsStillWork asserts the guard refuses
// replays rather than refusing service. A second, separately paid credential
// must still be honoured, including one issued after the first was spent.
func TestMPPAuthenticatorDistinctPaymentsStillWork(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)

	first, _ := paidCredential(t, checker)
	require.True(t, auth.Accept(&first, "test-service"))
	require.False(t, auth.Accept(&first, "test-service"))

	second, _ := paidCredential(t, checker)
	require.True(t, auth.Accept(&second, "test-service"))
	require.False(t, auth.Accept(&second, "test-service"))

	// And the first is still refused, so spending the second did not clear
	// the record of the first.
	require.False(t, auth.Accept(&first, "test-service"))
}

// TestMPPAuthenticatorConcurrentReplays asserts that consumption and acceptance
// are one act. This is the case a check-then-act implementation loses: every
// goroutine reads the payment as unspent, every one of them decides it is the
// first, and one payment buys as many requests as there are threads.
func TestMPPAuthenticatorConcurrentReplays(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)

	credHeader, _ := paidCredential(t, checker)

	const presentations = 32

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int

		// start holds every goroutine at the line until they can be
		// released together, so the presentations genuinely overlap
		// rather than trickling through one after another.
		start = make(chan struct{})
	)

	for i := 0; i < presentations; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			<-start

			// Each goroutine presents its own copy of the very same
			// bytes, as separate requests would.
			header := credHeader.Clone()
			ok := auth.Accept(&header, "test-service")

			mu.Lock()
			defer mu.Unlock()

			if ok {
				accepted++
			}
		}()
	}

	close(start)
	wg.Wait()

	require.Equal(t, 1, accepted)
}

// TestMPPAuthenticatorFailsClosedOnStoreError asserts that a proxy that cannot
// reach its store refuses the request rather than serving it. A store that
// cannot answer is a store that cannot tell a first presentation from a replay,
// and guessing in the buyer's favour is how one payment becomes unlimited
// service during an outage.
func TestMPPAuthenticatorFailsClosedOnStoreError(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	credHeader, _ := paidCredential(t, checker)

	store.failWith = fmt.Errorf("database is on fire")
	require.False(t, auth.Accept(&credHeader, "test-service"))

	// The payment was never spent, so the buyer is not out of pocket once
	// the store comes back.
	store.failWith = nil
	require.True(t, auth.Accept(&credHeader, "test-service"))
}

// TestMPPAuthenticatorPruneKeepsLiveRecords asserts that the sweep only drops
// records that can no longer change an answer. A record whose challenge is
// still live must survive it, because dropping that one would let the
// credential naming it be presented a second time.
func TestMPPAuthenticatorPruneKeepsLiveRecords(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	// One credential whose challenge is still live.
	live, liveHash := paidCredential(t, checker)
	require.True(t, auth.Accept(&live, "test-service"))

	// And one whose challenge expired long ago. It was spent while it was
	// still live, which is why its record is there at all.
	stalePreimage, staleHash := testPreimageAndHash(t)
	checker.settledHashes[staleHash] = true
	staleExpiry := time.Now().Add(-2 * time.Hour).UTC()
	stale := buildTestCredential(t, testChargeChallenge(
		t, staleHash, staleExpiry.Format(time.RFC3339),
	), stalePreimage)

	consumed, err := store.ConsumeCharge(
		context.Background(), staleHash, "stale-challenge", staleExpiry,
	)
	require.NoError(t, err)
	require.True(t, consumed)

	auth.prune()

	// The expired record is gone and the live one is not.
	require.False(t, store.isConsumed(staleHash))
	require.True(t, store.isConsumed(liveHash))

	// Losing the expired record cannot resurrect its credential, because
	// the challenge is refused on its own expiry.
	require.False(t, auth.Accept(&stale, "test-service"))

	// The live credential is still refused a second time, which is what the
	// surviving record buys.
	require.False(t, auth.Accept(&live, "test-service"))
}

// TestMPPAuthenticatorPruneRespectsRetentionMargin asserts that a record is not
// dropped the instant its challenge expires. The clock that decides a challenge
// has expired and the clock that decides a record may go need not be the same
// one, so the sweep keeps a record for a margin past the expiry.
func TestMPPAuthenticatorPruneRespectsRetentionMargin(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, store := newTestChargeAuth(t, &mockChallenger{}, checker)

	_, paymentHash := testPreimageAndHash(t)

	// A challenge that expired a moment ago, well inside the margin.
	justExpired := time.Now().Add(-time.Second).UTC()
	consumed, err := store.ConsumeCharge(
		context.Background(), paymentHash, "recent", justExpired,
	)
	require.NoError(t, err)
	require.True(t, consumed)

	auth.prune()
	require.True(t, store.isConsumed(paymentHash))

	// Only once the margin has gone by as well does the record become
	// eligible.
	auth.retentionMargin = 0
	auth.prune()
	require.False(t, store.isConsumed(paymentHash))
}

// TestMPPAuthenticatorPruneLoopStops asserts the sweep is a goroutine the proxy
// can shut down, and that stopping it twice is not an error.
func TestMPPAuthenticatorPruneLoopStops(t *testing.T) {
	auth, store := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	_, paymentHash := testPreimageAndHash(t)
	consumed, err := store.ConsumeCharge(
		context.Background(), paymentHash, "old",
		time.Now().Add(-24*time.Hour).UTC(),
	)
	require.NoError(t, err)
	require.True(t, consumed)

	// The loop sweeps once on entry, so the long expired record goes
	// without waiting for a tick.
	auth.Start()
	require.Eventually(t, func() bool {
		return !store.isConsumed(paymentHash)
	}, time.Second, 10*time.Millisecond)

	auth.Stop()
	auth.Stop()
}

// TestMPPAuthenticatorAcceptsOncePerPayment is the property behind every case
// above: over any interleaving of first presentations and replays, the number
// of requests served equals the number of distinct payments made. A guard that
// refuses too much would serve fewer, and the replay this fixes served more.
func TestMPPAuthenticatorAcceptsOncePerPayment(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		checker := newMockInvoiceChecker()

		store := newMockChargeStore()
		auth, err := NewMPPAuthenticator(
			&mockChallenger{}, checker, testRealm, testHMACSecret,
			"regtest", nil, store,
		)
		require.NoError(rt, err)

		// A handful of separately paid credentials, and a sequence of
		// presentations drawn freely from them, so a credential can
		// appear before, after and among its own replays.
		numPayments := rapid.IntRange(1, 6).Draw(rt, "numPayments")

		creds := make([]http.Header, numPayments)
		for i := range creds {
			creds[i], _ = paidCredential(rt, checker)
		}

		presentations := rapid.SliceOfN(
			rapid.IntRange(0, numPayments-1), 1, 40,
		).Draw(rt, "presentations")

		var (
			accepted int
			seen     = make(map[int]bool)
		)
		for _, idx := range presentations {
			header := creds[idx].Clone()
			if auth.Accept(&header, "test-service") {
				accepted++

				// A payment must never be served twice, so the
				// first acceptance of each is the only one.
				require.False(rt, seen[idx])
				seen[idx] = true
			}
		}

		// Exactly the payments that were presented at all were served,
		// each of them once.
		require.Equal(rt, len(seen), accepted)
		for _, idx := range presentations {
			require.True(rt, seen[idx])
		}
	})
}

// TestMPPAuthenticatorReusableChargeOnMeteredService verifies that the
// reusable-charge policy turns a repeat presentation from a refused replay
// into an accepted request, and only on the services the policy names.
//
// On a metered service the credential is the key to a prepaid usage bundle:
// the metering pipeline debits every request against the bundle and refuses
// when it runs dry, so the draw-down is what bounds the spend and the
// credential has to stay presentable. Everywhere else the spec's single-use
// rule stands.
func TestMPPAuthenticatorReusableChargeOnMeteredService(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)

	auth.SetReusableChargePolicy(func(serviceName string) bool {
		return serviceName == "metered-service"
	})

	// On the metered service, the same credential keeps working: the
	// second presentation is the buyer spending the rest of its bundle.
	h, _ := paidCredentialForService(t, checker, "metered-service")
	require.True(t, auth.Accept(&h, "metered-service"))
	require.True(t, auth.Accept(&h, "metered-service"))

	// On a service the policy does not name, the strict rule stands: the
	// first presentation spends the payment and the second is a replay.
	h2, _ := paidCredentialForService(t, checker, "strict-service")
	require.True(t, auth.Accept(&h2, "strict-service"))
	require.False(t, auth.Accept(&h2, "strict-service"))
}

// TestMPPAuthenticatorNilReusablePolicyStaysStrict verifies that clearing the
// policy restores the single-use rule everywhere, so a deployment that
// removes its metered services does not keep serving replays.
func TestMPPAuthenticatorNilReusablePolicyStaysStrict(t *testing.T) {
	checker := newMockInvoiceChecker()
	auth, _ := newTestChargeAuth(t, &mockChallenger{}, checker)

	auth.SetReusableChargePolicy(func(string) bool { return true })
	auth.SetReusableChargePolicy(nil)

	h, _ := paidCredentialForService(t, checker, "metered-service")
	require.True(t, auth.Accept(&h, "metered-service"))
	require.False(t, auth.Accept(&h, "metered-service"))
}

// TestMPPAuthenticatorReceiptWrongIntent verifies that the charge
// authenticator declines to produce a receipt for a session credential rather
// than misreading the session request as a charge request and emitting a
// receipt with an empty reference.
func TestMPPAuthenticatorReceiptWrongIntent(t *testing.T) {
	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)
	preimage, paymentHash := testPreimageAndHash(t)

	challenge, _ := buildSessionChallenge(
		t, testHMACSecret, paymentHash, 300,
	)
	h := buildSessionCredential(t, challenge, &mpp.SessionPayload{
		Action:        mpp.SessionActionOpen,
		Preimage:      hex.EncodeToString(preimage[:]),
		ReturnInvoice: testReturnInvoice(t, paymentHash),
	})

	require.Nil(t, auth.ReceiptHeader(&h, "test-service"))
}

// TestMPPAuthenticatorReceiptForgedCredential verifies that no receipt is
// stamped from a credential that parses but was never verified: a challenge ID
// the server did not mint, or a minted challenge presented with a preimage
// that does not settle its payment hash.
func TestMPPAuthenticatorReceiptForgedCredential(t *testing.T) {
	preimage, paymentHash := testPreimageAndHash(t)
	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	// An attacker-chosen payment hash under a challenge ID that does not
	// carry the server's HMAC.
	forged := testChargeChallenge(t, paymentHash, testExpiry())
	forged.ID = "forged-challenge-id"
	h := buildTestCredential(t, forged, preimage)
	require.Nil(t, auth.ReceiptHeader(&h, "test-service"))

	// A genuine challenge, but a preimage that does not match its hash.
	genuine := testChargeChallenge(t, paymentHash, testExpiry())
	wrong, _ := testPreimageAndHash(t)
	h = buildTestCredential(t, genuine, wrong)
	require.Nil(t, auth.ReceiptHeader(&h, "test-service"))

	// The same genuine challenge bound to a different service.
	h = buildTestCredential(t, genuine, preimage)
	require.Nil(t, auth.ReceiptHeader(&h, "other-service"))

	// Sanity check: the honest credential still earns a receipt.
	require.NotNil(t, auth.ReceiptHeader(&h, "test-service"))
}

// TestMPPAuthenticatorChallengeExpiryValidation verifies that only positive
// expiries up to the cap are accepted, and that 30 days works.
func TestMPPAuthenticatorChallengeExpiryValidation(t *testing.T) {
	auth, _ := newTestChargeAuth(
		t, &mockChallenger{}, newMockInvoiceChecker(),
	)

	require.Error(t, auth.SetChallengeExpiry(0))
	require.Error(t, auth.SetChallengeExpiry(-time.Minute))
	require.Error(t, auth.SetChallengeExpiry(MaxChallengeExpiry+1))
	require.NoError(t, auth.SetChallengeExpiry(30*24*time.Hour))
	require.NoError(t, auth.SetChallengeExpiry(MaxChallengeExpiry))
}

// TestMPPAuthenticatorChallengeExpiryMintsAndBounds verifies that the
// configured expiry is what a fresh challenge carries, that a metered
// credential is accepted again past the old default but inside the
// configured expiry, and that it is refused after the configured expiry.
func TestMPPAuthenticatorChallengeExpiryMintsAndBounds(t *testing.T) {
	const expiry = 30 * 24 * time.Hour

	start := time.Now()
	now := start

	preimage, paymentHash := testPreimageAndHash(t)
	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, _ := newTestChargeAuth(t, &mockChallenger{
		paymentRequest: "lnbcrt1000n1ptest...",
		paymentHash:    paymentHash,
	}, checker)
	auth.now = func() time.Time { return now }
	require.NoError(t, auth.SetChallengeExpiry(expiry))
	auth.SetReusableChargePolicy(func(name string) bool {
		return name == "test-service"
	})

	// Mint a real challenge and answer it with the preimage.
	header, err := auth.FreshChallengeHeader(
		context.Background(), "test-service", 100,
	)
	require.NoError(t, err)
	params, err := mpp.ParseChallengeHeader(
		header.Values("WWW-Authenticate")[0],
	)
	require.NoError(t, err)
	expiresAt, err := time.Parse(time.RFC3339, params.Expires)
	require.NoError(t, err)
	require.WithinDuration(t, start.Add(expiry), expiresAt, 2*time.Second)

	cred := buildTestCredential(t, mpp.ChallengeEcho{
		ID:      params.ID,
		Realm:   params.Realm,
		Method:  params.Method,
		Intent:  params.Intent,
		Request: params.Request,
		Expires: params.Expires,
		Opaque:  params.Opaque,
	}, preimage)

	// First use, then re-presented well past the old 15 minute default
	// but inside the configured expiry.
	h := cred.Clone()
	require.True(t, auth.Accept(&h, "test-service"))

	now = start.Add(DefaultChallengeExpiry + time.Hour)
	h = cred.Clone()
	require.True(t, auth.Accept(&h, "test-service"))

	now = start.Add(expiry - time.Hour)
	h = cred.Clone()
	require.True(t, auth.Accept(&h, "test-service"))

	// Past the configured expiry the credential is refused.
	now = start.Add(expiry + time.Minute)
	h = cred.Clone()
	require.False(t, auth.Accept(&h, "test-service"))
}

// TestMPPAuthenticatorLongExpiryStaysSingleUse verifies that a long expiry
// does not let a charge credential be replayed on a service the reusable
// policy does not name, at any point inside its validity window.
func TestMPPAuthenticatorLongExpiryStaysSingleUse(t *testing.T) {
	const expiry = 30 * 24 * time.Hour

	start := time.Now()
	now := start

	preimage, paymentHash := testPreimageAndHash(t)
	checker := newMockInvoiceChecker()
	checker.settledHashes[paymentHash] = true

	auth, store := newTestChargeAuth(t, &mockChallenger{
		paymentRequest: "lnbcrt1000n1ptest...",
		paymentHash:    paymentHash,
	}, checker)
	auth.now = func() time.Time { return now }
	require.NoError(t, auth.SetChallengeExpiry(expiry))

	// Only a different service is metered, so this one is strict.
	auth.SetReusableChargePolicy(func(name string) bool {
		return name == "metered-service"
	})

	header, err := auth.FreshChallengeHeader(
		context.Background(), "test-service", 100,
	)
	require.NoError(t, err)
	params, err := mpp.ParseChallengeHeader(
		header.Values("WWW-Authenticate")[0],
	)
	require.NoError(t, err)
	cred := buildTestCredential(t, mpp.ChallengeEcho{
		ID:      params.ID,
		Realm:   params.Realm,
		Method:  params.Method,
		Intent:  params.Intent,
		Request: params.Request,
		Expires: params.Expires,
		Opaque:  params.Opaque,
	}, preimage)

	h := cred.Clone()
	require.True(t, auth.Accept(&h, "test-service"))

	// Replays are refused immediately, past the old default, and just
	// before the long expiry.
	for _, d := range []time.Duration{
		0, DefaultChallengeExpiry + time.Minute, expiry - time.Minute,
	} {
		now = start.Add(d)
		h = cred.Clone()
		require.False(t, auth.Accept(&h, "test-service"))
	}

	// The consumption record survives a prune run well past the old
	// default, because it is kept until the challenge's own expiry plus
	// the retention margin.
	now = start.Add(DefaultChallengeExpiry + 2*time.Hour)
	auth.prune()
	require.True(t, store.isConsumed(paymentHash))
	h = cred.Clone()
	require.False(t, auth.Accept(&h, "test-service"))
}

// ctxTxnRecorder is a transaction recorder that, like a database, fails a
// write whose context is done, and keeps the deadline of each write.
type ctxTxnRecorder struct {
	deadlines chan time.Time
}

func (c *ctxTxnRecorder) RecordMPPTransaction(ctx context.Context,
	_ []byte, _ string, _ int64, _ string) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	deadline, _ := ctx.Deadline()
	c.deadlines <- deadline

	return nil
}

// TestMPPChallengeTransactionWrite checks that the pending transaction of a
// charge challenge is recorded even if the challenge context ended after the
// invoice was added, and that the write still has a deadline of its own.
func TestMPPChallengeTransactionWrite(t *testing.T) {
	t.Parallel()

	_, paymentHash := testPreimageAndHash(t)
	recorder := &ctxTxnRecorder{deadlines: make(chan time.Time, 1)}

	auth, err := NewMPPAuthenticator(
		&mockChallenger{
			paymentRequest: "lnbcrt1000n1ptest...",
			paymentHash:    paymentHash,
		},
		newMockInvoiceChecker(), testRealm, testHMACSecret, "regtest",
		recorder, newMockChargeStore(),
	)
	require.NoError(t, err)

	// The mock challenger answers whatever the context, so this stands
	// for a context that ends once the invoice is added.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err = auth.FreshChallengeHeader(ctx, "test-service", 100)
	require.NoError(t, err)

	select {
	case deadline := <-recorder.deadlines:
		require.WithinDuration(
			t, start.Add(txnRecordTimeout), deadline, time.Second,
		)

	default:
		t.Fatal("the pending transaction was not recorded")
	}
}

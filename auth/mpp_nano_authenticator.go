package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightningnetwork/lnd/lntypes"
)

// nanoAmountTagSpace bounds the per-challenge amount tag in raw. A tag below
// 10^12 raw is worth less than 10^-18 XNO, so it changes nothing about the
// price, while making it a one in a trillion chance that a challenge minted
// for someone else asks for the same amount as a given payment.
var nanoAmountTagSpace = big.NewInt(1_000_000_000_000)

// nanoConsumeDomain separates the records of spent Nano blocks from those of
// spent Lightning payment hashes, which share the charge store.
const nanoConsumeDomain = "aperture/mpp/nano/block:"

// MPPNanoConfig configures an MPPNanoAuthenticator.
type MPPNanoConfig struct {
	// Account is the nano_ address every challenge asks to be paid.
	Account string

	// RawPerSat converts a service price in satoshis to raw. It is fixed
	// by the operator; no exchange rate is fetched.
	RawPerSat *big.Int

	// Node looks up the blocks that credentials name.
	Node NanoBlockLooker

	// Realm is the protection space used in challenges.
	Realm string

	// HMACSecret binds challenges statelessly.
	HMACSecret []byte

	// ChargeStore records which blocks have already bought a request. It
	// is required.
	ChargeStore ChargeStore

	// ChallengeExpiry is how long a challenge stays presentable. Zero
	// means DefaultChallengeExpiry.
	ChallengeExpiry time.Duration
}

// MPPNanoAuthenticator implements the Payment HTTP Authentication Scheme for
// the "charge" intent with the "nano" payment method. A challenge asks for an
// exact amount of raw, unique to the challenge, to be sent to the configured
// account; the credential names the hash of the send block, which is checked
// against a Nano node with block_info. It never holds keys or sends funds.
//
// It shares the charge store with the Lightning charge authenticator, whose
// background sweep prunes both kinds of record.
type MPPNanoAuthenticator struct {
	cfg MPPNanoConfig

	// recipient is the public key of cfg.Account.
	recipient [32]byte

	now func() time.Time

	// accepted holds the credentials Accept let through that have not
	// yet been given a receipt, keyed by challenge ID and block hash, with
	// the expiry of their challenge. A block hash alone proves nothing
	// about payment, so ReceiptHeader issues receipts only from here.
	acceptedMu sync.Mutex
	accepted   map[string]time.Time
}

var _ Authenticator = (*MPPNanoAuthenticator)(nil)
var _ ReceiptProvider = (*MPPNanoAuthenticator)(nil)
var _ SchemeTagged = (*MPPNanoAuthenticator)(nil)

// NewMPPNanoAuthenticator creates a Nano charge authenticator.
func NewMPPNanoAuthenticator(cfg MPPNanoConfig) (*MPPNanoAuthenticator,
	error) {

	if cfg.ChargeStore == nil {
		return nil, fmt.Errorf("MPP nano: a charge store is " +
			"required, without one every charge credential can " +
			"be replayed")
	}
	if cfg.Node == nil {
		return nil, fmt.Errorf("MPP nano: a node is required")
	}
	if cfg.RawPerSat == nil || cfg.RawPerSat.Sign() <= 0 {
		return nil, fmt.Errorf("MPP nano: raw per sat must be positive")
	}
	recipient, err := mpp.DecodeNanoAddress(cfg.Account)
	if err != nil {
		return nil, fmt.Errorf("MPP nano: account: %w", err)
	}
	if cfg.ChallengeExpiry == 0 {
		cfg.ChallengeExpiry = DefaultChallengeExpiry
	}
	if err := ValidateChallengeExpiry(cfg.ChallengeExpiry); err != nil {
		return nil, err
	}

	return &MPPNanoAuthenticator{
		cfg:       cfg,
		recipient: recipient,
		now:       time.Now,
		accepted:  make(map[string]time.Time),
	}, nil
}

// Scheme returns the authentication scheme identifier.
//
// NOTE: This implements the SchemeTagged interface.
func (a *MPPNanoAuthenticator) Scheme() string {
	return AuthSchemeMPP
}

// FreshChallengeHeader returns a WWW-Authenticate: Payment header with a Nano
// charge challenge for the given price in satoshis.
//
// NOTE: This is part of the Authenticator interface.
func (a *MPPNanoAuthenticator) FreshChallengeHeader(_ context.Context,
	serviceName string, servicePrice int64) (http.Header, error) {

	if servicePrice <= 0 {
		return nil, fmt.Errorf("MPP nano: price must be positive")
	}

	// The amount is the price plus a random tag, so that this challenge
	// and no other asks for it. It is frozen into the request, which the
	// challenge HMAC covers.
	tag, err := rand.Int(rand.Reader, nanoAmountTagSpace)
	if err != nil {
		return nil, fmt.Errorf("MPP nano: amount tag: %w", err)
	}
	amount := new(big.Int).Mul(big.NewInt(servicePrice), a.cfg.RawPerSat)
	amount.Add(amount, tag.Add(tag, big.NewInt(1)))

	encodedRequest, err := mpp.EncodeRequest(&mpp.NanoChargeRequest{
		Amount:    amount.String(),
		Currency:  mpp.CurrencyXNO,
		Recipient: mpp.EncodeNanoAddress(a.recipient),
		MethodDetails: mpp.NanoChargeMethodDetails{
			Network: mpp.NanoNetworkMainnet,
			Binding: mpp.NanoBindingExactAmount,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("MPP nano: encode request: %w", err)
	}

	opaque, err := encodeMPPChallengeBinding(serviceName)
	if err != nil {
		return nil, err
	}

	params := &mpp.ChallengeParams{
		Realm:   a.cfg.Realm,
		Method:  mpp.MethodNano,
		Intent:  mpp.IntentCharge,
		Request: encodedRequest,
		Expires: a.now().Add(a.cfg.ChallengeExpiry).UTC().Format(
			time.RFC3339,
		),
		Opaque: opaque,
	}
	params.ID = mpp.ComputeChallengeID(a.cfg.HMACSecret, params)

	header := make(http.Header)
	mpp.SetChallengeHeader(header, params)

	return header, nil
}

// nanoCredential is a Nano charge credential whose challenge this
// authenticator minted for the resource at hand.
type nanoCredential struct {
	challengeID string
	expiresAt   time.Time
	request     mpp.NanoChargeRequest
	amount      *big.Int
	hash        [32]byte
}

// key identifies the credential in the accepted set.
func (c *nanoCredential) key() string {
	return c.challengeID + "|" + hex.EncodeToString(c.hash[:])
}

// parseCredential returns the Nano charge credential in the header if it
// answers a live challenge minted here for serviceName, and nil otherwise.
func (a *MPPNanoAuthenticator) parseCredential(header *http.Header,
	serviceName string) *nanoCredential {

	cred, err := mpp.ParseCredential(header)
	if err != nil || cred.Challenge.Method != mpp.MethodNano ||
		cred.Challenge.Intent != mpp.IntentCharge {

		return nil
	}

	params := cred.Challenge.ToChallengeParams()
	if !mpp.VerifyChallengeID(a.cfg.HMACSecret, params, cred.Challenge.ID) {
		log.Debugf("MPP nano: Challenge ID verification failed")
		return nil
	}
	err = verifyMPPChallengeBinding(cred.Challenge.Opaque, serviceName)
	if err != nil {
		log.Debugf("MPP nano: %v", err)
		return nil
	}

	expiresAt, err := time.Parse(time.RFC3339, cred.Challenge.Expires)
	if err != nil || a.now().After(expiresAt) {
		log.Debugf("MPP nano: Challenge expired or carries no expiry")
		return nil
	}

	out := &nanoCredential{
		challengeID: cred.Challenge.ID,
		expiresAt:   expiresAt,
	}
	err = mpp.DecodeRequest(cred.Challenge.Request, &out.request)
	if err != nil {
		return nil
	}

	// The HMAC proves we minted the request, but the account may have
	// been reconfigured since, and a payment to the old one is not ours.
	pub, err := mpp.DecodeNanoAddress(out.request.Recipient)
	if err != nil || pub != a.recipient ||
		out.request.Currency != mpp.CurrencyXNO {

		return nil
	}

	amount, ok := new(big.Int).SetString(out.request.Amount, 10)
	if !ok || amount.Sign() <= 0 {
		return nil
	}
	out.amount = amount

	var payload mpp.NanoChargePayload
	if err := json.Unmarshal(cred.Payload, &payload); err != nil {
		return nil
	}
	hash, err := hex.DecodeString(payload.Hash)
	if err != nil || len(hash) != len(out.hash) {
		return nil
	}
	copy(out.hash[:], hash)

	return out
}

// Accept returns whether the header carries a Nano charge credential naming a
// confirmed send of exactly the challenge's amount to the configured account,
// whose block has not bought a request before.
//
// NOTE: This is part of the Authenticator interface.
func (a *MPPNanoAuthenticator) Accept(header *http.Header,
	serviceName string) bool {

	cred := a.parseCredential(header, serviceName)
	if cred == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), nanoNodeTimeout,
	)
	defer cancel()

	block, err := a.cfg.Node.BlockInfo(ctx, cred.hash)
	if err != nil {
		log.Debugf("MPP nano: Block lookup failed: %v", err)
		return false
	}

	// An unconfirmed block is refused without being consumed, so the
	// client can present it again once it is cemented.
	if block.Confirmed != nanoRPCTrue {
		log.Debugf("MPP nano: Block %x not confirmed", cred.hash[:])
		return false
	}
	if block.Contents.Type != "state" || block.Subtype != "send" {
		log.Debugf("MPP nano: Block %x is not a send", cred.hash[:])
		return false
	}
	payee, err := mpp.DecodeNanoAddress(block.Contents.LinkAsAccount)
	if err != nil || payee != a.recipient {
		log.Debugf("MPP nano: Block %x pays another account",
			cred.hash[:])
		return false
	}

	// The amount is the binding between payment and challenge, so it must
	// match exactly: less is underpayment, and more cannot be told apart
	// from a payment made for another challenge.
	amount, ok := new(big.Int).SetString(block.Amount, 10)
	if !ok || amount.Cmp(cred.amount) != 0 {
		log.Debugf("MPP nano: Block %x amount %s, challenge asks %s",
			cred.hash[:], block.Amount, cred.amount)
		return false
	}

	// One block buys one request. The claim is atomic in the store, so
	// concurrent presentations see exactly one success between them.
	storeCtx, storeCancel := context.WithTimeout(
		context.Background(), consumeTimeout,
	)
	defer storeCancel()

	consumed, err := a.cfg.ChargeStore.ConsumeCharge(
		storeCtx, nanoConsumeKey(cred.hash), cred.challengeID,
		cred.expiresAt,
	)
	if err != nil {
		log.Errorf("MPP nano: Unable to consume block %x: %v",
			cred.hash[:], err)
		return false
	}
	if !consumed {
		log.Warnf("MPP nano: Refusing reused block %x on service %s",
			cred.hash[:], serviceName)
		return false
	}

	a.acceptedMu.Lock()
	now := a.now()
	for k, exp := range a.accepted {
		if now.After(exp) {
			delete(a.accepted, k)
		}
	}
	a.accepted[cred.key()] = cred.expiresAt
	a.acceptedMu.Unlock()

	log.Debugf("MPP nano: Charge credential accepted for service %s",
		serviceName)

	return true
}

// nanoConsumeKey is the charge store key of a Nano block.
func nanoConsumeKey(hash [32]byte) lntypes.Hash {
	return sha256.Sum256(append([]byte(nanoConsumeDomain), hash[:]...))
}

// ReceiptHeader returns a Payment-Receipt header for a Nano charge credential
// that Accept let through.
//
// NOTE: This is part of the ReceiptProvider interface.
func (a *MPPNanoAuthenticator) ReceiptHeader(header *http.Header,
	serviceName string) http.Header {

	cred := a.parseCredential(header, serviceName)
	if cred == nil {
		return nil
	}

	a.acceptedMu.Lock()
	_, ok := a.accepted[cred.key()]
	delete(a.accepted, cred.key())
	a.acceptedMu.Unlock()
	if !ok {
		return nil
	}

	receiptHeader := make(http.Header)
	err := mpp.SetReceiptHeader(receiptHeader, &mpp.Receipt{
		Status:      mpp.ReceiptStatusSuccess,
		Method:      mpp.MethodNano,
		Timestamp:   a.now().UTC().Format(time.RFC3339),
		Reference:   strings.ToUpper(hex.EncodeToString(cred.hash[:])),
		ChallengeID: cred.challengeID,
	})
	if err != nil {
		log.Errorf("MPP nano: Failed to set receipt header: %v", err)
		return nil
	}

	return receiptHeader
}

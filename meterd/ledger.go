package meterd

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"

	"github.com/lightningnetwork/lnd/lntypes"
	"gopkg.in/macaroon.v2"
)

// UsageSource says how the tokens of a debit were determined.
type UsageSource uint8

const (
	// UsageSplit means the response's usage object carried the prompt
	// and completion split.
	UsageSplit UsageSource = iota + 1

	// UsageTotal means the usage object carried only a total count.
	UsageTotal

	// UsageEstimate means no usage object was found and the response
	// settled at the authorization's estimate: a stream the client
	// abandoned, or a successful body without usage, for example.
	UsageEstimate

	// UsageNone means no usage object was found and nothing was debited:
	// an empty response, an upstream error, or a stream that ended in an
	// error event.
	UsageNone
)

// String returns the source's name as stored by ledgers.
func (s UsageSource) String() string {
	switch s {
	case UsageSplit:
		return "split"

	case UsageTotal:
		return "total"

	case UsageEstimate:
		return "estimate"

	case UsageNone:
		return "none"

	default:
		return "unknown"
	}
}

// UsageRecord describes one debit: the bundle tokens drawn and the usage that
// determined them. It is what a UsageLedger stores for each metered response.
type UsageRecord struct {
	// Tokens is the number of bundle tokens debited.
	Tokens int64

	// Source says which of the fields below determined Tokens.
	Source UsageSource

	// PromptTokens, CachedTokens and CompletionTokens are the usage split
	// when Source is UsageSplit. CachedTokens is the part of PromptTokens
	// served from the upstream's prompt cache.
	PromptTokens     int64
	CachedTokens     int64
	CompletionTokens int64

	// TotalTokens is the reported total when Source is UsageTotal.
	TotalTokens int64

	// ReservedEstimate and SettleEstimate are the estimates the
	// authorization returned when Source is UsageEstimate. Tokens is the
	// smaller of the two, or ReservedEstimate when SettleEstimate is zero,
	// so a buyer holding the record can check a settled debit too.
	ReservedEstimate int64
	SettleEstimate   int64

	// Weighted reports whether Tokens is the split weighted by the rates
	// below, rather than the plain token count. A split is weighted
	// whenever the booked model's rates resolve.
	Weighted bool

	// InputMsatPerThousandTokens, OutputMsatPerThousandTokens and
	// CachedInputPermille are the rates a weighted debit was computed
	// with. With them, anyone holding the record can recompute Tokens
	// exactly.
	InputMsatPerThousandTokens  int64
	OutputMsatPerThousandTokens int64
	CachedInputPermille         int64
}

// UsageLedger is an optional interface a Store implements to keep a
// per-request ledger, for example to issue usage receipts to buyers. When the
// store implements it, the server binds every token to the payment hash of
// the credential that authorized it, and debits through DebitUsage so the
// ledger learns the usage behind each debit. Store.Debit is then never called.
type UsageLedger interface {
	// RecordPayment binds a token to the payment hash of the credential
	// an admitted request presented. It is called for every admitted
	// request, so it must be idempotent and cheap for a known binding.
	RecordPayment(tokenID string, paymentHash lntypes.Hash) error

	// DebitUsage behaves exactly like Store.Debit for usage.Tokens and
	// additionally records the usage. The debit and the record must
	// commit together: aperture retries a report that failed, so a debit
	// without its record, or the reverse, would be counted again or lost.
	// It must also debit a token RecordPayment never saw, for example one
	// whose credential form carried no payment hash, so a ledger that
	// requires the hash must not fail the report and lose the debit.
	DebitUsage(tokenID string, releaseEstimate int64,
		usage UsageRecord) (Bundle, bool, error)
}

// l402AuthRegex matches an L402 (or legacy LSAT) Authorization value the way
// aperture's l402.FromHeader accepts it: the scheme, one or more spaces, a
// base64 macaroon and a hex preimage.
var l402AuthRegex = regexp.MustCompile(
	`^(?i:LSAT|L402)[ ]+([a-zA-Z0-9+/=]+):([a-fA-F0-9]{64})$`,
)

const (
	// headerMacaroonMD and headerMacaroon carry a hex macaroon on its
	// own, with the preimage in a caveat, as l402.FromHeader accepts it.
	headerMacaroonMD = "Grpc-Metadata-Macaroon"
	headerMacaroon   = "Macaroon"

	// preimageCondition is the condition of the caveat that carries the
	// preimage, l402.PreimageKey.
	preimageCondition = "preimage"
)

// paymentHashFromRequestText returns the payment hash of the credential the
// serialized request authenticated with. It reads the same header aperture
// does: Authorization if present, else Grpc-Metadata-Macaroon, else Macaroon.
// For an L402 credential the hash is the one in the macaroon identifier,
// accepted only when the identifier names the given token and the preimage
// matches it. For an MPP charge credential the metered token ID is itself the
// payment hash. Aperture has verified the credential before the request
// reaches the price server, so the checks here only guard against a request
// text that does not belong to the token.
//
// The macaroon is decoded with the macaroon package rather than through the
// l402 package, which would pull lnd's RPC client into every price server
// embedding meterd.
func paymentHashFromRequestText(text, tokenID string) (lntypes.Hash, bool) {
	req, err := http.ReadRequest(
		bufio.NewReader(strings.NewReader(text)),
	)
	if err != nil {
		return lntypes.Hash{}, false
	}

	switch {
	case len(req.Header.Values("Authorization")) > 0:
		return authorizationPaymentHash(
			req.Header.Values("Authorization"), tokenID,
		)

	case len(req.Header.Values(headerMacaroonMD)) > 0:
		return macaroonHeaderPaymentHash(
			req.Header.Values(headerMacaroonMD), tokenID,
		)

	case len(req.Header.Values(headerMacaroon)) > 0:
		return macaroonHeaderPaymentHash(
			req.Header.Values(headerMacaroon), tokenID,
		)

	default:
		return lntypes.Hash{}, false
	}
}

// authorizationPaymentHash reads the payment hash from Authorization values:
// an L402 or LSAT credential, or an MPP "Payment" credential.
func authorizationPaymentHash(values []string, tokenID string) (lntypes.Hash,
	bool) {

	for _, value := range values {
		if m := l402AuthRegex.FindStringSubmatch(value); m != nil {
			mac, err := base64.StdEncoding.DecodeString(m[1])
			if err != nil {
				return lntypes.Hash{}, false
			}

			return l402PaymentHash(mac, m[2], tokenID)
		}

		scheme, _, _ := strings.Cut(value, " ")
		if !strings.EqualFold(scheme, "Payment") {
			continue
		}

		hash, err := lntypes.MakeHashFromStr(tokenID)
		if err != nil {
			return lntypes.Hash{}, false
		}

		return hash, true
	}

	return lntypes.Hash{}, false
}

// macaroonHeaderPaymentHash reads the payment hash from a hex macaroon sent on
// its own, whose preimage travels in a preimage caveat. Like aperture, it
// accepts exactly one such header value.
func macaroonHeaderPaymentHash(values []string, tokenID string) (lntypes.Hash,
	bool) {

	if len(values) != 1 {
		return lntypes.Hash{}, false
	}

	mac, err := hex.DecodeString(values[0])
	if err != nil {
		return lntypes.Hash{}, false
	}

	return l402PaymentHash(mac, "", tokenID)
}

// l402PaymentHash returns the payment hash of an L402 credential whose
// macaroon identifier names the given token and whose preimage pays it. An
// empty preimageHex means the preimage is read from the macaroon's preimage
// caveat, the last one if there are several, as l402.HasCaveat does.
func l402PaymentHash(macBytes []byte, preimageHex,
	tokenID string) (lntypes.Hash, bool) {

	mac := &macaroon.Macaroon{}
	if err := mac.UnmarshalBinary(macBytes); err != nil {
		return lntypes.Hash{}, false
	}

	// An L402 identifier of version 0 is the version, the payment hash
	// and the token ID.
	id := mac.Id()
	const idLen = 2 + lntypes.HashSize + 32
	if len(id) != idLen || binary.BigEndian.Uint16(id[:2]) != 0 {
		return lntypes.Hash{}, false
	}

	var hash lntypes.Hash
	copy(hash[:], id[2:2+lntypes.HashSize])
	if hex.EncodeToString(id[2+lntypes.HashSize:]) != tokenID {
		return lntypes.Hash{}, false
	}

	if preimageHex == "" {
		found := false
		for _, caveat := range mac.Caveats() {
			condition, value, ok := strings.Cut(
				string(caveat.Id), "=",
			)
			if ok && condition == preimageCondition {
				preimageHex, found = value, true
			}
		}
		if !found {
			return lntypes.Hash{}, false
		}
	}

	preimage, err := lntypes.MakePreimageFromStr(strings.ToLower(preimageHex))
	if err != nil || !preimage.Matches(hash) {
		return lntypes.Hash{}, false
	}

	return hash, true
}

// recordPayment binds an admitted request's token to its payment hash when
// the store keeps a usage ledger. A failure is logged and does not deny the
// request: the binding only serves receipts, never metering.
func (s *Server) recordPayment(tokenID, requestText string) {
	ledger, ok := s.store.(UsageLedger)
	if !ok {
		return
	}

	// Aperture verified the credential, so a miss means a credential form
	// this parser does not read, and the token's receipts lose their
	// binding. That is worth a warning.
	hash, ok := paymentHashFromRequestText(requestText, tokenID)
	if !ok {
		log.Warnf("No payment hash found in the request for token %s, "+
			"its usage is metered but not bound to a payment",
			tokenID)

		return
	}

	if err := ledger.RecordPayment(tokenID, hash); err != nil {
		log.Errorf("Unable to record the payment hash of token %s: %v",
			tokenID, err)
	}
}

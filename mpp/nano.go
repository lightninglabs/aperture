package mpp

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

const (
	// MethodNano is the payment method identifier for Nano (XNO)
	// payments.
	MethodNano = "nano"

	// CurrencyXNO is the currency identifier for Nano. Amounts are always
	// carried in raw, the base unit, where 10^30 raw is one XNO.
	CurrencyXNO = "XNO"

	// NanoNetworkMainnet identifies the Nano main network.
	NanoNetworkMainnet = "nano:mainnet"

	// NanoBindingExactAmount names the way a Nano charge challenge is tied
	// to the payment that answers it. Nano blocks carry no memo, so each
	// challenge asks for an amount no other challenge asks for, and only a
	// send of exactly that amount answers it.
	NanoBindingExactAmount = "exact-amount"
)

// NanoChargeRequest is the decoded request field for method="nano",
// intent="charge".
type NanoChargeRequest struct {
	// Amount is the amount to pay in raw, encoded as a decimal string.
	// Raw amounts exceed 64 bits, so it is never a JSON number.
	Amount string `json:"amount"`

	// Currency is always "XNO".
	Currency string `json:"currency"`

	// Description is an optional human-readable memo.
	Description string `json:"description,omitempty"`

	// Recipient is the nano_ address the send block must pay.
	Recipient string `json:"recipient"`

	// MethodDetails contains the Nano-specific fields.
	MethodDetails NanoChargeMethodDetails `json:"methodDetails"`
}

// NanoChargeMethodDetails contains the Nano-specific fields of a charge
// request.
type NanoChargeMethodDetails struct {
	// Network identifies the Nano network, e.g. "nano:mainnet".
	Network string `json:"network"`

	// Binding says how the payment is tied to this challenge. The only
	// value issued is "exact-amount".
	Binding string `json:"binding"`
}

// NanoChargePayload is the credential payload for the Nano charge intent.
type NanoChargePayload struct {
	// Hash is the hash of the client's confirmed send block, as 64 hex
	// characters.
	Hash string `json:"hash"`
}

// nanoAlphabet is the base32 alphabet of Nano account addresses.
const nanoAlphabet = "13456789abcdefghijkmnopqrstuwxyz"

// ErrInvalidNanoAddress is returned for a string that is not a well formed
// Nano account address with a valid checksum.
var ErrInvalidNanoAddress = errors.New("invalid nano address")

// DecodeNanoAddress returns the 32-byte public key of a nano_ (or legacy xrb_)
// account address, after checking its checksum.
func DecodeNanoAddress(addr string) ([32]byte, error) {
	var pub [32]byte

	var body string
	switch {
	case strings.HasPrefix(addr, "nano_"):
		body = addr[len("nano_"):]

	case strings.HasPrefix(addr, "xrb_"):
		body = addr[len("xrb_"):]

	default:
		return pub, fmt.Errorf("%w: unknown prefix",
			ErrInvalidNanoAddress)
	}

	// 52 characters carry 4 zero bits and the 256-bit key, 8 more carry
	// the 40-bit checksum.
	if len(body) != 60 {
		return pub, fmt.Errorf("%w: wrong length",
			ErrInvalidNanoAddress)
	}

	keyBits, err := nanoBase32Decode(body[:52], 260)
	if err != nil {
		return pub, err
	}
	sumBits, err := nanoBase32Decode(body[52:], 40)
	if err != nil {
		return pub, err
	}

	// keyBits holds 33 bytes with 4 leading zero bits in front of the key.
	if keyBits[0] != 0 {
		return pub, fmt.Errorf("%w: key out of range",
			ErrInvalidNanoAddress)
	}
	copy(pub[:], keyBits[1:])

	if !bytes.Equal(sumBits, nanoChecksum(pub)) {
		return pub, fmt.Errorf("%w: bad checksum",
			ErrInvalidNanoAddress)
	}

	return pub, nil
}

// EncodeNanoAddress returns the nano_ address of a 32-byte public key.
func EncodeNanoAddress(pub [32]byte) string {
	key := make([]byte, 33)
	copy(key[1:], pub[:])

	return "nano_" + nanoBase32Encode(key, 260) +
		nanoBase32Encode(nanoChecksum(pub), 40)
}

// nanoChecksum is the 5-byte BLAKE2b digest of the key, byte reversed, which
// is the order the address carries it in.
func nanoChecksum(pub [32]byte) []byte {
	h, _ := blake2b.New(5, nil)
	h.Write(pub[:])
	sum := h.Sum(nil)

	for i, j := 0, len(sum)-1; i < j; i, j = i+1, j-1 {
		sum[i], sum[j] = sum[j], sum[i]
	}

	return sum
}

// nanoBase32Decode decodes s, which carries exactly nbits bits, into
// ceil(nbits/8) bytes, right aligned.
func nanoBase32Decode(s string, nbits int) ([]byte, error) {
	out := make([]byte, (nbits+7)/8)

	// Bits are shifted in from the right, so a value whose bit count is
	// not a multiple of 8 lands with its padding at the front.
	for i := 0; i < len(s); i++ {
		v := strings.IndexByte(nanoAlphabet, s[i])
		if v < 0 {
			return nil, fmt.Errorf("%w: bad character %q",
				ErrInvalidNanoAddress, s[i])
		}

		var carry = byte(v)
		for j := len(out) - 1; j >= 0; j-- {
			next := out[j] >> 3
			out[j] = out[j]<<5 | carry
			carry = next
		}
		if carry != 0 {
			return nil, fmt.Errorf("%w: value too large",
				ErrInvalidNanoAddress)
		}
	}

	return out, nil
}

// nanoBase32Encode encodes the low nbits bits of b, a multiple of 5, as
// nbits/5 characters.
func nanoBase32Encode(b []byte, nbits int) string {
	var sb strings.Builder
	total := len(b) * 8
	for pos := total - nbits; pos < total; pos += 5 {
		var v int
		for k := 0; k < 5; k++ {
			bit := pos + k
			v = v<<1 | int(b[bit/8]>>(7-bit%8)&1)
		}
		sb.WriteByte(nanoAlphabet[v])
	}

	return sb.String()
}

package mpp

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// genesisAddress is the Nano genesis account, whose public key is published
// with the protocol.
const (
	genesisAddress = "nano_3t6k35gi95xu6tergt6p69ck76ogmitsa8mnijtpxm9fkcm736xtoncuohr3"
	genesisKey     = "E89208DD038FBB269987689621D52292AE9C35941A7484756ECCED92A65093BA"
)

func TestDecodeNanoAddress(t *testing.T) {
	pub, err := DecodeNanoAddress(genesisAddress)
	require.NoError(t, err)
	require.Equal(t, genesisKey, hexUpper(pub[:]))

	// The legacy prefix names the same key.
	legacy, err := DecodeNanoAddress("xrb_" + genesisAddress[5:])
	require.NoError(t, err)
	require.Equal(t, pub, legacy)

	require.Equal(t, genesisAddress, EncodeNanoAddress(pub))
}

func TestEncodeNanoAddressRoundTrip(t *testing.T) {
	for _, key := range [][32]byte{{}, {0xff, 0xff}, {31: 1}, allOnes()} {
		addr := EncodeNanoAddress(key)
		require.Len(t, addr, 65)

		got, err := DecodeNanoAddress(addr)
		require.NoError(t, err)
		require.Equal(t, key, got)
	}
}

func TestDecodeNanoAddressRejects(t *testing.T) {
	body := genesisAddress[5:]

	// Change one character of the key and one of the checksum.
	flip := func(s string, i int) string {
		c := byte('1')
		if s[i] == '1' {
			c = '3'
		}
		return s[:i] + string(c) + s[i+1:]
	}

	for name, addr := range map[string]string{
		"empty":           "",
		"no prefix":       body,
		"other prefix":    "ban_" + body,
		"short":           genesisAddress[:64],
		"long":            genesisAddress + "1",
		"bad char":        "nano_" + body[:10] + "0" + body[11:],
		"upper case":      "nano_" + "3T6K" + body[4:],
		"key changed":     "nano_" + flip(body, 20),
		"sum changed":     "nano_" + flip(body, 57),
		"padding bit set": "nano_" + "5" + body[1:],
	} {
		_, err := DecodeNanoAddress(addr)
		require.ErrorIs(t, err, ErrInvalidNanoAddress, name)
	}
}

func allOnes() [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = 0xff
	}
	return k
}

func hexUpper(b []byte) string {
	return strings.ToUpper(hex.EncodeToString(b))
}

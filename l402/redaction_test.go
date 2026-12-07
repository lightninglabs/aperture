package l402

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"gopkg.in/macaroon.v2"
)

// TestCredentialsNotLogged checks that reading an L402 credential, in the proxy
// and in the server interceptor a backend uses, logs its token ID but neither
// the macaroon nor the preimage, and that a malformed header is not repeated
// in the error. The tests in this package run in parallel and share the
// logger, so this one does not.
func TestCredentialsNotLogged(t *testing.T) {
	var logs bytes.Buffer
	handler := btclog.NewDefaultHandler(&logs)
	handler.SetLevel(btclog.LevelTrace)
	oldLog := log
	UseLogger(btclog.NewSLogger(handler))
	t.Cleanup(func() { UseLogger(oldLog) })

	preimage := lntypes.Preimage{1, 2, 3}
	tokenID := TokenID{4, 5, 6}
	var id bytes.Buffer
	require.NoError(t, EncodeIdentifier(&id, &Identifier{
		Version:     LatestVersion,
		PaymentHash: preimage.Hash(),
		TokenID:     tokenID,
	}))
	mac, err := macaroon.New(
		[]byte("root key"), id.Bytes(), "lsat", macaroon.LatestVersion,
	)
	require.NoError(t, err)
	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)
	macBase64 := base64.StdEncoding.EncodeToString(macBytes)
	value := "L402 " + macBase64 + ":" + preimage.String()

	// The secrets that must not show up: the macaroon in both encodings,
	// its signature, and the preimage.
	secrets := []string{
		macBase64, hex.EncodeToString(macBytes),
		hex.EncodeToString(mac.Signature()), preimage.String(),
	}

	_, _, err = FromHeader(&http.Header{HeaderAuthorization: {value}})
	require.NoError(t, err)
	require.Contains(t, logs.String(), "Parsed unverified L402 "+
		"credential for token ID "+tokenID.String())

	ctx := metadata.NewIncomingContext(
		context.Background(), metadata.Pairs("authorization", value),
	)
	_, err = tokenFromContext(ctx)
	require.NoError(t, err)

	// A value that does not parse is not repeated in the error.
	_, _, err = FromHeader(&http.Header{
		HeaderAuthorization: {value + " trailing"},
	})
	require.Error(t, err)
	for _, secret := range secrets {
		require.NotContains(t, err.Error(), secret)
	}

	for _, secret := range secrets {
		require.NotContains(t, logs.String(), secret)
	}
	require.Contains(t, logs.String(), tokenID.String())
}

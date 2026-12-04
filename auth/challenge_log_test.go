package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"sync"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/mint"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"gopkg.in/macaroon.v2"
)

// fixedMint mints the same macaroon for every challenge.
type fixedMint struct {
	mac *macaroon.Macaroon
}

func (f *fixedMint) MintL402(context.Context, ...l402.Service) (
	*macaroon.Macaroon, string, error) {

	return f.mac, "lnbcrt1invoice", nil
}

func (f *fixedMint) VerifyL402(context.Context,
	*mint.VerificationParams) error {

	return nil
}

// syncBuffer is a buffer that goroutines can write to at the same time.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// testLogs holds everything the package logs during its tests.
var testLogs syncBuffer

// TestMain captures the package's logs for the whole run. The logger is set
// once, before any test starts, because goroutines that other tests leave
// behind may still be logging when a test ends.
func TestMain(m *testing.M) {
	handler := btclog.NewDefaultHandler(&testLogs)
	handler.SetLevel(btclog.LevelTrace)
	UseLogger(btclog.NewSLogger(handler))

	os.Exit(m.Run())
}

// TestChallengeNotLogged checks that creating a challenge logs its token ID
// and payment hash, but not the macaroon, which is half of the credential the
// client sends back.
func TestChallengeNotLogged(t *testing.T) {
	t.Parallel()

	preimage := lntypes.Preimage{1, 2, 3}
	tokenID := l402.TokenID{4, 5, 6}
	var id bytes.Buffer
	require.NoError(t, l402.EncodeIdentifier(&id, &l402.Identifier{
		Version:     l402.LatestVersion,
		PaymentHash: preimage.Hash(),
		TokenID:     tokenID,
	}))
	mac, err := macaroon.New(
		[]byte("root key"), id.Bytes(), "lsat", macaroon.LatestVersion,
	)
	require.NoError(t, err)
	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)

	a := NewL402Authenticator(&fixedMint{mac: mac}, nil)
	header, err := a.FreshChallengeHeader(
		context.Background(), "svc", 1,
	)
	require.NoError(t, err)
	require.NotEmpty(t, header.Get("WWW-Authenticate"))

	logs := testLogs.String()
	require.NotContains(
		t, logs, base64.StdEncoding.EncodeToString(macBytes),
	)
	require.Contains(t, logs, tokenID.String())
	require.Contains(t, logs, preimage.Hash().String())
}

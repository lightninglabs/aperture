package challenger

import (
	"context"
	"math"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// outOfRangeSats are amounts no invoice or payment can be for.
// 1586419990339021440 fits in an int64 but not as millisatoshis in a uint64.
var outOfRangeSats = []int64{
	-1,
	int64(btcutil.MaxSatoshi) + 1,
	1586419990339021440,
	math.MaxInt64,
}

// TestNewChallengeAmountRange checks that a challenge is only minted for an
// amount up to the bitcoin supply, and that lnd is not asked for an invoice
// otherwise.
func TestNewChallengeAmountRange(t *testing.T) {
	t.Parallel()

	c, invoiceMock, _ := newChallenger()

	for _, sats := range outOfRangeSats {
		_, _, err := c.NewChallenge(context.Background(), sats)
		require.Error(t, err, "amount %d", sats)
	}
	require.Empty(t, invoiceMock.invoices)

	_, _, err := c.NewChallenge(
		context.Background(), int64(btcutil.MaxSatoshi),
	)
	require.NoError(t, err)
	require.Len(t, invoiceMock.invoices, 1)
}

// paymentStreamMock answers every payment as succeeded.
type paymentStreamMock struct {
	routerrpc.Router_SendPaymentV2Client
}

func (paymentStreamMock) Recv() (*lnrpc.Payment, error) {
	return &lnrpc.Payment{
		Status:          lnrpc.Payment_SUCCEEDED,
		PaymentPreimage: "preimage",
	}, nil
}

// recordingPaymentClient records the amount of every payment it is asked to
// send.
type recordingPaymentClient struct {
	amounts []int64
}

func (r *recordingPaymentClient) SendPaymentV2(_ context.Context,
	in *routerrpc.SendPaymentRequest,
	_ ...grpc.CallOption) (routerrpc.Router_SendPaymentV2Client, error) {

	r.amounts = append(r.amounts, in.Amt)

	return paymentStreamMock{}, nil
}

// TestSendPaymentAmountRange checks that a payment is only sent for an amount
// up to the bitcoin supply.
func TestSendPaymentAmountRange(t *testing.T) {
	t.Parallel()

	client := &recordingPaymentClient{}
	sender := NewLndPaymentSender(client)
	ctx := context.Background()

	for _, sats := range outOfRangeSats {
		_, err := sender.SendPayment(ctx, "lnbcrt1", sats)
		require.Error(t, err, "amount %d", sats)
	}
	require.Empty(t, client.amounts)

	preimage, err := sender.SendPayment(
		ctx, "lnbcrt1", int64(btcutil.MaxSatoshi),
	)
	require.NoError(t, err)
	require.Equal(t, "preimage", preimage)
	require.Equal(t, []int64{int64(btcutil.MaxSatoshi)}, client.amounts)
}

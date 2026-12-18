package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/mpp"
	"github.com/stretchr/testify/require"
)

const (
	// testNanoAccount is the account the test challenges ask to be paid.
	testNanoAccount = "nano_3t6k35gi95xu6tergt6p69ck76ogmitsa8mnijtpxm9fkcm736xtoncuohr3"

	// testNanoService is the resource the test challenges are bound to.
	testNanoService = "nano-service"

	// testNanoPrice is the service price in satoshis.
	testNanoPrice = 100
)

// testRawPerSat is the conversion the tests configure.
var testRawPerSat = big.NewInt(1_000_000_000_000_000_000)

// fakeNanoNode is a Nano node RPC that answers block_info from a map.
type fakeNanoNode struct {
	mu     sync.Mutex
	blocks map[string]map[string]any
	calls  int
}

func (f *fakeNanoNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req map[string]string
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		req["action"] != "block_info" || req["json_block"] != "true" {

		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.calls++
	block, ok := f.blocks[req["hash"]]
	f.mu.Unlock()

	if !ok {
		block = map[string]any{"error": "Block not found"}
	}
	_ = json.NewEncoder(w).Encode(block)
}

// setBlock makes the node answer for hash with a state block.
func (f *fakeNanoNode) setBlock(hash [32]byte, subtype, payee, amount string,
	confirmed bool) {

	f.mu.Lock()
	defer f.mu.Unlock()

	f.blocks[strings.ToUpper(hex.EncodeToString(hash[:]))] = map[string]any{
		"amount":    amount,
		"confirmed": fmt.Sprint(confirmed),
		"subtype":   subtype,
		"contents": map[string]any{
			"type":            "state",
			"link_as_account": payee,
		},
	}
}

// newTestNanoAuth returns an authenticator wired to a fake node over a real
// RPC client.
func newTestNanoAuth(t *testing.T) (*MPPNanoAuthenticator, *fakeNanoNode,
	*mockChargeStore) {

	t.Helper()

	node := &fakeNanoNode{blocks: make(map[string]map[string]any)}
	srv := httptest.NewServer(node)
	t.Cleanup(srv.Close)

	// The fake node listens on loopback, which needs the opt-in.
	client, err := NewNanoNodeClient(srv.URL, true)
	require.NoError(t, err)

	store := newMockChargeStore()
	a, err := NewMPPNanoAuthenticator(MPPNanoConfig{
		Account:     testNanoAccount,
		RawPerSat:   testRawPerSat,
		Node:        client,
		Realm:       testRealm,
		HMACSecret:  testHMACSecret,
		ChargeStore: store,
	})
	require.NoError(t, err)

	return a, node, store
}

// nanoChallenge mints a challenge and returns it with the amount it asks for.
func nanoChallenge(t *testing.T, a *MPPNanoAuthenticator,
	service string) (mpp.ChallengeEcho, string) {

	t.Helper()

	header, err := a.FreshChallengeHeader(
		context.Background(), service, testNanoPrice,
	)
	require.NoError(t, err)

	challenges, err := mpp.ParseChallengeHeaders(header)
	require.NoError(t, err)
	require.Len(t, challenges, 1)
	p := challenges[0]
	require.Equal(t, mpp.MethodNano, p.Method)
	require.Equal(t, mpp.IntentCharge, p.Intent)

	var req mpp.NanoChargeRequest
	require.NoError(t, mpp.DecodeRequest(p.Request, &req))
	require.Equal(t, testNanoAccount, req.Recipient)
	require.Equal(t, mpp.CurrencyXNO, req.Currency)
	require.Equal(t, mpp.NanoNetworkMainnet, req.MethodDetails.Network)
	require.Equal(t, mpp.NanoBindingExactAmount, req.MethodDetails.Binding)

	return mpp.ChallengeEcho{
		ID: p.ID, Realm: p.Realm, Method: p.Method, Intent: p.Intent,
		Request: p.Request, Expires: p.Expires, Opaque: p.Opaque,
	}, req.Amount
}

// nanoCredentialHeader builds the Authorization header naming the block.
func nanoCredentialHeader(t *testing.T, challenge mpp.ChallengeEcho,
	hash [32]byte) *http.Header {

	t.Helper()

	payload, err := json.Marshal(mpp.NanoChargePayload{
		Hash: strings.ToUpper(hex.EncodeToString(hash[:])),
	})
	require.NoError(t, err)

	cred, err := json.Marshal(&mpp.Credential{
		Challenge: challenge,
		Payload:   payload,
	})
	require.NoError(t, err)

	h := make(http.Header)
	h.Set("Authorization", mpp.AuthScheme+" "+mpp.Base64URLEncode(cred))

	return &h
}

func randomBlockHash(t *testing.T) [32]byte {
	var h [32]byte
	_, err := rand.Read(h[:])
	require.NoError(t, err)

	return h
}

// addRaw adds delta to a decimal raw amount.
func addRaw(amount string, delta int64) string {
	v, _ := new(big.Int).SetString(amount, 10)
	return v.Add(v, big.NewInt(delta)).String()
}

func TestMPPNanoChallengeAmount(t *testing.T) {
	a, _, _ := newTestNanoAuth(t)

	base := new(big.Int).Mul(big.NewInt(testNanoPrice), testRawPerSat)
	maxAmount := new(big.Int).Add(base, nanoAmountTagSpace)

	seen := make(map[string]bool)
	for i := 0; i < 20; i++ {
		_, amount := nanoChallenge(t, a, testNanoService)

		v, ok := new(big.Int).SetString(amount, 10)
		require.True(t, ok)
		require.Equal(t, 1, v.Cmp(base), "amount above the price")
		require.NotEqual(t, 1, v.Cmp(maxAmount), "tag within bound")

		require.False(t, seen[amount], "amount unique per challenge")
		seen[amount] = true
	}

	_, err := a.FreshChallengeHeader(context.Background(), "x", 0)
	require.Error(t, err)
}

func TestMPPNanoAcceptAndReceipt(t *testing.T) {
	a, node, store := newTestNanoAuth(t)

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, true)

	header := nanoCredentialHeader(t, challenge, hash)
	require.True(t, a.Accept(header, testNanoService))
	require.True(t, store.isConsumed(nanoConsumeKey(hash)))

	receiptHdr := a.ReceiptHeader(header, testNanoService)
	require.NotNil(t, receiptHdr)
	receipt, err := mpp.ParseReceiptHeader(receiptHdr)
	require.NoError(t, err)
	require.Equal(t, mpp.MethodNano, receipt.Method)
	require.Equal(t, mpp.ReceiptStatusSuccess, receipt.Status)
	require.Equal(t,
		strings.ToUpper(hex.EncodeToString(hash[:])), receipt.Reference)
	require.Equal(t, challenge.ID, receipt.ChallengeID)

	// One receipt per accepted credential.
	require.Nil(t, a.ReceiptHeader(header, testNanoService))
}

func TestMPPNanoReceiptNeedsAccept(t *testing.T) {
	a, _, _ := newTestNanoAuth(t)

	// A well formed credential for a live challenge proves nothing until
	// the node has confirmed the block it names.
	challenge, _ := nanoChallenge(t, a, testNanoService)
	header := nanoCredentialHeader(t, challenge, randomBlockHash(t))
	require.Nil(t, a.ReceiptHeader(header, testNanoService))
}

func TestMPPNanoRefusesReusedBlock(t *testing.T) {
	a, node, _ := newTestNanoAuth(t)

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, true)

	header := nanoCredentialHeader(t, challenge, hash)
	require.True(t, a.Accept(header, testNanoService))
	require.False(t, a.Accept(header, testNanoService))
}

func TestMPPNanoConcurrentPresentations(t *testing.T) {
	a, node, _ := newTestNanoAuth(t)

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, true)

	const n = 16
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			header := nanoCredentialHeader(t, challenge, hash)
			if a.Accept(header, testNanoService) {
				mu.Lock()
				accepted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	require.Equal(t, 1, accepted)
}

func TestMPPNanoUnconfirmedNotConsumed(t *testing.T) {
	a, node, store := newTestNanoAuth(t)

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, false)

	header := nanoCredentialHeader(t, challenge, hash)
	require.False(t, a.Accept(header, testNanoService))
	require.False(t, store.isConsumed(nanoConsumeKey(hash)))

	// Once cemented, the same credential is accepted.
	node.setBlock(hash, "send", testNanoAccount, amount, true)
	require.True(t, a.Accept(header, testNanoService))
}

func TestMPPNanoRefusesWrongBlocks(t *testing.T) {
	other := mpp.EncodeNanoAddress([32]byte{1, 2, 3})

	tests := []struct {
		name    string
		subtype string
		payee   string
		delta   int64
	}{
		{name: "underpaid", subtype: "send", payee: testNanoAccount,
			delta: -1},
		{name: "overpaid", subtype: "send", payee: testNanoAccount,
			delta: 1},
		{name: "other payee", subtype: "send", payee: other},
		{name: "receive block", subtype: "receive",
			payee: testNanoAccount},
		{name: "change block", subtype: "change",
			payee: testNanoAccount},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, node, store := newTestNanoAuth(t)

			challenge, amount := nanoChallenge(t, a, testNanoService)
			hash := randomBlockHash(t)
			node.setBlock(
				hash, tc.subtype, tc.payee,
				addRaw(amount, tc.delta), true,
			)

			header := nanoCredentialHeader(t, challenge, hash)
			require.False(t, a.Accept(header, testNanoService))
			require.False(t, store.isConsumed(nanoConsumeKey(hash)))
		})
	}
}

func TestMPPNanoRefusesUnknownBlock(t *testing.T) {
	a, _, _ := newTestNanoAuth(t)

	challenge, _ := nanoChallenge(t, a, testNanoService)
	header := nanoCredentialHeader(t, challenge, randomBlockHash(t))
	require.False(t, a.Accept(header, testNanoService))
}

func TestMPPNanoRefusesForeignChallenges(t *testing.T) {
	a, node, _ := newTestNanoAuth(t)

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, true)

	// Bound to another service.
	header := nanoCredentialHeader(t, challenge, hash)
	require.False(t, a.Accept(header, "other-service"))

	// Amount changed after minting: the HMAC no longer matches.
	var req mpp.NanoChargeRequest
	require.NoError(t, mpp.DecodeRequest(challenge.Request, &req))
	req.Amount = addRaw(req.Amount, 1)
	tampered := challenge
	var err error
	tampered.Request, err = mpp.EncodeRequest(&req)
	require.NoError(t, err)
	require.False(t, a.Accept(
		nanoCredentialHeader(t, tampered, hash), testNanoService,
	))

	// Expired.
	a.now = func() time.Time { return time.Now().Add(time.Hour) }
	require.False(t, a.Accept(header, testNanoService))
	a.now = time.Now

	// None of the above spent the block.
	require.True(t, a.Accept(header, testNanoService))
}

func TestMPPNanoIgnoresLightningCredentials(t *testing.T) {
	a, node, _ := newTestNanoAuth(t)

	preimage, hash := testPreimageAndHash(t)
	header := buildTestCredential(
		t, testChargeChallenge(t, hash, testExpiry()), preimage,
	)
	require.False(t, a.Accept(&header, "test-service"))
	require.Nil(t, a.ReceiptHeader(&header, "test-service"))
	require.Zero(t, node.calls)
}

func TestMPPNanoFailsClosedOnStoreError(t *testing.T) {
	a, node, store := newTestNanoAuth(t)
	store.failWith = errors.New("database unavailable")

	challenge, amount := nanoChallenge(t, a, testNanoService)
	hash := randomBlockHash(t)
	node.setBlock(hash, "send", testNanoAccount, amount, true)

	header := nanoCredentialHeader(t, challenge, hash)
	require.False(t, a.Accept(header, testNanoService))
}

func TestNewMPPNanoAuthenticatorChecksConfig(t *testing.T) {
	node := &NanoNodeClient{}
	good := MPPNanoConfig{
		Account:     testNanoAccount,
		RawPerSat:   testRawPerSat,
		Node:        node,
		HMACSecret:  testHMACSecret,
		ChargeStore: newMockChargeStore(),
	}
	_, err := NewMPPNanoAuthenticator(good)
	require.NoError(t, err)

	noStore := good
	noStore.ChargeStore = nil
	badAccount := good
	badAccount.Account = testNanoAccount[:64] + "1"
	zeroRate := good
	zeroRate.RawPerSat = big.NewInt(0)
	noNode := good
	noNode.Node = nil

	for _, cfg := range []MPPNanoConfig{noStore, badAccount, zeroRate,
		noNode} {

		_, err := NewMPPNanoAuthenticator(cfg)
		require.Error(t, err)
	}
}

func TestValidateNanoNodeURL(t *testing.T) {
	for _, u := range []string{
		"https://rpc.example.com",
		"https://rpc.example.com:7076/api",
		"https://8.8.8.8",
	} {
		require.NoError(t, ValidateNanoNodeURL(u, false), u)
	}

	for _, u := range []string{
		"",
		"rpc.example.com",
		"ftp://rpc.example.com",
		"http://rpc.example.com",
		"https://localhost:7076",
		"https://node.localhost",
		"https://127.0.0.1:7076",
		"https://[::1]:7076",
		"https://10.0.0.5",
		"https://192.168.1.10",
		"https://169.254.169.254",
		"https://100.64.0.1",
		"https://0.0.0.0",
		"https://[::ffff:127.0.0.1]",
	} {
		require.Error(t, ValidateNanoNodeURL(u, false), u)
	}

	// The opt-in allows a local node, over plain http too.
	require.NoError(t, ValidateNanoNodeURL("http://127.0.0.1:7076", true))
	require.NoError(t, ValidateNanoNodeURL("http://[::1]:7076", true))
}

func TestRefuseNonPublicDial(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1:443", "[::1]:443", "10.1.2.3:443", "172.16.0.1:443",
		"169.254.169.254:80", "[fe80::1]:443", "100.100.100.100:443",
		"[::ffff:192.168.0.1]:443",
	} {
		require.ErrorIs(t, refuseNonPublicDial("tcp", addr, nil),
			errNanoNodeAddress, addr)
	}

	require.NoError(t, refuseNonPublicDial("tcp", "8.8.8.8:443", nil))
	require.NoError(t, refuseNonPublicDial(
		"tcp", "[2001:4860:4860::8888]:443", nil,
	))
}

func TestNanoNodeClientRefusesLoopbackWithoutOptIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("the node must not be reached")
		},
	))
	defer srv.Close()

	_, err := NewNanoNodeClient(srv.URL, false)
	require.Error(t, err)

	// A name that resolves to loopback passes the URL check and is
	// refused when dialing. Route the client's own dialer to the loopback
	// listener, as a resolver answering 127.0.0.1 would.
	client, err := NewNanoNodeClient("https://node.example.com", false)
	require.NoError(t, err)

	transport := client.client.Transport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network,
		_ string) (net.Conn, error) {

		return dial(ctx, network, srv.Listener.Addr().String())
	}

	_, err = client.BlockInfo(context.Background(), [32]byte{})
	require.ErrorIs(t, err, errNanoNodeAddress)
}

func TestNanoNodeClientDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			t.Error("the redirect must not be followed")
		},
	))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		},
	))
	defer srv.Close()

	client, err := NewNanoNodeClient(srv.URL, true)
	require.NoError(t, err)

	_, err = client.BlockInfo(context.Background(), [32]byte{})
	require.Error(t, err)
}

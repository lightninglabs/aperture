package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/adminrpc"
	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/mint"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newTestServer() *Server {
	var mu sync.Mutex
	services := []*proxy.Service{
		{
			Name:     "test-svc",
			Address:  "localhost:8080",
			Protocol: "http",
			Price:    100,
		},
	}

	return NewServer(ServerConfig{
		Network:    "regtest",
		ListenAddr: "localhost:9090",
		Insecure:   true,
		Services: func() []*proxy.Service {
			mu.Lock()
			defer mu.Unlock()
			cpy := make([]*proxy.Service, len(services))
			copy(cpy, services)
			return cpy
		},
		UpdateServices: func(s []*proxy.Service) error {
			mu.Lock()
			defer mu.Unlock()
			services = s
			return nil
		},
	})
}

type mockSecretStore struct {
	revoked map[[sha256.Size]byte]struct{}
}

var _ mint.SecretStore = (*mockSecretStore)(nil)

func newMockSecretStore() *mockSecretStore {
	return &mockSecretStore{
		revoked: make(map[[sha256.Size]byte]struct{}),
	}
}

func (m *mockSecretStore) NewSecret(_ context.Context,
	_ [sha256.Size]byte) ([l402.SecretSize]byte, error) {

	var secret [l402.SecretSize]byte
	return secret, nil
}

func (m *mockSecretStore) GetSecret(_ context.Context,
	_ [sha256.Size]byte) ([l402.SecretSize]byte, error) {

	var secret [l402.SecretSize]byte
	return secret, nil
}

func (m *mockSecretStore) RevokeSecret(_ context.Context,
	id [sha256.Size]byte) error {

	m.revoked[id] = struct{}{}
	return nil
}

func newTestServerWithStores(t *testing.T) (*Server,
	*aperturedb.L402TransactionsStore, *mockSecretStore) {

	t.Helper()

	db := aperturedb.NewTestDB(t)
	dbTxer := aperturedb.NewTransactionExecutor(
		db.BaseDB, func(tx *sql.Tx) aperturedb.L402TransactionsDB {
			return db.WithTx(tx)
		},
	)
	txStore := aperturedb.NewL402TransactionsStore(dbTxer)
	secretStore := newMockSecretStore()

	var mu sync.Mutex
	svc := []*proxy.Service{
		{
			Name:     "test-svc",
			Address:  "localhost:8080",
			Protocol: "http",
			Price:    100,
		},
	}

	server := NewServer(ServerConfig{
		Network:          "regtest",
		ListenAddr:       "localhost:9090",
		Insecure:         true,
		TransactionStore: txStore,
		SecretStore:      secretStore,
		Services: func() []*proxy.Service {
			mu.Lock()
			defer mu.Unlock()
			cpy := make([]*proxy.Service, len(svc))
			copy(cpy, svc)
			return cpy
		},
		UpdateServices: func(s []*proxy.Service) error {
			mu.Lock()
			defer mu.Unlock()
			svc = s
			return nil
		},
	})

	return server, txStore, secretStore
}

func recordSettledTransaction(t *testing.T, store *aperturedb.L402TransactionsStore,
	tokenID, paymentHash []byte, price int64) {

	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	err := store.RecordTransaction(
		ctx, tokenID, paymentHash, "test-svc", price, nil,
	)
	require.NoError(t, err)

	err = store.SettleTransaction(ctx, paymentHash)
	require.NoError(t, err)
}

func TestGetInfo(t *testing.T) {
	t.Parallel()

	s := newTestServer()
	resp, err := s.GetInfo(context.Background(), &adminrpc.GetInfoRequest{})
	require.NoError(t, err)
	require.Equal(t, "regtest", resp.Network)
	require.Equal(t, "localhost:9090", resp.ListenAddr)
	require.True(t, resp.Insecure)
}

func TestGetHealth(t *testing.T) {
	t.Parallel()

	s := newTestServer()
	resp, err := s.GetHealth(
		context.Background(), &adminrpc.GetHealthRequest{},
	)
	require.NoError(t, err)
	require.Equal(t, "ok", resp.Status)
}

func TestListServices(t *testing.T) {
	t.Parallel()

	s := newTestServer()
	resp, err := s.ListServices(
		context.Background(), &adminrpc.ListServicesRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.Services, 1)
	require.Equal(t, "test-svc", resp.Services[0].Name)
	require.Equal(t, int64(100), resp.Services[0].Price)
}

func TestCreateService(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	// Create a new service.
	svc, err := s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "new-svc",
			Address:    "localhost:9999",
			PathRegexp: "^/api/new/.*",
			Price:      200,
		},
	)
	require.NoError(t, err)
	require.Equal(t, "new-svc", svc.Name)
	require.Equal(t, "http", svc.Protocol)

	// List should now have 2 services.
	resp, err := s.ListServices(
		context.Background(), &adminrpc.ListServicesRequest{},
	)
	require.NoError(t, err)
	require.Len(t, resp.Services, 2)

	// Duplicate should fail.
	_, err = s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "new-svc",
			Address:    "localhost:9999",
			PathRegexp: "^/api/new/.*",
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists")

	// Missing name should fail.
	_, err = s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Address: "localhost:9999",
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "name is required")
}

func TestUpdateService(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	svc, err := s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "test-svc",
			Address: "localhost:7777",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "localhost:7777", svc.Address)

	// Non-existent service should fail.
	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "nonexistent",
			Address: "localhost:1234",
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestUpdateServiceCanSetPriceToZero(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	price := int64(0)
	svc, err := s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:  "test-svc",
			Price: &price,
		},
	)
	require.NoError(t, err)
	require.Equal(t, int64(0), svc.Price)
}

func TestCreateServiceRejectsInvalidAuth(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	_, err := s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "bad-auth-svc",
			Address:    "localhost:1234",
			PathRegexp: "^/api/bad/.*",
			Auth:       "freebie -5",
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid freebie count")
}

// TestCreateServiceRejectsInvalidName checks that a service name a token
// caveat could not carry, a slash or an equal sign, is rejected with
// InvalidArgument rather than a generic internal error.
func TestCreateServiceRejectsInvalidName(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	for _, name := range []string{"svc/admin", "svc=admin"} {
		_, err := s.CreateService(context.Background(),
			&adminrpc.CreateServiceRequest{
				Name:       name,
				Address:    "localhost:1234",
				PathRegexp: "^/api/admin/.*",
			},
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.Contains(t, err.Error(), "invalid service name")
	}
}

func TestUpdateServiceRejectsInvalidAuth(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	_, err := s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name: "test-svc",
			Auth: "freebie -5",
		},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid freebie count")
}

// newSkipVerifyTestServer returns a server whose services are a config service
// at an https address that turned verification off, and an admin service at
// another https address. Every change it applies goes through the proxy's own
// checks, as in aperture.
func newSkipVerifyTestServer(t *testing.T) (*Server,
	func() []*proxy.Service) {

	t.Helper()

	var mu sync.Mutex
	services := []*proxy.Service{{
		Name:          "skipped",
		Address:       "10.0.0.1:443",
		Protocol:      "https",
		HostRegexp:    ".*",
		PathRegexp:    "^/skipped$",
		TLSSkipVerify: true,
	}, {
		Name:       "verified",
		Address:    "10.0.0.2:443",
		Protocol:   "https",
		HostRegexp: ".*",
		PathRegexp: "^/verified$",
	}}

	get := func() []*proxy.Service {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(services)
	}

	return NewServer(ServerConfig{
		Services: get,
		UpdateServices: func(s []*proxy.Service) error {
			mu.Lock()
			defer mu.Unlock()
			services = s

			return nil
		},
	}), get
}

// TestUpdateServiceKeepsSkipVerifyAddress checks that the admin API refuses to
// change the address of a service that turned verification off, and still
// changes its other fields.
func TestUpdateServiceKeepsSkipVerifyAddress(t *testing.T) {
	t.Parallel()

	s, services := newSkipVerifyTestServer(t)
	before := services()

	_, err := s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "skipped",
			Address: "10.0.0.3:443",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(
		t, err, `service "skipped" sets TLS options in the config `+
			`file, so its address can only be changed there`,
	)
	require.Equal(t, before, services())

	// The same address, or no address, is not a change.
	price := int64(5)
	for _, address := range []string{"10.0.0.1:443", ""} {
		_, err = s.UpdateService(context.Background(),
			&adminrpc.UpdateServiceRequest{
				Name:    "skipped",
				Address: address,
				Price:   &price,
			},
		)
		require.NoError(t, err)
	}
	require.Equal(t, "10.0.0.1:443", services()[0].Address)
	require.True(t, services()[0].TLSSkipVerify)
	require.EqualValues(t, 5, services()[0].Price)
}

// TestServiceAtSkipVerifyAddress checks that the admin API refuses to put a
// service that verifies the certificate at the address of one that turned
// verification off.
func TestServiceAtSkipVerifyAddress(t *testing.T) {
	t.Parallel()

	const errMixed = `services ["skipped"] set tlsskipverify for the ` +
		`backend 10.0.0.1:443 and services ["%s"] do not: the ` +
		`services of an address must all set it or all not`

	s, services := newSkipVerifyTestServer(t)
	before := services()

	_, err := s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "added",
			Address:    "10.0.0.1:443",
			PathRegexp: "^/added$",
			Protocol:   "https",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, fmt.Sprintf(errMixed, "added"))

	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "verified",
			Address: "10.0.0.1:443",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, fmt.Sprintf(errMixed, "verified"))
	require.Equal(t, before, services())

	// An http service does not use TLS, so it may share the address.
	_, err = s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "plain",
			Address:    "10.0.0.1:443",
			PathRegexp: "^/plain$",
			Protocol:   "http",
		},
	)
	require.NoError(t, err)

	// But it cannot then switch to https.
	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:     "plain",
			Protocol: "https",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, fmt.Sprintf(errMixed, "plain"))

	// Nor can the service that turned verification off switch to http.
	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:     "skipped",
			Protocol: "http",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(
		t, err, `service "skipped": tlsskipverify is only valid `+
			`with protocol https`,
	)
}

// TestServiceAtNamedAddress checks that a service created through the admin API
// may share the address of a config service with a tlsservername, and that a
// service with a name is not moved to an address with another name.
func TestServiceAtNamedAddress(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	services := []*proxy.Service{{
		Name:          "named",
		Address:       "10.0.0.1:443",
		Protocol:      "https",
		HostRegexp:    ".*",
		PathRegexp:    "^/named$",
		TLSServerName: "a.example",
	}, {
		Name:          "other-named",
		Address:       "10.0.0.2:443",
		Protocol:      "https",
		HostRegexp:    ".*",
		PathRegexp:    "^/other-named$",
		TLSServerName: "b.example",
	}}
	s := NewServer(ServerConfig{
		Services: func() []*proxy.Service {
			mu.Lock()
			defer mu.Unlock()

			return slices.Clone(services)
		},
		UpdateServices: func(s []*proxy.Service) error {
			mu.Lock()
			defer mu.Unlock()
			services = s

			return nil
		},
	})

	_, err := s.CreateService(context.Background(),
		&adminrpc.CreateServiceRequest{
			Name:       "added",
			Address:    "10.0.0.1:443",
			Protocol:   "https",
			PathRegexp: "^/added$",
		},
	)
	require.NoError(t, err)

	_, err = s.UpdateService(context.Background(),
		&adminrpc.UpdateServiceRequest{
			Name:    "other-named",
			Address: "10.0.0.1:443",
		},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(
		t, err, `service "other-named" sets TLS options in the `+
			`config file, so its address can only be changed there`,
	)
}

func TestDeleteService(t *testing.T) {
	t.Parallel()

	s := newTestServer()

	resp, err := s.DeleteService(context.Background(),
		&adminrpc.DeleteServiceRequest{Name: "test-svc"},
	)
	require.NoError(t, err)
	require.Equal(t, "deleted", resp.Status)

	// List should be empty now.
	listResp, err := s.ListServices(
		context.Background(), &adminrpc.ListServicesRequest{},
	)
	require.NoError(t, err)
	require.Len(t, listResp.Services, 0)

	// Deleting again should fail.
	_, err = s.DeleteService(context.Background(),
		&adminrpc.DeleteServiceRequest{Name: "test-svc"},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

// TestConcurrentServiceMutations checks that a service mutation waits for one
// that is still applying its change instead of reading the service list
// underneath it, so that no change is lost.
func TestConcurrentServiceMutations(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	services := []*proxy.Service{
		{
			Name:     "test-svc",
			Address:  "localhost:8080",
			Protocol: "http",
			Price:    100,
		},
		{
			Name:     "old-svc",
			Address:  "localhost:8081",
			Protocol: "http",
			Price:    100,
		},
	}

	// Report every read of the service list, and hold the first update
	// until the test releases it.
	listed := make(chan struct{}, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	var holdFirst sync.Once
	s := NewServer(ServerConfig{
		Services: func() []*proxy.Service {
			select {
			case listed <- struct{}{}:
			default:
			}

			mu.Lock()
			defer mu.Unlock()
			cpy := make([]*proxy.Service, len(services))
			copy(cpy, services)
			return cpy
		},
		UpdateServices: func(updated []*proxy.Service) error {
			holdFirst.Do(func() {
				close(entered)
				<-release
			})

			mu.Lock()
			defer mu.Unlock()
			services = updated
			return nil
		},
	})

	// Start a create and hold it after it has read the list.
	createErr := make(chan error, 1)
	go func() {
		_, err := s.CreateService(context.Background(),
			&adminrpc.CreateServiceRequest{
				Name:       "new-svc",
				Address:    "localhost:9999",
				PathRegexp: "^/api/new/.*",
				Price:      300,
			},
		)
		createErr <- err
	}()
	<-entered
	<-listed

	// Start an update and a delete while the create is still applying
	// its change.
	price := int64(200)
	otherErrs := make(chan error, 2)
	go func() {
		_, err := s.UpdateService(context.Background(),
			&adminrpc.UpdateServiceRequest{
				Name:  "test-svc",
				Price: &price,
			},
		)
		otherErrs <- err
	}()
	go func() {
		_, err := s.DeleteService(context.Background(),
			&adminrpc.DeleteServiceRequest{Name: "old-svc"},
		)
		otherErrs <- err
	}()

	// Neither may read the list before the create has finished, or it
	// would work from a list without the new service.
	select {
	case <-listed:
		t.Error("a mutation read the service list while another " +
			"was still applying its change")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-createErr)
	require.NoError(t, <-otherErrs)
	require.NoError(t, <-otherErrs)

	// All three changes must survive.
	resp, err := s.ListServices(
		context.Background(), &adminrpc.ListServicesRequest{},
	)
	require.NoError(t, err)
	prices := make(map[string]int64)
	for _, svc := range resp.Services {
		prices[svc.Name] = svc.Price
	}
	require.Equal(t, map[string]int64{
		"test-svc": 200,
		"new-svc":  300,
	}, prices)
}

func TestListTransactionsNoStore(t *testing.T) {
	t.Parallel()

	s := newTestServer()
	_, err := s.ListTransactions(context.Background(),
		&adminrpc.ListTransactionsRequest{},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not available")
}

func TestListTransactionsRejectsInvalidState(t *testing.T) {
	t.Parallel()

	s, _, _ := newTestServerWithStores(t)

	_, err := s.ListTransactions(context.Background(),
		&adminrpc.ListTransactionsRequest{State: "bogus"},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid state")

	// Valid states should not error.
	_, err = s.ListTransactions(context.Background(),
		&adminrpc.ListTransactionsRequest{State: "settled"},
	)
	require.NoError(t, err)

	_, err = s.ListTransactions(context.Background(),
		&adminrpc.ListTransactionsRequest{State: "pending"},
	)
	require.NoError(t, err)
}

func TestGetStatsNoStore(t *testing.T) {
	t.Parallel()

	s := newTestServer()
	_, err := s.GetStats(context.Background(),
		&adminrpc.GetStatsRequest{},
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not available")
}

func TestGetStatsDateRangeScopesTotals(t *testing.T) {
	t.Parallel()

	s, txStore, _ := newTestServerWithStores(t)

	recordSettledTransaction(
		t, txStore, testTokenID(9000), testHash(9000), 500,
	)

	noRangeResp, err := s.GetStats(
		context.Background(), &adminrpc.GetStatsRequest{},
	)
	require.NoError(t, err)
	require.Equal(t, int64(500), noRangeResp.TotalRevenueSats)
	require.Equal(t, int64(1), noRangeResp.TransactionCount)

	from := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	to := time.Now().UTC().Add(25 * time.Hour).Format(time.RFC3339)
	rangeResp, err := s.GetStats(context.Background(), &adminrpc.GetStatsRequest{
		From: from,
		To:   to,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), rangeResp.TotalRevenueSats)
	require.Equal(t, int64(0), rangeResp.TransactionCount)
	require.Len(t, rangeResp.ServiceBreakdown, 0)
}

// testTokenID returns a 32-byte token ID derived from an index.
func testTokenID(i int) []byte {
	id := make([]byte, l402.TokenIDSize)
	copy(id, fmt.Sprintf("token-%04d", i))
	return id
}

// testHash returns a 32-byte payment hash derived from an index.
func testHash(i int) []byte {
	h := make([]byte, lntypes.HashSize)
	copy(h, fmt.Sprintf("hash-%04d", i))
	return h
}

func TestRevokeTokenBeyondOldScanLimit(t *testing.T) {
	t.Parallel()

	s, txStore, secretStore := newTestServerWithStores(t)

	targetTokenID := testTokenID(0)
	targetHash := testHash(0)

	for i := 0; i < 1001; i++ {
		recordSettledTransaction(
			t, txStore, testTokenID(i), testHash(i), 10,
		)
	}

	resp, err := s.RevokeToken(context.Background(),
		&adminrpc.RevokeTokenRequest{
			TokenId: hex.EncodeToString(targetTokenID),
		},
	)
	require.NoError(t, err)
	require.Equal(t, "revoked", resp.Status)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	_, err = txStore.GetSettledByTokenID(ctx, targetTokenID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no rows")

	// Ensure secret revocation was attempted for the revoked token.
	var paymentHash lntypes.Hash
	copy(paymentHash[:], targetHash)
	var token l402.TokenID
	copy(token[:], targetTokenID)
	idBytes := l402.EncodeIdentifierBytes(paymentHash, token)
	idHash := sha256.Sum256(idBytes)
	_, ok := secretStore.revoked[idHash]
	require.True(t, ok)
}

func TestListTokensPagination(t *testing.T) {
	t.Parallel()

	s, txStore, _ := newTestServerWithStores(t)

	for i := 0; i < 3; i++ {
		recordSettledTransaction(
			t, txStore, testTokenID(8000+i), testHash(8000+i), 10,
		)
	}

	resp, err := s.ListTokens(context.Background(), &adminrpc.ListTokensRequest{
		Limit:  2,
		Offset: 0,
	})
	require.NoError(t, err)
	require.Len(t, resp.Tokens, 2)

	resp, err = s.ListTokens(context.Background(), &adminrpc.ListTokensRequest{
		Limit:  2,
		Offset: 2,
	})
	require.NoError(t, err)
	require.Len(t, resp.Tokens, 1)
}

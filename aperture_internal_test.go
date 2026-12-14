package aperture

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/stretchr/testify/require"
)

// TestReusableChargePolicyForServices pins the shape of the name the policy
// is asked about: the authenticator passes the resource name, which for a
// dynamically priced service is the service name with the request path
// appended. Matching on equality alone silently re-enables single-use
// charges on every metered service, which is exactly the failure a live run
// caught.
func TestReusableChargePolicyForServices(t *testing.T) {
	t.Parallel()

	policy := reusableChargePolicyForServices(map[string]struct{}{
		"inference": {},
	})

	// The resource name of a dynamically priced service carries the path.
	require.True(t, policy("inference/v1/chat/completions"))

	// A service without dynamic pricing is asked about by bare name.
	require.True(t, policy("inference"))

	// Prefix matching must not bleed across the path separator.
	require.False(t, policy("inference2/v1/chat/completions"))
	require.False(t, policy("inference2"))
	require.False(t, policy("other"))
}

// TestMergeServicesFromDBPreservesConfig verifies that persisted admin API
// changes override only the fields represented in the database.
func TestMergeServicesFromDBPreservesConfig(t *testing.T) {
	db := aperturedb.NewTestDB(t)
	_, _, _, _, serviceStore := initSQLStores(db.BaseDB)

	configOnlyFirst := &proxy.Service{Name: "config-only-first"}
	configAndDB := &proxy.Service{
		Name:        "config-and-db",
		TLSCertPath: "backend.cert",
		Address:     "config:8080",
		Protocol:    "https",
		Auth:        auth.Level("on"),
		AuthScheme:  "l402",
		HostRegexp:  "^config.example$",
		PathRegexp:  "^/config$",
		Headers: map[string]string{
			"Authorization": "config-secret",
		},
		Timeout:      60,
		Capabilities: "read,write",
		Constraints:  map[string]string{"region": "us"},
		Price:        100,
		DynamicPrice: pricer.Config{
			Enabled:        true,
			GRPCAddress:    "pricer:10000",
			Insecure:       true,
			Metered:        true,
			UsageTailBytes: 4096,
		},
		AuthWhitelistPaths: []string{"^/public$"},
		AuthSkipInvoiceCreationPaths: []string{
			"^/health$",
		},
		RateLimits: []*proxy.RateLimitConfig{
			{
				PathRegexp: "^/limited$",
				Requests:   10,
				Per:        time.Minute,
				Burst:      2,
			},
		},
		Rewrite: proxy.RewriteConfig{Prefix: "/v1"},
	}
	configOnlyLast := &proxy.Service{Name: "config-only-last"}

	err := serviceStore.UpsertService(
		t.Context(), aperturedb.ServiceParams{
			Name:       configAndDB.Name,
			Address:    "database:8081",
			Protocol:   "http",
			HostRegexp: "^database.example$",
			PathRegexp: "^/database$",
			Auth:       "freebie 2",
			AuthScheme: "mpp",
			Price:      250,
		},
	)
	require.NoError(t, err)

	err = serviceStore.UpsertService(
		t.Context(), aperturedb.ServiceParams{
			Name:       "database-only",
			Address:    "database:8082",
			Protocol:   "https",
			HostRegexp: "^new.example$",
			PathRegexp: "^/new$",
			Auth:       "on",
			AuthScheme: "l402+mpp",
			Price:      500,
		},
	)
	require.NoError(t, err)

	// Created last but first by name: the admin API appends services in
	// creation order, and a restart must keep that order.
	err = serviceStore.UpsertService(
		t.Context(), aperturedb.ServiceParams{
			Name:     "added-later",
			Address:  "database:8083",
			Protocol: "http",
			Auth:     "off",
		},
	)
	require.NoError(t, err)

	// The service sets a TLS option, so it keeps the address in the
	// config file.
	expectedMerged := *configAndDB
	expectedMerged.Protocol = "http"
	expectedMerged.HostRegexp = "^database.example$"
	expectedMerged.PathRegexp = "^/database$"
	expectedMerged.Auth = auth.Level("freebie 2")
	expectedMerged.AuthScheme = "mpp"
	expectedMerged.Price = 250

	expectedDBOnly := &proxy.Service{
		Name:       "database-only",
		Address:    "database:8082",
		Protocol:   "https",
		HostRegexp: "^new.example$",
		PathRegexp: "^/new$",
		Auth:       auth.Level("on"),
		AuthScheme: "l402+mpp",
		Price:      500,
	}
	expectedAddedLater := &proxy.Service{
		Name:     "added-later",
		Address:  "database:8083",
		Protocol: "http",
		Auth:     auth.Level("off"),
	}

	merged := mergeServicesFromDB(
		[]*proxy.Service{
			configOnlyFirst, configAndDB, configOnlyLast,
		},
		serviceStore,
	)
	require.Equal(t, []*proxy.Service{
		configOnlyFirst, &expectedMerged, configOnlyLast,
		expectedDBOnly, expectedAddedLater,
	}, merged)
}

// TestMergeServicesFromDBBackendTLSOptions verifies that a config service
// with TLS options keeps the address in the config file over one saved through
// the admin API, that tlsskipverify and tlsservername are dropped if the admin
// API saved another protocol than https, and that aperture starts with the
// merged services.
func TestMergeServicesFromDBBackendTLSOptions(t *testing.T) {
	_, certPath := newSelfSignedBackendCert(t)

	options := map[string]func(*proxy.Service){
		"no TLS options": func(*proxy.Service) {},
		"tlscertpath and tlsskipverify": func(s *proxy.Service) {
			s.TLSCertPath = certPath
			s.TLSSkipVerify = true
		},
		"tlscertpath": func(s *proxy.Service) {
			s.TLSCertPath = certPath
		},
		"tlsskipverify": func(s *proxy.Service) {
			s.TLSSkipVerify = true
		},
		"tlsservername": func(s *proxy.Service) {
			s.TLSServerName = "lnd-alice"
		},
	}

	tests := []struct {
		name     string
		address  string
		protocol string
	}{{
		name:     "same address and protocol",
		address:  "backend:8443",
		protocol: "https",
	}, {
		name:     "another address",
		address:  "elsewhere:8443",
		protocol: "https",
	}, {
		name:     "protocol http",
		address:  "backend:8443",
		protocol: "http",
	}, {
		name:     "another address and protocol http",
		address:  "elsewhere:8443",
		protocol: "http",
	}}

	for optionsName, setOptions := range options {
		for _, tc := range tests {
			t.Run(optionsName+", "+tc.name, func(t *testing.T) {
				db := aperturedb.NewTestDB(t)
				_, _, _, _, store := initSQLStores(db.BaseDB)

				config := &proxy.Service{
					Name:       "svc",
					Address:    "backend:8443",
					Protocol:   "https",
					HostRegexp: ".*",
					PathRegexp: "^/svc$",
					Auth:       "off",
				}
				setOptions(config)
				want := *config

				require.NoError(t, store.UpsertService(
					t.Context(), aperturedb.ServiceParams{
						Name:       config.Name,
						Address:    tc.address,
						Protocol:   tc.protocol,
						HostRegexp: config.HostRegexp,
						PathRegexp: config.PathRegexp,
						Auth:       "off",
						Price:      5,
					},
				))

				merged := mergeServicesFromDB(
					[]*proxy.Service{config}, store,
				)
				require.Len(t, merged, 1)
				require.Equal(
					t, tc.protocol, merged[0].Protocol,
				)
				require.EqualValues(t, 5, merged[0].Price)

				// Only a service without TLS options takes the
				// address saved through the admin API.
				wantAddress := tc.address
				if config.HasBackendTLSOptions() {
					wantAddress = config.Address
				}
				require.Equal(t, wantAddress, merged[0].Address)

				// A tlscertpath is kept, tlsskipverify and
				// tlsservername only on an https backend.
				https := tc.protocol != "http"
				require.Equal(
					t, config.TLSCertPath,
					merged[0].TLSCertPath,
				)
				require.Equal(
					t, config.TLSSkipVerify && https,
					merged[0].TLSSkipVerify,
				)
				wantName := ""
				if https {
					wantName = config.TLSServerName
				}
				require.Equal(
					t, wantName, merged[0].TLSServerName,
				)

				// The config service itself is not changed.
				require.Equal(t, want, *config)

				// Aperture starts with the merged services.
				p, err := proxy.New(
					auth.NewMockAuthenticator(), merged,
					nil, nil,
				)
				require.NoError(t, err)
				require.NoError(t, p.Close())
			})
		}
	}
}

// TestMergeServicesFromDBMovedName verifies that a config service with a
// tlsservername, which a row saved through the admin API moved to the address
// of a config service with another name, goes back to its config address with
// its name, and that aperture starts.
func TestMergeServicesFromDBMovedName(t *testing.T) {
	db := aperturedb.NewTestDB(t)
	_, _, _, _, store := initSQLStores(db.BaseDB)

	require.NoError(t, store.UpsertService(
		t.Context(), aperturedb.ServiceParams{
			Name:       "one",
			Address:    "b:8443",
			Protocol:   "https",
			HostRegexp: ".*",
			PathRegexp: "^/one$",
			Auth:       "off",
		},
	))

	merged := mergeServicesFromDB([]*proxy.Service{{
		Name:          "one",
		Address:       "a:8443",
		Protocol:      "https",
		TLSServerName: "one.example",
		HostRegexp:    ".*",
		PathRegexp:    "^/one$",
		Auth:          "off",
	}, {
		Name:          "two",
		Address:       "b:8443",
		Protocol:      "https",
		TLSServerName: "two.example",
		HostRegexp:    ".*",
		PathRegexp:    "^/two$",
		Auth:          "off",
	}}, store)
	require.Equal(t, "a:8443", merged[0].Address)
	require.Equal(t, "one.example", merged[0].TLSServerName)
	require.Equal(t, "two.example", merged[1].TLSServerName)

	p, err := proxy.New(auth.NewMockAuthenticator(), merged, nil, nil)
	require.NoError(t, err)
	require.NoError(t, p.Close())
}

// TestMergeServicesFromDBHTTPConfigService verifies that the TLS options of a
// config service that is not https are left as the config file sets them,
// whatever protocol was saved through the admin API. A tlscertpath is valid
// there, and a tlsskipverify still stops aperture, as it does without a row.
func TestMergeServicesFromDBHTTPConfigService(t *testing.T) {
	_, certPath := newSelfSignedBackendCert(t)

	tests := []struct {
		name       string
		skipVerify bool
		protocol   string
		err        string
	}{{
		name:     "tlscertpath, protocol http",
		protocol: "http",
	}, {
		name:     "tlscertpath, protocol https",
		protocol: "https",
	}, {
		name:       "tlsskipverify, protocol http",
		skipVerify: true,
		protocol:   "http",
		err:        "tlsskipverify is only valid with protocol https",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := aperturedb.NewTestDB(t)
			_, _, _, _, store := initSQLStores(db.BaseDB)

			config := &proxy.Service{
				Name:          "svc",
				Address:       "backend:8080",
				Protocol:      "http",
				HostRegexp:    ".*",
				PathRegexp:    "^/svc$",
				Auth:          "off",
				TLSSkipVerify: tc.skipVerify,
			}
			if !tc.skipVerify {
				config.TLSCertPath = certPath
			}

			// A price edit saved the row.
			require.NoError(t, store.UpsertService(
				t.Context(), aperturedb.ServiceParams{
					Name:       config.Name,
					Address:    config.Address,
					Protocol:   tc.protocol,
					HostRegexp: config.HostRegexp,
					PathRegexp: config.PathRegexp,
					Auth:       "off",
					Price:      5,
				},
			))

			merged := mergeServicesFromDB(
				[]*proxy.Service{config}, store,
			)
			require.Len(t, merged, 1)
			require.EqualValues(t, 5, merged[0].Price)
			got := merged[0]
			require.Equal(t, config.TLSCertPath, got.TLSCertPath)
			require.Equal(t, tc.skipVerify, got.TLSSkipVerify)

			p, err := proxy.New(
				auth.NewMockAuthenticator(), merged, nil, nil,
			)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)

				return
			}
			require.NoError(t, err)
			require.NoError(t, p.Close())
		})
	}
}

// TestMergeServicesFromDBKeepsConfigAddress verifies that a config service
// with a tlscertpath that was edited through the admin API, and whose address
// was then changed in the config file, uses the new address with its
// certificate after a restart, and keeps the fields saved through the admin
// API.
func TestMergeServicesFromDBKeepsConfigAddress(t *testing.T) {
	cert, certPath := newSelfSignedBackendCert(t)
	backend := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {},
	))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	backend.StartTLS()
	t.Cleanup(backend.Close)

	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	require.NoError(t, err)

	db := aperturedb.NewTestDB(t)
	_, _, _, _, store := initSQLStores(db.BaseDB)

	// The row was saved by a price edit, at the old address.
	require.NoError(t, store.UpsertService(
		t.Context(), aperturedb.ServiceParams{
			Name:       "svc",
			Address:    "localhost:" + port,
			Protocol:   "https",
			HostRegexp: ".*",
			PathRegexp: "^/svc$",
			Auth:       "off",
			Price:      5,
		},
	))

	// The address was then changed in the config file. The certificate
	// is valid for both.
	newAddress := "127.0.0.1:" + port
	merged := mergeServicesFromDB([]*proxy.Service{{
		Name:        "svc",
		Address:     newAddress,
		Protocol:    "https",
		TLSCertPath: certPath,
		HostRegexp:  ".*",
		PathRegexp:  "^/svc$",
		Auth:        "off",
	}}, store)
	require.Len(t, merged, 1)
	require.Equal(t, newAddress, merged[0].Address)
	require.Equal(t, certPath, merged[0].TLSCertPath)
	require.EqualValues(t, 5, merged[0].Price)

	p, err := proxy.New(auth.NewMockAuthenticator(), merged, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })

	req := httptest.NewRequest(http.MethodGet, "http://proxy/svc", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}

// newSelfSignedBackendCert returns a self-signed certificate valid for
// localhost and 127.0.0.1, and the path of a file that holds it.
func newSelfSignedBackendCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "backend"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{
			x509.ExtKeyUsageServerAuth,
		},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, template, &key.PublicKey, key,
	)
	require.NoError(t, err)

	certPath := filepath.Join(t.TempDir(), "backend.cert")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(
		&pem.Block{Type: "CERTIFICATE", Bytes: der},
	), 0600))

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}, certPath
}

// TestGetConfigKeepsSessionKnobsFromFile asserts that the session deposit
// multiplier and idle timeout set in the config file survive the second flag
// pass. That pass exists so command line flags win over the file, but a flag
// carrying a default tag re-applies its default on every parse, which silently
// threw away whatever the file had set for these two.
func TestGetConfigKeepsSessionKnobsFromFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "aperture.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
listenaddr: "127.0.0.1:0"
authenticator:
  # Disabled so the fixture does not depend on any authenticator
  # backend validation.
  disable: true
  sessiondepositmultiplier: 2000
  sessionidletimeout: 900
`), 0600))

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"aperture", "--configfile=" + configPath}

	cfg, err := getConfig()
	require.NoError(t, err)
	require.Equal(t, 2000, cfg.Authenticator.SessionDepositMultiplier)
	require.Equal(t, 900, cfg.Authenticator.SessionIdleTimeout)

	// A flag still overrides the file, for both knobs.
	os.Args = []string{
		"aperture", "--configfile=" + configPath,
		"--authenticator.sessiondepositmultiplier=50",
		"--authenticator.sessionidletimeout=60",
	}
	cfg, err = getConfig()
	require.NoError(t, err)
	require.Equal(t, 50, cfg.Authenticator.SessionDepositMultiplier)
	require.Equal(t, 60, cfg.Authenticator.SessionIdleTimeout)
}

// TestCheckRenamedConfigKeys asserts that the old keys are rejected and the
// documented keys are accepted.
func TestCheckRenamedConfigKeys(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{
			name: "documented keys",
			config: `
sqlite:
  dbfile: "/data/aperture.db"
postgres:
  maxconnections: 7
admin:
  corsorigin:
    - "https://dashboard.example.com"
services:
  - name: "quotes"
blocklist:
  - "1.1.1.1"
`,
		},
		{
			name: "sqlite databasefilename",
			config: `
sqlite:
  databasefilename: "/data/aperture.db"
`,
			wantErr: "config key sqlite.databasefilename is not " +
				"read, use sqlite.dbfile instead",
		},
		{
			name: "postgres maxopenconnections",
			config: `
postgres:
  maxopenconnections: 7
`,
			wantErr: "config key postgres.maxopenconnections is " +
				"not read, use postgres.maxconnections instead",
		},
		{
			name: "admin corsorigins",
			config: `
admin:
  corsorigins:
    - "https://dashboard.example.com"
`,
			wantErr: "config key admin.corsorigins is not read, " +
				"use admin.corsorigin instead",
		},
		{
			name: "postgres requireSSL",
			config: `
postgres:
  requireSSL: true
`,
			wantErr: "config key postgres.requireSSL is not read, " +
				"use postgres.requiressl instead",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := checkRenamedConfigKeys([]byte(test.config))
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
		})
	}
}

// TestCheckSqliteDatabaseMoved asserts that aperture refuses to start a new
// sqlite database while one exists at the default path.
func TestCheckSqliteDatabaseMoved(t *testing.T) {
	dir := t.TempDir()
	defaultPath := filepath.Join(dir, "default", "aperture.db")
	configuredPath := filepath.Join(dir, "configured", "aperture.db")

	createFile := func(path string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, nil, 0600))
	}

	// Neither database exists: a new install.
	err := checkSqliteDatabaseMoved(configuredPath, defaultPath)
	require.NoError(t, err)

	// The default path is configured.
	createFile(defaultPath)
	require.NoError(t, checkSqliteDatabaseMoved(defaultPath, defaultPath))

	// The configured database does not exist, but the default one does.
	err = checkSqliteDatabaseMoved(configuredPath, defaultPath)
	require.ErrorContains(
		t, err, "sqlite database "+configuredPath+" does not exist, "+
			"but one exists at the default path "+defaultPath,
	)

	// In-memory databases are never refused.
	for _, name := range []string{
		":memory:", "file::memory:", "file:x.db?mode=memory",
	} {
		require.NoError(t, checkSqliteDatabaseMoved(name, defaultPath))
	}

	// A file: URI is checked against the file it opens.
	err = checkSqliteDatabaseMoved("file:"+configuredPath, defaultPath)
	require.ErrorContains(t, err, "sqlite database "+configuredPath)
	err = checkSqliteDatabaseMoved("file:"+defaultPath, defaultPath)
	require.NoError(t, err)

	// Both exist: the configured database is used as it is.
	createFile(configuredPath)
	err = checkSqliteDatabaseMoved(configuredPath, defaultPath)
	require.NoError(t, err)
	err = checkSqliteDatabaseMoved(
		"file://localhost"+configuredPath+"?cache=shared", defaultPath,
	)
	require.NoError(t, err)
}

// TestSqliteFilePath asserts that sqliteFilePath returns the file SQLite opens
// for a database name.
func TestSqliteFilePath(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		inFile bool
	}{
		{name: "/data/aperture.db", path: "/data/aperture.db", inFile: true},
		{name: "aperture.db", path: "aperture.db", inFile: true},
		{name: "file:aperture.db", path: "aperture.db", inFile: true},
		{name: "file:/data/aperture.db", path: "/data/aperture.db",
			inFile: true},
		{name: "file:///data/aperture.db", path: "/data/aperture.db",
			inFile: true},
		{name: "file://localhost/data/aperture.db",
			path: "/data/aperture.db", inFile: true},
		{name: "file:/data/aperture.db?mode=rwc&cache=shared#x",
			path: "/data/aperture.db", inFile: true},
		{name: "file:/data/my%20db.db", path: "/data/my db.db",
			inFile: true},
		{name: ":memory:"},
		{name: "file::memory:"},
		{name: "file::memory:?cache=shared"},
		{name: "file:aperture.db?mode=memory"},
	}

	for _, test := range tests {
		path, inFile := sqliteFilePath(test.name)
		require.Equal(t, test.inFile, inFile, test.name)
		require.Equal(t, test.path, path, test.name)
	}
}

// TestGetConfigExpandsDBFile asserts that a ~ in sqlite.dbfile is expanded to
// the home directory.
func TestGetConfigExpandsDBFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "aperture.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
listenaddr: "127.0.0.1:0"
authenticator:
  disable: true
sqlite:
  dbfile: "~/aperture-test.db"
`), 0600))

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"aperture", "--configfile=" + configPath}

	cfg, err := getConfig()
	require.NoError(t, err)
	dbFile := cfg.Sqlite.DatabaseFileName
	require.True(t, filepath.IsAbs(dbFile))
	require.Equal(t, "aperture-test.db", filepath.Base(dbFile))
	require.NotContains(t, dbFile, "~")

	// Only a leading ~ is expanded in the config file: .. and $VARS are
	// kept as given, like databasefilename was.
	filePath := dir + "/link/../$DIR/aperture.db"
	require.NoError(t, os.WriteFile(configPath, []byte(`
listenaddr: "127.0.0.1:0"
authenticator:
  disable: true
sqlite:
  dbfile: "`+filePath+`"
`), 0600))
	t.Setenv("DIR", "expanded")
	cfg, err = getConfig()
	require.NoError(t, err)
	require.Equal(t, filePath, cfg.Sqlite.DatabaseFileName)

	// A dbfile flag is kept as given.
	flagPath := dir + "/link/../aperture.db"
	os.Args = []string{
		"aperture", "--configfile=" + configPath,
		"--sqlite.dbfile=" + flagPath,
	}
	cfg, err = getConfig()
	require.NoError(t, err)
	require.Equal(t, flagPath, cfg.Sqlite.DatabaseFileName)
}

// TestGetConfigEmptySqliteSection asserts that a sqlite section without dbfile
// uses the default database path.
func TestGetConfigEmptySqliteSection(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "aperture.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
listenaddr: "127.0.0.1:0"
authenticator:
  disable: true
sqlite:
  # dbfile: "/data/aperture.db"
`), 0600))

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"aperture", "--configfile=" + configPath}

	cfg, err := getConfig()
	require.NoError(t, err)
	require.Equal(
		t, defaultSqliteDatabasePath, cfg.Sqlite.DatabaseFileName,
	)
}

// TestGetConfigReadsFlagNamedKeys asserts that dbfile, maxconnections and
// corsorigin are read from the config file.
func TestGetConfigReadsFlagNamedKeys(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "aperture.yaml")
	dbPath := filepath.Join(dir, "aperture.db")
	require.NoError(t, os.WriteFile(configPath, []byte(`
listenaddr: "127.0.0.1:0"
authenticator:
  # Disabled so the fixture does not depend on any authenticator
  # backend validation.
  disable: true
sqlite:
  dbfile: "`+dbPath+`"
postgres:
  maxconnections: 7
admin:
  corsorigin:
    - "https://dashboard.example.com"
`), 0600))

	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"aperture", "--configfile=" + configPath}

	cfg, err := getConfig()
	require.NoError(t, err)
	require.Equal(t, dbPath, cfg.Sqlite.DatabaseFileName)
	require.EqualValues(t, 7, cfg.Postgres.MaxOpenConnections)
	require.Equal(
		t, []string{"https://dashboard.example.com"},
		cfg.Admin.CORSOrigins,
	)
}

// TestConfigYAMLKeysMatchFlags asserts that every aperture config field with a
// flag is read from the config file under the flag's name.
func TestConfigYAMLKeysMatchFlags(t *testing.T) {
	// The repeatable --service flag is a services list in the file.
	exceptions := map[string]bool{
		"Config.Services": true,
	}

	seen := make(map[reflect.Type]bool)

	var check func(reflect.Type)
	check = func(typ reflect.Type) {
		for typ.Kind() == reflect.Ptr || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}

		// Only check aperture's own structs, not lnd's logging config.
		const module = "github.com/lightninglabs/aperture"
		if typ.Kind() != reflect.Struct || seen[typ] ||
			!strings.HasPrefix(typ.PkgPath(), module) {

			return
		}
		seen[typ] = true

		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}

			// The YAML decoder falls back to the lowercased
			// field name when there is no yaml tag.
			key := strings.ToLower(field.Name)
			yamlTag := strings.Split(field.Tag.Get("yaml"), ",")[0]
			if yamlTag != "" {
				key = yamlTag
			}

			name := typ.Name() + "." + field.Name
			flag := field.Tag.Get("long")
			if flag != "" && !exceptions[name] {
				require.Equalf(
					t, flag, key, "%s is read from %q "+
						"in the config file, but its "+
						"flag is %q", name, key, flag,
				)
			}

			check(field.Type)
		}
	}

	check(reflect.TypeOf(Config{}))
}

// TestSampleConfigKeysAreRead asserts that aperture reads every key in
// sample-conf.yaml, since unknown keys are silently ignored.
func TestSampleConfigKeysAreRead(t *testing.T) {
	sample, err := os.ReadFile("sample-conf.yaml")
	require.NoError(t, err)

	err = yaml.UnmarshalWithOptions(
		sample, NewConfig(), yaml.DisallowUnknownField(),
	)
	require.NoError(t, err)
}

// TestStartChecksSqliteDatabaseMoved asserts that Start refuses to open a new
// sqlite database while one exists at the default path.
func TestStartChecksSqliteDatabaseMoved(t *testing.T) {
	dir := t.TempDir()

	oldDefault := defaultSqliteDatabasePath
	defaultSqliteDatabasePath = filepath.Join(dir, "default", "aperture.db")
	t.Cleanup(func() { defaultSqliteDatabasePath = oldDefault })

	require.NoError(t, os.MkdirAll(
		filepath.Dir(defaultSqliteDatabasePath), 0700,
	))
	require.NoError(t, os.WriteFile(defaultSqliteDatabasePath, nil, 0600))

	configuredPath := filepath.Join(dir, "configured", "aperture.db")
	a := NewAperture(&Config{
		DatabaseBackend: sqliteBackend,
		Prometheus:      &PrometheusConfig{},
		Sqlite: &aperturedb.SqliteConfig{
			DatabaseFileName: configuredPath,
		},
	})

	err := a.Start(make(chan error, 1), make(chan struct{}))
	require.ErrorContains(t, err, "does not exist, but one exists at the "+
		"default path")
	require.NoFileExists(t, configuredPath)
}

// sqliteBackend is the database backend the tests start aperture on.
const sqliteBackend = "sqlite"

// backendCertWaitConfig returns a config for an aperture on sqlite with an
// admin listener and one service whose TLS certificate does not exist.
func backendCertWaitConfig(t *testing.T) *Config {
	t.Helper()

	dir := t.TempDir()
	cfg := NewConfig()
	cfg.Insecure = true
	cfg.BaseDir = dir
	cfg.ListenAddr = freeAddr(t)
	cfg.Authenticator.Disable = true
	cfg.DatabaseBackend = sqliteBackend
	cfg.Sqlite.DatabaseFileName = filepath.Join(dir, "aperture.db")
	cfg.Admin = &AdminConfig{
		Enabled:      true,
		MacaroonPath: filepath.Join(dir, "admin.macaroon"),
		ListenAddr:   freeAddr(t),
	}
	cfg.Services = []*proxy.Service{{
		Name:        "svc",
		Address:     "127.0.0.1:1",
		Protocol:    "https",
		HostRegexp:  ".*",
		PathRegexp:  "^/svc$",
		Auth:        "off",
		TLSCertPath: filepath.Join(dir, "backend.cert"),
	}}

	return cfg
}

// requireAddrFree fails the test if something listens on addr.
func requireAddrFree(t *testing.T, addr string) {
	t.Helper()

	lis, err := net.Listen("tcp", addr)
	require.NoError(t, err, "%s is already bound", addr)
	require.NoError(t, lis.Close())
}

// startResult runs Start in the background and returns a channel that gets
// its result.
func startResult(a *Aperture, shutdown <-chan struct{}) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- a.Start(make(chan error, 2), shutdown)
	}()

	return result
}

// requireStartResult waits for the result of Start and fails the test if it
// does not come within a few seconds.
func requireStartResult(t *testing.T, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err

	case <-time.After(5 * time.Second):
		t.Fatalf("Start did not return")
		return nil
	}
}

// TestStartWaitsForBackendCertFirst checks that Start waits for a backend TLS
// certificate before it sets up the challenger or binds the admin listener,
// and that Stop cleans up after a wait that did not finish.
func TestStartWaitsForBackendCertFirst(t *testing.T) {
	t.Run("challenger is set up after the wait", func(t *testing.T) {
		cfg := backendCertWaitConfig(t)
		cfg.BackendCertTimeout = 200 * time.Millisecond

		// The lnd challenger fails at once on its missing TLS file
		// and macaroon, so Start would return that error if it set
		// up the challenger before the wait.
		dir := t.TempDir()
		cfg.Authenticator.Disable = false
		cfg.Authenticator.LndHost = "127.0.0.1:1"
		cfg.Authenticator.TLSPath = filepath.Join(dir, "tls.cert")
		cfg.Authenticator.MacDir = dir
		cfg.Authenticator.Network = "regtest"

		a := NewAperture(cfg)
		err := requireStartResult(
			t, startResult(a, make(chan struct{})),
		)
		require.ErrorContains(t, err, "gave up waiting for backend")
		require.ErrorContains(t, err, cfg.Services[0].TLSCertPath)
		require.NoError(t, a.Stop())
	})

	t.Run("admin listener is bound after the wait", func(t *testing.T) {
		cfg := backendCertWaitConfig(t)
		cfg.BackendCertTimeout = 200 * time.Millisecond

		a := NewAperture(cfg)
		err := requireStartResult(
			t, startResult(a, make(chan struct{})),
		)
		require.ErrorContains(t, err, "gave up waiting for backend")
		requireAddrFree(t, cfg.Admin.ListenAddr)
		require.NoError(t, a.Stop())
	})

	t.Run("shutdown during the wait stops cleanly", func(t *testing.T) {
		cfg := backendCertWaitConfig(t)
		cfg.BackendCertTimeout = 0

		shutdown := make(chan struct{})
		a := NewAperture(cfg)
		result := startResult(a, shutdown)

		select {
		case err := <-result:
			t.Fatalf("Start returned before the certificate "+
				"exists: %v", err)

		case <-time.After(100 * time.Millisecond):
		}

		close(shutdown)
		require.ErrorIs(
			t, requireStartResult(t, result),
			proxy.ErrBackendCertWaitStopped,
		)

		require.NoError(t, a.Stop())
		requireAddrFree(t, cfg.Admin.ListenAddr)
		requireAddrFree(t, cfg.ListenAddr)
	})
}

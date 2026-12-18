package aperture

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/goccy/go-yaml"
	"github.com/lightninglabs/aperture/aperturedb"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/aperture/netutil"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/lightningnetwork/lnd/build"
)

var (
	apertureDataDir         = btcutil.AppDataDir("aperture", false)
	defaultConfigFilename   = "aperture.yaml"
	defaultTLSKeyFilename   = "tls.key"
	defaultTLSCertFilename  = "tls.cert"
	defaultLogLevel         = "info"
	defaultLogFilename      = "aperture.log"
	defaultInvoiceBatchSize = 100000
	defaultStrictVerify     = false

	// defaultMaxConcurrentChallenges is how many challenges are minted at
	// once by default.
	defaultMaxConcurrentChallenges = 32

	defaultSqliteDatabaseFileName = "aperture.db"

	// defaultSqliteDatabasePath is the default path under which we store
	// the SQLite database file.
	defaultSqliteDatabasePath = filepath.Join(
		apertureDataDir, defaultSqliteDatabaseFileName,
	)
)

const (
	defaultIdleTimeout  = time.Minute * 2
	defaultReadTimeout  = time.Second * 15
	defaultWriteTimeout = time.Second * 30

	// defaultWriteStallTimeout is the default WriteStallTimeout.
	defaultWriteStallTimeout = time.Minute

	// defaultBackendCertTimeout is the default BackendCertTimeout.
	defaultBackendCertTimeout = 5 * time.Minute

	// defaultWsPingInterval is the default interval at which we send
	// WebSocket-level pings to connected clients. This keeps the
	// connection alive through intermediary proxies and load balancers
	// that may drop idle connections.
	defaultWsPingInterval = 30 * time.Second

	// defaultWsPongWait is the default duration we wait for a pong
	// response after sending a WebSocket ping before considering the
	// connection dead.
	defaultWsPongWait = 15 * time.Second
)

type EtcdConfig struct {
	Host     string `long:"host" description:"host:port of an active etcd instance"`
	User     string `long:"user" description:"user authorized to access the etcd host"`
	Password string `long:"password" description:"password of the etcd user"`
}

type AuthConfig struct {
	Network string `long:"network" description:"The network LND is connected to." choice:"regtest" choice:"simnet" choice:"testnet" choice:"mainnet" choice:"signet"`

	Disable bool `long:"disable" description:"Whether to disable auth."`

	// LndHost is the hostname of the LND instance to connect to.
	LndHost string `long:"lndhost" description:"Hostname of the LND instance to connect to"`

	// WavelengthGateway is the base URL of a Wavelength wallet daemon's
	// HTTP/JSON gateway to mint challenge invoices from, instead of an lnd
	// node. Invoices from that wallet are backed by an inbound swap, so a
	// seller configured this way needs no Lightning node, no channels and
	// no inbound liquidity in order to be paid.
	WavelengthGateway string `long:"wavelengthgateway" description:"Base URL of a Wavelength wallet daemon's HTTP/JSON gateway to mint invoices from, e.g. http://localhost:10061"`

	// WavelengthMacaroonPath is the path to the macaroon authorizing calls
	// to that gateway. A wallet daemon requires one unless it was started
	// with rpc.no-macaroons, which it refuses to accept on mainnet, so
	// leaving this empty only works against a daemon deliberately running
	// without authentication.
	WavelengthMacaroonPath string `long:"wavelengthmacaroonpath" description:"Path to the macaroon authorizing calls to the Wavelength wallet daemon's gateway"`

	TLSPath string `long:"tlspath" description:"Path to LND instance's tls certificate"`

	MacDir string `long:"macdir" description:"Directory containing LND instance's macaroons"`

	// The one-time-use passphrase used to set up the connection. This field
	// identifies the connection that will be used.
	Passphrase string `long:"passphrase" description:"the lnc passphrase"`

	// MailboxAddress is the address of the mailbox that the client will
	// use for the LNC connection.
	MailboxAddress string `long:"mailboxaddress" description:"the host:port of the mailbox server to be used"`

	// DevServer set to true to skip verification of the mailbox server's
	// tls cert.
	DevServer bool `long:"devserver" description:"set to true to skip verification of the server's tls cert."`

	// EnableMPP enables the Payment HTTP Authentication Scheme (MPP)
	// alongside the existing L402 scheme.
	EnableMPP bool `long:"enablempp" description:"Enable the Payment HTTP Authentication Scheme (MPP)"`

	// MPPRealm is the realm string used in MPP challenges. Defaults to
	// the server's listen address if empty.
	MPPRealm string `long:"mpprealm" description:"Realm string for MPP challenges"`

	// MPPChallengeExpiry is how long an MPP challenge, and the credential
	// that answers it, stays presentable. Metered sellers should set it
	// near their service timeout.
	MPPChallengeExpiry time.Duration `long:"mppchallengeexpiry" description:"How long an MPP challenge and its credential stay valid, e.g. 720h" default-mask:"15m"`

	// EnableSessions enables the MPP session intent, which provides
	// prepaid sessions with deposit, bearer, top-up, and close
	// operations.
	EnableSessions bool `long:"enablesessions" description:"Enable MPP session intent (requires payment sending capability)"`

	// SessionDepositMultiplier is the number of service units per deposit.
	// Defaults to 20 if not set.
	SessionDepositMultiplier int `long:"sessiondepositmultiplier" description:"Number of service units per session deposit" default-mask:"20"`

	// SessionIdleTimeout is the idle timeout for sessions in seconds.
	// Defaults to 300 (5 minutes) if not set.
	SessionIdleTimeout int `long:"sessionidletimeout" description:"Session idle timeout in seconds" default-mask:"300"`

	// NanoAccount, when set, adds a Nano (XNO) charge challenge next to
	// the Lightning one on MPP services, asking for payment to this
	// nano_ address. It requires enablempp.
	NanoAccount string `long:"nanoaccount" description:"nano_ address to offer a Nano MPP charge for (requires enablempp)"`

	// NanoNodeURL is the JSON RPC endpoint of the Nano node used to look
	// up the send blocks that credentials name. Only block_info is
	// called.
	NanoNodeURL string `long:"nanonodeurl" description:"JSON RPC URL of the Nano node used to verify payments (block_info only)"`

	// NanoRawPerSat converts service prices in satoshis to raw, as a
	// decimal integer. It is fixed; no exchange rate is fetched.
	NanoRawPerSat string `long:"nanorawpersat" description:"Raw (10^-30 XNO) charged per satoshi of service price"`

	// NanoAllowPrivateNode allows the Nano node to be on a loopback or
	// private address and to be reached over plain http.
	NanoAllowPrivateNode bool `long:"nanoallowprivatenode" description:"Allow a Nano node on a loopback or private address, and plain http"`
}

// nanoRawPerSat parses NanoRawPerSat.
func (a *AuthConfig) nanoRawPerSat() (*big.Int, error) {
	raw, ok := new(big.Int).SetString(a.NanoRawPerSat, 10)
	if !ok || raw.Sign() <= 0 {
		return nil, fmt.Errorf("nanorawpersat must be a positive "+
			"integer, got %q", a.NanoRawPerSat)
	}

	return raw, nil
}

func (a *AuthConfig) validate() error {
	// If we're disabled, we don't mind what these values are.
	if a.Disable {
		return nil
	}

	// Sessions require MPP to be enabled.
	if a.EnableSessions && !a.EnableMPP {
		return errors.New("enablesessions requires enablempp " +
			"to be set")
	}

	if a.EnableMPP {
		if err := auth.ValidateChallengeExpiry(
			a.MPPChallengeExpiry,
		); err != nil {
			return err
		}
	}

	if a.NanoAccount != "" {
		if !a.EnableMPP {
			return errors.New("nanoaccount requires enablempp " +
				"to be set")
		}
		if _, err := mpp.DecodeNanoAddress(a.NanoAccount); err != nil {
			return fmt.Errorf("nanoaccount: %w", err)
		}
		if _, err := a.nanoRawPerSat(); err != nil {
			return err
		}
		err := auth.ValidateNanoNodeURL(
			a.NanoNodeURL, a.NanoAllowPrivateNode,
		)
		if err != nil {
			return err
		}
	}

	switch {
	// If WavelengthGateway is set we mint invoices from a Wavelength
	// wallet daemon and there is no Lightning node in the picture at all.
	case a.WavelengthGateway != "":
		log.Info("Validating wavelength configuration")

		// The lnd and lnc fields describe a node this backend does not
		// use. Silently ignoring them would let a half-migrated config
		// look like it was still talking to the node it names.
		if a.LndHost != "" || a.Passphrase != "" {
			return errors.New("lndhost and passphrase cannot be " +
				"set when minting invoices from a wavelength " +
				"wallet")
		}

		return nil

	// If LndHost is set we connect directly to the LND node.
	case a.LndHost != "":
		log.Info("Validating lnd configuration")

		if a.Passphrase != "" {
			return errors.New("passphrase field cannot be set " +
				"when connecting directly to the lnd node")
		}

		return a.validateLNDAuth()

	// If Passphrase is set we connect to the LND node through LNC.
	case a.Passphrase != "":
		log.Info("Validating lnc configuration")
		return a.validateLNCAuth()

	default:
		return errors.New("invalid authenticator configuration")
	}
}

// validateLNDAuth validates the direct LND auth configuration.
func (a *AuthConfig) validateLNDAuth() error {
	if a.LndHost == "" {
		return errors.New("lnd host required")
	}

	if a.TLSPath == "" {
		return errors.New("lnd tls required")
	}

	if a.MacDir == "" {
		return errors.New("lnd mac dir required")
	}

	return nil
}

// validateLNCAuth validates the LNC auth configuration.
func (a *AuthConfig) validateLNCAuth() error {
	switch {
	case a.Passphrase == "":
		return errors.New("lnc passphrase required")

	case a.MailboxAddress == "":
		return errors.New("lnc mailbox address required")

	case a.Network == "":
		return errors.New("lnc network required")
	}

	return nil
}

type HashMailConfig struct {
	Enabled               bool          `long:"enabled"`
	MessageRate           time.Duration `long:"messagerate" description:"The average minimum time that should pass between each message."`
	MessageBurstAllowance int           `long:"messageburstallowance" description:"The burst rate we allow for messages."`
	StaleTimeout          time.Duration `long:"staletimeout" description:"The time after the last activity that a mailbox should be removed. Set to -1s to disable. "`
}

type TorConfig struct {
	Control     string `long:"control" description:"The host:port of the Tor instance."`
	ListenPort  uint16 `long:"listenport" description:"The port we should listen on for client requests over Tor. Note that this port should not be exposed to the outside world, it is only intended to be reached by clients through the onion service."`
	VirtualPort uint16 `long:"virtualport" description:"The port through which the onion services created can be reached at."`
	V3          bool   `long:"v3" description:"Whether we should listen for client requests through a v3 onion service."`
}

// AdminConfig holds the configuration for the admin gRPC/REST API.
type AdminConfig struct {
	// Enabled determines whether the admin API is active.
	Enabled bool `long:"enabled" description:"Enable the admin API."`

	// MacaroonPath is the path where the admin macaroon will be written.
	// Defaults to admin.macaroon in the aperture data directory.
	MacaroonPath string `long:"macaroonpath" description:"Path to write the admin macaroon."`

	// CORSOrigins controls which origins are allowed to call the admin REST
	// API. If empty, CORS is disabled and browsers can only use same-origin.
	CORSOrigins []string `long:"corsorigin" description:"Allowed CORS origins for the admin REST API." yaml:"corsorigin"`

	// ListenAddr, when set, serves the admin gRPC and REST API only on a
	// separate listener at this host:port, and not on the main listener.
	// Who can reach the admin API is then decided by who can reach this
	// address, for example by keeping the port off a load balancer.
	ListenAddr string `long:"listenaddr" description:"Serve the admin API only on this host:port instead of the main listener. Expose the port only where admin access is wanted." yaml:"listenaddr"`

	// SkipInvoiceTracking keeps aperture from reading lnd's invoices to
	// mark L402 transactions settled. With the admin API enabled it would
	// otherwise list every invoice on lnd at each start and subscribe to
	// invoice updates. A transaction is then marked settled when its paid
	// credential is first used, so one that is paid but never used stays
	// pending.
	SkipInvoiceTracking bool `long:"skipinvoicetracking" description:"Do not read lnd's invoices to mark L402 transactions settled. They are marked settled when their credential is first used instead. Avoids listing every invoice on lnd at each start." yaml:"skipinvoicetracking"`

	// DashboardListen, when set, serves the embedded dashboard and its
	// credential-injecting /api/proxy/ path only on a separate listener
	// at this host:port, and not on the main listener. It must be a
	// loopback address unless DashboardAllowNonLoopback is set.
	DashboardListen string `long:"dashboardlisten" description:"Serve the embedded dashboard only on this loopback host:port instead of the main listener. Set this whenever aperture runs behind a reverse proxy." yaml:"dashboardlisten"`

	// DashboardAllowNonLoopback lets DashboardListen bind a non-loopback
	// address, drops the loopback peer check on that listener and lets it
	// accept any IP literal as the Host. Anyone who can reach such a
	// listener gets admin access.
	DashboardAllowNonLoopback bool `long:"dashboardallownonloopback" description:"DANGEROUS: allow admin.dashboardlisten to bind a non-loopback address, giving admin access to anyone who can reach it." yaml:"dashboardallownonloopback"`
}

type Config struct {
	// ListenAddr is the listening address that we should use to allow Aperture
	// to listen for requests.
	ListenAddr string `long:"listenaddr" description:"The interface we should listen on for client requests."`

	// ServerName can be set to a fully qualifying domain name that should
	// be used while creating a certificate through Let's Encrypt.
	ServerName string `long:"servername" description:"Server name (FQDN) to use for the TLS certificate."`

	// AutoCert can be set to true if aperture should try to create a valid
	// certificate through Let's Encrypt using ServerName.
	AutoCert bool `long:"autocert" description:"Automatically create a Let's Encrypt cert using ServerName."`

	// Insecure can be set to disable TLS on incoming connections.
	Insecure bool `long:"insecure" description:"Listen on an insecure connection, disabling TLS for incoming connections."`

	// StaticRoot is the folder where the static content served by the proxy
	// is located.
	StaticRoot string `long:"staticroot" description:"The folder where the static content is located."`

	// ServeStatic defines if static content should be served from the
	// directory defined by StaticRoot.
	ServeStatic bool `long:"servestatic" description:"Flag to enable or disable static content serving."`

	// DatabaseBackend is the database backend to be used by the server.
	DatabaseBackend string `long:"dbbackend" description:"The database backend to use for storing all asset related data." choice:"sqlite" choice:"postgres" yaml:"dbbackend"`

	// Sqlite is the configuration section for the SQLite database backend.
	Sqlite *aperturedb.SqliteConfig `group:"sqlite" namespace:"sqlite"`

	// Postgres is the configuration section for the Postgres database backend.
	Postgres *aperturedb.PostgresConfig `group:"postgres" namespace:"postgres"`

	// Etcd is the configuration section for the Etcd database backend.
	Etcd *EtcdConfig `group:"etcd" namespace:"etcd"`

	// Authenticator is the configuration section for connecting directly
	// to the LND node.
	Authenticator *AuthConfig `group:"authenticator" namespace:"authenticator"`

	Tor *TorConfig `group:"tor" namespace:"tor"`

	// Services is a list of JSON objects in string format, which specify
	// each backend service to Aperture.
	Services []*proxy.Service `long:"service" description:"Configurations for each Aperture backend service."`

	// HashMail is the configuration section for configuring the Lightning
	// Node Connect mailbox server.
	HashMail *HashMailConfig `group:"hashmail" namespace:"hashmail" description:"Configuration for the Lightning Node Connect mailbox server."`

	// Prometheus is the config for setting up an endpoint for a Prometheus
	// server to scrape metrics from.
	Prometheus *PrometheusConfig `group:"prometheus" namespace:"prometheus" description:"Configuration setting up an endpoint that a Prometheus server can scrape."`

	// Admin is the configuration for the admin REST API.
	Admin *AdminConfig `group:"admin" namespace:"admin" description:"Configuration for the admin REST API."`

	// DebugLevel is a string defining the log level for the service either
	// for all subsystems the same or individual level by subsystem.
	DebugLevel string `long:"debuglevel" description:"Debug level for the Aperture application and its subsystems."`

	// ConfigFile points aperture to an alternative config file.
	ConfigFile string `long:"configfile" description:"Custom path to a config file."`

	// BaseDir is a custom directory to store all aperture flies.
	BaseDir string `long:"basedir" description:"Directory to place all of aperture's files in."`

	// Profile is the port on which the pprof profile will be served.
	Profile uint16 `long:"profile" description:"Enable HTTP profiling on given port -- NOTE port must be between 1024 and 65535"`

	// IdleTimeout is the maximum amount of time a connection may be idle.
	IdleTimeout time.Duration `long:"idletimeout" description:"The maximum amount of time a connection may be idle before being closed."`

	// ReadTimeout is the maximum amount of time to wait for a request to
	// be fully read.
	ReadTimeout time.Duration `long:"readtimeout" description:"The maximum amount of time to wait for a request to be fully read."`

	// WriteTimeout is the maximum amount of time to wait for a response to
	// be fully written.
	WriteTimeout time.Duration `long:"writetimeout" description:"The maximum amount of time to wait for a response to be fully written."`

	// WriteStallTimeout is the maximum amount of time a single write to a
	// client may block when WriteTimeout is zero.
	WriteStallTimeout time.Duration `long:"writestalltimeout" description:"The maximum amount of time a single write to a client may block when writetimeout is 0. Over HTTP/2, a connection that takes none of the data waiting for it for this long is closed. Set to 0s to disable."`

	// BackendCertTimeout is the longest time to wait at startup for the
	// TLS certificate of an https backend service to be written.
	BackendCertTimeout time.Duration `long:"backendcerttimeout" description:"The longest time to wait at startup for the TLS certificate of an https backend service to be written. Set to 0s to wait forever."`

	// InvoiceBatchSize is the number of invoices to fetch in a single
	// request.
	InvoiceBatchSize int `long:"invoicebatchsize" description:"The number of invoices to fetch in a single request."`

	// StrictVerify is a flag that indicates whether we should verify the
	// invoice status strictly or not. If set to true, then this requires
	// all invoices to be read from disk at start up.
	StrictVerify bool `long:"strictverify" description:"Whether to verify the invoice status strictly or not."`

	// Logging controls various aspects of aperture logging.
	Logging *build.LogConfig `group:"logging" namespace:"logging"`

	// WsPingInterval is the interval at which WebSocket-level pings are
	// sent to connected clients. This keeps the underlying WebSocket
	// connection alive through intermediary proxies and load balancers.
	// Set to 0 to disable.
	WsPingInterval time.Duration `long:"wspinginterval" description:"Interval for WebSocket-level ping messages to keep connections alive through proxies."`

	// WsPongWait is the duration to wait for a pong response after
	// sending a WebSocket-level ping. If no pong is received within this
	// duration, the WebSocket connection is considered dead. Must be
	// strictly less than WsPingInterval when pings are enabled.
	WsPongWait time.Duration `long:"wspongwait" description:"Duration to wait for a WebSocket pong response before closing the connection."`

	// ChallengeRateLimit bounds the 402 challenges issued per client
	// network, since each one mints invoices before anything is paid.
	ChallengeRateLimit *proxy.ChallengeRateLimitConfig `group:"challengeratelimit" namespace:"challengeratelimit" description:"Limit on 402 challenges issued per client network."`

	// MaxConcurrentChallenges bounds how many 402 challenges are minted at
	// once, whatever network they come from. A request over the bound
	// gets 429 with Retry-After and mints nothing. Zero removes the bound.
	MaxConcurrentChallenges int `long:"maxconcurrentchallenges" description:"Most 402 challenges minted at once; more get 429 with Retry-After. 0 removes the bound." yaml:"maxconcurrentchallenges"`

	// Blocklist is a list of IPs to deny access to.
	Blocklist []string `long:"blocklist" description:"List of IP addresses to block from accessing the proxy."`

	// TrustedProxies lists the reverse proxies in front of aperture, as
	// CIDRs or single IPs. The X-Forwarded-For header of a request from
	// one of them names the real client, which is then the address used by
	// the blocklist, rate limits and freebies. Empty means no proxy is
	// trusted and clients are identified by the TCP peer address.
	TrustedProxies []string `long:"trustedproxies" description:"CIDRs or IPs of the reverse proxies whose X-Forwarded-For header is trusted to identify the client. Empty trusts none." yaml:"trustedproxies"`
}

func (c *Config) validate() error {
	if !c.Authenticator.Disable {
		if err := c.Authenticator.validate(); err != nil {
			return err
		}
	}

	if c.ListenAddr == "" {
		return fmt.Errorf("missing listen address for server")
	}

	if _, err := netutil.ParseTrustedProxies(c.TrustedProxies); err != nil {
		return err
	}

	if c.InvoiceBatchSize <= 0 {
		return fmt.Errorf("invoice batch size must be greater than 0")
	}

	if c.WriteTimeout < 0 {
		return fmt.Errorf("writetimeout must not be negative, use 0s " +
			"to disable it")
	}
	if c.WriteStallTimeout < 0 {
		return fmt.Errorf("writestalltimeout must not be negative, " +
			"use 0s to disable it")
	}
	if c.BackendCertTimeout < 0 {
		return fmt.Errorf("backendcerttimeout must not be negative, " +
			"use 0s to wait forever")
	}

	if c.MaxConcurrentChallenges < 0 {
		return fmt.Errorf("maxconcurrentchallenges must not be " +
			"negative")
	}
	if c.WsPingInterval < 0 {
		return fmt.Errorf("wspinginterval must not be negative")
	}
	if c.WsPongWait < 0 {
		return fmt.Errorf("wspongwait must not be negative")
	}
	if c.WsPingInterval > 0 && c.WsPongWait >= c.WsPingInterval {
		return fmt.Errorf("wspongwait (%v) must be less than "+
			"wspinginterval (%v)", c.WsPongWait,
			c.WsPingInterval)
	}

	if c.Admin != nil && c.Admin.ListenAddr != "" {
		err := validateAdminListen(c.Admin.ListenAddr, c.ListenAddr)
		if err != nil {
			return err
		}
	}

	if c.Admin != nil && c.Admin.DashboardListen != "" {
		err := validateDashboardListen(
			c.Admin.DashboardListen,
			c.Admin.DashboardAllowNonLoopback,
		)
		if err != nil {
			return err
		}
	}

	// Strict verification honours a token only once it has seen the
	// token's invoice settle, which needs the invoices tracked.
	if c.Admin != nil && c.Admin.Enabled && c.Admin.SkipInvoiceTracking &&
		c.StrictVerify {

		return fmt.Errorf("admin.skipinvoicetracking cannot be set " +
			"with strictverify, which needs invoice tracking")
	}

	return nil
}

// DefaultSqliteConfig returns the default configuration for a sqlite backend.
func DefaultSqliteConfig() *aperturedb.SqliteConfig {
	return &aperturedb.SqliteConfig{
		SkipMigrations:   false,
		DatabaseFileName: defaultSqliteDatabasePath,
	}
}

// NewConfig initializes a new Config variable.
func NewConfig() *Config {
	return &Config{
		DatabaseBackend: "etcd",
		Etcd:            &EtcdConfig{},
		Sqlite:          DefaultSqliteConfig(),
		Postgres:        &aperturedb.PostgresConfig{},
		Authenticator: &AuthConfig{
			MPPChallengeExpiry: auth.DefaultChallengeExpiry,
		},
		Tor:                     &TorConfig{},
		HashMail:                &HashMailConfig{},
		Prometheus:              &PrometheusConfig{},
		Admin:                   &AdminConfig{},
		IdleTimeout:             defaultIdleTimeout,
		ReadTimeout:             defaultReadTimeout,
		WriteTimeout:            defaultWriteTimeout,
		WriteStallTimeout:       defaultWriteStallTimeout,
		BackendCertTimeout:      defaultBackendCertTimeout,
		WsPingInterval:          defaultWsPingInterval,
		WsPongWait:              defaultWsPongWait,
		InvoiceBatchSize:        defaultInvoiceBatchSize,
		Logging:                 build.DefaultLogConfig(),
		Blocklist:               []string{},
		StrictVerify:            defaultStrictVerify,
		ChallengeRateLimit:      proxy.DefaultChallengeRateLimitConfig(),
		MaxConcurrentChallenges: defaultMaxConcurrentChallenges,
	}
}

// renamedConfigKeys lists config file keys that aperture does not read, with
// the documented key that replaces each.
var renamedConfigKeys = []struct {
	oldKey string
	newKey string
}{
	{oldKey: "sqlite.databasefilename", newKey: "sqlite.dbfile"},
	{
		oldKey: "postgres.maxopenconnections",
		newKey: "postgres.maxconnections",
	},
	{oldKey: "postgres.requireSSL", newKey: "postgres.requiressl"},
	{oldKey: "admin.corsorigins", newKey: "admin.corsorigin"},
}

// checkRenamedConfigKeys returns an error if the config file uses a key from
// renamedConfigKeys, instead of silently ignoring it.
func checkRenamedConfigKeys(configFile []byte) error {
	var sections map[string]any
	if err := yaml.Unmarshal(configFile, &sections); err != nil {
		return err
	}

	for _, renamed := range renamedConfigKeys {
		name, key, _ := strings.Cut(renamed.oldKey, ".")
		section, ok := sections[name].(map[string]any)
		if !ok {
			continue
		}

		if _, ok := section[key]; ok {
			return fmt.Errorf("config key %s is not read, use %s "+
				"instead", renamed.oldKey, renamed.newKey)
		}
	}

	return nil
}

// sqliteFilePath returns the file that SQLite opens for the database name
// dbFile, which is a plain path, :memory: or a file: URI. It returns false if
// the database is not kept in a file.
func sqliteFilePath(dbFile string) (string, bool) {
	if dbFile == ":memory:" {
		return "", false
	}

	uri, ok := strings.CutPrefix(dbFile, "file:")
	if !ok {
		return dbFile, true
	}

	uri, _, _ = strings.Cut(uri, "#")
	path, rawQuery, _ := strings.Cut(uri, "?")
	query, err := url.ParseQuery(rawQuery)
	if err == nil && query.Get("mode") == "memory" {
		return "", false
	}

	// An authority, which SQLite only accepts empty or as localhost, comes
	// before the path in file://localhost/path and file:///path.
	if rest, ok := strings.CutPrefix(path, "//"); ok {
		if i := strings.Index(rest, "/"); i >= 0 {
			path = rest[i:]
		} else {
			path = ""
		}
	}

	if unescaped, err := url.PathUnescape(path); err == nil {
		path = unescaped
	}
	if path == "" || path == ":memory:" {
		return "", false
	}

	return path, true
}

// checkSqliteDatabaseMoved returns an error if dbFile does not exist while a
// database exists at defaultPath. Earlier versions ignored sqlite.dbfile in the
// config file, so opening dbFile would start an empty database and lose the
// secrets of every L402 issued so far. A database that is not kept in a file
// is never refused.
func checkSqliteDatabaseMoved(dbFile, defaultPath string) error {
	dbFile, ok := sqliteFilePath(dbFile)
	if !ok {
		return nil
	}

	if filepath.Clean(dbFile) == filepath.Clean(defaultPath) {
		return nil
	}

	if fileExists(dbFile) || !fileExists(defaultPath) {
		return nil
	}

	return fmt.Errorf("sqlite database %s does not exist, but one exists "+
		"at the default path %s, where versions that ignored "+
		"sqlite.dbfile in the config file kept it: stop aperture and "+
		"move it together with its -wal and -shm files to %s, or "+
		"unset sqlite.dbfile to keep using it", dbFile, defaultPath,
		dbFile)
}

// sharesChallengeBucket reports whether the challenge limiter is likely to put
// every client into one bucket: it is enabled, no proxy is trusted, and the
// server listens only on a loopback address, which means every connection
// comes from a reverse proxy on this host.
func (c *Config) sharesChallengeBucket() bool {
	rl := c.ChallengeRateLimit
	if rl == nil || rl.Requests == 0 || len(c.TrustedProxies) > 0 {
		return false
	}

	host, _, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		host = c.ListenAddr
	}
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

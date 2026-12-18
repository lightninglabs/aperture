package aperture

import (
	"context"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/proxy"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestMPPChallengeExpiryConfig verifies the default, and that the expiry is
// only checked, and bounded, when MPP is enabled.
func TestMPPChallengeExpiryConfig(t *testing.T) {
	require.Equal(
		t, 15*time.Minute, NewConfig().Authenticator.MPPChallengeExpiry,
	)

	cfg := &AuthConfig{EnableMPP: true, Network: "regtest"}
	for _, d := range []time.Duration{0, -time.Hour, 366 * 24 * time.Hour} {
		cfg.MPPChallengeExpiry = d
		require.ErrorContains(t, cfg.validate(), "challenge expiry")
	}

	// 30 days passes the expiry check, so any error is about the unrelated
	// backend fields rather than the expiry.
	cfg.MPPChallengeExpiry = 720 * time.Hour
	if err := cfg.validate(); err != nil {
		require.NotContains(t, err.Error(), "challenge expiry")
	}
}

// TestNanoAuthConfig verifies that the Nano charge options are only accepted
// together with MPP, and that each one is checked at startup.
func TestNanoAuthConfig(t *testing.T) {
	const account = "nano_3t6k35gi95xu6tergt6p69ck76ogmitsa8mnijtpxm9fkcm736xtoncuohr3"

	newCfg := func() *AuthConfig {
		return &AuthConfig{
			EnableMPP:          true,
			MPPChallengeExpiry: 15 * time.Minute,
			Network:            "regtest",
			NanoAccount:        account,
			NanoNodeURL:        "https://rpc.example.com",
			NanoRawPerSat:      "1000000000000000000000",
		}
	}

	// A good Nano section leaves only errors about the unrelated backend
	// fields.
	if err := newCfg().validate(); err != nil {
		require.NotContains(t, err.Error(), "nano")
	}

	cfg := newCfg()
	cfg.EnableMPP = false
	require.ErrorContains(t, cfg.validate(), "nanoaccount requires enablempp")

	cfg = newCfg()
	cfg.NanoAccount = account[:64] + "1"
	require.ErrorContains(t, cfg.validate(), "nanoaccount")

	for _, rate := range []string{"", "0", "-5", "1.5", "abc"} {
		cfg = newCfg()
		cfg.NanoRawPerSat = rate
		require.ErrorContains(t, cfg.validate(), "nanorawpersat", rate)
	}

	for _, u := range []string{"", "http://rpc.example.com",
		"https://127.0.0.1:7076"} {

		cfg = newCfg()
		cfg.NanoNodeURL = u
		require.Error(t, cfg.validate(), u)
	}

	// A local node is allowed once the operator opts in.
	cfg = newCfg()
	cfg.NanoNodeURL = "http://127.0.0.1:7076"
	cfg.NanoAllowPrivateNode = true
	if err := cfg.validate(); err != nil {
		require.NotContains(t, err.Error(), "nano")
	}

	var parsed Config
	require.NoError(t, yaml.Unmarshal([]byte(
		"authenticator:\n  nanoaccount: "+account+
			"\n  nanonodeurl: https://rpc.example.com\n"+
			"  nanorawpersat: \"1000\"\n",
	), &parsed))
	require.Equal(t, account, parsed.Authenticator.NanoAccount)
	require.Equal(t, "1000", parsed.Authenticator.NanoRawPerSat)
}

// stubChargeStore is a charge store that records nothing, enough to build an
// authenticator.
type stubChargeStore struct{}

func (stubChargeStore) ConsumeCharge(context.Context, lntypes.Hash, string,
	time.Time) (bool, error) {

	return true, nil
}

func (stubChargeStore) PruneConsumedCharges(context.Context,
	time.Time) (int64, error) {

	return 0, nil
}

// TestNewNanoAuthenticator checks that the auth config is turned into a Nano
// charge authenticator that offers the configured account.
func TestNewNanoAuthenticator(t *testing.T) {
	cfg := &AuthConfig{
		NanoAccount:   "nano_3t6k35gi95xu6tergt6p69ck76ogmitsa8mnijtpxm9fkcm736xtoncuohr3",
		NanoNodeURL:   "https://rpc.example.com",
		NanoRawPerSat: "1000",
	}

	nanoAuth, err := newNanoAuthenticator(
		cfg, "realm", []byte("secret"), stubChargeStore{},
	)
	require.NoError(t, err)
	require.Equal(t, auth.AuthSchemeMPP, nanoAuth.Scheme())

	header, err := nanoAuth.FreshChallengeHeader(
		context.Background(), "svc", 10,
	)
	require.NoError(t, err)
	require.Contains(t, header.Get("WWW-Authenticate"), `method="nano"`)

	cfg.NanoNodeURL = "https://10.0.0.1"
	_, err = newNanoAuthenticator(
		cfg, "realm", []byte("secret"), stubChargeStore{},
	)
	require.Error(t, err)
}

// TestTrustedProxiesConfig checks that trustedproxies is validated at startup,
// so a typo is an error rather than a silently untrusted proxy, and that the
// yaml key is read.
func TestTrustedProxiesConfig(t *testing.T) {
	newCfg := func(proxies ...string) *Config {
		cfg := NewConfig()
		cfg.ListenAddr = "127.0.0.1:8081"
		cfg.Authenticator.Disable = true
		cfg.TrustedProxies = proxies

		return cfg
	}

	require.NoError(t, newCfg().validate())
	require.NoError(t, newCfg("127.0.0.1", "10.0.0.0/8", "::1").validate())

	for _, bad := range []string{
		"not-an-ip", "10.0.0.0/33", "10.0.0.1/", "", "1.2.3",
	} {
		require.ErrorContains(
			t, newCfg(bad).validate(), "trusted proxy", bad,
		)
	}

	var cfg Config
	require.NoError(t, yaml.Unmarshal(
		[]byte("trustedproxies:\n  - 127.0.0.1\n  - 10.0.0.0/8\n"), &cfg,
	))
	require.Equal(t, []string{"127.0.0.1", "10.0.0.0/8"}, cfg.TrustedProxies)
}

// TestSharesChallengeBucket checks when the startup warning about a shared
// challenge bucket fires.
func TestSharesChallengeBucket(t *testing.T) {
	tests := []struct {
		name    string
		listen  string
		proxies []string
		limit   *proxy.ChallengeRateLimitConfig
		warn    bool
	}{
		{"loopback v4", "127.0.0.1:8000", nil, nil, true},
		{"loopback v4 range", "127.1.2.3:8000", nil, nil, true},
		{"loopback v6", "[::1]:8000", nil, nil, true},
		{"localhost", "localhost:8000", nil, nil, true},
		{"public listen", "0.0.0.0:8081", nil, nil, false},
		{"trusted set", "127.0.0.1:8000", []string{"127.0.0.1"}, nil, false},
		{
			"limiter off", "127.0.0.1:8000", nil,
			&proxy.ChallengeRateLimitConfig{}, false,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := NewConfig()
			cfg.ListenAddr = test.listen
			cfg.TrustedProxies = test.proxies
			if test.limit != nil {
				cfg.ChallengeRateLimit = test.limit
			}
			require.Equal(t, test.warn, cfg.sharesChallengeBucket())
		})
	}
}

package proxy

import (
	"net/http/httptest"
	"testing"

	"github.com/lightninglabs/aperture/auth"
	"github.com/stretchr/testify/require"
)

// TestExpandHeaderEnv makes sure ${NAME} environment references in service
// header values are expanded at startup, and that a reference to an unset
// variable fails rather than substituting an empty string.
func TestExpandHeaderEnv(t *testing.T) {
	t.Setenv("APERTURE_TEST_KEY", "s3cret")

	tests := []struct {
		name     string
		value    string
		expected string
		errRegex string
	}{{
		name:     "no reference passes through",
		value:    "application/json",
		expected: "application/json",
	}, {
		name:     "bare reference",
		value:    "${APERTURE_TEST_KEY}",
		expected: "s3cret",
	}, {
		name:     "reference composes with a literal prefix",
		value:    "Bearer ${APERTURE_TEST_KEY}",
		expected: "Bearer s3cret",
	}, {
		name:     "unset variable fails",
		value:    "Bearer ${APERTURE_TEST_UNSET}",
		errRegex: "APERTURE_TEST_UNSET.*not set",
	}, {
		name:     "unbraced dollar is left alone",
		value:    "cost is $5",
		expected: "cost is $5",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			expanded, err := expandHeaderEnv(tc.value)
			if tc.errRegex != "" {
				require.ErrorContains(
					t, err, "APERTURE_TEST_UNSET",
				)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.expected, expanded)
		})
	}
}

// TestPrepareServicesHeaderEnv makes sure prepareServices applies the
// environment expansion to every configured header value.
func TestPrepareServicesHeaderEnv(t *testing.T) {
	t.Setenv("APERTURE_TEST_KEY", "s3cret")

	service := &Service{
		Name:       "test",
		HostRegexp: ".*",
		Headers: map[string]string{
			"Authorization": "Bearer ${APERTURE_TEST_KEY}",
			"X-Static":      "unchanged",
		},
	}
	require.NoError(t, prepareServices([]*Service{service}))
	require.Equal(t, "Bearer s3cret", service.Headers["Authorization"])
	require.Equal(t, "unchanged", service.Headers["X-Static"])

	missing := &Service{
		Name:       "test",
		HostRegexp: ".*",
		Headers: map[string]string{
			"Authorization": "Bearer ${APERTURE_TEST_UNSET}",
		},
	}
	require.ErrorContains(
		t, prepareServices([]*Service{missing}),
		"APERTURE_TEST_UNSET",
	)
}

// TestPrepareServicesAuthLevel checks that service authentication levels are
// normalized and rejected consistently for every configuration source.
func TestPrepareServicesAuthLevel(t *testing.T) {
	t.Parallel()

	service := &Service{Name: "test", Auth: "ON"}
	require.NoError(t, prepareServices([]*Service{service}))
	require.Equal(t, auth.Level("on"), service.Auth)

	service = &Service{Name: "test", Auth: "none"}
	require.ErrorContains(
		t, prepareServices([]*Service{service}), "invalid auth level",
	)
}

// TestPrepareServicesAuthScheme checks that a service's payment scheme is
// normalized, and that a value that is not one of the known schemes is
// rejected rather than matched by substring.
func TestPrepareServicesAuthScheme(t *testing.T) {
	t.Parallel()

	for _, scheme := range []string{"", "l402", "mpp", "l402+mpp"} {
		service := &Service{Name: "test", AuthScheme: scheme}
		require.NoError(t, prepareServices([]*Service{service}))
		require.Equal(t, scheme, service.AuthScheme)
	}

	service := &Service{Name: "test", AuthScheme: "L402"}
	require.NoError(t, prepareServices([]*Service{service}))
	require.Equal(t, auth.AuthSchemeL402, service.AuthScheme)

	// The order and spacing are fixed too, so each scheme has one name.
	for _, scheme := range []string{
		"l402-only", "mppx", "lsat", "mpp+", "mpp+l402", " l402",
		"l402 ", "l402,mpp",
	} {
		service := &Service{Name: "test", AuthScheme: scheme}
		require.ErrorContains(
			t, prepareServices([]*Service{service}),
			"invalid authscheme", scheme,
		)
	}
}

// TestPrepareServicesName checks that a service name which could share token
// names with another service's dynamic-price resources is rejected.
func TestPrepareServicesName(t *testing.T) {
	t.Parallel()

	service := &Service{Name: "svc-admin"}
	require.NoError(t, prepareServices([]*Service{service}))

	service = &Service{Name: "svc/admin"}
	require.ErrorContains(
		t, prepareServices([]*Service{service}), "invalid service name",
	)

	// A name containing '=' could not be read back from a capabilities
	// caveat's condition.
	service = &Service{Name: "svc=admin"}
	require.ErrorContains(
		t, prepareServices([]*Service{service}), "invalid service name",
	)
}

// TestDirectorOverwritesClientHeaders makes sure a configured service header
// replaces the client's value outright rather than being appended after it. A
// client's own Authorization (the L402 header itself) must not shadow the
// configured upstream credential.
func TestDirectorOverwritesClientHeaders(t *testing.T) {
	service := &Service{
		Name:       "test",
		Address:    "upstream.example.com",
		Protocol:   "https",
		HostRegexp: ".*",
		Headers: map[string]string{
			"Authorization": "Bearer upstream-key",
		},
	}
	require.NoError(t, prepareServices([]*Service{service}))

	direct := director([]*Service{service})

	req := httptest.NewRequest("POST", "http://gateway/v1/foo", nil)
	req.Header.Set("Authorization", "L402 macaroon:preimage")

	direct(req)

	require.Equal(
		t, []string{"Bearer upstream-key"},
		req.Header.Values("Authorization"),
	)
	require.Equal(t, "upstream.example.com", req.Host)
	require.Equal(t, "https", req.URL.Scheme)
}

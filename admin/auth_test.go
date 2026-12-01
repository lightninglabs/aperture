package admin

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon.v2"
)

func TestMacaroonInterceptor(t *testing.T) {
	t.Parallel()

	rootKey := []byte("test-root-key-for-admin-macaroon")

	// Generate a valid macaroon.
	mac, err := GenerateAdminMacaroon(rootKey)
	require.NoError(t, err)

	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)
	macHex := hex.EncodeToString(macBytes)

	interceptor := MacaroonInterceptor(rootKey)
	authedInfo := &grpc.UnaryServerInfo{
		FullMethod: "/adminrpc.Admin/ListServices",
	}

	handler := func(ctx context.Context, req interface{}) (
		interface{}, error) {

		return "ok", nil
	}

	// Test with valid macaroon.
	md := metadata.Pairs(macaroonMetadataKey, macHex)
	ctx := metadata.NewIncomingContext(context.Background(), md)

	resp, err := interceptor(ctx, nil, authedInfo, handler)
	require.NoError(t, err)
	require.Equal(t, "ok", resp)

	// Test with missing metadata.
	_, err = interceptor(context.Background(), nil, authedInfo, handler)
	require.Error(t, err)
	s, ok := status.FromError(err)
	require.True(t, ok)
	require.Equal(t, codes.Unauthenticated, s.Code())

	// Test with missing macaroon key.
	md = metadata.Pairs("other-key", "value")
	ctx = metadata.NewIncomingContext(context.Background(), md)
	_, err = interceptor(ctx, nil, authedInfo, handler)
	require.Error(t, err)
	s, _ = status.FromError(err)
	require.Equal(t, codes.Unauthenticated, s.Code())

	// Test with invalid hex.
	md = metadata.Pairs(macaroonMetadataKey, "not-hex!")
	ctx = metadata.NewIncomingContext(context.Background(), md)
	_, err = interceptor(ctx, nil, authedInfo, handler)
	require.Error(t, err)
	s, _ = status.FromError(err)
	require.Equal(t, codes.Unauthenticated, s.Code())

	// Test with wrong root key.
	wrongInterceptor := MacaroonInterceptor([]byte("wrong-key-wrong-key-wrong-key!!"))
	md = metadata.Pairs(macaroonMetadataKey, macHex)
	ctx = metadata.NewIncomingContext(context.Background(), md)
	_, err = wrongInterceptor(ctx, nil, authedInfo, handler)
	require.Error(t, err)
	s, _ = status.FromError(err)
	require.Equal(t, codes.Unauthenticated, s.Code())

	// Test that health endpoint bypasses authentication.
	healthInfo := &grpc.UnaryServerInfo{
		FullMethod: "/adminrpc.Admin/GetHealth",
	}
	resp, err = interceptor(
		context.Background(), nil, healthInfo, handler,
	)
	require.NoError(t, err)
	require.Equal(t, "ok", resp)
}

func TestGenerateAndWriteReadMacaroon(t *testing.T) {
	t.Parallel()

	rootKey := []byte("another-test-root-key-32-bytes!")

	mac, err := GenerateAdminMacaroon(rootKey)
	require.NoError(t, err)
	require.NotNil(t, mac)

	// Verify the macaroon can be verified with the root key.
	err = mac.Verify(rootKey, nil, nil)
	require.NoError(t, err)

	// Write and read roundtrip.
	tmpDir := t.TempDir()
	macPath := filepath.Join(tmpDir, "test.macaroon")

	err = WriteAdminMacaroon(mac, macPath)
	require.NoError(t, err)

	// Verify file exists with correct permissions.
	info, err := os.Stat(macPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())

	// Read it back.
	readMac, err := ReadAdminMacaroon(macPath)
	require.NoError(t, err)

	// Verify the read macaroon matches.
	err = readMac.Verify(rootKey, nil, nil)
	require.NoError(t, err)

	origBytes, err := mac.MarshalBinary()
	require.NoError(t, err)
	readBytes, err := readMac.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, origBytes, readBytes)
}

// TestMacaroonInterceptorCaveats makes sure a macaroon with a caveat is
// refused, whether or not it was signed with the root key. The admin macaroon
// has no caveats, and there is nothing to check a caveat against.
func TestMacaroonInterceptorCaveats(t *testing.T) {
	t.Parallel()

	rootKey := []byte("test-root-key-for-admin-macaroon")
	otherKey := []byte("some-other-key-not-the-root-key!")

	firstParty := func(t *testing.T, mac *macaroon.Macaroon) {
		require.NoError(t, mac.AddFirstPartyCaveat([]byte("a = b")))
	}
	thirdParty := func(t *testing.T, mac *macaroon.Macaroon) {
		require.NoError(t, mac.AddThirdPartyCaveat(
			[]byte("third-party-root-key"), []byte("caveat id"),
			"elsewhere",
		))
	}

	testCases := []struct {
		name      string
		rootKey   []byte
		version   macaroon.Version
		addCaveat func(*testing.T, *macaroon.Macaroon)
	}{{
		name:      "first party, another key",
		rootKey:   otherKey,
		version:   macaroon.LatestVersion,
		addCaveat: firstParty,
	}, {
		name:      "first party, root key",
		rootKey:   rootKey,
		version:   macaroon.LatestVersion,
		addCaveat: firstParty,
	}, {
		name:      "first party, root key, v1",
		rootKey:   rootKey,
		version:   macaroon.V1,
		addCaveat: firstParty,
	}, {
		name:      "third party, another key",
		rootKey:   otherKey,
		version:   macaroon.LatestVersion,
		addCaveat: thirdParty,
	}, {
		name:      "third party, root key",
		rootKey:   rootKey,
		version:   macaroon.LatestVersion,
		addCaveat: thirdParty,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mac, err := macaroon.New(
				tc.rootKey, []byte(adminMacaroonID),
				adminMacaroonLocation, tc.version,
			)
			require.NoError(t, err)
			tc.addCaveat(t, mac)

			macBytes, err := mac.MarshalBinary()
			require.NoError(t, err)

			requireRefused(t, rootKey, hex.EncodeToString(macBytes))
		})
	}
}

// TestMacaroonInterceptorLength makes sure a macaroon value that is longer
// than the limit is refused, and that the admin macaroon is well below the
// limit.
func TestMacaroonInterceptorLength(t *testing.T) {
	t.Parallel()

	// A request without a valid macaroon must not be able to make the
	// server parse a large value, so the limit has to stay small.
	require.Equal(t, 1024, maxMacaroonHexLen)

	rootKey := []byte("test-root-key-for-admin-macaroon")

	mac, err := GenerateAdminMacaroon(rootKey)
	require.NoError(t, err)
	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)
	macHex := hex.EncodeToString(macBytes)
	require.Less(t, len(macHex), maxMacaroonHexLen/2)

	// The library ignores bytes after the signature, so the valid
	// macaroon followed by zero bytes passes the signature check. Only
	// the length check can refuse it.
	padTo := func(length int) string {
		return macHex + strings.Repeat("0", length-len(macHex))
	}

	// A value of exactly the limit is still decoded.
	ctx := metadata.NewIncomingContext(
		context.Background(), metadata.Pairs(
			macaroonMetadataKey, padTo(maxMacaroonHexLen),
		),
	)
	require.NoError(t, verifyMacaroon(ctx, rootKey))

	// The next longer valid hex string is refused, and so is a much
	// longer one.
	requireRefused(t, rootKey, padTo(maxMacaroonHexLen+2))
	requireRefused(t, rootKey, padTo(4*maxMacaroonHexLen))
}

// requireRefused asserts that both interceptors refuse the given macaroon
// metadata value and do not call the handler.
func requireRefused(t *testing.T, rootKey []byte, macHex string) {
	t.Helper()

	ctx := metadata.NewIncomingContext(
		context.Background(),
		metadata.Pairs(macaroonMetadataKey, macHex),
	)

	_, err := MacaroonInterceptor(rootKey)(
		ctx, nil, &grpc.UnaryServerInfo{
			FullMethod: "/adminrpc.Admin/ListServices",
		},
		func(context.Context, interface{}) (interface{}, error) {
			t.Error("unary handler called")
			return nil, nil
		},
	)
	require.Equal(t, codes.Unauthenticated, status.Code(err))

	err = MacaroonStreamInterceptor(rootKey)(
		nil, &ctxServerStream{ctx: ctx}, &grpc.StreamServerInfo{
			FullMethod: "/adminrpc.Admin/SomeStream",
		},
		func(interface{}, grpc.ServerStream) error {
			t.Error("stream handler called")
			return nil
		},
	)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
}

// ctxServerStream is a grpc.ServerStream that only has a context.
type ctxServerStream struct {
	grpc.ServerStream

	ctx context.Context
}

// Context returns the stream's context.
func (s *ctxServerStream) Context() context.Context {
	return s.ctx
}

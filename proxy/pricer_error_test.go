package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// knownModel is the only model the test price server prices.
const knownModel = "known-model"

// startMeterd serves a meterd price server on a local port and returns its
// address, so the proxy talks to it through the real gRPC pricer.
func startMeterd(t *testing.T) string {
	t.Helper()

	server, err := meterd.NewServer(&meterd.Config{
		// The config requires a listen address, but the server is
		// served on the listener below, not through Start.
		ListenAddr:   "127.0.0.1:0",
		BundleTokens: 1000,
		DefaultModel: knownModel,
		Models: map[string]*meterd.ModelConfig{
			knownModel: {
				InputMsatPerToken:  1000,
				OutputMsatPerToken: 2000,
			},
		},
	})
	require.NoError(t, err)
	t.Cleanup(server.Stop)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	pricesrpc.RegisterPricesServer(grpcServer, server)
	go func() {
		_ = grpcServer.Serve(listener)
	}()
	t.Cleanup(grpcServer.Stop)

	return listener.Addr().String()
}

// newChatRequest builds a chat completion request for the given model.
func newChatRequest(model string) *http.Request {
	body := `{"model":` + strconv.Quote(model) +
		`,"messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(body),
	)
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.0.2.1:1234"

	return r
}

// TestUnknownModelIsBadRequest checks that a request naming a model the price
// server does not price is answered with a 400 that says so, rather than a
// 500, while a price server that cannot be reached still gives a 500.
func TestUnknownModelIsBadRequest(t *testing.T) {
	addr := startMeterd(t)

	newProxyWithAuth := func(t *testing.T, grpcAddr string,
		authLevel auth.Level) *Proxy {

		service := &Service{Auth: authLevel}
		service.DynamicPrice = pricer.Config{
			Enabled:     true,
			GRPCAddress: grpcAddr,
			Insecure:    true,
		}
		p, _ := newPublicAuthProxy(
			t, service,
			&publicAuthRecorder{scheme: auth.AuthSchemeL402},
		)

		return p
	}
	newProxy := func(t *testing.T, grpcAddr string) *Proxy {
		return newProxyWithAuth(t, grpcAddr, "on")
	}

	t.Run("known model is challenged", func(t *testing.T) {
		p := newProxy(t, addr)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, newChatRequest(knownModel))

		require.Equal(t, http.StatusPaymentRequired, w.Code)
	})

	t.Run("unknown model is a bad request", func(t *testing.T) {
		p := newProxy(t, addr)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, newChatRequest("no-such-model"))

		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(
			t, w.Body.String(), `unknown model "no-such-model"`,
		)
	})

	t.Run("unknown model after the freebies", func(t *testing.T) {
		// The one free request is served without a price. The next one
		// asks the price server, which rejects the model.
		p := newProxyWithAuth(t, addr, "freebie 1")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, newChatRequest("no-such-model"))
		require.Equal(t, http.StatusNoContent, w.Code)

		w = httptest.NewRecorder()
		p.ServeHTTP(w, newChatRequest("no-such-model"))
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(
			t, w.Body.String(), `unknown model "no-such-model"`,
		)
	})

	t.Run("unreachable price server is an error", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closedAddr := listener.Addr().String()
		require.NoError(t, listener.Close())

		p := newProxy(t, closedAddr)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, newChatRequest("no-such-model"))

		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.Contains(
			t, w.Body.String(), "failure fetching resource price",
		)
	})
}

// TestMeteredUnknownModelIsBadRequest checks that a paid bundle used for a
// model the price server does not price is answered with a 400, rather than a
// 500: meterd denies the request without a price, and the price lookup that
// follows rejects the model.
func TestMeteredUnknownModelIsBadRequest(t *testing.T) {
	addr := startMeterd(t)
	ctx := context.Background()

	grpcPricer, err := pricer.NewGRPCPricer(&pricer.Config{
		GRPCAddress: addr,
		Insecure:    true,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, grpcPricer.Close())
	})

	svc := &Service{Name: "inference"}
	svc.DynamicPrice.Enabled = true
	svc.DynamicPrice.Metered = true
	svc.pricer = grpcPricer

	// Book a bundle for the known model under a real L402 token ID.
	mac, tokenID := newTestMacaroon(t)
	price, err := grpcPricer.GetPrice(ctx, newChatRequest(knownModel))
	require.NoError(t, err)
	require.NoError(t, grpcPricer.ChallengeMinted(
		ctx, newChatRequest(knownModel), tokenID, svc.Name, price,
	))
	authValue := authHeaderForMacaroon(t, mac)

	p := &Proxy{}

	t.Run("known model is allowed", func(t *testing.T) {
		r := newChatRequest(knownModel)
		r.Header.Set("Authorization", authValue)
		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.True(t, proceed)
	})

	t.Run("unknown model is a bad request", func(t *testing.T) {
		r := newChatRequest("no-such-model")
		r.Header.Set("Authorization", authValue)
		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.False(t, proceed)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(
			t, w.Body.String(), `unknown model "no-such-model"`,
		)
	})

	t.Run("unreadable model is a bad request", func(t *testing.T) {
		// A cut-off body that names the model twice cannot be read
		// with certainty, so meterd rejects it.
		r := httptest.NewRequest(
			http.MethodPost, "http://proxy/v1/chat/completions",
			strings.NewReader(`{"model":"known-model",`+
				`"model":"known-model","messages":[`),
		)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", authValue)
		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.False(t, proceed)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(
			t, w.Body.String(), "unable to determine the request "+
				"model",
		)
	})

	t.Run("unknown token and unreadable model", func(t *testing.T) {
		// meterd denies a token it never booked with the default
		// model's price, so the proxy mints a challenge, and booking
		// it rejects the unreadable model.
		unbooked, _ := newTestMacaroon(t)
		challenge, _ := newTestMacaroon(t)
		p := &Proxy{
			authenticator: &fakeChallengeAuth{t: t, mac: challenge},
		}

		r := httptest.NewRequest(
			http.MethodPost, "http://proxy/v1/chat/completions",
			strings.NewReader(`{"model":"known-model",`+
				`"model":"known-model","messages":[`),
		)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(
			"Authorization", authHeaderForMacaroon(t, unbooked),
		)
		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.False(t, proceed)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(
			t, w.Body.String(), "unable to determine the request "+
				"model",
		)
		require.Empty(t, w.Header().Get("WWW-Authenticate"))
	})
}

// TestSendPricerError checks how a price server error reaches HTTP and gRPC
// clients.
func TestSendPricerError(t *testing.T) {
	t.Parallel()

	rejected := status.Error(codes.InvalidArgument, `unknown model "x"`)
	long := strings.Repeat("m", maxPricerMessage+10)

	tests := []struct {
		name       string
		err        error
		grpc       bool
		wantStatus int
		wantCode   codes.Code
		wantInfo   string
	}{{
		name:       "rejected request, HTTP client",
		err:        rejected,
		wantStatus: http.StatusBadRequest,
		wantInfo:   `invalid request: unknown model "x"`,
	}, {
		name:       "rejected request, gRPC client",
		err:        rejected,
		grpc:       true,
		wantStatus: http.StatusOK,
		wantCode:   codes.InvalidArgument,
		wantInfo:   `invalid request: unknown model "x"`,
	}, {
		name: "wrapped rejection",
		err: fmt.Errorf("error notifying pricer of minted challenge "+
			"for token abcd: %w", rejected),
		wantStatus: http.StatusBadRequest,
		wantInfo:   `invalid request: unknown model "x"`,
	}, {
		name:       "long rejection is cut",
		err:        status.Error(codes.InvalidArgument, long),
		wantStatus: http.StatusBadRequest,
		wantInfo: "invalid request: " + long[:maxPricerMessage] +
			"...",
	}, {
		name: "rejection with special characters, gRPC client",
		err: status.Error(
			codes.InvalidArgument, `unknown model "50%-日本"`,
		),
		grpc:       true,
		wantStatus: http.StatusOK,
		wantCode:   codes.InvalidArgument,
		wantInfo:   `invalid request: unknown model "50%-日本"`,
	}, {
		name:       "unavailable price server",
		err:        status.Error(codes.Unavailable, "down"),
		wantStatus: http.StatusInternalServerError,
		wantInfo:   "failure",
	}, {
		name: "unavailable price server, gRPC client",
		err:  status.Error(codes.Unavailable, "down"),
		grpc: true,
		// gRPC clients always get 200 with the status in a header.
		wantStatus: http.StatusOK,
		wantCode:   codes.Internal,
		wantInfo:   "failure",
	}, {
		name:       "plain error",
		err:        errors.New("boom"),
		wantStatus: http.StatusInternalServerError,
		wantInfo:   "failure",
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest(http.MethodPost, "/", nil)
			if tc.grpc {
				r.Header.Set(hdrContentType, hdrTypeGrpc)
			}
			w := httptest.NewRecorder()
			sendPricerError(w, r, tc.err, "failure")

			require.Equal(t, tc.wantStatus, w.Code)
			if tc.grpc {
				require.Equal(
					t, strconv.Itoa(int(tc.wantCode)),
					w.Header().Get(hdrGrpcStatus),
				)
				// The header is percent-encoded; it must be
				// plain printable ASCII and decode back to the
				// reason.
				encoded := w.Header().Get(hdrGrpcMessage)
				for _, c := range []byte(encoded) {
					require.True(t, c >= ' ' && c <= '~')
				}
				decoded, err := url.PathUnescape(encoded)
				require.NoError(t, err)
				require.Equal(t, tc.wantInfo, decoded)

				return
			}
			require.Equal(
				t, tc.wantInfo,
				strings.TrimSpace(w.Body.String()),
			)

			// A browser client can only read the reason of a 400
			// that allows its origin.
			if tc.wantStatus == http.StatusBadRequest {
				require.Equal(
					t, "*", w.Header().Get(
						"Access-Control-Allow-Origin",
					),
				)
			}
		})
	}
}

package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	// harnessBundleTokens is the size of the bundle the metered harness
	// books, large enough that no test request is clamped by it.
	harnessBundleTokens = 100_000

	// harnessMaxTokens is the max_tokens of the harness's chat requests,
	// the completion part of their reservation and settle estimate.
	harnessMaxTokens = 50
)

// meteredHarness is a real proxy in front of a test backend, metering through
// the real gRPC pricer against a real meterd price server.
type meteredHarness struct {
	proxy         *Proxy
	service       *Service
	authenticator *publicAuthRecorder
	store         *meterd.JSONStore
	token         publicAuthToken

	// backendHits counts the requests that reached the backend.
	backendHits atomic.Int32
}

// newMeteredHarness starts meterd, a backend answering with handler and a
// proxy for a metered service in front of it, and books a bundle of the known
// model for the harness's token.
func newMeteredHarness(t *testing.T,
	handler http.HandlerFunc) *meteredHarness {

	t.Helper()

	h := &meteredHarness{}

	store, err := meterd.NewJSONStore(meterd.JSONStoreConfig{})
	require.NoError(t, err)
	h.store = store

	server, err := meterd.NewServer(&meterd.Config{
		ListenAddr:   "127.0.0.1:0",
		BundleTokens: harnessBundleTokens,
		DefaultModel: knownModel,
		Models: map[string]*meterd.ModelConfig{
			knownModel: {
				InputMsatPerToken:  1000,
				OutputMsatPerToken: 2000,
			},
		},
	}, meterd.WithStore(store))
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

	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			h.backendHits.Add(1)
			handler(w, r)
		},
	))
	t.Cleanup(backend.Close)

	h.token = newPublicAuthToken(t, 21)
	h.authenticator = &publicAuthRecorder{
		scheme:   auth.AuthSchemeL402,
		accepted: map[l402.TokenID]bool{h.token.id: true},
	}

	service := &Service{
		Name:       "inference",
		Auth:       "on",
		HostRegexp: ".*",
		Address:    strings.TrimPrefix(backend.URL, "http://"),
		Protocol:   "http",
		DynamicPrice: pricer.Config{
			Enabled:     true,
			Metered:     true,
			GRPCAddress: listener.Addr().String(),
			Insecure:    true,
		},
	}
	h.proxy, err = New(h.authenticator, []*Service{service}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, h.proxy.Close())
	})
	h.service = h.proxy.services[0]

	booked, err := store.Book(
		h.token.id.String(), knownModel, harnessBundleTokens, 1500,
	)
	require.NoError(t, err)
	require.True(t, booked)

	return h
}

// serve sends a request with the harness's token to the chat completions
// endpoint through the proxy.
func (h *meteredHarness) serve(method,
	body string) *httptest.ResponseRecorder {

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	r := httptest.NewRequest(
		method, "http://proxy/v1/chat/completions", reader,
	)
	r.RemoteAddr = testRemoteAddr
	r.Header = h.token.header.Clone()
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}

	w := httptest.NewRecorder()
	h.proxy.ServeHTTP(w, r)

	return w
}

// bundle returns the harness token's bundle.
func (h *meteredHarness) bundle(t *testing.T) meterd.Bundle {
	t.Helper()

	bundle, ok := h.store.Get(h.token.id.String())
	require.True(t, ok)

	return bundle
}

// requireUntouched checks that the harness's bundle was neither debited nor
// left with a reservation.
func (h *meteredHarness) requireUntouched(t *testing.T) {
	t.Helper()

	bundle := h.bundle(t)
	require.EqualValues(t, harnessBundleTokens, bundle.RemainingTokens)
	require.Zero(t, bundle.Reserved)
}

// chatBody is a chat request body for the given model JSON value, with a
// max_tokens so its estimates are known.
func chatBody(model string) string {
	return `{"model":` + model + `,"max_tokens":` +
		strconv.Itoa(harnessMaxTokens) + `,` +
		`"messages":[{"role":"user","content":"hi"}]}`
}

// TestMeteredRequestMustNameModel checks that a metered request that names no
// model, or names it under a key a backend may read differently, is refused
// with a 400 before it reaches the backend, and leaves the bundle as it was.
func TestMeteredRequestMustNameModel(t *testing.T) {
	testCases := []struct {
		name   string
		method string
		body   string

		// reason is the refusal's message, if not that the
		// request names no model.
		reason string
	}{{
		name:   "no body",
		method: http.MethodGet,
	}, {
		name:   "no model key",
		method: http.MethodPost,
		body:   `{"messages":[{"role":"user","content":"hi"}]}`,
	}, {
		name:   "null model",
		method: http.MethodPost,
		body:   chatBody(`null`),
	}, {
		name:   "empty model",
		method: http.MethodPost,
		body:   chatBody(`""`),
	}, {
		name:   "model key in other letter case",
		method: http.MethodPost,
		body:   `{"Model":"` + knownModel + `","messages":[]}`,
		reason: ambiguousBodyMessage,
	}, {
		name:   "model key repeated in other letter case",
		method: http.MethodPost,
		body: `{"model":"other-model","MODEL":"` + knownModel +
			`","messages":[]}`,
		reason: ambiguousBodyMessage,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMeteredHarness(t, func(w http.ResponseWriter,
				_ *http.Request) {

				w.WriteHeader(http.StatusOK)
			})

			w := h.serve(tc.method, tc.body)

			reason := tc.reason
			if reason == "" {
				reason = "the request names no model"
			}
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), reason)
			require.Zero(t, h.backendHits.Load())
			require.Zero(t, h.authenticator.challenges)
			h.requireUntouched(t)
		})
	}

	// A request naming the bundle's model is served.
	h := newMeteredHarness(t, func(w http.ResponseWriter,
		_ *http.Request) {

		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":3,`+
			`"completion_tokens":3}}`)
	})
	w := h.serve(http.MethodPost, chatBody(`"`+knownModel+`"`))
	require.Equal(t, http.StatusOK, w.Code)
	require.EqualValues(t, 1, h.backendHits.Load())
}

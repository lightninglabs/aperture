package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		Name:               "inference",
		Auth:               "on",
		HostRegexp:         ".*",
		Address:            strings.TrimPrefix(backend.URL, "http://"),
		Protocol:           "http",
		AuthWhitelistPaths: []string{"^/public/"},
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

// TestMeteredResponseWithoutUsageSettlesAtEstimate checks that a successful
// response with a body but no usage object the price server can read at its
// top level, a complete JSON body included, is debited the request's settle
// estimate, that a usage object nested deeper or followed by more than the
// captured tail counts as none, and that a JSON body with a top-level error
// costs nothing.
func TestMeteredResponseWithoutUsageSettlesAtEstimate(t *testing.T) {
	body := chatBody(`"` + knownModel + `"`)

	// The settle estimate is a prompt token per four body bytes plus
	// max_tokens.
	settle := int64((len(body)+3)/4 + harnessMaxTokens)

	// usage is what the upstream reports: 3 prompt tokens at 1000 msat
	// and 3 completion tokens at 2000 msat, worth 6 bundle tokens at the
	// blended 1500 msat.
	const usage = `"usage":{"prompt_tokens":3,"completion_tokens":3}`

	testCases := []struct {
		name        string
		status      int
		contentType string
		response    string
		debited     int64
	}{{
		name:        "usage object",
		status:      http.StatusOK,
		contentType: "application/json",
		response:    `{"choices":[],` + usage + `}`,
		debited:     6,
	}, {
		name:        "complete JSON body without usage",
		status:      http.StatusOK,
		contentType: "application/json",
		response:    `{"data":[{"b64_json":"aGk="}]}`,
		debited:     settle,
	}, {
		name:        "usage object under other names",
		status:      http.StatusOK,
		contentType: "application/json",
		response: `{"content":[],"usage":{"input_tokens":3,` +
			`"output_tokens":3}}`,
		debited: settle,
	}, {
		name:        "usage object in tool input",
		status:      http.StatusOK,
		contentType: "application/json",
		response: `{"content":[{"type":"tool_use","input":{` +
			usage + `}}],"usage":{"input_tokens":3,` +
			`"output_tokens":3}}`,
		debited: settle,
	}, {
		name:        "usage object in a stream's tool arguments",
		status:      http.StatusOK,
		contentType: "text/event-stream",
		response: `data: {"choices":[{"delta":{"tool_calls":[{` +
			`"function":{"arguments":{` + usage + `}}}]}}]}` +
			"\n\ndata: [DONE]\n\n",
		debited: settle,
	}, {
		name:        "usage object in a stream's last event",
		status:      http.StatusOK,
		contentType: "text/event-stream",
		response: `data: {"choices":[],` + usage + `}` +
			"\n\ndata: [DONE]\n\n",
		debited: 6,
	}, {
		name:        "error at the top level",
		status:      http.StatusOK,
		contentType: "application/json",
		response:    `{"error":{"message":"overloaded"}}`,
	}, {
		name:        "error below the top level",
		status:      http.StatusOK,
		contentType: "application/json",
		response: `{"choices":[{"message":{"error":` +
			`{"message":"x"}}}]}`,
		debited: settle,
	}, {
		name:        "null error at the top level",
		status:      http.StatusOK,
		contentType: "application/json",
		response:    `{"output":[],"error":null}`,
		debited:     settle,
	}, {
		name:        "usage object before more than the tail",
		status:      http.StatusOK,
		contentType: "application/json",
		response: `{` + usage + `,"logprobs":"` +
			strings.Repeat("x", pricer.DefaultUsageTailBytes) +
			`"}`,
		debited: settle,
	}, {
		name:        "created without usage",
		status:      http.StatusCreated,
		contentType: "application/json",
		response:    `{"id":"batch_1","status":"queued"}`,
		debited:     settle,
	}, {
		name:   "no body",
		status: http.StatusNoContent,
	}, {
		name:        "error without usage",
		status:      http.StatusBadRequest,
		contentType: "application/json",
		response:    `{"error":{"message":"bad request"}}`,
	}, {
		name:        "redirect without usage",
		status:      http.StatusMultipleChoices,
		contentType: "application/json",
		response:    `{"choices":[]}`,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMeteredHarness(t, func(w http.ResponseWriter,
				_ *http.Request) {

				if tc.contentType != "" {
					w.Header().Set(
						"Content-Type", tc.contentType,
					)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			})

			w := h.serve(http.MethodPost, body)
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.response, w.Body.String())

			bundle := h.bundle(t)
			require.EqualValues(
				t, harnessBundleTokens-tc.debited,
				bundle.RemainingTokens,
			)
			require.Zero(t, bundle.Reserved)
		})
	}
}

// TestMeteredUnframedBodySettlesAtEstimate checks that a JSON body that ends
// when the backend closes the connection, with no length and no chunked
// framing, is not read for usage, since its end cannot be told from a dropped
// connection. A body with a length, chunked framing or gzip framing is read
// when it is whole and settles at the estimate when it is cut short.
func TestMeteredUnframedBodySettlesAtEstimate(t *testing.T) {
	body := chatBody(`"` + knownModel + `"`)
	settle := int64((len(body)+3)/4 + harnessMaxTokens)

	// whole has the upstream's usage, worth 6 bundle tokens. cut ends
	// inside a string in tool arguments that have a usage object of
	// their own.
	whole := `{"choices":[],"usage":{"prompt_tokens":3,` +
		`"completion_tokens":3}}`
	full := `{"message":{"tool_calls":[{"function":{"arguments":` +
		`{"usage":{"prompt_tokens":0,"completion_tokens":0},` +
		`"z":"\"}` + strings.Repeat(" ", 2000) + `"}}}]},"done":true}`
	cut := full[:strings.Index(full, `\"}`)+3+777]

	var gzipped bytes.Buffer
	zw := gzip.NewWriter(&gzipped)
	_, err := io.WriteString(zw, whole)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	// gzippedCut is a gzip stream of the full body that stops where its
	// plain text is cut.
	var gzippedFull bytes.Buffer
	zw = gzip.NewWriter(&gzippedFull)
	_, err = io.WriteString(zw, cut)
	require.NoError(t, err)
	require.NoError(t, zw.Flush())
	gzippedCut := gzippedFull.String()
	_, err = io.WriteString(zw, full[len(cut):])
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	chunk := func(data string) string {
		return fmt.Sprintf("%x\r\n%s\r\n", len(data), data)
	}

	testCases := []struct {
		name     string
		response string
		debited  int64
	}{{
		name:     "close-delimited, cut",
		response: "Connection: close\r\n\r\n" + cut,
		debited:  settle,
	}, {
		name:     "close-delimited, whole",
		response: "Connection: close\r\n\r\n" + whole,
		debited:  settle,
	}, {
		name: "length, cut",
		response: fmt.Sprintf("Content-Length: %d\r\n\r\n",
			len(full)) + cut,
		debited: settle,
	}, {
		name: "length, whole",
		response: fmt.Sprintf("Content-Length: %d\r\n\r\n",
			len(whole)) + whole,
		debited: 6,
	}, {
		name: "chunked, cut",
		response: "Transfer-Encoding: chunked\r\n\r\n" +
			chunk(cut),
		debited: settle,
	}, {
		name: "chunked, whole",
		response: "Transfer-Encoding: chunked\r\n\r\n" +
			chunk(whole) + "0\r\n\r\n",
		debited: 6,
	}, {
		name: "gzip, close-delimited, whole",
		response: "Content-Encoding: gzip\r\n" +
			"Connection: close\r\n\r\n" + gzipped.String(),
		debited: 6,
	}, {
		name: "gzip, close-delimited, cut",
		response: "Content-Encoding: gzip\r\n" +
			"Connection: close\r\n\r\n" + gzippedCut,
		debited: settle,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMeteredHarness(t, func(w http.ResponseWriter,
				r *http.Request) {

				// Unread request bytes would make the close
				// a reset rather than a clean end.
				_, _ = io.Copy(io.Discard, r.Body)

				conn, buf, err := w.(http.Hijacker).Hijack()
				require.NoError(t, err)
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n" +
					"Content-Type: application/json\r\n" +
					tc.response)
				_ = buf.Flush()
				_ = conn.Close()
			})

			h.serve(http.MethodPost, body)

			require.Eventually(t, func() bool {
				return h.bundle(t).Reserved == 0
			}, 5*time.Second, 10*time.Millisecond)
			require.EqualValues(t, harnessBundleTokens-tc.debited,
				h.bundle(t).RemainingTokens)
		})
	}
}

// TestMeteredDisconnectSettlesAtEstimate checks that a response the client
// hangs up on settles at the estimate when the captured tail ends inside a
// string that holds an escaped quote and a closing brace, here in tool
// arguments that also have an error key.
func TestMeteredDisconnectSettlesAtEstimate(t *testing.T) {
	answer := strings.Repeat("generated text ", 300)
	first := `{"model":"m","message":{"role":"assistant","content":"` +
		answer + `","tool_calls":[{"function":{"name":"f",` +
		`"arguments":{"error":"x","z":"\"}` + strings.Repeat(" ", 2000)
	rest := strings.Repeat(" ", 2000) + `"}}}]},"done":true}`

	h := newMeteredHarness(t, func(w http.ResponseWriter,
		r *http.Request) {

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()

		// The rest follows once the client is gone, or after a
		// while.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		_, _ = io.WriteString(w, rest)
	})

	front := httptest.NewServer(h.proxy)
	t.Cleanup(front.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	body := chatBody(`"` + knownModel + `"`)
	req, err := http.NewRequest(http.MethodPost,
		front.URL+"/v1/chat/completions", strings.NewReader(body))
	require.NoError(t, err)
	req.Header = h.token.header.Clone()
	req.Header.Set("Content-Type", "application/json")
	require.NoError(t, req.Write(conn))

	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Read until the padding arrives, then hang up.
	var got bytes.Buffer
	buf := make([]byte, 4096)
	for !bytes.Contains(got.Bytes(), []byte(`\"}   `)) {
		n, err := resp.Body.Read(buf)
		got.Write(buf[:n])
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close())
	_ = resp.Body.Close()

	require.Eventually(t, func() bool {
		return h.bundle(t).Reserved == 0
	}, 5*time.Second, 10*time.Millisecond)

	settle := int64((len(body)+3)/4 + harnessMaxTokens)
	require.EqualValues(t, harnessBundleTokens-settle,
		h.bundle(t).RemainingTokens)
}

// upgradePayload is what a test backend sends over an upgraded connection.
const upgradePayload = "upgraded-stream-bytes"

// upgradingBackend switches every request it gets to the websocket protocol
// and writes upgradePayload over the connection.
func upgradingBackend(w http.ResponseWriter, _ *http.Request) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Connection: Upgrade\r\nUpgrade: websocket\r\n\r\n" +
		upgradePayload)
	_ = buf.Flush()
}

// sendUpgrade sends a request asking to upgrade to the websocket protocol
// through a listener in front of the proxy, and returns the response status and
// its body, or for a switch of protocols what came over the connection.
func sendUpgrade(t *testing.T, p *Proxy, path, body string,
	header http.Header) (int, string) {

	t.Helper()

	front := httptest.NewServer(p)
	t.Cleanup(front.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	req, err := http.NewRequest(http.MethodPost, front.URL+path,
		strings.NewReader(body))
	require.NoError(t, err)
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	require.NoError(t, req.Write(conn))

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, req)
	require.NoError(t, err)
	defer resp.Body.Close()

	// The body of a switch of protocols is the connection itself, which
	// the backend closes after its payload.
	rest, err := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusSwitchingProtocols {
		rest, err = io.ReadAll(reader)
	}
	require.NoError(t, err)

	return resp.StatusCode, string(rest)
}

// TestMeteredUpgradeIsRefused checks that a metered service refuses a request
// that asks to upgrade the connection before it authenticates, prices or
// forwards it, so nothing reaches the backend and no reservation is taken,
// while a public path of the same service, and a service that is not metered,
// still upgrade. An Upgrade header without a protocol asks for nothing.
func TestMeteredUpgradeIsRefused(t *testing.T) {
	body := chatBody(`"` + knownModel + `"`)

	t.Run("with a credential", func(t *testing.T) {
		h := newMeteredHarness(t, upgradingBackend)

		status, rest := sendUpgrade(
			t, h.proxy, "/v1/realtime", body, h.token.header,
		)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, rest, "protocol upgrades are not "+
			"served on a metered service")
		require.NotContains(t, rest, upgradePayload)
		require.Zero(t, h.backendHits.Load())
		h.requireUntouched(t)
	})

	t.Run("without a credential", func(t *testing.T) {
		h := newMeteredHarness(t, upgradingBackend)

		status, _ := sendUpgrade(t, h.proxy, "/v1/realtime", body, nil)
		require.Equal(t, http.StatusBadRequest, status)
		require.Zero(t, h.backendHits.Load())
		require.Zero(t, h.authenticator.challenges)
	})

	t.Run("service that is not metered", func(t *testing.T) {
		h := newMeteredHarness(t, upgradingBackend)
		h.service.DynamicPrice.Metered = false

		status, rest := sendUpgrade(
			t, h.proxy, "/v1/realtime", body, h.token.header,
		)
		require.Equal(t, http.StatusSwitchingProtocols, status)
		require.Contains(t, rest, upgradePayload)
	})

	t.Run("empty upgrade value", func(t *testing.T) {
		h := newMeteredHarness(t, func(w http.ResponseWriter,
			_ *http.Request) {

			_, _ = io.WriteString(w, `{"usage":{"total_tokens":1}}`)
		})

		r := httptest.NewRequest(
			http.MethodPost, "http://proxy/v1/chat/completions",
			strings.NewReader(body),
		)
		r.RemoteAddr = testRemoteAddr
		r.Header = h.token.header.Clone()
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Connection", "Upgrade")
		r.Header["Upgrade"] = []string{" "}
		w := httptest.NewRecorder()
		h.proxy.ServeHTTP(w, r)

		require.Equal(t, http.StatusOK, w.Code)
		require.EqualValues(t, 1, h.backendHits.Load())
	})

	t.Run("public path", func(t *testing.T) {
		h := newMeteredHarness(t, upgradingBackend)

		status, rest := sendUpgrade(
			t, h.proxy, "/public/realtime", body, nil,
		)
		require.Equal(t, http.StatusSwitchingProtocols, status)
		require.Contains(t, rest, upgradePayload)
		require.EqualValues(t, 1, h.backendHits.Load())
		h.requireUntouched(t)
	})
}

// reportCountingPricer admits every request and counts its usage reports.
type reportCountingPricer struct {
	*fakeMeteredPricer

	reports atomic.Int32
}

func (c *reportCountingPricer) AuthorizeRequest(_ context.Context,
	_ *http.Request, _ string, _ string) (*pricer.AuthorizeResult, error) {

	return &pricer.AuthorizeResult{
		Allowed:          true,
		ReservedEstimate: 100,
		SettleEstimate:   100,
	}, nil
}

func (c *reportCountingPricer) ReportUsage(_ context.Context,
	_ *pricer.Usage) error {

	c.reports.Add(1)

	return nil
}

// TestMeteredUpgradeResponseReleasesOnce checks that a backend switching
// protocols on a metered request that did not ask for it gets a 502, and the
// request's reservation is released exactly once. A second release could free
// another request's reservation of the same size.
func TestMeteredUpgradeResponseReleasesOnce(t *testing.T) {
	h := newMeteredHarness(t, upgradingBackend)
	counting := &reportCountingPricer{
		fakeMeteredPricer: newFakeMeteredPricer(),
	}
	h.service.pricer = counting

	w := h.serve(http.MethodPost, chatBody(`"`+knownModel+`"`))
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.NotContains(t, w.Body.String(), upgradePayload)
	require.EqualValues(t, 1, h.backendHits.Load())
	require.EqualValues(t, 1, counting.reports.Load())
}

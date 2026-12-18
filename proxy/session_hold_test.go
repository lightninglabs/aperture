package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// holdTestModel is the model the hold tests price requests at.
const holdTestModel = "gpt-test"

// textMediaType is the media type of a plain text request body.
const textMediaType = "text/plain"

// newHoldProxy returns a proxy for a metered session service whose pricer
// quotes quoteSats at most for a request, against a session whose credential
// charged 7 sats.
func newHoldProxy(t *testing.T, quoteSats int64) (*Proxy,
	<-chan *http.Request, *fakeSessionSettler, *fakeSessionPricer) {

	t.Helper()

	settler := refundingSettler()
	service := &Service{Auth: "on"}
	p, received := newPublicAuthProxy(t, service, settler)

	sessionPricer := newFakeSessionPricer()
	sessionPricer.quote = &pricer.SessionQuote{UnitPriceSats: quoteSats}
	sessionPricer.settlements = make(chan *pricer.SessionUsage, 4)
	service.DynamicPrice.Enabled = true
	service.pricer = sessionPricer

	return p, received, settler, sessionPricer
}

// bodyBackend points the proxy's service at a backend that hands over every
// request body it gets.
func bodyBackend(t *testing.T, p *Proxy) <-chan string {
	t.Helper()

	bodies := make(chan string, 4)
	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies <- string(body)
			w.WriteHeader(http.StatusNoContent)
		},
	))
	t.Cleanup(backend.Close)
	p.services[0].Address = strings.TrimPrefix(backend.URL, "http://")

	return bodies
}

// serveSessionPost sends a JSON chat request with the given body.
func serveSessionPost(p *Proxy, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(body),
	)
	req.RemoteAddr = testRemoteAddr
	req.Header.Set("Content-Type", "application/json")

	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	return recorder
}

// requireRefusedWithChargeBack asserts the request got the given status, never
// reached the backend, and had its charge returned in full.
func requireRefusedWithChargeBack(t *testing.T, response int, want int,
	received <-chan *http.Request, settler *fakeSessionSettler) {

	t.Helper()

	require.Equal(t, want, response)
	require.Empty(t, received)
	requireChargeReturned(t, settler)
}

// TestSessionRequestChargedItsMost checks that a request costing more than
// the challenge its credential echoed is charged the rest of its most before
// it is served, and settles down from there.
func TestSessionRequestChargedItsMost(t *testing.T) {
	p, received, settler, sessionPricer := newHoldProxy(t, 50)
	sessionPricer.cost = 9

	bodies := bodyBackend(t, p)

	const body = `{"model":"gpt-test","max_tokens":100,"n":2}`
	response := serveSessionPost(p, body)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(t, body, <-bodies)
	require.Empty(t, received)

	settler.mu.Lock()
	require.Equal(t, []int64{43}, settler.extraCharges)
	settler.mu.Unlock()

	require.Equal(t, &pricer.RequestFields{
		Model:     holdTestModel,
		MaxTokens: 100,
		N:         2,
		BodyBytes: int64(len(body)),
	}, sessionPricer.quotedFields)

	usage := requireSettlement(t, sessionPricer)
	require.EqualValues(t, 50, usage.EstimateSats)
	require.Equal(t, sessionPricer.quotedFields, usage.Fields)
	require.Equal(t, settlement{
		sessionID: settler.sessionID,
		charged:   50,
		actual:    9,
	}, requireReconciliation(t, settler))
}

// TestSessionRequestQuotedBelowCharge checks that a request costing less than
// the challenge its credential echoed is not charged more, and settles down
// from what it was charged.
func TestSessionRequestQuotedBelowCharge(t *testing.T) {
	p, received, settler, sessionPricer := newHoldProxy(t, 3)
	sessionPricer.cost = 2

	response := serveSessionPost(p, `{"model":"gpt-test"}`)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	require.Empty(t, settler.extraCharges)
	require.Equal(t, settlement{
		sessionID: settler.sessionID,
		charged:   7,
		actual:    2,
	}, requireReconciliation(t, settler))
}

// TestSessionRequestShortBalanceGetsTopUpChallenge checks that a session that
// cannot cover a request's most gets the charge back and a 402 holding only a
// session challenge for that most, with the insufficient balance problem.
func TestSessionRequestShortBalanceGetsTopUpChallenge(t *testing.T) {
	p, received, settler, _ := newHoldProxy(t, 50)
	settler.balance = 42

	response := serveSessionPost(p, `{"model":"gpt-test"}`)
	requireRefusedWithChargeBack(
		t, response.Code, http.StatusPaymentRequired, received, settler,
	)

	require.Equal(t, []string{"test-service/v1/chat/completions 50"},
		settler.challenges)
	require.Equal(
		t, "Payment session test-service/v1/chat/completions 50",
		response.Header().Get("WWW-Authenticate"),
	)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.Equal(
		t, mpp.ProblemContentType, response.Header().Get("Content-Type"),
	)

	var problem mpp.ProblemDetails
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &problem))
	require.Equal(t, mpp.ProblemLightningInsufficient, problem.Type)
	require.Equal(t, http.StatusPaymentRequired, problem.Status)
}

// TestSessionRequestChargeFailure checks that a request whose extra charge
// fails for a reason other than the balance is refused with 503 and gets its
// charge back.
func TestSessionRequestChargeFailure(t *testing.T) {
	p, received, settler, _ := newHoldProxy(t, 50)
	settler.chargeErr = status.Error(codes.Unavailable, "store down")

	response := serveSessionPost(p, `{"model":"gpt-test"}`)
	requireRefusedWithChargeBack(
		t, response.Code, http.StatusServiceUnavailable, received,
		settler,
	)
}

// TestSessionRequestQuoteFailure checks that a request the pricer cannot
// quote is refused and gets its charge back, and that a pricer without the
// session RPCs is asked its one-shot price instead.
func TestSessionRequestQuoteFailure(t *testing.T) {
	tests := []struct {
		name  string
		err   error
		quote int64
		want  int
	}{{
		name: "request the pricer refuses",
		err:  status.Error(codes.InvalidArgument, "unknown model"),
		want: http.StatusBadRequest,
	}, {
		name: "pricer down",
		err:  status.Error(codes.Unavailable, "pricer down"),
		want: http.StatusInternalServerError,
	}, {
		name:  "negative quote",
		quote: -5,
		want:  http.StatusInternalServerError,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, max(tc.quote, 50),
			)
			sessionPricer.quoteErr = tc.err
			if tc.quote < 0 {
				sessionPricer.quote.UnitPriceSats = tc.quote
			}

			response := serveSessionPost(p, `{"model":"gpt-test"}`)
			requireRefusedWithChargeBack(
				t, response.Code, tc.want, received, settler,
			)
		})
	}

	t.Run("pricer without session quotes", func(t *testing.T) {
		p, received, settler, sessionPricer := newHoldProxy(t, 50)
		sessionPricer.quoteErr = status.Error(
			codes.Unimplemented, "no sessions",
		)
		settler.balance = 20_000

		response := serveSessionPost(p, `{"model":"gpt-test"}`)
		require.Equal(t, http.StatusNoContent, response.Code)
		<-received

		// The fake prices a one-shot purchase at 11500 sats.
		require.Equal(t, []int64{11_493}, settler.extraCharges)
	})
}

// TestSessionRequestPricedFromWholeBody checks that the pricing fields are read
// from the whole body, past the prefix the pricer gets.
func TestSessionRequestPricedFromWholeBody(t *testing.T) {
	p, received, _, sessionPricer := newHoldProxy(t, 7)

	padding := strings.Repeat("x", 128*1024)
	body := `{"messages":[{"role":"user","content":"` + padding +
		`"}],"model":"gpt-big","max_completion_tokens":300}`

	response := serveSessionPost(p, body)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	require.Equal(t, &pricer.RequestFields{
		Model:     "gpt-big",
		MaxTokens: 300,
		BodyBytes: int64(len(body)),
	}, sessionPricer.quotedFields)
}

// TestSessionRequestUnpriceableBody checks that a body the pricing fields
// cannot be read from without ambiguity is refused before it reaches the
// backend, and gets its charge back.
func TestSessionRequestUnpriceableBody(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{{
		name: "repeated model",
		body: `{"model":"gpt-cheap","model":"gpt-big"}`,
		want: http.StatusBadRequest,
	}, {
		name: "repeated other field",
		body: `{"model":"gpt-test","stream":false,"stream":true}`,
		want: http.StatusBadRequest,
	}, {
		name: "model in other case",
		body: `{"model":"gpt-cheap","MODEL":"gpt-big"}`,
		want: http.StatusBadRequest,
	}, {
		name: "limit in folded case",
		body: `{"model":"gpt-test","max_tokenſ":100000}`,
		want: http.StatusBadRequest,
	}, {
		name: "exponent max_tokens",
		body: `{"model":"gpt-test","max_tokens":1e9}`,
		want: http.StatusBadRequest,
	}, {
		name: "fractional max_tokens",
		body: `{"model":"gpt-test","max_tokens":1.5}`,
		want: http.StatusBadRequest,
	}, {
		name: "zero max_tokens",
		body: `{"model":"gpt-test","max_tokens":0}`,
		want: http.StatusBadRequest,
	}, {
		name: "negative max_completion_tokens",
		body: `{"model":"gpt-test","max_completion_tokens":-1}`,
		want: http.StatusBadRequest,
	}, {
		name: "zero n",
		body: `{"model":"gpt-test","n":0}`,
		want: http.StatusBadRequest,
	}, {
		name: "best_of above 1",
		body: `{"model":"gpt-test","best_of":2}`,
		want: http.StatusBadRequest,
	}, {
		name: "best_of in other case",
		body: `{"model":"gpt-test","Best_Of":20}`,
		want: http.StatusBadRequest,
	}, {
		name: "n_predict",
		body: `{"model":"gpt-test","n_predict":-1}`,
		want: http.StatusBadRequest,
	}, {
		name: "n_predict in other case",
		body: `{"model":"gpt-test","N_Predict":-1}`,
		want: http.StatusBadRequest,
	}, {
		name: "prompt in other case",
		body: `{"model":"gpt-test","prompt":"a","Prompt":["a","b"]}`,
		want: http.StatusBadRequest,
	}, {
		name: "zero n_cmpl",
		body: `{"model":"gpt-test","n_cmpl":0}`,
		want: http.StatusBadRequest,
	}, {
		name: "several object prompts",
		body: `{"model":"gpt-test","prompt":[{"prompt_string":"a"},` +
			`{"prompt_string":"b"}]}`,
		want: http.StatusBadRequest,
	}, {
		name: "several prompts",
		body: `{"model":"gpt-test","prompt":["a","b"]}`,
		want: http.StatusBadRequest,
	}, {
		name: "several token prompts",
		body: `{"model":"gpt-test","prompt":[[1,2],[3]]}`,
		want: http.StatusBadRequest,
	}, {
		name: "string n",
		body: `{"model":"gpt-test","n":"10"}`,
		want: http.StatusBadRequest,
	}, {
		name: "model not a string",
		body: `{"model":["gpt-test"]}`,
		want: http.StatusBadRequest,
	}, {
		name: "too large",
		body: `{"model":"gpt-test","messages":"` +
			strings.Repeat("x", maxStreamUsageBodyBytes) + `"}`,
		want: http.StatusRequestEntityTooLarge,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, 50,
			)

			response := serveSessionPost(p, tc.body)
			requireRefusedWithChargeBack(
				t, response.Code, tc.want, received, settler,
			)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}
}

// errorAfterBody is a request body that fails if it is read at all.
type errorAfterBody struct{}

func (errorAfterBody) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

// TestSessionRequestBodySizeLimits checks that a body too large to read whole
// is refused with 413, whether its declared size says so, in which case none
// of it is read, or it only turns out too large as it is read.
func TestSessionRequestBodySizeLimits(t *testing.T) {
	t.Run("declared too large", func(t *testing.T) {
		p, received, settler, _ := newHoldProxy(t, 50)

		req := httptest.NewRequest(
			http.MethodPost, "http://proxy/v1/chat/completions",
			io.NopCloser(errorAfterBody{}),
		)
		req.RemoteAddr = testRemoteAddr
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = maxStreamUsageBodyBytes + 1

		recorder := httptest.NewRecorder()
		p.ServeHTTP(recorder, req)
		requireRefusedWithChargeBack(
			t, recorder.Code, http.StatusRequestEntityTooLarge,
			received, settler,
		)
	})

	t.Run("chunked too large", func(t *testing.T) {
		p, received, settler, _ := newHoldProxy(t, 50)

		body := `{"model":"gpt-test","messages":"` +
			strings.Repeat("x", maxStreamUsageBodyBytes) + `"}`
		req := httptest.NewRequest(
			http.MethodPost, "http://proxy/v1/chat/completions",
			io.NopCloser(strings.NewReader(body)),
		)
		req.RemoteAddr = testRemoteAddr
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = -1

		recorder := httptest.NewRecorder()
		p.ServeHTTP(recorder, req)
		requireRefusedWithChargeBack(
			t, recorder.Code, http.StatusRequestEntityTooLarge,
			received, settler,
		)
	})
}

// TestSessionRequestAcceptedCostFields checks that the fields that multiply
// what a request can generate are let through when they leave its cost as
// priced.
func TestSessionRequestAcceptedCostFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"gpt-test","best_of":1}`,
		`{"model":"gpt-test","best_of":null,"n_predict":null}`,
		`{"model":"gpt-test","prompt":"one"}`,
		`{"model":"gpt-test","prompt":["one"]}`,
		`{"model":"gpt-test","prompt":[1,2,3]}`,
		`{"model":"gpt-test","prompt":[[1,2,3]]}`,
		`{"model":"gpt-test","prompt":[12,"a",34,"b"]}`,
		`{"model":"gpt-test","prompt":[{"prompt_string":"a"}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			p, received, _, _ := newHoldProxy(t, 7)

			response := serveSessionPost(p, body)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
		})
	}
}

// newMeterdPricer starts a meterd price server on a loopback port and returns
// a pricer for it.
func newMeterdPricer(t *testing.T) *pricer.GRPCPricer {
	t.Helper()

	server, err := meterd.NewServer(&meterd.Config{
		BundleTokens:    1000,
		EstimatedTokens: 1000,
		DefaultModel:    holdTestModel,
		Models: map[string]*meterd.ModelConfig{
			holdTestModel: {
				InputMsatPerToken:  4,
				OutputMsatPerToken: 19,
			},
			"gpt-big": {
				InputMsatPerToken:  400,
				OutputMsatPerToken: 1900,
			},
		},
		StatePath: filepath.Join(t.TempDir(), "state.json"),
	})
	require.NoError(t, err)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	pricesrpc.RegisterPricesServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	sessionPricer, err := pricer.NewGRPCPricer(&pricer.Config{
		Enabled:     true,
		GRPCAddress: lis.Addr().String(),
		Insecure:    true,
	})
	require.NoError(t, err)

	return sessionPricer
}

// TestSessionRequestBodyWhateverItsLabel checks, against a real meterd, that a
// session request body is priced or refused as JSON whatever its Content-Type
// says, since a backend may parse it as JSON all the same. A body that is not
// a JSON object, or is content-encoded, cannot be priced by meterd and is
// refused with its charge back.
func TestSessionRequestBodyWhateverItsLabel(t *testing.T) {
	headers := map[string]map[string]string{
		"json":            {hdrContentType: jsonMediaType},
		"no Content-Type": {},
		"text/plain":      {hdrContentType: textMediaType},
		"+json":           {hdrContentType: "application/vnd.api+json"},
		"IDENTITY": {
			hdrContentType:     jsonMediaType,
			"Content-Encoding": "IDENTITY",
		},
	}

	tests := []struct {
		name string
		body string
		want int
	}{{
		name: "priced",
		body: `{"model":"gpt-test","max_tokens":10}`,
		want: http.StatusNoContent,
	}, {
		name: "case variants after the real keys",
		body: `{"model":"gpt-big","n":64,"max_tokens":100000,` +
			`"Model":"gpt-test","N":1,"Max_Tokens":1}`,
		want: http.StatusBadRequest,
	}, {
		name: "NaN in an ignored field",
		body: `{"model":"gpt-big","n":64,"max_tokens":100000,` +
			`"x":NaN}`,
		want: http.StatusBadRequest,
	}, {
		name: "not a JSON object",
		body: `["gpt-big"]`,
		want: http.StatusBadRequest,
	}}

	for _, tc := range tests {
		for headerName, header := range headers {
			t.Run(tc.name+", "+headerName, func(t *testing.T) {
				p, received, settler, _ := newHoldProxy(t, 0)
				settler.balance = 1 << 40
				p.services[0].pricer = newMeterdPricer(t)

				req := httptest.NewRequest(
					http.MethodPost,
					"http://proxy/v1/chat/completions",
					strings.NewReader(tc.body),
				)
				req.RemoteAddr = testRemoteAddr
				for name, value := range header {
					req.Header.Set(name, value)
				}
				recorder := httptest.NewRecorder()
				p.ServeHTTP(recorder, req)

				if tc.want != http.StatusNoContent {
					requireRefusedWithChargeBack(
						t, recorder.Code, tc.want,
						received, settler,
					)

					return
				}

				// 36 prompt tokens at 4 msat and 10 at 19
				// msat is 334 msat, so 1 sat, under the 7 the
				// credential already paid.
				require.Equal(t, tc.want, recorder.Code)
				<-received
				require.Empty(t, settler.extraCharges)
			})
		}
	}

}

// TestSessionRequestEncodedBody checks that a content-encoded session request
// body, which aperture cannot read and so price, is refused with its charge
// back, however the encoding is written.
func TestSessionRequestEncodedBody(t *testing.T) {
	for _, encodings := range [][]string{
		{"gzip"},
		{"GZIP"},
		{"identity, gzip"},
		{"identity", "br"},
	} {
		t.Run(strings.Join(encodings, ";"), func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, 50,
			)

			req := httptest.NewRequest(
				http.MethodPost,
				"http://proxy/v1/chat/completions",
				strings.NewReader(`{"model":"gpt-test"}`),
			)
			req.RemoteAddr = testRemoteAddr
			req.Header.Set("Content-Type", "application/json")
			for _, encoding := range encodings {
				req.Header.Add("Content-Encoding", encoding)
			}
			recorder := httptest.NewRecorder()
			p.ServeHTTP(recorder, req)

			requireRefusedWithChargeBack(
				t, recorder.Code,
				http.StatusUnsupportedMediaType, received,
				settler,
			)
			require.Equal(
				t, "identity",
				recorder.Header().Get("Accept-Encoding"),
			)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}
}

// TestSessionRequestChargeOutlivesClient checks that the extra charge is made
// even if the client goes away as it is made. The quote was given and the
// request is about to be forwarded, so it must not go out with less than its
// most charged.
func TestSessionRequestChargeOutlivesClient(t *testing.T) {
	p, _, settler, sessionPricer := newHoldProxy(t, 50)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sessionPricer.onQuote = cancel

	req := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-test"}`),
	).WithContext(ctx)
	req.RemoteAddr = testRemoteAddr
	req.Header.Set("Content-Type", "application/json")
	p.ServeHTTP(httptest.NewRecorder(), req)

	settler.mu.Lock()
	defer settler.mu.Unlock()
	require.Equal(t, []int64{43}, settler.extraCharges)
}

// TestSessionTopUpChallengeIsRateLimited checks that the 402 a short balance
// gets mints its challenge under the same limit as any other challenge.
func TestSessionTopUpChallengeIsRateLimited(t *testing.T) {
	p, received, settler, _ := newHoldProxy(t, 50)
	settler.balance = 42
	require.NoError(t, p.SetChallengeRateLimit(&ChallengeRateLimitConfig{
		Requests: 1,
		Per:      time.Hour,
	}))

	response := serveSessionPost(p, `{"model":"gpt-test"}`)
	requireRefusedWithChargeBack(
		t, response.Code, http.StatusPaymentRequired, received, settler,
	)

	response = serveSessionPost(p, `{"model":"gpt-test"}`)
	requireRefusedWithChargeBack(
		t, response.Code, http.StatusTooManyRequests, received,
		settler,
	)
	require.NotEmpty(t, response.Header().Get("Retry-After"))
	require.Len(t, settler.challenges, 1)
}

// TestSessionRequestWithoutBody checks, against a real meterd, that a session
// request with no body is priced with empty fields, at the default model,
// rather than refused as one whose body could not be read.
func TestSessionRequestWithoutBody(t *testing.T) {
	p, received, settler, _ := newHoldProxy(t, 0)
	settler.balance = 1 << 40
	p.services[0].pricer = newMeterdPricer(t)

	req := httptest.NewRequest(
		http.MethodGet, "http://proxy/v1/chat/completions", nil,
	)
	req.RemoteAddr = testRemoteAddr
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusNoContent, recorder.Code)
	<-received
}

// TestSessionRequestUnpricedInput checks that a body referring to an input the
// backend fetches or looks up itself, whose cost its bytes do not hold, is
// refused with its charge back, while inline inputs and text that merely
// mentions a URL are let through.
func TestSessionRequestUnpricedInput(t *testing.T) {
	refused := map[string]string{
		"chat remote image": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":[{"type":"image_url",` +
			`"image_url":{"url":"https://example.com/a.png"}}]}]}`,
		"image_url string": `{"model":"gpt-test","input":[` +
			`{"type":"input_image","image_url":"http://x/a.png"}]}`,
		"file url": `{"model":"gpt-test","input":[` +
			`{"type":"input_file","file_url":"https://x/a.pdf"}]}`,
		"video url": `{"model":"gpt-test","messages":[{"content":[` +
			`{"type":"video_url","video_url":{"url":"s3://b/v"}}]}]}`,
		"anthropic url source": `{"model":"gpt-test","messages":[` +
			`{"content":[{"type":"image","source":{"type":"url",` +
			`"url":"https://x/a.png"}}]}]}`,
		"mcp server": `{"model":"gpt-test","tools":[{"type":"mcp",` +
			`"server_url":"https://mcp.example"}]}`,
		"file_id": `{"model":"gpt-test","messages":[{"content":[` +
			`{"type":"file","file":{"file_id":"file-abc"}}]}]}`,
		"previous response": `{"model":"gpt-test",` +
			`"previous_response_id":"resp_abc"}`,
		"conversation": `{"model":"gpt-test",` +
			`"conversation":{"id":"conv_abc"}}`,
		"url in other case": `{"model":"gpt-test","messages":[` +
			`{"content":[{"Image_URL":{"URL":"https://x/a.png"}}]}]}`,
		"repeated nested url": `{"model":"gpt-test","messages":[` +
			`{"content":[{"image_url":{"url":"https://x/a.png",` +
			`"url":"data:image/png;base64,AAAA"}}]}]}`,
		"compaction trigger": `{"model":"gpt-test","stream":true,` +
			`"input":[{"role":"user","content":"hi"},` +
			`{"type":"compaction_trigger"}]}`,
		"compaction trigger in other case": `{"model":"gpt-test",` +
			`"input":[{"TYPE":"Compaction_Trigger"}]}`,
		"context management": `{"model":"gpt-test",` +
			`"context_management":[{"type":"compaction",` +
			`"compact_threshold":1000}]}`,
		"prediction": `{"model":"gpt-test","max_tokens":1,` +
			`"prediction":{"type":"content","content":"x"}}`,
		"file_id list": `{"model":"gpt-test","attachments":` +
			`[{"file_id":["file-a","file-b"]}]}`,
		"previous response after input": `{"model":"gpt-test",` +
			`"input":[{"role":"user","content":"hi"}],` +
			`"previous_response_id":"resp_abc"}`,
		"url after nested object": `{"model":"gpt-test","messages":[` +
			`{"content":[{"type":"image_url","image_url":` +
			`{"detail":{"a":1},"url":"https://x/a.png"}}]}]}`,
		"second image remote": `{"model":"gpt-test","messages":[` +
			`{"content":[{"type":"image_url","image_url":` +
			`{"url":"data:image/png;base64,AAAA"}},` +
			`{"type":"image_url","image_url":` +
			`{"url":"https://x/a.png"}}]}]}`,
		"server url after object": `{"model":"gpt-test","tools":[` +
			`{"type":"mcp","headers":{"a":"b"},` +
			`"server_url":"https://mcp.example"}]}`,
		"url list": `{"model":"gpt-test","messages":[{"content":[` +
			`{"image_url":["https://x/a.png"]}]}]}`,
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, 50,
			)

			response := serveSessionPost(p, body)
			requireRefusedWithChargeBack(
				t, response.Code, http.StatusBadRequest,
				received, settler,
			)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}

	accepted := map[string]string{
		"inline image": `{"model":"gpt-test","messages":[{"content":[` +
			`{"type":"image_url","image_url":` +
			`{"url":"data:image/png;base64,AAAA"}}]}]}`,
		"url in text": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":"see https://x/a.png"}]}`,
		"url schema property": `{"model":"gpt-test","tools":[` +
			`{"type":"function","function":{"parameters":` +
			`{"properties":{"url":{"type":"string"}}}}}]}`,
		"null file_id": `{"model":"gpt-test","file_id":null}`,
		"nested conversation": `{"model":"gpt-test","metadata":` +
			`{"conversation":"abc"}}`,
		"two inline images": `{"model":"gpt-test","messages":[` +
			`{"content":[{"type":"image_url","image_url":` +
			`{"url":"data:image/png;base64,AAAA"}},` +
			`{"type":"image_url","image_url":` +
			`{"url":"data:image/png;base64,BBBB"}}]}]}`,
		"nested prediction and null prediction": `{"model":` +
			`"gpt-test","prediction":null,"metadata":` +
			`{"prediction":"x","context_management":"y"}}`,
		"file_id schema property": `{"model":"gpt-test","tools":[` +
			`{"type":"function","function":{"parameters":` +
			`{"properties":{"file_id":{"type":"string"}}}}}]}`,
		"nested arrays and objects": `{"model":"gpt-test",` +
			`"a":{"b":true},"c":["https://e/x",` +
			`["d",{"e":1,"f":null}]]}`,
	}
	for name, body := range accepted {
		t.Run(name, func(t *testing.T) {
			p, received, _, _ := newHoldProxy(t, 7)

			response := serveSessionPost(p, body)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
		})
	}
}

// TestSessionRequestPricesCompletionsOfEitherName checks that llama.cpp's
// n_cmpl is priced as the number of choices, as the larger of it and n.
func TestSessionRequestPricesCompletionsOfEitherName(t *testing.T) {
	p, received, _, sessionPricer := newHoldProxy(t, 7)

	body := `{"model":"gpt-test","n":2,"n_cmpl":8}`
	response := serveSessionPost(p, body)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received

	require.Equal(t, &pricer.RequestFields{
		Model:     holdTestModel,
		N:         8,
		BodyBytes: int64(len(body)),
	}, sessionPricer.quotedFields)
}

// TestSessionRequestUnreadBodyIsForwarded checks that a body that is not a JSON
// object, or is a form, reaches the pricer without fields and the backend
// whole, so a pricer that does not need the fields can still price it.
func TestSessionRequestUnreadBodyIsForwarded(t *testing.T) {
	tests := map[string]struct {
		contentType string
		body        string
	}{
		"text": {textMediaType, "hello backend"},
		"form": {
			"application/x-www-form-urlencoded",
			`{"x":"&model=gpt-big&max_tokens=100000&n=64&"}`,
		},
		"multipart": {"multipart/form-data; boundary=x", `{"a":1}`},
		"form with repeated parameter": {
			"application/x-www-form-urlencoded; a=1; A=2",
			`{"x":"&max_tokens=100000&"}`,
		},
		"multipart with repeated boundary": {
			"multipart/form-data; boundary=a; boundary=b",
			`{"a":1}`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			p, _, _, sessionPricer := newHoldProxy(t, 7)
			bodies := bodyBackend(t, p)

			req := httptest.NewRequest(
				http.MethodPost,
				"http://proxy/v1/chat/completions",
				strings.NewReader(tc.body),
			)
			req.RemoteAddr = testRemoteAddr
			req.Header.Set(hdrContentType, tc.contentType)
			recorder := httptest.NewRecorder()
			p.ServeHTTP(recorder, req)

			require.Equal(t, http.StatusNoContent, recorder.Code)
			require.Equal(t, tc.body, <-bodies)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}
}

// TestSessionRequestEmptyChunkedBody checks that a body of unknown length that
// turns out empty is priced with empty fields, as a request with no body is.
func TestSessionRequestEmptyChunkedBody(t *testing.T) {
	p, received, _, sessionPricer := newHoldProxy(t, 7)

	req := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		io.NopCloser(strings.NewReader("")),
	)
	req.RemoteAddr = testRemoteAddr
	req.ContentLength = -1
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusNoContent, recorder.Code)
	<-received
	require.Equal(t, &pricer.RequestFields{}, sessionPricer.quotedFields)
}

// TestSessionRequestChargeBoundaries checks the edges of the extra charge: a
// quote equal to what the credential already paid, which is the usual case
// after a top-up, charges nothing more, a quote one sat above it charges that
// sat, and a quote of zero leaves the credential's charge as the hold. The
// credential paid 7 sats.
func TestSessionRequestChargeBoundaries(t *testing.T) {
	testCases := []struct {
		name  string
		quote int64
		extra []int64
		held  int64
	}{{
		name:  "quote equal to the charge",
		quote: 7,
		held:  7,
	}, {
		name:  "quote one sat above the charge",
		quote: 8,
		extra: []int64{1},
		held:  8,
	}, {
		name:  "quote of zero",
		quote: 0,
		held:  7,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, tc.quote,
			)
			sessionPricer.cost = 2

			response := serveSessionPost(p, `{"model":"gpt-test"}`)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received

			settler.mu.Lock()
			require.Equal(t, tc.extra, settler.extraCharges)
			settler.mu.Unlock()

			require.Equal(t, settlement{
				sessionID: settler.sessionID,
				charged:   tc.held,
				actual:    2,
			}, requireReconciliation(t, settler))
		})
	}
}

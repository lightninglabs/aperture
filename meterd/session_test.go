package meterd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// sessionTestConfig returns a config selling a single test model at four msat
// per input token and nineteen per output, which is roughly the inference
// pricing sessions exist to carry.
func sessionTestConfig(statePath string) *Config {
	cfg := testConfig(statePath)
	cfg.EstimatedTokens = 1000
	cfg.Models = map[string]*ModelConfig{
		"gpt-test": {
			InputMsatPerToken:  4,
			OutputMsatPerToken: 19,
		},
	}

	return cfg
}

// TestQuoteSessionPricesOneRequest asserts a session is quoted the most one
// request can cost rather than the cost of a whole bundle, so raising the
// bundle size does not raise the per-request quote.
func TestQuoteSessionPricesOneRequest(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	const path = "/v1/chat/completions"
	reqText := chatRequestText("gpt-test")

	// A bundle of 1000 tokens at the blended (4+19)/2 msat rate is 11500
	// msat, so 12 sats.
	bundle, err := client.GetPrice(ctx, &pricesrpc.GetPriceRequest{
		Path:            path,
		HttpRequestText: reqText,
	})
	require.NoError(t, err)
	require.EqualValues(t, 12, bundle.PriceSats)

	// The 64 byte body is at most 64 prompt tokens at 4 msat, and the
	// request sets no max_tokens, so the completion is the configured 1000
	// tokens at 19 msat: 256 + 19000 msat, so 20 sats.
	quote, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            path,
		HttpRequestText: reqText,
		ServiceName:     "llm",
	})
	require.NoError(t, err)
	require.EqualValues(t, 20, quote.UnitPriceSats)

	// The deposit is left to aperture's multiplier, and the completion the
	// quote assumed is returned for aperture to enforce.
	require.EqualValues(t, 0, quote.DepositSats)
	require.EqualValues(t, 1000, quote.MaxTokens)

	cfg := sessionTestConfig(filepath.Join(t.TempDir(), "big.json"))
	cfg.BundleTokens = 1_000_000
	bigClient := newTestClient(t, cfg)

	bigBundle, err := bigClient.GetPrice(ctx, &pricesrpc.GetPriceRequest{
		Path:            path,
		HttpRequestText: reqText,
	})
	require.NoError(t, err)
	require.EqualValues(t, 11_500, bigBundle.PriceSats)

	bigQuote, err := bigClient.QuoteSession(
		ctx, &pricesrpc.QuoteSessionRequest{
			Path:            path,
			HttpRequestText: reqText,
			ServiceName:     "llm",
		},
	)
	require.NoError(t, err)
	require.EqualValues(t, 20, bigQuote.UnitPriceSats)
}

// TestQuoteSessionUsesMaxTokens asserts a request that declares its own token
// ceiling is quoted against it rather than against the configured default, and
// that no max_tokens is returned for aperture to set.
func TestQuoteSessionUsesMaxTokens(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	reqText := chatRequestTextRaw(
		`{"model":"gpt-test","max_tokens":10000}`,
	)

	quote, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            "/v1/chat/completions",
		HttpRequestText: reqText,
		ServiceName:     "llm",
	})
	require.NoError(t, err)

	// 39 prompt tokens at 4 msat and 10000 completion tokens at 19 msat is
	// 156 + 190000 msat, so 191 sats.
	require.EqualValues(t, 191, quote.UnitPriceSats)
	require.Zero(t, quote.MaxTokens)
}

// TestQuoteSessionCoversThePrompt asserts that the prompt is part of the
// quote, at the full input rate, so a large prompt that asks for one output
// token is not quoted as one token.
func TestQuoteSessionCoversThePrompt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fields := func() *pricesrpc.RequestFields {
		return &pricesrpc.RequestFields{
			Model:     "gpt-test",
			MaxTokens: 1,
			BodyBytes: 40_000,
		}
	}

	tests := []struct {
		name          string
		bytesPerToken int64
		wantSats      int64
	}{{
		// 40000 prompt tokens at 4 msat and one completion token at 19
		// msat is 160019 msat, so 161 sats.
		name:     "one byte per token by default",
		wantSats: 161,
	}, {
		// 10000 prompt tokens at 4 msat and one at 19 is 40019 msat.
		name:          "four bytes per token",
		bytesPerToken: 4,
		wantSats:      41,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := sessionTestConfig(
				filepath.Join(t.TempDir(), "state.json"),
			)
			cfg.PromptBytesPerToken = tc.bytesPerToken
			client := newTestClient(t, cfg)

			quote, err := client.QuoteSession(
				ctx, &pricesrpc.QuoteSessionRequest{
					Path:          "/v1/chat/completions",
					ServiceName:   "llm",
					RequestFields: fields(),
				},
			)
			require.NoError(t, err)
			require.Equal(t, tc.wantSats, quote.UnitPriceSats)
		})
	}
}

// TestQuoteSessionCountsChoices asserts that each of n choices can generate up
// to max_tokens, so the completion part of the quote is multiplied by n.
func TestQuoteSessionCountsChoices(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	quote, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path: "/v1/chat/completions",
		HttpRequestText: chatRequestTextRaw(
			`{"model":"gpt-test","max_tokens":100,"n":3}`,
		),
		ServiceName: "llm",
	})
	require.NoError(t, err)

	// 43 prompt tokens at 4 msat and 3 * 100 completion tokens at 19 msat
	// is 172 + 5700 msat, so 6 sats.
	require.EqualValues(t, 6, quote.UnitPriceSats)
}

// TestQuoteSessionPricesFromFields asserts that the fields aperture read from
// the whole body win over the serialized request, which holds only a prefix
// of a large body and so can name a different model or no limits at all.
func TestQuoteSessionPricesFromFields(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := sessionTestConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.Models["gpt-cheap"] = &ModelConfig{
		InputMsatPerToken:  1,
		OutputMsatPerToken: 1,
	}
	client := newTestClient(t, cfg)

	quote, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            "/v1/chat/completions",
		HttpRequestText: chatRequestText("gpt-cheap"),
		ServiceName:     "llm",
		RequestFields: &pricesrpc.RequestFields{
			Model:     "gpt-test",
			MaxTokens: 500,
			N:         2,
			BodyBytes: 100_000,
		},
	})
	require.NoError(t, err)

	// 100000 prompt tokens at 4 msat and 2 * 500 completion tokens at 19
	// msat is 400000 + 19000 msat, so 419 sats.
	require.EqualValues(t, 419, quote.UnitPriceSats)
	require.Zero(t, quote.MaxTokens)
}

// TestQuoteSessionRefusesUnboundedRequests asserts that a request the quote
// cannot bound is refused rather than quoted low: one that sets no max_tokens
// when no default is configured, and one whose body size is unknown.
func TestQuoteSessionRefusesUnboundedRequests(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	cfg := sessionTestConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.EstimatedTokens = 0
	client := newTestClient(t, cfg)

	_, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            "/v1/chat/completions",
		HttpRequestText: chatRequestText("gpt-test"),
		ServiceName:     "llm",
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// With a max_tokens it is quoted.
	_, err = client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path: "/v1/chat/completions",
		HttpRequestText: chatRequestTextRaw(
			`{"model":"gpt-test","max_tokens":10}`,
		),
		ServiceName: "llm",
	})
	require.NoError(t, err)

	// A chunked body cut off at the prefix has no known size.
	defaults := newTestClient(t, sessionTestConfig(
		filepath.Join(t.TempDir(), "chunked.json"),
	))
	chunked := "POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: backend.example\r\n" +
		"Content-Type: application/json\r\n" +
		"Transfer-Encoding: chunked\r\n" +
		"\r\n" + `{"model":"gpt-test","messages":[`
	_, err = defaults.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            "/v1/chat/completions",
		HttpRequestText: chunked,
		ServiceName:     "llm",
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestQuoteSessionRefusesChargedRequestWithoutFields asserts that a request
// charged against a session is only priced from the fields aperture read out of
// its body. Without them the body is not a JSON object aperture could read, and
// the serialized prefix, which parses leniently and falls back to defaults,
// would quote it low. A fresh challenge, which has no session yet, is still
// priced from the prefix.
func TestQuoteSessionRefusesChargedRequestWithoutFields(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := newTestClient(t, sessionTestConfig(
		filepath.Join(t.TempDir(), "state.json"),
	))

	request := &pricesrpc.QuoteSessionRequest{
		Path: "/v1/chat/completions",
		HttpRequestText: chatRequestTextRaw(
			`{"model":"gpt-test","max_tokens":10}`,
		),
		ServiceName: "llm",
		SessionId:   "session-abc",
	}
	_, err := client.QuoteSession(ctx, request)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	request.RequestFields = &pricesrpc.RequestFields{
		Model:     "gpt-test",
		MaxTokens: 10,
		BodyBytes: 36,
	}
	_, err = client.QuoteSession(ctx, request)
	require.NoError(t, err)

	request.SessionId = ""
	request.RequestFields = nil
	_, err = client.QuoteSession(ctx, request)
	require.NoError(t, err)
}

// TestQuoteSessionRefusesNegativeLimits asserts that a negative max_tokens or
// n is refused rather than priced as unset, since some backends read a
// negative limit as no limit at all.
func TestQuoteSessionRefusesNegativeLimits(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := newTestClient(t, sessionTestConfig(
		filepath.Join(t.TempDir(), "state.json"),
	))

	for _, fields := range []*pricesrpc.RequestFields{
		{Model: "gpt-test", MaxTokens: -1, BodyBytes: 10},
		{Model: "gpt-test", N: -1, BodyBytes: 10},
	} {
		_, err := client.QuoteSession(
			ctx, &pricesrpc.QuoteSessionRequest{
				Path:          "/v1/chat/completions",
				ServiceName:   "llm",
				SessionId:     "session-abc",
				RequestFields: fields,
			},
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
}

// TestQuoteSessionRejectsUnknownModel asserts a model the seller never priced
// is refused rather than quoted at another model's rate, matching what GetPrice
// already does.
func TestQuoteSessionRejectsUnknownModel(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	_, err := client.QuoteSession(ctx, &pricesrpc.QuoteSessionRequest{
		Path:            "/v1/chat/completions",
		HttpRequestText: chatRequestText("gpt-unpriced"),
		ServiceName:     "llm",
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestSettleSessionCostsPerDirection asserts a completed response is costed at
// the rate of each direction rather than at the blended estimate. An
// all-completion workload costs the seller the full output rate, and settling
// it at the blend would give the buyer nineteen msat of inference for eleven
// and a half.
func TestSettleSessionCostsPerDirection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	// 1000 prompt and 9000 completion tokens is 1000*4 + 9000*19 = 175000
	// msat, so 175 sats. The blended rate would have said 115.
	tail := sseChunk(
		`{"choices":[],"usage":{"prompt_tokens":1000,`+
			`"completion_tokens":9000,"total_tokens":10000}}`,
	) + sseChunk(`[DONE]`)

	resp, err := client.SettleSession(ctx, &pricesrpc.SettleSessionRequest{
		SessionId:       "session-1",
		Path:            "/v1/chat/completions",
		ServiceName:     "llm",
		HttpStatus:      200,
		ContentType:     sseContentType,
		Complete:        true,
		ResponseTail:    []byte(tail),
		EstimateSats:    115,
		HttpRequestText: chatRequestText("gpt-test"),
	})
	require.NoError(t, err)
	require.EqualValues(t, 175, resp.CostSats)
}

// TestSettleSessionUsesFieldsModel asserts that a settlement resolves its rates
// from the model in the fields aperture read from the whole body, not from the
// serialized prefix, which can name another model.
func TestSettleSessionUsesFieldsModel(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := sessionTestConfig(filepath.Join(t.TempDir(), "state.json"))
	cfg.Models["gpt-cheap"] = &ModelConfig{
		InputMsatPerToken:  1,
		OutputMsatPerToken: 1,
	}
	client := newTestClient(t, cfg)

	tail := sseChunk(
		`{"choices":[],"usage":{"prompt_tokens":1000,`+
			`"completion_tokens":9000,"total_tokens":10000}}`,
	) + sseChunk(`[DONE]`)

	resp, err := client.SettleSession(ctx, &pricesrpc.SettleSessionRequest{
		SessionId:       "session-1",
		Path:            "/v1/chat/completions",
		ServiceName:     "llm",
		HttpStatus:      200,
		ContentType:     sseContentType,
		Complete:        true,
		ResponseTail:    []byte(tail),
		EstimateSats:    200,
		HttpRequestText: chatRequestText("gpt-cheap"),
		RequestFields:   &pricesrpc.RequestFields{Model: "gpt-test"},
	})
	require.NoError(t, err)

	// Costed at gpt-test: 1000*4 + 9000*19 = 175000 msat. The cheap
	// model would have said 10.
	require.EqualValues(t, 175, resp.CostSats)
}

// TestSettleSessionFallsBackToEstimate asserts that a response the pricer
// cannot cost settles at the estimate rather than at zero. Returning zero would
// make every truncated stream, unexpected content type, or compressed body a
// free request, which is a far worse failure than charging what the buyer was
// quoted.
func TestSettleSessionFallsBackToEstimate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	// A fresh message per case: a protobuf message carries a mutex and must
	// not be copied.
	base := func() *pricesrpc.SettleSessionRequest {
		return &pricesrpc.SettleSessionRequest{
			SessionId:       "session-2",
			Path:            "/v1/chat/completions",
			ServiceName:     "llm",
			HttpStatus:      200,
			ContentType:     sseContentType,
			Complete:        true,
			EstimateSats:    42,
			HttpRequestText: chatRequestText("gpt-test"),
		}
	}

	tests := []struct {
		name    string
		mutate  func(*pricesrpc.SettleSessionRequest)
		wantSat int64
	}{{
		name: "no usage object in the tail",
		mutate: func(r *pricesrpc.SettleSessionRequest) {
			r.ResponseTail = []byte(sseChunk(`[DONE]`))
		},
		wantSat: 42,
	}, {
		name: "client disconnected mid stream",
		mutate: func(r *pricesrpc.SettleSessionRequest) {
			r.Complete = false
			r.ResponseTail = []byte(sseChunk(
				`{"choices":[{"delta":{"content":"hi"}}]}`,
			))
		},
		wantSat: 42,
	}, {
		name: "a model the seller never priced",
		mutate: func(r *pricesrpc.SettleSessionRequest) {
			r.HttpRequestText = chatRequestText("gpt-unpriced")
			r.ResponseTail = []byte(sseChunk(
				`{"choices":[],"usage":{"prompt_tokens":10,` +
					`"completion_tokens":10,` +
					`"total_tokens":20}}`,
			))
		},
		wantSat: 42,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := base()
			tc.mutate(req)

			resp, err := client.SettleSession(ctx, req)
			require.NoError(t, err)
			require.EqualValues(t, tc.wantSat, resp.CostSats)
		})
	}
}

// TestSettleSessionCostsUnsplitUsage asserts a usage object carrying only a
// total is costed at the blended rate, which is the same assumption the
// estimate was made under.
func TestSettleSessionCostsUnsplitUsage(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	tail := sseChunk(
		`{"choices":[],"usage":{"total_tokens":2000}}`,
	) + sseChunk(`[DONE]`)

	resp, err := client.SettleSession(ctx, &pricesrpc.SettleSessionRequest{
		SessionId:       "session-3",
		Path:            "/v1/chat/completions",
		ServiceName:     "llm",
		HttpStatus:      200,
		ContentType:     sseContentType,
		Complete:        true,
		ResponseTail:    []byte(tail),
		EstimateSats:    12,
		HttpRequestText: chatRequestText("gpt-test"),
	})
	require.NoError(t, err)

	// 2000 tokens at the blended 11.5 msat rate is 23000 msat, 23 sats.
	require.EqualValues(t, 23, resp.CostSats)
}

// TestSettleSessionRoundsTowardsTheSeller asserts a sub-satoshi cost never
// settles to zero. Inference is priced in millisatoshis, so a short request
// costs a fraction of a satoshi, and rounding it down would make small requests
// free.
func TestSettleSessionRoundsTowardsTheSeller(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "state.json")
	client := newTestClient(t, sessionTestConfig(statePath))

	// One prompt token and one completion token is 23 msat, well under a
	// satoshi.
	tail := sseChunk(
		`{"choices":[],"usage":{"prompt_tokens":1,` +
			`"completion_tokens":1,"total_tokens":2}}`,
	)

	resp, err := client.SettleSession(ctx, &pricesrpc.SettleSessionRequest{
		SessionId:       "session-4",
		Path:            "/v1/chat/completions",
		ServiceName:     "llm",
		HttpStatus:      200,
		ContentType:     sseContentType,
		Complete:        true,
		ResponseTail:    []byte(tail),
		EstimateSats:    12,
		HttpRequestText: chatRequestText("gpt-test"),
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.CostSats)
}

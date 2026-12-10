package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lightninglabs/aperture/pricer"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	chatPath      = "/v1/chat/completions"
	responsesPath = "/v1/responses"
	bareTestBody  = `{"model":"gpt-test"}`
	chatMax50     = `{"model":"gpt-test","max_tokens":50}`
)

// TestWithOutputLimit checks that the output limit is set in the first field
// when the body sets none of the fields or sets the first to null, and that a
// limit the body sets in any of them is kept.
func TestWithOutputLimit(t *testing.T) {
	chat := []string{
		pricer.OutputLimitMaxCompletionTokens,
		pricer.OutputLimitMaxTokens,
	}

	tests := map[string]struct {
		body string
		want string
	}{
		"absent": {
			body: `{"temperature":1}`,
			want: `{"max_completion_tokens":7,"temperature":1}`,
		},
		"empty object": {
			body: ` {}`,
			want: ` {"max_completion_tokens":7}`,
		},
		"null": {
			body: `{"max_completion_tokens":null,"a":1}`,
			want: `{"max_completion_tokens":7,"a":1}`,
		},
		"null second field": {
			body: `{"max_tokens":null}`,
			want: `{"max_completion_tokens":7,"max_tokens":null}`,
		},
		"set": {
			body: `{"max_completion_tokens":3}`,
			want: `{"max_completion_tokens":3}`,
		},
		"second field set": {
			body: `{"max_tokens":3}`,
			want: `{"max_tokens":3}`,
		},
		"another field set": {
			body: `{"max_output_tokens":3}`,
			want: `{"max_completion_tokens":7,"max_output_tokens":3}`,
		},
		"not an object": {
			body: `[1]`,
			want: `[1]`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := withOutputLimit([]byte(tc.body), chat, 7)
			require.Equal(t, tc.want, string(got))
		})
	}
}

// TestServiceOutputLimitFields checks the fields each path reads its output
// limit from, and that only Chat Completions follows the service's setting.
func TestServiceOutputLimitFields(t *testing.T) {
	defaults := &Service{}
	ollama := &Service{}
	ollama.DynamicPrice.OutputLimitField = pricer.OutputLimitMaxTokens

	chat := []string{
		pricer.OutputLimitMaxCompletionTokens,
		pricer.OutputLimitMaxTokens,
	}
	maxTokens := []string{pricer.OutputLimitMaxTokens}
	maxOutput := []string{fieldMaxOutputTokens}

	tests := []struct {
		path    string
		want    []string
		wantSet []string
	}{
		{chatPath, chat, maxTokens},
		{chatPath + "/", chat, maxTokens},
		{chatPath + "//", chat, maxTokens},
		{chatPath + "/x", nil, nil},
		{responsesPath, maxOutput, maxOutput},
		{"/v1/messages", maxTokens, maxTokens},
		{"/v1/completions", maxTokens, maxTokens},
		{"/v1/embeddings", nil, nil},
		{responsesPath + "/resp_1", nil, nil},
		{"/v1/messages/count_tokens", nil, nil},
		{"/api/chat", nil, nil},
	}
	for _, tc := range tests {
		require.Equal(t, tc.want, defaults.outputLimitFields(tc.path),
			tc.path)
		require.Equal(t, tc.wantSet, ollama.outputLimitFields(tc.path),
			tc.path)
	}
}

// TestServiceBackendPath checks that the output limit field is chosen from the
// path the backend gets, after the service's rewrite prefix, and that the
// request's own path is left as it was.
func TestServiceBackendPath(t *testing.T) {
	rewritten := &Service{}
	rewritten.Rewrite.Prefix = "/v1/chat"

	r := httptest.NewRequest(http.MethodPost, "http://proxy/completions", nil)
	require.Equal(t, "/v1/chat/completions", rewritten.backendPath(r))
	require.Equal(t, "/completions", r.URL.Path)
	require.Equal(
		t, []string{
			pricer.OutputLimitMaxCompletionTokens,
			pricer.OutputLimitMaxTokens,
		},
		rewritten.outputLimitFields(rewritten.backendPath(r)),
	)

	require.Equal(t, "/completions", (&Service{}).backendPath(r))

	body := []byte(`{"model":"m"}`)
	limitSessionOutput(r, rewritten, &pricer.RequestFields{}, body, 50)
	got, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"m","max_completion_tokens":50}`, string(got))
}

// serveSessionPostTo sends a JSON session request with the given body to path.
func serveSessionPostTo(p *Proxy, path,
	body string) *httptest.ResponseRecorder {

	req := httptest.NewRequest(
		http.MethodPost, "http://proxy"+path, strings.NewReader(body),
	)
	req.RemoteAddr = testRemoteAddr
	req.Header.Set(hdrContentType, jsonMediaType)

	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	return recorder
}

// TestSessionRequestOutputLimit checks that the backend gets the output limit
// a session request was charged for in the field it reads on that path,
// whichever limit field the request used, and that a limit already in that
// field is left alone.
func TestSessionRequestOutputLimit(t *testing.T) {
	tests := []struct {
		name        string
		limitField  string
		quotedLimit int64
		path        string
		body        string
		want        string
	}{{
		name:        "chat without a limit",
		quotedLimit: 4096,
		path:        chatPath,
		body:        bareTestBody,
		want:        `{"max_completion_tokens":4096,"model":"gpt-test"}`,
	}, {
		name:        "chat without a limit, max_tokens backend",
		limitField:  pricer.OutputLimitMaxTokens,
		quotedLimit: 4096,
		path:        chatPath,
		body:        bareTestBody,
		want:        `{"max_tokens":4096,"model":"gpt-test"}`,
	}, {
		name:       "chat limit in the field the backend ignores",
		limitField: pricer.OutputLimitMaxTokens,
		path:       chatPath,
		body:       `{"model":"gpt-test","max_completion_tokens":10}`,
		want: `{"max_tokens":10,"model":"gpt-test",` +
			`"max_completion_tokens":10}`,
	}, {
		name: "chat limit in max_tokens",
		path: chatPath,
		body: chatMax50,
		want: chatMax50,
	}, {
		name: "chat limit in both fields",
		path: chatPath,
		body: `{"max_tokens":50,"max_completion_tokens":10}`,
		want: `{"max_tokens":50,"max_completion_tokens":10}`,
	}, {
		name: "responses with its own limit",
		path: responsesPath,
		body: `{"model":"gpt-test","max_output_tokens":5}`,
		want: `{"model":"gpt-test","max_output_tokens":5}`,
	}, {
		name: "responses with a chat limit",
		path: responsesPath,
		body: chatMax50,
		want: `{"max_output_tokens":50,"model":"gpt-test",` +
			`"max_tokens":50}`,
	}, {
		name:        "messages with a null limit",
		quotedLimit: 4096,
		path:        "/v1/messages",
		body:        `{"model":"gpt-test","max_tokens":null}`,
		want:        `{"model":"gpt-test","max_tokens":4096}`,
	}, {
		name:        "streaming chat",
		quotedLimit: 4096,
		path:        chatPath,
		body:        `{"model":"gpt-test","stream":true}`,
		want: `{"max_completion_tokens":4096,"stream_options":` +
			`{"include_usage":true},"model":"gpt-test",` +
			`"stream":true}`,
	}, {
		name:        "a path without a known limit field",
		quotedLimit: 4096,
		path:        "/v1/embeddings",
		body:        bareTestBody,
		want:        bareTestBody,
	}, {
		name: "no limit set or quoted",
		path: chatPath,
		body: bareTestBody,
		want: bareTestBody,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _, sessionPricer := newHoldProxy(t, 7)
			sessionPricer.quote.MaxTokens = tc.quotedLimit
			p.services[0].DynamicPrice.OutputLimitField = tc.limitField
			bodies := bodyBackend(t, p)

			response := serveSessionPostTo(p, tc.path, tc.body)
			require.Equal(t, http.StatusNoContent, response.Code)
			require.Equal(t, tc.want, <-bodies)
		})
	}
}

// TestSessionRequestOutputLimitFromMeterd checks, against a real meterd, that
// a chat request without a limit reaches the backend limited to the output
// meterd charged it for.
func TestSessionRequestOutputLimitFromMeterd(t *testing.T) {
	p, _, _, _ := newHoldProxy(t, 7)
	p.services[0].pricer = newMeterdPricer(t)
	bodies := bodyBackend(t, p)

	response := serveSessionPostTo(
		p, chatPath, bareTestBody,
	)
	require.Equal(t, http.StatusNoContent, response.Code)
	require.Equal(
		t, `{"max_completion_tokens":1000,"model":"gpt-test"}`,
		<-bodies,
	)
}

// TestSessionRequestPricesMaxOutputTokens checks that a Responses limit is
// priced like the Chat Completions ones, and that it must be a whole number of
// at least 1 written in one letter case.
func TestSessionRequestPricesMaxOutputTokens(t *testing.T) {
	p, received, _, sessionPricer := newHoldProxy(t, 7)

	body := `{"model":"gpt-test","max_tokens":5,"max_output_tokens":80}`
	response := serveSessionPostTo(p, responsesPath, body)
	require.Equal(t, http.StatusNoContent, response.Code)
	<-received
	require.EqualValues(t, 80, sessionPricer.quotedFields.MaxTokens)

	for _, refused := range []string{
		`{"model":"gpt-test","max_output_tokens":0}`,
		`{"model":"gpt-test","max_output_tokens":1.5}`,
		`{"model":"gpt-test","max_output_tokens":5,` +
			`"Max_Output_Tokens":9999}`,
	} {
		p, received, settler, _ := newHoldProxy(t, 50)
		response := serveSessionPostTo(p, responsesPath, refused)
		requireRefusedWithChargeBack(
			t, response.Code, http.StatusBadRequest, received,
			settler,
		)
	}
}

// TestSessionRequestOutputLimitWithoutSessionRPCs checks that a pricer without
// the session RPCs, which quotes no limit, leaves a request that sets none
// without one, and that a limit the request sets still reaches the field its
// backend reads.
func TestSessionRequestOutputLimitWithoutSessionRPCs(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{{
		name: "no limit",
		body: bareTestBody,
		want: bareTestBody,
	}, {
		name: "limit in the field the backend ignores",
		body: `{"max_completion_tokens":10}`,
		want: `{"max_tokens":10,"max_completion_tokens":10}`,
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _, _, sessionPricer := newHoldProxy(t, 7)
			sessionPricer.quote.MaxTokens = 4096
			sessionPricer.quoteErr = status.Error(
				codes.Unimplemented, "not implemented",
			)
			sessionPricer.price = 7
			p.services[0].DynamicPrice.OutputLimitField =
				pricer.OutputLimitMaxTokens
			bodies := bodyBackend(t, p)

			response := serveSessionPostTo(p, chatPath, tc.body)
			require.Equal(t, http.StatusNoContent, response.Code)
			require.Equal(t, tc.want, <-bodies)
		})
	}
}

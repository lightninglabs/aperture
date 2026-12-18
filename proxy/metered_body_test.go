package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/lightninglabs/aperture/pricer"
	"github.com/stretchr/testify/require"
)

// TestWithCompletionLimit checks that a body's completion limit is lowered to
// the reserved limit, that a smaller one is kept, and that a limit is only
// added on a completions endpoint.
func TestWithCompletionLimit(t *testing.T) {
	t.Parallel()

	const (
		chat        = "/v1/chat/completions"
		completions = "/v1/completions"
	)

	testCases := []struct {
		name string
		path string
		body string
		want string
	}{{
		name: "chat without a limit",
		path: chat,
		body: `{"model":"m","messages":[]}`,
		want: `{"max_completion_tokens":50,"model":"m","messages":[]}`,
	}, {
		name: "chat path with a trailing slash",
		path: chat + "/",
		body: `{"model":"t"}`,
		want: `{"max_completion_tokens":50,"model":"t"}`,
	}, {
		name: "legacy completions without a limit",
		path: completions,
		body: `{"model":"m","prompt":"hi"}`,
		want: `{"max_tokens":50,"model":"m","prompt":"hi"}`,
	}, {
		name: "empty object",
		path: chat,
		body: `{}`,
		want: `{"max_completion_tokens":50}`,
	}, {
		name: "larger max_tokens is lowered",
		path: chat,
		body: `{"model":"m","max_tokens":100000,"messages":[]}`,
		want: `{"model":"m","max_tokens":50,"messages":[]}`,
	}, {
		name: "zero max_tokens is set",
		path: chat,
		body: `{"model":"m","max_tokens":0,"messages":[]}`,
		want: `{"model":"m","max_tokens":50,"messages":[]}`,
	}, {
		name: "negative max_completion_tokens is set",
		path: chat,
		body: `{"model":"m","max_completion_tokens":-1}`,
		want: `{"model":"m","max_completion_tokens":50}`,
	}, {
		name: "smaller max_tokens is kept",
		path: chat,
		body: `{"model":"m","max_tokens":20,"messages":[]}`,
		want: `{"model":"m","max_tokens":20,"messages":[]}`,
	}, {
		name: "equal limit is kept",
		path: chat,
		body: `{"max_completion_tokens":50,"n":1}`,
		want: `{"max_completion_tokens":50,"n":1}`,
	}, {
		name: "null limit is set",
		path: chat,
		body: `{"model":"m","max_completion_tokens":null}`,
		want: `{"model":"m","max_completion_tokens":50}`,
	}, {
		name: "string limit is set",
		path: chat,
		body: `{"model":"m","max_tokens":"100000"}`,
		want: `{"model":"m","max_tokens":50}`,
	}, {
		name: "both limits are checked on their own",
		path: chat,
		body: `{"max_tokens":20,"model":"m",` +
			`"max_completion_tokens":  9000}`,
		want: `{"max_tokens":20,"model":"m",` +
			`"max_completion_tokens":  50}`,
	}, {
		name: "both limits lowered",
		path: chat,
		body: `{"max_completion_tokens":9000,"max_tokens":8000}`,
		want: `{"max_completion_tokens":50,"max_tokens":50}`,
	}, {
		name: "messages endpoint keeps its own max_tokens field",
		path: "/v1/messages",
		body: `{"model":"m","max_tokens":4096}`,
		want: `{"model":"m","max_tokens":50}`,
	}, {
		name: "other endpoint without a limit is left alone",
		path: "/v1/embeddings",
		body: `{"model":"m","input":"hi"}`,
		want: `{"model":"m","input":"hi"}`,
	}, {
		name: "not a JSON object",
		path: chat,
		body: `[1,2]`,
		want: `[1,2]`,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, changed := withCompletionLimit(
				[]byte(tc.body), tc.path, 50,
			)
			require.Equal(t, tc.want, string(got))
			require.Equal(t, tc.body != tc.want, changed)
		})
	}
}

// TestWithPricedFieldsFirst checks that the priced fields of a body larger
// than the pricer's prefix are moved ahead of it, that the body still decodes
// to the same object, and that a body with them inside the prefix is left as
// sent.
func TestWithPricedFieldsFirst(t *testing.T) {
	t.Parallel()

	prompt := strings.Repeat("a", 2*pricer.MaxPricerBodyBytes)

	t.Run("fields past the prefix", func(t *testing.T) {
		t.Parallel()

		body := `{"messages":[{"role":"user","content":"` + prompt +
			`"}], "temperature" : 0.5,"max_tokens": 9000,` +
			`"model":"m","n":2}`

		got, moved := withPricedFieldsFirst([]byte(body))
		require.True(t, moved)
		require.True(t, strings.HasPrefix(
			string(got), `{"max_tokens": 9000,"model":"m","n":2,`,
		))

		var want, have map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &want))
		require.NoError(t, json.Unmarshal(got, &have))
		require.Equal(t, want, have)
	})

	t.Run("fields inside the prefix", func(t *testing.T) {
		t.Parallel()

		body := `{"model":"m","max_tokens":9000,"messages":` +
			`[{"role":"user","content":"` + prompt + `"}]}`

		got, moved := withPricedFieldsFirst([]byte(body))
		require.False(t, moved)
		require.Equal(t, body, string(got))
	})

	t.Run("small body", func(t *testing.T) {
		t.Parallel()

		body := `{"messages":[],"model":"m"}`

		got, moved := withPricedFieldsFirst([]byte(body))
		require.False(t, moved)
		require.Equal(t, body, string(got))
	})

	// A number that ends on the last byte of the prefix could go on past
	// it for all the pricer can tell, so it is moved too.
	t.Run("field ends on the last byte of the prefix", func(t *testing.T) {
		t.Parallel()

		head, tail := `{"model":"m","pad":"`, `","n":64}`
		pad := pricer.MaxPricerBodyBytes + 1 - len(head) - len(tail)
		body := head + strings.Repeat("a", pad) + tail
		require.Equal(t, byte('4'), body[pricer.MaxPricerBodyBytes-1])

		got, moved := withPricedFieldsFirst([]byte(body))
		require.True(t, moved)
		require.True(t, strings.HasPrefix(
			string(got), `{"model":"m","n":64,"pad":"`,
		))
	})

	t.Run("whitespace before the object", func(t *testing.T) {
		t.Parallel()

		body := strings.Repeat(" ", pricer.MaxPricerBodyBytes) +
			`{"messages":[],"model":"m","n":64}`

		got, moved := withPricedFieldsFirst([]byte(body))
		require.True(t, moved)
		require.Equal(
			t, `{"model":"m","n":64,"messages":[]}`, string(got),
		)
	})
}

// TestPrepareMeteredBodyPricedFieldsInPrefix checks that the body the pricer
// is sent has every priced field inside its prefix after all edits, and that
// a body whose priced fields cannot be put there is refused.
func TestPrepareMeteredBodyPricedFieldsInPrefix(t *testing.T) {
	t.Parallel()

	newRequest := func(body string) *http.Request {
		r := httptest.NewRequest(
			http.MethodPost, "/v1/chat/completions",
			strings.NewReader(body),
		)
		r.Header.Set("Content-Type", "application/json")

		return r
	}

	// The body fits the prefix exactly as sent, and the stream option
	// that is added to it pushes its last field out.
	t.Run("stream option pushes a field out", func(t *testing.T) {
		t.Parallel()

		head, tail := `{"model":"m","stream":true,"pad":"`, `","n":64}`
		pad := pricer.MaxPricerBodyBytes - len(head) - len(tail)
		body := head + strings.Repeat("a", pad) + tail
		require.Len(t, body, pricer.MaxPricerBodyBytes)

		prepared, err := prepareMeteredBody(newRequest(body))
		require.NoError(t, err)

		prefix := string(prepared.data[:pricer.MaxPricerBodyBytes])
		require.Contains(t, prefix, `"n":64,`)
		require.Contains(t, prefix, `"model":"m",`)

		var want, have map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &want))
		require.NoError(t, json.Unmarshal(prepared.data, &have))
		delete(have, "stream_options")
		require.Equal(t, want, have)
	})

	// Whitespace inside a field moves with it, so the fields behind it
	// stay out of the prefix wherever the field is put.
	t.Run("padded field is refused", func(t *testing.T) {
		t.Parallel()

		body := `{"model":"m","max_tokens"` +
			strings.Repeat(" ", pricer.MaxPricerBodyBytes) +
			`:16000,"n":64,"messages":[]}`

		_, err := prepareMeteredBody(newRequest(body))
		require.ErrorIs(t, err, errAmbiguousBody)
	})
}

// TestCheckMeteredAccessLimitsCompletion checks that an admitted request is
// forwarded with the completion limit the pricer reserved for, with a
// Content-Length to match, and that the pricer reads priced fields that the
// client put past the prefix it is sent.
func TestCheckMeteredAccessLimitsCompletion(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	newRequest := func(body string) *http.Request {
		r := httptest.NewRequest(
			http.MethodPost, "/v1/chat/completions",
			strings.NewReader(body),
		)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", authHeaderForMacaroon(t, mac))

		return r
	}

	t.Run("limit added", func(t *testing.T) {
		t.Parallel()

		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{
			Allowed:         true,
			CompletionLimit: 4096,
		}
		svc := newMeteredService(fake)

		const (
			body = `{"model":"m","messages":[]}`
			want = `{"max_completion_tokens":4096,"model":"m",` +
				`"messages":[]}`
		)

		r, proceed := (&Proxy{}).checkMeteredAccess(
			httptest.NewRecorder(), newRequest(body), svc,
			"inference",
		)
		require.True(t, proceed)

		got, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
		require.EqualValues(t, len(want), r.ContentLength)
		require.Equal(
			t, strconv.Itoa(len(want)),
			r.Header.Get("Content-Length"),
		)
	})

	t.Run("no limit", func(t *testing.T) {
		t.Parallel()

		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
		svc := newMeteredService(fake)

		const body = `{"model":"m","messages":[]}`

		r, proceed := (&Proxy{}).checkMeteredAccess(
			httptest.NewRecorder(), newRequest(body), svc,
			"inference",
		)
		require.True(t, proceed)

		got, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, body, string(got))
	})

	t.Run("fields past the prefix", func(t *testing.T) {
		t.Parallel()

		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{
			Allowed:         true,
			CompletionLimit: 9000,
		}
		price := &serializingPricer{fakeMeteredPricer: fake}
		svc := newMeteredService(fake)
		svc.pricer = price

		body := `{"messages":[{"role":"user","content":"` +
			strings.Repeat("a", 2*pricer.MaxPricerBodyBytes) +
			`"}],"max_tokens":9000,"model":"m"}`

		r, proceed := (&Proxy{}).checkMeteredAccess(
			httptest.NewRecorder(), newRequest(body), svc,
			"inference",
		)
		require.True(t, proceed)

		require.Contains(
			t, price.reqText, `{"max_tokens":9000,"model":"m",`,
		)

		// The client's own limit is what was reserved, so it stands.
		got, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Len(t, got, len(body))
		require.EqualValues(t, len(body), r.ContentLength)
	})
}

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

// TestCheckCompletionCount checks which prompt and best_of values a body may
// have on a path ending in /completions, and that other endpoints are left
// alone.
func TestCheckCompletionCount(t *testing.T) {
	t.Parallel()

	const (
		chat        = "/v1/chat/completions"
		completions = "/v1/completions"
	)

	// Padding longer than the prefix the pricer is sent.
	pad := strings.Repeat("a", 2*pricer.MaxPricerBodyBytes)

	testCases := []struct {
		name string
		path string
		body string
		want error
	}{{
		name: "string prompt",
		body: `{"model":"m","prompt":"hi"}`,
	}, {
		name: "no prompt",
		body: `{"model":"m"}`,
	}, {
		name: "null prompt",
		body: `{"model":"m","prompt":null}`,
	}, {
		name: "array of one string",
		body: `{"model":"m","prompt":["hi"]}`,
	}, {
		name: "array of tokens",
		body: `{"model":"m","prompt":[1, 2 ,3]}`,
	}, {
		name: "array of one token array",
		body: `{"model":"m","prompt":[ [1,2,3] ]}`,
	}, {
		name: "empty array",
		body: `{"model":"m","prompt":[]}`,
	}, {
		name: "array of two strings",
		body: `{"model":"m","prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "array of two strings with whitespace",
		body: `{"model":"m","prompt": [ "a" , "b" ] }`,
		want: errPromptBatch,
	}, {
		name: "array of two token arrays",
		body: `{"model":"m","prompt":[[1,2],[3]]}`,
		want: errPromptBatch,
	}, {
		name: "array of two empty arrays",
		body: `{"model":"m","prompt":[[],[]]}`,
		want: errPromptBatch,
	}, {
		name: "string and token array",
		body: `{"model":"m","prompt":["a",[1]]}`,
		want: errPromptElements,
	}, {
		name: "token and string",
		body: `{"model":"m","prompt":[1,"a"]}`,
		want: errPromptElements,
	}, {
		name: "token and token array",
		body: `{"model":"m","prompt":[1,[2]]}`,
		want: errPromptElements,
	}, {
		name: "array of an object",
		body: `{"model":"m","prompt":[{"text":"a"}]}`,
		want: errPromptElements,
	}, {
		name: "array of null",
		body: `{"model":"m","prompt":[null]}`,
		want: errPromptElements,
	}, {
		name: "array of a fraction",
		body: `{"model":"m","prompt":[1.5]}`,
		want: errPromptElements,
	}, {
		name: "one array of strings",
		body: `{"model":"m","prompt":[["a","b"]]}`,
		want: errPromptElements,
	}, {
		name: "one array of arrays",
		body: `{"model":"m","prompt":[[[1],[2]]]}`,
		want: errPromptElements,
	}, {
		name: "case variant of prompt",
		body: `{"model":"m","Prompt":"hi"}`,
		want: errCountFieldCase,
	}, {
		name: "case variant of prompt with an array",
		body: `{"model":"m","PROMPT":["a","b"]}`,
		want: errCountFieldCase,
	}, {
		name: "case variant of best_of",
		body: `{"model":"m","prompt":"hi","BEST_OF":1}`,
		want: errCountFieldCase,
	}, {
		name: "unicode case variant of best_of",
		body: "{\"model\":\"m\",\"beſt_of\":1}",
		want: errCountFieldCase,
	}, {
		name: "best_of of 1 without n",
		body: `{"model":"m","prompt":"hi","best_of":1}`,
	}, {
		name: "best_of of 0 without n",
		body: `{"model":"m","prompt":"hi","best_of":0}`,
	}, {
		name: "null best_of",
		body: `{"model":"m","prompt":"hi","best_of":null}`,
	}, {
		name: "best_of equal to n",
		body: `{"model":"m","prompt":"hi","n":3,"best_of":3}`,
	}, {
		name: "best_of below n",
		body: `{"model":"m","prompt":"hi","best_of":2,"n":3}`,
	}, {
		name: "best_of above an absent n",
		body: `{"model":"m","prompt":"hi","best_of":2}`,
		want: errBestOf,
	}, {
		name: "best_of above n",
		body: `{"model":"m","prompt":"hi","n":3,"best_of":4}`,
		want: errBestOf,
	}, {
		name: "best_of above an n of 0",
		body: `{"model":"m","prompt":"hi","n":0,"best_of":2}`,
		want: errBestOf,
	}, {
		name: "best_of above a null n",
		body: `{"model":"m","prompt":"hi","n":null,"best_of":2}`,
		want: errBestOf,
	}, {
		name: "best_of of 1 with an n of 0",
		body: `{"model":"m","prompt":"hi","n":0,"best_of":1}`,
	}, {
		name: "fractional best_of",
		body: `{"model":"m","prompt":"hi","n":3,"best_of":2.0}`,
		want: errBestOf,
	}, {
		name: "exponent best_of",
		body: `{"model":"m","prompt":"hi","n":3,"best_of":1e0}`,
		want: errBestOf,
	}, {
		name: "string best_of",
		body: `{"model":"m","prompt":"hi","n":3,"best_of":"2"}`,
		want: errBestOf,
	}, {
		name: "best_of past the int64 range",
		body: `{"model":"m","best_of":99999999999999999999}`,
		want: errBestOf,
	}, {
		name: "prompt array past the prefix",
		body: `{"model":"m","pad":"` + pad + `","prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "best_of past the prefix",
		body: `{"model":"m","prompt":"` + pad + `","best_of":20}`,
		want: errBestOf,
	}, {
		name: "long string prompt",
		body: `{"model":"m","prompt":"` + pad + `","best_of":1}`,
	}, {
		name: "path with a trailing slash",
		path: completions + "/",
		body: `{"model":"m","prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "path under a prefix",
		path: "/openai/v1/completions",
		body: `{"model":"m","best_of":2}`,
		want: errBestOf,
	}, {
		name: "not a JSON object",
		body: `["a","b"]`,
	}, {
		name: "chat completions with a prompt array",
		path: chat,
		body: `{"model":"m","prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "chat completions with best_of",
		path: chat,
		body: `{"model":"m","messages":[],"best_of":5}`,
		want: errBestOf,
	}, {
		name: "chat completions with a case variant",
		path: chat,
		body: `{"model":"m","Prompt":"hi"}`,
		want: errCountFieldCase,
	}, {
		name: "chat completions without either field",
		path: chat,
		body: `{"model":"m","messages":[],"n":3}`,
	}, {
		name: "a model segment named chat",
		path: "/openai/deployments/chat/completions",
		body: `{"prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "path in another case",
		path: "/V1/Completions",
		body: `{"model":"m","prompt":["a","b"]}`,
		want: errPromptBatch,
	}, {
		name: "path with two trailing slashes",
		path: completions + "//",
		body: `{"model":"m","best_of":2}`,
		want: errBestOf,
	}, {
		name: "path that only contains completions",
		path: "/v1/completions/extra",
		body: `{"model":"m","prompt":["a","b"]}`,
	}, {
		name: "image endpoint with a prompt array",
		path: "/v1/images/generations",
		body: `{"model":"m","prompt":["a","b"],"best_of":5}`,
	}, {
		name: "n longer than an int64",
		body: `{"model":"m","n":99999999999999999999,"best_of":5}`,
		want: errBestOf,
	}, {
		name: "fractional n",
		body: `{"model":"m","n":2.0,"best_of":2}`,
		want: errBestOf,
	}, {
		name: "path that is only the suffix",
		path: "/completions",
		body: `{"model":"m","best_of":2}`,
		want: errBestOf,
	}, {
		name: "path ending in a longer word",
		path: "/v1/xcompletions",
		body: `{"model":"m","prompt":["a","b"]}`,
	}, {
		name: "two strings split by a tab, a line feed and a return",
		body: "{\"model\":\"m\",\"prompt\":[\t\"a\"\n,\r\"b\"]}",
		want: errPromptBatch,
	}, {
		name: "tokens split by a tab, a line feed and a return",
		body: "{\"model\":\"m\",\"prompt\":[\t0\n,\r9]}",
	}, {
		name: "token array with whitespace",
		body: `{"model":"m","prompt":[[1, 2 ]]}`,
	}, {
		name: "negative tokens",
		body: `{"model":"m","prompt":[-1, 0, 10, 9]}`,
	}, {
		name: "negative token in a token array",
		body: `{"model":"m","prompt":[[-1,0,9]]}`,
	}, {
		name: "token of 19 digits",
		body: `{"model":"m","prompt":[1234567890123456789]}`,
	}, {
		name: "negative token of 19 digits",
		body: `{"model":"m","prompt":[-1234567890123456789]}`,
	}, {
		name: "path shorter than the suffix",
		path: "/v1",
		body: `{"model":"m","prompt":["a","b"]}`,
	}, {
		name: "long token prompt",
		body: `{"model":"m","prompt":[` +
			strings.Repeat("1, ", 50_000) + `2]}`,
	}, {
		name: "one string with escaped quotes and a comma",
		body: `{"model":"m","prompt":["a\",\"b"]}`,
	}, {
		name: "fraction in a token array",
		body: `{"model":"m","prompt":[[1,2.5]]}`,
		want: errPromptElements,
	}, {
		name: "token longer than an int64",
		body: `{"model":"m","prompt":[12345678901234567890]}`,
		want: errPromptElements,
	}, {
		name: "image endpoint with a string prompt",
		path: "/v1/images/generations",
		body: `{"model":"m","prompt":"a cat","n":2}`,
	}, {
		name: "responses endpoint with a prompt object",
		path: "/v1/responses",
		body: `{"model":"m","prompt":{"id":"p"},"input":"hi"}`,
	}, {
		name: "embeddings endpoint with an input array",
		path: "/v1/embeddings",
		body: `{"model":"m","input":["a","b"]}`,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := tc.path
			if path == "" {
				path = completions
			}

			err := checkCompletionCount([]byte(tc.body), path)
			if tc.want == nil {
				require.NoError(t, err)

				return
			}
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// TestCheckMeteredAccessRefusesCompletionBatches checks that a legacy
// completions request for more completions than its n is answered 400 before
// the pricer is asked or the request is forwarded, including when the field
// sits past the prefix the pricer sees, and that the same body is served on
// another endpoint.
func TestCheckMeteredAccessRefusesCompletionBatches(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	// Padding longer than the prefix the pricer is sent.
	pad := strings.Repeat("a", 2*pricer.MaxPricerBodyBytes)

	check := func(t *testing.T, path, body string) (*http.Request, bool,
		*httptest.ResponseRecorder, int32) {

		t.Helper()

		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
		counting := &countingMeteredPricer{fakeMeteredPricer: fake}
		svc := newMeteredService(fake)
		svc.pricer = counting

		r := httptest.NewRequest(
			http.MethodPost, path, strings.NewReader(body),
		)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", authHeaderForMacaroon(t, mac))

		w := httptest.NewRecorder()
		r, proceed := (&Proxy{}).checkMeteredAccess(
			w, r, svc, "inference",
		)

		return r, proceed, w, counting.authorized.Load()
	}

	refused := []struct {
		name string
		body string
		want completionCountError
	}{{
		name: "prompt array",
		body: `{"model":"m","prompt":["a","b"],"max_tokens":5}`,
		want: errPromptBatch,
	}, {
		name: "prompt array past the prefix",
		body: `{"model":"m","pad":"` + pad + `","prompt":[[1],[2]]}`,
		want: errPromptBatch,
	}, {
		name: "mixed prompt array",
		body: `{"model":"m","prompt":["a",1]}`,
		want: errPromptElements,
	}, {
		name: "best_of above n",
		body: `{"model":"m","prompt":"hi","n":2,"best_of":3}`,
		want: errBestOf,
	}, {
		name: "best_of past the prefix",
		body: `{"model":"m","prompt":"` + pad + `","best_of":20}`,
		want: errBestOf,
	}, {
		name: "case variant",
		body: `{"model":"m","prompt":"hi","Best_Of":20}`,
		want: errCountFieldCase,
	}}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, proceed, w, authorized := check(
				t, "/v1/completions", tc.body,
			)
			require.False(t, proceed)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), tc.want.Error())
			require.Zero(t, authorized)

			// A browser client can read the refusal.
			require.NotEmpty(t, w.Header().Get(
				"Access-Control-Allow-Origin",
			))
		})
	}

	allowed := []struct {
		name string
		path string
		body string
	}{{
		name: "one prompt with best_of equal to n",
		path: "/v1/completions",
		body: `{"model":"m","max_tokens":5,"prompt":["hi"],"n":2,` +
			`"best_of":2}`,
	}, {
		name: "token prompt",
		path: "/v1/completions",
		body: `{"model":"m","max_tokens":5,"prompt":[1,2,3]}`,
	}, {
		name: "string prompt on an image endpoint",
		path: "/v1/images/generations",
		body: `{"model":"m","prompt":"a cat"}`,
	}, {
		name: "prompt array on another endpoint",
		path: "/v1/responses",
		body: `{"model":"m","max_tokens":5,"prompt":["a","b"],` +
			`"best_of":3}`,
	}}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, proceed, _, authorized := check(t, tc.path, tc.body)
			require.True(t, proceed)
			require.EqualValues(t, 1, authorized)

			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(got))
		})
	}
}

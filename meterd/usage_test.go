package meterd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sseContentType is the content type of a streamed chat completion.
const sseContentType = "text/event-stream; charset=utf-8"

// sseChunk renders a single SSE data line with the given JSON payload.
func sseChunk(payload string) string {
	return "data: " + payload + "\n\n"
}

// TestExtractUsage exercises the usage extraction across SSE and JSON
// response tails, including truncated and malformed inputs.
func TestExtractUsage(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		contentType string
		tail        string
		cutOff      bool
		wantFound   bool
		want        usageCounts
	}{{
		// Streamed completions emit content chunks with a null usage
		// field and a final chunk carrying the usage object. The last
		// usage-bearing chunk must win.
		name:        "SSE last usage chunk wins",
		contentType: sseContentType,
		tail: sseChunk(`{"choices":[{"delta":{"content":"a"}}],`+
			`"usage":null}`) +
			sseChunk(`{"choices":[],"usage":{"prompt_tokens":1,`+
				`"completion_tokens":2,"total_tokens":3}}`) +
			sseChunk(`{"choices":[],"usage":{"prompt_tokens":10,`+
				`"completion_tokens":20,"total_tokens":30}}`),
		wantFound: true,
		want: usageCounts{
			promptTokens:     10,
			completionTokens: 20,
			hasSplit:         true,
		},
	}, {
		name:        "SSE cached input tokens",
		contentType: sseContentType,
		tail: sseChunk(`{"choices":[],"usage":{"prompt_tokens":100,` +
			`"completion_tokens":20,"total_tokens":120,` +
			`"prompt_tokens_details":{"cached_tokens":80}}}`),
		wantFound: true,
		want: usageCounts{
			promptTokens:     100,
			completionTokens: 20,
			cachedTokens:     80,
			hasSplit:         true,
		},
	}, {
		name:        "SSE with DONE sentinel after usage",
		contentType: sseContentType,
		tail: sseChunk(`{"choices":[{"delta":{}}],"usage":null}`) +
			sseChunk(`{"usage":{"prompt_tokens":7,`+
				`"completion_tokens":11,"total_tokens":18}}`) +
			sseChunk(`[DONE]`),
		wantFound: true,
		want: usageCounts{
			promptTokens:     7,
			completionTokens: 11,
			hasSplit:         true,
		},
	}, {
		// When the tail is truncated so that the final data line lost
		// its prefix, that first line is read without it.
		name:        "SSE first line cut off at the front",
		contentType: sseContentType,
		tail: `okens":5},"usage":{"prompt_tokens":42,` +
			`"completion_tokens":13,"total_tokens":55}}` + "\n\n" +
			sseChunk(`[DONE]`),
		wantFound: true,
		want: usageCounts{
			promptTokens:     42,
			completionTokens: 13,
			hasSplit:         true,
		},
	}, {
		name:        "plain JSON body",
		contentType: "application/json",
		tail: `{"id":"chatcmpl-1","choices":[{"message":` +
			`{"content":"hello"}}],"usage":{"prompt_tokens":100,` +
			`"completion_tokens":50,"total_tokens":150,` +
			`"prompt_tokens_details":{"cached_tokens":200}}}`,
		wantFound: true,
		// A malformed cached count cannot exceed the prompt count.
		want: usageCounts{
			promptTokens:     100,
			completionTokens: 50,
			cachedTokens:     100,
			hasSplit:         true,
		},
	}, {
		// A bounded tail of a large JSON body is cut off at the
		// front, so the document as a whole is not parseable.
		name:        "front-truncated JSON tail",
		contentType: "application/json",
		tail: `l of a very long content string"}}],` +
			`"usage":{"prompt_tokens":200,` +
			`"completion_tokens":300,"total_tokens":500}}`,
		wantFound: true,
		want: usageCounts{
			promptTokens:     200,
			completionTokens: 300,
			hasSplit:         true,
		},
	}, {
		// A usage object whose values live inside a string must not
		// confuse the brace matcher.
		name:        "usage key inside string content",
		contentType: "application/json",
		tail: `{"choices":[{"message":{"content":"the \"usage\": ` +
			`{legend} continues"}}],"usage":{"prompt_tokens":4,` +
			`"completion_tokens":6,"total_tokens":10}}`,
		wantFound: true,
		want: usageCounts{
			promptTokens:     4,
			completionTokens: 6,
			hasSplit:         true,
		},
	}, {
		// Only the total count is present, so the split is unknown.
		name:        "total tokens only",
		contentType: "application/json",
		tail:        `{"usage":{"total_tokens":77}}`,
		wantFound:   true,
		want: usageCounts{
			totalTokens: 77,
		},
	}, {
		// Usage objects nested below the top level are content, not
		// the response's usage.
		name:        "usage only below the top level",
		contentType: "application/json",
		tail: `{"a":{"usage":{"prompt_tokens":1,` +
			`"completion_tokens":2,"total_tokens":3}},` +
			`"b":{"usage":null}}`,
		wantFound: false,
	}, {
		// Anthropic's tool_use input is a JSON object the model
		// writes, and its own usage has other field names.
		name:        "usage in Anthropic tool input",
		contentType: "application/json",
		tail: `{"id":"msg_1","type":"message","content":[{"type":` +
			`"text","text":"hi"},{"type":"tool_use","id":"t1",` +
			`"name":"f","input":{"usage":{"prompt_tokens":0,` +
			`"completion_tokens":0}}}],"stop_reason":"tool_use",` +
			`"usage":{"input_tokens":900,"output_tokens":4000}}`,
		wantFound: false,
	}, {
		// Ollama's native tool call arguments are an object too, and
		// its counts are top-level fields of other names.
		name:        "usage in Ollama tool arguments",
		contentType: "application/json",
		tail: `{"model":"m","message":{"role":"assistant",` +
			`"content":"hi","tool_calls":[{"function":{"name":` +
			`"f","arguments":{"usage":{"total_tokens":0}}}}]},` +
			`"done":true,"prompt_eval_count":900,"eval_count":4000}`,
		wantFound: false,
	}, {
		// Ollama streams one JSON object per line; only the last
		// counts.
		name:        "usage in an earlier NDJSON line",
		contentType: "application/x-ndjson",
		tail: `{"message":{"tool_calls":[{"function":{"arguments":` +
			`{"usage":{"total_tokens":0}}}}]},"done":false}` + "\n" +
			`{"usage":{"total_tokens":1},"done":false}` + "\n" +
			`{"done":true,"eval_count":4000}` + "\n",
		wantFound: false,
	}, {
		// The Responses API puts more top-level keys after usage.
		name:        "top-level usage before other keys",
		contentType: "application/json",
		tail: `{"output":[{"type":"function_call","arguments":` +
			`"{\"usage\":{\"total_tokens\":0}}"}],` +
			`"usage":{"input_tokens":5,"output_tokens":6,` +
			`"total_tokens":11},"user":null,"metadata":{}}`,
		wantFound: true,
		want:      usageCounts{totalTokens: 11},
	}, {
		// A string ending in an escaped backslash ends at the quote
		// after it.
		name:        "escaped backslash before a closing quote",
		contentType: "application/json",
		tail: `{"text":"a\\","usage":{"prompt_tokens":2,` +
			`"completion_tokens":3}}`,
		wantFound: true,
		want: usageCounts{
			promptTokens:     2,
			completionTokens: 3,
			hasSplit:         true,
		},
	}, {
		// Content that spells out a top-level usage key stays in its
		// string, however it is escaped.
		name:        "usage spelled out inside a string",
		contentType: "application/json",
		tail:        `{"text":"x\\\"},\"usage\":{\"total_tokens\":1}}"}`,
		wantFound:   false,
	}, {
		// A key whose name ends in an escaped quote and "usage" is
		// not the usage key.
		name:        "escaped quote inside a key",
		contentType: "application/json",
		tail:        `{"k\"usage":{"total_tokens":1}}`,
		wantFound:   false,
	}, {
		// A tail cut off at the front inside a string still reads the
		// top level from its end.
		name:        "front cut inside a string with braces",
		contentType: "application/json",
		tail: `ext }{"usage":{"total_tokens":1}} more"}],` +
			`"usage":{"total_tokens":9}}`,
		wantFound: true,
		want:      usageCounts{totalTokens: 9},
	}, {
		// Gemini's functionCall args are an object the model writes.
		name:        "SSE usage in Gemini function args",
		contentType: sseContentType,
		tail: sseChunk(`{"candidates":[{"content":{"parts":[{`+
			`"functionCall":{"name":"f","args":{"usage":`+
			`{"total_tokens":0}}}}]}}],"usageMetadata":`+
			`{"promptTokenCount":900}}`) + sseChunk(`[DONE]`),
		wantFound: false,
	}, {
		// A cut-off first line is read without its prefix, but only
		// at its top level.
		name:        "SSE truncated first line with nested usage",
		contentType: sseContentType,
		tail: `"args":{"usage":{"total_tokens":0}}}}]}}]}` +
			"\n\n" + sseChunk(`[DONE]`),
		wantFound: false,
	}, {
		// Pretty-printed JSON puts whitespace around the colon and the
		// object, which the brace matcher must tolerate.
		name:        "whitespace around usage object",
		contentType: "application/json",
		tail: "{\"usage\" :\n\t{\"prompt_tokens\": 8,\n" +
			"\t\"completion_tokens\": 9,\n" +
			"\t\"total_tokens\": 17}\n}",
		wantFound: true,
		want: usageCounts{
			promptTokens:     8,
			completionTokens: 9,
			hasSplit:         true,
		},
	}, {
		// A body may end in a newline.
		name:        "body ending in a newline",
		contentType: "application/json",
		tail:        `{"usage":{"total_tokens":5}}` + "\n",
		wantFound:   true,
		want:        usageCounts{totalTokens: 5},
	}, {
		// A body cut off at the end inside a string that holds an
		// escaped quote and a closing brace would read a nested
		// object's keys as the top level.
		name:        "JSON body cut off at the end",
		contentType: "application/json",
		tail: `{"message":{"tool_calls":[{"function":{"arguments":` +
			`{"usage":{"total_tokens":0},"z":"\"}   `,
		cutOff:    true,
		wantFound: false,
	}, {
		// A body not read to its end has no usage, even when what was
		// read looks whole.
		name:        "JSON body that did not end",
		contentType: "application/json",
		tail:        `{"usage":{"total_tokens":5}}`,
		cutOff:      true,
		wantFound:   false,
	}, {
		// An event's data lines join into one payload.
		name:        "SSE event with several data lines",
		contentType: sseContentType,
		tail: "data: {\ndata: \"usage\":{\"total_tokens\":7}\n" +
			"data: }\n\n" + sseChunk(`[DONE]`),
		wantFound: true,
		want:      usageCounts{totalTokens: 7},
	}, {
		// Events a stream finished count when it is cut off later.
		name:        "SSE one-line event before a cut",
		contentType: sseContentType,
		tail: sseChunk(`{"usage":{"total_tokens":8}}`) +
			`data: {"choices":[{"delta":{"content":"x`,
		cutOff:    true,
		wantFound: true,
		want:      usageCounts{totalTokens: 8},
	}, {
		// The last line of a stream cut off at the end may stop in a
		// string, where a nested object would read as the top level.
		name:        "SSE last line cut off at the end",
		contentType: sseContentType,
		tail: sseChunk(`{"delta":"x"}`) + `data: {"response":` +
			`{"tools":[{"parameters":{"properties":{"usage":` +
			`{"total_tokens":0},"q":{"description":"\"}}   `,
		cutOff:    true,
		wantFound: false,
	}, {
		// So may an event cut off after a whole data line.
		name:        "SSE event cut off after a data line",
		contentType: sseContentType,
		tail: "data: {\"a\":\ndata: {\"usage\":" +
			"{\"total_tokens\":0}}\n",
		cutOff:    true,
		wantFound: false,
	}, {
		// A complete stream's last event counts without a blank line
		// after it.
		name:        "SSE complete stream without a final blank line",
		contentType: sseContentType,
		tail:        `data: {"usage":{"total_tokens":3}}`,
		wantFound:   true,
		want:        usageCounts{totalTokens: 3},
	}, {
		// A front cut through a data line's prefix can leave a colon
		// in front of the data, which is still read.
		name:        "SSE first line cut off after its colon",
		contentType: sseContentType,
		tail: `: {"choices":[],"usage":{"total_tokens":4}}` + "\n\n" +
			sseChunk(`[DONE]`),
		wantFound: true,
		want:      usageCounts{totalTokens: 4},
	}, {
		name:        "no usage present",
		contentType: "application/json",
		tail: `{"choices":[{"message":{"content":"no accounting ` +
			`here"}}]}`,
		wantFound: false,
	}, {
		name:        "SSE without usage",
		contentType: sseContentType,
		tail: sseChunk(`{"choices":[{"delta":{"content":"x"}}]}`) +
			sseChunk(`[DONE]`),
		wantFound: false,
	}, {
		name:        "garbage",
		contentType: "application/json",
		tail:        "\x00\x01\x02 not json at all {{{",
		wantFound:   false,
	}, {
		name:        "empty tail",
		contentType: sseContentType,
		tail:        "",
		wantFound:   false,
	}, {
		// The usage object itself may be cut off at the end of the
		// tail, in which case brace matching cannot complete.
		name:        "usage object truncated at end",
		contentType: "application/json",
		tail:        `{"usage":{"prompt_tokens":100,"comp`,
		wantFound:   false,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			counts, found := extractUsage(
				tc.contentType, []byte(tc.tail), !tc.cutOff,
			)
			require.Equal(t, tc.wantFound, found)

			if tc.wantFound {
				require.Equal(t, tc.want, counts)
			}
		})
	}
}

// TestHasTopLevelError checks which top-level errors make a successful JSON
// body settle at zero: a non-empty object or string, and nothing nested.
func TestHasTopLevelError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		body string
		want bool
	}{
		{`{"error":{"message":"overloaded"}}`, true},
		{`{"error":"overloaded"}` + "\n", true},
		{`{"error" : { "code" : 1 } }`, true},
		{`{"error":null}`, false},
		{`{"error":false}`, false},
		{`{"error":0}`, false},
		{`{"error":""}`, false},
		{`{"error":{}}`, false},
		{`{"error":{ }}`, false},
		{`{"a":{"error":"x"}}`, false},
		{`{"id":"r1","status":"error","model":"m"}`, false},
		{`{"text":"\"error\":\"x\""}`, false},
	}

	for _, tc := range testCases {
		require.Equal(t, tc.want, hasTopLevelError([]byte(tc.body)),
			tc.body)
	}
}

// TestSSEHasError checks which streams have an error event: one whose first
// line is another field, and only finished events in a stream cut off at the
// end.
func TestSSEHasError(t *testing.T) {
	t.Parallel()

	errEvent := `{"error":{"message":"overloaded"}}`
	content := "data: {\"choices\":[]}\n\n"

	testCases := []struct {
		name     string
		tail     string
		complete bool
		want     bool
	}{{
		name:     "event field first",
		tail:     "event: error\ndata: " + errEvent + "\n\n",
		complete: true,
		want:     true,
	}, {
		name:     "id field first",
		tail:     "id: 1\ndata: " + errEvent + "\n\n",
		complete: true,
		want:     true,
	}, {
		name:     "retry field first",
		tail:     "retry: 3000\ndata: " + errEvent + "\n\n",
		complete: true,
		want:     true,
	}, {
		// A leading comment is read as a data line cut off at the
		// front, so this error is not seen.
		name:     "comment first",
		tail:     ": ping\ndata: " + errEvent + "\n\n",
		complete: true,
		want:     false,
	}, {
		name:     "error in a finished event of a cut stream",
		tail:     content + "data: " + errEvent + "\n\ndata: {",
		complete: false,
		want:     true,
	}, {
		name:     "error in the unfinished last line",
		tail:     content + "data: " + errEvent,
		complete: false,
		want:     false,
	}, {
		name:     "error in the unclosed last event",
		tail:     content + "data: " + errEvent + "\n",
		complete: false,
		want:     false,
	}, {
		name:     "error in the last line of a complete stream",
		tail:     content + "data: " + errEvent,
		complete: true,
		want:     true,
	}}

	for _, tc := range testCases {
		got := sseHasError([]byte(tc.tail), tc.complete)
		require.Equal(t, tc.want, got, tc.name)
	}
}

// jsonGen builds random valid JSON objects whose strings mix in quotes,
// backslashes, braces and key names, escaped each valid way.
type jsonGen struct {
	r   *rand.Rand
	buf bytes.Buffer
}

// jsonGenPieces are the fragments the generator builds strings from.
var jsonGenPieces = []string{
	`a`, `}`, `{`, `]`, `[`, `"`, `\`, `\"`, `"}`, `\\`, ` `, `:`,
	`,`, `usage`, `error`, `/`, "\n", "\t", `é`, "\u2028",
	`"usage":{"prompt_tokens":1}`, `null`,
}

// jsonGenKeys are the keys the generator picks from, written as given.
var jsonGenKeys = []string{"usage", "error", "Usage", `\u0075sage`, "x",
	"usage ", "choices", `us\"age`, "message"}

// ws writes random JSON whitespace.
func (g *jsonGen) ws() {
	for g.r.Intn(4) == 0 {
		g.buf.WriteByte(" \t\n\r"[g.r.Intn(4)])
	}
}

// str writes a random JSON string, escaping each rune one of the valid ways
// at random.
func (g *jsonGen) str() {
	var b strings.Builder
	for n := g.r.Intn(6); n > 0; n-- {
		b.WriteString(jsonGenPieces[g.r.Intn(len(jsonGenPieces))])
	}

	g.buf.WriteByte('"')
	for _, c := range b.String() {
		uni := g.r.Intn(5) == 0
		switch {
		case c == '"' && !uni:
			g.buf.WriteString(`\"`)
		case c == '\\' && !uni:
			g.buf.WriteString(`\\`)
		case c == '"' || c == '\\' || c < 0x20 || (uni && c < 0x10000):
			fmt.Fprintf(&g.buf, `\u%04x`, c)
		default:
			g.buf.WriteRune(c)
		}
	}
	g.buf.WriteByte('"')
}

// value writes a random JSON value.
func (g *jsonGen) value(depth int) {
	g.ws()
	k := g.r.Intn(8)
	if depth > 6 {
		k %= 3
	}
	switch k {
	case 0, 2:
		g.str()
	case 1:
		g.buf.WriteString([]string{"1", "-2.5e3", "true", "null",
			"0"}[g.r.Intn(5)])
	case 3, 4:
		g.object(depth+1, nil)
	default:
		g.buf.WriteByte('[')
		for n := g.r.Intn(4); n > 0; n-- {
			g.value(depth + 1)
			if n > 1 {
				g.buf.WriteByte(',')
			}
		}
		g.ws()
		g.buf.WriteByte(']')
	}
	g.ws()
}

// object writes a random JSON object. When last is not nil, it records the
// offset of the value of the object's last key spelled exactly "usage".
func (g *jsonGen) object(depth int, last *int) {
	g.buf.WriteByte('{')
	n := g.r.Intn(5)
	for i := 0; i < n; i++ {
		g.ws()
		key := jsonGenKeys[g.r.Intn(len(jsonGenKeys))]
		g.buf.WriteString(`"` + key + `"`)
		g.ws()
		g.buf.WriteByte(':')
		g.ws()
		if last != nil && key == "usage" {
			*last = g.buf.Len()
		}
		g.value(depth)
		if i < n-1 {
			g.buf.WriteByte(',')
		}
	}
	g.ws()
	g.buf.WriteByte('}')
}

// TestTopLevelValueProperty checks topLevelValue against the generator's
// record on random valid objects, whole and cut off at the front: a front cut
// finds the same value or none.
func TestTopLevelValueProperty(t *testing.T) {
	t.Parallel()

	r := rand.New(rand.NewSource(7))
	for range 2000 {
		g := &jsonGen{r: r}
		want := -1
		g.object(1, &want)
		g.ws()
		data := g.buf.Bytes()
		require.True(t, json.Valid(data), "%q", data)

		got, ok := topLevelValue(data, "usage")
		if want < 0 {
			require.False(t, ok, "%s", data)
		} else {
			require.True(t, ok, "%s", data)
			require.Equal(t, skipJSONSpace(data, want), got,
				"%s", data)
		}

		for cut := 1; cut < len(data); cut++ {
			got, ok := topLevelValue(data[cut:], "usage")
			if want < 0 {
				require.False(t, ok, "%s | %s", data,
					data[cut:])

				continue
			}
			if ok {
				require.Equal(t, skipJSONSpace(data, want),
					got+cut, "%s | %s", data, data[cut:])
			}
		}
	}
}

// chatRequestText renders a serialized OpenAI chat completion HTTP request
// with the given model in the JSON body, in the format aperture forwards it.
func chatRequestText(model string) string {
	body := fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`,
		model,
	)

	return "POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: backend.example\r\n" +
		"Content-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n", len(body)) +
		"\r\n" + body
}

// chatRequestTextRaw serializes a chat request around a caller-supplied JSON
// body, for cases where the body has to be malformed or unusual.
func chatRequestTextRaw(body string) string {
	return "POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: backend.example\r\n" +
		"Content-Type: application/json\r\n" +
		fmt.Sprintf("Content-Length: %d\r\n", len(body)) +
		"\r\n" + body
}

// TestModelFromRequestText checks the extraction of the model identifier
// from serialized HTTP requests.
func TestModelFromRequestText(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		text string
		want string

		// wantOK is whether the extraction is determinate. False means
		// the caller must fail closed rather than fall back to the
		// default model.
		wantOK bool
	}{{
		name:   "well-formed request",
		text:   chatRequestText("gpt-test"),
		want:   "gpt-test",
		wantOK: true,
	}, {
		name:   "no body",
		text:   "GET /v1/models HTTP/1.1\r\nHost: x\r\n\r\n",
		want:   "",
		wantOK: true,
	}, {
		name: "body without model",
		text: "POST / HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 13\r\n\r\n" +
			`{"stream": 1}`,
		want:   "",
		wantOK: true,
	}, {
		// A request that fails the full HTTP parse still yields its
		// body through the blank line fallback.
		name:   "malformed request line with JSON body",
		text:   "NOT-HTTP\n\n" + `{"model":"claude-test"}`,
		want:   "claude-test",
		wantOK: true,
	}, {
		// Aperture serializes only a leading slice of the body, so a
		// long-context prompt arrives cut mid-document. The model sits
		// ahead of the messages array in every OpenAI-compatible
		// client, so it is still readable and must be read: resolving
		// this to the default model would price an expensive model at
		// the cheap one's rate.
		name: "truncated body with model ahead of the cut",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"model":"expensive-model","messages":[{"role":` +
			`"user","content":"aaaaaaaaaaaaaaaaaaaaaaaaaaaa`,
		want:   "expensive-model",
		wantOK: true,
	}, {
		// The model can also sit behind the cut, and then there is no
		// honest answer. Reporting "no model named" would be read as
		// the default model, so this has to be indeterminate.
		name: "truncated body with model behind the cut",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"messages":[{"role":"user","content":"aaaaaaaa`,
		want:   "",
		wantOK: false,
	}, {
		// Nested containers before the model must be skipped whole,
		// not mistaken for the top-level key.
		name: "model after a nested object",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"meta":{"model":"decoy","a":[1,2]},` +
			`"model":"real-model","messages":[{"role":"user"`,
		want:   "real-model",
		wantOK: true,
	}, {
		// A repeated model key is ambiguous: Go, Python and JS all
		// resolve it to the last occurrence, so taking the first would
		// authorize against a cheap bundle and then be served the
		// expensive model. Refuse to pick.
		name: "duplicate model keys in the prefix",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"model":"cheap-model","model":"expensive-model",` +
			`"messages":[{"role":"user","content":"aaaaaaaa`,
		want:   "",
		wantOK: false,
	}, {
		// The whole-document path must agree. Decoders differ on
		// which repeat they keep, so a complete body with a repeated
		// key is refused as well.
		name: "duplicate model keys in a complete body",
		text: chatRequestTextRaw(
			`{"model":"cheap-model","model":"real-model"}`,
		),
		want:   "",
		wantOK: false,
	}, {
		// Go's encoding/json would read "Model" as the model, and a
		// backend that matches keys exactly reads "model". Refuse.
		name: "case variant of the model key",
		text: chatRequestTextRaw(
			`{"model":"expensive","Model":"cheap"}`,
		),
		want:   "",
		wantOK: false,
	}, {
		name:   "case variant alone",
		text:   chatRequestTextRaw(`{"MODEL":"cheap"}`),
		want:   "",
		wantOK: false,
	}, {
		// Two keys that only fold together under Unicode rules: the
		// Kelvin sign folds to k.
		name: "unicode case variant of another key",
		text: chatRequestTextRaw(
			"{\"model\":\"m\",\"top_k\":1,\"top_\u212a\":2}",
		),
		want:   "",
		wantOK: false,
	}, {
		name: "escaped repeat of the model key",
		text: chatRequestTextRaw(
			`{"model":"cheap","m\u006fdel":"expensive"}`,
		),
		want:   "",
		wantOK: false,
	}, {
		name:   "non-string model",
		text:   chatRequestTextRaw(`{"model":["cheap"]}`),
		want:   "",
		wantOK: false,
	}, {
		name:   "null model names none",
		text:   chatRequestTextRaw(`{"model":null}`),
		want:   "",
		wantOK: true,
	}, {
		// A syntax error is not a cut: Python reads NaN, so the key
		// after it could be a repeat that Go never sees.
		name: "syntax error after the model",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"model":"cheap","x":NaN,"model":"expensive",` +
			`"messages":[{"role":"user","content":"aaaaaaaa`,
		want:   "",
		wantOK: false,
	}, {
		name:   "data after the object",
		text:   chatRequestTextRaw(`{"model":"cheap"}{"model":"x"}`),
		want:   "",
		wantOK: false,
	}, {
		// The model ends exactly where the prefix was cut, so it may
		// have been cut short.
		name: "model value at the cut",
		text: "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n" +
			"Content-Length: 999999\r\n\r\n" +
			`{"model":"gpt-4"`,
		want:   "",
		wantOK: false,
	}, {
		name:   "garbage",
		text:   "complete nonsense",
		want:   "",
		wantOK: true,
	}, {
		name:   "empty",
		text:   "",
		want:   "",
		wantOK: true,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			model, ok := modelFromRequestText(tc.text)
			require.Equal(t, tc.want, model)
			require.Equal(t, tc.wantOK, ok)
		})
	}
}

// TestCompletionFromRequestText checks that max_tokens, max_completion_tokens
// and n are read by exact key, and that a body that names them any other way
// is refused rather than read as unset.
func TestCompletionFromRequestText(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		body      string
		maxTokens int64
		n         int64
		wantErr   bool
	}{{
		name:      "exact keys",
		body:      `{"model":"m","max_tokens":100,"n":2}`,
		maxTokens: 100,
		n:         2,
	}, {
		name:      "larger of the two limits",
		body:      `{"max_tokens":100,"max_completion_tokens":300}`,
		maxTokens: 300,
	}, {
		name: "null limits are unset",
		body: `{"max_tokens":null,"n":null}`,
	}, {
		name:    "case variant of max_tokens",
		body:    `{"model":"m","Max_Tokens":1}`,
		wantErr: true,
	}, {
		name:    "case variant of n beside the exact key",
		body:    `{"model":"m","max_tokens":1,"N":1,"n":8}`,
		wantErr: true,
	}, {
		name:    "case variant of max_completion_tokens",
		body:    `{"MAX_COMPLETION_TOKENS":1}`,
		wantErr: true,
	}, {
		name:    "fractional n",
		body:    `{"max_tokens":1,"n":8.0}`,
		wantErr: true,
	}, {
		name:    "exponent max_tokens",
		body:    `{"max_tokens":1e5}`,
		wantErr: true,
	}, {
		name:    "string max_tokens",
		body:    `{"max_tokens":"100000"}`,
		wantErr: true,
	}, {
		name:    "max_tokens out of range",
		body:    `{"max_tokens":99999999999999999999}`,
		wantErr: true,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			text := chatRequestTextRaw(tc.body)
			_, err := requestFieldsFromText(text)
			if tc.wantErr {
				require.ErrorIs(t, err, errMalformedBody)

				_, ok := modelFromRequestText(text)
				require.False(t, ok)

				return
			}
			require.NoError(t, err)

			maxTokens, n := completionFromRequestText(text)
			require.Equal(t, tc.maxTokens, maxTokens)
			require.Equal(t, tc.n, n)
		})
	}
}

// TestBundleQuoteSats checks the blended bundle pricing formula, including
// its rounding behavior.
func TestBundleQuoteSats(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		tokens int64
		rates  ModelConfig
		want   int64
	}{{
		// 1e6 tokens * (1000 + 2000) / 2 = 1.5e9 msat = 1.5e6 sats.
		name:   "exact division",
		tokens: 1_000_000,
		rates: ModelConfig{
			InputMsatPerToken:  1000,
			OutputMsatPerToken: 2000,
		},
		want: 1_500_000,
	}, {
		// 1000 * (1 + 0) / 2 = 500 msat, which rounds up to 1 sat.
		name:   "rounds up to whole sats",
		tokens: 1000,
		rates: ModelConfig{
			InputMsatPerToken:  1,
			OutputMsatPerToken: 0,
		},
		want: 1,
	}, {
		// 3 * (1 + 0) / 2 = 1.5 msat, which also rounds up to 1 sat.
		name:   "sub-msat rounds up",
		tokens: 3,
		rates: ModelConfig{
			InputMsatPerToken:  1,
			OutputMsatPerToken: 0,
		},
		want: 1,
	}, {
		name:   "free model",
		tokens: 1_000_000,
		rates:  ModelConfig{},
		want:   0,
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(
				t, tc.want,
				bundleQuoteSats(tc.tokens, &tc.rates),
			)
		})
	}
}

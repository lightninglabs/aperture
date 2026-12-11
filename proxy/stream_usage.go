package proxy

import (
	"bytes"
	"encoding/json"
)

// maxStreamUsageBodyBytes is the largest request body a metered or session
// request may have. A body up to it is read in full, to check its keys and to
// ask for streamed usage. A larger one is refused, since the pricer and the
// backend could read a body that was not checked differently.
const maxStreamUsageBodyBytes = 1 << 20

// withStreamUsage returns the JSON body with stream_options.include_usage set
// to true if the body is a stream request that does not set it, and the body
// unchanged otherwise.
//
// Without that final usage chunk a stream has no usage, and the pricer can
// only settle it at an estimate, which overcharges a short generation and
// undercharges a long one. The edit is a byte splice, so the rest of the body,
// key order included, is forwarded exactly as the client sent it. An
// include_usage the client set explicitly, true or false, is left alone.
func withStreamUsage(body []byte) []byte {
	fields, ok := topLevelFields(body)
	if !ok {
		return body
	}

	stream, ok := fields.spans["stream"]
	if !ok || !bytes.Equal(body[stream.start:stream.end], []byte("true")) {
		return body
	}

	const usageOption = `"include_usage":true`

	options, ok := fields.spans["stream_options"]
	if !ok {
		// The top-level object opens at its first byte, and a stream
		// request has at least one other field, so the option goes
		// first, followed by a comma.
		return splice(
			body, fields.open+1, fields.open+1,
			`"stream_options":{`+usageOption+`},`,
		)
	}

	value := body[options.start:options.end]
	switch {
	case bytes.Equal(value, []byte("null")):
		return splice(
			body, options.start, options.end, "{"+usageOption+"}",
		)

	case len(value) > 0 && value[0] == '{':
		var inner map[string]json.RawMessage
		if err := json.Unmarshal(value, &inner); err != nil {
			return body
		}
		if _, set := inner["include_usage"]; set {
			return body
		}

		insert := usageOption
		if len(inner) > 0 {
			insert += ","
		}

		return splice(body, options.start+1, options.start+1, insert)
	}

	// A stream_options that is neither an object nor null is malformed,
	// and the upstream is left to reject it.
	return body
}

// fieldSpan is the byte range of a top-level field's value in a JSON body.
type fieldSpan struct {
	start int
	end   int
}

// bodyMember is one top-level field of a JSON object body: its key, and the
// byte range from the key's opening quote to the end of its value.
type bodyMember struct {
	key   string
	start int
	end   int
}

// bodyFields are the top-level fields of a JSON object body, keyed by name,
// with the offset of the object's opening brace. A repeated key keeps its last
// occurrence in spans, and every occurrence in members, in order.
type bodyFields struct {
	open    int
	spans   map[string]fieldSpan
	members []bodyMember
}

// topLevelFields locates the value of every top-level field of a JSON object
// body. It reports false if the body is not a single valid JSON object.
func topLevelFields(body []byte) (bodyFields, bool) {
	if !json.Valid(body) {
		return bodyFields{}, false
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return bodyFields{}, false
	}

	index := bodyFields{
		open:  bytes.IndexByte(body, '{'),
		spans: make(map[string]fieldSpan),
	}
	for dec.More() {
		// Only whitespace and a comma lie between the previous value
		// and this key's opening quote.
		keyStart := int(dec.InputOffset())

		tok, err := dec.Token()
		if err != nil {
			return bodyFields{}, false
		}
		key, ok := tok.(string)
		if !ok {
			return bodyFields{}, false
		}
		keyStart += bytes.IndexByte(body[keyStart:], '"')

		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return bodyFields{}, false
		}

		// The decoder stops right after the value, and the raw value
		// is the exact source bytes, so its span ends at the offset.
		end := int(dec.InputOffset())
		index.spans[key] = fieldSpan{start: end - len(value), end: end}
		index.members = append(index.members, bodyMember{
			key:   key,
			start: keyStart,
			end:   end,
		})
	}

	return index, true
}

// splice returns body with the bytes in [start, end) replaced by insert.
func splice(body []byte, start, end int, insert string) []byte {
	out := make([]byte, 0, len(body)-(end-start)+len(insert))
	out = append(out, body[:start]...)
	out = append(out, insert...)
	out = append(out, body[end:]...)

	return out
}

package meterd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

// usageCounts holds the token counts extracted from a response's usage
// object.
type usageCounts struct {
	// promptTokens is the number of input tokens consumed.
	promptTokens int64

	// completionTokens is the number of output tokens produced.
	completionTokens int64

	// totalTokens is populated only when the split is unavailable.
	totalTokens int64

	// hasSplit is whether the prompt/completion split is known. When
	// false, only totalTokens carries information.
	hasSplit bool

	// cachedTokens is the part of promptTokens served from the upstream's
	// prompt cache. It is clamped to the range [0, promptTokens].
	cachedTokens int64
}

// tokenCount returns the split sum when available, never an independently
// reported total that could disagree with it.
func (u usageCounts) tokenCount() int64 {
	if u.hasSplit {
		return u.promptTokens + u.completionTokens
	}

	return u.totalTokens
}

// usageJSON mirrors the OpenAI usage object. Pointer fields distinguish
// absent fields from genuine zero counts.
type usageJSON struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`

	// Optional details must not invalidate otherwise billable counts.
	PromptTokensDetails json.RawMessage `json:"prompt_tokens_details"`
}

// maxTokenCount bounds any single upstream-reported token count. Real
// responses never approach it, but a crafted or corrupt usage tail could
// claim near-int64-max counts; clamping keeps the sum of the two split
// counts representable. Pricing separately bounds the final charge.
const maxTokenCount = int64(1) << 40

// clampTokenCount bounds an upstream-reported token count to
// [0, maxTokenCount]. Negative counts are treated as zero, and counts above
// the ceiling are capped so arithmetic on them cannot overflow.
func clampTokenCount(n int64) int64 {
	return min(max(n, 0), maxTokenCount)
}

// countsFromUsage converts a parsed usage object into usage counts. It
// returns false when the object is nil or carries no token counts at all.
func countsFromUsage(u *usageJSON) (usageCounts, bool) {
	if u == nil {
		return usageCounts{}, false
	}

	var counts usageCounts
	switch {
	// The prompt/completion split is available, which allows exact
	// pricing at the per-direction rates.
	case u.PromptTokens != nil && u.CompletionTokens != nil:
		counts.promptTokens = clampTokenCount(*u.PromptTokens)
		counts.completionTokens = clampTokenCount(*u.CompletionTokens)
		counts.hasSplit = true

		if len(u.PromptTokensDetails) != 0 {
			var details struct {
				CachedTokens int64 `json:"cached_tokens"`
			}
			if json.Unmarshal(u.PromptTokensDetails, &details) == nil {
				counts.cachedTokens = min(
					max(details.CachedTokens, 0), counts.promptTokens,
				)
			}
		}

	// Only the total is available, so the caller has to fall back to the
	// blended rate.
	case u.TotalTokens != nil:
		counts.totalTokens = clampTokenCount(*u.TotalTokens)

	default:
		return usageCounts{}, false
	}

	return counts, true
}

// isEventStream reports whether a content type is a server-sent event stream.
func isEventStream(contentType string) bool {
	return strings.Contains(
		strings.ToLower(contentType), "text/event-stream",
	)
}

// sseHasError reports whether an SSE tail has an error event, as some
// upstreams send to fail a generation after answering 200.
func sseHasError(tail []byte) bool {
	for _, line := range bytes.Split(tail, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}

		var chunk struct {
			Error json.RawMessage `json:"error"`
		}
		payload := bytes.TrimSpace(line[len("data:"):])
		if err := json.Unmarshal(payload, &chunk); err != nil {
			continue
		}

		if len(chunk.Error) > 0 && !bytes.Equal(
			chunk.Error, []byte("null"),
		) {

			return true
		}
	}

	return false
}

// extractUsage extracts the final usage object from the captured response
// tail. For SSE streams the data lines are scanned and the last parseable
// chunk with a non-null usage object wins. For plain JSON bodies, and as a
// fallback for truncated SSE tails, the last "usage" key in the tail is
// located and the object following it is brace-matched, since the tail is
// bounded and may be cut off at the front.
func extractUsage(contentType string, tail []byte) (usageCounts, bool) {
	if isEventStream(contentType) {
		if counts, ok := usageFromSSELines(tail); ok {
			return counts, ok
		}

		// The tail may have been truncated mid-line, so fall back to
		// scanning for the raw usage object.
		return usageFromBraceMatch(tail)
	}

	return usageFromBraceMatch(tail)
}

// usageFromSSELines scans the SSE data lines in the tail and returns the
// counts from the last parseable chunk that carries a non-null usage object
// with token counts.
func usageFromSSELines(tail []byte) (usageCounts, bool) {
	var (
		best  usageCounts
		found bool
	)

	for _, line := range bytes.Split(tail, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}

		payload := bytes.TrimSpace(line[len("data:"):])
		if len(payload) == 0 ||
			bytes.Equal(payload, []byte("[DONE]")) {

			continue
		}

		var chunk struct {
			Usage *usageJSON `json:"usage"`
		}
		if err := json.Unmarshal(payload, &chunk); err != nil {
			// The first line of the tail may be truncated at the
			// front, and providers may interleave non-JSON
			// events, so unparseable lines are simply skipped.
			continue
		}

		if counts, ok := countsFromUsage(chunk.Usage); ok {
			// The last usage-bearing chunk wins.
			best = counts
			found = true
		}
	}

	return best, found
}

// usageFromBraceMatch scans backwards for the last "usage" key in the given
// bytes and brace-matches the JSON object that follows it. This works on
// front-truncated tails where the enclosing JSON document can no longer be
// parsed as a whole. Occurrences whose value is not a parseable object with
// token counts (for example "usage":null) are skipped, moving to the next
// earlier occurrence.
func usageFromBraceMatch(data []byte) (usageCounts, bool) {
	key := []byte(`"usage"`)

	end := len(data)
	for end > 0 {
		idx := bytes.LastIndex(data[:end], key)
		if idx == -1 {
			return usageCounts{}, false
		}
		end = idx

		// Require the match to sit in JSON key position, so an
		// incidental "usage" substring inside a string value cannot
		// latch a crafted object. In an object, a key's opening quote
		// is preceded (ignoring whitespace) by the object's opening
		// brace or a comma separating it from the previous member.
		if !keyInObjectPosition(data, idx) {
			continue
		}

		obj, ok := jsonObjectAfterKey(data, idx+len(key))
		if !ok {
			continue
		}

		var u usageJSON
		if err := json.Unmarshal(obj, &u); err != nil {
			continue
		}

		if counts, ok := countsFromUsage(&u); ok {
			return counts, true
		}
	}

	return usageCounts{}, false
}

// keyInObjectPosition reports whether the key at the given index sits in JSON
// object-key position: its opening quote is preceded, ignoring whitespace, by
// the object's opening brace or a comma. A key at the very start of the tail
// is accepted, since a bounded tail may be front-truncated right up to the
// key.
func keyInObjectPosition(data []byte, keyStart int) bool {
	i := keyStart - 1
	for i >= 0 {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i--
		case '{', ',':
			return true
		default:
			return false
		}
	}

	// The key runs to the front of the (possibly truncated) tail.
	return true
}

// jsonObjectAfterKey expects a colon followed by an opening brace after the
// given offset and returns the brace-matched JSON object starting there.
func jsonObjectAfterKey(data []byte, offset int) ([]byte, bool) {
	i := skipJSONSpace(data, offset)
	if i >= len(data) || data[i] != ':' {
		return nil, false
	}

	i = skipJSONSpace(data, i+1)
	if i >= len(data) || data[i] != '{' {
		return nil, false
	}

	return matchJSONObject(data[i:])
}

// skipJSONSpace returns the first index at or after the given offset that
// does not hold JSON whitespace.
func skipJSONSpace(data []byte, offset int) int {
	i := offset
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}

	return i
}

// matchJSONObject returns the shortest prefix of data that forms a balanced
// JSON object, honoring strings and escape sequences. The data must start
// with an opening brace.
func matchJSONObject(data []byte) ([]byte, bool) {
	var (
		depth    int
		inString bool
		escaped  bool
	)

	for i := 0; i < len(data); i++ {
		c := data[i]

		switch {
		case escaped:
			escaped = false

		case inString:
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}

		case c == '"':
			inString = true

		case c == '{':
			depth++

		case c == '}':
			depth--
			if depth == 0 {
				return data[:i+1], true
			}
		}
	}

	return nil, false
}

// errMalformedBody marks a request body meterd will not price, because it is
// not a JSON object or because it can be read more than one way.
var errMalformedBody = errors.New("malformed request body")

// The top-level request body fields meterd prices by.
const (
	fieldModel               = "model"
	fieldMaxTokens           = "max_tokens"
	fieldMaxCompletionTokens = "max_completion_tokens"
	fieldN                   = "n"
)

// pricedFieldNames maps the case folded form of each priced field to its exact
// name.
var pricedFieldNames = map[string]string{
	foldKey(fieldModel):               fieldModel,
	foldKey(fieldMaxTokens):           fieldMaxTokens,
	foldKey(fieldMaxCompletionTokens): fieldMaxCompletionTokens,
	foldKey(fieldN):                   fieldN,
}

// requestFields are the top-level fields meterd reads from a request body.
type requestFields struct {
	// model is the requested model, and hasModel whether the body has a
	// model key. A null model asks for the default, like an empty one.
	model    string
	hasModel bool

	// maxTokens, maxCompletionTokens and n are zero when absent or null.
	maxTokens           int64
	maxCompletionTokens int64
	n                   int64

	// complete is whether the whole object was read. Aperture sends only
	// a prefix of a large body, so a body that ends early is read as far
	// as it goes.
	complete bool
}

// parseRequestFields reads the priced fields of a JSON request body by exact
// key, the way the backend reads them.
//
// Go's encoding/json matches keys without regard to case and keeps the last
// match, so {"model":"a","Model":"b"} reads as "b" there and as "a" in Python
// and most other backends. Rather than guess which one the backend serves, a
// body with two top-level keys that are equal when case is ignored, or with a
// case variant of a priced field, is refused. So is a priced field of the
// wrong type, and any body that is not valid JSON up to where it ends.
func parseRequestFields(body []byte) (requestFields, error) {
	var fields requestFields

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return fields, bodyReadError(err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fields, fmt.Errorf("%w: not a JSON object",
			errMalformedBody)
	}

	seen := make(map[string]struct{})
	for {
		keyTok, err := dec.Token()
		if err != nil {
			return fields, bodyReadError(err)
		}

		if delim, ok := keyTok.(json.Delim); ok && delim == '}' {
			// Nothing but whitespace may follow the object.
			if _, err := dec.Token(); err != io.EOF {
				return fields, fmt.Errorf("%w: data after the "+
					"JSON object", errMalformedBody)
			}

			fields.complete = true

			return fields, nil
		}

		key, ok := keyTok.(string)
		if !ok {
			return fields, fmt.Errorf("%w: unexpected token %v",
				errMalformedBody, keyTok)
		}

		folded := foldKey(key)
		if _, dup := seen[folded]; dup {
			return fields, fmt.Errorf("%w: key %q repeats an "+
				"earlier key", errMalformedBody, key)
		}
		seen[folded] = struct{}{}

		name, priced := pricedFieldNames[folded]
		if !priced {
			if err := skipJSONValue(dec); err != nil {
				return fields, bodyReadError(err)
			}

			continue
		}
		if key != name {
			return fields, fmt.Errorf("%w: key %q is not %q",
				errMalformedBody, key, name)
		}

		valTok, err := dec.Token()
		if err != nil {
			return fields, bodyReadError(err)
		}

		// A value that runs to the end of a cut body may itself be
		// cut, a number most of all, so it is not read. A whole body
		// always has the closing brace after it.
		if dec.InputOffset() >= int64(len(body)) {
			return fields, nil
		}

		if err := fields.set(name, valTok); err != nil {
			return fields, err
		}
	}
}

// bodyReadError maps a decoder error to the parse result. Running out of
// input is how a body cut by aperture's cap ends, so the fields read so far
// stand. Anything else is a syntax error.
func bodyReadError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}

	return fmt.Errorf("%w: %v", errMalformedBody, err)
}

// set records the value of a priced field. The model must be a string and the
// counts integers; null leaves a field unset.
func (f *requestFields) set(name string, tok json.Token) error {
	if tok == nil {
		if name == fieldModel {
			f.hasModel = true
		}

		return nil
	}

	if name == fieldModel {
		model, ok := tok.(string)
		if !ok {
			return fmt.Errorf("%w: model is not a string",
				errMalformedBody)
		}
		f.model, f.hasModel = model, true

		return nil
	}

	number, ok := tok.(json.Number)
	if !ok {
		return fmt.Errorf("%w: %s is not a number", errMalformedBody,
			name)
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil {
		return fmt.Errorf("%w: %s is not an integer", errMalformedBody,
			name)
	}

	switch name {
	case fieldMaxTokens:
		f.maxTokens = value
	case fieldMaxCompletionTokens:
		f.maxCompletionTokens = value
	case fieldN:
		f.n = value
	}

	return nil
}

// foldKey returns a form of key that is equal for any two keys equal under
// Unicode case folding, by mapping each rune to the smallest rune of its
// folding orbit.
func foldKey(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		least := r
		for f := unicode.SimpleFold(r); f != r; {
			least = min(least, f)
			f = unicode.SimpleFold(f)
		}
		b.WriteRune(least)
	}

	return b.String()
}

// requestFieldsFromText parses the priced fields of the JSON body of a
// serialized HTTP request, as produced by httputil.DumpRequest. A request
// without a body is a complete body that names nothing.
func requestFieldsFromText(text string) (requestFields, error) {
	body := requestBody(text)
	if len(body) == 0 {
		return requestFields{complete: true}, nil
	}

	return parseRequestFields(body)
}

// modelFromRequestText extracts the model identifier from the JSON body of a
// serialized HTTP request, as produced by httputil.DumpRequest.
//
// The second return reports whether the answer can be trusted. Aperture caps
// how much of the body it serializes into the pricer RPCs, and a long-context
// prompt runs well past that cap, so a body cut before it names a model must
// not be mistaken for one that named no model: "no model named" resolves to
// the default model, so treating a truncated body that way would quote an
// expensive model at the default's rate and skip the bundle-model mismatch
// guard entirely. A body parseRequestFields refuses is not trusted either.
// Callers fail closed when this returns false.
//
// A key repeated past the serialization cap cannot be seen here. Only
// aperture, which has the whole body, can refuse such a body.
func modelFromRequestText(text string) (string, bool) {
	fields, err := requestFieldsFromText(text)
	if err != nil {
		log.Debugf("Unable to read the request model: %v", err)

		return "", false
	}

	if !fields.hasModel && !fields.complete {
		return "", false
	}

	return fields.model, true
}

// skipJSONValue consumes the next value from the decoder, descending through
// nested objects and arrays.
func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}

	// A scalar is one token; only containers need unwinding.
	if _, ok := tok.(json.Delim); !ok {
		return nil
	}

	for depth := 1; depth > 0; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if delim, ok := tok.(json.Delim); ok {
			switch delim {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}

	return nil
}

// maxTokensFromRequestText extracts the max_tokens hint from the JSON body of
// a serialized HTTP request, as produced by httputil.DumpRequest. Zero is
// returned when no positive max_tokens can be extracted. Both the OpenAI
// max_tokens field and its newer max_completion_tokens alias are recognized,
// preferring the larger of the two.
func maxTokensFromRequestText(text string) int64 {
	maxTokens, _ := completionFromRequestText(text)

	return maxTokens
}

// completionFromRequestText returns a request's max_tokens hint and its n, in
// one parse. Either is zero when absent. A body parseRequestFields refuses
// yields zeros; callers refuse it through modelFromRequestText first.
func completionFromRequestText(text string) (int64, int64) {
	fields, err := requestFieldsFromText(text)
	if err != nil {
		return 0, 0
	}

	return max(fields.maxTokens, fields.maxCompletionTokens, 0), fields.n
}

// requestBodySize returns a request's full body size and whether it is known.
// Aperture forwards only a prefix, so a declared Content-Length wins; without
// one, a body that parses as complete JSON is whole and anything else is
// unknown.
func requestBodySize(text string) (int64, bool) {
	body := requestBody(text)

	// Only a declared Content-Length counts: the parser reports zero for
	// a request with no framing headers, as HTTP/2 serializes.
	reader := bufio.NewReader(strings.NewReader(text))
	if req, err := http.ReadRequest(reader); err == nil {
		_ = req.Body.Close()

		declared := req.Header.Get("Content-Length") != ""
		if declared && req.ContentLength >= 0 &&
			len(req.TransferEncoding) == 0 {

			return max(req.ContentLength, int64(len(body))), true
		}
	}

	if len(body) == 0 {
		return 0, true
	}

	if json.Valid(body) {
		return int64(len(body)), true
	}

	return 0, false
}

// requestBody returns the body of a serialized HTTP request. It first
// attempts a full HTTP parse, which honors framing such as Content-Length
// and chunked encoding, and falls back to splitting on the first blank line.
func requestBody(text string) []byte {
	reader := bufio.NewReader(strings.NewReader(text))
	if req, err := http.ReadRequest(reader); err == nil {
		defer func() {
			_ = req.Body.Close()
		}()

		if body, err := io.ReadAll(req.Body); err == nil &&
			len(body) > 0 {

			return body
		}
	}

	if i := strings.Index(text, "\r\n\r\n"); i != -1 {
		return []byte(text[i+4:])
	}
	if i := strings.Index(text, "\n\n"); i != -1 {
		return []byte(text[i+2:])
	}

	return nil
}

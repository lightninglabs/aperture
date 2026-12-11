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
func sseHasError(tail []byte, complete bool) bool {
	for _, payload := range sseEvents(tail, complete) {
		var chunk struct {
			Error json.RawMessage `json:"error"`
		}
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
// tail. Only a usage key at the top level of a response's JSON counts, never
// one nested in its content, such as tool call arguments the model wrote. For
// SSE streams that is the top level of a data event, and the last event with
// usage wins. Otherwise it is the top level of the last JSON value in the
// tail. The tail is bounded and may be cut off at the front, which the top
// level is read through. A response cut off at the end, before the upstream
// finished it, cannot be read that way, so only the events it finished count
// for a stream, and any other body has no usage unless it is complete.
func extractUsage(contentType string, tail []byte,
	complete bool) (usageCounts, bool) {

	if isEventStream(contentType) {
		return usageFromSSEEvents(tail, complete)
	}

	if !complete {
		return usageCounts{}, false
	}

	return topLevelUsage(tail)
}

// usageFromSSEEvents scans the SSE data events in the tail and returns the
// counts from the last one that has a usage object with token counts at its
// top level.
func usageFromSSEEvents(tail []byte, complete bool) (usageCounts, bool) {
	var (
		best  usageCounts
		found bool
	)

	for _, payload := range sseEvents(tail, complete) {
		if counts, ok := topLevelUsage(payload); ok {
			// The last usage-bearing event wins.
			best = counts
			found = true
		}
	}

	return best, found
}

// sseEvents returns the data of each SSE event in the tail, its data lines
// joined with newlines as an SSE client joins them. An event ends at a blank
// line. A stream cut off at the end may have cut its last line and event
// short, so those count only when the stream is complete.
//
// The first line may be the end of a data line whose front the tail cut off,
// so it is read as data without its prefix, unless it is an event, id or retry
// field. A first line that is a comment is read as data too, since a cut
// through a data line's prefix can leave a colon in front of the data. So an
// error in the first event of a stream that starts with a comment is not seen,
// and the stream settles at the estimate.
func sseEvents(tail []byte, complete bool) [][]byte {
	lines := bytes.Split(tail, []byte("\n"))

	// The line after the last newline is unfinished, unless the stream is
	// complete, which also ends its last event.
	last := lines[len(lines)-1]
	lines = lines[:len(lines)-1]
	if complete {
		lines = append(lines, last, nil)
	}

	var events [][]byte
	data := make([][]byte, 0, len(lines))
	for i, line := range lines {
		line = bytes.TrimSpace(line)

		if len(line) == 0 {
			if len(data) > 0 {
				events = append(
					events, bytes.Join(data, []byte("\n")),
				)
				data = data[:0]
			}

			continue
		}

		payload, isData := bytes.CutPrefix(line, []byte("data:"))
		if !isData && (i > 0 || isSSEField(line)) {
			continue
		}

		data = append(data, bytes.TrimSpace(payload))
	}

	return events
}

// isSSEField reports whether an SSE line is an event, id or retry field.
func isSSEField(line []byte) bool {
	for _, field := range []string{"event:", "id:", "retry:"} {
		if bytes.HasPrefix(line, []byte(field)) {
			return true
		}
	}

	return false
}

// topLevelUsage returns the counts of the usage object at the top level of the
// JSON object that ends data, if it has token counts.
func topLevelUsage(data []byte) (usageCounts, bool) {
	start, ok := topLevelValue(data, "usage")
	if !ok || start >= len(data) || data[start] != '{' {
		return usageCounts{}, false
	}

	obj, ok := matchJSONObject(data[start:])
	if !ok {
		return usageCounts{}, false
	}

	var u usageJSON
	if err := json.Unmarshal(obj, &u); err != nil {
		return usageCounts{}, false
	}

	return countsFromUsage(&u)
}

// hasTopLevelError reports whether the JSON object that ends data has an
// error at its top level that says something: a non-empty object or string.
func hasTopLevelError(data []byte) bool {
	start, ok := topLevelValue(data, "error")
	if !ok || start >= len(data) {
		return false
	}

	inner := skipJSONSpace(data, start+1)
	if inner >= len(data) {
		return false
	}

	switch data[start] {
	case '{':
		return data[inner] != '}'

	case '"':
		return data[start+1] != '"'

	default:
		return false
	}
}

// topLevelValue finds the last key named key at the top level of the JSON
// object that ends data, ignoring trailing whitespace, and returns the index
// its value starts at. The object may be cut off at the front: it is read
// backwards from its closing brace, counting depth and skipping strings, so a
// key nested in a value, or inside a string, is never taken for it. Data that
// does not end with a closing brace has no top level and no key.
func topLevelValue(data []byte, key string) (int, bool) {
	i := len(data) - 1
	for i >= 0 && isJSONSpace(data[i]) {
		i--
	}
	if i < 0 || data[i] != '}' {
		return 0, false
	}

	var (
		depth     int
		inString  bool
		stringEnd int
	)
	for ; i >= 0; i-- {
		c := data[i]

		if inString {
			if c != '"' || quoteEscaped(data, i) {
				continue
			}
			inString = false

			// A string at depth one followed by a colon is a
			// top-level key.
			if depth != 1 || string(data[i+1:stringEnd]) != key {
				continue
			}
			colon := skipJSONSpace(data, stringEnd+1)
			if colon < len(data) && data[colon] == ':' {
				return skipJSONSpace(data, colon+1), true
			}

			continue
		}

		switch c {
		case '"':
			inString = true
			stringEnd = i

		case '}', ']':
			depth++

		case '{', '[':
			depth--
			if depth == 0 {
				return 0, false
			}
		}
	}

	return 0, false
}

// quoteEscaped reports whether the quote at index i is escaped, which it is
// when an odd number of backslashes precede it.
func quoteEscaped(data []byte, i int) bool {
	backslashes := 0
	for j := i - 1; j >= 0 && data[j] == '\\'; j-- {
		backslashes++
	}

	return backslashes%2 == 1
}

// isJSONSpace reports whether c is JSON whitespace.
func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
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

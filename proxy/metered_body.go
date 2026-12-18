package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/lightninglabs/aperture/pricer"
)

// errAmbiguousBody marks a JSON request body that a backend could read
// differently from the pricer, so it is refused rather than metered.
var errAmbiguousBody = errors.New("ambiguous JSON request body")

// errBodyTooLarge marks a request body over maxStreamUsageBodyBytes, which is
// refused rather than forwarded unchecked.
var errBodyTooLarge = errors.New("request body too large")

// jsonMediaType is the media type of a JSON request body.
const jsonMediaType = "application/json"

// ambiguousBodyMessage is the response to a request refused with
// errAmbiguousBody.
const ambiguousBodyMessage = "malformed, ambiguous or content-encoded " +
	"request body"

// bodyTooLargeMessage is the response to a request refused with
// errBodyTooLarge.
var bodyTooLargeMessage = fmt.Sprintf("request body over %d bytes",
	maxStreamUsageBodyBytes)

// completionCountError is the refusal of a completions request whose
// body asks the backend for more completions than its n. Its text is the
// response to the client.
type completionCountError string

// Error returns the response to the client.
func (e completionCountError) Error() string {
	return string(e)
}

// The refusals of checkCompletionCount.
const (
	errPromptBatch completionCountError = "prompt must be one prompt on " +
		"a metered request, not an array of prompts"

	errPromptElements completionCountError = "prompt array must hold " +
		"one string, one token array or integer tokens on a metered " +
		"request"

	errBestOf completionCountError = "best_of must be an integer no " +
		"larger than n on a metered request"

	errCountFieldCase completionCountError = "prompt and best_of must " +
		"be spelled in lower case on a metered request"
)

// The top-level request body fields a pricer reads. They mirror the fields
// meterd prices by.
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

// The top-level fields of a completions body that set how many
// completions the backend generates besides n.
const (
	fieldPrompt = "prompt"
	fieldBestOf = "best_of"
)

// countFieldNames maps the case folded form of each field checked by
// checkCompletionCount to its exact name.
var countFieldNames = map[string]string{
	foldKey(fieldPrompt): fieldPrompt,
	foldKey(fieldBestOf): fieldBestOf,
}

// meteredBody is a metered request's body read in full, kept so it can be
// checked and edited before it is forwarded.
type meteredBody struct {
	// data is the body as it will be forwarded.
	data []byte

	// closer closes the original body once the forwarded one is closed.
	closer io.Closer
}

// readMeteredBody reads a request body in full. It returns nil for a request
// without a body, and errBodyTooLarge for a body over
// maxStreamUsageBodyBytes: such a body cannot be checked here, so forwarding
// it would let the backend read what the pricer did not. A request that
// declares a content encoding is refused for the same reason: a backend that
// ignores the header would read a plain body that nothing checked.
func readMeteredBody(r *http.Request) (*meteredBody, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}

	for _, enc := range r.Header.Values("Content-Encoding") {
		enc = strings.ToLower(strings.TrimSpace(enc))
		if enc != "" && enc != "identity" {
			return nil, fmt.Errorf("%w: content encoding %q",
				errAmbiguousBody, enc)
		}
	}

	if r.ContentLength > maxStreamUsageBodyBytes {
		return nil, errBodyTooLarge
	}

	// Read one byte past the cap to tell a body that fits from one that
	// does not, which a chunked body only shows once it is read.
	original := r.Body
	data, err := io.ReadAll(
		io.LimitReader(original, maxStreamUsageBodyBytes+1),
	)
	if err != nil {
		_ = original.Close()

		return nil, fmt.Errorf("unable to read request body: %w", err)
	}

	if len(data) > maxStreamUsageBodyBytes {
		_ = original.Close()

		return nil, errBodyTooLarge
	}

	body := &meteredBody{data: data, closer: original}
	body.install(r, false)

	return body, nil
}

// install makes the body the request's body. With setLength, the request is
// also framed with a Content-Length that matches it.
func (b *meteredBody) install(r *http.Request, setLength bool) {
	r.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: bytes.NewReader(b.data),
		Closer: b.closer,
	}

	if setLength {
		r.ContentLength = int64(len(b.data))
		r.TransferEncoding = nil
		r.Header.Set("Content-Length", strconv.Itoa(len(b.data)))
	}
}

// checkBodyKeys refuses a body that starts as a JSON object but could be read
// more than one way: one that is not valid JSON, one with two top-level keys
// that are equal when case is ignored, or one with a case variant of a priced
// field. Go's encoding/json matches keys without regard to case and keeps
// the last match, while most backends match exactly, and decoders differ on
// a repeated key and on extensions such as NaN. The pricer only sees a prefix
// of a large body, so the whole body is checked here. A body that is not a
// JSON object is left to the pricer.
func checkBodyKeys(body []byte) error {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}

	fields, ok := topLevelFields(body)
	if !ok {
		return fmt.Errorf("%w: not valid JSON", errAmbiguousBody)
	}

	seen := make(map[string]struct{}, len(fields.members))
	for _, m := range fields.members {
		key := m.key
		folded := foldKey(key)
		if _, dup := seen[folded]; dup {
			return fmt.Errorf("%w: key %q repeats an earlier key",
				errAmbiguousBody, key)
		}
		seen[folded] = struct{}{}

		if name, ok := pricedFieldNames[folded]; ok && name != key {
			return fmt.Errorf("%w: key %q is not %q",
				errAmbiguousBody, key, name)
		}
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

// isCompletionsPath reports whether path ends in /completions, as the chat
// and the legacy completions endpoints do. Trailing slashes and case are
// ignored, since a backend may route without regard to either.
func isCompletionsPath(path string) bool {
	const suffix = "/completions"

	endpoint := strings.TrimRight(path, "/")
	if len(endpoint) < len(suffix) {
		return false
	}

	return strings.EqualFold(endpoint[len(endpoint)-len(suffix):], suffix)
}

// checkCompletionCount refuses a JSON object body sent to a completions
// endpoint that asks the backend for more completions than its n. The pricer
// reserves, settles and limits a request by n choices, so the two other
// fields that can ask for completions, prompt and best_of, are held to one
// prompt and to n. The body must have passed checkBodyKeys, so each key
// appears once.
//
// A prompt may be a string, an array of one string, an array of integer
// tokens, or an array of one such token array. Any other array is refused,
// since a backend would refuse it or read it its own way. A best_of may be
// null or an integer up to n, with an n that is absent or no integer above 1
// read as 1. A case variant of either key is refused, as a backend may match
// keys without regard to case.
//
// Every path ending in /completions is checked, chat completions included:
// a chat request has no use for either field, and a path alone does not say
// which of the two endpoints a backend serves on it. Other endpoints are left
// alone, since some take a prompt of their own. The whole body is checked,
// not only the prefix the pricer is sent.
func checkCompletionCount(body []byte, path string) error {
	if !isCompletionsPath(path) {
		return nil
	}

	fields, ok := topLevelFields(body)
	if !ok {
		return nil
	}

	for _, m := range fields.members {
		name, ok := countFieldNames[foldKey(m.key)]
		if ok && name != m.key {
			return errCountFieldCase
		}
	}

	if span, ok := fields.spans[fieldPrompt]; ok {
		err := checkPrompt(body[span.start:span.end])
		if err != nil {
			return err
		}
	}

	span, ok := fields.spans[fieldBestOf]
	if !ok {
		return nil
	}

	raw := string(body[span.start:span.end])
	if raw == "null" {
		return nil
	}

	// An n the pricer would refuse or read as one choice counts as 1.
	choices := int64(1)
	if span, ok := fields.spans[fieldN]; ok {
		n, err := strconv.ParseInt(
			string(body[span.start:span.end]), 10, 64,
		)
		if err == nil && n > 1 {
			choices = n
		}
	}

	bestOf, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || bestOf > choices {
		return errBestOf
	}

	return nil
}

// checkPrompt refuses a prompt value that is an array of more than one
// prompt, or an array a backend would not read as one prompt. A value that is
// not an array is left to the backend. The value must be valid JSON.
//
// The array is scanned in place and the scan stops at the first element that
// settles the answer, so a prompt of many tokens costs no allocation.
func checkPrompt(value []byte) error {
	if len(value) == 0 || value[0] != '[' {
		return nil
	}

	var texts, arrays, tokens int
	for i := 1; i < len(value); {
		var ok bool
		switch c := value[i]; {
		case c == ']':
			return nil

		case c == ',' || isJSONSpace(c):
			i++

			continue

		case c == '"':
			texts++
			i = stringEnd(value, i)

		// The one array must itself be a prompt given as its tokens.
		case c == '[':
			arrays++
			if i, ok = tokenArrayEnd(value, i); !ok {
				return errPromptElements
			}

		// An array of integers is one prompt, given as its tokens.
		default:
			tokens++
			if i, ok = integerEnd(value, i); !ok {
				return errPromptElements
			}
		}

		switch {
		case tokens > 0 && texts+arrays > 0, texts > 0 && arrays > 0:
			return errPromptElements

		case texts > 1 || arrays > 1:
			return errPromptBatch
		}
	}

	return errPromptElements
}

// isJSONSpace reports whether c is JSON whitespace.
func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// stringEnd returns the index just past the JSON string that opens at start.
func stringEnd(value []byte, start int) int {
	for i := start + 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			i++

		case '"':
			return i + 1
		}
	}

	return len(value)
}

// integerEnd returns the index just past the run of digits at start, with an
// optional sign, and false if there is none or it is too long for an integer.
// What follows a number that is not an integer, a fraction or an exponent, is
// no start of a value, so the caller refuses it at its next step.
func integerEnd(value []byte, start int) (int, bool) {
	i := start
	if i < len(value) && value[i] == '-' {
		i++
	}

	digits := i
	for i < len(value) && value[i] >= '0' && value[i] <= '9' {
		i++
	}

	return i, i > digits && i-digits <= maxIntegerDigits
}

// maxIntegerDigits is the most digits an int64 has. No token id is longer.
const maxIntegerDigits = 19

// tokenArrayEnd returns the index just past the JSON array that opens at
// start, and false unless every element of it is an integer.
func tokenArrayEnd(value []byte, start int) (int, bool) {
	for i := start + 1; i < len(value); {
		switch c := value[i]; {
		case c == ']':
			return i + 1, true

		case c == ',' || isJSONSpace(c):
			i++

		default:
			var ok bool
			if i, ok = integerEnd(value, i); !ok {
				return i, false
			}
		}
	}

	return len(value), false
}

// prepareMeteredBody reads a metered request's body and prepares it for the
// pricer and the backend. It refuses a body that is ambiguous or that asks a
// completions endpoint for more completions than its n, moves the
// fields the pricer reads ahead of the prefix it is sent, and asks a stream
// for its usage. It returns nil for a request without a body.
//
// Every JSON body read in full is forwarded with a Content-Length that matches
// it, whether or not it changed. That covers a body edited here, and it gives
// the pricer the full size of a chunked body it would otherwise only see a
// prefix of, so the request is not reserved and settled at the whole bundle.
// A body that is neither JSON by its Content-Type nor edited keeps its
// framing.
func prepareMeteredBody(r *http.Request) (*meteredBody, error) {
	body, err := readMeteredBody(r)
	if err != nil || body == nil {
		return nil, err
	}

	if err := checkBodyKeys(body.data); err != nil {
		return nil, err
	}

	if err := checkCompletionCount(body.data, r.URL.Path); err != nil {
		return nil, err
	}

	// The stream option is added first: it lengthens the body, so the
	// fields are moved, and their place checked, on the body the pricer
	// is sent.
	var setLength bool
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err == nil && mediaType == jsonMediaType {
		body.data = withStreamUsage(body.data)
		setLength = true
	}

	if data, moved := withPricedFieldsFirst(body.data); moved {
		body.data, setLength = data, true
	}

	if !pricedFieldsInPrefix(body.data) {
		return nil, fmt.Errorf("%w: a priced field ends past the "+
			"first %d bytes", errAmbiguousBody,
			pricer.MaxPricerBodyBytes)
	}

	body.install(r, setLength)

	return body, nil
}

// withPricedFieldsFirst moves the priced top-level fields of a JSON object body
// to its front when one of them ends past the prefix the pricer is sent, so
// the pricer reads the model, limits and n the backend will. It reports
// whether the body changed. The fields' bytes are kept as sent; only their
// order and the whitespace between fields and before the object change. The
// body must have passed checkBodyKeys, so each priced field appears once.
func withPricedFieldsFirst(body []byte) ([]byte, bool) {
	if len(body) <= pricer.MaxPricerBodyBytes {
		return body, false
	}

	fields, ok := topLevelFields(body)
	if !ok {
		return body, false
	}

	var (
		priced = make([][]byte, 0, len(fields.members))
		rest   = make([][]byte, 0, len(fields.members))
		late   bool
	)
	for _, m := range fields.members {
		member := body[m.start:m.end]
		if _, ok := pricedFieldNames[foldKey(m.key)]; !ok {
			rest = append(rest, member)

			continue
		}

		// A field that ends on the last byte of the prefix counts as
		// late too: the pricer cannot tell that a number ends there.
		priced = append(priced, member)
		late = late || m.end >= pricer.MaxPricerBodyBytes
	}
	if !late {
		return body, false
	}

	out := make([]byte, 0, len(body))
	out = append(out, '{')
	out = append(out, bytes.Join(append(priced, rest...), []byte(","))...)
	out = append(out, body[bytes.LastIndexByte(body, '}'):]...)

	return out, true
}

// pricedFieldsInPrefix reports whether every priced top-level field of a JSON
// object body ends inside the prefix the pricer is sent. Moving the fields to
// the front does not get them there if they are longer than the prefix
// themselves, for example with whitespace inside a field, and the pricer would
// then price the request without the fields it cannot see. A body that is not
// a JSON object is left to the pricer.
func pricedFieldsInPrefix(body []byte) bool {
	if len(body) <= pricer.MaxPricerBodyBytes {
		return true
	}

	fields, ok := topLevelFields(body)
	if !ok {
		return true
	}

	for _, m := range fields.members {
		_, priced := pricedFieldNames[foldKey(m.key)]
		if priced && m.end >= pricer.MaxPricerBodyBytes {
			return false
		}
	}

	return true
}

// withCompletionLimit lowers the completion limit of a JSON object body to
// limit, the most tokens per choice the pricer reserved for. A max_tokens or
// max_completion_tokens above it, below 1, or not an integer, such as null,
// is set to it, and a smaller one is kept. A body that names neither gets one
// if its path is a completions endpoint: max_completion_tokens on chat
// completions, which every current OpenAI chat model accepts where some
// refuse max_tokens, and max_tokens on legacy completions, which only has
// that. Other bodies are left alone, since an API that does not know the
// field may refuse it. It reports whether the body changed.
func withCompletionLimit(body []byte, path string, limit int64) ([]byte,
	bool) {

	fields, ok := topLevelFields(body)
	if !ok {
		return body, false
	}

	value := strconv.FormatInt(limit, 10)

	// Edit the later field first, so the earlier span stays valid.
	var edits []fieldSpan
	named := false
	for _, name := range []string{
		fieldMaxTokens, fieldMaxCompletionTokens,
	} {
		span, ok := fields.spans[name]
		if !ok {
			continue
		}
		named = true

		// Only an integer from 1 to the limit is kept. Anything else,
		// null included, could let the backend run past it: some
		// backends read zero or a negative number as no limit.
		raw := string(body[span.start:span.end])
		current, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || current < 1 || current > limit {
			edits = append(edits, span)
		}
	}
	slices.SortFunc(edits, func(a, b fieldSpan) int {
		return b.start - a.start
	})
	for _, span := range edits {
		body = splice(body, span.start, span.end, value)
	}

	if named {
		return body, len(edits) > 0
	}

	var name string
	switch endpoint := strings.TrimSuffix(path, "/"); {
	case strings.HasSuffix(endpoint, "/chat/completions"):
		name = fieldMaxCompletionTokens
	case strings.HasSuffix(endpoint, "/completions"):
		name = fieldMaxTokens
	default:
		return body, false
	}

	insert := `"` + name + `":` + value
	if len(fields.members) > 0 {
		insert += ","
	}

	return splice(body, fields.open+1, fields.open+1, insert), true
}

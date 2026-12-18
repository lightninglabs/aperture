package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/lightninglabs/aperture/pricer"
)

var (
	// errSessionBodyEncoded is returned for a session request whose body
	// is content-encoded, which aperture cannot read, and so price.
	errSessionBodyEncoded = errors.New("request body is content-encoded")

	// errSessionBodyTooLarge is returned for a session request whose body
	// is too large to read whole, and so to price.
	errSessionBodyTooLarge = errors.New("request body too large to price")

	// errSessionBodyInvalid is returned for a session request whose JSON
	// body cannot be priced: it repeats a field, names a cost field in other
	// letter case, sets a cost field to a value of the wrong type or range,
	// uses a field that multiplies the cost the quote does not count, or
	// holds input that is not text.
	errSessionBodyInvalid = errors.New("request body cannot be priced")
)

// sessionCostFields are the top-level body fields that change what a session
// request can cost: the pricing fields, and the ones that multiply the cost in
// a way the quote does not count, which are refused unless they leave it as
// priced.
var sessionCostFields = []string{
	"model", fieldMaxTokens, fieldMaxCompletionTokens, fieldMaxOutputTokens,
	"n", "n_cmpl", "best_of", "n_predict", "prompt",
}

// readSessionBody reads the body of a session request whole, asks a streaming
// upstream to report its usage, and returns the fields the request's cost
// depends on, with the JSON body as it will be forwarded. The pricer only gets
// a prefix of the body, so it prices from these instead, and they are read
// from the bytes the backend receives.
//
// Any body that is a JSON object is read as one, whatever its Content-Type
// says, since a backend may parse it as JSON all the same. The body is put
// back so it is forwarded as read, with a Content-Length that matches it. A
// body that is not a JSON object is left as it is and nil fields are
// returned: a pricer that prices from the fields then refuses it. So is a
// form, which is not read at all. A request with no body gets empty fields,
// and a content-encoded body is refused.
//
// A JSON body that repeats a field, or names one of the cost fields with other
// letter case, is refused. Parsers differ on which occurrence wins and whether
// case matters, so the backend could read a different model or limit than the
// one priced.
func readSessionBody(r *http.Request) (*pricer.RequestFields, []byte,
	error) {

	if r.Body == nil || r.Body == http.NoBody {
		return &pricer.RequestFields{}, nil, nil
	}

	for _, value := range r.Header.Values("Content-Encoding") {
		for _, enc := range strings.Split(value, ",") {
			enc = strings.TrimSpace(enc)
			if enc != "" && !strings.EqualFold(enc, "identity") {
				return nil, nil, errSessionBodyEncoded
			}
		}
	}

	// A form parser reads fields out of the same bytes a JSON parser
	// reads a different object from, so a form is not priced as JSON.
	// The type is matched loosely, as form parsers do, so a label that a
	// strict parser rejects, such as one with a repeated parameter, is
	// still taken as a form.
	for _, contentType := range r.Header.Values("Content-Type") {
		mediaType := strings.ToLower(strings.SplitN(
			contentType, ";", 2,
		)[0])
		if strings.Contains(mediaType, "x-www-form-urlencoded") ||
			strings.Contains(mediaType, "multipart/") {

			return nil, nil, nil
		}
	}

	if r.ContentLength > maxStreamUsageBodyBytes {
		return nil, nil, errSessionBodyTooLarge
	}

	original := r.Body
	body, err := io.ReadAll(
		io.LimitReader(original, maxStreamUsageBodyBytes+1),
	)
	_ = original.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("unable to read request body: %w", err)
	}
	if len(body) > maxStreamUsageBodyBytes {
		return nil, nil, errSessionBodyTooLarge
	}

	restore := func(body []byte) {
		setRequestBody(r, body)
	}

	if len(body) == 0 {
		restore(body)

		return &pricer.RequestFields{}, nil, nil
	}

	fields, ok := topLevelFields(body)
	if !ok {
		restore(body)

		return nil, nil, nil
	}
	if fields.repeated {
		return nil, nil, errSessionBodyInvalid
	}
	for key := range fields.spans {
		for _, name := range sessionCostFields {
			if key != name && strings.EqualFold(key, name) {
				return nil, nil, errSessionBodyInvalid
			}
		}
	}

	if field, ok := unpricedInput(body); ok {
		return nil, nil, fmt.Errorf("%w: %s refers to an input the quote "+
			"cannot see", errSessionBodyInvalid, field)
	}
	if found, ok := unlistedInput(body); ok {
		return nil, nil, fmt.Errorf("%w: %s is not text input the "+
			"quote can price", errSessionBodyInvalid, found)
	}

	priced, err := pricingFields(body, fields)
	if err != nil {
		return nil, nil, err
	}

	body = withStreamUsage(body)
	priced.BodyBytes = int64(len(body))
	restore(body)

	return priced, body, nil
}

// setRequestBody replaces a request's body with one held in memory, with a
// matching length.
func setRequestBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
}

// pricingFields reads the fields a request's cost depends on out of its body.
// The model must be a string, and the limits whole numbers, or absent or null.
func pricingFields(body []byte,
	fields bodyFields) (*pricer.RequestFields, error) {

	value := func(name string) ([]byte, bool) {
		span, ok := fields.spans[name]
		if !ok {
			return nil, false
		}
		raw := body[span.start:span.end]

		return raw, !bytes.Equal(raw, []byte("null"))
	}

	integer := func(name string) (int64, error) {
		raw, ok := value(name)
		if !ok {
			return 0, nil
		}
		// A fraction, an exponent or a string does not parse, and a
		// lenient backend could read it as a larger whole number. Some
		// backends read a limit below 1 as no limit at all.
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %s is not a whole number",
				errSessionBodyInvalid, name)
		}
		if n < 1 {
			return 0, fmt.Errorf("%w: %s is below 1",
				errSessionBodyInvalid, name)
		}

		return n, nil
	}

	var priced pricer.RequestFields
	if raw, ok := value("model"); ok {
		if err := json.Unmarshal(raw, &priced.Model); err != nil {
			return nil, fmt.Errorf("%w: model is not a string",
				errSessionBodyInvalid)
		}
	}

	maxTokens, err := integer(fieldMaxTokens)
	if err != nil {
		return nil, err
	}
	maxCompletion, err := integer(fieldMaxCompletionTokens)
	if err != nil {
		return nil, err
	}
	maxOutput, err := integer(fieldMaxOutputTokens)
	if err != nil {
		return nil, err
	}
	priced.MaxTokens = max(maxTokens, maxCompletion, maxOutput)

	// llama.cpp reads its number of completions from n_cmpl if set, and
	// from n otherwise.
	choices, err := integer("n")
	if err != nil {
		return nil, err
	}
	completions, err := integer("n_cmpl")
	if err != nil {
		return nil, err
	}
	priced.N = max(choices, completions)

	// The fields below multiply what a request can generate in a way
	// the quote does not count.
	bestOf, err := integer("best_of")
	if err != nil {
		return nil, err
	}
	if bestOf > 1 {
		return nil, fmt.Errorf("%w: best_of is above 1",
			errSessionBodyInvalid)
	}

	if _, ok := value("n_predict"); ok {
		return nil, fmt.Errorf("%w: n_predict is not priced",
			errSessionBodyInvalid)
	}

	if prompts, err := promptCount(value("prompt")); err != nil {
		return nil, err
	} else if prompts > 1 {
		return nil, fmt.Errorf("%w: prompt holds more than one prompt",
			errSessionBodyInvalid)
	}

	return &priced, nil
}

// promptCount returns how many prompts a legacy completions prompt field
// holds, each generating its own completions. A string is one prompt, and so
// is an array that holds a token ID, since backends read an array of token
// IDs, or of token IDs mixed with strings, as one prompt. Any other array is
// one prompt per element.
func promptCount(raw []byte, ok bool) (int, error) {
	if !ok || raw[0] != '[' {
		return 1, nil
	}

	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return 0, fmt.Errorf("%w: prompt is not an array",
			errSessionBodyInvalid)
	}

	for _, part := range parts {
		part = bytes.TrimSpace(part)
		if len(part) > 0 && (part[0] == '-' ||
			(part[0] >= '0' && part[0] <= '9')) {

			return 1, nil
		}
	}

	return max(len(parts), 1), nil
}

// unpricedInput reports whether a JSON body refers to an input the backend
// fetches or looks up itself, and returns the field that does. The quote
// bounds the prompt by the body's size, and such an input costs tokens the
// body does not hold: a URL other than a data URL under a url or *_url field,
// such as a remote image, a stored file by file_id, or a previous response or
// conversation at the top level. It also reports a body that asks for output
// the output limit does not bound: context management or a compaction_trigger
// item, which have the backend summarize the conversation, and a prediction.
// Field names are matched in any letter case, and every occurrence of a
// repeated nested field is checked. unlistedInput then refuses any other
// input that is not text. A body it cannot walk is reported as holding one.
func unpricedInput(body []byte) (string, bool) {
	const unreadable = "the body"

	// A field holds an unpriced input if it is a top-level previous
	// response, conversation, context management or prediction with any
	// value but null, or a file ID with a scalar value. An object under
	// file_id, such as a property in a tool's schema, is walked instead.
	// Context management asks the backend to summarize the conversation in
	// a generation the output limit does not bound, and the tokens of a
	// prediction the backend rejects are billed as output beyond it.
	referenceField := func(key string, topLevel bool,
		tok json.Token) bool {

		if tok == nil {
			return false
		}
		if strings.EqualFold(key, "file_id") {
			_, isDelim := tok.(json.Delim)
			return !isDelim
		}

		if !topLevel {
			return false
		}
		for _, name := range []string{
			"previous_response_id", "conversation",
			"context_management", "prediction",
		} {
			if strings.EqualFold(key, name) {
				return true
			}
		}

		return false
	}

	// An input item of type compaction_trigger asks the backend to
	// summarize the conversation as above.
	compactionItem := func(key, value string) bool {
		return strings.EqualFold(key, "type") &&
			strings.EqualFold(value, "compaction_trigger")
	}
	urlField := func(key string) bool {
		key = strings.ToLower(key)
		return key == "url" || strings.HasSuffix(key, "_url")
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	// value reads the next value, the value of the field key, and
	// reports the first field in it that holds an unpriced input. An
	// array's elements are checked against the field the array is under,
	// so a list of URLs is checked like one URL.
	var value func(key string, topLevel bool) (string, bool)
	value = func(key string, topLevel bool) (string, bool) {
		tok, err := dec.Token()
		if err != nil {
			return unreadable, true
		}
		if referenceField(key, topLevel, tok) {
			return key, true
		}

		switch tok {
		case json.Delim('{'):
			for dec.More() {
				name, err := dec.Token()
				if err != nil {
					return unreadable, true
				}
				field, _ := name.(string)
				if found, ok := value(field, false); ok {
					return found, true
				}
			}

		case json.Delim('['):
			for dec.More() {
				if found, ok := value(key, false); ok {
					return found, true
				}
			}

		default:
			s, isString := tok.(string)
			if isString && urlField(key) && !strings.HasPrefix(
				strings.ToLower(s), "data:",
			) {

				return key, true
			}
			if isString && compactionItem(key, s) {
				return s, true
			}

			return "", false
		}

		// The closing delimiter of the object or array.
		if _, err := dec.Token(); err != nil {
			return unreadable, true
		}

		return "", false
	}

	// The body was already found to be one valid JSON object, so these
	// errors are not expected.
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return unreadable, true
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return unreadable, true
		}
		field, _ := name.(string)
		if found, ok := value(field, true); ok {
			return found, true
		}
	}
	if _, err := dec.Token(); err != nil {
		return unreadable, true
	}

	return "", false
}

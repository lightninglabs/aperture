package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

// errAmbiguousBody marks a JSON request body that a backend could read
// differently from the pricer, so it is refused rather than metered.
var errAmbiguousBody = errors.New("ambiguous JSON request body")

// errBodyTooLarge marks a request body over maxStreamUsageBodyBytes, which is
// refused rather than forwarded unchecked.
var errBodyTooLarge = errors.New("request body too large")

// ambiguousBodyMessage is the response to a request refused with
// errAmbiguousBody.
const ambiguousBodyMessage = "malformed, ambiguous or content-encoded " +
	"request body"

// bodyTooLargeMessage is the response to a request refused with
// errBodyTooLarge.
var bodyTooLargeMessage = fmt.Sprintf("request body over %d bytes",
	maxStreamUsageBodyBytes)

// pricedFieldNames maps the case folded form of each top-level body field a
// pricer reads to its exact name. It mirrors the fields meterd prices by.
var pricedFieldNames = map[string]string{
	foldKey("model"):                 "model",
	foldKey("max_tokens"):            "max_tokens",
	foldKey("max_completion_tokens"): "max_completion_tokens",
	foldKey("n"):                     "n",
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

	seen := make(map[string]struct{}, len(fields.keys))
	for _, key := range fields.keys {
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

// prepareMeteredBody reads a metered request's body, refuses one that is
// ambiguous, and asks a stream for its usage. A body too large to read in full
// is left as it is.
func prepareMeteredBody(r *http.Request) error {
	body, err := readMeteredBody(r)
	if err != nil || body == nil {
		return err
	}

	if err := checkBodyKeys(body.data); err != nil {
		return err
	}

	requestStreamUsage(r, body)

	return nil
}

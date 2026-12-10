package proxy

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"

	"github.com/lightninglabs/aperture/pricer"
)

// The request body fields that hold a request's output limit.
const (
	fieldMaxTokens           = "max_tokens"
	fieldMaxCompletionTokens = "max_completion_tokens"
	fieldMaxOutputTokens     = "max_output_tokens"
)

// outputLimitFields returns the request body field the backend reads the
// output limit of a request to path from, followed by any other field it also
// reads it from, or nothing for a path aperture does not know the field of.
// The Chat Completions field depends on the backend, so the service says which
// one it reads. The backends that read max_completion_tokens also read
// max_tokens, except for OpenAI's reasoning models, which refuse it.
func (s *Service) outputLimitFields(path string) []string {
	path = strings.TrimRight(path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		field := s.DynamicPrice.OutputLimitField
		if field == pricer.OutputLimitMaxTokens {
			return []string{fieldMaxTokens}
		}

		return []string{fieldMaxCompletionTokens, fieldMaxTokens}

	case strings.HasSuffix(path, "/responses"):
		return []string{fieldMaxOutputTokens}

	case strings.HasSuffix(path, "/messages"),
		strings.HasSuffix(path, "/completions"):

		return []string{fieldMaxTokens}
	}

	return nil
}

// backendPath returns the path the backend gets a request on, after the
// service's rewrite prefix.
func (s *Service) backendPath(r *http.Request) string {
	backendURL := *r.URL
	s.rewriteRequestPath(&http.Request{URL: &backendURL})

	return backendURL.Path
}

// limitSessionOutput makes sure the field the backend reads the output limit
// of a session request from holds a limit no larger than the one it was
// charged for: the largest limit the body sets, or else the one the quote
// covers. body is the request's JSON body as read for pricing. A body that
// sets one of the fields the backend reads already holds such a limit, since
// the charge counted the largest of the limit fields. A request that sets
// none of them gets the charged limit in the first. A pricer that quotes no
// limit leaves a request that sets none without one.
func limitSessionOutput(r *http.Request, target *Service,
	fields *pricer.RequestFields, body []byte, quotedLimit int64) {

	if fields == nil || len(body) == 0 {
		return
	}

	limit := fields.MaxTokens
	if limit <= 0 {
		limit = quotedLimit
	}
	limitFields := target.outputLimitFields(target.backendPath(r))
	if limit <= 0 || len(limitFields) == 0 {
		return
	}

	setRequestBody(r, withOutputLimit(body, limitFields, limit))
}

// withOutputLimit returns a JSON object body with the first of fields set to
// limit, unless the body already sets one of them to something other than
// null. A body that is not a single JSON object is returned as is.
func withOutputLimit(body []byte, fields []string, limit int64) []byte {
	index, ok := topLevelFields(body)
	if !ok {
		return body
	}

	for _, field := range fields {
		span, ok := index.spans[field]
		if ok && !bytes.Equal(body[span.start:span.end], []byte("null")) {
			return body
		}
	}

	value := strconv.FormatInt(limit, 10)
	if span, ok := index.spans[fields[0]]; ok {
		return splice(body, span.start, span.end, value)
	}

	insert := strconv.Quote(fields[0]) + ":" + value
	if len(index.spans) > 0 {
		insert += ","
	}

	return splice(body, index.open+1, index.open+1, insert)
}

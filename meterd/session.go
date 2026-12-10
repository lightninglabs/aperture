package meterd

import (
	"context"
	"net/http"

	"github.com/lightninglabs/aperture/pricesrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// QuoteSession prices one request drawn against a prepaid MPP session balance.
//
// The quote is the most the request can cost. Aperture deducts it before the
// backend runs and settles the request to its actual cost afterwards. A
// shortfall found only then can only come out of what is left of the deposit,
// which may already be spent. The prompt is bounded by the body
// size at PromptBytesPerToken bytes per token and priced at the full input
// rate, and the completion by max_tokens for each of n choices at the output
// rate. A request that sets no max_tokens is quoted at EstimatedTokens, which
// is returned so aperture can set it as the request's output limit and the
// backend cannot generate more than was paid for.
//
// Nothing is booked or reserved here. The session's balance lives in aperture,
// which deducts this quote itself and refunds whatever is left when the
// session closes, so a quote the buyer never uses costs the pricer nothing to
// have given.
func (s *Server) QuoteSession(_ context.Context,
	req *pricesrpc.QuoteSessionRequest) (*pricesrpc.QuoteSessionResponse,
	error) {

	// Aperture reads the pricing fields out of every session request
	// whose body is a JSON object. A charged request without them has a
	// body this pricer cannot bound, so it is refused rather than priced
	// from the serialized prefix, whose parse is not the backend's.
	if req.SessionId != "" && req.RequestFields == nil {
		return nil, status.Error(codes.InvalidArgument, "the request "+
			"body is not a JSON object aperture could read")
	}

	fields, err := sessionRequestFields(
		req.RequestFields, req.HttpRequestText,
	)
	if err != nil {
		return nil, err
	}
	if fields.MaxTokens < 0 || fields.N < 0 {
		return nil, status.Error(codes.InvalidArgument, "max_tokens "+
			"and n must not be negative")
	}

	model, rates, err := s.rates.ResolveModel(fields.Model)
	if err != nil {
		return nil, resolveModelError(fields.Model, err)
	}

	completion, setMaxTokens := fields.MaxTokens, int64(0)
	if completion <= 0 {
		completion = s.cfg.EstimatedTokens
		setMaxTokens = completion
	}
	if completion <= 0 {
		return nil, status.Error(codes.InvalidArgument, "the request "+
			"sets no max_tokens and no default is configured")
	}

	bytesPerToken := s.cfg.PromptBytesPerToken
	if bytesPerToken <= 0 {
		bytesPerToken = DefaultPromptBytesPerToken
	}
	prompt := ceilDiv(max(fields.BodyBytes, 0), bytesPerToken)
	choices := max(fields.N, 1)
	unitPrice := maxCostSats(prompt, completion, choices, rates)

	log.Debugf("Quoted %d sats for one session request of model %s with "+
		"at most %d prompt tokens and %d completion tokens for %d "+
		"choices (path %s)", unitPrice, model, prompt, completion,
		choices, req.Path)

	// The deposit is left to aperture's configured multiplier. How many
	// requests a session should hold before it needs a top-up is an
	// operator policy, not a pricing question, and the operator already
	// expresses it with sessiondepositmultiplier.
	return &pricesrpc.QuoteSessionResponse{
		UnitPriceSats: unitPrice,
		MaxTokens:     setMaxTokens,
	}, nil
}

// sessionRequestFields returns the pricing fields of a session request:
// the ones aperture read from the whole body if it sent them, and otherwise
// the ones the serialized request yields. That is only the case for a fresh
// challenge, since a charged request without fields is refused: a body larger
// than the serialized prefix only yields its model and size.
func sessionRequestFields(fields *pricesrpc.RequestFields,
	httpRequestText string) (*pricesrpc.RequestFields, error) {

	if fields != nil {
		return fields, nil
	}

	model, determinate := modelFromRequestText(httpRequestText)
	if !determinate {
		return nil, status.Error(codes.InvalidArgument, "unable to "+
			"determine the request model")
	}

	size, known := requestBodySize(httpRequestText)
	if !known {
		return nil, status.Error(codes.InvalidArgument, "unable to "+
			"determine the request body size")
	}

	maxTokens, choices := completionFromRequestText(httpRequestText)

	return &pricesrpc.RequestFields{
		Model:     model,
		MaxTokens: maxTokens,
		N:         choices,
		BodyBytes: size,
	}, nil
}

// SettleSession costs a response that was served against a session balance and
// returns what the request should actually have cost.
//
// The cost is derived from the same trailing usage object ReportUsage reads,
// and priced exactly per direction when the prompt and completion split is
// known: an all-completion workload costs the full output rate rather than the
// blended one the estimate assumed. Millisatoshis round up to satoshis, so
// rounding never favours the client.
//
// A response that carries no usage object settles at what aperture deducted
// rather than at zero. Returning zero would make every unparseable response
// free, which turns a truncated stream or an unexpected content type into an
// unmetered request. Leaving the deduction in place charges the most the
// request could cost, which the buyer paid before it was served, and is the
// honest answer when nothing better is known.
func (s *Server) SettleSession(_ context.Context,
	req *pricesrpc.SettleSessionRequest) (*pricesrpc.SettleSessionResponse,
	error) {

	if !req.Complete {
		log.Infof("Session %s settlement covers an incomplete response "+
			"(path %s, status %d)", req.SessionId, req.Path,
			req.HttpStatus)
	}

	// Aperture strips the client's Accept-Encoding on a session bearer
	// request so the captured tail is plaintext. A non-identity encoding
	// here means the tail is compressed bytes that cannot be costed, which
	// would silently settle every request at its estimate.
	if enc := req.ContentEncoding; enc != "" && enc != "identity" {
		log.Errorf("Session %s settlement carries a non-identity "+
			"Content-Encoding %q (path %s): the captured tail may "+
			"be compressed and unparseable, usage could go "+
			"unpriced", req.SessionId, enc, req.Path)
	}

	counts, found := extractUsage(req.ContentType, req.ResponseTail)
	if !found {
		if req.Complete && req.HttpStatus == http.StatusOK {
			log.Warnf("No usage object found in complete 200 "+
				"response for session %s (path %s), settling "+
				"at the %d sat estimate", req.SessionId,
				req.Path, req.EstimateSats)
		} else {
			log.Debugf("No usage object found for session %s "+
				"(path %s, status %d, complete %v), settling "+
				"at the %d sat estimate", req.SessionId,
				req.Path, req.HttpStatus, req.Complete,
				req.EstimateSats)
		}

		return &pricesrpc.SettleSessionResponse{
			CostSats: req.EstimateSats,
		}, nil
	}

	// A session books no model the way a bundle does, so the rates come
	// from the model named in the echoed request. Without them there is no
	// way to price the tokens, and the estimate stands: guessing at another
	// model's rates would be worse than charging what the buyer was quoted.
	requested, determinate := req.RequestFields.GetModel(), true
	if req.RequestFields == nil {
		requested, determinate = modelFromRequestText(
			req.HttpRequestText,
		)
	}
	if !determinate {
		log.Warnf("Unable to determine the model of the session %s "+
			"request, settling at the %d sat estimate",
			req.SessionId, req.EstimateSats)

		return &pricesrpc.SettleSessionResponse{
			CostSats: req.EstimateSats,
		}, nil
	}

	_, rates, err := s.rates.ResolveModel(requested)
	if err != nil {
		log.Warnf("No rates to price session %s against, settling at "+
			"the %d sat estimate: %v", req.SessionId,
			req.EstimateSats, err)

		return &pricesrpc.SettleSessionResponse{
			CostSats: req.EstimateSats,
		}, nil
	}

	costSats := usageCostSats(&counts, rates)

	log.Infof("Session %s request cost %d sats against a %d sat estimate "+
		"(path %s)", req.SessionId, costSats, req.EstimateSats,
		req.Path)

	return &pricesrpc.SettleSessionResponse{CostSats: costSats}, nil
}

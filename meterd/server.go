package meterd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/lightninglabs/aperture/pricesrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const (
	// janitorInterval is how often the janitor scans for stale bundles.
	// It runs frequently so mint spam is reaped soon after its short TTL
	// elapses.
	janitorInterval = time.Minute

	// flushInterval is how often the coalesced state flusher writes pending
	// state to disk. Bookings only mark the store dirty, so a burst of
	// un-paid challenge mints coalesces into at most one file rewrite per
	// interval instead of one per request.
	flushInterval = 5 * time.Second

	// maxRecvMsgSize is the maximum size in bytes of a gRPC message the
	// server accepts. The pricer serializes a bounded body prefix, but the
	// default 4 MiB cap is raised so a legitimately large request head
	// cannot trip a ResourceExhausted error on the metering path.
	maxRecvMsgSize = 32 * 1024 * 1024

	// maxAuthorizeAttempts bounds how often AuthorizeRequest decides a
	// request again because its bundle changed under it. A bundle changes
	// at most once, since the one a reservation lands on is marked used
	// and stays, so the second attempt already sees it.
	maxAuthorizeAttempts = 3

	// paidQuoteTolerancePercent is how far below today's bundle quote a
	// paid amount may fall and still book a bundle for a token whose
	// booking is gone. The quote can move with the rates between the
	// challenge and the first request, as it does when rates follow a
	// BTC-USD feed, and a payment within this margin still buys at least
	// that share of a full bundle.
	paidQuoteTolerancePercent = 10

	// settleBytesPerToken is the request body bytes counted as one prompt
	// token when settling a response that carries no usage object. Four
	// is the usual average for English text under byte-level BPE, so the
	// settle figure tracks the real prompt instead of the one token per
	// byte bound the reservation uses for admission.
	settleBytesPerToken = 4
)

// Server implements the pricesrpc.Prices service with token bundle metering.
// A client purchases a bundle of Config.BundleTokens LLM tokens with a
// single L402 payment and draws it down across requests. Once the bundle is
// spent, AuthorizeRequest denies further requests and quotes the price of
// the next bundle, prompting aperture to mint a fresh 402 challenge.
type Server struct {
	pricesrpc.UnimplementedPricesServer

	cfg   *Config
	store Store
	rates RateSource

	grpcServer *grpc.Server

	quit chan struct{}
	wg   sync.WaitGroup
}

// serverOptions holds the pluggable dependencies of a Server that an
// embedder can override.
type serverOptions struct {
	store Store
	rates RateSource
}

// ServerOption customizes a Server beyond its config. The options exist so
// that a daemon building on meterd as a library can swap in its own storage
// and pricing while reusing the metering logic unchanged.
type ServerOption func(*serverOptions)

// WithStore makes the server track bundles in the given store instead of the
// default JSON file store.
func WithStore(store Store) ServerOption {
	return func(o *serverOptions) {
		o.store = store
	}
}

// WithRateSource makes the server price with the given rate source instead
// of the static table built from the config's models map.
func WithRateSource(rates RateSource) ServerOption {
	return func(o *serverOptions) {
		o.rates = rates
	}
}

// NewServer creates a Server from the given configuration, loading any
// persisted bundle state. Without options, bundles live in the JSON file
// store and prices come from the config's static models map.
func NewServer(cfg *Config, opts ...ServerOption) (*Server, error) {
	options := &serverOptions{}
	for _, opt := range opts {
		opt(options)
	}

	st := options.store
	if st == nil {
		// The eviction age floor matches the janitor's TTL: within it a
		// paid-but-not-yet-used bundle is immune to count eviction, and
		// beyond it the janitor reaps unauthorized bundles anyway.
		minEvictionAge := cfg.UnauthorizedBundleTTL
		if minEvictionAge <= 0 {
			minEvictionAge = DefaultUnauthorizedBundleTTL
		}

		// Zero selects the default, negative disables expiry.
		reservationTTL := cfg.ReservationTTL
		if reservationTTL == 0 {
			reservationTTL = DefaultReservationTTL
		}

		var err error
		st, err = NewJSONStore(JSONStoreConfig{
			StatePath:       cfg.StatePath,
			MaxUnauthorized: cfg.MaxUnauthorizedBundles,
			MinEvictionAge:  minEvictionAge,
			ReservationTTL:  reservationTTL,
		})
		if err != nil {
			return nil, err
		}
	}

	rates := options.rates
	if rates == nil {
		rates = newStaticRates(cfg)
	}

	return &Server{
		cfg:   cfg,
		store: st,
		rates: rates,
		quit:  make(chan struct{}),
	}, nil
}

// Start begins listening on the configured address and serving the prices
// gRPC interface, and launches the janitor.
func (s *Server) Start() error {
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxRecvMsgSize),
	}
	if s.cfg.TLSCertPath != "" {
		creds, err := credentials.NewServerTLSFromFile(
			s.cfg.TLSCertPath, s.cfg.TLSKeyPath,
		)
		if err != nil {
			return fmt.Errorf("unable to load TLS credentials: "+
				"%w", err)
		}

		opts = append(opts, grpc.Creds(creds))
	}

	s.grpcServer = grpc.NewServer(opts...)
	pricesrpc.RegisterPricesServer(s.grpcServer, s)

	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("unable to listen on %s: %w",
			s.cfg.ListenAddr, err)
	}

	log.Infof("Prices server listening on %s", listener.Addr())

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		if err := s.grpcServer.Serve(listener); err != nil {
			log.Errorf("gRPC server exited with error: %v", err)
		}
	}()

	s.wg.Add(1)
	go s.janitor()

	s.wg.Add(1)
	go s.flusher()

	return nil
}

// Stop shuts down the gRPC server, the janitor and the flusher, draining any
// pending state to disk.
func (s *Server) Stop() {
	close(s.quit)

	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
	}

	s.wg.Wait()

	// Drain any state still pending after the workers have stopped.
	if err := s.store.Flush(); err != nil {
		log.Errorf("Unable to flush state on shutdown: %v", err)
	}
}

// flusher periodically drains coalesced state to disk, so bookings do not each
// trigger a synchronous full-file rewrite.
func (s *Server) flusher() {
	defer s.wg.Done()

	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := s.store.Flush(); err != nil {
				log.Errorf("Unable to flush state: %v", err)
			}

		case <-s.quit:
			return
		}
	}
}

// janitor periodically expires bundles that were booked but never used by an
// authorized request within the bundle TTL, and drops expired reservations.
func (s *Server) janitor() {
	defer s.wg.Done()

	ticker := time.NewTicker(janitorInterval)
	defer ticker.Stop()

	ttl := s.unauthorizedBundleTTL()
	for {
		select {
		case <-ticker.C:
			if n := s.store.ExpireStale(ttl); n > 0 {
				log.Infof("Expired %d stale bundle(s) never "+
					"used within %v", n, ttl)
			}

		case <-s.quit:
			return
		}
	}
}

// reservationsExpire reports whether the store drops leaked reservations. A
// store that does not say so is assumed to hold them forever.
func (s *Server) reservationsExpire() bool {
	expirer, ok := s.store.(ReservationExpirer)

	return ok && expirer.ReservationsExpire()
}

// unauthorizedBundleTTL returns how long a never-authorized bundle is retained
// before the janitor reaps it, falling back to the default when unset.
func (s *Server) unauthorizedBundleTTL() time.Duration {
	if s.cfg.UnauthorizedBundleTTL > 0 {
		return s.cfg.UnauthorizedBundleTTL
	}

	return DefaultUnauthorizedBundleTTL
}

// resolveModelError turns a RateSource error into the gRPC status the server
// answers with. An unknown model, or none when there is no default, is the
// client's mistake: InvalidArgument, naming only the model the client sent,
// since aperture shows the message to the client. Any other error is a failure of the rate source, such as a price
// feed that cannot be reached: it is logged and answered with a generic
// Internal error, so its text stays with the seller.
func resolveModelError(requested string, err error) error {
	switch {
	case errors.Is(err, ErrUnknownModel) && requested == "":
		return status.Error(codes.InvalidArgument, "the request names "+
			"no model")

	case errors.Is(err, ErrUnknownModel):
		return status.Errorf(codes.InvalidArgument, "unknown model %q",
			requested)
	}

	log.Errorf("Unable to resolve the rates of model %q: %v", requested,
		err)

	return status.Error(codes.Internal, "unable to resolve model rates")
}

// GetPrice quotes the price of a token bundle for the model named in the
// JSON body of the serialized HTTP request. Requests naming no model are
// priced as the default model; requests naming an unknown model are
// rejected with an InvalidArgument error, since a model the seller never
// priced must not be quoted (or proxied) at another model's rate.
func (s *Server) GetPrice(_ context.Context,
	req *pricesrpc.GetPriceRequest) (*pricesrpc.GetPriceResponse, error) {

	requested, determinate := modelFromRequestText(req.HttpRequestText)
	if !determinate {
		return nil, status.Error(codes.InvalidArgument, "unable to "+
			"determine the request model")
	}

	model, rates, err := s.rates.ResolveModel(requested)
	if err != nil {
		return nil, resolveModelError(requested, err)
	}

	bundleTokens := s.rates.BundleTokens(model)
	price := bundleQuoteSats(bundleTokens, rates)

	log.Debugf("Quoted %d sats for a bundle of %d tokens of model %s "+
		"(path %s)", price, bundleTokens, model, req.Path)

	return &pricesrpc.GetPriceResponse{PriceSats: price}, nil
}

// ChallengeMinted books a fresh token bundle for the minted challenge's
// token ID, remembering the model and the quoted price. Booking is
// idempotent per token ID.
func (s *Server) ChallengeMinted(_ context.Context,
	req *pricesrpc.ChallengeMintedRequest) (
	*pricesrpc.ChallengeMintedResponse, error) {

	requested, determinate := modelFromRequestText(req.HttpRequestText)
	if !determinate {
		return nil, status.Error(codes.InvalidArgument, "unable to "+
			"determine the request model")
	}

	model, _, err := s.rates.ResolveModel(requested)
	if err != nil {
		return nil, resolveModelError(requested, err)
	}

	bundleTokens := s.rates.BundleTokens(model)
	booked, err := s.store.Book(
		req.TokenId, model, bundleTokens, req.PriceSats,
	)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to book "+
			"bundle: %v", err)
	}

	if booked {
		log.Infof("Booked bundle of %d tokens of model %s for %d "+
			"sats (token %s)", bundleTokens, model,
			req.PriceSats, req.TokenId)
	}

	return &pricesrpc.ChallengeMintedResponse{}, nil
}

// AuthorizeRequest allows a request through while the token's bundle still
// has tokens left. Unknown tokens and exhausted bundles are denied together
// with a quote for the next bundle, so aperture can mint a fresh challenge
// without a round trip through GetPrice. An unknown token whose request names
// the amount its credential paid is booked a bundle of that value instead, see
// bookPaidBundle. A request whose model does not match the bundle's booked
// model is also denied, so a cheap-model bundle cannot be spent on an
// expensive model. Business logic denials are never errors. The client errors
// (InvalidArgument) are a request whose model cannot be read and, for a token
// booked from its paid amount, a model that cannot be priced; any other error
// is an internal failure.
//
// A bundle can change between being read and being reserved against: the
// janitor can reap an unused booking, and a concurrent request with the same
// paid credential can book it again for another model. Authorize marks the
// bundle it reserves against as used, and a used bundle is never deleted, so
// reading the bundle back after reserving shows which one the reservation is
// on. If that is not the bundle the request was checked against, or the
// bundle the request was checked against is gone by the time it reserves, the
// reservation is released and the request is decided again, which books a
// paid token's bundle afresh if it now has none.
func (s *Server) AuthorizeRequest(_ context.Context,
	req *pricesrpc.AuthorizeRequestRequest) (
	*pricesrpc.AuthorizeRequestResponse, error) {

	for range maxAuthorizeAttempts {
		resp, changed, err := s.authorizeOnce(req)
		if !changed {
			return resp, err
		}

		log.Debugf("Bundle of token %s changed while authorizing a "+
			"request, deciding it again", req.TokenId)
	}

	return nil, status.Errorf(codes.Internal, "bundle of token %s kept "+
		"changing while authorizing", req.TokenId)
}

// sameBundle reports whether two reads of a token's bundle agree on what a
// request is checked against: whether there is a bundle, and its model.
func sameBundle(a Bundle, aKnown bool, b Bundle, bKnown bool) bool {
	if !aKnown || !bKnown {
		return aKnown == bKnown
	}

	return a.Model == b.Model
}

// authorizeOnce makes one AuthorizeRequest decision. It reports changed, with
// any reservation released, when the bundle it reserved against is not the
// one it checked the request against.
func (s *Server) authorizeOnce(req *pricesrpc.AuthorizeRequestRequest) (
	*pricesrpc.AuthorizeRequestResponse, bool, error) {

	booked, known := s.store.Get(req.TokenId)
	if !known && req.PaidSats > 0 {
		var (
			deny *pricesrpc.AuthorizeRequestResponse
			err  error
		)
		booked, known, deny, err = s.bookPaidBundle(req)
		if err != nil || deny != nil {
			return deny, false, err
		}
	}

	// A request against a known bundle whose model differs from the one the
	// bundle was booked with is denied, so a cheap-model bundle cannot be
	// spent on a more expensive model. The booked model is authoritative,
	// and an unresolvable model fails closed: a model the rate source does
	// not know cannot be proxied upstream on another model's bundle.
	ceiling := s.cfg.BundleTokens
	if known {
		requested, determinate := modelFromRequestText(
			req.HttpRequestText,
		)

		// A request whose model we could not read must not ride an
		// existing bundle: the guard below is the only thing keeping a
		// cheap bundle from paying for an expensive model, and it is
		// skipped entirely when the model is unknown. Erroring rather
		// than denying is deliberate, since a denial would mint a
		// fresh challenge and the buyer would pay for a bundle whose
		// ChallengeMinted is about to fail the same way.
		if !determinate {
			return nil, false, status.Error(codes.InvalidArgument,
				"unable to determine the request model")
		}

		if requested != "" {
			resolved, _, err := s.rates.ResolveModel(requested)
			switch {
			case err != nil:
				return s.denyAuthorization(
					req.TokenId, requested,
					fmt.Sprintf("unknown request model "+
						"%q", requested),
				), false, nil

			case resolved != booked.Model:
				// Quote a bundle for the model the client
				// actually asked for, so the fresh challenge
				// lets them buy what they want rather than
				// re-buying the cheap bundle.
				return s.denyAuthorization(
					req.TokenId, resolved,
					fmt.Sprintf("request model %q does "+
						"not match bundle model %q",
						resolved, booked.Model),
				), false, nil
			}
		}

		ceiling = s.rates.BundleTokens(booked.Model)
	}

	// The reservation covers the prompt as well as the completion. The
	// settle estimate is the realistic cost a response without usage is
	// debited, kept apart from the generous bound used for admission.
	estimate, settle := s.reservationEstimate(req.HttpRequestText, ceiling)

	auth, found, err := s.store.Authorize(req.TokenId, estimate)
	if err != nil {
		return nil, false, status.Errorf(codes.Internal, "unable to "+
			"update bundle state: %v", err)
	}

	// The bundle Authorize found is now marked used, so it stays put and
	// this read shows which one it was. A bundle read as known that
	// Authorize did not find was deleted in between, which changes it too.
	if found || known {
		changed := !found
		if found {
			reserved, ok := s.store.Get(req.TokenId)
			changed = !sameBundle(booked, known, reserved, ok)
		}

		if changed {
			if auth.Admitted && estimate > 0 {
				err := s.releaseReservation(
					req.TokenId, estimate,
				)
				if err != nil {
					return nil, false, status.Errorf(
						codes.Internal, "unable to "+
							"release reservation: "+
							"%v", err,
					)
				}
			}

			return nil, true, nil
		}
	}

	if found && auth.Admitted {
		log.Debugf("Authorized request for token %s reserving %d "+
			"tokens, %d tokens available", req.TokenId, estimate,
			auth.Available)

		s.recordPayment(req.TokenId, req.HttpRequestText)

		// The reserved and settle estimates ride back to aperture,
		// which echoes them in the matching usage report so the exact
		// reservation is released rather than an approximate default.
		return &pricesrpc.AuthorizeRequestResponse{
			Allowed:          true,
			ReservedEstimate: estimate,
			SettleEstimate:   settle,
		}, false, nil
	}

	// The token is unknown, its bundle is spent, or in-flight
	// reservations leave too little for this request. Quote the next
	// bundle at the booked model's rate, or else the requested model's.
	reason := "unknown L402 token"
	var (
		model      string
		retryLater bool
	)
	if found {
		reason = "token bundle exhausted"
		if known {
			model = booked.Model
		}

		// A funded bundle frees up once requests in flight settle, so
		// tell the buyer to retry. Without expiry a leak would never
		// clear, so quote instead.
		if auth.Remaining > 0 && s.reservationsExpire() {
			retryLater = true
			reason = fmt.Sprintf("token bundle has %d tokens "+
				"available after in-flight reservations, "+
				"request needs %d", auth.Available, estimate)
		}
	}
	if model == "" {
		// Best effort only: this picks the model to quote the next
		// bundle at, and an unreadable one just leaves the price at
		// zero so aperture falls back to GetPrice.
		model, _ = modelFromRequestText(req.HttpRequestText)
	}

	resp := s.denyAuthorization(req.TokenId, model, reason)
	resp.RetryLater = retryLater

	return resp, false, nil
}

// releaseReservation releases a reservation of the given estimate without
// debiting anything. A store that keeps a usage ledger is never sent Debit, so
// it goes through DebitUsage with a record of no usage, as a report that
// found none does.
func (s *Server) releaseReservation(tokenID string, estimate int64) error {
	if ledger, ok := s.store.(UsageLedger); ok {
		_, _, err := ledger.DebitUsage(
			tokenID, estimate, UsageRecord{Source: UsageNone},
		)

		return err
	}

	_, _, err := s.store.Debit(tokenID, 0, estimate)

	return err
}

// bookPaidBundle books a bundle for a token the store has no bundle for, when
// the request names the amount its credential paid. Aperture has verified that
// payment, so the token is paid even though its booking is gone, for example
// because the payment or the first request came after the janitor reaped it.
//
// The bundle is booked for the model the request names, and only when the
// paid amount covers a bundle of that model at today's quote, less
// paidQuoteTolerancePercent for rates that moved since the challenge. A
// payment that does not cover it is denied with a quote for that model, as a
// request for another model than a live booking's is, and books nothing, so
// the buyer can still use it on the model it paid for. Neither the credential
// nor anything left in the store says which model the challenge was quoted
// for, so this is what keeps a payment for a cheap model from becoming a small
// bundle of a dear one, whose first request would be admitted at any size.
//
// The bundle is booked at the paid amount and holds the tokens that amount
// buys of the model at the current rates, rounded down, so it is never worth
// more than the payment.
//
// It books only when the store keeps every bundle a request has used (see
// BundleKeeper). A store that can forget a used bundle would otherwise sell
// the same credential a fresh balance again. It returns the token's bundle and
// whether there is one, or a denial to answer with instead.
func (s *Server) bookPaidBundle(req *pricesrpc.AuthorizeRequestRequest) (
	Bundle, bool, *pricesrpc.AuthorizeRequestResponse, error) {

	keeper, ok := s.store.(BundleKeeper)
	if !ok || !keeper.KeepsUsedBundles() {
		log.Warnf("Token %s paid %d sats but has no bundle, and the "+
			"store does not keep used bundles, so none is booked",
			req.TokenId, req.PaidSats)

		return Bundle{}, false, nil, nil
	}

	// The buyer has paid, so a model that cannot be read or priced is an
	// error rather than a denial: a denial would mint a new challenge
	// for a payment that is already made.
	requested, determinate := modelFromRequestText(req.HttpRequestText)
	if !determinate {
		return Bundle{}, false, nil, status.Error(
			codes.InvalidArgument,
			"unable to determine the request model",
		)
	}

	model, rates, err := s.rates.ResolveModel(requested)
	if err != nil {
		return Bundle{}, false, nil, resolveModelError(requested, err)
	}

	bundleTokens := s.rates.BundleTokens(model)
	quote := bundleQuoteSats(bundleTokens, rates)
	if !paidCoversQuote(req.PaidSats, quote) {
		return Bundle{}, false, s.denyAuthorization(
			req.TokenId, model,
			fmt.Sprintf("paid amount of %d sats does not cover "+
				"a bundle of model %q at %d sats",
				req.PaidSats, model, quote),
		), nil
	}

	tokens := paidBundleTokens(req.PaidSats, rates, bundleTokens)
	if tokens <= 0 {
		return Bundle{}, false, nil, nil
	}

	created, err := s.store.Book(req.TokenId, model, tokens, req.PaidSats)
	if err != nil {
		return Bundle{}, false, nil, status.Errorf(codes.Internal,
			"unable to book bundle: %v", err)
	}

	if created {
		log.Infof("Booked bundle of %d tokens of model %s for %d "+
			"sats paid by token %s, which had no bundle", tokens,
			model, req.PaidSats, req.TokenId)
	}

	booked, known := s.store.Get(req.TokenId)

	return booked, known, nil, nil
}

// denyAuthorization builds a denial response quoting the price of a fresh
// bundle for the given model, so aperture can mint a new challenge without a
// round trip through GetPrice. When no rates resolve, the price is left at
// zero, which makes aperture fall back to a GetPrice call.
func (s *Server) denyAuthorization(tokenID, model,
	reason string) *pricesrpc.AuthorizeRequestResponse {

	var price int64
	if canonical, rates, err := s.rates.ResolveModel(model); err == nil {
		price = bundleQuoteSats(
			s.rates.BundleTokens(canonical), rates,
		)
	}

	log.Debugf("Denied request for token %s: %s", tokenID, reason)

	return &pricesrpc.AuthorizeRequestResponse{
		Allowed:   false,
		PriceSats: price,
		Reason:    reason,
	}
}

// requestEstimate returns the completion part of a request's estimate.
func (s *Server) requestEstimate(httpRequestText string) int64 {
	return s.completionEstimate(maxTokensFromRequestText(httpRequestText))
}

// completionEstimate returns max_tokens, or the configured default if unset.
func (s *Server) completionEstimate(maxTokens int64) int64 {
	if maxTokens > 0 {
		return maxTokens
	}

	return s.cfg.EstimatedTokens
}

// reservationEstimate returns the tokens to reserve for a request and the
// tokens to settle at if its response carries no usage object.
//
// The reservation is the body size as a prompt bound (the whole ceiling if the
// size is unknown) plus the completion estimate times n, clamped to [1,
// ceiling]. It is deliberately generous, since it gates admission. The settle
// estimate counts settleBytesPerToken body bytes per prompt token instead,
// clamped to [1, reservation], so a stream the client walks away from is
// debited a realistic figure rather than the admission bound. With the size
// unknown it equals the reservation.
func (s *Server) reservationEstimate(httpRequestText string,
	ceiling int64) (int64, int64) {

	if ceiling <= 0 {
		ceiling = s.cfg.BundleTokens
	}
	if ceiling <= 0 {
		ceiling = DefaultBundleTokens
	}

	bytesPerToken := s.cfg.PromptBytesPerToken
	if bytesPerToken <= 0 {
		bytesPerToken = DefaultPromptBytesPerToken
	}

	// An unknown size leaves both prompt parts at the ceiling: the bytes
	// past the forwarded prefix are unseen, and settling on the prefix
	// alone would let a large chunked body go for the price of 64 KiB.
	prompt, settlePrompt := ceiling, ceiling
	if size, known := requestBodySize(httpRequestText); known {
		prompt = ceilDiv(size, bytesPerToken)
		settlePrompt = ceilDiv(size, settleBytesPerToken)
	}

	// Each of n choices can generate up to the completion ceiling.
	// Compare by division so the product cannot overflow.
	maxTokens, choices := completionFromRequestText(httpRequestText)
	completion := min(max(s.completionEstimate(maxTokens), 0), ceiling)
	if choices > 1 {
		if completion > ceiling/choices {
			completion = ceiling
		} else {
			completion *= choices
		}
	}

	// Clamp each part before adding so the sum cannot overflow.
	reserve := max(min(min(prompt, ceiling)+completion, ceiling), 1)
	settle := max(min(min(settlePrompt, ceiling)+completion, reserve), 1)

	return reserve, settle
}

// ceilDiv returns n divided by d, rounded up, for a non-negative n and a
// positive d.
func ceilDiv(n, d int64) int64 {
	q := n / d
	if n%d != 0 {
		q++
	}

	return q
}

// settlesAtEstimate reports whether a successful report without usage settles
// at the settle estimate: an abandoned response, or a completed stream
// that left out include_usage. A complete JSON body (like a model listing), a
// stream ending in an error, and an empty response settle at zero.
func settlesAtEstimate(req *pricesrpc.ReportUsageRequest) bool {
	if len(req.ResponseTail) == 0 ||
		req.HttpStatus < 200 || req.HttpStatus >= 300 {

		return false
	}

	stream := isEventStream(req.ContentType)
	if stream && sseHasError(req.ResponseTail) {
		return false
	}

	return !req.Complete || stream
}

// ReportUsage extracts the final usage object from the captured response
// tail and debits the token's bundle by the number of consumed tokens. The
// informational satoshi amounts of the response are derived from the booked
// model's rates: the debit is rounded up and the remaining balance is
// rounded down, so rounding never favors the client.
func (s *Server) ReportUsage(_ context.Context,
	req *pricesrpc.ReportUsageRequest) (*pricesrpc.ReportUsageResponse,
	error) {

	if !req.Complete {
		log.Infof("Usage report for token %s covers an incomplete "+
			"response (path %s, status %d)", req.TokenId,
			req.Path, req.HttpStatus)
	}

	// The proxy strips the client's Accept-Encoding for metered requests so
	// the captured tail is always plaintext. A non-identity Content-Encoding
	// here means the observed tail is compressed bytes we cannot parse,
	// which would let usage go unbilled. This is not expected to happen and
	// is loudly alerted on rather than silently debiting nothing.
	if enc := req.ContentEncoding; enc != "" && enc != "identity" {
		log.Errorf("Usage report for token %s carries a non-identity "+
			"Content-Encoding %q (path %s): the captured tail may "+
			"be compressed and unparseable, usage could go "+
			"unbilled", req.TokenId, enc, req.Path)
	}

	counts, found := extractUsage(req.ContentType, req.ResponseTail)
	settleAtEstimate := !found && settlesAtEstimate(req)

	if !found && !settleAtEstimate {
		// Warn: either a call that serves no tokens, or an upstream
		// that never reports usage.
		if req.Complete && req.HttpStatus == http.StatusOK {
			log.Warnf("No usage object found in complete 200 "+
				"response for token %s (path %s), nothing "+
				"debited", req.TokenId, req.Path)
		} else {
			log.Debugf("No usage object found for token %s "+
				"(path %s, status %d, complete %v)",
				req.TokenId, req.Path, req.HttpStatus,
				req.Complete)
		}
	}

	// Resolve the reservation to release up front, since an abandoned
	// stream settles at exactly this estimate below. The store releases
	// only a reservation of exactly this size; every aperture release
	// echoes it, so the fallback is for other clients.
	release := req.ReservedEstimate
	if release <= 0 {
		release = s.cfg.EstimatedTokens
	}

	// A response without usage settles at the realistic estimate the
	// authorization computed, never more than the reservation. A report
	// predating the echo settles at the reservation.
	settle := release
	if req.SettleEstimate > 0 {
		settle = min(req.SettleEstimate, release)
	}

	// Resolve the booked model's rates up front, since the debit is
	// weighted by direction when the usage split is known. A bundle whose
	// model no longer resolves falls back to the raw token count.
	var rates *ModelConfig
	if booked, ok := s.store.Get(req.TokenId); ok {
		if _, r, err := s.rates.ResolveModel(booked.Model); err == nil {
			rates = r
		}
	}

	// The number of tokens to debit is the prompt/completion sum, or the
	// total count when the split is absent. A response without usage
	// settles at the settle estimate instead. The ledger record is built
	// alongside each decision, so it always explains the debit exactly.
	var (
		debitTokens int64
		record      UsageRecord
	)
	switch {
	case found && counts.hasSplit:
		debitTokens = counts.tokenCount()
		record.Source = UsageSplit
		record.PromptTokens = counts.promptTokens
		record.CachedTokens = counts.cachedTokens
		record.CompletionTokens = counts.completionTokens

	case found:
		debitTokens = counts.tokenCount()
		record.Source = UsageTotal
		record.TotalTokens = counts.totalTokens

	case settleAtEstimate:
		debitTokens = settle
		record.Source = UsageEstimate
		record.ReservedEstimate = release
		record.SettleEstimate = req.SettleEstimate

		// A completed stream is ordinary client behavior; only
		// warn for an abandoned one.
		logf := log.Warnf
		if req.Complete {
			logf = log.Infof
		}
		logf("%d response for token %s (path %s, complete %v) had "+
			"%d tail bytes but no usage object; settling at the "+
			"estimate of %d tokens", req.HttpStatus, req.TokenId,
			req.Path, req.Complete, len(req.ResponseTail), settle)

	default:
		record.Source = UsageNone
	}

	// The bundle was priced at the blended (input+output)/2 rate, but the
	// buyer chooses the prompt/completion mix, and an all-output workload
	// costs the seller the full output rate. When the split is known, the
	// debit is weighted by direction, charging a completion token as
	// outRate/blend bundle tokens (and a prompt token as inRate/blend), so
	// the msat value drawn from the bundle always matches the msat value
	// served. Cached prompt tokens contribute their configured discounted
	// rate. The division rounds up, never favoring the client.
	if found && counts.hasSplit && rates != nil {
		if debit, ok := weightedDebit(&counts, rates); ok {
			debitTokens = debit

			r := rates.rates()
			record.Weighted = true
			record.InputMsatPerThousandTokens = satInt64(r.input)
			record.OutputMsatPerThousandTokens = satInt64(r.output)
			record.CachedInputPermille = r.cachedPermille
		}
	}
	record.Tokens = debitTokens

	var (
		after Bundle
		ok    bool
		err   error
	)
	if ledger, isLedger := s.store.(UsageLedger); isLedger {
		after, ok, err = ledger.DebitUsage(req.TokenId, release, record)
	} else {
		after, ok, err = s.store.Debit(req.TokenId, debitTokens, release)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to debit "+
			"bundle: %v", err)
	}
	if !ok {
		log.Warnf("Usage report for unknown token %s (path %s), "+
			"nothing debited", req.TokenId, req.Path)

		return &pricesrpc.ReportUsageResponse{}, nil
	}

	if rates == nil {
		log.Warnf("No rates for booked model %s of token %s, "+
			"reporting zero amounts", after.Model, req.TokenId)

		return &pricesrpc.ReportUsageResponse{}, nil
	}

	// The debited amount is priced exactly per direction when the split
	// is known, and at the blended rate otherwise, which covers both a
	// splitless usage object and a response settled at the estimate.
	// Millisatoshis round up to satoshis.
	var debitedSats int64
	switch {
	case !found && !settleAtEstimate:

	case counts.hasSplit:
		debitedSats = usageCostSats(&counts, rates)

	default:
		debitedSats = blendedValueSats(debitTokens, rates, true)
	}

	// The remaining balance is valued at the blended rate and rounded
	// down.
	remainingSats := remainingValueSats(after.RemainingTokens, rates)

	if debitTokens > 0 {
		log.Infof("Debited %d tokens (%d sats) from token %s, %d "+
			"tokens (%d sats) remaining", debitTokens,
			debitedSats, req.TokenId, after.RemainingTokens,
			remainingSats)
	}

	return &pricesrpc.ReportUsageResponse{
		DebitedSats:   debitedSats,
		RemainingSats: remainingSats,
	}, nil
}

package pricer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"

	"github.com/lightninglabs/aperture/pricesrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// maxPricerBodyBytes is the maximum number of leading request body bytes
// serialized into the pricer RPCs. The pricer only needs the JSON head with
// the model field, so the body is capped rather than dumped in full. This
// keeps a large request off the pricer's hot path and clear of the gRPC
// message size limit, while the full body still reaches the backend.
const maxPricerBodyBytes = 64 * 1024

// Config holds all the config values required to initialise the GRPCPricer.
type Config struct {
	// Enabled indicates if the grpcPricer is to be used.
	Enabled bool `long:"enabled" description:"Set to true if a gRPC server is available to query for price data"`

	// GRPCAddress is the address that the pricer gRPC server is serving on.
	GRPCAddress string `long:"grpcaddress" description:"gRPC addr to use for price info for service resources"`

	// Insecure indicates if the connection to the gRPC server should use
	// TLS encryption or not.
	Insecure bool `long:"insecure" description:"Set to true if no TLS encryption is to be used"`

	// TLSCertPath is the path the the tls cert used by the price server.
	TLSCertPath string `long:"tlscertpath" description:"Path to the servers tls cert"`

	// Metered indicates that the pricer should also be consulted on every
	// authenticated request (AuthorizeRequest) and receive response usage
	// reports (ReportUsage), enabling draw-down of prepaid token balances.
	// A metered price server must implement the full pricesrpc.Prices
	// service, including ChallengeMinted, AuthorizeRequest and
	// ReportUsage.
	Metered bool `long:"metered" description:"Set to true to consult the pricer on every authenticated request and report response usage back to it"`

	// UsageTailBytes is the maximum number of trailing response body bytes
	// captured for usage reports. Defaults to 16384 if unset.
	UsageTailBytes int `long:"usagetailbytes" description:"Maximum number of trailing response body bytes captured for usage reports"`

	// OutputLimitField is the request body field that holds the output
	// limit on a chat completions path, which aperture sets to the limit
	// a session request was charged for. Backends differ: OpenAI's
	// reasoning models refuse max_tokens, and Ollama and older llama.cpp
	// builds read only max_tokens. Defaults to max_completion_tokens.
	OutputLimitField string `long:"outputlimitfield" description:"Request body field that limits the output on a chat completions path: max_completion_tokens (default) or max_tokens"`
}

// The request body fields that can hold the output limit on a chat
// completions path.
const (
	// OutputLimitMaxCompletionTokens is read by OpenAI, including its
	// reasoning models, vLLM and current llama.cpp.
	OutputLimitMaxCompletionTokens = "max_completion_tokens"

	// OutputLimitMaxTokens is read by vLLM, llama.cpp and Ollama, and
	// refused by OpenAI's reasoning models. Ollama and older llama.cpp
	// builds read only this one.
	OutputLimitMaxTokens = "max_tokens"
)

// DefaultUsageTailBytes is the default cap for the trailing response body
// bytes captured for usage reports.
const DefaultUsageTailBytes = 16384

// MaxUsageTailBytes is the upper bound accepted for UsageTailBytes, guarding
// against an unbounded per-request response capture.
const MaxUsageTailBytes = 1 << 20

// Validate checks the pricer configuration for consistency. It is safe to call
// on a disabled pricer, so a metered-but-disabled misconfiguration is caught.
func (c *Config) Validate() error {
	// Metering rides on top of the dynamic pricer, so requesting metering
	// without enabling the pricer would silently turn metering off.
	if c.Metered && !c.Enabled {
		return fmt.Errorf("dynamicprice.metered requires " +
			"dynamicprice.enabled")
	}

	if c.UsageTailBytes < 0 {
		return fmt.Errorf("dynamicprice.usagetailbytes must not be "+
			"negative, got %d", c.UsageTailBytes)
	}

	if c.UsageTailBytes > MaxUsageTailBytes {
		return fmt.Errorf("dynamicprice.usagetailbytes %d exceeds the "+
			"maximum of %d", c.UsageTailBytes, MaxUsageTailBytes)
	}

	switch c.OutputLimitField {
	case "", OutputLimitMaxCompletionTokens, OutputLimitMaxTokens:

	default:
		return fmt.Errorf("dynamicprice.outputlimitfield must be %s or "+
			"%s, got %q", OutputLimitMaxCompletionTokens,
			OutputLimitMaxTokens, c.OutputLimitField)
	}

	return nil
}

// GRPCPricer uses the pricesrpc PricesClient to query a backend server for
// the price of a service resource given the resource path. It implements the
// Pricer interface.
type GRPCPricer struct {
	rpcConn   *grpc.ClientConn
	rpcClient pricesrpc.PricesClient
}

// NewGRPCPricer initialises a Pricer backed by a gRPC backend server.
func NewGRPCPricer(cfg *Config) (*GRPCPricer, error) {
	var (
		c   GRPCPricer
		err error
		opt grpc.DialOption
	)

	if cfg.Insecure {
		opt = grpc.WithTransportCredentials(insecure.NewCredentials())
	} else {
		tlsCredentials, err := credentials.NewClientTLSFromFile(
			cfg.TLSCertPath, "",
		)
		if err != nil {
			return nil, fmt.Errorf(
				"unable to load TLS cert %s: %v",
				cfg.TLSCertPath, err,
			)
		}
		opt = grpc.WithTransportCredentials(tlsCredentials)
	}

	c.rpcConn, err = grpc.NewClient(cfg.GRPCAddress, opt)
	if err != nil {
		return nil, err
	}

	c.rpcClient = pricesrpc.NewPricesClient(c.rpcConn)

	return &c, nil
}

// SerializeRequest serializes a request into the text form the pricer RPCs
// carry, leaving the request itself forwardable. Session settlement needs the
// request back once the response has completed, and it must be captured in
// exactly the shape the pricer already parses, so the serializer is shared
// rather than reimplemented at the call site.
func SerializeRequest(r *http.Request) (string, error) {
	return dumpRequest(r)
}

// dumpRequest serializes the request's headers and a bounded prefix of its
// body, while leaving the request forwardable: only that prefix is buffered,
// and it is stitched back in front of the unread remainder so a later
// reverse-proxy pass still sees every byte. Only a prefix of the body is
// serialized because the pricer needs no more than the JSON head with the
// model field, and dumping a large body in full would put it on the pricer's
// hot path and risk the gRPC message size limit. Buffering only the prefix also
// keeps the memory a client can pin bounded by the cap rather than by the size
// of its upload.
func dumpRequest(r *http.Request) (string, error) {
	// Dump the request line and headers without the body.
	head, err := httputil.DumpRequest(r, false)
	if err != nil {
		return "", err
	}

	// With no body there is nothing more to serialize, but the head
	// already carries the trailing blank line.
	if r.Body == nil {
		return string(head), nil
	}

	// Read a bounded prefix of the body for the pricer and restore the
	// request body for the backend.
	prefix, err := readBodyPrefix(r, maxPricerBodyBytes)
	if err != nil {
		return "", err
	}

	return string(head) + string(prefix), nil
}

// readBodyPrefix reads up to max leading bytes of the request body and
// replaces the body with the prefix followed by the unread remainder, so the
// backend still receives every byte and the remainder streams without being
// buffered. The original body stays open and is closed when the replacement
// is. If the read fails the body is closed, since it can no longer be
// restored.
func readBodyPrefix(r *http.Request, max int) ([]byte, error) {
	body := r.Body

	prefix, err := io.ReadAll(io.LimitReader(body, int64(max)))
	if err != nil {
		_ = body.Close()
		return nil, err
	}

	r.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(prefix), body),
		Closer: body,
	}

	return prefix, nil
}

// GetPrice queries the server for the price of a resource path and returns the
// price. GetPrice is part of the Pricer interface.
func (c GRPCPricer) GetPrice(ctx context.Context,
	r *http.Request) (int64, error) {

	reqText, err := dumpRequest(r)
	if err != nil {
		return 0, err
	}

	resp, err := c.rpcClient.GetPrice(ctx, &pricesrpc.GetPriceRequest{
		Path:            r.URL.Path,
		HttpRequestText: reqText,
	})
	if err != nil {
		return 0, err
	}

	return resp.PriceSats, nil
}

// ChallengeMinted notifies the price server that a fresh challenge macaroon
// with the given token ID was minted at the given price. It is part of the
// MeteredPricer interface.
func (c GRPCPricer) ChallengeMinted(ctx context.Context, r *http.Request,
	tokenID string, serviceName string, priceSats int64) error {

	reqText, err := dumpRequest(r)
	if err != nil {
		return err
	}

	_, err = c.rpcClient.ChallengeMinted(
		ctx, &pricesrpc.ChallengeMintedRequest{
			Path:            r.URL.Path,
			HttpRequestText: reqText,
			TokenId:         tokenID,
			PriceSats:       priceSats,
			ServiceName:     serviceName,
		},
	)

	return err
}

// AuthorizeRequest asks the price server whether an authenticated request may
// proceed, based on the token's remaining balance. It is part of the
// MeteredPricer interface.
func (c GRPCPricer) AuthorizeRequest(ctx context.Context, r *http.Request,
	tokenID string, serviceName string) (*AuthorizeResult, error) {

	reqText, err := dumpRequest(r)
	if err != nil {
		return nil, err
	}

	resp, err := c.rpcClient.AuthorizeRequest(
		ctx, &pricesrpc.AuthorizeRequestRequest{
			Path:            r.URL.Path,
			HttpRequestText: reqText,
			TokenId:         tokenID,
			ServiceName:     serviceName,
		},
	)
	if err != nil {
		return nil, err
	}

	return &AuthorizeResult{
		Allowed:          resp.Allowed,
		PriceSats:        resp.PriceSats,
		Reason:           resp.Reason,
		ReservedEstimate: resp.ReservedEstimate,
		RetryLater:       resp.RetryLater,
		SettleEstimate:   resp.SettleEstimate,
	}, nil
}

// ReportUsage reports the outcome of a proxied request so the price server
// can debit the token's balance. It is part of the MeteredPricer interface.
func (c GRPCPricer) ReportUsage(ctx context.Context, usage *Usage) error {
	_, err := c.rpcClient.ReportUsage(ctx, &pricesrpc.ReportUsageRequest{
		TokenId:          usage.TokenID,
		Path:             usage.Path,
		ServiceName:      usage.ServiceName,
		HttpStatus:       int32(usage.HTTPStatus),
		ContentType:      usage.ContentType,
		ContentEncoding:  usage.ContentEncoding,
		Complete:         usage.Complete,
		ResponseTail:     usage.ResponseTail,
		ReservedEstimate: usage.ReservedEstimate,
		SettleEstimate:   usage.SettleEstimate,
	})

	return err
}

// QuoteSession asks the price server what one request drawn against a prepaid
// session should cost. It is part of the SessionPricer interface.
func (c GRPCPricer) QuoteSession(ctx context.Context, r *http.Request,
	sessionID string, serviceName string,
	fields *RequestFields) (*SessionQuote, error) {

	reqText, err := dumpRequest(r)
	if err != nil {
		return nil, err
	}

	resp, err := c.rpcClient.QuoteSession(
		ctx, &pricesrpc.QuoteSessionRequest{
			Path:            r.URL.Path,
			HttpRequestText: reqText,
			ServiceName:     serviceName,
			SessionId:       sessionID,
			RequestFields:   fields.toRPC(),
		},
	)
	if err != nil {
		return nil, err
	}

	return &SessionQuote{
		UnitPriceSats: resp.UnitPriceSats,
		DepositSats:   resp.DepositSats,
		MaxTokens:     resp.MaxTokens,
	}, nil
}

// SettleSession asks the price server what a completed response actually cost,
// so aperture can reconcile it against the amount it already deducted from
// the session balance. It is part of the SessionPricer interface.
func (c GRPCPricer) SettleSession(ctx context.Context,
	usage *SessionUsage) (int64, error) {

	resp, err := c.rpcClient.SettleSession(
		ctx, &pricesrpc.SettleSessionRequest{
			SessionId:       usage.SessionID,
			Path:            usage.Path,
			ServiceName:     usage.ServiceName,
			HttpStatus:      int32(usage.HTTPStatus),
			ContentType:     usage.ContentType,
			ContentEncoding: usage.ContentEncoding,
			Complete:        usage.Complete,
			ResponseTail:    usage.ResponseTail,
			EstimateSats:    usage.EstimateSats,
			HttpRequestText: usage.RequestText,
			RequestFields:   usage.Fields.toRPC(),
		},
	)
	if err != nil {
		return 0, err
	}

	return resp.CostSats, nil
}

// Close closes the gRPC connection. It is part of the Pricer interface.
func (c GRPCPricer) Close() error {
	return c.rpcConn.Close()
}

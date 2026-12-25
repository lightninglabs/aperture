package auth

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	// nanoNodeTimeout bounds one call to the Nano node, connection
	// included.
	nanoNodeTimeout = 5 * time.Second

	// nanoNodeMaxResponse bounds how much of a node's answer is read. A
	// block_info answer is well under a kilobyte.
	nanoNodeMaxResponse = 64 * 1024

	// nanoRPCTrue is how the node RPC spells a true flag, both in
	// requests (json_block) and in answers (confirmed).
	nanoRPCTrue = "true"
)

// errNanoNodeAddress is returned when the node URL, or the address it
// resolves to, is one the operator has not allowed.
var errNanoNodeAddress = errors.New("nano node address not allowed")

// cgnatPrefix is the shared address space of RFC 6598, which is not routable
// on the internet even though net.IP does not call it private.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// NanoBlock is the part of a node's block_info answer that the Nano charge
// verification reads.
type NanoBlock struct {
	// Amount is the amount the block moved, in raw, as a decimal string.
	Amount string `json:"amount"`

	// Confirmed is "true" once the block is cemented.
	Confirmed string `json:"confirmed"`

	// Subtype is "send" for a send block.
	Subtype string `json:"subtype"`

	// Contents is the block itself.
	Contents struct {
		// Type is "state" for every block the network still produces.
		Type string `json:"type"`

		// LinkAsAccount is, for a send, the account it pays.
		LinkAsAccount string `json:"link_as_account"`
	} `json:"contents"`
}

// NanoBlockLooker looks up a block by its hash.
type NanoBlockLooker interface {
	// BlockInfo returns the block with the given hash.
	BlockInfo(ctx context.Context, hash [32]byte) (*NanoBlock, error)
}

// NanoNodeClient is a read-only client of a Nano node's JSON RPC. It only
// ever calls block_info, holds no keys and cannot send funds.
type NanoNodeClient struct {
	url    string
	client *http.Client
}

var _ NanoBlockLooker = (*NanoNodeClient)(nil)

// NewNanoNodeClient returns a client for the node at rawURL.
//
// Unless allowPrivate is set, the node must be reached over https at a public
// address: loopback, private, link-local and other non-public addresses are
// refused, both as written in the URL and as resolved when connecting, so a
// name that later resolves inward cannot be used to reach internal services.
// A local node is the common case for an operator running their own, and
// that is what allowPrivate is for; it also permits plain http. Redirects
// are never followed, and the client connects directly rather than through
// any proxy named in the environment, so the address checked is the one
// connected to.
func NewNanoNodeClient(rawURL string, allowPrivate bool) (*NanoNodeClient,
	error) {

	if err := ValidateNanoNodeURL(rawURL, allowPrivate); err != nil {
		return nil, err
	}

	dialer := &net.Dialer{Timeout: nanoNodeTimeout}
	if !allowPrivate {
		dialer.Control = refuseNonPublicDial
	}

	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: nanoNodeTimeout,
		MaxIdleConns:        4,
		IdleConnTimeout:     time.Minute,
	}

	return &NanoNodeClient{
		url: rawURL,
		client: &http.Client{
			Transport:     transport,
			Timeout:       nanoNodeTimeout,
			CheckRedirect: refuseRedirect,
		},
	}, nil
}

// refuseRedirect stops the client at a redirect, whose answer is then treated
// as a failed call.
func refuseRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// ValidateNanoNodeURL checks a node URL against the rules NewNanoNodeClient
// applies before connecting.
func ValidateNanoNodeURL(rawURL string, allowPrivate bool) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("nano node URL: %w", err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("nano node URL %q has no host", rawURL)
	}

	switch u.Scheme {
	case "https":

	case "http":
		if !allowPrivate {
			return fmt.Errorf("%w: plain http needs the private "+
				"node opt-in", errNanoNodeAddress)
		}

	default:
		return fmt.Errorf("nano node URL scheme %q is not http(s)",
			u.Scheme)
	}

	if allowPrivate {
		return nil
	}

	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return fmt.Errorf("%w: %s", errNanoNodeAddress, host)
	}
	if addr, err := netip.ParseAddr(host); err == nil &&
		!isPublicAddr(addr) {

		return fmt.Errorf("%w: %s", errNanoNodeAddress, host)
	}

	return nil
}

// refuseNonPublicDial refuses a connection to an address that is not public.
// It runs after name resolution, on the address actually dialed.
func refuseNonPublicDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	if !isPublicAddr(addr) {
		return fmt.Errorf("%w: %s", errNanoNodeAddress, addr)
	}

	return nil
}

// isPublicAddr reports whether addr is a globally routable unicast address.
func isPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()

	return addr.IsGlobalUnicast() && !addr.IsPrivate() &&
		!cgnatPrefix.Contains(addr)
}

// BlockInfo calls block_info for the given hash.
func (c *NanoNodeClient) BlockInfo(ctx context.Context,
	hash [32]byte) (*NanoBlock, error) {

	body, err := json.Marshal(map[string]string{
		"action":     "block_info",
		"json_block": nanoRPCTrue,
		"hash":       strings.ToUpper(hex.EncodeToString(hash[:])),
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, c.url, bytes.NewReader(body),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("nano node: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nano node answered %s", resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, nanoNodeMaxResponse))
	if err != nil {
		return nil, fmt.Errorf("nano node: %w", err)
	}

	// A node reports a failed call, an unknown block among them, as a 200
	// with an error field.
	var rpcErr struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &rpcErr); err != nil {
		return nil, fmt.Errorf("nano node: %w", err)
	}
	if rpcErr.Error != "" {
		return nil, fmt.Errorf("nano node: %s", rpcErr.Error)
	}

	var block NanoBlock
	if err := json.Unmarshal(data, &block); err != nil {
		return nil, fmt.Errorf("nano node: %w", err)
	}

	return &block, nil
}

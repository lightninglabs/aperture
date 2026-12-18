package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"encoding/json"

	"github.com/lightninglabs/aperture/auth"
	"github.com/lightninglabs/aperture/l402"
	"github.com/lightninglabs/aperture/mpp"
	"github.com/lightninglabs/aperture/pricer"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
	"gopkg.in/macaroon.v2"
)

// testRemoteAddr is the client address of requests that tests send to the
// proxy directly.
const testRemoteAddr = "192.0.2.1:1234"

// newTestMacaroon mints a macaroon with a valid L402 identifier and returns
// it together with the hex-encoded token ID.
func newTestMacaroon(t *testing.T) (*macaroon.Macaroon, string) {
	t.Helper()

	var id l402.Identifier
	_, err := rand.Read(id.TokenID[:])
	require.NoError(t, err)
	_, err = rand.Read(id.PaymentHash[:])
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, l402.EncodeIdentifier(&buf, &id))

	mac, err := macaroon.New(
		[]byte("rootkey"), buf.Bytes(), "loc", macaroon.LatestVersion,
	)
	require.NoError(t, err)

	return mac, id.TokenID.String()
}

// authHeaderForMacaroon builds the L402 Authorization header value for the
// given macaroon.
func authHeaderForMacaroon(t *testing.T, mac *macaroon.Macaroon) string {
	t.Helper()

	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)

	preimage := strings.Repeat("00", 32)

	return fmt.Sprintf(
		"L402 %s:%s", base64.StdEncoding.EncodeToString(macBytes),
		preimage,
	)
}

// fakeMeteredPricer is a MeteredPricer capturing the calls made by the proxy.
type fakeMeteredPricer struct {
	price int64

	authorizeResult *pricer.AuthorizeResult
	authorizeErr    error

	mintedTokens chan string
	usageReports chan *pricer.Usage
}

func newFakeMeteredPricer() *fakeMeteredPricer {
	return &fakeMeteredPricer{
		price:        42,
		mintedTokens: make(chan string, 1),
		usageReports: make(chan *pricer.Usage, 1),
	}
}

func (f *fakeMeteredPricer) GetPrice(_ context.Context,
	_ *http.Request) (int64, error) {

	return f.price, nil
}

func (f *fakeMeteredPricer) ChallengeMinted(_ context.Context,
	_ *http.Request, tokenID string, _ string, _ int64) error {

	f.mintedTokens <- tokenID

	return nil
}

func (f *fakeMeteredPricer) AuthorizeRequest(_ context.Context,
	_ *http.Request, _ string, _ string) (*pricer.AuthorizeResult, error) {

	return f.authorizeResult, f.authorizeErr
}

func (f *fakeMeteredPricer) ReportUsage(_ context.Context,
	usage *pricer.Usage) error {

	f.usageReports <- usage

	return nil
}

func (f *fakeMeteredPricer) Close() error {
	return nil
}

// fakeChallengeAuth is an authenticator whose challenge headers embed a real
// L402 identifier macaroon, so the metering code can extract a token ID.
type fakeChallengeAuth struct {
	t   *testing.T
	mac *macaroon.Macaroon
}

func (a *fakeChallengeAuth) Accept(_ *http.Header, _ string) bool {
	return false
}

func (a *fakeChallengeAuth) FreshChallengeHeader(_ context.Context,
	_ string, _ int64) (http.Header, error) {

	macBytes, err := a.mac.MarshalBinary()
	require.NoError(a.t, err)

	header := http.Header{}
	header.Set("WWW-Authenticate", fmt.Sprintf(
		"L402 macaroon=\"%s\", invoice=\"lnbcrt1invoice\"",
		base64.StdEncoding.EncodeToString(macBytes),
	))

	return header, nil
}

// newMeteredService builds a service whose pricer is the given fake and that
// has metering enabled.
func newMeteredService(fake *fakeMeteredPricer) *Service {
	svc := &Service{
		Name: "inference",
	}
	svc.DynamicPrice.Enabled = true
	svc.DynamicPrice.Metered = true
	svc.pricer = fake

	return svc
}

// TestTailBuffer tests that the tail buffer keeps exactly the trailing bytes.
func TestTailBuffer(t *testing.T) {
	t.Parallel()

	buf := newTailBuffer(8)

	// Small writes accumulate until the cap.
	buf.Write([]byte("abc"))
	buf.Write([]byte("def"))
	require.Equal(t, []byte("abcdef"), buf.Bytes())

	// Exceeding the cap drops the oldest bytes.
	buf.Write([]byte("ghi"))
	require.Equal(t, []byte("bcdefghi"), buf.Bytes())

	// A write bigger than the cap keeps only its tail.
	buf.Write([]byte("0123456789ABCDEF"))
	require.Equal(t, []byte("89ABCDEF"), buf.Bytes())
}

// TestUsageObservingBody tests that usage is reported exactly once, with the
// captured tail and the correct completion flag.
func TestUsageObservingBody(t *testing.T) {
	t.Parallel()

	newBody := func(fake *fakeMeteredPricer, content string,
		framed bool) *usageObservingBody {

		return &usageObservingBody{
			inner: io.NopCloser(strings.NewReader(content)),
			info: &meteringInfo{
				pricer: fake,
			},
			tail:   newTailBuffer(8),
			framed: framed,
			usage: pricer.Usage{
				TokenID:    "token",
				HTTPStatus: 200,
			},
			schedule: reportSchedule{
				maxAttempts:    1,
				initialBackoff: time.Millisecond,
			},
		}
	}

	waitReport := func(fake *fakeMeteredPricer) *pricer.Usage {
		select {
		case usage := <-fake.usageReports:
			return usage
		case <-time.After(5 * time.Second):
			t.Fatal("no usage report received")
			return nil
		}
	}

	// Reading the body to EOF reports complete usage with the tail.
	fake := newFakeMeteredPricer()
	body := newBody(fake, "hello streaming world", true)
	_, err := io.Copy(io.Discard, body)
	require.NoError(t, err)

	usage := waitReport(fake)
	require.True(t, usage.Complete)
	require.Equal(t, []byte("ng world"), usage.ResponseTail)

	// Closing after EOF must not produce a second report.
	require.NoError(t, body.Close())
	select {
	case <-fake.usageReports:
		t.Fatal("duplicate usage report")
	case <-time.After(50 * time.Millisecond):
	}

	// Closing before EOF reports truncated usage.
	fake = newFakeMeteredPricer()
	body = newBody(fake, "hello streaming world", true)

	firstBytes := make([]byte, 5)
	_, err = body.Read(firstBytes)
	require.NoError(t, err)
	require.NoError(t, body.Close())

	usage = waitReport(fake)
	require.False(t, usage.Complete)
	require.Equal(t, []byte("hello"), usage.ResponseTail)

	// A body with no framing may end early with a clean EOF, so reading
	// it to EOF reports it incomplete.
	fake = newFakeMeteredPricer()
	body = newBody(fake, "hello streaming world", false)
	_, err = io.Copy(io.Discard, body)
	require.NoError(t, err)

	usage = waitReport(fake)
	require.False(t, usage.Complete)
	require.Equal(t, []byte("ng world"), usage.ResponseTail)
}

// TestChallengeHeaderTokenID tests that the token ID embedded in a fresh
// challenge header round-trips through the parser.
func TestChallengeHeaderTokenID(t *testing.T) {
	t.Parallel()

	mac, wantTokenID := newTestMacaroon(t)

	auth := &fakeChallengeAuth{t: t, mac: mac}
	header, err := auth.FreshChallengeHeader(
		context.Background(), "inference", 42,
	)
	require.NoError(t, err)

	tokenID, err := l402TokenIDFromChallengeHeader(header)
	require.NoError(t, err)
	require.Equal(t, wantTokenID, tokenID)

	// A header without a macaroon must error.
	_, err = l402TokenIDFromChallengeHeader(http.Header{})
	require.Error(t, err)
}

// TestCheckMeteredAccess tests the per-request authorization decision paths.
func TestCheckMeteredAccess(t *testing.T) {
	t.Parallel()

	mac, tokenID := newTestMacaroon(t)
	challengeMac, challengeTokenID := newTestMacaroon(t)

	newRequest := func() *http.Request {
		r := httptest.NewRequest(
			"POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm"}`),
		)
		r.Header.Set("Authorization", authHeaderForMacaroon(t, mac))

		return r
	}

	t.Run("allowed request is annotated", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
		svc := newMeteredService(fake)
		p := &Proxy{}

		w := httptest.NewRecorder()
		r, proceed := p.checkMeteredAccess(
			w, newRequest(), svc, "inference",
		)

		require.True(t, proceed)

		info, ok := r.Context().Value(
			meteringContextKey{},
		).(*meteringInfo)
		require.True(t, ok)
		require.Equal(t, tokenID, info.tokenID)
		require.Equal(t, "inference", info.serviceName)
		require.Equal(
			t, pricer.DefaultUsageTailBytes, info.tailBytes,
		)
	})

	t.Run("exhausted token gets fresh 402", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{
			Allowed:   false,
			PriceSats: 1337,
			Reason:    "balance exhausted",
		}
		svc := newMeteredService(fake)
		p := &Proxy{
			authenticator: &fakeChallengeAuth{
				t: t, mac: challengeMac,
			},
		}

		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(
			w, newRequest(), svc, "inference",
		)

		require.False(t, proceed)
		require.Equal(t, http.StatusPaymentRequired, w.Code)
		require.Contains(
			t, w.Header().Get("WWW-Authenticate"), "macaroon=",
		)

		// The pricer must have been told about the fresh challenge.
		select {
		case minted := <-fake.mintedTokens:
			require.Equal(t, challengeTokenID, minted)
		case <-time.After(time.Second):
			t.Fatal("pricer not notified of minted challenge")
		}
	})

	t.Run("busy token is told to retry, not to pay", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{
			Allowed:    false,
			PriceSats:  1337,
			Reason:     "balance held by in-flight requests",
			RetryLater: true,
		}
		svc := newMeteredService(fake)
		p := &Proxy{
			authenticator: &fakeChallengeAuth{
				t: t, mac: challengeMac,
			},
		}

		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(
			w, newRequest(), svc, "inference",
		)

		require.False(t, proceed)
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		require.Equal(t, "5", w.Header().Get("Retry-After"))
		require.Empty(t, w.Header().Get("WWW-Authenticate"))
		require.Contains(t, w.Body.String(), "reserved by requests")

		// Browsers must be able to read the 429 and Retry-After.
		require.Equal(
			t, "*", w.Header().Get("Access-Control-Allow-Origin"),
		)
		require.Contains(
			t, w.Header().Get("Access-Control-Expose-Headers"),
			"Retry-After",
		)

		// No challenge may be minted for a funded bundle.
		select {
		case minted := <-fake.mintedTokens:
			t.Fatalf("unexpected challenge minted: %s", minted)
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("pricer error fails closed", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeErr = fmt.Errorf("pricer down")
		svc := newMeteredService(fake)
		p := &Proxy{}

		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(
			w, newRequest(), svc, "inference",
		)

		require.False(t, proceed)
		require.Equal(t, http.StatusInternalServerError, w.Code)
	})

	t.Run("non-metered service passes through", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		svc := newMeteredService(fake)
		svc.DynamicPrice.Metered = false
		p := &Proxy{}

		w := httptest.NewRecorder()
		r, proceed := p.checkMeteredAccess(
			w, newRequest(), svc, "inference",
		)

		require.True(t, proceed)
		require.Nil(t, r.Context().Value(meteringContextKey{}))
	})

	t.Run("non-L402 auth skips metering", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{Allowed: false}
		svc := newMeteredService(fake)
		p := &Proxy{}

		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header.Set("Payment", "some-mpp-credential")

		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.True(t, proceed)
	})
}

// TestCheckMeteredAccessStripsAcceptEncoding tests that a metered request has
// its Accept-Encoding header removed, so the upstream response is observed as
// plaintext rather than a gzip body the usage tail cannot be parsed from. A
// gzip body would carry no parseable usage object, so the bundle would never
// be debited: unlimited free inference.
func TestCheckMeteredAccessStripsAcceptEncoding(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	fake := newFakeMeteredPricer()
	fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
	svc := newMeteredService(fake)
	p := &Proxy{}

	r := httptest.NewRequest(
		"POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm"}`),
	)
	r.Header.Set("Authorization", authHeaderForMacaroon(t, mac))
	r.Header.Set("Accept-Encoding", "gzip")

	w := httptest.NewRecorder()
	r, proceed := p.checkMeteredAccess(w, r, svc, "inference")
	require.True(t, proceed)

	// The client's Accept-Encoding must be gone, so Go's transport adds its
	// own and transparently decompresses, yielding a plaintext tail.
	require.Empty(t, r.Header.Get("Accept-Encoding"))

	// The request must still be annotated for metering.
	_, ok := r.Context().Value(meteringContextKey{}).(*meteringInfo)
	require.True(t, ok)
}

// TestCheckMeteredAccessMalformedL402 tests that a request carrying an
// L402-scheme Authorization header that fails to parse is rejected with an
// internal error on a metered service, rather than silently passing through as
// free unmetered access.
func TestCheckMeteredAccessMalformedL402(t *testing.T) {
	t.Parallel()

	fake := newFakeMeteredPricer()
	fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
	svc := newMeteredService(fake)
	p := &Proxy{}

	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "L402 not-a-valid-token")

	w := httptest.NewRecorder()
	_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

	require.False(t, proceed)
	require.Equal(t, http.StatusInternalServerError, w.Code)

	// A request with no L402 scheme at all still passes through untouched.
	r = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("Payment", "some-mpp-credential")

	w = httptest.NewRecorder()
	_, proceed = p.checkMeteredAccess(w, r, svc, "inference")
	require.True(t, proceed)
}

// TestReportUsageWithRetry tests that a usage report is retried after a
// transient failure and eventually succeeds, so a momentary pricer blip does
// not silently drop a debit.
func TestReportUsageWithRetry(t *testing.T) {
	t.Parallel()

	// Use a fast schedule so the test does not sleep for seconds. Passing
	// it as a parameter, rather than mutating the package-level default,
	// keeps this test isolated from any report goroutine spawned by
	// another test that outlives its own test function.
	schedule := reportSchedule{
		maxAttempts:    4,
		initialBackoff: time.Millisecond,
	}

	// The pricer fails the first two attempts and succeeds on the third.
	fake := &flakyPricer{failFor: 2}

	usage := &pricer.Usage{TokenID: "token"}
	reportUsageWithRetry(fake, usage, schedule)

	require.Equal(t, 3, fake.calls)
}

// flakyPricer is a MeteredPricer whose ReportUsage fails a fixed number of
// times before succeeding, recording how many times it was called.
type flakyPricer struct {
	failFor int
	calls   int
}

func (f *flakyPricer) GetPrice(context.Context, *http.Request) (int64, error) {
	return 0, nil
}

func (f *flakyPricer) ChallengeMinted(context.Context, *http.Request, string,
	string, int64) error {

	return nil
}

func (f *flakyPricer) AuthorizeRequest(context.Context, *http.Request, string,
	string) (*pricer.AuthorizeResult, error) {

	return &pricer.AuthorizeResult{Allowed: true}, nil
}

func (f *flakyPricer) ReportUsage(_ context.Context, _ *pricer.Usage) error {
	f.calls++
	if f.calls <= f.failFor {
		return fmt.Errorf("transient failure %d", f.calls)
	}

	return nil
}

func (f *flakyPricer) Close() error {
	return nil
}

// TestCheckMeteredAccessBodyIntact tests that the request body survives the
// authorization round-trip and is still forwardable afterwards.
func TestCheckMeteredAccessBodyIntact(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	fake := newFakeMeteredPricer()
	fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
	svc := newMeteredService(fake)
	p := &Proxy{}

	bodyJSON := `{"model":"glm-4.7","messages":[{"role":"user"}]}`
	r := httptest.NewRequest(
		"POST", "/v1/chat/completions", strings.NewReader(bodyJSON),
	)
	r.Header.Set("Authorization", authHeaderForMacaroon(t, mac))

	w := httptest.NewRecorder()
	r, proceed := p.checkMeteredAccess(w, r, svc, "inference")
	require.True(t, proceed)

	gotBody, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	require.Equal(t, bodyJSON, string(gotBody))
}

// countingMeteredPricer counts the AuthorizeRequest calls it answers.
type countingMeteredPricer struct {
	*fakeMeteredPricer

	authorized atomic.Int32
}

func (c *countingMeteredPricer) AuthorizeRequest(ctx context.Context,
	r *http.Request, tokenID, serviceName string) (*pricer.AuthorizeResult,
	error) {

	c.authorized.Add(1)

	return c.fakeMeteredPricer.AuthorizeRequest(
		ctx, r, tokenID, serviceName,
	)
}

// TestCheckMeteredAccessRefusesLargeBody checks that a metered request whose
// body is over the cap is refused before the pricer or the backend sees it,
// whether or not it declares its length, and that one at the cap is served.
func TestCheckMeteredAccessRefusesLargeBody(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	tests := []struct {
		name    string
		size    int
		chunked bool
		code    int
	}{{
		name: "at the cap",
		size: maxStreamUsageBodyBytes,
		code: http.StatusOK,
	}, {
		name:    "at the cap, chunked",
		size:    maxStreamUsageBodyBytes,
		chunked: true,
		code:    http.StatusOK,
	}, {
		name: "past the cap",
		size: maxStreamUsageBodyBytes + 1,
		code: http.StatusRequestEntityTooLarge,
	}, {
		name:    "past the cap, chunked",
		size:    maxStreamUsageBodyBytes + 1,
		chunked: true,
		code:    http.StatusRequestEntityTooLarge,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMeteredPricer()
			fake.authorizeResult = &pricer.AuthorizeResult{
				Allowed: true,
			}
			counting := &countingMeteredPricer{
				fakeMeteredPricer: fake,
			}
			svc := newMeteredService(fake)
			svc.pricer = counting

			body := paddedBody(tc.size)
			r := httptest.NewRequest(
				http.MethodPost, "/v1/chat/completions",
				strings.NewReader(body),
			)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(
				"Authorization", authHeaderForMacaroon(t, mac),
			)
			if tc.chunked {
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
			}

			w := httptest.NewRecorder()
			r, proceed := (&Proxy{}).checkMeteredAccess(
				w, r, svc, "inference",
			)
			if tc.code != http.StatusOK {
				require.False(t, proceed)
				require.Equal(t, tc.code, w.Code)
				require.Zero(t, counting.authorized.Load())

				// A browser client can read the refusal.
				require.NotEmpty(t, w.Header().Get(
					"Access-Control-Allow-Origin",
				))

				return
			}

			require.True(t, proceed)
			require.EqualValues(t, 1, counting.authorized.Load())

			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(got))
		})
	}
}

// TestCheckMeteredAccessRefusesAmbiguousBody checks that a JSON body a backend
// could read differently from the pricer is refused before the pricer is
// asked, including when the second key sits past the prefix the pricer sees.
func TestCheckMeteredAccessRefusesAmbiguousBody(t *testing.T) {
	t.Parallel()

	mac, _ := newTestMacaroon(t)

	// A prompt longer than the prefix the pricer is sent.
	pad := strings.Repeat("a", 128*1024)

	// encoded is a body that is only refused with a Content-Encoding
	// header: it is plain JSON, and nothing here would have checked it.
	const encoded = `{"model":"cheap","messages":[]}`

	refused := map[string]string{
		"content encoding": encoded,
		"case variant of the model": `{"model":"expensive",` +
			`"Model":"cheap","messages":[]}`,
		"case variant alone": `{"MODEL":"cheap","messages":[]}`,
		"case variant of max_tokens": `{"model":"m","Max_Tokens":1,` +
			`"messages":[]}`,
		"case variants of n":   `{"model":"m","N":1,"n":8}`,
		"unicode case variant": "{\"top_k\":1,\"top_\u212a\":2}",
		"repeat past the prefix": `{"model":"cheap","messages":` +
			`[{"role":"user","content":"` + pad + `"}],` +
			`"model":"expensive"}`,
		"invalid JSON past the prefix": `{"model":"cheap","messages":` +
			`[{"role":"user","content":"` + pad + `"}],"x":NaN,` +
			`"model":"expensive"}`,
		"leading whitespace": " \n" + `{"model":"a","Model":"b"}`,
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMeteredPricer()
			fake.authorizeResult = &pricer.AuthorizeResult{
				Allowed: true,
			}
			counting := &countingMeteredPricer{
				fakeMeteredPricer: fake,
			}
			svc := newMeteredService(fake)
			svc.pricer = counting

			r := httptest.NewRequest(
				http.MethodPost, "/v1/chat/completions",
				strings.NewReader(body),
			)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(
				"Authorization", authHeaderForMacaroon(t, mac),
			)
			if body == encoded {
				r.Header.Set("Content-Encoding", " GZip")
			}

			w := httptest.NewRecorder()
			_, proceed := (&Proxy{}).checkMeteredAccess(
				w, r, svc, "inference",
			)
			require.False(t, proceed)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Zero(t, counting.authorized.Load())

			// A browser client can read the refusal.
			require.NotEmpty(t, w.Header().Get(
				"Access-Control-Allow-Origin",
			))
		})
	}

	// A body that is not a JSON object is left to the pricer.
	allowed := map[string]string{
		"exact keys": `{"model":"m","max_tokens":5,"n":2,` +
			`"messages":[]}`,
		"multipart": "--b\r\nContent-Disposition: form-data; " +
			"name=\"model\"\r\n\r\nm\r\n--b--\r\n",
	}
	for name, body := range allowed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := newFakeMeteredPricer()
			fake.authorizeResult = &pricer.AuthorizeResult{
				Allowed: true,
			}
			svc := newMeteredService(fake)

			r := httptest.NewRequest(
				http.MethodPost, "/v1/chat/completions",
				strings.NewReader(body),
			)
			r.Header.Set(
				"Authorization", authHeaderForMacaroon(t, mac),
			)

			w := httptest.NewRecorder()
			r, proceed := (&Proxy{}).checkMeteredAccess(
				w, r, svc, "inference",
			)
			require.True(t, proceed)

			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(got))
		})
	}
}

// TestAttachUsageObserver tests that only annotated requests get their
// response bodies wrapped.
func TestAttachUsageObserver(t *testing.T) {
	t.Parallel()

	fake := newFakeMeteredPricer()

	// A response without metering info is left untouched.
	plain := &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader("data")),
		Request:    httptest.NewRequest("POST", "/v1/x", nil),
		Header:     http.Header{},
	}
	attachUsageObserver(plain)
	_, isWrapped := plain.Body.(*usageObservingBody)
	require.False(t, isWrapped)

	// A response for an annotated request is wrapped and reports usage.
	info := &meteringInfo{
		tokenID:     "token",
		serviceName: "inference",
		path:        "/v1/x",
		pricer:      fake,
		tailBytes:   64,
	}
	req := httptest.NewRequest("POST", "/v1/x", nil)
	req = req.WithContext(context.WithValue(
		req.Context(), meteringContextKey{}, info,
	))

	header := http.Header{}
	header.Set("Content-Type", "text/event-stream")
	res := &http.Response{
		StatusCode: 200,
		Body: io.NopCloser(
			strings.NewReader(`data: {"usage":{"total":9}}`),
		),
		Request: req,
		Header:  header,
	}
	attachUsageObserver(res)

	_, isWrapped = res.Body.(*usageObservingBody)
	require.True(t, isWrapped)

	_, err := io.Copy(io.Discard, res.Body)
	require.NoError(t, err)

	select {
	case usage := <-fake.usageReports:
		require.True(t, usage.Complete)
		require.Equal(t, "token", usage.TokenID)
		require.Equal(t, "text/event-stream", usage.ContentType)
		require.Equal(t, 200, usage.HTTPStatus)
		require.Contains(
			t, string(usage.ResponseTail), `"usage":{"total":9}`,
		)
	case <-time.After(5 * time.Second):
		t.Fatal("no usage report received")
	}
}

// TestReleaseReservationOnAbandonedRequest checks that a metered request the
// backend never served still returns the estimate reserved at authorization
// time. The reservation is only released by a usage report, and the pricer
// holds no timer, so a leak here silently shrinks the buyer's usable balance
// until an unspent bundle reads as exhausted.
func TestReleaseReservationOnAbandonedRequest(t *testing.T) {
	t.Parallel()

	fake := &fakeMeteredPricer{
		usageReports: make(chan *pricer.Usage, 1),
	}
	info := &meteringInfo{
		tokenID:          "token",
		serviceName:      "inference",
		path:             "/v1/x",
		pricer:           fake,
		tailBytes:        64,
		reservedEstimate: 4096,
	}

	releaseReservation(info, http.StatusBadGateway)

	select {
	case usage := <-fake.usageReports:
		// The echoed reservation is what lets the pricer release the
		// exact amount it took, and an incomplete report with no body
		// debits nothing, which is right for a request never served.
		require.Equal(t, int64(4096), usage.ReservedEstimate)
		require.Equal(t, "token", usage.TokenID)
		require.False(t, usage.Complete)
		require.Empty(t, usage.ResponseTail)

	case <-time.After(5 * time.Second):
		t.Fatal("no usage report; the reservation leaked")
	}
}

// TestReleaseReservationSkipsUnreservedRequests checks that a request which
// reserved nothing produces no report, so an unmetered path cannot spam the
// pricer.
func TestReleaseReservationSkipsUnreservedRequests(t *testing.T) {
	t.Parallel()

	fake := &fakeMeteredPricer{
		usageReports: make(chan *pricer.Usage, 1),
	}
	info := &meteringInfo{
		tokenID: "token",
		pricer:  fake,
	}

	releaseReservation(info, http.StatusBadGateway)

	select {
	case usage := <-fake.usageReports:
		t.Fatalf("unexpected usage report: %+v", usage)

	case <-time.After(100 * time.Millisecond):
	}
}

// TestAttachUsageObserverReleasesOnProtocolUpgrade checks that a switch of
// protocols, which has no body copy for the observer to ride on, still hands
// the reservation back.
func TestAttachUsageObserverReleasesOnProtocolUpgrade(t *testing.T) {
	t.Parallel()

	fake := &fakeMeteredPricer{
		usageReports: make(chan *pricer.Usage, 1),
	}
	info := &meteringInfo{
		tokenID:          "token",
		serviceName:      "inference",
		path:             "/v1/x",
		pricer:           fake,
		tailBytes:        64,
		reservedEstimate: 512,
	}
	req := httptest.NewRequest("GET", "/v1/x", nil)
	req = req.WithContext(context.WithValue(
		req.Context(), meteringContextKey{}, info,
	))

	res := &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
		Header:     http.Header{},
	}
	attachUsageObserver(res)

	// The body stays unwrapped, so the release has to come from elsewhere.
	_, isWrapped := res.Body.(*usageObservingBody)
	require.False(t, isWrapped)

	select {
	case usage := <-fake.usageReports:
		require.Equal(t, int64(512), usage.ReservedEstimate)
		require.False(t, usage.Complete)

	case <-time.After(5 * time.Second):
		t.Fatal("no usage report; the reservation leaked")
	}
}

// paymentCredentialHeader builds an Authorization: Payment header for a charge
// credential whose preimage hashes to the returned payment hash. The metering
// layer runs after authentication, so the credential only has to parse; its
// HMAC and settlement have already been checked by the time metering sees it.
func paymentCredentialHeader(t *testing.T, intent string) (http.Header,
	string) {

	t.Helper()

	var preimage lntypes.Preimage
	_, err := rand.Read(preimage[:])
	require.NoError(t, err)
	paymentHash := preimage.Hash()

	chargeReq := &mpp.ChargeRequest{
		Amount:   "2000",
		Currency: mpp.CurrencySat,
		MethodDetails: mpp.ChargeMethodDetails{
			Invoice:     "lnbcrt1000n1fake",
			PaymentHash: paymentHash.String(),
			Network:     "regtest",
		},
	}
	encodedReq, err := mpp.EncodeRequest(chargeReq)
	require.NoError(t, err)

	payloadJSON, err := json.Marshal(mpp.ChargePayload{
		Preimage: preimage.String(),
	})
	require.NoError(t, err)

	cred := &mpp.Credential{
		Challenge: mpp.ChallengeEcho{
			ID:      "test-challenge-id",
			Realm:   "test",
			Method:  mpp.MethodLightning,
			Intent:  intent,
			Request: encodedReq,
		},
		Payload: json.RawMessage(payloadJSON),
	}
	encoded, err := mpp.EncodeCredential(cred)
	require.NoError(t, err)

	header := make(http.Header)
	header.Set("Authorization", mpp.AuthScheme+" "+encoded)

	return header, paymentHash.String()
}

// TestMeteringTokenIDFromPaymentCredential verifies that a Payment charge
// credential meters under its invoice's payment hash, the same key its mint
// booking used, and that everything else resolves the way metering expects.
func TestMeteringTokenIDFromPaymentCredential(t *testing.T) {
	t.Parallel()

	t.Run("charge meters under the payment hash", func(t *testing.T) {
		header, wantHash := paymentCredentialHeader(
			t, mpp.IntentCharge,
		)

		tokenID, err := meteringTokenIDFromAuthHeader(&header)
		require.NoError(t, err)
		require.Equal(t, wantHash, tokenID)
	})

	t.Run("session is not metered here", func(t *testing.T) {
		// Sessions have their own draw-down accounting; double
		// metering a bearer request would charge the buyer twice.
		header, _ := paymentCredentialHeader(t, mpp.IntentSession)

		_, err := meteringTokenIDFromAuthHeader(&header)
		require.ErrorIs(t, err, errNoMeteredCredential)
	})

	t.Run("no credential at all is simply unmetered", func(t *testing.T) {
		header := make(http.Header)

		_, err := meteringTokenIDFromAuthHeader(&header)
		require.ErrorIs(t, err, errNoMeteredCredential)
	})

	t.Run("garbage payment credential is a hard error", func(t *testing.T) {
		// A malformed credential on a metered service must not become
		// free unmetered access.
		header := make(http.Header)
		header.Set("Authorization", "Payment not-base64url!!!")

		_, err := meteringTokenIDFromAuthHeader(&header)
		require.Error(t, err)
		require.NotErrorIs(t, err, errNoMeteredCredential)
	})
}

// TestCheckMeteredAccessPaymentCharge verifies the metering pipeline admits
// and annotates a request authenticated with a Payment charge credential,
// exactly as it does for an L402 token.
func TestCheckMeteredAccessPaymentCharge(t *testing.T) {
	t.Parallel()

	header, wantHash := paymentCredentialHeader(t, mpp.IntentCharge)

	newPaymentRequest := func() *http.Request {
		r := httptest.NewRequest(
			"POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm"}`),
		)
		r.Header.Set(
			"Authorization", header.Get("Authorization"),
		)

		return r
	}

	t.Run("charge request is annotated", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		fake.authorizeResult = &pricer.AuthorizeResult{Allowed: true}
		svc := newMeteredService(fake)
		p := &Proxy{}

		w := httptest.NewRecorder()
		r, proceed := p.checkMeteredAccess(
			w, newPaymentRequest(), svc, "inference",
		)

		require.True(t, proceed)

		info, ok := r.Context().Value(
			meteringContextKey{},
		).(*meteringInfo)
		require.True(t, ok)
		require.Equal(t, wantHash, info.tokenID)
	})

	t.Run("session request passes through unmetered", func(t *testing.T) {
		sessHeader, _ := paymentCredentialHeader(
			t, mpp.IntentSession,
		)
		fake := newFakeMeteredPricer()
		svc := newMeteredService(fake)
		p := &Proxy{}

		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header.Set(
			"Authorization", sessHeader.Get("Authorization"),
		)

		w := httptest.NewRecorder()
		annotated, proceed := p.checkMeteredAccess(
			w, r, svc, "inference",
		)

		require.True(t, proceed)

		_, ok := annotated.Context().Value(
			meteringContextKey{},
		).(*meteringInfo)
		require.False(t, ok)
	})

	t.Run("malformed payment credential is refused", func(t *testing.T) {
		fake := newFakeMeteredPricer()
		svc := newMeteredService(fake)
		p := &Proxy{}

		r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		r.Header.Set("Authorization", "Payment not-base64url!!!")

		w := httptest.NewRecorder()
		_, proceed := p.checkMeteredAccess(w, r, svc, "inference")

		require.False(t, proceed)
		require.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

// TestMPPChargeHashesFromChallengeHeader verifies the mint-side booking key
// extraction: every well-formed Payment charge offer in a challenge header
// yields its payment hash, and everything else is skipped.
func TestMPPChargeHashesFromChallengeHeader(t *testing.T) {
	t.Parallel()

	var preimage lntypes.Preimage
	_, err := rand.Read(preimage[:])
	require.NoError(t, err)
	paymentHash := preimage.Hash()

	chargeReq := &mpp.ChargeRequest{
		Amount:   "2000",
		Currency: mpp.CurrencySat,
		MethodDetails: mpp.ChargeMethodDetails{
			Invoice:     "lnbcrt1000n1fake",
			PaymentHash: paymentHash.String(),
			Network:     "regtest",
		},
	}
	encodedReq, err := mpp.EncodeRequest(chargeReq)
	require.NoError(t, err)

	t.Run("charge offer yields its payment hash", func(t *testing.T) {
		header := make(http.Header)
		header.Add(
			"WWW-Authenticate",
			`L402 macaroon="AGIAJEemVQUTEyNCR0exk7ek90Cg==", `+
				`invoice="lnbcrt1fake"`,
		)
		mpp.SetChallengeHeader(header, &mpp.ChallengeParams{
			ID:      "chal-id",
			Realm:   "test",
			Method:  mpp.MethodLightning,
			Intent:  mpp.IntentCharge,
			Request: encodedReq,
		})

		hashes := mppChargeHashesFromChallengeHeader(header)
		require.Equal(t, []string{paymentHash.String()}, hashes)
	})

	t.Run("session offers are skipped", func(t *testing.T) {
		header := make(http.Header)
		mpp.SetChallengeHeader(header, &mpp.ChallengeParams{
			ID:      "chal-id",
			Realm:   "test",
			Method:  mpp.MethodLightning,
			Intent:  mpp.IntentSession,
			Request: encodedReq,
		})

		require.Empty(t, mppChargeHashesFromChallengeHeader(header))
	})

	t.Run("no payment offer yields no hashes", func(t *testing.T) {
		header := make(http.Header)
		header.Add(
			"WWW-Authenticate",
			`L402 macaroon="AGIAJEemVQUTEyNCR0exk7ek90Cg==", `+
				`invoice="lnbcrt1fake"`,
		)

		require.Empty(t, mppChargeHashesFromChallengeHeader(header))
	})

	t.Run("offer with a bad hash is skipped", func(t *testing.T) {
		badReq, err := mpp.EncodeRequest(&mpp.ChargeRequest{
			Amount:   "2000",
			Currency: mpp.CurrencySat,
			MethodDetails: mpp.ChargeMethodDetails{
				Invoice:     "lnbcrt1fake",
				PaymentHash: "not-a-hash",
				Network:     "regtest",
			},
		})
		require.NoError(t, err)

		header := make(http.Header)
		mpp.SetChallengeHeader(header, &mpp.ChallengeParams{
			ID:      "chal-id",
			Realm:   "test",
			Method:  mpp.MethodLightning,
			Intent:  mpp.IntentCharge,
			Request: badReq,
		})

		require.Empty(t, mppChargeHashesFromChallengeHeader(header))
	})
}

// TestMeteringSeesEveryL402HeaderForm pins the presence test to the same
// three header forms the authenticator reads. A paid token presented through
// the Macaroon or Grpc-Metadata-Macaroon header authenticates exactly like
// one in the Authorization header, so it must meter exactly like one too;
// gating metering on the Authorization scheme alone turned the alternate
// headers into unlimited unmetered access on a metered service.
func TestMeteringSeesEveryL402HeaderForm(t *testing.T) {
	t.Parallel()

	// The alternate headers carry the macaroon hex-encoded with the
	// preimage as a caveat, unlike the Authorization form's base64 plus
	// separate preimage.
	mac, tokenID := newTestMacaroon(t)

	var preimage lntypes.Preimage
	_, err := rand.Read(preimage[:])
	require.NoError(t, err)
	require.NoError(t, mac.AddFirstPartyCaveat(
		[]byte("preimage="+preimage.String()),
	))

	macBytes, err := mac.MarshalBinary()
	require.NoError(t, err)
	macHex := hex.EncodeToString(macBytes)

	for _, headerName := range []string{
		"Macaroon", "Grpc-Metadata-Macaroon",
	} {
		t.Run(headerName, func(t *testing.T) {
			header := make(http.Header)
			header.Set(headerName, macHex)

			got, err := meteringTokenIDFromAuthHeader(&header)
			require.NoError(t, err)
			require.Equal(t, tokenID, got)
		})
	}

	t.Run("garbage in an alternate header is a hard error", func(t *testing.T) {
		// A credential-shaped header that fails to parse must refuse
		// the request rather than skip metering.
		header := make(http.Header)
		header.Set("Macaroon", "not-a-macaroon")

		_, err := meteringTokenIDFromAuthHeader(&header)
		require.Error(t, err)
		require.NotErrorIs(t, err, errNoMeteredCredential)
	})

	t.Run("a payment credential meters despite a junk L402 header",
		func(t *testing.T) {
			// The request authenticated through the Payment door; a
			// stray unparseable L402 value riding along must not
			// turn a metered request into a refusal.
			credHeader, hash := paymentCredentialHeader(
				t, mpp.IntentCharge,
			)
			credHeader.Set("Macaroon", "not-a-macaroon")

			got, err := meteringTokenIDFromAuthHeader(&credHeader)
			require.NoError(t, err)
			require.Equal(t, hash, got)
		})
}

// slowReportPricer is a metered pricer whose usage reports take a while to
// land, standing in for a price server across a network hop.
type slowReportPricer struct {
	*fakeMeteredPricer

	delay    time.Duration
	reported atomic.Bool
}

func (s *slowReportPricer) ReportUsage(ctx context.Context,
	usage *pricer.Usage) error {

	time.Sleep(s.delay)
	s.reported.Store(true)

	return s.fakeMeteredPricer.ReportUsage(ctx, usage)
}

// TestMeteredResponseEndsAfterUsageReport checks that a metered response does
// not finish before its usage report has landed. The report is what releases
// the request's reservation, so a buyer that sends its next request as soon
// as the previous response ends would otherwise find that reservation still
// held and, in the second half of a bundle, be told to retry later.
func TestMeteredResponseEndsAfterUsageReport(t *testing.T) {
	t.Parallel()

	backend := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(
				w, `{"usage":{"total_tokens":9}}`,
			)
		},
	))
	t.Cleanup(backend.Close)

	token := newPublicAuthToken(t, 7)
	authenticator := &publicAuthRecorder{
		scheme:   auth.AuthSchemeL402,
		accepted: map[l402.TokenID]bool{token.id: true},
	}

	fake := newFakeMeteredPricer()
	fake.authorizeResult = &pricer.AuthorizeResult{
		Allowed:          true,
		ReservedEstimate: 10,
		SettleEstimate:   5,
	}
	slow := &slowReportPricer{
		fakeMeteredPricer: fake,
		delay:             200 * time.Millisecond,
	}

	service := &Service{
		Name:       "inference",
		Auth:       "on",
		HostRegexp: ".*",
		Address:    strings.TrimPrefix(backend.URL, "http://"),
		Protocol:   "http",
	}
	p, err := New(authenticator, []*Service{service}, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, p.Close())
	})

	// The pricer is swapped in after New so it is not dialed. The proxy
	// serves a prepared copy of the service, so swap it in there.
	service = p.services[0]
	service.pricer = slow
	service.DynamicPrice.Enabled = true
	service.DynamicPrice.Metered = true

	req := httptest.NewRequest(
		http.MethodPost, "http://proxy/v1/chat/completions",
		strings.NewReader(`{"model":"m"}`),
	)
	req.RemoteAddr = testRemoteAddr
	req.Header = token.header.Clone()
	recorder := httptest.NewRecorder()
	p.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), "total_tokens")

	// By the time the handler has returned, and so the client has the
	// whole response, the reservation must already be released.
	require.True(t, slow.reported.Load())

	usage := <-fake.usageReports
	require.True(t, usage.Complete)
	require.EqualValues(t, 10, usage.ReservedEstimate)
	require.EqualValues(t, 5, usage.SettleEstimate)
}
